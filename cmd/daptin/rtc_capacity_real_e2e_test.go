package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
	"github.com/pion/webrtc/v4"
)

// Opt-in measured SFU workload. The caller chooses bounded load, never privileges.
func TestRTCCapacityAndSoakRealE2E(t *testing.T) {
	requireRealE2E(t)
	if os.Getenv("DAPTIN_RTC_LOAD") != "1" {
		t.Skip("set DAPTIN_RTC_LOAD=1 for measured capacity work")
	}
	output := os.Getenv("DAPTIN_RTC_LOAD_RESULTS")
	if output == "" {
		t.Fatal("DAPTIN_RTC_LOAD_RESULTS is required")
	}
	if err := os.MkdirAll(filepath.Dir(output), 0700); err != nil {
		t.Fatal(err)
	}
	seconds := 20
	if value := os.Getenv("DAPTIN_RTC_LOAD_SECONDS"); value != "" {
		n, e := strconv.Atoi(value)
		if e != nil || n < 5 || n > 600 {
			t.Fatal("load seconds must be 5..600")
		}
		seconds = n
	}
	levels := []int{1, 4, 8, 16}
	if value := os.Getenv("DAPTIN_RTC_LOAD_VIEWERS"); value != "" {
		levels = nil
		for _, part := range strings.Split(value, ",") {
			n, e := strconv.Atoi(part)
			if e != nil || n < 1 || n > 32 {
				t.Fatal("viewer counts must be 1..32")
			}
			levels = append(levels, n)
		}
	}
	maximum := 0
	for _, n := range levels {
		if n > maximum {
			maximum = n
		}
	}
	var f *daptinE2EFixture
	var admin string
	if target := os.Getenv("DAPTIN_RTC_LOAD_URL"); target != "" {
		admin = os.Getenv("DAPTIN_RTC_LOAD_TOKEN")
		if admin == "" {
			t.Fatal("external staging admin token required")
		}
		f = &daptinE2EFixture{URL: strings.TrimRight(target, "/"), Client: &http.Client{Timeout: 30 * time.Second}, Process: &transportE2EDaptinProcess{logs: &lockedTransportE2EBuffer{}}}
	} else {
		f = startDaptinE2E(t, mailProtocolDatabase(t))
		admin = f.SignupAdmin(t)
	}
	// Preserve the staging node's network/TURN settings; all configuration enters
	// through the normal administrator API and local application receipt.
	cfg := map[string]interface{}{"udp_address": "0.0.0.0:0"}
	if os.Getenv("DAPTIN_RTC_LOAD_URL") != "" {
		response := accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/_config/backend/rtc.config", admin, nil, 200)
		raw, err := json.Marshal(response)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatal(err)
		}
	}
	cfg["session_seconds"] = 1800
	cfg["setup_seconds"] = 30
	cfg["max_sessions"] = 64
	cfg["max_bytes"] = int64(2 << 30)
	cfg["egress_bps"] = 100000000
	rtcApplyConfig(t, f, admin, cfg)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	names := []string{"rtc-load-publisher-" + suffix}
	for i := 0; i < maximum; i++ {
		names = append(names, fmt.Sprintf("rtc-load-viewer-%d-%s", i, suffix))
	}
	group, users := rtcQualificationTeam(t, f, admin, names)
	for i := range users {
		response := accessGroupsE2ERequestJSON(t, f.Client, "POST", f.URL+"/action/user_account/signin", "", map[string]interface{}{"attributes": map[string]interface{}{"email": users[i].Email, "password": users[i].Password}}, 200)
		token, ok := accessGroupsE2EFindString(response, "value")
		if !ok {
			t.Fatal("load account signin returned no token")
		}
		users[i].Token = token
	}
	command := exec.Command("ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=10", "-frames:v", "1", "-c:v", "libvpx", "-deadline", "realtime", "-cpu-used", "8", "-f", "ivf", "pipe:1")
	encoded, err := command.Output()
	if err != nil || len(encoded) < 44 {
		t.Fatalf("load fixture encoding: %v", err)
	}
	size := int(binary.LittleEndian.Uint32(encoded[32:36]))
	if size > len(encoded)-44 {
		t.Fatal("bad IVF fixture")
	}
	frame := encoded[44 : 44+size]
	relay := os.Getenv("DAPTIN_RTC_LOAD_RELAY") == "1"
	expectedRelay := map[string]float64{}
	report := map[string]interface{}{"relay_only": relay, "workload": "one VP8 intra-only 640x360 publisher at 10 video samples/s plus Opus silence at 50 audio samples/s; independent authenticated viewing accounts", "video_frame_bytes": len(frame), "sample_duration_seconds": seconds, "server": f.URL, "results": []interface{}{}}
	save := func() {
		data, _ := json.MarshalIndent(report, "", "  ")
		if err := os.WriteFile(output, data, 0600); err != nil {
			t.Error(err)
		}
	}
	defer func() { report["passed"] = !t.Failed(); save() }()
	for _, count := range levels {
		t.Run(fmt.Sprintf("viewers_%d", count), func(t *testing.T) {
			before := accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/statistics", admin, nil, 200).(map[string]interface{})
			runtime, ok := before["runtime"].(map[string]interface{})
			if !ok || runtime["cpu_seconds"] == nil || runtime["rss_bytes"] == nil || runtime["goroutines"] == nil {
				t.Fatal("server runtime metrics unavailable")
			}
			accessGroupsE2EAssertStatus(t, f.Client, "GET", f.URL+"/statistics", users[0].Token, nil, 403)
			var result map[string]interface{}
			room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, users[0].Token, "rtc_room", map[string]interface{}{"name": fmt.Sprintf("Load %d", count), "enable": true})
			accessGroupsE2ESetGrantPermission(t, f.Client, f.URL, admin, "rtc_room", room, group, auth.GroupPeek|auth.GroupRead|auth.GroupRefer|auth.GroupExecute)
			publisher := newSFUE2EPeerOn(t, f, users[0].Token, room, frame, "0.0.0.0:0", relay)
			for _, ref := range publisher.streams {
				accessGroupsE2ESetGrantPermission(t, f.Client, f.URL, admin, "rtc_stream", ref, group, auth.GroupPeek|auth.GroupRead|auth.GroupRefer)
			}
			peers := []*sfuE2EPeer{publisher}
			tokens := []string{users[0].Token}
			defer func() {
				for i, p := range peers {
					rtcE2EAction(t, f, tokens[i], "rtc_session", "close", p.session, nil)
					p.shutdown()
				}
				for i, p := range peers {
					deadline := time.Now().Add(10 * time.Second)
					for {
						row := rtcQualificationRow(t, f, admin, "rtc_session", p.session)
						if row["state"] == "closed" {
							if relay {
								n, _ := row["relay_bytes"].(float64)
								if n <= 0 || row["user_account_id"] != users[i].Reference {
									t.Errorf("missing native TURN usage or incorrect owner for %s", p.session)
								}
								expectedRelay[users[i].Reference] += n
							}
							break
						}
						if time.Now().After(deadline) {
							t.Error("load session did not settle")
							break
						}
						time.Sleep(100 * time.Millisecond)
					}
				}
				time.Sleep(3 * time.Second)
				after := accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/statistics", admin, nil, 200).(map[string]interface{})
				if result != nil {
					result["after_close"] = after["runtime"]
					result["passed"] = !t.Failed()
				}
			}()
			started := time.Now()
			connectMs := []float64{}
			for i := 0; i < count; i++ {
				at := time.Now()
				viewer := newSFUE2EPeerOn(t, f, users[i+1].Token, room, nil, "0.0.0.0:0", relay)
				peers = append(peers, viewer)
				tokens = append(tokens, users[i+1].Token)
				sub := rtcE2EAction(t, f, users[i+1].Token, "rtc_session", "subscribe", viewer.session, map[string]interface{}{"stream_id": publisher.streams["video"]})
				rtcE2EAction(t, f, users[i+1].Token, "rtc_sub", "quality", sub, map[string]interface{}{"max_bitrate": 8000000, "max_rid": ""})
				rtcE2EAction(t, f, users[i+1].Token, "rtc_session", "subscribe", viewer.session, map[string]interface{}{"stream_id": publisher.streams["audio"]})
				waitSFUPackets(t, viewer, publisher.streams["video"])
				connectMs = append(connectMs, float64(time.Since(at))/float64(time.Millisecond))
			}
			time.Sleep(2 * time.Second)
			// Resolve the viewer's negotiated SSRC from OnTrack, never from the
			// publisher or the first report in a map. Pion rewrites both senders.
			type progress struct {
				initial, previous int
				ssrc              uint32
				initialReports    int
			}
			tracks := make([]map[string]*progress, count)
			for i, p := range peers[1:] {
				tracks[i] = make(map[string]*progress)
				for _, kind := range []string{"video", "audio"} {
					stream := publisher.streams[kind]
					p.mu.Lock()
					n := p.counts[stream]
					ssrc := p.headers[stream].SSRC
					base := p.reports[ssrc].Count
					p.mu.Unlock()
					if n == 0 || ssrc == 0 || (kind == "audio" && ssrc == tracks[i]["video"].ssrc) {
						t.Fatalf("viewer %d missing distinct %s track: packets=%d ssrc=%d", i, kind, n, ssrc)
					}
					tracks[i][kind] = &progress{n, n, ssrc, base}
				}
			}
			samples := []interface{}{}
			at := time.Now()
			deadline := at.Add(time.Duration(seconds) * time.Second)
			for time.Now().Before(deadline) {
				time.Sleep(time.Second)
				counts := map[string][]int{"audio": {}, "video": {}}
				reports := []interface{}{}
				for i, p := range peers[1:] {
					current := p.receptionReports()
					for kind, track := range tracks[i] {
						n := p.count(publisher.streams[kind])
						if n <= track.previous {
							t.Errorf("viewer %d %s stalled at %d packets", i, kind, n)
						}
						track.previous = n
						counts[kind] = append(counts[kind], n-track.initial)
						rr, ok := current[track.ssrc]
						if !ok || rr.Count == 0 || time.Since(rr.At) > 3*time.Second {
							t.Errorf("viewer %d missing or stale %s receiver report for SSRC %d", i, kind, track.ssrc)
						}
					}
					reports = append(reports, current)
				}
				stats := accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/statistics", admin, nil, 200).(map[string]interface{})
				samples = append(samples, map[string]interface{}{"seconds": time.Since(at).Seconds(), "video_packets": counts["video"], "audio_packets": counts["audio"], "reception_reports": reports, "runtime": stats["runtime"]})
			}
			for i, p := range peers[1:] {
				current := p.receptionReports()
				if len(current) == 0 {
					t.Error("viewer emitted no captured RTCP receiver reports")
				}
				for kind, track := range tracks[i] {
					if current[track.ssrc].Count <= track.initialReports {
						t.Errorf("viewer %d %s receiver reports did not advance for SSRC %d", i, kind, track.ssrc)
					}
				}
			}
			endpoints := []interface{}{}
			for _, p := range peers {
				if relay {
					pair, err := p.pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
					if err != nil || pair == nil || pair.Local.Typ != webrtc.ICECandidateTypeRelay {
						t.Errorf("session %s did not select TURN: %v (%v)", p.session, pair, err)
					}
				}
				endpoints = append(endpoints, map[string]interface{}{"session": p.session, "connection_state": p.pc.ConnectionState().String(), "stats": p.pc.GetStats()})
			}
			result = map[string]interface{}{"endpoints": endpoints, "before": before["runtime"], "viewers": count, "sessions": len(peers), "ramp_seconds": time.Since(started).Seconds() - time.Since(at).Seconds(), "admission_to_media_ms": connectMs, "measured_seconds": time.Since(at).Seconds(), "samples": samples, "passed": !t.Failed()}
			report["results"] = append(report["results"].([]interface{}), result)
			save()
		})
	}
	// Write ordinary usage state, not a second billing ledger.
	usages := accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/api_usage?page[size]=200", admin, nil, 200)
	report["usage"] = usages
	rows := accessGroupsE2EDataArray(t, usages)
	for _, entry := range rows {
		a := entry.(map[string]interface{})["attributes"].(map[string]interface{})
		if a["request_type"] != "rtc_session" {
			continue
		}
		owner, _ := a["user_account_id"].(string)
		if _, ok := expectedRelay[owner]; ok {
			measures, _ := a["measures"].(map[string]interface{})
			n, _ := measures["rtc_relay_bytes"].(float64)
			expectedRelay[owner] -= n
		}
		if a["state"] == "held" {
			t.Error("load session retained a reservation")
		}
	}
	for owner, delta := range expectedRelay {
		if delta != 0 {
			t.Errorf("TURN usage mismatch for %s: delta %v", owner, delta)
		}
	}
	t.Logf("Capacity evidence: %s", output)
}
