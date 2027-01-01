package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
)

func TestRTCBrowserRelayProof(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node required for browser harness checks")
	}
	if out, err := exec.Command("node", "--test", "scripts/testing/webrtc-browser-check.test.cjs").CombinedOutput(); err != nil {
		t.Fatalf("browser relay proof: %v\n%s", err, out)
	}
}

func TestRTCBrowserNetworkAndNativeTURNRealE2E(t *testing.T) {
	requireRealE2E(t)
	module := os.Getenv("DAPTIN_E2E_PLAYWRIGHT_MODULE")
	if module == "" {
		t.Skip("set DAPTIN_E2E_PLAYWRIGHT_MODULE for browser qualification")
	}
	var f *daptinE2EFixture
	var admin, appURL string
	external := os.Getenv("DAPTIN_RTC_BROWSER_URL") != ""
	if external {
		admin = os.Getenv("DAPTIN_RTC_BROWSER_TOKEN")
		appURL = os.Getenv("DAPTIN_RTC_BROWSER_APP_URL")
		if admin == "" || appURL == "" {
			t.Fatal("explicit staging admin token and app URL required")
		}
		f = &daptinE2EFixture{URL: strings.TrimRight(os.Getenv("DAPTIN_RTC_BROWSER_URL"), "/"), Client: &http.Client{Timeout: 30 * time.Second}, Process: &transportE2EDaptinProcess{logs: &lockedTransportE2EBuffer{}}}
	} else {
		f, admin, appURL = rtcLocalBrowserFixture(t)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	group, accounts := rtcQualificationTeam(t, f, admin, []string{"rtc-browser-presenter-" + suffix, "rtc-browser-viewer-" + suffix})
	output := os.Getenv("DAPTIN_RTC_BROWSER_RESULTS")
	if output == "" {
		output = t.TempDir()
	}
	if err := os.MkdirAll(output, 0700); err != nil {
		t.Fatal(err)
	}
	engines := []string{"chromium", "firefox", "webkit"}
	if value := os.Getenv("DAPTIN_RTC_BROWSER_ENGINES"); value != "" {
		engines = strings.Split(value, ",")
	}
	soak := 0
	if value := os.Getenv("DAPTIN_RTC_BROWSER_SOAK_SECONDS"); value != "" {
		var err error
		soak, err = strconv.Atoi(value)
		if err != nil || soak < 0 || soak > 1800 {
			t.Fatal("browser soak must be 0..1800 seconds")
		}
	}
	profiles := []string{"auto", "relay-udp", "relay-tcp"}
	if external {
		profiles = append(profiles, "relay-tls")
	}
	if value := os.Getenv("DAPTIN_RTC_BROWSER_PROFILES"); value != "" {
		profiles = strings.Split(value, ",")
	}
	deviceOrigin := os.Getenv("DAPTIN_RTC_BROWSER_DEVICE_ORIGIN")
	input, _ := json.Marshal(map[string]interface{}{"deviceOrigin": deviceOrigin, "soakSeconds": soak, "playwrightModule": module, "loopback": !external, "appURL": appURL, "baseURL": f.URL, "output": output, "group": group, "engines": engines, "profiles": profiles, "publisher": map[string]string{"email": accounts[0].Email, "password": accounts[0].Password}, "viewer": map[string]string{"email": accounts[1].Email, "password": accounts[1].Password}})
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(soak)*time.Second+7*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, "node", "scripts/testing/webrtc-browser-check.cjs")
	command.Stdin = bytes.NewReader(input)
	sampleStop := make(chan struct{})
	sampleDone := make(chan []map[string]interface{}, 1)
	measuredAt := time.Now()
	go func() {
		samples := []map[string]interface{}{}
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-sampleStop:
				sampleDone <- samples
				return
			case <-ticker.C:
				// Runtime counters use the existing administrator statistics surface.
				req, _ := http.NewRequest("GET", f.URL+"/statistics", nil)
				req.Header.Set("Authorization", "Bearer "+admin)
				response, e := f.Client.Do(req)
				sample := map[string]interface{}{"seconds": time.Since(measuredAt).Seconds()}
				if e != nil {
					sample["error"] = e.Error()
				} else {
					var stats map[string]interface{}
					e = json.NewDecoder(response.Body).Decode(&stats)
					response.Body.Close()
					if e != nil {
						sample["error"] = e.Error()
					} else {
						sample["runtime"] = stats["runtime"]
					}
				}
				samples = append(samples, sample)
			}
		}
	}()
	data, err := command.CombinedOutput()
	close(sampleStop)
	samples := <-sampleDone
	sampleJSON, _ := json.MarshalIndent(samples, "", "  ")
	if e := os.WriteFile(filepath.Join(output, "server-process.json"), sampleJSON, 0600); e != nil {
		t.Fatal(e)
	}
	if err != nil {
		t.Fatalf("browser: %v\n%s\n%s", err, data, f.Process.logs.String())
	}
	var result struct {
		Room   string `json:"room"`
		Device *struct {
			Session    string `json:"session"`
			Width      int    `json:"width"`
			Height     int    `json:"height"`
			SampleRate int    `json:"sampleRate"`
		} `json:"device"`
		Sessions []string                 `json:"sessions"`
		Results  []map[string]interface{} `json:"results"`
	}
	if err = json.Unmarshal(data, &result); err != nil {
		t.Fatalf("browser report: %v %s", err, data)
	}
	if len(result.Results) != len(engines)*len(profiles) {
		t.Fatalf("incomplete browser matrix: %+v", result)
	}
	deadline := time.Now().Add(10 * time.Second)
	sessionRows := map[string]map[string]interface{}{}
	expectedUsage := map[string]int{}
	expectedRelay := map[string]float64{}
	for _, session := range result.Sessions {
		for {
			row := rtcQualificationRow(t, f, admin, "rtc_session", session)
			if row["state"] == "closed" {
				owner, _ := row["user_account_id"].(string)
				if owner != accounts[0].Reference && owner != accounts[1].Reference {
					t.Fatal("browser session has wrong billing owner")
				}
				relay, ok := row["relay_bytes"].(float64)
				if !ok {
					t.Fatal("browser session has no durable relay usage")
				}
				sessionRows[session] = row
				expectedUsage[owner]++
				expectedRelay[owner] += relay
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("browser session did not settle: %+v", row)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	usages := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/api_usage?page[size]=200", admin, nil, 200))
	for _, sample := range result.Results {
		profile, _ := sample["profile"].(string)
		if strings.HasPrefix(profile, "relay-") {
			session, _ := sample["session"].(string)
			row := sessionRows[session]
			if row == nil || row["user_account_id"] != accounts[1].Reference || row["relay_bytes"].(float64) <= 0 {
				t.Fatalf("%s session has no native TURN payload usage", profile)
			}
		}
	}
	if len(profiles) == 1 && profiles[0] == "relay-tls" {
		for i, session := range result.Sessions {
			owner := accounts[1].Reference
			if i == 0 {
				owner = accounts[0].Reference
			}
			row := sessionRows[session]
			if row["user_account_id"] != owner || row["relay_bytes"].(float64) <= 0 {
				t.Fatal("TURN/TLS admission missing owner or relay traffic")
			}
		}
	}
	if deviceOrigin != "" {
		d := result.Device
		if d == nil || d.Width <= 0 || d.Height <= 0 || d.SampleRate <= 0 {
			t.Fatal("missing live camera and microphone settings")
		}
		row := sessionRows[d.Session]
		if row == nil || row["user_account_id"] != accounts[0].Reference || row["relay_bytes"].(float64) <= 0 {
			t.Fatal("device publisher has no native TURN payload usage")
		}
	}
	usageCount := map[string]int{}
	meteredRelay := map[string]float64{}
	for _, entry := range usages {
		a := entry.(map[string]interface{})["attributes"].(map[string]interface{})
		owner, _ := a["user_account_id"].(string)
		if a["request_type"] == "rtc_session" && expectedUsage[owner] > 0 {
			if a["state"] == "held" {
				t.Fatal("browser retained reservation")
			}
			usageCount[owner]++
			if measures, ok := a["measures"].(map[string]interface{}); ok {
				if n, ok := measures["rtc_relay_bytes"].(float64); ok {
					meteredRelay[owner] += n
				}
			}
		}
	}
	for owner, count := range expectedUsage {
		if usageCount[owner] != count || meteredRelay[owner] != expectedRelay[owner] {
			t.Fatalf("browser session/usage settlement mismatch for %s: count %d/%d relay %v/%v", owner, usageCount[owner], count, meteredRelay[owner], expectedRelay[owner])
		}
	}
	settlement, _ := json.MarshalIndent(map[string]interface{}{"session_count": expectedUsage, "usage_count": usageCount, "session_relay_bytes": expectedRelay, "metered_relay_bytes": meteredRelay}, "", "  ")
	if err := os.WriteFile(filepath.Join(output, "browser-settlement.json"), settlement, 0600); err != nil {
		t.Fatal(err)
	}

	if regexp.MustCompile(`(?:\?|&)token=eyJ[A-Za-z0-9._-]+`).MatchString(f.Process.logs.String()) {
		t.Fatal("browser bearer token reached request logs")
	}
	t.Logf("Browser evidence: %s", filepath.Join(output, "browser-results.json"))
}

func jsonNumber(value int) string { b, _ := json.Marshal(value); return string(b) }

type rtcTestAccount struct{ Email, Password, Token, Reference string }

func rtcQualificationTeam(t *testing.T, f *daptinE2EFixture, admin string, names []string) (string, []rtcTestAccount) {
	t.Helper()
	group := accessGroupsE2ECreateUsergroup(t, f.Client, f.URL, admin, "RTC qualification "+names[0])
	users := []rtcTestAccount{}
	for _, name := range names {
		token := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, name)
		ref := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", name+"@test.local")
		accessGroupsE2EAssertStatus(t, f.Client, "POST", f.URL+"/api/user_account/"+ref+"/relationships/usergroup_id", admin, map[string]interface{}{"data": []map[string]string{{"type": "usergroup", "id": group}}}, 204)
		users = append(users, rtcTestAccount{name + "@test.local", "testpass123", token, ref})
	}
	// Group directory visibility permits references, not membership or room access.
	accessGroupsE2EAssertStatus(t, f.Client, "PATCH", f.URL+"/api/usergroup/"+group, admin, accessGroupsE2ERecordPayload("usergroup", group, map[string]interface{}{"permission": int64(auth.UserCRUD | auth.GuestPeek | auth.GuestRead | auth.GuestRefer)}), 200)
	for _, table := range []string{"rtc_room", "rtc_session", "rtc_stream", "rtc_sub", "usergroup"} {
		ref := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "world", "table_name", table)
		accessGroupsE2ESetGrantPermission(t, f.Client, f.URL, admin, "world", ref, group, auth.GroupCRUD|auth.GroupExecute)
	}
	for _, pair := range [][2]string{{"rtc_room", "join"}, {"rtc_session", "close"}, {"rtc_session", "publish"}, {"rtc_session", "subscribe"}, {"rtc_stream", "mute"}, {"rtc_stream", "unmute"}, {"rtc_sub", "unsubscribe"}, {"rtc_sub", "quality"}} {
		accessGroupsE2EGrantActionsExecute(t, f.Client, f.URL, admin, pair[0], pair[1])
	}
	return group, users
}

func rtcLocalBrowserFixture(t *testing.T) (*daptinE2EFixture, string, string) {
	t.Helper()
	f := startDaptinE2E(t, transportE2EDaptinOptions{})
	admin := f.SignupAdmin(t)
	return f, admin, rtcServeBrowserExamples(t, f, admin)
}

func rtcServeBrowserExamples(t *testing.T, f *daptinE2EFixture, admin string, directRooms ...string) string {
	t.Helper()
	app := httptest.NewServer(http.FileServer(http.Dir("examples/webrtc")))
	t.Cleanup(app.Close)
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	content, _ := json.Marshal(map[string]string{"turn_secret": hex.EncodeToString(secret)})
	credential := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "credential", map[string]interface{}{"name": "Native TURN", "content": string(content)})
	cors, _ := json.Marshal(map[string]interface{}{"version": "1", "allowed_origins": []string{app.URL}, "allowed_methods": []string{"GET", "POST", "PATCH", "DELETE"}, "allowed_headers": []string{"Authorization", "Content-Type"}, "exposed_headers": []string{"Location", "ETag", "Link"}, "allow_credentials": false, "max_age": 60})
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "cors.config", string(cors))
	cert := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "certificate", map[string]interface{}{"hostname": "localhost"})
	transportE2EPostJSON(t, f.Client, f.URL+"/action/certificate/generate_self_certificate", admin, map[string]interface{}{"attributes": map[string]interface{}{"certificate_id": cert}})
	// CORS is owned by the HTTP runtime; RTC settings below apply locally.
	transportE2EPostJSON(t, f.Client, f.URL+"/action/world/restart_daptin", admin, map[string]interface{}{"attributes": map[string]interface{}{}})
	waitForAdminRestart(t, f.Client, f.URL)
	// Choose after restart. The second port is probed for both TCP and UDP.
	port := freeTransportE2EPortPair(t, map[int]bool{}) + 1
	rtcApplyConfig(t, f, admin, map[string]interface{}{"udp_address": "127.0.0.1:0", "session_seconds": 600, "p2p_rooms": directRooms, "setup_seconds": 30, "max_bytes": 1 << 30, "origins": []string{app.URL}, "turn": map[string]interface{}{"public_ip": "127.0.0.1", "hostname": "localhost", "listen": "127.0.0.1:" + jsonNumber(port), "tls_listen": "127.0.0.1:0", "min_port": 49160, "max_port": 49287, "credential_id": credential, "peers": []string{"127.0.0.0/8"}}})
	return app.URL
}
