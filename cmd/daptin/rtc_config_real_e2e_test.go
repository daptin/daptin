package main

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/daptin/daptin/server/resource"
	"github.com/daptin/daptin/server/rtc"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

func TestRTCNativeTURNBackendConfigurationRealE2E(t *testing.T) {
	requireRealE2E(t)
	// Stale process variables must never override the administrator's settings.
	t.Setenv("DAPTIN_RTC_TURN_PUBLIC_IP", "198.51.100.99")
	t.Setenv("DAPTIN_RTC_TURN_HOSTNAME", "wrong.example.com")
	f := startDaptinE2E(t, transportE2EDaptinOptions{})
	admin := f.SignupAdmin(t)
	member := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "turn-config-member")
	credential := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "credential", map[string]interface{}{"name": "Backend native TURN", "content": `{"turn_secret":"backend-config-secret-at-least-32-bytes"}`})
	used := map[int]bool{}
	port := freeTransportE2EPortPair(t, used) + 1
	tlsPort := freeTransportE2EPort(t, used)
	turn := map[string]interface{}{"public_ip": "127.0.0.1", "hostname": "localhost", "listen": fmt.Sprintf("0.0.0.0:%d", port), "tls_listen": fmt.Sprintf("127.0.0.1:%d", tlsPort), "min_port": 49160, "max_port": 49215, "credential_id": credential, "peers": []string{"127.0.0.0/8"}}
	cfg := map[string]interface{}{"udp_address": "127.0.0.1:0", "turn": turn}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.config", string(raw))
	accessGroupsE2EAssertStatus(t, f.Client, "GET", f.URL+"/_config/backend/rtc.config", member, nil, 403)
	accessGroupsE2EAssertStatus(t, f.Client, "POST", f.URL+"/_config/backend/rtc.config", member, map[string]interface{}{"turn": map[string]interface{}{"public_ip": "203.0.113.99"}}, 403)
	saved := accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/_config/backend/rtc.config", admin, nil, 200).(map[string]interface{})
	if saved["turn"].(map[string]interface{})["public_ip"] != "127.0.0.1" {
		t.Fatal("denied config write changed settings")
	}
	cert := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "certificate", map[string]interface{}{"hostname": "localhost"})
	transportE2EPostJSON(t, f.Client, f.URL+"/action/certificate/generate_self_certificate", admin, map[string]interface{}{"attributes": map[string]interface{}{"certificate_id": cert}})
	room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "rtc_room", map[string]interface{}{"name": "Backend configured relay", "enable": true})
	var nodeRuntime interface{}
	for i, ip := range []string{"127.0.0.1", "127.0.0.2", "127.0.0.2"} {
		hostname := []string{"localhost", "updated.localhost", "updated.localhost"}[i]
		turn["public_ip"], turn["hostname"] = ip, hostname
		if i == 1 {
			cert := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "certificate", map[string]interface{}{"hostname": hostname})
			transportE2EPostJSON(t, f.Client, f.URL+"/action/certificate/generate_self_certificate", admin, map[string]interface{}{"attributes": map[string]interface{}{"certificate_id": cert}})
			raw, err := json.Marshal(map[string]interface{}{"endpoint": f.URL, "turn": map[string]string{"public_ip": ip, "hostname": hostname}})
			if err != nil {
				t.Fatal(err)
			}
			ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.node."+rtcE2ELocalMember(t, f, admin), string(raw))
		}
		if i == 0 {
			ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.enabled", "true")
		}
		if i == 2 {
			port = freeTransportE2EPortPair(t, used) + 1
			tlsPort = freeTransportE2EPort(t, used)
			turn["listen"] = fmt.Sprintf("0.0.0.0:%d", port)
			turn["tls_listen"] = fmt.Sprintf("127.0.0.1:%d", tlsPort)
			turn["min_port"] = 49216
			turn["max_port"] = 49231
			raw, _ := json.Marshal(cfg)
			ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.config", string(raw))
		}
		deadline := time.Now().Add(15 * time.Second)
		for {
			conn, e := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", fmt.Sprintf("127.0.0.1:%d", tlsPort), &tls.Config{InsecureSkipVerify: true, ServerName: hostname})
			ready := false
			if e == nil {
				ready = conn.ConnectionState().PeerCertificates[0].VerifyHostname(hostname) == nil
				conn.Close()
			}
			if ready {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("TURN TLS configuration not applied", e)
			}
			time.Sleep(100 * time.Millisecond)
		}

		session := rtcE2EAction(t, f, admin, "rtc_room", "join", room, map[string]interface{}{"request_id": uuid.NewString()})
		record := accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/rtc_session/"+session, admin, nil, 200).(map[string]interface{})["data"].(map[string]interface{})["attributes"].(map[string]interface{})
		if i == 0 {
			nodeRuntime = record["node_id"]
		} else if i == 1 && record["node_id"] != nodeRuntime {
			t.Fatal("node-local TURN update restarted runtime")
		}

		if i == 2 && record["node_id"] == nodeRuntime {
			t.Fatal("TURN listener rebind retained old runtime")
		}
		ws, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(f.URL, "http")+"/rtc/sessions/"+session+"/signal", http.Header{"Authorization": {"Bearer " + admin}})
		if err != nil {
			t.Fatalf("signal: %v %v", response, err)
		}
		ws.SetReadDeadline(time.Now().Add(10 * time.Second))
		var ready rtc.Message
		if err := ws.ReadJSON(&ready); err != nil {
			ws.Close()
			t.Fatal(err)
		}
		urls := map[string]bool{}
		for _, server := range ready.ICEServers {
			for _, url := range server.URLs {
				urls[url] = true
			}
			if server.Username == "" || server.Credential == nil {
				ws.Close()
				t.Fatal("native TURN credentials not issued")
			}
		}
		for _, url := range []string{fmt.Sprintf("turn:%s:%d?transport=udp", ip, port), fmt.Sprintf("turn:%s:%d?transport=tcp", ip, port), fmt.Sprintf("turns:%s:%d?transport=tcp", hostname, tlsPort)} {
			if !urls[url] {
				ws.Close()
				t.Fatalf("backend update not applied: missing %s", url)
			}
		}
		ws.Close()
		rtcE2EAction(t, f, admin, "rtc_session", "close", session, nil)
	}
}

func rtcE2ELocalMember(t *testing.T, f *daptinE2EFixture, admin string) string {
	t.Helper()
	stats := transportE2EGetJSON(t, f.Client, f.URL+"/statistics", admin).(map[string]interface{})
	value, ok := transportE2EPath(stats, "olric.member")
	member, valid := value.(string)
	if !ok || !valid || member == "" {
		t.Fatal("local Olric member unavailable", stats)
	}
	return member
}

func TestRTCBackendNodeConfigurationAndHarnessRealE2E(t *testing.T) {
	requireRealE2E(t)
	t.Setenv("DAPTIN_RTC_NODE", "stale-environment-node")
	f := startDaptinE2E(t, transportE2EDaptinOptions{})
	admin := f.SignupAdmin(t)
	member := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "node-config-member")
	address := rtcE2ELocalMember(t, f, admin)
	// Discovery and configuration use only the normal administrator HTTP surface.
	initial := mediaHarness(t, f, admin, "config")
	if initial["member"] != address || len(initial["members"].([]interface{})) != 1 || initial["members"].([]interface{})[0] != address {
		t.Fatal("harness discovered the wrong local member", initial)
	}
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.enabled", "true")
	file := filepath.Join(t.TempDir(), "rtc.json")
	for i := range 2 {
		key := resource.RTCNodeKey(address)
		cfg := map[string]interface{}{"udp_address": "127.0.0.1:0", "egress_bps": 8000000 + i*1000000}
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, raw, 0600); err != nil {
			t.Fatal(err)
		}
		report := mediaHarness(t, f, admin, "config", "--file", file, "--endpoint", f.URL)
		if report["member"] != address || report["node"].(map[string]interface{})["endpoint"] != f.URL {
			t.Fatal("harness configuration did not persist", report)
		}
		accessGroupsE2EAssertStatus(t, f.Client, "GET", f.URL+"/_config/backend/rtc.config", member, nil, 403)
		accessGroupsE2EAssertStatus(t, f.Client, "POST", f.URL+"/_config/backend/rtc.config", member, map[string]interface{}{"egress_bps": 1}, 403)
		accessGroupsE2EAssertStatus(t, f.Client, "GET", f.URL+"/statistics", member, nil, 403)
		accessGroupsE2EAssertStatus(t, f.Client, "POST", f.URL+"/_config/backend/rtc.node."+address, member, map[string]interface{}{"endpoint": "https://forged.example.com"}, 403)
		savedReport := mediaHarness(t, f, admin, "config")
		if savedReport["node"].(map[string]interface{})["endpoint"] != f.URL {
			t.Fatal("denied write changed advertisement endpoint")
		}
		saved := savedReport["config"].(map[string]interface{})
		if saved["egress_bps"] != float64(8000000+i*1000000) {
			t.Fatal("denied write changed backend binding")
		}
		room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "rtc_room", map[string]interface{}{"name": fmt.Sprintf("configured %d", i), "enable": true})
		probe := rtcE2EJoinAfterFailure(t, f, admin, room)
		rtcE2EAction(t, f, admin, "rtc_session", "close", probe, nil)
		joined := mediaHarness(t, f, admin, "rtc", "rtc_room", "join", room, "--attributes", fmt.Sprintf(`{"request_id":"node-config-%d"}`, i))
		session, ok := accessGroupsE2EFindString(joined, "reference_id")
		if !ok {
			t.Fatal("missing harness join receipt", joined)
		}
		row := accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/rtc_session/"+session, admin, nil, 200).(map[string]interface{})["data"].(map[string]interface{})["attributes"].(map[string]interface{})
		if row["node_key"] != key {
			t.Fatalf("selected %v, want backend key %s", row["node_key"], key)
		}
		mediaHarness(t, f, admin, "rtc", "rtc_session", "close", session)
	}
	// The shared enable switch also applies without the process restart action.
	room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "rtc_room", map[string]interface{}{"name": "shared toggle", "enable": true})
	session := rtcE2EJoinAfterFailure(t, f, admin, room)
	old := accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/rtc_session/"+session, admin, nil, 200).(map[string]interface{})["data"].(map[string]interface{})["attributes"].(map[string]interface{})
	marker := davE2ERequest(f.Client, http.MethodGet, f.URL+"/_config/backend/runtime.restart", admin, "", "", nil)
	davE2EExpect(t, marker, 200)
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.enabled", "false")
	deadline := time.Now().Add(15 * time.Second)
	for {
		record := accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/rtc_session/"+session, admin, nil, 200).(map[string]interface{})["data"].(map[string]interface{})["attributes"].(map[string]interface{})
		if record["state"] == "closed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("shared disable did not settle pending admission")
		}
		time.Sleep(100 * time.Millisecond)
	}
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.enabled", "true")
	fresh := rtcE2EJoinAfterFailure(t, f, admin, room)
	record := accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/rtc_session/"+fresh, admin, nil, 200).(map[string]interface{})["data"].(map[string]interface{})["attributes"].(map[string]interface{})
	if record["node_id"] == old["node_id"] {
		t.Fatal("shared enable retained drained generation")
	}
	mediaHarness(t, f, admin, "rtc", "rtc_session", "close", fresh)
	after := davE2ERequest(f.Client, http.MethodGet, f.URL+"/_config/backend/runtime.restart", admin, "", "", nil)
	davE2EExpect(t, after, 200)
	if after.body != marker.body {
		t.Fatal("shared enable switch wrote cluster restart marker")
	}

}

func TestRTCConfigurationApplicationStatusRealE2E(t *testing.T) {
	requireRealE2E(t)
	f := startDaptinE2E(t, transportE2EDaptinOptions{})
	admin := f.SignupAdmin(t)
	initial := rtcWaitConfiguration(t, f, admin)
	// A newly saved invalid input must never be acknowledged by an older applied
	// receipt, even before the watcher polls it. Diagnostic errors must be safe.
	secret := "DO_NOT_EXPOSE_CONFIGURATION_INPUT"
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.config", `{"max_bytes":"`+secret+`"}`)
	status := transportE2EGetJSON(t, f.Client, f.URL+"/statistics", admin).(map[string]interface{})["rtc"].(map[string]interface{})
	if status["desired_revision"] == status["applied_revision"] || status["state"] == "applied" {
		t.Fatal("stale receipt acknowledged new settings", status)
	}
	deadline := time.Now().Add(15 * time.Second)
	for status["state"] != "rejected" {
		if time.Now().After(deadline) {
			t.Fatal("missing configuration rejection", status)
		}
		time.Sleep(100 * time.Millisecond)
		status = transportE2EGetJSON(t, f.Client, f.URL+"/statistics", admin).(map[string]interface{})["rtc"].(map[string]interface{})
	}
	raw, _ := json.Marshal(status)
	if strings.Contains(string(raw), secret) || status["last_error"] != "invalid_configuration" || status["runtime_id"] != initial["runtime_id"] || status["applied_revision"] != initial["applied_revision"] {
		t.Fatal("unsafe or destructive rejection", status)
	}
	readback := mediaHarness(t, f, admin, "config")
	if readback["status"].(map[string]interface{})["state"] != "rejected" {
		t.Fatal("harness lost diagnostic status", readback)
	}
	rtcApplyConfig(t, f, admin, map[string]interface{}{"udp_address": "127.0.0.1:0"})
	applied := rtcWaitConfiguration(t, f, admin)
	if applied["enabled"] != true || applied["last_error"] != nil || applied["desired_revision"] != applied["applied_revision"] || applied["runtime_id"] == initial["runtime_id"] {
		t.Fatal("missing accepted receipt", applied)
	}
	denied := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "status-member")
	accessGroupsE2EAssertStatus(t, f.Client, "GET", f.URL+"/statistics", denied, nil, 403)
}
