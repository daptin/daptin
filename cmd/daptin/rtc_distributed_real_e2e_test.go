package main

import (
	"context"
	"encoding/binary"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

// The operator supplies three private control tunnels and a bounded fault
// driver. Only that driver knows how to signal the disposable deployment.
func TestDistributedRTCNativeTURNRealE2E(t *testing.T) {
	requireRealE2E(t)
	driver := os.Getenv("DAPTIN_RTC_FAULT_DRIVER")
	if driver == "" {
		t.Skip("requires a disposable multi-host cluster")
	}
	token := os.Getenv("DAPTIN_RTC_CLUSTER_TOKEN")
	urls := strings.Split(os.Getenv("DAPTIN_RTC_CLUSTER_URLS"), ",")
	if len(urls) != 3 || token == "" || !filepath.IsAbs(driver) {
		t.Fatal("expected three cluster tunnels, admin token and absolute fault driver path")
	}
	nodes := make([]*daptinE2EFixture, 3)
	members := map[string]bool{}
	for i, base := range urls {
		u, err := url.Parse(base)
		if err != nil || u.Scheme != "http" || !net.ParseIP(u.Hostname()).IsLoopback() || u.Port() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			t.Fatal("expected a loopback HTTP tunnel per member")
		}
		f := &daptinE2EFixture{URL: base, Client: &http.Client{Timeout: 35 * time.Second}, Process: &transportE2EDaptinProcess{logs: &lockedTransportE2EBuffer{}}}
		nodes[i] = f
		rtcWaitConfiguration(t, f, token)
		members[rtcE2ELocalMember(t, f, token)] = true
	}
	a, b, c := nodes[0], nodes[1], nodes[2]
	settings := mediaHarness(t, a, token, "config")
	if len(members) != 3 || len(settings["members"].([]interface{})) != 3 {
		t.Fatal("expected three distinct cluster members")
	}
	original := settings["node"].(map[string]interface{})["endpoint"].(string)
	alias := os.Getenv("DAPTIN_RTC_REPLACEMENT_ENDPOINT")
	if alias == "" || alias == original {
		t.Fatal("a second trusted endpoint for the first node is required")
	}
	fault := func(operation string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := exec.CommandContext(ctx, driver, operation).Run(); err != nil {
			t.Fatalf("fault driver %s: %v", operation, err)
		}
	}
	room := accessGroupsE2ECreateRecord(t, a.Client, a.URL, token, "rtc_room", map[string]interface{}{"name": "Distributed failure drill", "enable": true})
	ivf := mediaFixtureBytes(t, "ivf")
	frame := ivf[44 : 44+int(binary.LittleEndian.Uint32(ivf[32:36]))]
	row := func(f *daptinE2EFixture, p *sfuE2EPeer) map[string]interface{} {
		return rtcQualificationRow(t, f, token, "rtc_session", p.session)
	}
	call := func(owner, ingress *daptinE2EFixture) (*sfuE2EPeer, *sfuE2EPeer) {
		t.Helper()
		pub := newSFUE2EPeerOn(t, owner, token, room, frame, "0.0.0.0:0", true)
		if owner == a && ingress == c {
			defer mediaHarness(t, a, token, "config", "--endpoint", original)
			mediaHarness(t, a, token, "config", "--endpoint", alias)
		}
		viewer := newSFUE2EPeerOn(t, ingress, token, room, nil, "0.0.0.0:0", true)
		for _, stream := range pub.streams {
			rtcE2EAction(t, ingress, token, "rtc_session", "subscribe", viewer.session, map[string]interface{}{"stream_id": stream})
			waitSFUPackets(t, viewer, stream)
		}
		for _, p := range []*sfuE2EPeer{pub, viewer} {
			pair, err := p.pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
			if err != nil || pair == nil || pair.Local.Typ != webrtc.ICECandidateTypeRelay {
				t.Fatal("missing native relay", err)
			}
		}
		return pub, viewer
	}
	settled := func(f *daptinE2EFixture, peers ...*sfuE2EPeer) {
		for _, p := range peers {
			rtcQualificationSettled(t, f, token, room, p.session, p.requestID, "completed")
		}
	}
	pub, viewer := call(a, c)
	first := row(b, pub)
	t.Log("cross-node audio and video active")
	paused := true
	defer func() {
		if paused {
			fault("resume")
		}
	}()
	fault("pause")
	start := time.Now()
	time.Sleep(11 * time.Second)
	replacement, consumer := call(b, c)
	second := row(c, replacement)
	if second["generation"] == first["generation"] || second["node_id"] == first["node_id"] {
		t.Fatal("paused owner not fenced")
	}
	t.Logf("pause through replacement audio and video: %s", time.Since(start))
	fault("resume")
	paused = false
	time.Sleep(500 * time.Millisecond)
	audio, video := viewer.count(pub.streams["audio"]), viewer.count(pub.streams["video"])
	time.Sleep(time.Second)
	if audio != viewer.count(pub.streams["audio"]) || video != viewer.count(pub.streams["video"]) {
		t.Fatal("stale media after resume")
	}
	settled(c, pub, viewer)
	time.Sleep(11 * time.Second)
	for _, stream := range replacement.streams {
		waitSFUPackets(t, consumer, stream)
	}
	restart := true
	defer func() {
		if restart {
			fault("restart")
		}
	}()
	fault("crash")
	time.Sleep(11 * time.Second)
	for _, p := range []*sfuE2EPeer{replacement, consumer} {
		if row(c, p)["state"] != "closed" {
			t.Fatal("crashed generation did not settle without rejoin")
		}
	}
	settled(c, replacement, consumer)
	final, last := call(c, a)
	if row(a, final)["generation"] == second["generation"] {
		t.Fatal("crash reused stale generation")
	}
	fault("restart")
	restart = false
	rtcWaitConfiguration(t, b, token)
	for _, stream := range final.streams {
		waitSFUPackets(t, last, stream)
	}
	third := row(b, final)
	restore := true
	defer func() {
		if restore {
			fault("db-start")
		}
	}()
	fault("db-stop")
	time.Sleep(11 * time.Second)
	audio, video = last.count(final.streams["audio"]), last.count(final.streams["video"])
	time.Sleep(time.Second)
	if audio != last.count(final.streams["audio"]) || video != last.count(final.streams["video"]) {
		t.Fatal("media outlived database lease")
	}
	fault("db-start")
	restore = false
	renewed := rtcE2EJoinAfterFailure(t, c, token, room)
	if rtcQualificationRow(t, a, token, "rtc_session", renewed)["generation"] == third["generation"] {
		t.Fatal("database recovery reused old generation")
	}
	settled(a, final, last)
	rolling, receiver := call(c, b)
	preDrain := row(a, rolling)
	drained := true
	defer func() {
		if drained {
			fault("upgrade")
		}
	}()
	fault("drain")
	start = time.Now()
	fresh := rtcE2EJoinAfterFailure(t, a, token, room)
	t.Logf("drain through fresh admission: %s", time.Since(start))
	if rtcQualificationRow(t, b, token, "rtc_session", fresh)["generation"] == preDrain["generation"] {
		t.Fatal("drain retained old generation")
	}
	settled(b, rolling, receiver)
	fault("upgrade")
	drained = false
	rtcWaitConfiguration(t, c, token)
	final, last = call(a, b)
	for _, p := range []*sfuE2EPeer{last, final} {
		rtcE2EAction(t, c, token, "rtc_session", "close", p.session, nil)
	}
	settled(a, final, last)
	rtcE2EAction(t, a, token, "rtc_session", "close", fresh, nil)
}
