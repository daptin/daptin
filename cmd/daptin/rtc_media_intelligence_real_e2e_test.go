package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/daptin/daptin/server/auth"
)

func TestRTCMediaIntelligenceRealE2E(t *testing.T) {
	requireRealE2E(t)
	module := os.Getenv("DAPTIN_E2E_PLAYWRIGHT_MODULE")
	if module == "" {
		t.Skip("set DAPTIN_E2E_PLAYWRIGHT_MODULE for browser transcription")
	}
	clip := mediaFixtureBytes(t, "webm")
	var uploads, captions atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" || r.Header.Get("Authorization") != "Bearer speech-key" {
			t.Error("unexpected gateway request")
			http.Error(w, "request", 400)
			return
		}
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			t.Error(err)
			return
		}
		defer r.MultipartForm.RemoveAll()
		file, _, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		defer file.Close()
		audio, err := io.ReadAll(io.LimitReader(file, 4<<20))
		if err != nil || len(audio) < 44 || string(audio[:4]) != "RIFF" || string(audio[8:12]) != "WAVE" {
			t.Error("expected extracted WAV")
			return
		}
		// Distinguish the one-second upload from live intervals by the decoded payload.
		text := "uploaded briefing"
		if len(audio) > 64000 {
			captions.Add(1)
			text = "live briefing"
		} else {
			uploads.Add(1)
		}
		transportE2EWriteJSON(w, map[string]interface{}{"text": text})
	}))
	defer upstream.Close()
	f, admin, _ := mediaUploadFixture(t, rtcQualificationPlanSchema)
	speaker, group := rtcProvisionAccount(t, f, admin, "presenter", "speech-presenter")
	outsider, viewers := rtcProvisionAccount(t, f, admin, "viewer", "speech-outsider")
	createLLME2ECatalog(t, f.Client, f.URL, admin, llmE2ECatalog{name: "speech", upstreamURL: upstream.URL, apiKey: "speech-key", upstreamModel: "speech", operations: []string{"audio_transcription"}, maxConcurrency: 4})
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "media.config", `{"transcription_model":"speech"}`)
	mediaUploadExchange(t, f, admin, speaker.Reference)
	app := rtcServeBrowserExamples(t, f, admin)
	plan := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "api_plan", map[string]interface{}{
		"name": "speech-budget", "limits": `[{"metric":"media_jobs","window":"day","maximum":2,"mode":"hard"}]`,
	})
	transportE2EPostJSON(t, f.Client, f.URL+"/action/world/rtc_qualification_plan", admin, map[string]interface{}{
		"attributes": map[string]interface{}{"user_reference_id": speaker.Reference, "api_plan_id": plan},
	})
	// Table access alone must not expose either private job.
	accessGroupsE2ESetGrantPermission(t, f.Client, f.URL, admin, "world", accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "world", "table_name", "media_job"), viewers, auth.GroupPeek|auth.GroupRead)
	grant := func(entity, ref string, mask auth.AuthPermission) {
		accessGroupsE2ESetGrantPermission(t, f.Client, f.URL, admin, entity, ref, group, mask)
	}
	for _, table := range []string{"media_job", "document"} {
		grant("world", accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "world", "table_name", table), auth.GroupCreate|auth.GroupPeek|auth.GroupRead|auth.GroupExecute)
	}
	for table, action := range map[string]string{"document": "transcribe", "rtc_stream": "captions", "media_job": "cancel"} {
		grant("action", accessGroupsE2EFindActionID(t, f.Client, f.URL, admin, table, action), auth.GroupExecute)
	}
	model := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "llm_model", "name", "speech")
	accessGroupsE2EAssertStatus(t, f.Client, "PATCH", f.URL+"/api/llm_model/"+model, admin, accessGroupsE2ERecordPayload("llm_model", model, map[string]interface{}{"permission": int64(auth.UserCRUD | auth.UserExecute)}), 200)
	grant("llm_model", model, auth.GroupExecute)
	output := rtcRunBrowserRecipe(t, map[string]interface{}{"playwrightModule": module, "appURL": app, "baseURL": f.URL, "clip": clip, "users": map[string]interface{}{"speaker": map[string]string{"email": speaker.Email, "password": speaker.Password}}})
	var report struct{ Document, Transcript, Caption, Session string }
	if err := json.Unmarshal(output, &report); err != nil {
		t.Fatal(err)
	}
	if uploads.Load() != 1 || captions.Load() != 1 {
		t.Fatalf("unexpected inference count upload=%d caption=%d", uploads.Load(), captions.Load())
	}
	for job, want := range map[string]string{report.Transcript: "completed", report.Caption: "cancelled"} {
		row := waitMediaJob(t, f, speaker.Token, job, want)
		if row["user_account_id"] != speaker.Reference || row["result"].(map[string]interface{})["final"] != true {
			t.Fatal("wrong owner or incomplete result")
		}
		accessGroupsE2EAssertStatus(t, f.Client, "GET", f.URL+"/api/media_job/"+job, outsider.Token, nil, 403)
	}
	if mediaAction(t, f, speaker.Token, "document", "transcribe", report.Document, "auto-upload") != report.Transcript {
		t.Fatal("automatic job not reused")
	}
	accessGroupsE2EAssertStatus(t, f.Client, "POST", f.URL+"/action/document/transcribe", speaker.Token, map[string]interface{}{
		"attributes": map[string]interface{}{"document_id": report.Document, "request_id": "over-budget"},
	}, http.StatusPaymentRequired)
	jobs := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/media_job", admin, nil, 200))
	if len(jobs) != 2 {
		t.Fatal("unexpected job after replay or quota denial")
	}
	usage := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/api_usage?page[size]=200", admin, nil, 200))
	counts := map[string]int{"media_job": 2, "llm_audio_transcription": 2, "rtc_session": 1}
	for _, row := range usage {
		attrs := row.(map[string]interface{})["attributes"].(map[string]interface{})
		kind, _ := attrs["request_type"].(string)
		if _, ok := counts[kind]; ok {
			if attrs["user_account_id"] != speaker.Reference || attrs["state"] != "completed" {
				t.Fatalf("wrong %s settlement", kind)
			}
			counts[kind]--
		}
	}
	for _, n := range counts {
		if n != 0 {
			t.Fatalf("missing or duplicate settlements: %v", counts)
		}
	}
	t.Logf("media intelligence %s", output)
}
