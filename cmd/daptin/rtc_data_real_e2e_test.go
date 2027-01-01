package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
	"github.com/google/uuid"
	"github.com/pion/webrtc/v4"
)

type dataE2EChannel struct {
	dc       *webrtc.DataChannel
	messages chan webrtc.DataChannelMessage
	closed   chan struct{}
}

func openDataE2E(t *testing.T, p *sfuE2EPeer, ref string, init *webrtc.DataChannelInit) *dataE2EChannel {
	t.Helper()
	dc, err := p.pc.CreateDataChannel("rtc/"+ref, init)
	if err != nil {
		t.Fatal(err)
	}
	d := &dataE2EChannel{dc: dc, messages: make(chan webrtc.DataChannelMessage, 512), closed: make(chan struct{})}
	opened := make(chan struct{})
	dc.OnOpen(func() { close(opened) })
	dc.OnClose(func() { close(d.closed) })
	dc.OnMessage(func(m webrtc.DataChannelMessage) {
		m.Data = bytes.Clone(m.Data)
		select {
		case d.messages <- m:
		default:
		}
	})
	select {
	case <-opened:
	case <-time.After(5 * time.Second):
		t.Fatal("application channel did not open")
	}
	d.next(t, "ready")
	return d
}
func (d *dataE2EChannel) send(t *testing.T, frame map[string]interface{}) {
	t.Helper()
	raw, _ := json.Marshal(frame)
	if err := d.dc.SendText(string(raw)); err != nil {
		t.Fatal(err)
	}
}
func (d *dataE2EChannel) next(t *testing.T, kind string) map[string]interface{} {
	t.Helper()
	select {
	case m := <-d.messages:
		if !m.IsString {
			t.Fatal("expected control frame")
		}
		var v map[string]interface{}
		if err := json.Unmarshal(m.Data, &v); err != nil {
			t.Fatal(err)
		}
		if v["type"] != kind {
			t.Fatalf("want %s, got %s", kind, m.Data)
		}
		return v
	case <-time.After(6 * time.Second):
		t.Fatalf("timed out waiting for %s", kind)
	}
	return nil
}
func dataE2EChunk(file string, seq int, body []byte) []byte {
	data := make([]byte, 21+len(body))
	data[0] = 1
	id := uuid.MustParse(file)
	copy(data[1:17], id[:])
	binary.BigEndian.PutUint32(data[17:21], uint32(seq))
	copy(data[21:], body)
	return data
}

// A deterministic harness uses HTTP admission and real SCTP messages without an agent.
func TestRTCApplicationDataFilesAndHarnessRealE2E(t *testing.T) {
	requireRealE2E(t)
	f := startDaptinE2E(t, transportE2EDaptinOptions{schema: `
EnableGraphQL: true
Tables:
  - TableName: document
    Columns:
      - Name: document_content
        IsForeignKey: true
        ForeignKeyData: {DataSource: cloud_store, Namespace: rtc-files, KeyName: evidence}
`})
	admin := f.SignupAdmin(t)
	member := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "data-member")
	root := t.TempDir()
	accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "cloud_store", map[string]interface{}{"name": "rtc-files", "store_type": "local", "store_provider": "local", "root_path": root, "store_parameters": "{}"})
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.config", `{"udp_address":"127.0.0.1:0","session_seconds":300,"setup_seconds":30}`)
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.enabled", "true")
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "graphql.enable", "true")
	transportE2EPostJSON(t, f.Client, f.URL+"/action/world/restart_daptin", admin, map[string]interface{}{"attributes": map[string]interface{}{}})
	waitForAdminRestart(t, f.Client, f.URL)
	permission := func(table, id string, p auth.AuthPermission) {
		t.Helper()
		accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/"+table+"/"+id, admin, accessGroupsE2ERecordPayload(table, id, map[string]interface{}{"permission": int64(p)}), http.StatusOK)
	}
	for _, table := range []string{"rtc_room", "rtc_session", "rtc_chan", "rtc_link", "rtc_file", "rtc_stream", "document"} {
		permission("world", accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "world", "table_name", table), auth.GuestCRUD|auth.GuestExecute)
	}
	for _, spec := range [][2]string{{"rtc_room", "join"}, {"rtc_session", "bind"}, {"rtc_link", "unbind"}, {"rtc_session", "send_file"}, {"rtc_file", "cancel"}} {
		permission("action", accessGroupsE2EFindActionID(t, f.Client, f.URL, admin, spec[0], spec[1]), auth.UserCRUD|auth.UserExecute|auth.GuestExecute)
	}
	shared := auth.UserCRUD | auth.UserExecute | auth.GuestRead | auth.GuestPeek | auth.GuestRefer | auth.GuestExecute
	room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "rtc_room", map[string]interface{}{"name": "application harness", "enable": true})
	permission("rtc_room", room, shared)
	a := newSFUE2EPeer(t, f, admin, room, nil)
	b := newSFUE2EPeer(t, f, member, room, nil)
	channel := func(kind string, attrs map[string]interface{}) string {
		t.Helper()
		attrs["name"] = kind
		attrs["kind"] = kind
		attrs["enable"] = true
		if _, set := attrs["ordered"]; !set {
			attrs["ordered"] = true
		}
		attrs["rtc_room_id"] = room
		return accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "rtc_chan", attrs)
	}
	chat := channel("room", map[string]interface{}{})
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, f.URL+"/action/rtc_session/bind", member, map[string]interface{}{"attributes": map[string]interface{}{"rtc_session_id": b.session, "channel_id": chat}}, http.StatusForbidden)
	permission("rtc_chan", chat, shared)
	rtcE2EAction(t, f, admin, "rtc_session", "bind", a.session, map[string]interface{}{"channel_id": chat})
	graph := transportE2EPostJSON(t, f.Client, f.URL+"/graphql", member, map[string]interface{}{"query": `mutation { executeBindOnRtcSession(rtc_session_id:"` + b.session + `",channel_id:"` + chat + `") { ResponseType Payload } }`})
	if _, ok := accessGroupsE2EFindString(graph, "reference_id"); !ok {
		t.Fatalf("GraphQL bind: %+v", graph)
	}
	ca, cb := openDataE2E(t, a, chat, nil), openDataE2E(t, b, chat, nil)
	cb.send(t, map[string]interface{}{"id": "observation-1", "type": "message", "data": map[string]interface{}{"approved": true}})
	for _, d := range []*dataE2EChannel{ca, cb} {
		v := d.next(t, "message")
		if v["sender_session"] != b.session || v["channel_id"] != chat {
			t.Fatalf("missing server identity: %+v", v)
		}
	}

	// Server identity metadata must fit even when the client frame approaches its cap.
	largeMessage := strings.Repeat("x", 20*1024-100)
	cb.send(t, map[string]interface{}{"id": "large-room", "type": "message", "data": largeMessage})
	for _, d := range []*dataE2EChannel{ca, cb} {
		if d.next(t, "message")["data"] != largeMessage {
			t.Fatal("large room message changed")
		}
	}
	lossy := channel("room", map[string]interface{}{"ordered": false, "max_retransmits": 0})
	permission("rtc_chan", lossy, shared)
	for _, p := range []struct {
		peer  *sfuE2EPeer
		token string
	}{{a, admin}, {b, member}} {
		rtcE2EAction(t, f, p.token, "rtc_session", "bind", p.peer.session, map[string]interface{}{"channel_id": lossy})
	}
	unordered, zero := false, uint16(0)
	la, lb := openDataE2E(t, a, lossy, &webrtc.DataChannelInit{Ordered: &unordered, MaxRetransmits: &zero}), openDataE2E(t, b, lossy, &webrtc.DataChannelInit{Ordered: &unordered, MaxRetransmits: &zero})
	lb.send(t, map[string]interface{}{"id": "latest-state", "type": "message", "data": map[string]interface{}{"x": 1}})
	la.next(t, "message")
	lb.next(t, "message")
	_ = la.dc.Close()
	_ = lb.dc.Close()
	// A fixed action/subject still checks its own action and record permissions.
	stream := rtcE2EAction(t, f, admin, "rtc_session", "publish", a.session, map[string]interface{}{"track_id": "control", "kind": "video"})
	muteAction := accessGroupsE2EFindActionID(t, f.Client, f.URL, admin, "rtc_stream", "mute")
	fixed, _ := json.Marshal(map[string]interface{}{"rtc_stream_id": stream})
	actionChannel := channel("action", map[string]interface{}{"action_id": muteAction, "attributes": string(fixed)})
	permission("rtc_chan", actionChannel, shared)
	rtcE2EAction(t, f, member, "rtc_session", "bind", b.session, map[string]interface{}{"channel_id": actionChannel})
	actions := openDataE2E(t, b, actionChannel, nil)
	actions.send(t, map[string]interface{}{"id": "deny", "type": "action", "attributes": map[string]interface{}{}})
	actions.next(t, "error")
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, f.URL+"/action/rtc_stream/mute", member, map[string]interface{}{"attributes": map[string]interface{}{"rtc_stream_id": stream}}, http.StatusBadRequest)
	row := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/rtc_stream/"+stream, admin, nil, http.StatusOK)
	if state, _ := accessGroupsE2EFindString(row, "state"); state != "published" {
		t.Fatalf("denied action changed stream: %+v", row)
	}
	permission("action", muteAction, shared)
	permission("rtc_stream", stream, shared|auth.GuestUpdate)
	actions.send(t, map[string]interface{}{"id": "override", "type": "action", "attributes": map[string]interface{}{"rtc_stream_id": uuid.NewString()}})
	actions.next(t, "error")
	actions.send(t, map[string]interface{}{"id": "mute", "type": "action", "attributes": map[string]interface{}{}})
	actions.next(t, "result")
	// Run the documented standalone deterministic harness against the same binding.
	harnessCtx, stopHarness := context.WithTimeout(context.Background(), 60*time.Second)
	command := exec.CommandContext(harnessCtx, "go", "run", "./examples/webrtc/harness", "-room", room, "-channel", actionChannel, "-mode", "action")
	command.Env = append(os.Environ(), "DAPTIN_URL="+f.URL, "DAPTIN_TOKEN="+member)
	output, harnessErr := command.CombinedOutput()
	stopHarness()
	if harnessErr != nil || !bytes.Contains(output, []byte(`"type":"result"`)) {
		t.Fatalf("data harness: %v %s", harnessErr, output)
	}
	row = accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/rtc_stream/"+stream, admin, nil, http.StatusOK)
	if state, _ := accessGroupsE2EFindString(row, "state"); state != "muted" {
		t.Fatalf("action dispatcher did not mute: %+v", row)
	}
	ephemeral := channel("file", map[string]interface{}{})
	permission("rtc_chan", ephemeral, shared)
	for _, p := range []struct {
		peer  *sfuE2EPeer
		token string
	}{{a, admin}, {b, member}} {
		rtcE2EAction(t, f, p.token, "rtc_session", "bind", p.peer.session, map[string]interface{}{"channel_id": ephemeral})
	}
	receiver, sender := openDataE2E(t, a, ephemeral, nil), openDataE2E(t, b, ephemeral, nil)
	payload := bytes.Repeat([]byte("harness evidence\n"), 1600)
	sum := sha256.Sum256(payload)
	admit := func(ch, request, digest string) string {
		t.Helper()
		return rtcE2EAction(t, f, member, "rtc_session", "send_file", b.session, map[string]interface{}{"channel_id": ch, "request_id": request, "name": "evidence.txt", "mime_type": "text/plain", "size": len(payload), "sha256": digest})
	}
	file := admit(ephemeral, "ephemeral-1", hex.EncodeToString(sum[:]))
	if again := admit(ephemeral, "ephemeral-1", hex.EncodeToString(sum[:])); again != file {
		t.Fatal("admission retry created second file")
	}
	sender.send(t, map[string]interface{}{"id": "start", "type": "file.start", "transfer_id": file})
	sender.next(t, "file.ack")
	meta := receiver.next(t, "file.start")
	if meta["sha256"] != hex.EncodeToString(sum[:]) {
		t.Fatal("receiver metadata mismatch")
	}
	var received []byte
	for offset, seq := 0, 0; offset < len(payload); seq++ {
		end := min(offset+16*1024, len(payload))
		chunk := dataE2EChunk(file, seq, payload[offset:end])
		if err := sender.dc.Send(chunk); err != nil {
			t.Fatal(err)
		}
		sender.next(t, "file.ack")
		select {
		case m := <-receiver.messages:
			if m.IsString {
				t.Fatalf("unexpected receiver control: %s", m.Data)
			}
			received = append(received, m.Data[21:]...)
		case <-time.After(5 * time.Second):
			t.Fatal("missing file chunk")
		}
		if seq == 0 {
			if err := sender.dc.Send(chunk); err != nil {
				t.Fatal(err)
			}
			sender.next(t, "file.ack")
		}
		offset = end
	}
	sender.send(t, map[string]interface{}{"id": "finish", "type": "file.finish", "transfer_id": file})
	sender.next(t, "file.complete")
	receiver.next(t, "file.complete")
	if !bytes.Equal(received, payload) {
		t.Fatal("received file checksum/content mismatch")
	}
	document := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "document", map[string]interface{}{"document_name": "evidence", "document_path": "", "document_extension": "txt", "mime_type": "text/plain", "document_content": []interface{}{map[string]interface{}{"name": "seed.txt", "type": "text/plain", "file": "data:text/plain;base64,c2VlZA=="}}})
	persistent := channel("file", map[string]interface{}{"document_id": document})
	permission("rtc_chan", persistent, shared)
	rtcE2EAction(t, f, member, "rtc_session", "bind", b.session, map[string]interface{}{"channel_id": persistent})
	pd := openDataE2E(t, b, persistent, nil)
	rtcE2EAction(t, f, admin, "rtc_session", "bind", a.session, map[string]interface{}{"channel_id": persistent})
	privateReceiver := openDataE2E(t, a, persistent, nil)

	fileAttrs := map[string]interface{}{"rtc_session_id": b.session, "channel_id": persistent, "request_id": "private", "name": "evidence.txt", "mime_type": "text/plain", "size": len(payload), "sha256": hex.EncodeToString(sum[:])}
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, f.URL+"/action/rtc_session/send_file", member, map[string]interface{}{"attributes": fileAttrs}, http.StatusForbidden)
	permission("document", document, shared|auth.GuestUpdate)
	fileAttrs["name"] = "archive.zip"
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, f.URL+"/action/rtc_session/send_file", member, map[string]interface{}{"attributes": fileAttrs}, http.StatusBadRequest)
	fileAttrs["name"] = "evidence.txt"
	transfer := func(id string) {
		t.Helper()
		pd.send(t, map[string]interface{}{"id": "start", "type": "file.start", "transfer_id": id})
		pd.next(t, "file.ack")
		for offset, seq := 0, 0; offset < len(payload); seq++ {
			end := min(offset+16*1024, len(payload))
			if err := pd.dc.Send(dataE2EChunk(id, seq, payload[offset:end])); err != nil {
				t.Fatal(err)
			}
			pd.next(t, "file.ack")
			offset = end
		}
	}
	persisted := admit(persistent, "persisted", hex.EncodeToString(sum[:]))
	transfer(persisted)
	pd.send(t, map[string]interface{}{"id": "finish", "type": "file.finish", "transfer_id": persisted})
	pd.next(t, "file.complete")
	found := false
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) && !found {
		if err := filepath.WalkDir(root, func(path string, e os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !e.IsDir() && strings.HasSuffix(path, persisted+"-evidence.txt") {
				stored, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				found = bytes.Equal(stored, payload)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if !found {
			time.Sleep(50 * time.Millisecond)
		}
	}
	if !found {
		t.Fatalf("normal document upload did not persist verified bytes\n%s", f.Process.logs.String())
	}
	bad := admit(persistent, "bad-checksum", strings.Repeat("0", 64))
	transfer(bad)
	pd.send(t, map[string]interface{}{"id": "finish", "type": "file.finish", "transfer_id": bad})
	pd.next(t, "file.cancelled")
	pd.next(t, "error")
	denied := admit(persistent, "revoked-destination", hex.EncodeToString(sum[:]))
	transfer(denied)
	permission("document", document, shared)
	pd.send(t, map[string]interface{}{"id": "finish", "type": "file.finish", "transfer_id": denied})
	pd.next(t, "file.cancelled")
	pd.next(t, "error")
	permission("document", document, shared|auth.GuestUpdate)
	cancelled := admit(persistent, "cancelled", hex.EncodeToString(sum[:]))
	pd.send(t, map[string]interface{}{"id": "start", "type": "file.start", "transfer_id": cancelled})
	pd.next(t, "file.ack")
	if err := pd.dc.Send(dataE2EChunk(cancelled, 0, payload[:16*1024])); err != nil {
		t.Fatal(err)
	}
	pd.next(t, "file.ack")
	mediaHarness(t, f, member, "rtc", "rtc_file", "cancel", cancelled)
	select {
	case <-pd.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not release transport staging")
	}
	for _, spec := range []struct{ id, state string }{{file, "completed"}, {persisted, "completed"}, {bad, "failed"}, {denied, "failed"}, {cancelled, "cancelled"}} {
		v := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/rtc_file/"+spec.id, admin, nil, http.StatusOK)
		state, _ := accessGroupsE2EFindString(v, "state")
		if state != spec.state {
			t.Fatalf("file %s: %+v", spec.id, v)
		}
		raw, _ := json.Marshal(v)
		if bytes.Contains(raw, []byte("reservation_token")) || bytes.Contains(raw, []byte("request_key")) {
			t.Fatal("private metering state exposed")
		}
	}
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/rtc_file/"+file, admin, accessGroupsE2ERecordPayload("rtc_file", file, map[string]interface{}{"state": "pending"}), http.StatusForbidden)

	if err := filepath.WalkDir(root, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		for _, ref := range []string{bad, denied, cancelled} {
			if strings.Contains(path, ref) {
				t.Fatalf("denied or partial file reached storage: %s", path)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	select {
	case m := <-privateReceiver.messages:
		t.Fatalf("stored file disclosed to another participant: %s", m.Data)
	default:
	}
	// Exercise the documented file sender at the full admission boundary.
	largePath := filepath.Join(t.TempDir(), "boundary.bin")
	if err := os.WriteFile(largePath, bytes.Repeat([]byte{0x5a}, 4<<20), 0600); err != nil {
		t.Fatal(err)
	}
	fileCtx, stopFileHarness := context.WithTimeout(context.Background(), 60*time.Second)
	fileCommand := exec.CommandContext(fileCtx, "go", "run", "./examples/webrtc/harness", "-room", room, "-channel", persistent, "-mode", "send-file", "-file", largePath, "-timeout", "45s")
	fileCommand.Env = append(os.Environ(), "DAPTIN_URL="+f.URL, "DAPTIN_TOKEN="+member)
	fileOutput, fileErr := fileCommand.CombinedOutput()
	stopFileHarness()
	if fileErr != nil || !bytes.Contains(fileOutput, []byte(`"type":"file.complete"`)) {
		t.Fatalf("file harness: %v %s", fileErr, fileOutput)
	}
	// Membership/config revocation closes the application channel within the lease.
	permission("rtc_chan", chat, auth.UserCRUD|auth.UserExecute)
	select {
	case <-cb.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("revoked channel stayed open")
	}
	usages := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/api_usage?page[size]=200", admin, nil, http.StatusOK))
	memberSession := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/rtc_session/"+b.session, admin, nil, http.StatusOK)
	memberOwner, ok := accessGroupsE2EFindString(memberSession, "user_account_id")
	if !ok {
		t.Fatal("session owner missing")
	}
	totalBytes := int64(0)
	count := 0
	for _, v := range usages {
		record := v.(map[string]interface{})
		attrs := record["attributes"].(map[string]interface{})
		if attrs["request_type"] == "rtc_file" {
			if attrs["user_account_id"] != memberOwner {
				t.Fatalf("file metered to wrong account: %+v", attrs)
			}
			raw, _ := json.Marshal(attrs["measures"])
			if text, ok := attrs["measures"].(string); ok {
				raw = []byte(text)
			}
			var measures map[string]int64
			if err := json.Unmarshal(raw, &measures); err != nil {
				t.Fatal(err)
			}
			totalBytes += measures["rtc_file_bytes"]
			count++
			if attrs["state"] == "pending" {
				t.Fatal("file reservation leaked")
			}
		}
	}
	if count != 6 {
		t.Fatalf("file usages=%d, want 6", count)
	}
	if totalBytes != int64(4*len(payload)+16*1024+(4<<20)) {
		t.Fatalf("file bytes=%d, accepted progress was not settled exactly", totalBytes)
	}
	t.Log("real SCTP room/action/file harness, document lifecycle, denial, revocation, cancellation and usage passed")
}
