package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
	"github.com/google/uuid"
	"github.com/pion/webrtc/v4"
	pionmedia "github.com/pion/webrtc/v4/pkg/media"
)

type broadcastE2EPeer struct {
	pc                             *webrtc.PeerConnection
	location, etag, session, offer string
	received                       atomic.Int64
}

func broadcastRequest(t *testing.T, f *daptinE2EFixture, token, method, path, kind, body, etag string, status int) ([]byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, f.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if kind != "" {
		req.Header.Set("Content-Type", kind)
	}
	if etag != "" {
		req.Header.Set("If-Match", etag)
	}
	response, err := f.Client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != status {
		t.Fatalf("%s %s: HTTP %d want %d: %s\n%s", method, path, response.StatusCode, status, data, f.Process.logs.String())
	}
	return data, response.Header
}
func newBroadcastE2EPeer(t *testing.T, f *daptinE2EFixture, token, path string, frame []byte) *broadcastE2EPeer {
	t.Helper()
	settings := webrtc.SettingEngine{}
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(settings)).NewPeerConnection(webrtc.Configuration{BundlePolicy: webrtc.BundlePolicyMaxBundle})
	if err != nil {
		t.Fatal(err)
	}
	p := &broadcastE2EPeer{pc: pc}
	t.Cleanup(func() { _ = pc.Close() })
	connected := make(chan struct{}, 1)
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateConnected {
			select {
			case connected <- struct{}{}:
			default:
			}
		}
	})
	tracks := []*webrtc.TrackLocalStaticSample{}
	if frame != nil {
		for _, kind := range []string{"audio", "video"} {
			cap := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}
			if kind == "video" {
				cap = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}
			}
			track, err := webrtc.NewTrackLocalStaticSample(cap, kind+"-"+uuid.NewString(), "broadcast")
			if err != nil {
				t.Fatal(err)
			}
			sender, err := pc.AddTrack(track)
			if err != nil {
				t.Fatal(err)
			}
			tracks = append(tracks, track)
			go func() {
				for {
					if _, _, err := sender.ReadRTCP(); err != nil {
						return
					}
				}
			}()
		}
	} else {
		if _, err = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			t.Fatal(err)
		}
	}
	pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			if _, _, err := track.ReadRTP(); err != nil {
				return
			}
			p.received.Add(1)
		}
	})
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err = pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gathered:
	case <-time.After(5 * time.Second):
		t.Fatal("client ICE gathering timed out")
	}
	p.offer = pc.LocalDescription().SDP
	data, headers := broadcastRequest(t, f, token, "POST", path, "application/sdp", p.offer, "", 201)
	p.location, p.etag = headers.Get("Location"), headers.Get("ETag")
	p.session = filepath.Base(p.location)
	if p.location == "" || p.etag == "" || headers.Get("Content-Type") != "application/sdp" {
		t.Fatalf("invalid broadcast response headers: %+v", headers)
	}
	if err = pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: string(data)}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-connected:
	case <-time.After(8 * time.Second):
		t.Fatalf("broadcast ICE failed\n%s", f.Process.logs.String())
	}
	if frame != nil {
		stop := make(chan struct{})
		t.Cleanup(func() { close(stop) })
		go func() {
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			i := 0
			for {
				select {
				case <-stop:
					return
				case <-ticker.C:
					i++
					for _, track := range tracks {
						if track.Kind() == webrtc.RTPCodecTypeAudio {
							_ = track.WriteSample(pionmedia.Sample{Data: []byte{0xf8, 0xff, 0xfe}, Duration: 20 * time.Millisecond})
						} else if i%5 == 0 {
							_ = track.WriteSample(pionmedia.Sample{Data: frame, Duration: 100 * time.Millisecond})
						}
					}
				}
			}
		}()
	}
	return p
}
func recordingReady(t *testing.T, f *daptinE2EFixture, token, ref string) {
	t.Helper()
	end := time.Now().Add(12 * time.Second)
	for time.Now().Before(end) {
		row := mediaJobRow(t, f, token, ref)
		if row["state"] != "pending" {
			t.Fatalf("recording did not start: %+v", row)
		}
		if value, ok := row["record_bytes"].(float64); ok && value > 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("no durable recording progress")
}

func TestRTCRecordingWHIPWHEPAndHarnessRealE2E(t *testing.T) {
	requireRealE2E(t)
	f := startDaptinE2E(t, transportE2EDaptinOptions{schema: `
EnableGraphQL: true
Tables:
  - TableName: media_job
    Columns:
      - Name: artifact
        IsForeignKey: true
        ForeignKeyData: {DataSource: cloud_store, Namespace: rtc-recordings, KeyName: clips}
`})
	admin := f.SignupAdmin(t)
	publisher := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "broadcast-publisher")
	viewer := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "broadcast-viewer")
	root := t.TempDir()
	accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "cloud_store", map[string]interface{}{"name": "rtc-recordings", "store_type": "local", "store_provider": "local", "root_path": root, "store_parameters": "{}"})
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.config", `{"udp_address":"127.0.0.1:0","session_seconds":240,"setup_seconds":30}`)
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.enabled", "true")
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "media.config", `{"recording_seconds":12}`)
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "graphql.enable", "true")
	transportE2EPostJSON(t, f.Client, f.URL+"/action/world/restart_daptin", admin, map[string]interface{}{"attributes": map[string]interface{}{}})
	waitForAdminRestart(t, f.Client, f.URL)
	permission := func(table, id string, p auth.AuthPermission) {
		t.Helper()
		accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/"+table+"/"+id, admin, accessGroupsE2ERecordPayload(table, id, map[string]interface{}{"permission": int64(p)}), http.StatusOK)
	}
	for _, table := range []string{"rtc_room", "rtc_session", "rtc_stream", "rtc_sub", "media_job"} {
		permission("world", accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "world", "table_name", table), auth.GuestCRUD|auth.GuestExecute)
	}
	for _, spec := range [][2]string{{"rtc_room", "join"}, {"rtc_session", "subscribe"}, {"rtc_session", "close"}, {"rtc_session", "record"}, {"media_job", "stop"}, {"media_job", "cancel"}} {
		permission("action", accessGroupsE2EFindActionID(t, f.Client, f.URL, admin, spec[0], spec[1]), auth.UserCRUD|auth.UserExecute|auth.GuestExecute)
	}
	room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "rtc_room", map[string]interface{}{"name": "broadcast recording", "enable": true})
	permission("rtc_room", room, auth.UserCRUD|auth.UserExecute|auth.GuestRead|auth.GuestPeek|auth.GuestRefer|auth.GuestExecute)
	_, capabilities := broadcastRequest(t, f, "", "OPTIONS", "/rtc/rooms/"+room+"/whip", "", "", "", 200)
	if capabilities.Get("Accept-Post") != "application/sdp" {
		t.Fatalf("missing broadcast capabilities: %+v", capabilities)
	}
	ivf := mediaFixtureBytes(t, "ivf")
	size := int(binary.LittleEndian.Uint32(ivf[32:36]))
	frame := ivf[44 : 44+size]
	// A valid offer cannot bypass the normal publish action's execution grant.
	testPC, err := webrtc.NewPeerConnection(webrtc.Configuration{BundlePolicy: webrtc.BundlePolicyMaxBundle})
	if err != nil {
		t.Fatal(err)
	}
	track, _ := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "denied", "broadcast")
	_, _ = testPC.AddTrack(track)
	offer, _ := testPC.CreateOffer(nil)
	_ = testPC.SetLocalDescription(offer)
	broadcastRequest(t, f, publisher, "POST", "/rtc/rooms/"+room+"/whip", "application/sdp", offer.SDP, "", 403)
	_ = testPC.Close()
	rows := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/rtc_session", admin, nil, 200))
	if len(rows) != 0 {
		t.Fatal("denied admission committed an RTC session")
	}
	permission("action", accessGroupsE2EFindActionID(t, f.Client, f.URL, admin, "rtc_session", "publish"), auth.UserCRUD|auth.UserExecute|auth.GuestExecute)
	ingest := newBroadcastE2EPeer(t, f, publisher, "/rtc/rooms/"+room+"/whip", frame)
	_, capabilities = broadcastRequest(t, f, "", "OPTIONS", ingest.location, "", "", "", 200)
	if capabilities.Get("Accept-Patch") != "application/trickle-ice-sdpfrag" {
		t.Fatal("session did not advertise ICE fragments")
	}
	streams := map[string]string{}
	rows = accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/rtc_stream?page[size]=100", admin, nil, 200))
	for _, item := range rows {
		record := item.(map[string]interface{})
		attrs := record["attributes"].(map[string]interface{})
		if attrs["rtc_session_id"] == ingest.session {
			streams[attrs["kind"].(string)] = record["id"].(string)
		}
	}
	if len(streams) != 2 {
		t.Fatal("WHIP did not create normal stream resources")
	}
	broadcastRequest(t, f, viewer, "POST", "/rtc/streams/"+streams["video"]+"/whep", "application/sdp", strings.ReplaceAll(offer.SDP, "a=sendrecv", "a=recvonly"), "", 403)
	shared := auth.UserCRUD | auth.UserExecute | auth.GuestPeek | auth.GuestRead | auth.GuestRefer
	for _, ref := range streams {
		permission("rtc_stream", ref, shared)
	}
	egress := newBroadcastE2EPeer(t, f, viewer, "/rtc/streams/"+streams["video"]+"/whep", nil)
	native := newSFUE2EPeer(t, f, viewer, room, nil)
	rtcE2EAction(t, f, viewer, "rtc_session", "subscribe", native.session, map[string]interface{}{"stream_id": streams["video"]})
	waitSFUPackets(t, native, streams["video"])
	end := time.Now().Add(5 * time.Second)
	for egress.received.Load() < 3 && time.Now().Before(end) {
		time.Sleep(20 * time.Millisecond)
	}
	if egress.received.Load() < 3 {
		t.Fatal("WHEP received no RTP")
	}
	harnessCtx, stopHarness := context.WithTimeout(context.Background(), 60*time.Second)
	command := exec.CommandContext(harnessCtx, "go", "run", "./examples/webrtc/broadcast", "-source", streams["video"], "-seconds", "1")
	command.Env = append(os.Environ(), "DAPTIN_URL="+f.URL, "DAPTIN_TOKEN="+viewer)
	output, harnessErr := command.CombinedOutput()
	stopHarness()
	if harnessErr != nil || !bytes.Contains(output, []byte(`"protocol":"whep"`)) {
		t.Fatalf("broadcast harness: %v %s", harnessErr, output)
	}
	broadcastRequest(t, f, publisher, "GET", ingest.location, "", "", "", 204)
	broadcastRequest(t, f, publisher, "PATCH", ingest.location, "text/plain", "invalid", ingest.etag, 415)
	// Extract the offer's bundle-tagged ICE generation into an RFC 8840 fragment.
	var mid, ufrag, password, kind string
	for _, line := range strings.Split(ingest.offer, "\r\n") {
		if strings.HasPrefix(line, "m=") && kind == "" {
			kind = strings.Fields(strings.TrimPrefix(line, "m="))[0]
		}
		if strings.HasPrefix(line, "a=mid:") && mid == "" {
			mid = strings.TrimPrefix(line, "a=mid:")
		}
		if strings.HasPrefix(line, "a=ice-ufrag:") && ufrag == "" {
			ufrag = strings.TrimPrefix(line, "a=ice-ufrag:")
		}
		if strings.HasPrefix(line, "a=ice-pwd:") && password == "" {
			password = strings.TrimPrefix(line, "a=ice-pwd:")
		}
	}
	fragment := "m=" + kind + " 9 UDP/TLS/RTP/SAVPF 111\r\na=mid:" + mid + "\r\na=ice-ufrag:" + ufrag + "\r\na=ice-pwd:" + password + "\r\na=end-of-candidates\r\n"
	broadcastRequest(t, f, publisher, "PATCH", ingest.location, "application/trickle-ice-sdpfrag", fragment, "", 428)
	broadcastRequest(t, f, publisher, "PATCH", ingest.location, "application/trickle-ice-sdpfrag", fragment, `"stale"`, 412)
	_, headers := broadcastRequest(t, f, publisher, "PATCH", ingest.location, "application/trickle-ice-sdpfrag", fragment, ingest.etag, 204)
	if headers.Get("ETag") != "" {
		t.Fatal("trickle response changed generation")
	}
	broadcastRequest(t, f, publisher, "PATCH", ingest.location, "application/trickle-ice-sdpfrag", strings.Replace(fragment, "a=ice-ufrag:"+ufrag, "a=ice-ufrag:restart", 1), "*", 422)
	// A graceful stop finalizes a normal permissioned attachment.
	graph := transportE2EPostJSON(t, f.Client, f.URL+"/graphql", publisher, map[string]interface{}{"query": `mutation { executeRecordOnRtcSession(rtc_session_id:"` + ingest.session + `",request_id:"clip-stop") { ResponseType Payload } }`})
	record, ok := accessGroupsE2EFindString(graph, "reference_id")
	if !ok {
		t.Fatalf("GraphQL recording: %+v", graph)
	}
	recordingReady(t, f, publisher, record)
	// Automatic delivery owns this active recording. Repeated processing waits
	// for that executor, retaining durable delivery and a single capture/bill.
	duplicate := make(chan davE2EResponse, 1)
	payload, _ := json.Marshal(map[string]interface{}{"attributes": map[string]interface{}{"media_job_id": record}})
	go func() {
		duplicate <- davE2ERequest(f.Client, http.MethodPost, f.URL+"/action/media_job/process", publisher, "application/json", string(payload), nil)
	}()
	select {
	case early := <-duplicate:
		t.Fatalf("process did not wait for the active recording: %+v", early)
	case <-time.After(100 * time.Millisecond):
	}
	deniedProcess := davE2EExpect(t, davE2ERequest(f.Client, http.MethodPost, f.URL+"/action/media_job/process", viewer, "application/json", string(payload), nil), http.StatusBadRequest)
	if !strings.Contains(deniedProcess.body, "ObjectAccessPermissionChecker") || !strings.Contains(deniedProcess.body, "403") {
		t.Fatalf("different account was not denied by row permissions: %s", deniedProcess.body)
	}
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodDelete, f.URL+"/api/media_job/"+record, publisher, nil, http.StatusConflict)
	mediaHarness(t, f, publisher, "stop", record)
	final := waitMediaJob(t, f, publisher, record, "completed")
	select {
	case response := <-duplicate:
		davE2EExpect(t, response, http.StatusOK)
		var receipt interface{}
		if err := json.Unmarshal([]byte(response.body), &receipt); err != nil {
			t.Fatal(err)
		}
		if ref, ok := accessGroupsE2EFindString(receipt, "reference_id"); !ok || ref != record {
			t.Fatalf("active process did not retain job identity: %+v", receipt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("repeated process did not return after recording stopped")
	}
	if final["artifact"] == nil {
		t.Fatalf("recording has no artifact: %+v", final)
	}
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodGet, f.URL+"/api/media_job/"+record, viewer, nil, http.StatusForbidden)
	asset := f.URL + "/asset/media_job/" + record + "/artifact?file=" + record + ".webm"
	requestAssetE2E(t, f.Client, "GET", asset, viewer, nil, "", http.StatusForbidden)
	stored := ""
	end = time.Now().Add(6 * time.Second)
	for stored == "" && time.Now().Before(end) {
		_ = filepath.WalkDir(root, func(path string, e os.DirEntry, err error) error {
			if err == nil && !e.IsDir() && e.Name() == record+".webm" {
				stored = path
			}
			return err
		})
		if stored == "" {
			time.Sleep(50 * time.Millisecond)
		}
	}
	if stored == "" {
		t.Fatal("recording not stored through artifact column")
	}
	downloaded := requestAssetE2E(t, f.Client, "GET", asset, publisher, nil, "", http.StatusOK)
	sum := sha256.Sum256(downloaded)
	result := final["result"].(map[string]interface{})
	if hex.EncodeToString(sum[:]) != result["sha256"] {
		t.Fatal("authenticated artifact bytes differ from completed recording")
	}
	probe, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name,width,height", "-of", "json", stored).Output()
	if err != nil || !bytes.Contains(probe, []byte(`"vp8"`)) || !bytes.Contains(probe, []byte(`"opus"`)) {
		t.Fatalf("recording is not playable VP8/Opus WebM: %v %s", err, probe)
	}
	// The deterministic harness drives a complete timed recording without an agent.
	report := mediaHarness(t, f, publisher, "run", "rtc_session", "record", ingest.session, "clip-harness", "--timeout", "25")
	if report["state"] != "completed" {
		t.Fatalf("recording harness: %+v", report)
	}
	cancelled := mediaAction(t, f, publisher, "rtc_session", "record", ingest.session, "clip-cancel")
	recordingReady(t, f, publisher, cancelled)
	mediaHarness(t, f, publisher, "cancel", cancelled)
	waitMediaJob(t, f, publisher, cancelled, "cancelled")
	denied := mediaAction(t, f, publisher, "rtc_session", "record", ingest.session, "clip-revoke")
	recordingReady(t, f, publisher, denied)
	permission("rtc_stream", streams["video"], auth.UserCRUD|auth.GuestRead|auth.GuestPeek|auth.GuestRefer)
	waitMediaJob(t, f, publisher, denied, "failed")
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, f.URL+"/action/rtc_session/record", publisher, map[string]interface{}{"attributes": map[string]interface{}{"rtc_session_id": ingest.session, "request_id": "clip-denied"}}, http.StatusForbidden)
	for _, id := range []string{cancelled, denied} {
		row := mediaJobRow(t, f, publisher, id)
		if raw, _ := json.Marshal(row["artifact"]); len(raw) > 4 {
			t.Fatalf("partial recording exposed artifact: %+v", row)
		}
	}
	end = time.Now().Add(5 * time.Second)
	for egress.pc.ConnectionState() != webrtc.PeerConnectionStateDisconnected && egress.pc.ConnectionState() != webrtc.PeerConnectionStateFailed && time.Now().Before(end) {
		v := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/rtc_session/"+egress.session, admin, nil, 200)
		if state, _ := accessGroupsE2EFindString(v, "state"); state == "closed" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	broadcastRequest(t, f, viewer, "DELETE", ingest.location, "", "", "", 403)
	broadcastRequest(t, f, publisher, "DELETE", ingest.location, "", "", `"ignored-on-delete"`, 200)
	// Every recording reservation is settled against its active initiating account.
	usages := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/api_usage?page[size]=200", admin, nil, 200))
	count := 0
	owner := final["user_account_id"]
	for _, value := range usages {
		attrs := value.(map[string]interface{})["attributes"].(map[string]interface{})
		if attrs["request_type"] == "rtc_record" {
			count++
			if attrs["state"] == "pending" || attrs["user_account_id"] != owner {
				t.Fatalf("recording settlement/owner mismatch: %+v", attrs)
			}
		}
	}
	if count != 4 {
		t.Fatalf("recording usage records=%d", count)
	}
	if strings.Contains(f.Process.logs.String(), "WARNING: DATA RACE") {
		t.Fatalf("server data race\n%s", f.Process.logs.String())
	}
	t.Log("WHIP/WHEP and native forwarding, recording stop/cancel/revocation, artifact storage, harness and usage passed")
}
