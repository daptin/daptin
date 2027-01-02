package rtc

import (
	"context"
	"net"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/resource"
	"github.com/google/uuid"
	"github.com/pion/turn/v5"
	"github.com/pion/webrtc/v4"
)

func TestRTCSignalingRejectsIdentityAndInvalidState(t *testing.T) {
	for _, input := range []string{
		`{"version":1,"type":"offer","sdp":"x","revision":1,"user_reference_id":"forged"}`,
		`{"version":2,"type":"close"}`, `{"version":1,"type":"answer"}`,
		`{"version":1,"type":"offer","sdp":"x"}`, `{"version":1,"type":"close","sdp":"x"}`,
		`{"version":1,"type":"ice"}`, `{"version":1,"type":"close"} {}`,
	} {
		if _, err := decodeMessage([]byte(input)); err == nil {
			t.Errorf("accepted %s", input)
		}
	}
	if _, err := decodeMessage([]byte(`{"version":1,"type":"offer","revision":1,"sdp":"offer"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := validateOffer("invalid"); err == nil {
		t.Fatal("invalid SDP accepted")
	}
}

func TestRTCConfigOriginAndBackendTURNPolicy(t *testing.T) {
	cfg := DefaultConfig()
	cfg.UDPAddress = "127.0.0.1:0"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	cfg.ICEServers = []ICEServer{{URLs: []string{"turn:localhost:3478"}}}
	if err := cfg.Validate(); err == nil {
		t.Fatal("TURN without backend credential accepted")
	}
	cfg.ICEServers = nil
	s := &Service{config: cfg}
	for _, test := range []struct {
		origin  string
		allowed bool
	}{{"", true}, {"http://localhost", true}, {"http://evil.test", false}, {"null", false}, {"https://localhost", false}, {"http://localhost/path", false}} {
		req := httptest.NewRequest("GET", "http://localhost/rtc", nil)
		req.Header.Set("Origin", test.origin)
		if s.origin(req) != test.allowed {
			t.Errorf("origin %q", test.origin)
		}
	}
}

func TestRTCPionDataAndDrain(t *testing.T) {
	cfg := DefaultConfig()
	cfg.UDPAddress = "127.0.0.1:0"
	runRTCData(t, cfg, resource.RTCSession{MaxBytes: 1 << 20}, webrtc.Configuration{})
}

func TestRTCTURNOnlyData(t *testing.T) {
	listener, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	cfg := DefaultConfig()
	cfg.UDPAddress = "127.0.0.1:0"
	cfg.ICEServers = []ICEServer{{URLs: []string{"turn:" + listener.LocalAddr().String() + "?transport=udp"}, CredentialID: uuid.NewString(), secret: []byte("test-turn-secret")}}
	session := resource.RTCSession{MaxBytes: 1 << 20, Deadline: time.Now().Add(time.Minute), User: &auth.SessionUser{UserReferenceId: daptinid.DaptinReferenceId(uuid.New())}}
	issued := cfg.servers(session)[0]
	server, err := turn.NewServer(turn.ServerConfig{Realm: "daptin.test", AuthHandler: func(request *turn.RequestAttributes) (string, []byte, bool) {
		if request.Username != issued.Username {
			return "", nil, false
		}
		return request.Username, turn.GenerateAuthKey(request.Username, "daptin.test", issued.Credential.(string)), true
	}, PacketConnConfigs: []turn.PacketConnConfig{{PacketConn: listener, RelayAddressGenerator: &turn.RelayAddressGeneratorStatic{RelayAddress: net.ParseIP("127.0.0.1"), Address: "127.0.0.1"}}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Error(err)
		}
	})
	runRTCData(t, cfg, session, webrtc.Configuration{ICEServers: []webrtc.ICEServer{issued}, ICETransportPolicy: webrtc.ICETransportPolicyRelay})
}

func runRTCData(t *testing.T, cfg Config, session resource.RTCSession, remoteConfig webrtc.Configuration) {
	t.Helper()
	store := resource.NewRTCService(nil, true, time.Minute, 15*time.Second, 1<<20)
	s, err := New(store, cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &peer{service: s, ctx: ctx, cancel: cancel, session: session, out: make(chan Message, 128), validUntil: time.Now().Add(time.Minute)}
	if err := p.open(); err != nil {
		t.Fatal(err)
	}
	remote, err := webrtc.NewPeerConnection(remoteConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		p.stop("test")
		p.mu.Lock()
		p.closing = true
		p.mu.Unlock()
		_ = p.pc.Close()
		_ = remote.Close()
		p.workers.Wait()
		drain, finish := context.WithTimeout(context.Background(), 3*time.Second)
		defer finish()
		if err := s.Drain(drain); err != nil {
			t.Error(err)
		}
	})
	received := make(chan []byte, 1)
	channel, err := remote.CreateDataChannel("echo", nil)
	if err != nil {
		t.Fatal(err)
	}
	channel.OnOpen(func() { _ = channel.SendText("Daptin RTC") })
	channel.OnMessage(func(message webrtc.DataChannelMessage) {
		select {
		case received <- message.Data:
		default:
		}
	})
	offer, err := remote.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gather := webrtc.GatheringCompletePromise(remote)
	if err = remote.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gather:
	case <-time.After(10 * time.Second):
		t.Fatal("offer gathering timed out")
	}
	if _, err = validateOffer(remote.LocalDescription().SDP); err != nil {
		t.Fatal(err)
	}
	if err = p.pc.SetRemoteDescription(*remote.LocalDescription()); err != nil {
		t.Fatal(err)
	}
	answer, err := p.pc.CreateAnswer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gather = webrtc.GatheringCompletePromise(p.pc)
	if err = p.pc.SetLocalDescription(answer); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gather:
	case <-time.After(10 * time.Second):
		t.Fatal("answer gathering timed out")
	}
	if err = remote.SetRemoteDescription(*p.pc.LocalDescription()); err != nil {
		t.Fatal(err)
	}
	select {
	case data := <-received:
		if string(data) != "Daptin RTC" {
			t.Fatalf("echo=%q", data)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("DataChannel echo timed out")
	}
	if remoteConfig.ICETransportPolicy == webrtc.ICETransportPolicyRelay {
		pair, err := remote.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
		if err != nil || pair == nil || pair.Local.Typ != webrtc.ICECandidateTypeRelay {
			t.Fatalf("expected TURN relay candidate: %+v %v", pair, err)
		}
	}

}

func TestRTCByteAndAuthorizationDeadlineStopForwarding(t *testing.T) {
	for _, expired := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		p := &peer{service: &Service{store: resource.NewRTCService(nil, false, 0, 0, 0)}, ctx: ctx, cancel: cancel, session: resource.RTCSession{MaxBytes: 10}, validUntil: time.Now().Add(time.Minute)}
		if expired {
			p.validUntil = time.Now().Add(-time.Second)
		} else if !p.consume(10) {
			t.Fatal("allowed payload rejected")
		}
		var wg sync.WaitGroup
		for i := 0; i < 5; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if p.consume(1) {
					t.Error("forwarding exceeded limit")
				}
			}()
		}
		wg.Wait()
		if ctx.Err() == nil {
			t.Fatal("limit did not cancel peer")
		}
	}
}

// A blocked row must not starve another fenced session in the same tick.
func TestRTCRefreshBatchProgressAndCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started, finished := make(chan struct{}), make(chan struct{})
	refreshBatch(ctx, []string{"pending", "publisher"}, func(ref string) {
		if ref == "pending" {
			close(started)
			select {
			case <-finished:
			case <-ctx.Done():
				t.Error("pending settlement blocked publisher")
			}
			return
		}
		select {
		case <-started:
			close(finished)
		case <-ctx.Done():
			t.Error("publisher blocked pending settlement")
		}
	})
	cancel()
	refreshBatch(ctx, []string{"cancelled"}, func(string) { t.Error("started work after cancellation") })
}

// Neither source/settlement work nor a slow peer pass may starve the other.
// Feed explicit ticks to exercise the real scheduler without timer races.
func TestRTCRefreshIndependentProgress(t *testing.T) {
	for _, blockPeers := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		ticks := make(chan time.Time)
		wake := make(chan struct{})
		started, progress, done := make(chan struct{}, 2), make(chan struct{}, 2), make(chan struct{})
		slow := func() { started <- struct{}{}; <-ctx.Done() }
		fast := func() { progress <- struct{}{} }
		if blockPeers {
			slow, fast = fast, slow
		}
		go func() { defer close(done); runRefresh(ctx, ticks, wake, fast, slow) }()
		select {
		case ticks <- time.Now():
		case <-ctx.Done():
			t.Fatal("missing tick")
		}
		for _, event := range []chan struct{}{started, progress} {
			select {
			case <-event:
			case <-ctx.Done():
				t.Fatal("refresh did not start")
			}
		}
		select {
		case wake <- struct{}{}:
		case <-ctx.Done():
			t.Fatal("wake blocked")
		}
		select {
		case <-progress:
		case <-ctx.Done():
			t.Fatal("independent renewal blocked")
		}
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("refresh workers did not drain")
		}
		if len(started) != 0 {
			t.Fatal("overlapping or post-cancellation refresh")
		}
	}
}

func TestRTCExpiredAuthorizationStopsMediaAndRelay(t *testing.T) {
	for _, relay := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		p := &peer{ctx: ctx, cancel: cancel, validUntil: time.Now().Add(-time.Millisecond), session: resource.RTCSession{MaxBytes: 1024}}
		if p.takeBytes(1, relay) || ctx.Err() == nil || p.closeReason() != "authorization_expired" || p.bytes != 0 || p.relayBytes != 0 {
			t.Fatal("expired access admitted bytes or obscured the close reason")
		}
		cancel()
	}
}
