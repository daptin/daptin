package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/resource"
	"github.com/daptin/daptin/server/rtc"
	"github.com/gorilla/websocket"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
)

func phase7Grants(t *testing.T, f *daptinE2EFixture, admin string, tables []string, actions [][2]string) {
	t.Helper()
	for _, table := range tables {
		id := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "world", "table_name", table)
		accessGroupsE2EAssertStatus(t, f.Client, "PATCH", f.URL+"/api/world/"+id, admin, accessGroupsE2ERecordPayload("world", id, map[string]interface{}{"permission": int64(auth.GuestCRUD | auth.GuestExecute)}), 200)
	}
	for _, spec := range actions {
		id := accessGroupsE2EFindActionID(t, f.Client, f.URL, admin, spec[0], spec[1])
		accessGroupsE2EAssertStatus(t, f.Client, "PATCH", f.URL+"/api/action/"+id, admin, accessGroupsE2ERecordPayload("action", id, map[string]interface{}{"permission": int64(auth.UserCRUD | auth.UserExecute | auth.GuestExecute)}), 200)
	}
}
func rtcApplyConfig(t *testing.T, f *daptinE2EFixture, admin string, config interface{}) {
	t.Helper()
	raw, _ := json.Marshal(config)
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.config", string(raw))
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.enabled", "true")
	rtcWaitConfiguration(t, f, admin)
}
func rtcWaitConfiguration(t *testing.T, f *daptinE2EFixture, admin string) map[string]interface{} {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		stats := transportE2EGetJSON(t, f.Client, f.URL+"/statistics", admin).(map[string]interface{})
		status := stats["rtc"].(map[string]interface{})
		switch status["state"] {
		case "rejected", "failed", "unavailable", "stopping":
			t.Fatalf("RTC configuration application failed: %v", status)
		}
		if status["state"] == "applied" && status["desired_revision"] == status["applied_revision"] && status["ready"] == true {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("RTC configuration application timeout: %v", status)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
func TestRTCDirectConsentFileHarnessAndMeteringRealE2E(t *testing.T) {
	requireRealE2E(t)
	peerBinary := phase7PeerHarnessBinary(t)
	f := startDaptinE2E(t, transportE2EDaptinOptions{})
	admin := f.SignupAdmin(t)
	firstUser := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "direct-first")
	member := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "direct-peer")
	room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "rtc_room", map[string]interface{}{"name": "direct devices", "enable": true, "permission": int64(auth.UserCRUD | auth.UserExecute | auth.GuestExecute | auth.GuestRefer | auth.GuestPeek | auth.GuestRead)})
	rtcApplyConfig(t, f, admin, map[string]interface{}{"udp_address": "127.0.0.1:0", "session_seconds": 180, "setup_seconds": 60, "p2p_rooms": []string{room}})
	phase7Grants(t, f, admin, []string{"rtc_room", "rtc_session", "rtc_peer", "usergroup"}, [][2]string{{"rtc_room", "join"}, {"rtc_session", "connect"}, {"rtc_session", "disconnect"}, {"rtc_session", "share"}, {"rtc_session", "close"}})
	accessGroupsE2EAssertStatus(t, f.Client, "PATCH", f.URL+"/api/rtc_room/"+room, admin, accessGroupsE2ERecordPayload("rtc_room", room, map[string]interface{}{"permission": int64(auth.UserCRUD | auth.UserExecute | auth.GuestExecute | auth.GuestRefer | auth.GuestPeek | auth.GuestRead)}), 200)
	group := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "usergroup", "name", "users")
	accessGroupsE2EAssertStatus(t, f.Client, "PATCH", f.URL+"/api/usergroup/"+group, admin, accessGroupsE2ERecordPayload("usergroup", group, map[string]interface{}{"permission": int64(auth.UserCRUD | auth.GuestPeek | auth.GuestRead | auth.GuestRefer)}), 200)
	a := rtcE2EAction(t, f, firstUser, "rtc_room", "join", room, map[string]interface{}{"request_id": "direct-a"})
	b := rtcE2EAction(t, f, member, "rtc_room", "join", room, map[string]interface{}{"request_id": "direct-b"})
	// A room grant and a known reference do not grant access to a private session.
	accessGroupsE2EAssertStatus(t, f.Client, "POST", f.URL+"/action/rtc_session/connect", member, map[string]interface{}{"attributes": map[string]interface{}{"rtc_session_id": b, "target_id": a}}, 403)
	rtcE2EAction(t, f, firstUser, "rtc_session", "share", a, map[string]interface{}{"group_id": group, "enable": true})
	rtcE2EAction(t, f, member, "rtc_session", "share", b, map[string]interface{}{"group_id": group, "enable": true})
	rtcE2EAction(t, f, firstUser, "rtc_session", "connect", a, map[string]interface{}{"target_id": b})
	// No reverse consent: a real signaling channel may not deliver an SDP offer.
	denied := rtcE2EAction(t, f, firstUser, "rtc_room", "join", room, map[string]interface{}{"request_id": "unilateral"})
	rtcE2EAction(t, f, firstUser, "rtc_session", "share", denied, map[string]interface{}{"group_id": group, "enable": true})
	rtcE2EAction(t, f, firstUser, "rtc_session", "connect", denied, map[string]interface{}{"target_id": b})
	ws, _, e := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(f.URL, "http")+"/rtc/sessions/"+denied+"/signal", http.Header{"Authorization": {"Bearer " + firstUser}})
	if e != nil {
		t.Fatal(e)
	}
	var ready rtc.Message
	if e = ws.ReadJSON(&ready); e != nil || ready.Topology != "p2p" {
		t.Fatalf("direct ready %+v %v", ready, e)
	}
	pc, e := webrtc.NewPeerConnection(webrtc.Configuration{})
	if e != nil {
		t.Fatal(e)
	}
	pc.CreateDataChannel("file", nil)
	offer, e := pc.CreateOffer(nil)
	pc.Close()
	if e != nil {
		t.Fatal(e)
	}
	ws.WriteJSON(rtc.Message{Version: 1, Type: "offer", Target: b, Revision: 1, SDP: offer.SDP})
	ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	if e = ws.ReadJSON(&ready); e == nil {
		t.Fatal("unilateral signaling remained open")
	}
	ws.Close()
	rtcE2EAction(t, f, member, "rtc_session", "connect", b, map[string]interface{}{"target_id": a})
	// The published deterministic peer harness runs two distinct accounts.
	payloadSize := phase7PeerFiles(t, peerBinary, f, f, firstUser, member, a, b)
	// Revoking a persisted metadata grant tears down signaling on both ends.
	ra := rtcE2EAction(t, f, firstUser, "rtc_room", "join", room, map[string]interface{}{"request_id": "revocation-a"})
	rb := rtcE2EAction(t, f, member, "rtc_room", "join", room, map[string]interface{}{"request_id": "revocation-b"})
	for _, x := range []struct{ token, id string }{{firstUser, ra}, {member, rb}} {
		rtcE2EAction(t, f, x.token, "rtc_session", "share", x.id, map[string]interface{}{"group_id": group, "enable": true})
	}
	for _, x := range []struct{ token, id, peer string }{{firstUser, ra, rb}, {member, rb, ra}} {
		rtcE2EAction(t, f, x.token, "rtc_session", "connect", x.id, map[string]interface{}{"target_id": x.peer})
	}
	attach := func(token, id string) *websocket.Conn {
		t.Helper()
		conn, _, e := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(f.URL, "http")+"/rtc/sessions/"+id+"/signal", http.Header{"Authorization": {"Bearer " + token}})
		if e != nil {
			t.Fatal(e)
		}
		var m rtc.Message
		conn.SetReadDeadline(time.Now().Add(6 * time.Second))
		if e = conn.ReadJSON(&m); e != nil || m.Type != "ready" {
			t.Fatalf("ready %v %+v", e, m)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	wa, wb := attach(firstUser, ra), attach(member, rb)
	for _, conn := range []*websocket.Conn{wa, wb} {
		var m rtc.Message
		if e = conn.ReadJSON(&m); e != nil || m.Type != "peer_ready" {
			t.Fatalf("peer readiness %v %+v", e, m)
		}
	}
	rtcE2EAction(t, f, member, "rtc_session", "share", rb, map[string]interface{}{"group_id": group, "enable": false})
	for _, conn := range []*websocket.Conn{wa, wb} {
		conn.SetReadDeadline(time.Now().Add(6 * time.Second))
		var m rtc.Message
		if e = conn.ReadJSON(&m); e == nil {
			t.Fatal("revoked peer kept signaling")
		}
	}
	// P2P media capture and server-bound DataChannels are explicitly unavailable.
	accessGroupsE2EAssertStatus(t, f.Client, "POST", f.URL+"/action/rtc_session/snapshot", admin, map[string]interface{}{"attributes": map[string]interface{}{"rtc_session_id": a, "request_id": "opaque-capture"}}, 400)
	deadline := time.Now().Add(8 * time.Second)
	for {
		row := accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/rtc_session/"+a, admin, nil, 200)
		state, _ := accessGroupsE2EFindString(row, "state")
		if state == "closed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("direct session did not settle")
		}
		time.Sleep(50 * time.Millisecond)
	}
	usage := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/api_usage?page[size]=200", admin, nil, 200))
	count := 0
	for _, v := range usage {
		attrs := v.(map[string]interface{})["attributes"].(map[string]interface{})
		var measures map[string]interface{}
		raw, _ := json.Marshal(attrs["measures"])
		if s, ok := attrs["measures"].(string); ok {
			raw = []byte(s)
		}
		_ = json.Unmarshal(raw, &measures)
		if _, ok := measures["rtc_signal_bytes"]; ok {
			count++
			if measures["rtc_bytes"] != nil || measures["rtc_seconds"] != nil {
				t.Fatal("opaque traffic mislabeled as observed server media")
			}
			if measures["rtc_signal_bytes"].(float64) >= float64(payloadSize) {
				t.Fatal("server claimed to meter direct file payload")
			}
		}
	}
	if count < 2 {
		t.Fatal("direct signaling usage missing")
	}
}

func TestRTPCameraSourceSnapshotTranscriptionAndHarnessRealE2E(t *testing.T) {
	requireRealE2E(t)
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		transportE2EWriteJSON(w, map[string]interface{}{"text": "source microphone transcript"})
	}))
	defer upstream.Close()
	f := startDaptinE2E(t, transportE2EDaptinOptions{})
	admin := f.SignupAdmin(t)
	room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "rtc_room", map[string]interface{}{"name": "RTP camera", "enable": true})
	address := func() string {
		conn, e := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
		if e != nil {
			t.Fatal(e)
		}
		addr := conn.LocalAddr().String()
		conn.Close()
		return addr
	}
	videoAddress, audioAddress := address(), address()
	createLLME2ECatalog(t, f.Client, f.URL, admin, llmE2ECatalog{name: "source-transcriber", upstreamURL: upstream.URL, apiKey: "fixture", upstreamModel: "stt", operations: []string{"audio_transcription"}, maxConcurrency: 4})
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "media.config", `{"transcription_model":"source-transcriber"}`)
	// Media model bindings remain startup-loaded; this restart is independent of RTC.
	transportE2EPostJSON(t, f.Client, f.URL+"/action/world/restart_daptin", admin, map[string]interface{}{"attributes": map[string]interface{}{}})
	waitForAdminRestart(t, f.Client, f.URL)
	rtcApplyConfig(t, f, admin, map[string]interface{}{"udp_address": "127.0.0.1:0", "session_seconds": 120, "setup_seconds": 30, "rtp_sources": map[string]interface{}{"camera": map[string]interface{}{"listen": videoAddress, "peers": []string{"127.0.0.1/32"}, "kind": "video", "ssrc": 73, "payload_type": 96}, "microphone": map[string]interface{}{"listen": audioAddress, "peers": []string{"127.0.0.1/32"}, "kind": "audio", "ssrc": 74, "payload_type": 111}}})
	source := func(key string) string {
		return accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "rtc_src", map[string]interface{}{"name": key, "source_key": key, "rtc_room_id": room, "enable": true})
	}
	invalid := source("unconfigured")
	accessGroupsE2EAssertStatus(t, f.Client, "POST", f.URL+"/action/rtc_src/start", admin, map[string]interface{}{"attributes": map[string]interface{}{"rtc_src_id": invalid, "request_id": "denied"}}, 400)
	// Denied work did not bind even the configured camera endpoint.
	addr, _ := net.ResolveUDPAddr("udp", videoAddress)
	probe, e := net.ListenUDP("udp", addr)
	if e != nil {
		t.Fatalf("denied source bound a socket: %v", e)
	}
	probe.Close()
	camera, microphone := source("camera"), source("microphone")
	blocked := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "blocked-source")
	phase7Grants(t, f, admin, []string{"rtc_src", "rtc_room", "rtc_session", "rtc_stream"}, [][2]string{{"rtc_src", "start"}, {"rtc_src", "stop"}})
	for _, x := range [][2]string{{"rtc_src", camera}, {"rtc_room", room}} {
		accessGroupsE2EAssertStatus(t, f.Client, "PATCH", f.URL+"/api/"+x[0]+"/"+x[1], admin, accessGroupsE2ERecordPayload(x[0], x[1], map[string]interface{}{"permission": int64(auth.UserCRUD | auth.UserExecute | auth.GuestRead | auth.GuestPeek | auth.GuestRefer | auth.GuestExecute)}), 200)
	}
	joinAction := accessGroupsE2EFindActionID(t, f.Client, f.URL, admin, "rtc_room", "join")
	accessGroupsE2EAssertStatus(t, f.Client, "PATCH", f.URL+"/api/action/"+joinAction, admin, accessGroupsE2ERecordPayload("action", joinAction, map[string]interface{}{"permission": int64(auth.UserCRUD | auth.UserExecute)}), 200)
	accessGroupsE2EAssertStatus(t, f.Client, "POST", f.URL+"/action/rtc_src/start", blocked, map[string]interface{}{"attributes": map[string]interface{}{"rtc_src_id": camera, "request_id": "no-join-entitlement"}}, 403)
	probe, e = net.ListenUDP("udp", addr)
	if e != nil {
		t.Fatal("action-denied source opened its listener")
	}
	probe.Close()
	if calls.Load() != 0 {
		t.Fatal("source denial reached a provider")
	}

	// Later outcome failure rolls back desired source work before any listener.
	world := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "world", "table_name", "rtc_src")
	definition, _ := json.Marshal(map[string]interface{}{"Name": "source_abort", "OnType": "rtc_src", "InstanceOptional": true, "OutFields": []interface{}{map[string]interface{}{"Type": "rtc_src.start", "Method": "EXECUTE", "Attributes": map[string]interface{}{"subject": map[string]interface{}{"reference_id": camera}, "request_id": "rolled-back"}}, map[string]interface{}{"Type": "missing.source.performer", "Method": "EXECUTE", "Attributes": map[string]interface{}{}}}})
	accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "action", map[string]interface{}{"action_name": "source_abort", "label": "Source rollback fixture", "world_id": world, "instance_optional": true, "action_schema": string(definition)})
	accessGroupsE2EAssertStatus(t, f.Client, "POST", f.URL+"/action/rtc_src/source_abort", admin, map[string]interface{}{"attributes": map[string]interface{}{}}, 503)
	rows := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/rtc_session", admin, nil, 200))
	if len(rows) != 0 {
		t.Fatal("uncommitted source admission escaped the action")
	}
	probe, e = net.ListenUDP("udp", addr)
	if e != nil {
		t.Fatal("rolled-back source opened a listener")
	}
	probe.Close()
	startAs := func(token, ref, key string) (string, string) {
		v := transportE2EPostJSON(t, f.Client, f.URL+"/action/rtc_src/start", token, map[string]interface{}{"attributes": map[string]interface{}{"rtc_src_id": ref, "request_id": key}})
		sid, ok := accessGroupsE2EFindString(v, "session_id")
		stream, sok := accessGroupsE2EFindString(v, "stream_id")
		if !ok || !sok {
			t.Fatalf("source receipt %+v", v)
		}
		return sid, stream
	}
	session, video := startAs(admin, camera, "camera-1")
	again, _ := startAs(admin, camera, "camera-1")
	if again != session {
		t.Fatal("source retry created a second producer")
	}
	// Source sessions cannot be claimed by native signaling clients.
	hijack, deniedResponse, hijackErr := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(f.URL, "http")+"/rtc/sessions/"+session+"/signal", http.Header{"Authorization": {"Bearer " + admin}})
	if hijack != nil {
		hijack.Close()
		t.Fatal("native signaling claimed a source producer")
	}
	if hijackErr == nil || deniedResponse == nil || deniedResponse.StatusCode != 409 {
		t.Fatalf("source signaling guard %v %v", deniedResponse, hijackErr)
	}
	deniedResponse.Body.Close()
	// The resource owner is admin, but the admitted producer is this account.
	phase7Grants(t, f, admin, nil, [][2]string{{"rtc_room", "join"}, {"rtc_session", "publish"}, {"rtc_session", "close"}, {"rtc_stream", "transcribe"}})
	accessGroupsE2EAssertStatus(t, f.Client, "PATCH", f.URL+"/api/rtc_src/"+microphone, admin, accessGroupsE2ERecordPayload("rtc_src", microphone, map[string]interface{}{"permission": int64(auth.UserCRUD | auth.UserExecute | auth.GuestRead | auth.GuestPeek | auth.GuestRefer | auth.GuestExecute)}), 200)
	audioSession, audio := startAs(blocked, microphone, "mic-1")
	operator := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", "blocked-source@test.local")
	audioRow := accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/rtc_session/"+audioSession, admin, nil, 200)
	if owner, _ := accessGroupsE2EFindString(audioRow, "user_account_id"); owner != operator {
		t.Fatal("source admission selected the resource owner instead of the active account")
	}
	accessGroupsE2EAssertStatus(t, f.Client, "POST", f.URL+"/action/rtc_stream/transcribe", blocked, map[string]interface{}{"attributes": map[string]interface{}{"rtc_stream_id": audio, "request_id": "model-denied"}}, 403)
	if calls.Load() != 0 {
		t.Fatal("source execution grant bypassed model permission")
	}

	ivf := mediaFixtureBytes(t, "ivf")
	size := int(binary.LittleEndian.Uint32(ivf[32:36]))
	frame := ivf[44 : 44+size]
	stop := make(chan struct{})
	defer close(stop)
	sendRTP := func(address string, ssrc uint32, pt uint8, clock uint32, payload []byte, period time.Duration) {
		remote, _ := net.ResolveUDPAddr("udp", address)
		conn, e := net.DialUDP("udp", nil, remote)
		if e != nil {
			t.Fatal(e)
		}
		go func() {
			defer conn.Close()
			ticker := time.NewTicker(period)
			defer ticker.Stop()
			seq := uint16(1)
			stamp := uint32(1)
			for {
				select {
				case <-stop:
					return
				case <-ticker.C:
					packet := rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: pt, SSRC: ssrc, SequenceNumber: seq, Timestamp: stamp, Marker: true}, Payload: payload}
					raw, _ := packet.Marshal()
					conn.Write(raw)
					seq++
					stamp += clock
				}
			}
		}()
	}
	chunks := (&codecs.VP8Payloader{}).Payload(1200, frame)
	if len(chunks) != 1 {
		t.Fatal("unexpected camera fixture fragmentation")
	}
	sendRTP(videoAddress, 73, 96, 9000, chunks[0], 100*time.Millisecond)
	sendRTP(audioAddress, 74, 111, 960, []byte{0xf8, 0xff, 0xfe}, 20*time.Millisecond)
	viewer := newSFUE2EPeer(t, f, admin, room, nil)
	rtcE2EAction(t, f, admin, "rtc_session", "subscribe", viewer.session, map[string]interface{}{"stream_id": video})
	waitSFUPackets(t, viewer, video)
	report := mediaHarness(t, f, admin, "run", "rtc_stream", "snapshot", video, "source-snapshot")
	if report["state"] != "completed" {
		t.Fatalf("source snapshot %+v", report)
	}
	transcript := mediaHarness(t, f, admin, "run", "rtc_stream", "transcribe", audio, "source-transcript", "--contains", "source microphone transcript")
	if transcript["state"] != "completed" || calls.Load() != 1 {
		t.Fatalf("source transcription %+v calls %d", transcript, calls.Load())
	}
	// Disable through normal CRUD; revalidation stops the producer and socket.
	accessGroupsE2EAssertStatus(t, f.Client, "PATCH", f.URL+"/api/rtc_src/"+camera, admin, accessGroupsE2ERecordPayload("rtc_src", camera, map[string]interface{}{"enable": false}), 200)
	end := time.Now().Add(8 * time.Second)
	for {
		v := accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/rtc_session/"+session, admin, nil, 200)
		state, _ := accessGroupsE2EFindString(v, "state")
		if state == "closed" {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("source revocation did not close producer\n%s", f.Process.logs.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
	probe, e = net.ListenUDP("udp", addr)
	if e != nil {
		t.Fatal("source listener survived revocation")
	}
	probe.Close()
	mediaHarness(t, f, blocked, "rtc", "rtc_src", "stop", microphone)
	deadlineUsage := time.Now().Add(6 * time.Second)
	for {
		v := accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/rtc_session/"+audioSession, admin, nil, 200)
		state, _ := accessGroupsE2EFindString(v, "state")
		if state == "closed" {
			break
		}
		if time.Now().After(deadlineUsage) {
			t.Fatal("source stop did not settle producer")
		}
		time.Sleep(100 * time.Millisecond)
	}
	usages := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/api_usage?page[size]=200", admin, nil, 200))
	found := false
	for _, v := range usages {
		attrs := v.(map[string]interface{})["attributes"].(map[string]interface{})
		if attrs["request_type"] == "rtc_session" && attrs["user_account_id"] == operator {
			found = true
			if attrs["state"] != "completed" {
				t.Fatalf("source usage was not completed under its account: %+v", attrs)
			}
		}
	}
	if !found {
		t.Fatal("source account metering missing")
	}

}

func phase7PeerHarnessBinary(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "peer")
	if out, e := exec.Command("go", "build", "-o", binary, "./examples/webrtc/peer").CombinedOutput(); e != nil {
		t.Fatalf("build peer harness %v %s", e, out)
	}
	return binary
}

func phase7PeerFiles(t *testing.T, binary string, first, second *daptinE2EFixture, firstToken, secondToken, a, b string) int {
	t.Helper()
	payload := bytes.Repeat([]byte("peer evidence\n"), 8192)
	input := filepath.Join(t.TempDir(), "send.bin")
	output := filepath.Join(t.TempDir(), "received.bin")
	if e := os.WriteFile(input, payload, 0600); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	send := exec.CommandContext(ctx, binary, "-session", a, "-peer", b, "-file", input)
	send.Env = append(os.Environ(), "DAPTIN_URL="+first.URL, "DAPTIN_TOKEN="+firstToken)
	receive := exec.CommandContext(ctx, binary, "-session", b, "-peer", a, "-out", output)
	receive.Env = append(os.Environ(), "DAPTIN_URL="+second.URL, "DAPTIN_TOKEN="+secondToken)
	type result struct {
		data []byte
		err  error
	}
	results := make(chan result, 2)
	for _, command := range []*exec.Cmd{send, receive} {
		go func(c *exec.Cmd) { out, e := c.CombinedOutput(); results <- result{out, e} }(command)
	}
	for i := 0; i < 2; i++ {
		r := <-results
		if r.err != nil || !bytes.Contains(r.data, []byte(`"type":"peer.file"`)) {
			t.Fatalf("peer harness %v %s\n%s", r.err, r.data, first.Process.logs.String()+second.Process.logs.String())
		}
	}
	got, e := os.ReadFile(output)
	if e != nil || !bytes.Equal(got, payload) {
		t.Fatalf("peer file mismatch %v", e)
	}

	return len(payload)
}

func TestRTCPhase7OwnerRoutingAndHarnessRealE2E(t *testing.T) {
	requireRealE2E(t)
	if os.Getenv("DAPTIN_E2E_MAIL_POSTGRES_BIN") == "" {
		t.Skip("private PostgreSQL required for multi-node adapters")
	}
	peerBinary := phase7PeerHarnessBinary(t)
	options := mailProtocolDatabase(t)
	startA, startB := transportE2EClusterStarter(t, options)
	t.Setenv("DAPTIN_RTC_NODE", "ignored-stale-node")
	a := startA()
	admin := a.SignupAdmin(t)
	room := accessGroupsE2ECreateRecord(t, a.Client, a.URL, admin, "rtc_room", map[string]interface{}{"name": "cluster direct", "enable": true})
	sourceRoom := accessGroupsE2ECreateRecord(t, a.Client, a.URL, admin, "rtc_room", map[string]interface{}{"name": "cluster source", "enable": true})
	b := startB()
	waitForLLME2ECluster(t, a.Client, a.URL, b.URL, admin)
	socket, e := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if e != nil {
		t.Fatal(e)
	}
	address := socket.LocalAddr().String()
	socket.Close()
	config := map[string]interface{}{"udp_address": "127.0.0.1:0", "p2p_rooms": []string{room}, "session_seconds": 180, "setup_seconds": 60, "rtp_sources": map[string]interface{}{"cluster-camera": map[string]interface{}{"listen": address, "peers": []string{"127.0.0.1/32"}, "kind": "video", "ssrc": 91, "payload_type": 96}}}
	mediaHarness(t, a, admin, "config", "--endpoint", a.URL)
	mediaHarness(t, b, admin, "config", "--endpoint", b.URL)
	rtcApplyConfig(t, a, admin, config)
	rtcWaitConfiguration(t, b, admin)
	first := rtcE2EAction(t, a, admin, "rtc_room", "join", room, map[string]interface{}{"request_id": "cluster-peer-a"})
	second := rtcE2EAction(t, b, admin, "rtc_room", "join", room, map[string]interface{}{"request_id": "cluster-peer-b"})
	rtcE2EAction(t, b, admin, "rtc_session", "connect", first, map[string]interface{}{"target_id": second})
	rtcE2EAction(t, a, admin, "rtc_session", "connect", second, map[string]interface{}{"target_id": first})
	phase7PeerFiles(t, peerBinary, b, a, admin, admin, first, second)
	// A native subscriber pins the room on A; source.start entering B commits
	// ordinary desired resources that A reconciles before opening its listener.
	viewer := newSFUE2EPeer(t, a, admin, sourceRoom, nil)
	src := accessGroupsE2ECreateRecord(t, a.Client, a.URL, admin, "rtc_src", map[string]interface{}{"name": "cluster camera", "enable": true, "source_key": "cluster-camera", "rtc_room_id": sourceRoom})
	response := transportE2EPostJSON(t, b.Client, b.URL+"/action/rtc_src/start", admin, map[string]interface{}{"attributes": map[string]interface{}{"rtc_src_id": src, "request_id": "remote-camera"}})
	session, ok := accessGroupsE2EFindString(response, "session_id")
	stream, sok := accessGroupsE2EFindString(response, "stream_id")
	if !ok || !sok {
		t.Fatalf("remote source receipt %+v", response)
	}
	record := accessGroupsE2ERequestJSON(t, b.Client, "GET", b.URL+"/api/rtc_session/"+session, admin, nil, 200)
	node, _ := accessGroupsE2EFindString(record, "node_key")
	if node != resource.RTCNodeKey(rtcE2ELocalMember(t, a, admin)) {
		t.Fatalf("source attached on %q", node)
	}
	ivf := mediaFixtureBytes(t, "ivf")
	size := int(binary.LittleEndian.Uint32(ivf[32:36]))
	chunks := (&codecs.VP8Payloader{}).Payload(1200, ivf[44:44+size])
	if len(chunks) != 1 {
		t.Fatal("unexpected frame fragmentation")
	}
	remote, _ := net.ResolveUDPAddr("udp", address)
	conn, e := net.DialUDP("udp", nil, remote)
	if e != nil {
		t.Fatal(e)
	}
	defer conn.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		seq := uint16(1)
		stamp := uint32(1)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				packet := rtp.Packet{Header: rtp.Header{Version: 2, SSRC: 91, PayloadType: 96, SequenceNumber: seq, Timestamp: stamp, Marker: true}, Payload: chunks[0]}
				raw, _ := packet.Marshal()
				conn.Write(raw)
				seq++
				stamp += 9000
			}
		}
	}()
	rtcE2EAction(t, b, admin, "rtc_session", "subscribe", viewer.session, map[string]interface{}{"stream_id": stream})
	waitSFUPackets(t, viewer, stream)
	report := mediaHarness(t, b, admin, "run", "rtc_stream", "snapshot", stream, "remote-source-snapshot")
	if report["state"] != "completed" {
		t.Fatalf("remote source workflow %+v", report)
	}
	mediaHarness(t, b, admin, "rtc", "rtc_src", "stop", src)
}
