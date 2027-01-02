package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/buraksezer/olric"
	"github.com/buraksezer/olric/stats"
	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/resource"
	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
	"golang.org/x/sync/errgroup"
)

func TestRTCAdaptiveForwardingAndHarnessRealE2E(t *testing.T) {
	f := startDaptinE2E(t, transportE2EDaptinOptions{})
	admin := f.SignupAdmin(t)
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.config", `{"udp_address":"127.0.0.1:0","session_seconds":120,"setup_seconds":30}`)
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.enabled", "true")
	rtcWaitConfiguration(t, f, admin)
	room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "rtc_room", map[string]interface{}{"name": "adaptive", "enable": true})
	ivf := mediaFixtureBytes(t, "ivf")
	size := int(binary.LittleEndian.Uint32(ivf[32:36]))
	low := ivf[44 : 44+size]
	highIVF, e := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=c=blue:size=64x64:rate=10", "-frames:v", "1", "-c:v", "libvpx", "-deadline", "realtime", "-f", "ivf", "pipe:1").Output()
	if e != nil {
		t.Fatal(e)
	}
	size = int(binary.LittleEndian.Uint32(highIVF[32:36]))
	high := highIVF[44 : 44+size]
	pub := newSFUE2EPeer(t, f, admin, room, low, high)
	first := newSFUE2EPeer(t, f, admin, room, nil)
	second := newSFUE2EPeer(t, f, admin, room, nil)
	sub := rtcE2EAction(t, f, admin, "rtc_session", "subscribe", first.session, map[string]interface{}{"stream_id": pub.streams["video"]})
	rtcE2EAction(t, f, admin, "rtc_session", "subscribe", second.session, map[string]interface{}{"stream_id": pub.streams["video"]})
	width := func(p *sfuE2EPeer, want int) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			p.mu.Lock()
			got := p.widths[pub.streams["video"]]
			p.mu.Unlock()
			if got == want {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("no layer width=%d\n%s", want, f.Process.logs.String())
	}
	width(first, 64)
	width(second, 64)
	viewers := 2
	if raw := os.Getenv("DAPTIN_RTC_LOAD_VIEWERS"); raw != "" {
		n, e := strconv.Atoi(raw)
		if e != nil || n < 2 || n > 16 {
			t.Fatal("DAPTIN_RTC_LOAD_VIEWERS must be 2..16")
		}
		viewers = n
	}
	started := time.Now()
	for i := 2; i < viewers; i++ {
		v := newSFUE2EPeer(t, f, admin, room, nil)
		rtcE2EAction(t, f, admin, "rtc_session", "subscribe", v.session, map[string]interface{}{"stream_id": pub.streams["video"]})
		width(v, 64)
	}
	t.Logf("%d real SRTP video subscribers ready; additional subscriber setup took %s", viewers, time.Since(started))
	mediaHarness(t, f, admin, "rtc", "rtc_sub", "quality", sub, "--attributes", `{"max_bitrate":150000,"max_rid":"l"}`)
	width(first, 32)
	width(second, 64)
	rtcE2EAction(t, f, admin, "rtc_sub", "quality", sub, map[string]interface{}{"max_bitrate": 2000000, "max_rid": "h"})
	width(first, 64)
	// Real RTCP feedback changes only the receiving peer's congestion estimate.
	first.mu.Lock()
	header := first.headers[pub.streams["video"]]
	first.mu.Unlock()
	if e = first.pc.WriteRTCP([]rtcp.Packet{&rtcp.ReceiverEstimatedMaximumBitrate{Bitrate: 200000, SSRCs: []uint32{header.SSRC}}}); e != nil {
		t.Fatal(e)
	}
	width(first, 32)
	width(second, 64)
	// A different persisted account cannot control another session's subscription.
	member := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "quality-other")
	act := accessGroupsE2EFindActionID(t, f.Client, f.URL, admin, "rtc_sub", "quality")
	accessGroupsE2EAssertStatus(t, f.Client, "PATCH", f.URL+"/api/action/"+act, admin, accessGroupsE2ERecordPayload("action", act, map[string]interface{}{"permission": int64(auth.GuestExecute | auth.UserCRUD | auth.UserExecute)}), 200)
	accessGroupsE2EAssertStatus(t, f.Client, "POST", f.URL+"/action/rtc_sub/quality", member, map[string]interface{}{"attributes": map[string]interface{}{"rtc_sub_id": sub, "max_bitrate": 2000000}}, 400)
	width(second, 64)
}

func TestRTCClusterOwnershipFailoverAndHarnessRealE2E(t *testing.T) {
	rtcClusterFailures(t, false)
}

func TestRTCNativeTURNClusterFailuresAndHarnessRealE2E(t *testing.T) {
	rtcClusterFailures(t, true)
}

func rtcClusterFailures(t *testing.T, relay bool) {
	requireRealE2E(t)
	if os.Getenv("DAPTIN_E2E_MAIL_POSTGRES_BIN") == "" {
		t.Skip("private PostgreSQL fixture required for multi-node RTC")
	}
	options, interrupt := disposableProtocolDatabase(t)
	used := map[int]bool{}
	type node struct {
		http, https, cache int
		f                  *daptinE2EFixture
	}
	nodes := make([]node, 3)
	routes := map[string]string{}
	t.Setenv("DAPTIN_RTC_NODE", "stale-environment-must-not-select-node")
	for i := range nodes {
		nodes[i] = node{http: freeTransportE2EPort(t, used), https: freeTransportE2EPort(t, used), cache: freeTransportE2EPortPair(t, used)}
		routes[fmt.Sprintf("127.0.0.1:%d", nodes[i].cache)] = fmt.Sprintf("http://127.0.0.1:%d", nodes[i].http)
	}
	start := func(i int) *daptinE2EFixture {
		t.Helper()
		o := options
		o.olricPort = nodes[i].cache
		if i != 0 {
			o.olricPeers = fmt.Sprintf("127.0.0.1:%d", nodes[0].cache+1)
		}
		base := routes[fmt.Sprintf("127.0.0.1:%d", nodes[i].cache)]
		p := startTransportE2EDaptin(t, nodes[i].http, nodes[i].https, base, o)
		f := &daptinE2EFixture{URL: base, Client: &http.Client{Timeout: 35 * time.Second}, Process: p}
		nodes[i].f = f
		return f
	}
	a := start(0)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("initial cluster owner logs: %s", a.Process.logs.String())
		}
	})
	admin := a.SignupAdmin(t)
	config := map[string]interface{}{"udp_address": "127.0.0.1:0", "session_seconds": 180, "setup_seconds": 30}
	if relay {
		config["turn"] = rtcLocalLoadTURN(t, a, admin)
	}
	cfg, _ := json.Marshal(config)
	peer := func(f *daptinE2EFixture, token, room string, frame []byte) *sfuE2EPeer {
		t.Helper()
		p := newSFUE2EPeerOn(t, f, token, room, frame, "127.0.0.1:0", relay)
		if relay {
			pair, err := p.pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
			if err != nil || pair == nil || pair.Local.Typ != webrtc.ICECandidateTypeRelay {
				t.Fatalf("cluster peer did not use native TURN: %v %v", pair, err)
			}
		}
		return p
	}
	ftpE2ESetConfig(t, a.Client, a.URL, admin, "rtc.config", string(cfg))
	ftpE2ESetConfig(t, a.Client, a.URL, admin, "rtc.enabled", "true")
	mediaHarness(t, a, admin, "config", "--endpoint", a.URL)
	// Each future member has only its own backend entry. Starting B/C does not
	// update shared policy, publish a peer list, or restart the existing A runtime.
	for i := 1; i < len(nodes); i++ {
		member := fmt.Sprintf("127.0.0.1:%d", nodes[i].cache)
		raw, _ := json.Marshal(map[string]string{"endpoint": routes[member]})
		ftpE2ESetConfig(t, a.Client, a.URL, admin, "rtc.node."+member, string(raw))
	}
	// A mixed-build drill starts only the member scheduled for drain on
	// the previous binary. Its replacement uses the same candidate as A/C.
	candidate := os.Getenv("DAPTIN_E2E_BINARY")
	previous := os.Getenv("DAPTIN_RTC_PREVIOUS_BINARY")
	if relay && previous != "" {
		if candidate == "" || candidate == previous {
			t.Fatal("rolling upgrade needs distinct candidate and previous binaries")
		}
		t.Setenv("DAPTIN_E2E_BINARY", previous)
	}
	b := start(1)
	if relay && previous != "" {
		t.Setenv("DAPTIN_E2E_BINARY", candidate)
		t.Log("started draining member on previous build")
	}
	waitForLLME2ECluster(t, a.Client, a.URL, b.URL, admin)
	c := start(2)
	t.Cleanup(func() {
		if t.Failed() {
			for _, f := range []*daptinE2EFixture{a, b, c} {
				t.Logf("node %s logs:\n%s", f.URL, f.Process.logs.String())
			}
		}
	})
	deadlineCluster := time.Now().Add(20 * time.Second)
	for {
		ready := true
		for _, f := range []*daptinE2EFixture{a, b, c} {
			stats := transportE2EGetJSON(t, f.Client, f.URL+"/statistics", admin)
			count, _ := transportE2EPath(stats, "olric.member_count")
			ready = ready && count == float64(3)
		}
		if ready {
			break
		}
		if time.Now().After(deadlineCluster) {
			t.Fatal("three-node cluster not ready")
		}
		time.Sleep(100 * time.Millisecond)
	}
	discovered := mediaHarness(t, a, admin, "config")
	if len(discovered["members"].([]interface{})) != 3 {
		t.Fatal("harness did not discover all three members", discovered)
	}
	room := accessGroupsE2ECreateRecord(t, a.Client, a.URL, admin, "rtc_room", map[string]interface{}{"name": "cluster", "enable": true})
	ivf := mediaFixtureBytes(t, "ivf")
	size := int(binary.LittleEndian.Uint32(ivf[32:36]))
	frame := ivf[44 : 44+size]
	pub := peer(a, admin, room, frame)
	first := peer(b, admin, room, nil)
	second := peer(c, admin, room, nil)
	rtcE2EAction(t, b, admin, "rtc_session", "subscribe", first.session, map[string]interface{}{"stream_id": pub.streams["video"]})
	rtcE2EAction(t, c, admin, "rtc_session", "subscribe", second.session, map[string]interface{}{"stream_id": pub.streams["video"]})
	waitSFUPackets(t, first, pub.streams["video"])
	waitSFUPackets(t, second, pub.streams["video"])
	row := func(f *daptinE2EFixture, table, ref string) map[string]interface{} {
		v := accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/"+table+"/"+ref, admin, nil, 200)
		return v.(map[string]interface{})["data"].(map[string]interface{})["attributes"].(map[string]interface{})
	}
	original := row(b, "rtc_session", pub.session)
	rtcE2EAdvertisement(t, nodes[1].cache, original["node_id"].(string), a.URL)
	// Own endpoint changes apply live: no shared restart marker or room generation
	// changes, and independently-owned calls on B/C remain connected.
	var routed atomic.Int64
	origin, _ := url.Parse(a.URL)
	proxy := httputil.NewSingleHostReverseProxy(origin)
	alias := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		routed.Add(1)
		if relay {
			time.Sleep(100 * time.Millisecond)
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(alias.Close)
	type anchor struct {
		peer             *sfuE2EPeer
		node, generation interface{}
	}
	anchors := []anchor{}
	for _, f := range []*daptinE2EFixture{b, c} {
		ownRoom := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "rtc_room", map[string]interface{}{"name": "node-local anchor", "enable": true})
		p := peer(f, admin, ownRoom, frame)
		record := row(a, "rtc_session", p.session)
		anchors = append(anchors, anchor{peer: p, node: record["node_id"], generation: record["generation"]})
	}
	marker := davE2ERequest(a.Client, http.MethodGet, a.URL+"/_config/backend/runtime.restart", admin, "", "", nil)
	davE2EExpect(t, marker, http.StatusOK)
	markerBefore := marker.body
	mediaHarness(t, a, admin, "config", "--endpoint", alias.URL)
	rtcE2EAdvertisement(t, nodes[1].cache, original["node_id"].(string), alias.URL)
	bad, _ := json.Marshal(map[string]string{"endpoint": "https://user:secret@invalid"})
	ftpE2ESetConfig(t, a.Client, a.URL, admin, "rtc.node."+rtcE2ELocalMember(t, a, admin), string(bad))
	time.Sleep(2 * time.Second)
	late := peer(b, admin, room, nil)
	rtcE2EAction(t, b, admin, "rtc_session", "subscribe", late.session, map[string]interface{}{"stream_id": pub.streams["video"]})
	waitSFUPackets(t, late, pub.streams["video"])
	if routed.Load() == 0 {
		t.Fatal("new connections did not use updated advertised endpoint")
	}
	for _, x := range anchors {
		record := row(a, "rtc_session", x.peer.session)
		if record["node_id"] != x.node || record["generation"] != x.generation || x.peer.pc.ConnectionState().String() != "connected" {
			t.Fatal("other node call restarted", record)
		}
	}
	if current := row(a, "rtc_session", pub.session); current["node_id"] != original["node_id"] || current["generation"] != original["generation"] || pub.pc.ConnectionState().String() != "connected" {
		t.Fatal("endpoint update restarted owning runtime", current)
	}
	marker = davE2ERequest(a.Client, http.MethodGet, a.URL+"/_config/backend/runtime.restart", admin, "", "", nil)
	davE2EExpect(t, marker, http.StatusOK)
	if markerBefore != marker.body {
		t.Fatal("node-local update wrote the shared restart marker")
	}
	mediaHarness(t, a, admin, "config", "--endpoint", a.URL)
	rtcE2EAdvertisement(t, nodes[1].cache, original["node_id"].(string), a.URL)

	for _, ref := range []string{first.session, second.session} {
		v := row(c, "rtc_session", ref)
		if v["node_id"] != original["node_id"] || v["generation"] != original["generation"] {
			t.Fatal("room split across owners")
		}
	}
	// Invoke the ordinary process action on a non-owner. It must route before
	// taking the job lock, retain the account, and use the owner's live source.
	job := mediaAction(t, b, admin, "rtc_session", "snapshot", pub.session, "remote-snapshot")
	transportE2EPostJSON(t, b.Client, b.URL+"/action/media_job/process", admin, map[string]interface{}{"attributes": map[string]interface{}{"media_job_id": job}})
	waitMediaJob(t, c, admin, job, "completed")
	report := mediaHarness(t, c, admin, "run", "rtc_session", "snapshot", pub.session, "remote-harness")
	if report["state"] != "completed" {
		t.Fatalf("remote harness %+v", report)
	}
	// WHIP ingest and WHEP playback may enter different HTTP nodes while
	// their PeerConnections remain on this room's original owner.
	ingest := newBroadcastE2EPeer(t, b, admin, "/rtc/rooms/"+room+"/whip", frame)
	streams := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, c.Client, "GET", c.URL+"/api/rtc_stream?page[size]=100", admin, nil, 200))
	video := ""
	for _, v := range streams {
		r := v.(map[string]interface{})
		attrs := r["attributes"].(map[string]interface{})
		if attrs["rtc_session_id"] == ingest.session && attrs["kind"] == "video" {
			video = r["id"].(string)
		}
	}
	if video == "" {
		t.Fatal("remote WHIP publication missing")
	}
	egress := newBroadcastE2EPeer(t, c, admin, "/rtc/streams/"+video+"/whep", nil)
	deadlineRTP := time.Now().Add(8 * time.Second)
	for egress.received.Load() < 3 {
		if time.Now().After(deadlineRTP) {
			t.Fatal("remote WHEP received no RTP")
		}
		time.Sleep(40 * time.Millisecond)
	}
	broadcastRequest(t, c, admin, "GET", egress.location, "", "", "", 204)
	broadcastRequest(t, b, admin, "DELETE", egress.location, "", "", "", 200)
	broadcastRequest(t, c, admin, "DELETE", ingest.location, "", "", "", 200)
	// Pause the process, including its renewal goroutine, until SQL and Olric
	// expire. Resuming it must never revive its old media generation.
	if e := syscall.Kill(-a.Process.processGroupID, syscall.SIGSTOP); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = syscall.Kill(-a.Process.processGroupID, syscall.SIGCONT) })
	paused := time.Now()
	// Before failure detection removes the paused cache member, admission must
	// still resolve ordinary permissions from SQL rather than wait through
	// repeated cache socket retries. This creates no transport on the old node.
	bounded := *b
	bounded.Client = &http.Client{Timeout: 3 * time.Second}
	pendingRequest := uuid.NewString()
	pending := rtcE2EAction(t, &bounded, admin, "rtc_room", "join", room, map[string]interface{}{"request_id": pendingRequest})
	pendingRow := row(c, "rtc_session", pending)
	if pendingRow["generation"] != original["generation"] {
		t.Fatal("unexpired SQL generation was bypassed during cache failure")
	}
	t.Logf("admission with paused cache member: %s", time.Since(paused))
	time.Sleep(time.Until(paused.Add(11 * time.Second)))
	replacement := peer(b, admin, room, frame)
	newer := row(c, "rtc_session", replacement.session)
	if newer["node_id"] == original["node_id"] || newer["generation"] == original["generation"] {
		t.Fatal("takeover reused stale generation")
	}
	t.Logf("owner recovery including 11s pause: %s", time.Since(paused))
	// A survivor must discover the replacement while the old owner is still paused.
	rtcE2EAdvertisement(t, nodes[2].cache, newer["node_id"].(string), b.URL)
	discoveredViewer := peer(c, admin, room, nil)
	rtcE2EAction(t, c, admin, "rtc_session", "subscribe", discoveredViewer.session, map[string]interface{}{"stream_id": replacement.streams["video"]})
	waitSFUPackets(t, discoveredViewer, replacement.streams["video"])
	rtcE2EAdvertisement(t, nodes[1].cache, original["node_id"].(string), "")

	if e := syscall.Kill(-a.Process.processGroupID, syscall.SIGCONT); e != nil {
		t.Fatal(e)
	}
	time.Sleep(500 * time.Millisecond)
	before := first.count(pub.streams["video"])
	time.Sleep(time.Second)
	if first.count(pub.streams["video"]) != before {
		t.Fatal("resumed stale owner forwarded media")
	}
	deadline := time.Now().Add(12 * time.Second)
	for row(c, "rtc_session", pub.session)["state"] != "closed" || row(c, "rtc_session", pending)["state"] != "closed" {
		if time.Now().After(deadline) {
			t.Fatal("old generation not settled")
		}
		time.Sleep(100 * time.Millisecond)
	}
	ws, response, e := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(c.URL, "http")+"/rtc/sessions/"+pub.session+"/signal", http.Header{"Authorization": {"Bearer " + admin}})
	if ws != nil {
		ws.Close()
		t.Fatal("stale signaling attached")
	}
	if e == nil || response == nil || response.StatusCode != 409 {
		t.Fatalf("stale signaling %v %v", response, e)
	}
	response.Body.Close()
	// Exactly one metering terminal record survives both new-owner sweeping
	// and old-owner teardown. Billing remains on the admitted account.
	assertSettledUsage := func(f *daptinE2EFixture, owner, room string, requests ...string) {
		t.Helper()
		usages := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/api_usage?page[size]=200", admin, nil, 200))
		for _, request := range requests {
			key := sha256.Sum256([]byte(owner + "/" + room + "/join/" + request))
			requestID := "rtc/" + hex.EncodeToString(key[:])
			matches := 0
			for _, entry := range usages {
				attrs := entry.(map[string]interface{})["attributes"].(map[string]interface{})
				if attrs["request_id"] == requestID {
					matches++
					if attrs["state"] == "held" || attrs["user_account_id"] != owner {
						t.Fatalf("stale usage owner/terminal mismatch %+v", attrs)
					}
				}
			}
			if matches != 1 {
				t.Fatalf("owner failover produced %d usage records", matches)
			}
		}
	}
	assertSettledUsage(c, original["user_account_id"].(string), room, pub.requestID, pendingRequest)
	// Rejoining membership can invalidate a newly acquired Olric lock as well.
	// Let that bounded lease window pass, then reconnect with fresh sessions;
	// no existing PeerConnection is promised transparent migration.
	time.Sleep(11 * time.Second)
	rtcE2ECheckPartitionOwners(t, nodes[0].cache, nodes[1].cache, nodes[2].cache)
	rejoined := peer(c, admin, room, frame)
	next := peer(a, admin, room, nil)
	rtcE2EAction(t, a, admin, "rtc_session", "subscribe", next.session, map[string]interface{}{"stream_id": rejoined.streams["video"]})
	waitSFUPackets(t, next, rejoined.streams["video"])
	// Rolling drain releases a currently owned room before SQL/Olric shutdown.
	rollingRoom := accessGroupsE2ECreateRecord(t, b.Client, b.URL, admin, "rtc_room", map[string]interface{}{"name": "rolling drain", "enable": true})
	rolling := peer(b, admin, rollingRoom, frame)
	rollingRow := row(c, "rtc_session", rolling.session)
	b.Process.stopProcess()
	rtcE2EAdvertisement(t, nodes[0].cache, rollingRow["node_id"].(string), "")
	drainedAt := time.Now()
	final := rtcE2EJoinAfterFailure(t, c, admin, rollingRoom)
	t.Logf("drain-to-readmission: %s", time.Since(drainedAt))
	finalRow := row(c, "rtc_session", final)
	if finalRow["node_key"] != resource.RTCNodeKey(fmt.Sprintf("127.0.0.1:%d", nodes[2].cache)) || finalRow["generation"] == rollingRow["generation"] {
		t.Fatalf("drain did not release room %+v", finalRow)
	}
	// A hard crash is reconciled even without a client joining that room.
	crashed := peer(c, admin, rollingRoom, frame)
	crashedRow := row(a, "rtc_session", crashed.session)
	_ = c.Process.stopWithSignal(syscall.SIGKILL) // cmd.Wait reports the intentional signal.
	time.Sleep(11 * time.Second)
	if row(a, "rtc_session", crashed.session)["state"] != "closed" {
		t.Fatal("crashed room did not settle without rejoin")
	}
	if row(a, "rtc_session", final)["state"] != "closed" {
		t.Fatal("pending session survived the crashed generation")
	}
	for kind, stream := range crashed.streams {
		if row(a, "rtc_stream", stream)["state"] != "closed" {
			t.Fatalf("crashed publisher retained %s stream", kind)
		}
	}
	assertSettledUsage(a, crashedRow["user_account_id"].(string), rollingRoom, crashed.requestID)
	fresh := rtcE2EJoinAfterFailure(t, a, admin, rollingRoom)
	freshRow := row(a, "rtc_session", fresh)
	if freshRow["node_key"] != resource.RTCNodeKey(fmt.Sprintf("127.0.0.1:%d", nodes[0].cache)) || freshRow["generation"] == crashedRow["generation"] {
		t.Fatal("hard-crash rejoin reused old generation")
	}
	rtcE2EAdvertisement(t, nodes[0].cache, crashedRow["node_id"].(string), "")
	rtcE2EAdvertisement(t, nodes[0].cache, freshRow["node_id"].(string), a.URL)
	if relay {
		// Replace the drained member at the same address while A serves media.
		source := peer(a, admin, rollingRoom, frame)
		b = start(1)
		waitForLLME2ECluster(t, a.Client, a.URL, b.URL, admin)
		viewer := peer(b, admin, rollingRoom, nil)
		for _, stream := range source.streams {
			rtcE2EAction(t, b, admin, "rtc_session", "subscribe", viewer.session, map[string]interface{}{"stream_id": stream})
			waitSFUPackets(t, viewer, stream)
		}
		old := row(b, "rtc_session", source.session)
		if old["generation"] != freshRow["generation"] {
			t.Fatal("replacement disrupted live owner")
		}
		// Drop only the disposable room's Olric lock. Membership, SQL and
		// both transports stay up. Renewal must restore coordination before
		// the existing local media deadline expires.
		rtcLoseRoomLock(t, nodes[0].cache, rollingRoom+":"+crashedRow["generation"].(string))
		for _, stream := range source.streams {
			waitSFUPackets(t, viewer, stream)
		}
		if row(b, "rtc_session", source.session)["generation"] != old["generation"] {
			t.Fatal("lock replacement changed generation")
		}
		restore := interrupt()
		down := time.Now()
		body, _ := json.Marshal(map[string]interface{}{"attributes": map[string]interface{}{"rtc_room_id": rollingRoom, "request_id": uuid.NewString()}})
		denied := davE2ERequest(bounded.Client, "POST", b.URL+"/action/rtc_room/join", admin, "application/json", string(body), nil)
		if denied.err != nil || denied.status < 400 {
			t.Fatalf("join during database loss: %d %v", denied.status, denied.err)
		}
		time.Sleep(time.Until(down.Add(11 * time.Second)))
		video, audio := viewer.count(source.streams["video"]), viewer.count(source.streams["audio"])
		time.Sleep(time.Second)
		if viewer.count(source.streams["video"]) != video || viewer.count(source.streams["audio"]) != audio {
			t.Fatal("media escaped expired database lease")
		}
		restore()
		recovered := rtcE2EJoinAfterFailure(t, b, admin, rollingRoom)
		if row(a, "rtc_session", recovered)["generation"] == old["generation"] {
			t.Fatal("database recovery reused expired generation")
		}
		t.Logf("database loss through fresh admission: %s", time.Since(down))
		until := time.Now().Add(12 * time.Second)
		for row(b, "rtc_session", source.session)["state"] != "closed" || row(b, "rtc_session", viewer.session)["state"] != "closed" {
			if time.Now().After(until) {
				t.Fatal("database outage left unsettled media")
			}
			time.Sleep(100 * time.Millisecond)
		}
		assertSettledUsage(b, old["user_account_id"].(string), rollingRoom, source.requestID, viewer.requestID)
		after := peer(b, admin, rollingRoom, frame)
		consumer := peer(a, admin, rollingRoom, nil)
		for _, stream := range after.streams {
			rtcE2EAction(t, a, admin, "rtc_session", "subscribe", consumer.session, map[string]interface{}{"stream_id": stream})
			waitSFUPackets(t, consumer, stream)
		}
	}
	c = a
	// Ownership is backend state even for administrators.
	owners := accessGroupsE2ERequestJSON(t, c.Client, "GET", c.URL+"/api/rtc_owner", admin, nil, 200).(map[string]interface{})["data"].([]interface{})
	ownerRef := owners[0].(map[string]interface{})["id"].(string)
	accessGroupsE2EAssertStatus(t, c.Client, "PATCH", c.URL+"/api/rtc_owner/"+ownerRef, admin, accessGroupsE2ERecordPayload("rtc_owner", ownerRef, map[string]interface{}{"generation": uuid.NewString()}), 403)
}

func rtcLoseRoomLock(t *testing.T, cache int, room string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := olric.NewClusterClientContext(ctx, []string{fmt.Sprintf("127.0.0.1:%d", cache)})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(ctx)
	locks, err := client.NewDMap("rtc-rooms")
	if err != nil {
		t.Fatal(err)
	}
	// A real rebalance can itself lose the key before this injection.
	// Observe it before and after the delete under the same five-second budget.
	present := func() string {
		for {
			if value, err := locks.Get(ctx, room); err == nil {
				token, err := value.String()
				if err != nil || token == "" {
					t.Fatal("invalid room lock", err)
				}
				return token
			}
			select {
			case <-ctx.Done():
				t.Fatal("room lock unavailable")
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	before := present()
	// ClusterDMap.Delete picks a random member and a forwarded delete
	// reports zero. Pipelines route commands to the partition owner.
	pipe, err := locks.Pipeline()
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()
	removed := pipe.Delete(ctx, room)
	if err = pipe.Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := removed.Result(); err != nil || n != 1 {
		t.Fatalf("room lock removal: %d %v", n, err)
	}
	if present() == before {
		t.Fatal("room lock was not replaced")
	}
}

// Membership/routing-table convergence can lag a process exit. Retry the same
// idempotent action while coordination is unavailable; do not bypass its policy.
func rtcE2EJoinAfterFailure(t *testing.T, f *daptinE2EFixture, token, room string) string {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	raw, _ := json.Marshal(map[string]interface{}{"attributes": map[string]interface{}{"rtc_room_id": room, "request_id": uuid.NewString()}})
	for {
		req, _ := http.NewRequest("POST", f.URL+"/action/rtc_room/join", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		response, e := f.Client.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		data, e := io.ReadAll(response.Body)
		response.Body.Close()
		if e != nil {
			t.Fatal(e)
		}
		if response.StatusCode == 200 {
			var value interface{}
			if json.Unmarshal(data, &value) != nil {
				t.Fatal("invalid join JSON")
			}
			if ref, ok := accessGroupsE2EFindString(value, "reference_id"); ok {
				return ref
			}
			t.Fatalf("missing join receipt %s", data)
		}
		if response.StatusCode != 503 || time.Now().After(deadline) {
			t.Fatalf("join after failure: HTTP %d %s\n%s", response.StatusCode, data, f.Process.logs.String())
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// Read the real coordination entry to prove TTL expiry and drain withdrawal,
// independently of room-generation checks at the HTTP surface.
// RoutingTable is forwarded to the coordinator. Check each member's own
// partitions too, since membership can converge before the routing push.
func rtcE2ECheckPartitionOwners(t *testing.T, ports ...int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	addresses := make([]string, len(ports))
	for i, port := range ports {
		addresses[i] = fmt.Sprintf("127.0.0.1:%d", port)
	}
	client, err := olric.NewClusterClientContext(ctx, addresses)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(ctx)
	routes, err := client.RoutingTable(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Collect all members' views under the same two-second deadline.
	// Serial dials add link RTTs and compare snapshots taken farther apart.
	snapshots := make([]stats.Stats, len(addresses))
	var reads errgroup.Group
	for i, addr := range addresses {
		reads.Go(func() error {
			local, err := client.Stats(ctx, addr)
			if err != nil {
				return fmt.Errorf("partition stats for %s: %w", addr, err)
			}
			snapshots[i] = local
			return nil
		})
	}
	if err := reads.Wait(); err != nil {
		t.Fatal(err)
	}
	owners := map[uint64]string{}
	for i, addr := range addresses {
		local := snapshots[i]
		for id, part := range local.Partitions {
			previous := false
			for _, member := range part.PreviousOwners {
				if member.ID == local.Member.ID {
					previous = true
					break
				}
			}
			if previous {
				continue
			}
			if other := owners[uint64(id)]; other != "" {
				t.Fatalf("partition %d has two live primary owners after rejoin: %s and %s", id, other, addr)
			}
			owners[uint64(id)] = addr
		}
	}
	for id, route := range routes {
		want := route.PrimaryOwners
		if len(want) == 0 || owners[uint64(id)] != want[len(want)-1] {
			t.Fatalf("partition %d local owner %q disagrees with coordinator %v", id, owners[uint64(id)], want)
		}
	}
}

func rtcE2EAdvertisement(t *testing.T, cache int, runtime, endpoint string) {
	t.Helper()
	client, err := olric.NewClusterClient([]string{fmt.Sprintf("127.0.0.1:%d", cache)}, olric.WithRoutingTableFetchInterval(100*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		client.Close(ctx)
	}()
	ads, err := client.NewDMap("rtc-nodes")
	if err != nil {
		t.Fatal(err)
	}
	rawClient := redis.NewClient(&redis.Options{Addr: fmt.Sprintf("127.0.0.1:%d", cache), DialTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second, MaxRetries: -1})
	defer rawClient.Close()
	// Membership/routing convergence after a crash uses the same bounded
	// recovery window as rtcE2EJoinAfterFailure; each lookup still has 1s timeout.
	deadline := time.Now().Add(15 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		value, readErr := ads.Get(ctx, runtime)
		cancel()
		if endpoint == "" {
			// Verify the wire-level absence code: Olric's standalone client loses the
			// sentinel unless an embedded service has initialized its error registry.
			wireCtx, wireCancel := context.WithTimeout(context.Background(), time.Second)
			wireErr := rawClient.Do(wireCtx, "dm.get", "rtc-nodes", runtime).Err()
			wireCancel()
			var protocolErr redis.Error
			if errors.As(wireErr, &protocolErr) && (strings.HasPrefix(protocolErr.Error(), "KEYNOTFOUND ") || strings.HasPrefix(protocolErr.Error(), "DMAPNOTFOUND ")) {
				return
			}
		}
		if readErr == nil && endpoint == "" {
			raw, err := value.Byte()
			if err != nil {
				t.Fatal(err)
			}
			var ad map[string]interface{}
			if json.Unmarshal(raw, &ad) == nil && ad["runtime"] == runtime {
				if until, ok := ad["until"].(float64); ok && until <= float64(time.Now().UnixMilli()) {
					return
				}
			}
		}
		if readErr == nil && endpoint != "" {
			raw, err := value.Byte()
			if err != nil {
				t.Fatal(err)
			}
			var ad map[string]interface{}
			if json.Unmarshal(raw, &ad) != nil || ad["runtime"] != runtime || ad["until"].(float64) <= float64(time.Now().UnixMilli()) {
				t.Fatal("invalid advertised endpoint", string(raw))
			}
			if ad["endpoint"] == endpoint {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("advertisement %s expected endpoint %q: %v", runtime, endpoint, readErr)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
