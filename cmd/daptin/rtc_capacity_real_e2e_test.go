package main

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
	"github.com/pion/webrtc/v4"
	"github.com/shirou/gopsutil/v4/process"
)

// Opt-in measured SFU workload. The caller chooses bounded load, never privileges.
func TestRTCCapacityAndSoakRealE2E(t *testing.T) {
	requireRealE2E(t)
	if os.Getenv("DAPTIN_RTC_LOAD") != "1" {
		t.Skip("set DAPTIN_RTC_LOAD=1 for measured capacity work")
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
	rtcMeasureLoad(t, rtcWorkload{publishers: 1, rooms: 1}, levels, seconds)
}

// Extended profiles never override the release gate's bounds or defaults.
type rtcWorkload struct {
	publishers, rooms int
}

func TestRTCExtendedCapacityRealE2E(t *testing.T) {
	requireRealE2E(t)
	profile := os.Getenv("DAPTIN_RTC_WORKLOAD")
	if profile == "" {
		t.Skip("set DAPTIN_RTC_WORKLOAD to run a native TURN workload")
	}
	if os.Getenv("DAPTIN_RTC_LOAD_RELAY") != "1" || os.Getenv("DAPTIN_RTC_LOAD") != "1" {
		t.Fatal("extended measurements require load and native TURN opt-in")
	}
	w := rtcWorkload{1, 1}
	count, seconds, cycles := 16, 1800, 1
	switch profile {
	case "webinar16":
	case "webinar32":
		count = 32
	case "webinar64":
		count = 64
	case "conference":
		w, count, seconds = rtcWorkload{4, 1}, 12, 300
	case "rooms":
		w, count, seconds = rtcWorkload{4, 4}, 12, 300
	case "churn":
		count, seconds, cycles = 4, 10, 6
	case "endurance8h":
		cycles = 16
	case "endurance24h":
		cycles = 48
	default:
		t.Fatal("unknown RTC workload")
	}
	levels := make([]int, cycles)
	for i := range levels {
		levels[i] = count
	}
	rtcMeasureLoad(t, w, levels, seconds)
}

func rtcMeasureLoad(t *testing.T, w rtcWorkload, levels []int, seconds int) {
	output := os.Getenv("DAPTIN_RTC_LOAD_RESULTS")
	if output == "" {
		t.Fatal("DAPTIN_RTC_LOAD_RESULTS is required")
	}
	if err := os.MkdirAll(filepath.Dir(output), 0700); err != nil {
		t.Fatal(err)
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
	listen := "0.0.0.0:0"
	if os.Getenv("DAPTIN_RTC_LOAD_URL") == "" && os.Getenv("DAPTIN_RTC_LOAD_RELAY") == "1" {
		listen = "127.0.0.1:0"
		cfg["udp_address"] = listen
		cfg["turn"] = rtcLocalLoadTURN(t, f, admin)
	}
	cfg["session_seconds"] = 1800
	cfg["setup_seconds"] = 30
	if seconds == 1800 {
		cfg["session_seconds"] = 3600
	}
	cfg["max_sessions"] = max(64, maximum+w.publishers)
	cfg["max_bytes"] = int64(2 << 30)
	cfg["egress_bps"] = 100000000
	rtcApplyConfig(t, f, admin, cfg)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	names := []string{}
	for i := 0; i < w.publishers; i++ {
		names = append(names, fmt.Sprintf("rtc-load-publisher-%d-%s", i, suffix))
	}
	for i := 0; i < maximum; i++ {
		names = append(names, fmt.Sprintf("rtc-load-viewer-%d-%s", i, suffix))
	}
	group, users := rtcQualificationTeam(t, f, admin, names)
	refresh := func(t *testing.T) {
		for i := range users {
			response := accessGroupsE2ERequestJSON(t, f.Client, "POST", f.URL+"/action/user_account/signin", "", map[string]interface{}{"attributes": map[string]interface{}{"email": users[i].Email, "password": users[i].Password}}, 200)
			token, ok := accessGroupsE2EFindString(response, "value")
			if !ok {
				t.Fatal("load account signin returned no token")
			}
			users[i].Token = token
		}
	}
	refresh(t)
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
	report := map[string]interface{}{"relay_only": relay, "workload": "VP8 intra-only 640x360 publisher at 10 video samples/s plus Opus silence at 50 audio samples/s; independent authenticated viewing accounts", "video_frame_bytes": len(frame), "sample_duration_seconds": seconds, "server": f.URL, "results": []interface{}{}}
	report["publishers"], report["rooms"] = w.publishers, w.rooms
	if relay {
		turn, ok := cfg["turn"].(map[string]interface{})
		if !ok {
			t.Fatal("native TURN configuration missing")
		}
		report["relay_min_port"], report["relay_max_port"] = turn["min_port"], turn["max_port"]
	}
	generator, err := process.NewProcess(int32(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	report["generator_cpus"] = runtime.NumCPU()
	report["cycles"] = len(levels)
	save := func() {
		data, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			t.Error(err)
			return
		}
		if err := os.WriteFile(output, data, 0600); err != nil {
			t.Error(err)
		}
	}
	defer func() { report["passed"] = !t.Failed(); save() }()
	for cycle, count := range levels {
		t.Run(fmt.Sprintf("viewers_%d", count), func(t *testing.T) {
			if cycle > 0 && seconds == 1800 {
				refresh(t)
			}
			before := accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/statistics", admin, nil, 200).(map[string]interface{})
			runtime, ok := before["runtime"].(map[string]interface{})
			if !ok || runtime["cpu_seconds"] == nil || runtime["rss_bytes"] == nil || runtime["goroutines"] == nil {
				t.Fatal("server runtime metrics unavailable")
			}
			accessGroupsE2EAssertStatus(t, f.Client, "GET", f.URL+"/statistics", users[0].Token, nil, 403)
			closed := map[string]interface{}{}
			result := map[string]interface{}{"before": before["runtime"], "viewers": count, "closed": closed, "passed": false}
			report["results"] = append(report["results"].([]interface{}), result)
			rooms := make([]string, w.rooms)
			var peers []*sfuE2EPeer
			var tokens []string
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
							closed[p.session] = map[string]interface{}{"index": i, "reason": row["reason"], "used_seconds": row["used_seconds"], "used_bytes": row["used_bytes"], "relay_bytes": row["relay_bytes"], "max_bytes": row["max_bytes"]}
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

				result["after_close"] = after["runtime"]
				result["passed"] = !t.Failed()
				if len(levels) > 6 {
					// Retaining hours of raw reports in the generator distorts RSS.
					part := fmt.Sprintf("%s.%02d.json", output, cycle+1)
					data, err := json.Marshal(result)
					if err != nil {
						t.Fatal(err)
					}
					if err = os.WriteFile(part, data, 0600); err != nil {
						t.Fatal(err)
					}
					delete(result, "samples")
					delete(result, "endpoints")
					result["evidence"] = filepath.Base(part)
				}
				save()

			}()
			for i := range rooms {
				rooms[i] = accessGroupsE2ECreateRecord(t, f.Client, f.URL, users[i].Token, "rtc_room", map[string]interface{}{"name": fmt.Sprintf("Load %d room %d %s", count, i, suffix), "enable": true})
				accessGroupsE2ESetGrantPermission(t, f.Client, f.URL, admin, "rtc_room", rooms[i], group, auth.GroupPeek|auth.GroupRead|auth.GroupRefer|auth.GroupExecute)
			}
			for i := 0; i < w.publishers; i++ {
				token := users[i].Token
				publisher := newSFUE2EPeerOn(t, f, token, rooms[i%w.rooms], frame, listen, relay)
				peers = append(peers, publisher)
				tokens = append(tokens, token)
				for _, ref := range publisher.streams {
					accessGroupsE2ESetGrantPermission(t, f.Client, f.URL, admin, "rtc_stream", ref, group, auth.GroupPeek|auth.GroupRead|auth.GroupRefer)
				}
			}
			started := time.Now()
			connectMs := []float64{}
			streams := make([]map[string]string, count)
			order := make([][]string, count)
			for i := 0; i < count; i++ {
				at := time.Now()
				token := users[i+w.publishers].Token
				viewer := newSFUE2EPeerOn(t, f, token, rooms[i%w.rooms], nil, listen, relay)
				peers = append(peers, viewer)
				tokens = append(tokens, token)
				streams[i] = map[string]string{}
				for j := i % w.rooms; j < w.publishers; j += w.rooms {
					publisher := peers[j]
					for _, kind := range []string{"video", "audio"} {
						stream := publisher.streams[kind]
						sub := rtcE2EAction(t, f, token, "rtc_session", "subscribe", viewer.session, map[string]interface{}{"stream_id": stream})
						if kind == "video" {
							rtcE2EAction(t, f, token, "rtc_sub", "quality", sub, map[string]interface{}{"max_bitrate": 8000000, "max_rid": ""})
						}
						streams[i][stream] = kind
						order[i] = append(order[i], stream)
					}
					waitSFUPackets(t, viewer, publisher.streams["video"])
				}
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
			for i, p := range peers[w.publishers:] {
				tracks[i] = make(map[string]*progress)
				seen := map[uint32]bool{}
				if len(streams[i]) != 2*w.publishers/w.rooms {
					t.Fatal("missing subscription")
				}
				for stream, kind := range streams[i] {
					p.mu.Lock()
					n := p.counts[stream]
					ssrc := p.headers[stream].SSRC
					base := p.reports[ssrc].Count
					p.mu.Unlock()
					if n == 0 || ssrc == 0 || seen[ssrc] {
						t.Fatalf("viewer %d missing distinct %s track: packets=%d ssrc=%d", i, kind, n, ssrc)
					}
					seen[ssrc] = true
					tracks[i][stream] = &progress{n, n, ssrc, base}
				}
			}
			samples := []interface{}{}
			at := time.Now()
			result["sessions"] = len(peers)
			result["subscriptions"] = count * 2 * w.publishers / w.rooms
			result["ramp_seconds"] = at.Sub(started).Seconds()
			result["admission_to_media_ms"] = connectMs
			deadline := at.Add(time.Duration(seconds) * time.Second)
			for time.Now().Before(deadline) {
				time.Sleep(time.Second)
				counts := map[string][]int{"audio": {}, "video": {}}
				reports := []interface{}{}
				for i, p := range peers[w.publishers:] {
					current := p.receptionReports()
					for _, stream := range order[i] {
						track := tracks[i][stream]
						kind := streams[i][stream]
						n := p.count(stream)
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
				// Separate a slow statistics request from a delayed generator tick.
				// The database pool counters include waits from live authorization.
				statsStarted := time.Now()
				stats := accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/statistics", admin, nil, 200).(map[string]interface{})
				statsSeconds := time.Since(statsStarted).Seconds()
				cpu, e := generator.Times()
				if e != nil {
					t.Fatal(e)
				}
				mem, e := generator.MemoryInfo()
				if e != nil {
					t.Fatal(e)
				}
				var rx, tx uint64
				for i, peer := range peers {
					pair, ok := peer.pc.SCTP().Transport().ICETransport().GetSelectedCandidatePairStats()
					if !ok {
						t.Fatalf("peer %d (%s) missing selected ICE pair statistics", i, peer.session)
					}
					rx += pair.BytesReceived
					tx += pair.BytesSent
				}
				samples = append(samples, map[string]interface{}{"generator_cpu_seconds": cpu.User + cpu.System, "generator_rss_bytes": mem.RSS, "generator_rx_bytes": rx, "generator_tx_bytes": tx, "seconds": time.Since(at).Seconds(), "video_packets": counts["video"], "audio_packets": counts["audio"], "reception_reports": reports, "runtime": stats["runtime"], "db": stats["db"], "statistics_seconds": statsSeconds})
				result["samples"] = samples
				result["measured_seconds"] = time.Since(at).Seconds()
			}
			for i, p := range peers[w.publishers:] {
				current := p.receptionReports()
				if len(current) == 0 {
					t.Error("viewer emitted no captured RTCP receiver reports")
				}
				for _, stream := range order[i] {
					track := tracks[i][stream]
					kind := streams[i][stream]
					if current[track.ssrc].Count <= track.initialReports {
						t.Errorf("viewer %d %s receiver reports did not advance for SSRC %d", i, kind, track.ssrc)
					}
				}
			}
			endpoints := []interface{}{}
			ports := map[int]bool{}
			for _, p := range peers {
				if relay {
					pair, err := p.pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
					if err != nil || pair == nil || pair.Local.Typ != webrtc.ICECandidateTypeRelay {
						t.Errorf("session %s did not select TURN: %v (%v)", p.session, pair, err)
					} else {
						ports[int(pair.Local.Port)] = true
					}
				}
				endpoints = append(endpoints, map[string]interface{}{"session": p.session, "connection_state": p.pc.ConnectionState().String(), "stats": p.pc.GetStats()})
			}
			if relay && len(ports) != len(peers) {
				t.Error("expected distinct native TURN ports")
			}
			result["selected_relay_ports"] = len(ports)
			result["endpoints"] = endpoints
			save()
		})
	}
	// Write ordinary usage state, not a second billing ledger.
	usages := accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/api_usage?page[size]=200", admin, nil, 200)
	report["usage"] = usages
	rows := accessGroupsE2EDataArray(t, usages)
	for page := 2; len(rows) == 200*(page-1); page++ {
		if page > 50 {
			t.Fatal("usage evidence exceeds private fixture bound")
		}
		next := accessGroupsE2ERequestJSON(t, f.Client, "GET", fmt.Sprintf("%s/api/api_usage?page[size]=200&page[number]=%d", f.URL, page), admin, nil, 200)
		rows = append(rows, accessGroupsE2EDataArray(t, next)...)
	}
	usages.(map[string]interface{})["data"] = rows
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

func rtcLocalLoadTURN(t *testing.T, f *daptinE2EFixture, admin string) map[string]interface{} {
	t.Helper()
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		t.Fatal(err)
	}
	content, _ := json.Marshal(map[string]string{"turn_secret": hex.EncodeToString(secret[:])})
	credential := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "credential", map[string]interface{}{"name": "Load TURN", "content": string(content)})
	return map[string]interface{}{"public_ip": "127.0.0.1", "listen": "127.0.0.1:0", "min_port": 49160, "max_port": 49287, "credential_id": credential, "peers": []string{"127.0.0.0/8"}}
}
