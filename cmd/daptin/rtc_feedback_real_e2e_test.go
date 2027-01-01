package main

import (
	"encoding/binary"
	"os/exec"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
)

func TestRTCQualityRecoveryAfterLocalLimitingRealE2E(t *testing.T) {
	requireRealE2E(t)
	f := startDaptinE2E(t, transportE2EDaptinOptions{})
	admin := f.SignupAdmin(t)
	group, users := rtcQualificationTeam(t, f, admin, []string{"feedback-publisher", "feedback-limited", "feedback-control"})
	rtcApplyConfig(t, f, admin, map[string]interface{}{"udp_address": "127.0.0.1:0", "session_seconds": 120, "setup_seconds": 30, "max_bytes": 1 << 28, "egress_bps": 1000000})
	// Reload identity after persisted membership/grant setup, as in the load harness.
	for i := range users {
		value := accessGroupsE2ERequestJSON(t, f.Client, "POST", f.URL+"/action/user_account/signin", "", map[string]interface{}{"attributes": map[string]interface{}{"email": users[i].Email, "password": users[i].Password}}, 200)
		var ok bool
		users[i].Token, ok = accessGroupsE2EFindString(value, "value")
		if !ok {
			t.Fatal("missing sign-in token")
		}
	}
	encoded, err := exec.Command("ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=10", "-frames:v", "1", "-c:v", "libvpx", "-deadline", "realtime", "-cpu-used", "8", "-f", "ivf", "pipe:1").Output()
	if err != nil || len(encoded) < 44 {
		t.Fatal("frame fixture", err)
	}
	size := int(binary.LittleEndian.Uint32(encoded[32:36]))
	if size > len(encoded)-44 {
		t.Fatal("invalid IVF fixture")
	}
	room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, users[0].Token, "rtc_room", map[string]interface{}{"name": "feedback recovery", "enable": true})
	accessGroupsE2ESetGrantPermission(t, f.Client, f.URL, admin, "rtc_room", room, group, auth.GroupPeek|auth.GroupRead|auth.GroupRefer|auth.GroupExecute)
	publisher := newSFUE2EPeer(t, f, users[0].Token, room, encoded[44:44+size])
	for _, ref := range publisher.streams {
		accessGroupsE2ESetGrantPermission(t, f.Client, f.URL, admin, "rtc_stream", ref, group, auth.GroupPeek|auth.GroupRead|auth.GroupRefer)
	}
	peers := []*sfuE2EPeer{publisher}
	defer func() {
		for i, p := range peers {
			rtcE2EAction(t, f, users[i].Token, "rtc_session", "close", p.session, nil)
			p.shutdown()
		}
	}()
	subs := []string{}
	for i := 1; i <= 2; i++ {
		p := newSFUE2EPeer(t, f, users[i].Token, room, nil)
		peers = append(peers, p)
		sub := rtcE2EAction(t, f, users[i].Token, "rtc_session", "subscribe", p.session, map[string]interface{}{"stream_id": publisher.streams["video"]})
		rtcE2EAction(t, f, users[i].Token, "rtc_sub", "quality", sub, map[string]interface{}{"max_bitrate": 8000000})
		rtcE2EAction(t, f, users[i].Token, "rtc_session", "subscribe", p.session, map[string]interface{}{"stream_id": publisher.streams["audio"]})
		waitSFUPackets(t, p, publisher.streams["video"])
		subs = append(subs, sub)
	}
	// An unrelated account cannot control the limited viewer's subscription.
	accessGroupsE2EAssertStatus(t, f.Client, "POST", f.URL+"/action/rtc_sub/quality", users[2].Token, map[string]interface{}{"attributes": map[string]interface{}{"rtc_sub_id": subs[0], "max_bitrate": 64000}}, 400)
	if row := rtcQualificationRow(t, f, admin, "rtc_sub", subs[0]); row["max_bitrate"] != float64(8000000) {
		t.Fatalf("denied action changed the subscription: %v", row)
	}
	mediaHarness(t, f, users[1].Token, "rtc", "rtc_sub", "quality", subs[0], "--attributes", `{"max_bitrate":64000}`)
	observedLocalLoss := false
	pressureStarted := time.Now()
	previous := peers[2].count(publisher.streams["video"])
	for i := 0; i < 25; i++ {
		time.Sleep(time.Second)
		next := peers[2].count(publisher.streams["video"])
		if next <= previous {
			t.Fatal("one viewer's ceiling stalled the other viewer")
		}
		previous = next
		for _, report := range peers[1].receptionReports() {
			if report.FractionLost >= 26 && report.At.After(pressureStarted) {
				observedLocalLoss = true
			}
		}
	}
	if !observedLocalLoss {
		t.Fatal("fixture did not report the locally limited packet gaps")
	}
	mediaHarness(t, f, users[1].Token, "rtc", "rtc_sub", "quality", subs[0], "--attributes", `{"max_bitrate":8000000}`)
	restored := false
	for i := 0; i < 5; i++ {
		before := peers[1].count(publisher.streams["video"])
		time.Sleep(time.Second)
		if peers[1].count(publisher.streams["video"])-before >= 60 {
			restored = true
			break
		}
	}
	if !restored {
		t.Fatalf("subscription ceiling restored but video remained congested: %+v", peers[1].receptionReports())
	}
	for i, p := range peers {
		rtcE2EAction(t, f, users[i].Token, "rtc_session", "close", p.session, nil)
		p.shutdown()
	}
	for _, p := range peers {
		deadline := time.Now().Add(5 * time.Second)
		for rtcQualificationRow(t, f, admin, "rtc_session", p.session)["state"] != "closed" {
			if time.Now().After(deadline) {
				t.Fatal("session did not settle")
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	rows := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/api_usage?page[size]=100", admin, nil, 200))
	owners := map[string]int{}
	for _, row := range rows {
		a := row.(map[string]interface{})["attributes"].(map[string]interface{})
		if a["request_type"] == "rtc_session" {
			if a["state"] != "completed" {
				t.Fatal("feedback recovery did not complete usage")
			}
			owner, ok := a["user_account_id"].(string)
			if !ok {
				t.Fatal("usage owner missing")
			}
			owners[owner]++
		}
	}
	for _, user := range users {
		if owners[user.Reference] != 1 {
			t.Fatalf("wrong usage ownership: %v", owners)
		}
	}
	t.Log("ordinary quality action and Python harness recovered full video; independent viewer, permission denial and usage settlement verified")
}
