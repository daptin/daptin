package main

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
	"github.com/pion/webrtc/v4"
)

func TestRTCFirstCallAndProvisioningRealE2E(t *testing.T) {
	requireRealE2E(t)
	f := startDaptinE2E(t, transportE2EDaptinOptions{})
	admin := f.SignupAdmin(t)
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	credential := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "credential", map[string]interface{}{"name": "First call", "content": fmt.Sprintf(`{"turn_secret":"%x"}`, secret)})
	port := freeTransportE2EPortPair(t, map[int]bool{}) + 1
	cfg := fmt.Sprintf(`{"enabled":true,"udp_address":"127.0.0.1:0","turn":{"listen":"127.0.0.1:%d","public_ip":"127.0.0.1","min_port":49160,"max_port":49215,"credential_id":"%s","peers":["127.0.0.1/32"]}}`, port, credential)
	file := filepath.Join(t.TempDir(), "node.json")
	if err := os.WriteFile(file, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	applied := mediaHarness(t, f, admin, "config", "--node-file", file)
	status := applied["status"].(map[string]interface{})
	if status["runtime_id"] == "" || status["enabled"] != true || applied["member"] != rtcE2ELocalMember(t, f, admin) || applied["node"].(map[string]interface{})["turn"].(map[string]interface{})["credential_id"] != credential {
		t.Fatal("wrong configuration target or credential")
	}
	presenter, _ := rtcProvisionAccount(t, f, admin, "presenter", "first-presenter")
	viewerAccount, group := rtcProvisionAccount(t, f, admin, "viewer", "first-viewer")
	host, hostID := presenter.Token, presenter.Reference
	guest, guestID := viewerAccount.Token, viewerAccount.Reference
	outsider := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "first-outsider")
	room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, host, "rtc_room", map[string]interface{}{"name": "First call", "enable": true})
	mediaHarness(t, f, admin, "provision", "viewer", group, "--room", room, "--apply")
	// The action handler wraps an unreadable subject in a 400 notification.
	denied := accessGroupsE2ERequestJSON(t, f.Client, "POST", f.URL+"/action/rtc_room/join", outsider, map[string]interface{}{"attributes": map[string]interface{}{"rtc_room_id": room, "request_id": "denied"}}, 400)
	if msg, ok := accessGroupsE2EFindString(denied, "message"); !ok || !strings.Contains(msg, "(403)") {
		t.Fatal("missing room access denial")
	}
	records := func(table string) []interface{} {
		t.Helper()
		return accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/"+table+"?page[size]=200", admin, nil, 200))
	}
	if len(records("rtc_session")) != 0 || len(records("rtc_owner")) != 0 {
		t.Fatal("denied join created a session or owner")
	}
	for _, row := range records("api_usage") {
		if row.(map[string]interface{})["attributes"].(map[string]interface{})["request_type"] == "rtc_session" {
			t.Fatal("denied join created usage")
		}
	}

	ivf := mediaFixtureBytes(t, "ivf")
	publisher := newSFUE2EPeerOn(t, f, host, room, ivf[44:44+binary.LittleEndian.Uint32(ivf[32:36])], "127.0.0.1:0", true)
	share := []string{"provision", "viewer", group, "--room", room, "--stream", publisher.streams["audio"], "--stream", publisher.streams["video"], "--apply"}
	if grants := mediaHarness(t, f, admin, share...); len(grants["changes"].(map[string]interface{})) != 2 {
		t.Fatal("expected two stream grants")
	}
	if again := mediaHarness(t, f, admin, share...); len(again["changes"].(map[string]interface{})) != 0 {
		t.Fatal("duplicate stream grants")
	}
	viewer := newSFUE2EPeerOn(t, f, guest, room, nil, "127.0.0.1:0", true)
	accessGroupsE2EAssertStatus(t, f.Client, "POST", f.URL+"/action/rtc_session/publish", guest, map[string]interface{}{"attributes": map[string]interface{}{"rtc_session_id": viewer.session, "track_id": "denied", "kind": "audio"}}, 403)
	if len(records("rtc_stream")) != 2 {
		t.Fatal("unexpected publication count after denial")
	}
	for _, kind := range []string{"video", "audio"} {
		stream := publisher.streams[kind]
		result := mediaHarness(t, f, guest, "rtc", "rtc_session", "subscribe", viewer.session, "--attributes", fmt.Sprintf(`{"stream_id":"%s"}`, stream))
		if receipt, ok := accessGroupsE2EFindString(result, "ResponseType"); !ok || receipt != "rtc.subscription" {
			t.Fatalf("wrong %s receipt: %s", kind, receipt)
		}
		if ref, ok := accessGroupsE2EFindString(result, "reference_id"); !ok || ref == "" {
			t.Fatal("missing subscribe receipt")
		}
		waitSFUPackets(t, viewer, stream)
	}
	viewer.mu.Lock()
	audio, video := viewer.headers[publisher.streams["audio"]].SSRC, viewer.headers[publisher.streams["video"]].SSRC
	viewer.mu.Unlock()
	if audio == 0 || video == 0 || audio == video {
		t.Fatal("missing distinct tracks")
	}
	initial := viewer.receptionReports()
	time.Sleep(2 * time.Second)
	for _, stream := range publisher.streams {
		waitSFUPackets(t, viewer, stream)
	}
	reports := viewer.receptionReports()
	for _, ssrc := range []uint32{audio, video} {
		if reports[ssrc].Count <= initial[ssrc].Count || time.Since(reports[ssrc].At) > 3*time.Second {
			t.Fatalf("missing feedback for %d", ssrc)
		}
	}
	relayBytes := map[string]float64{}
	for _, u := range []struct {
		p          *sfuE2EPeer
		token, ref string
	}{{viewer, guest, guestID}, {publisher, host, hostID}} {
		pair, err := u.p.pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
		if err != nil || pair == nil || pair.Local.Typ != webrtc.ICECandidateTypeRelay {
			t.Fatal("native relay was not selected")
		}
		rtcE2EAction(t, f, u.token, "rtc_session", "close", u.p.session, nil)
		u.p.shutdown()
		row := rtcQualificationSettled(t, f, admin, room, u.p.session, u.p.requestID, "completed")
		if row["user_account_id"] != u.ref || row["relay_bytes"].(float64) <= 0 {
			t.Fatal("incorrect relay usage or owner")
		}
		relayBytes[u.ref] = row["relay_bytes"].(float64)
	}
	// This fresh installation has exactly one admission per account.
	for _, entry := range records("api_usage") {
		attrs := entry.(map[string]interface{})["attributes"].(map[string]interface{})
		if attrs["request_type"] != "rtc_session" {
			continue
		}
		owner := attrs["user_account_id"].(string)
		want, ok := relayBytes[owner]
		if !ok || attrs["state"] != "completed" || attrs["measures"].(map[string]interface{})["rtc_relay_bytes"] != want {
			t.Fatal("unexpected, duplicate or mismatched relay billing")
		}
		delete(relayBytes, owner)
	}
	if len(relayBytes) != 0 {
		t.Fatal("missing relay billing")
	}
	check := mediaHarness(t, f, admin, "config", "--check")
	final := check["status"].(map[string]interface{})
	if check["config"] != nil || check["node"] != nil || final["runtime_id"] != status["runtime_id"] || final["applied_revision"] != status["applied_revision"] {
		t.Fatal("RTC runtime changed during first call")
	}
	evidence, err := json.Marshal(map[string]interface{}{
		"runtime_id": status["runtime_id"], "applied_revision": status["applied_revision"],
		"sessions_settled": 2, "relay": "udp", "outsider_denied": true, "viewer_publish_denied": true,
		"audio_packets": viewer.count(publisher.streams["audio"]), "video_packets": viewer.count(publisher.streams["video"]),
		"audio_reports": reports[audio].Count, "video_reports": reports[video].Count})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("first-call %s", evidence)
}

func rtcProvisionAccount(t *testing.T, f *daptinE2EFixture, admin, profile, name string) (rtcTestAccount, string) {
	t.Helper()
	group := accessGroupsE2ECreateUsergroup(t, f.Client, f.URL, admin, name)
	preview := mediaHarness(t, f, admin, "provision", profile, group)
	if preview["changes"].(map[string]interface{})["rtc_room.join"] != float64(auth.GroupExecute) {
		t.Fatal("missing group execute grant for join")
	}
	run := mediaHarness(t, f, admin, "provision", profile, group, "--apply")
	if !reflect.DeepEqual(run["changes"], preview["changes"]) {
		t.Fatal("preview changed grants")
	}
	if again := mediaHarness(t, f, admin, "provision", profile, group, "--apply"); len(again["changes"].(map[string]interface{})) != 0 {
		t.Fatal("non-idempotent provisioning")
	}
	accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, name)
	email := name + "@test.local"
	ref := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", email)
	accessGroupsE2EAssertStatus(t, f.Client, "POST", f.URL+"/api/user_account/"+ref+"/relationships/usergroup_id", admin, map[string]interface{}{"data": []map[string]string{{"type": "usergroup", "id": group}}}, 204)
	response := transportE2EPostJSON(t, f.Client, f.URL+"/action/user_account/signin", "", map[string]interface{}{"attributes": map[string]interface{}{"email": email, "password": "testpass123"}})
	token, ok := accessGroupsE2EFindString(response, "value")
	if !ok {
		t.Fatal("missing account token")
	}
	return rtcTestAccount{email, "testpass123", token, ref}, group
}
