package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRTCLocalDrainRebindAndHarnessRealE2E(t *testing.T) {
	requireRealE2E(t)
	if os.Getenv("DAPTIN_E2E_MAIL_POSTGRES_BIN") == "" {
		t.Skip("private PostgreSQL fixture required")
	}
	options := mailProtocolDatabase(t)
	used := map[int]bool{}
	type node struct{ http, https, cache int }
	nodes := []node{{freeTransportE2EPort(t, used), freeTransportE2EPort(t, used), freeTransportE2EPortPair(t, used)}, {freeTransportE2EPort(t, used), freeTransportE2EPort(t, used), freeTransportE2EPortPair(t, used)}}
	start := func(i int) *daptinE2EFixture {
		o := options
		o.olricPort = nodes[i].cache
		if i > 0 {
			o.olricPeers = fmt.Sprintf("127.0.0.1:%d", nodes[0].cache+1)
		}
		base := fmt.Sprintf("http://127.0.0.1:%d", nodes[i].http)
		p := startTransportE2EDaptin(t, nodes[i].http, nodes[i].https, base, o)
		return &daptinE2EFixture{URL: base, Client: &http.Client{Timeout: 35 * time.Second}, Process: p}
	}
	a := start(0)
	admin := a.SignupAdmin(t)
	// Shared defaults remain disabled: each member can enable its own transport.
	ftpE2ESetConfig(t, a.Client, a.URL, admin, "rtc.config", `{"udp_address":"127.0.0.1:0","session_seconds":180,"setup_seconds":30}`)
	configure := func(f *daptinE2EFixture, value map[string]interface{}) {
		t.Helper()
		file := filepath.Join(t.TempDir(), "node.json")
		raw, _ := json.Marshal(value)
		if err := os.WriteFile(file, raw, 0600); err != nil {
			t.Fatal(err)
		}
		mediaHarness(t, f, admin, "config", "--node-file", file)
	}
	port := freeTransportE2EPort(t, used)
	own := map[string]interface{}{"endpoint": a.URL, "enabled": true, "udp_address": fmt.Sprintf("127.0.0.1:%d", port), "max_bytes": 67108864}
	configure(a, own)
	b := start(1)
	waitForLLME2ECluster(t, a.Client, a.URL, b.URL, admin)
	configure(b, map[string]interface{}{"endpoint": b.URL, "enabled": true})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("A logs:\n%s\nB logs:\n%s", a.Process.logs.String(), b.Process.logs.String())
		}
	})
	row := func(table, ref string) map[string]interface{} {
		t.Helper()
		return accessGroupsE2ERequestJSON(t, a.Client, "GET", a.URL+"/api/"+table+"/"+ref, admin, nil, 200).(map[string]interface{})["data"].(map[string]interface{})["attributes"].(map[string]interface{})
	}
	wait := func(label string, check func() bool) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for !check() {
			if time.Now().After(deadline) {
				t.Fatal(label)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	marker := davE2ERequest(a.Client, "GET", a.URL+"/_config/backend/runtime.restart", admin, "", "", nil)
	davE2EExpect(t, marker, 200)
	pidA, pidB := a.Process.processGroupID, b.Process.processGroupID
	roomA := accessGroupsE2ECreateRecord(t, a.Client, a.URL, admin, "rtc_room", map[string]interface{}{"name": "rebind A", "enable": true})
	roomB := accessGroupsE2ECreateRecord(t, b.Client, b.URL, admin, "rtc_room", map[string]interface{}{"name": "anchor B", "enable": true})
	// Bounded recovery helper admits only once its local RTC generation is enabled.
	pending := rtcE2EJoinAfterFailure(t, a, admin, roomA)
	readyB := rtcE2EJoinAfterFailure(t, b, admin, roomB)
	rtcE2EAction(t, b, admin, "rtc_session", "close", readyB, nil)
	ivf := mediaFixtureBytes(t, "ivf")
	size := int(binary.LittleEndian.Uint32(ivf[32:36]))
	frame := ivf[44 : 44+size]
	peerA := newSFUE2EPeer(t, a, admin, roomA, frame)
	peerB := newSFUE2EPeer(t, b, admin, roomB, frame)
	oldA, oldB := row("rtc_session", peerA.session), row("rtc_session", peerB.session)
	oldPort := own["udp_address"].(string)
	own["udp_address"] = fmt.Sprintf("127.0.0.1:%d", freeTransportE2EPort(t, used))
	own["max_bytes"] = 33554432
	configure(a, own)
	wait("local peer and pending admission were not drained", func() bool {
		return row("rtc_session", peerA.session)["state"] == "closed" && row("rtc_session", pending)["state"] == "closed"
	})
	fresh := rtcE2EJoinAfterFailure(t, a, admin, roomA)
	if row("rtc_session", fresh)["node_id"] == oldA["node_id"] {
		t.Fatal("local generation did not change")
	}
	rtcE2EAction(t, a, admin, "rtc_session", "close", fresh, nil)
	// The old listener is released and the new one owns its configured UDP port.
	conn, err := net.ListenPacket("udp", oldPort)
	if err != nil {
		t.Fatal("old UDP listener leaked", err)
	}
	conn.Close()
	wait("new UDP listener not bound", func() bool {
		c, e := net.ListenPacket("udp", own["udp_address"].(string))
		if e == nil {
			c.Close()
		}
		return e != nil
	})
	rebound := newSFUE2EPeer(t, a, admin, roomA, frame)
	anchor := func() {
		t.Helper()
		v := row("rtc_session", peerB.session)
		if v["node_id"] != oldB["node_id"] || v["generation"] != oldB["generation"] || peerB.pc.ConnectionState().String() != "connected" {
			t.Fatal("unaffected node call changed", v)
		}
	}
	anchor()
	// A valid configuration with an occupied socket drains once, then restores
	// the last working transport; unchanged rejected settings do not loop drains.
	occupied, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	goodPort := own["udp_address"]
	own["udp_address"] = occupied.LocalAddr().String()
	rawRejected, _ := json.Marshal(own)
	ftpE2ESetConfig(t, a.Client, a.URL, admin, "rtc.node."+rtcE2ELocalMember(t, a, admin), string(rawRejected))
	wait("failed rebind did not drain old generation", func() bool { return row("rtc_session", rebound.session)["state"] == "closed" })
	rollbackReady := rtcE2EJoinAfterFailure(t, a, admin, roomA)
	rtcE2EAction(t, a, admin, "rtc_session", "close", rollbackReady, nil)
	restored := newSFUE2EPeer(t, a, admin, roomA, frame)
	time.Sleep(2500 * time.Millisecond)
	if restored.pc.ConnectionState().String() != "connected" {
		t.Fatal("unchanged failed setting repeatedly drained restored runtime")
	}
	status := transportE2EGetJSON(t, a.Client, a.URL+"/statistics", admin).(map[string]interface{})["rtc"].(map[string]interface{})
	if status["state"] != "failed" || status["last_error"] != "rebind_failed" || status["desired_revision"] == status["applied_revision"] || status["ready"] != true {
		t.Fatal("rollback lost failed desired settings receipt", status)
	}
	anchor()
	own["udp_address"] = goodPort
	own["enabled"] = false
	configure(a, own)
	wait("disable did not settle active session", func() bool { return row("rtc_session", restored.session)["state"] == "closed" })
	wait("disable did not release UDP listener", func() bool {
		c, e := net.ListenPacket("udp", goodPort.(string))
		if e == nil {
			c.Close()
		}
		return e == nil
	})
	anchor()
	own["enabled"] = true
	configure(a, own)
	enabled := rtcE2EJoinAfterFailure(t, a, admin, roomA)
	rtcE2EAction(t, a, admin, "rtc_session", "close", enabled, nil)
	// Common changes rebind B; A's explicit max_bytes override preserves its call.
	stableA := newSFUE2EPeer(t, a, admin, roomA, frame)
	ftpE2ESetConfig(t, a.Client, a.URL, admin, "rtc.config", `{"udp_address":"127.0.0.1:0","session_seconds":180,"setup_seconds":30,"max_bytes":16777216}`)
	wait("shared default did not rebind affected member", func() bool { return row("rtc_session", peerB.session)["state"] == "closed" })
	if stableA.pc.ConnectionState().String() != "connected" {
		t.Fatal("shared default replaced unaffected effective configuration")
	}
	final := davE2ERequest(a.Client, "GET", a.URL+"/_config/backend/runtime.restart", admin, "", "", nil)
	davE2EExpect(t, final, 200)
	if final.body != marker.body || a.Process.processGroupID != pidA || b.Process.processGroupID != pidB {
		t.Fatal("RTC config restarted process or changed shared restart marker")
	}
	t.Log("local enable, policy/UDP rebind, pending settlement, bind rollback, disable/re-enable, and effective shared-default isolation passed without process restart")
}
