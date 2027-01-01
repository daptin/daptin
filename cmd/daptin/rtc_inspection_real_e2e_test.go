package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/daptin/daptin/server/auth"
)

func TestRTCVisualInspectionAndControlRealE2E(t *testing.T) {
	requireRealE2E(t)
	module := os.Getenv("DAPTIN_E2E_PLAYWRIGHT_MODULE")
	if module == "" {
		t.Skip("set DAPTIN_E2E_PLAYWRIGHT_MODULE for screen inspection")
	}
	schema, err := os.ReadFile("examples/webrtc/schema_inspection_panel.yaml")
	if err != nil {
		t.Fatal(err)
	}
	f := startDaptinE2E(t, transportE2EDaptinOptions{schema: string(schema)})
	admin := f.SignupAdmin(t)
	var vision, decision atomic.Int64
	// Compute the observation from the actual captured JPEG, never the command or call order.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer inspection-key" {
			t.Error("wrong gateway credential")
			http.Error(w, "credential", 403)
			return
		}
		var body struct {
			Messages []struct {
				Content []struct {
					Image struct {
						URL string `json:"url"`
					} `json:"image_url"`
				} `json:"content"`
			} `json:"messages"`
			State struct {
				Observation string                 `json:"observation"`
				Evidence    map[string]interface{} `json:"evidence"`
			} `json:"state"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			http.Error(w, "body", 400)
			return
		}
		switch r.URL.Path {
		case "/v1/chat/completions":
			vision.Add(1)
			if len(body.Messages) != 1 || len(body.Messages[0].Content) != 2 {
				t.Error("missing captured frame")
				http.Error(w, "image", 400)
				return
			}
			data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(body.Messages[0].Content[1].Image.URL, "data:image/jpeg;base64,"))
			if err != nil {
				t.Error(err)
				return
			}
			img, err := jpeg.Decode(bytes.NewReader(data))
			if err != nil {
				t.Error(err)
				return
			}
			red, green, _, _ := img.At(10, 10).RGBA()
			text := ""
			switch {
			case red > green*2:
				text = "Red panel"
			case green > red*2:
				text = "Green panel"
			default:
				t.Error("unrecognized frame")
				http.Error(w, "color", 400)
				return
			}
			transportE2EWriteJSON(w, map[string]interface{}{"id": "vision", "object": "chat.completion", "model": "panel-eye", "choices": []interface{}{map[string]interface{}{"index": 0, "message": map[string]interface{}{"role": "assistant", "content": text}, "finish_reason": "stop"}}, "usage": map[string]interface{}{"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7}})
		case "/v1/systemone":
			decision.Add(1)
			if body.State.Evidence["rtc_stream_id"] == nil {
				t.Error("decision missing provenance")
			}
			probability, ok := map[string]float64{"Red panel": 1, "Green panel": 0}[body.State.Observation]
			if !ok {
				t.Error("missing observation")
				http.Error(w, "observation", 400)
				return
			}
			transportE2EWriteJSON(w, map[string]interface{}{"model": "panel-review", "answers": map[string]interface{}{"review": map[string]interface{}{"type": "noul", "noul": probability}}, "usage": map[string]interface{}{"input_tokens": 8, "output_tokens": 2}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	for _, spec := range []llmE2ECatalog{
		{name: "panel-eye", upstreamURL: upstream.URL, apiKey: "inspection-key", upstreamModel: "panel-eye", operations: []string{"chat"}, capabilities: `{"vision":true}`, maxConcurrency: 4},
		{name: "panel-review", upstreamURL: upstream.URL, providerType: "typesafe", apiKey: "inspection-key", upstreamModel: "panel-review", operations: []string{"decision"}, maxConcurrency: 4},
	} {
		createLLME2ECatalog(t, f.Client, f.URL, admin, spec)
	}
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "media.config", `{"vision_model":"panel-eye","decision_model":"panel-review","questions":{"review":{"type":"noul","instructions":"Is the panel red?"}}}`)
	app := rtcServeBrowserExamples(t, f, admin)
	inspector, group := rtcProvisionAccount(t, f, admin, "presenter", "panel-inspector")
	operator := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "panel-operator")
	operatorID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", "panel-operator@test.local")
	operators := accessGroupsE2ECreateUsergroup(t, f.Client, f.URL, admin, "Panel operators")
	accessGroupsE2EAssertStatus(t, f.Client, "POST", f.URL+"/api/user_account/"+operatorID+"/relationships/usergroup_id", admin, map[string]interface{}{"data": []map[string]string{{"type": "usergroup", "id": operators}}}, 204)
	world := func(table string) string {
		return accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "world", "table_name", table)
	}
	grant := func(table, ref, team string, p auth.AuthPermission) {
		accessGroupsE2ESetGrantPermission(t, f.Client, f.URL, admin, table, ref, team, p)
	}
	read := auth.GroupPeek | auth.GroupRead
	grant("world", world("media_job"), group, read|auth.GroupCreate|auth.GroupExecute)
	for _, name := range []string{"snapshot", "observe"} {
		grant("action", accessGroupsE2EFindActionID(t, f.Client, f.URL, admin, "rtc_stream", name), group, auth.GroupExecute)
	}
	model := func(name string) string {
		return accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "llm_model", "name", name)
	}
	reviewModel := model("panel-review")
	for _, ref := range []string{reviewModel, model("panel-eye")} {
		accessGroupsE2EAssertStatus(t, f.Client, "PATCH", f.URL+"/api/llm_model/"+ref, admin,
			accessGroupsE2ERecordPayload("llm_model", ref, map[string]interface{}{"permission": int64(auth.UserCRUD | auth.UserExecute)}), 200)
		grant("llm_model", ref, group, auth.GroupExecute)
	}
	panel := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "inspection_panel", map[string]interface{}{"name": "Review", "indicator": "pending"})
	for _, team := range []string{group, operators} {
		permissions := read | auth.GroupExecute
		if team == operators {
			permissions |= auth.GroupUpdate
		}
		grant("world", world("inspection_panel"), team, permissions)
		grant("inspection_panel", panel, team, permissions)
	}
	grant("action", accessGroupsE2EFindActionID(t, f.Client, f.URL, admin, "inspection_panel", "acknowledge"), operators, auth.GroupExecute)
	output := rtcRunBrowserRecipe(t, map[string]interface{}{
		"playwrightModule": module, "appURL": app, "baseURL": f.URL, "panel": panel,
		"operator": operator, "admin": admin, "reviewModel": reviewModel,
		"users": map[string]interface{}{"inspector": map[string]string{"email": inspector.Email, "password": inspector.Password, "group": group}},
	})
	var result struct {
		Before, After struct {
			ID string `json:"reference_id"`
		}
		Session, Snapshot string
	}
	if err := json.Unmarshal(output, &result); err != nil {
		t.Fatal(err)
	}
	if result.Before.ID == "" || result.After.ID == "" || result.Before.ID == result.After.ID || vision.Load() != 2 || decision.Load() != 2 {
		t.Fatalf("unexpected observation jobs or executions %d/%d", vision.Load(), decision.Load())
	}
	for _, job := range []string{result.Before.ID, result.After.ID, result.Snapshot} {
		row := waitMediaJob(t, f, inspector.Token, job, "completed")
		evidence := row["result"].(map[string]interface{})["evidence"].(map[string]interface{})
		if evidence["observed_at"] == nil || evidence["observed_at"] != evidence["ended_at"] || evidence["rtc_session_id"] != result.Session {
			t.Fatal("wrong snapshot evidence")
		}
		if row["user_account_id"] != inspector.Reference {
			t.Fatal("wrong evidence owner")
		}
		accessGroupsE2EAssertStatus(t, f.Client, "GET", f.URL+"/api/media_job/"+job, operator, nil, 403)
	}
	if rtcQualificationRow(t, f, admin, "inspection_panel", panel)["indicator"] != "acknowledged" {
		t.Fatal("command did not persist")
	}
	usage := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/api_usage?page[size]=200", admin, nil, 200))
	expected := map[string]int{"media_job": 3, "llm_chat": 2, "llm_decision": 2, "rtc_session": 1}
	for _, row := range usage {
		attrs := row.(map[string]interface{})["attributes"].(map[string]interface{})
		kind, _ := attrs["request_type"].(string)
		if _, ok := expected[kind]; ok {
			if attrs["user_account_id"] != inspector.Reference || attrs["state"] != "completed" {
				t.Fatalf("wrong %s settlement", kind)
			}
			expected[kind]--
		}
	}
	for kind, n := range expected {
		if n != 0 {
			t.Fatalf("usage mismatch %s: %v", kind, expected)
		}
	}
	t.Logf("visual inspection %s", output)
}
