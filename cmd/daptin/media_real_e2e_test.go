package main

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/rtc"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"
	pionmedia "github.com/pion/webrtc/v4/pkg/media"
)

func mediaFixtureBytes(t *testing.T, format string) []byte {
	t.Helper()
	binary, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg required for video media E2E")
	}
	args := []string{"-v", "error", "-f", "lavfi", "-i", "color=c=red:size=32x32:rate=10"}
	if format == "ivf" {
		args = append(args, "-frames:v", "1", "-c:v", "libvpx", "-deadline", "realtime", "-f", "ivf", "pipe:1")
	} else {
		args = append(args, "-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo", "-t", "1", "-c:v", "libvpx", "-c:a", "libopus", "-f", "webm", "pipe:1")
	}
	data, err := exec.Command(binary, args...).Output()
	if err != nil {
		t.Fatal(err)
	}
	return data
}
func mediaJobRow(t *testing.T, f *daptinE2EFixture, token, id string) map[string]interface{} {
	t.Helper()
	response := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/media_job/"+id, token, nil, http.StatusOK)
	return response.(map[string]interface{})["data"].(map[string]interface{})["attributes"].(map[string]interface{})
}
func waitMediaJob(t *testing.T, f *daptinE2EFixture, token, id, want string) map[string]interface{} {
	t.Helper()
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		row := mediaJobRow(t, f, token, id)
		if row["state"] != "pending" {
			if row["state"] != want {
				t.Fatalf("media state=%v want=%s: %+v", row["state"], want, row)
			}
			return row
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("media job %s did not complete\n%s", id, f.Process.logs.String())
	return nil
}
func mediaAction(t *testing.T, f *daptinE2EFixture, token, table, operation, source, key string) string {
	t.Helper()
	result := transportE2EPostJSON(t, f.Client, f.URL+"/action/"+table+"/"+operation, token, map[string]interface{}{"attributes": map[string]interface{}{table + "_id": source, "request_id": key}})
	ref, ok := transportE2EFindString(result, "reference_id")
	if !ok {
		t.Fatalf("media admission=%+v", result)
	}
	return ref
}
func mediaHarness(t *testing.T, f *daptinE2EFixture, token string, args ...string) map[string]interface{} {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal("python3 required for harness E2E")
	}
	command := exec.Command(python, append([]string{filepath.Join("examples", "webrtc", "media_harness.py")}, args...)...)
	command.Env = append(os.Environ(), "DAPTIN_URL="+f.URL, "DAPTIN_TOKEN="+token)
	data, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("harness: %v: %s", err, data)
	}
	var report map[string]interface{}
	if err = json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	return report
}
func mediaPeer(t *testing.T, f *daptinE2EFixture, token string, frame []byte) string {
	t.Helper()
	room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, token, "rtc_room", map[string]interface{}{"name": "media harness", "enable": true})
	result := transportE2EPostJSON(t, f.Client, f.URL+"/action/rtc_room/join", token, map[string]interface{}{"attributes": map[string]interface{}{"rtc_room_id": room, "request_id": uuid.NewString()}})
	session, ok := transportE2EFindString(result, "reference_id")
	if !ok {
		t.Fatalf("RTC admission=%+v", result)
	}
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(f.URL, "http")+"/rtc/sessions/"+session+"/signal", http.Header{"Authorization": {"Bearer " + token}})
	if err != nil {
		t.Fatal(err)
	}
	var ready rtc.Message
	if err = ws.ReadJSON(&ready); err != nil {
		t.Fatal(err)
	}
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop); _ = ws.Close(); _ = pc.Close() })
	var writes sync.Mutex
	send := func(message rtc.Message) { writes.Lock(); defer writes.Unlock(); _ = ws.WriteJSON(message) }
	pc.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		if candidate != nil {
			value := candidate.ToJSON()
			send(rtc.Message{Version: 1, Type: "ice", Revision: 1, Candidate: &value})
		}
	})
	video, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8}, "video", "media-e2e")
	if err != nil {
		t.Fatal(err)
	}
	audio, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "audio", "media-e2e")
	if err != nil {
		t.Fatal(err)
	}
	for _, track := range []*webrtc.TrackLocalStaticSample{video, audio} {
		transportE2EPostJSON(t, f.Client, f.URL+"/action/rtc_session/publish", token, map[string]interface{}{"attributes": map[string]interface{}{"rtc_session_id": session, "track_id": track.ID(), "kind": track.Kind().String()}})
		sender, err := pc.AddTrack(track)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			buffer := make([]byte, 1500)
			for {
				if _, _, err := sender.Read(buffer); err != nil {
					return
				}
			}
		}()
	}
	pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			if _, _, err := track.ReadRTP(); err != nil {
				return
			}
		}
	})
	connected := make(chan struct{})
	var once sync.Once
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateConnected {
			once.Do(func() { close(connected) })
		}
	})
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	send(rtc.Message{Version: 1, Type: "offer", Revision: 1, SDP: offer.SDP})
	go func() {
		pending := []webrtc.ICECandidateInit{}
		answered := false
		for {
			var message rtc.Message
			if err := ws.ReadJSON(&message); err != nil {
				return
			}
			switch message.Type {
			case "answer":
				if pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: message.SDP}) != nil {
					return
				}
				answered = true
				for _, candidate := range pending {
					_ = pc.AddICECandidate(candidate)
				}
				pending = nil
			case "ice":
				if message.Candidate != nil {
					if answered {
						_ = pc.AddICECandidate(*message.Candidate)
					} else {
						pending = append(pending, *message.Candidate)
					}
				}
			}
		}
	}()
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("media peer failed to connect")
	}
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		i := 0
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				_ = audio.WriteSample(pionmedia.Sample{Data: []byte{0xf8, 0xff, 0xfe}, Duration: 20 * time.Millisecond})
				i++
				if i%5 == 0 {
					_ = video.WriteSample(pionmedia.Sample{Data: frame, Duration: 100 * time.Millisecond})
				}
			}
		}
	}()
	return session
}

func TestMediaSnapshotsDecisionsAndAutomaticTranscriptionRealE2E(t *testing.T) {
	requireRealE2E(t)
	videoBytes := mediaFixtureBytes(t, "webm")
	ivf := mediaFixtureBytes(t, "ivf")
	if len(ivf) < 44 {
		t.Fatal("invalid VP8 fixture")
	}
	size := int(binary.LittleEndian.Uint32(ivf[32:36]))
	frame := ivf[44 : 44+size]
	var visionCalls, decisionCalls, audioCalls atomic.Int64
	var block atomic.Bool
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/audio/transcriptions":
			audioCalls.Add(1)
			if err := r.ParseMultipartForm(4 << 20); err != nil {
				t.Error(err)
				http.Error(w, "multipart", 400)
				return
			}
			defer r.MultipartForm.RemoveAll()
			file, _, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				return
			}
			data, _ := io.ReadAll(file)
			_ = file.Close()
			if len(data) < 44 || string(data[:4]) != "RIFF" {
				t.Error("transcription did not receive extracted audio")
			}
			if block.Load() {
				select {
				case started <- struct{}{}:
				default:
				}
				select {
				case <-r.Context().Done():
					return
				case <-release:
				}
			}
			transportE2EWriteJSON(w, map[string]interface{}{"text": "hello meeting", "segments": []interface{}{map[string]interface{}{"start": 0, "end": 1, "text": "hello meeting"}}})
		case "/v1/chat/completions":
			visionCalls.Add(1)
			var body map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&body)
			message := body["messages"].([]interface{})[0].(map[string]interface{})
			parts := message["content"].([]interface{})
			image := parts[1].(map[string]interface{})["image_url"].(map[string]interface{})["url"].(string)
			data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(image, "data:image/jpeg;base64,"))
			if err != nil {
				t.Error(err)
			}
			decoded, err := jpeg.Decode(bytes.NewReader(data))
			if err != nil {
				t.Error(err)
			} else {
				red, green, _, _ := decoded.At(10, 10).RGBA()
				if red < green*2 {
					t.Error("snapshot did not preserve the red source frame")
				}
			}
			transportE2EWriteJSON(w, map[string]interface{}{"id": "vision", "object": "chat.completion", "model": "vision-upstream", "choices": []interface{}{map[string]interface{}{"index": 0, "message": map[string]interface{}{"role": "assistant", "content": "A red square is visible."}, "finish_reason": "stop"}}, "usage": map[string]interface{}{"prompt_tokens": 5, "completion_tokens": 6, "total_tokens": 11}})
		case "/v1/systemone":
			decisionCalls.Add(1)
			var body map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&body)
			state := body["state"].(map[string]interface{})
			if state["observation"] != "A red square is visible." {
				t.Error("decision did not consume the vision observation")
			}
			transportE2EWriteJSON(w, map[string]interface{}{"model": "decision-upstream", "answers": map[string]interface{}{"review": map[string]interface{}{"type": "noul", "noul": 0.2}}, "usage": map[string]interface{}{"input_tokens": 8, "output_tokens": 2}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer func() { close(release); upstream.Close() }()
	f, admin, store := mediaUploadFixture(t, "EnableGraphQL: true\n")
	member := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "media-member")
	storeRow := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/cloud_store/"+store, admin, nil, http.StatusOK)
	adminID, _ := transportE2EFindString(storeRow, "user_account_id")
	for _, spec := range []llmE2ECatalog{
		{name: "media-vision", upstreamURL: upstream.URL, apiKey: "media-key", upstreamModel: "vision-upstream", operations: []string{"chat"}, capabilities: `{"vision":true}`, maxConcurrency: 4},
		{name: "media-decision", upstreamURL: upstream.URL, providerType: "typesafe", apiKey: "media-key", upstreamModel: "decision-upstream", operations: []string{"decision"}, maxConcurrency: 4},
		{name: "media-transcriber", upstreamURL: upstream.URL, apiKey: "media-key", upstreamModel: "transcribe-upstream", operations: []string{"audio_transcription"}, maxConcurrency: 4},
	} {
		createLLME2ECatalog(t, f.Client, f.URL, admin, spec)
	}
	config := `{"vision_model":"media-vision","decision_model":"media-decision","transcription_model":"media-transcriber","questions":{"review":{"type":"noul","instructions":"Does this image require review?"}}}`
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "media.config", config)
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.config", `{"udp_address":"127.0.0.1:0","session_seconds":180,"setup_seconds":30}`)
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "graphql.enable", "true")
	// An ordinary after exchange is the application's auto-transcription policy.
	mediaUploadExchange(t, f, admin, adminID)
	transportE2EPostJSON(t, f.Client, f.URL+"/action/world/restart_daptin", admin, map[string]interface{}{"attributes": map[string]interface{}{}})
	waitForAdminRestart(t, f.Client, f.URL)
	document := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "document", map[string]interface{}{"document_name": "meeting.webm", "document_path": "", "document_extension": "webm", "mime_type": "video/webm", "document_content": []interface{}{map[string]interface{}{"name": "meeting.webm", "type": "video/webm", "file": "data:video/webm;base64," + base64.StdEncoding.EncodeToString(videoBytes)}}})
	var automatic string
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		jobs := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/media_job", admin, nil, http.StatusOK).(map[string]interface{})["data"].([]interface{})
		for _, item := range jobs {
			row := item.(map[string]interface{})
			attrs := row["attributes"].(map[string]interface{})
			if attrs["document_id"] == document {
				automatic = row["id"].(string)
			}
		}
		if automatic != "" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if automatic == "" {
		t.Fatalf("uploaded video did not automatically create a media job\n%s", f.Process.logs.String())
	}
	transcribed := waitMediaJob(t, f, admin, automatic, "completed")
	encoded, _ := json.Marshal(transcribed["result"])
	if !bytes.Contains(encoded, []byte("hello meeting")) {
		t.Fatalf("transcript=%s", encoded)
	}
	if again := mediaAction(t, f, admin, "document", "transcribe", document, "auto-upload"); again != automatic {
		t.Fatal("manual harness duplicated automatic work")
	}

	graph := transportE2EPostJSON(t, f.Client, f.URL+"/graphql", admin, map[string]interface{}{"query": `mutation { executeTranscribeOnDocument(document_id:"` + document + `",request_id:"auto-upload") { ResponseType Payload } }`})
	graphID, ok := accessGroupsE2EFindString(graph, "reference_id")
	if !ok || graphID != automatic {
		t.Fatalf("GraphQL media did not reuse the same admitted job: %+v", graph)
	}
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/media_job/"+automatic, admin, accessGroupsE2ERecordPayload("media_job", automatic, map[string]interface{}{"state": "completed", "result": "forged"}), http.StatusForbidden)
	before := audioCalls.Load()
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, f.URL+"/action/document/transcribe", member, map[string]interface{}{"attributes": map[string]interface{}{"document_id": document, "request_id": "denied"}}, http.StatusBadRequest)
	if audioCalls.Load() != before {
		t.Fatal("denied source reached provider")
	}

	setPermission := func(table, id string, permission auth.AuthPermission) {
		t.Helper()
		accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/"+table+"/"+id, admin, accessGroupsE2ERecordPayload(table, id, map[string]interface{}{"permission": int64(permission)}), http.StatusOK)
	}
	for _, table := range []string{"document", "media_job"} {
		world := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "world", "table_name", table)
		setPermission("world", world, auth.GuestPeek|auth.GuestRead|auth.GuestExecute|auth.GuestCreate)
	}
	action := accessGroupsE2EFindActionID(t, f.Client, f.URL, admin, "document", "transcribe")
	setPermission("action", action, auth.GuestExecute|auth.UserCRUD|auth.UserExecute)
	setPermission("document", document, auth.GuestRead|auth.GuestPeek|auth.GuestRefer|auth.GuestExecute|auth.UserCRUD|auth.UserExecute)
	model := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "llm_model", "name", "media-transcriber")
	setPermission("llm_model", model, auth.UserCRUD|auth.UserExecute)
	before = audioCalls.Load()
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, f.URL+"/action/document/transcribe", member, map[string]interface{}{"attributes": map[string]interface{}{"document_id": document, "request_id": "model-denied"}}, http.StatusForbidden)
	if audioCalls.Load() != before {
		t.Fatal("denied model reached provider")
	}
	setPermission("llm_model", model, auth.UserCRUD|auth.UserExecute|auth.GuestExecute)
	memberJob := mediaAction(t, f, member, "document", "transcribe", document, "member-1")
	memberRow := waitMediaJob(t, f, member, memberJob, "completed")
	memberID := memberRow["user_account_id"]
	if memberID == adminID {
		t.Fatal("processing action switched to administrator rather than job owner")
	}
	usages := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/api_usage?page[size]=200", admin, nil, http.StatusOK).(map[string]interface{})["data"].([]interface{})
	foundUsage := false
	for _, item := range usages {
		attrs := item.(map[string]interface{})["attributes"].(map[string]interface{})
		if attrs["request_type"] == "media_job" && attrs["user_account_id"] == memberID {
			foundUsage = true
		}
	}
	if !foundUsage {
		t.Fatal("active member media admission accounting missing")
	}
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.enabled", "true")
	transportE2EPostJSON(t, f.Client, f.URL+"/action/world/restart_daptin", admin, map[string]interface{}{"attributes": map[string]interface{}{}})
	waitForAdminRestart(t, f.Client, f.URL)
	session := mediaPeer(t, f, admin, frame)
	snapshot := mediaAction(t, f, admin, "rtc_session", "snapshot", session, "snapshot-1")
	snapshotRow := waitMediaJob(t, f, admin, snapshot, "completed")
	if snapshotRow["result"] == nil {
		t.Fatal("snapshot artifact missing")
	}
	report := mediaHarness(t, f, admin, "run", "rtc_session", "observe", session, "observe-1", "--contains", "A red square")
	observed := report["reference_id"].(string)
	observation := waitMediaJob(t, f, admin, observed, "completed")
	encoded, _ = json.Marshal(observation["result"])
	if !bytes.Contains(encoded, []byte("answers")) || visionCalls.Load() != 1 || decisionCalls.Load() != 1 {
		t.Fatalf("observation pipeline=%s vision=%d decision=%d", encoded, visionCalls.Load(), decisionCalls.Load())
	}
	liveAudio := mediaAction(t, f, admin, "rtc_session", "transcribe", session, "audio-1")
	waitMediaJob(t, f, admin, liveAudio, "completed")
	block.Store(true)
	cancelled := mediaAction(t, f, admin, "document", "transcribe", document, "cancel-1")
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("provider did not start cancellable transcription")
	}
	transportE2EPostJSON(t, f.Client, f.URL+"/action/media_job/cancel", admin, map[string]interface{}{"attributes": map[string]interface{}{"media_job_id": cancelled}})
	cancelledRow := waitMediaJob(t, f, admin, cancelled, "cancelled")
	if cancelledRow["result"] != nil && fmt.Sprint(cancelledRow["result"]) != "" {
		t.Fatal("cancelled job published output")
	}

	// A source change during inference fences publication of the old result.
	changed := mediaAction(t, f, admin, "document", "transcribe", document, "source-change")
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("provider did not start source-change job")
	}
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/document/"+document, admin, accessGroupsE2ERecordPayload("document", document, map[string]interface{}{"document_name": "changed.webm"}), http.StatusOK)
	select {
	case release <- struct{}{}:
	case <-time.After(2 * time.Second):
		t.Fatal("provider exited before source-change release")
	}
	failed := waitMediaJob(t, f, admin, changed, "failed")
	if failed["result"] != nil {
		t.Fatal("source changed during inference published output")
	}

	// A model grant revoked while the provider works must suppress publication.
	revoked := mediaAction(t, f, member, "document", "transcribe", document, "model-revoked")
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("provider did not start revocable job")
	}
	setPermission("llm_model", model, auth.UserCRUD|auth.UserExecute)
	select {
	case release <- struct{}{}:
	case <-time.After(2 * time.Second):
		t.Fatal("provider exited before revocation release")
	}
	revokedRow := waitMediaJob(t, f, member, revoked, "failed")
	if revokedRow["result"] != nil {
		t.Fatal("revoked model published media result")
	}

	// Persisted schedules are another client of the same named action. The
	// harness subsequently reuses the schedule's committed admission receipt.
	block.Store(false)
	existing := map[string]bool{}
	for _, item := range accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/media_job?page[size]=200", admin, nil, http.StatusOK)) {
		existing[item.(map[string]interface{})["id"].(string)] = true
	}
	accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "task", map[string]interface{}{
		"name": "media-transcribe-" + uuid.NewString(), "entity_name": "document", "action_name": "transcribe", "schedule": "@every 1s", "active": true,
		"attributes": `{"document_id":"` + document + `","request_id":"scheduled-1"}`, "as_user_id": adminID, "job_type": "action",
	})
	transportE2EPostJSON(t, f.Client, f.URL+"/action/world/restart_daptin", admin, map[string]interface{}{"attributes": map[string]interface{}{}})
	waitForAdminRestart(t, f.Client, f.URL)
	scheduled := ""
	deadline = time.Now().Add(10 * time.Second)
	for scheduled == "" && time.Now().Before(deadline) {
		for _, item := range accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/media_job?page[size]=200", admin, nil, http.StatusOK)) {
			row := item.(map[string]interface{})
			if !existing[row["id"].(string)] && row["attributes"].(map[string]interface{})["document_id"] == document {
				scheduled = row["id"].(string)
			}
		}
		if scheduled == "" {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if scheduled == "" {
		t.Fatal("scheduled transcription did not admit a job")
	}
	waitMediaJob(t, f, admin, scheduled, "completed")
	scheduledReport := mediaHarness(t, f, admin, "run", "document", "transcribe", document, "scheduled-1", "--contains", "hello meeting")
	if scheduledReport["reference_id"] != scheduled {
		t.Fatal("schedule and harness diverged")
	}

}

func mediaUploadFixture(t *testing.T, extraSchema string) (*daptinE2EFixture, string, string) {
	t.Helper()
	schema, err := os.ReadFile("examples/webrtc/schema_media_upload.yaml")
	if err != nil {
		t.Fatal(err)
	}
	f := startDaptinE2E(t, transportE2EDaptinOptions{schema: extraSchema + string(schema)})
	admin := f.SignupAdmin(t)
	store := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "cloud_store", map[string]interface{}{"name": "media-uploads", "store_type": "local", "store_provider": "local", "root_path": t.TempDir(), "store_parameters": "{}"})
	return f, admin, store
}

func mediaUploadExchange(t *testing.T, f *daptinE2EFixture, admin, account string) {
	t.Helper()
	accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "data_exchange", map[string]interface{}{"name": "auto-media-transcription", "source_type": "self", "source_attributes": "{}", "target_type": "action", "target_attributes": `{"type":"document","action":"transcribe","attributes":{"request_id":"auto-upload"}}`, "attributes": `{"name":"document","hook":"after","methods":["post"]}`, "options": "{}", "as_user_id": account})
}
