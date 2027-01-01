package resource

import (
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buraksezer/olric"
	olricconfig "github.com/buraksezer/olric/config"
	"github.com/buraksezer/olric/hasher"
	daptinid "github.com/daptin/daptin/server/id"
)

// Keep the old client's routing snapshot deliberately stale, while the local
// member converges. Admission must use that member's current coordination;
// SQL ownership, authorization and usage still enter through RTC resources.
func TestRTCEmbeddedCoordinationSurvivesStaleClientRouting(t *testing.T) {
	f := newRTCFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	first, seed, stopFirst := rtcCoordinationMember(t, ctx, "")
	second, _, _ := rtcCoordinationMember(t, ctx, seed)
	var routes olric.RoutingTable
	for {
		var err error
		routes, err = second.RoutingTable(ctx)
		owners := map[string]bool{}
		for _, route := range routes {
			if len(route.PrimaryOwners) > 0 {
				owners[route.PrimaryOwners[len(route.PrimaryOwners)-1]] = true
			}
		}
		if err == nil && len(owners) == 2 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("membership did not converge", ctx.Err(), err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	members, err := second.Members(ctx)
	if err != nil {
		t.Fatal(err)
	}
	firstMembers, err := first.Members(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The first started member is the coordinator; identify its cache address
	// through Olric rather than introduce a test-only node mapping.
	firstAddress := ""
	for _, member := range firstMembers {
		if member.Coordinator {
			firstAddress = member.Name
		}
	}
	secondAddress := ""
	for _, member := range members {
		if member.Name != firstAddress {
			secondAddress = member.Name
		}
	}
	if firstAddress == "" || secondAddress == "" {
		t.Fatal("missing member addresses", members)
	}
	stale, err := olric.NewClusterClientContext(ctx, []string{secondAddress}, olric.WithRoutingTableFetchInterval(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = stale.Close(closeCtx)
	})
	var room daptinid.DaptinReferenceId
	for i := 0; i < 100; i++ {
		candidate := f.room(t, f.user)
		part := hasher.NewDefaultHasher().Sum64([]byte("rtc-rooms"+candidate.String())) % uint64(len(routes))
		owners := routes[part].PrimaryOwners
		if len(owners) > 0 && owners[len(owners)-1] == firstAddress {
			room = candidate
			break
		}
	}
	if room == (daptinid.DaptinReferenceId{}) {
		t.Fatal("no room routed through departing member")
	}
	stopFirst()
	for {
		current, err := second.Members(ctx)
		if err == nil && len(current) == 1 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("departure did not converge", ctx.Err(), err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	if err = f.service.ConfigureCluster(stale, secondAddress, "http://second", 2); err != nil {
		t.Fatal(err)
	}
	if _, err = f.join(t, room, "stale-routing", false); err == nil || !strings.Contains(err.Error(), "RTC room coordination unavailable") {
		t.Fatalf("control did not reproduce stale-client admission failure: %v", err)
	}
	if err = f.service.ConfigureCluster(second, secondAddress, "http://second", 2); err != nil {
		t.Fatal(err)
	}
	session, err := f.join(t, room, "local-routing", false)
	if err != nil {
		t.Fatal("local member admission failed", err)
	}
	if _, err = f.service.Claim(ctx, session.Reference, f.user); err != nil {
		t.Fatal("local member could not attach admitted generation", err)
	}
	if err = f.service.RefreshRoomLeases(ctx); err != nil {
		t.Fatal("local member could not renew admitted generation", err)
	}
	if err = f.service.Finish(ctx, session.Reference, "closed", time.Time{}, 0, 0); err != nil {
		t.Fatal(err)
	}
}

func rtcCoordinationMember(t *testing.T, ctx context.Context, seed string) (*olric.EmbeddedClient, string, func()) {
	t.Helper()
	cache, err := freeTCPPort()
	if err != nil {
		t.Fatal(err)
	}
	member, err := freeTCPPort()
	if err != nil {
		t.Fatal(err)
	}
	cfg := olricconfig.New("local")
	cfg.BindAddr, cfg.BindPort = "127.0.0.1", cache
	cfg.MemberlistConfig.BindAddr, cfg.MemberlistConfig.BindPort = "127.0.0.1", member
	cfg.MemberlistConfig.Name = net.JoinHostPort("127.0.0.1", fmt.Sprint(cache))
	cfg.PartitionCount, cfg.ReplicaCount, cfg.ReadQuorum, cfg.WriteQuorum = 23, 1, 1, 1
	cfg.LogOutput = io.Discard
	if seed != "" {
		cfg.Peers = []string{seed}
	}
	started := make(chan struct{})
	cfg.Started = func() { close(started) }
	node, err := olric.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- node.Start() }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := node.Shutdown(stopCtx); err != nil {
				t.Error(err)
			}
			select {
			case err := <-exited:
				if err != nil {
					t.Error(err)
				}
			case <-stopCtx.Done():
				t.Error("Olric member did not stop", stopCtx.Err())
			}
		})
	}
	t.Cleanup(stop)
	select {
	case <-started:
	case err := <-exited:
		t.Fatal("Olric member failed", err)
	case <-ctx.Done():
		t.Fatal("Olric member did not start", ctx.Err())
	}
	return node.NewEmbeddedClient(), net.JoinHostPort("127.0.0.1", fmt.Sprint(member)), stop
}
