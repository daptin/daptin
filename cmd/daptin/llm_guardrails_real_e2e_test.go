package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Exercise the public adapters with an independent provider and ordinary Daptin
// resource/config APIs. The provider journal is the denial side-effect oracle.
func TestLLMModelGuardrailsAllEntryPointsRealE2E(t *testing.T) {
	requireRealE2E(t)
	var mu sync.Mutex
	var received []string
	var budgets []float64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]interface{}
		if err := json.Unmarshal(raw, &body); err != nil {
			http.Error(w, "bad request", 400)
			return
		}
		mu.Lock()
		received = append(received, string(raw))
		if n, ok := body["max_completion_tokens"].(float64); ok {
			budgets = append(budgets, n)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/embeddings":
			transportE2EWriteJSON(w, map[string]interface{}{"object": "list", "data": []interface{}{map[string]interface{}{"object": "embedding", "index": 0, "embedding": []float64{0.1, 0.2}}}, "model": "guard-upstream", "usage": map[string]interface{}{"prompt_tokens": 2, "total_tokens": 2}})
		case "/v1/responses":
			transportE2EWriteJSON(w, map[string]interface{}{"id": "guard-response", "object": "response", "status": "completed", "model": "guard-upstream", "output": []interface{}{map[string]interface{}{"id": "msg-guard", "type": "message", "role": "assistant", "status": "completed", "content": []interface{}{map[string]interface{}{"type": "output_text", "text": "done", "annotations": []interface{}{}}}}}, "usage": map[string]interface{}{"input_tokens": 3, "output_tokens": 2, "total_tokens": 5}})
		default:
			if body["stream"] == true {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"id\":\"guard-stream\",\"object\":\"chat.completion.chunk\",\"model\":\"guard-upstream\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"done\"},\"finish_reason\":null}]}\n\n")
				fmt.Fprint(w, "data: {\"id\":\"guard-stream\",\"object\":\"chat.completion.chunk\",\"model\":\"guard-upstream\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\ndata: [DONE]\n\n")
			} else {
				transportE2EWriteJSON(w, map[string]interface{}{"id": "guard-chat", "object": "chat.completion", "model": "guard-upstream", "choices": []interface{}{map[string]interface{}{"index": 0, "message": map[string]interface{}{"role": "assistant", "content": "done"}, "finish_reason": "stop"}}, "usage": map[string]interface{}{"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5}})
			}
		}
	}))
	defer upstream.Close()
	// The policy service records attempted scheduled inference, independently
	// of the model-provider journal used to prove denial has no inference effect.
	var policyMu sync.Mutex
	var policyInputs []string
	policyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		policyMu.Lock()
		policyInputs = append(policyInputs, string(raw))
		policyMu.Unlock()
		fmt.Fprint(w, `{"allowed":true}`)
	}))
	defer policyServer.Close()
	schema := "EnableGraphQL: true\n" + strings.Replace(llmE2EActionsSchema, "Tables:\n", `Tables:
  - TableName: document
    Columns:
      - Name: document_content
        IsForeignKey: true
        ForeignKeyData: {DataSource: cloud_store, Namespace: guard-files, KeyName: files}
`, 1)

	options := transportE2EDaptinOptions{schema: schema, connectionString: filepath.Join(t.TempDir(), "guard.db")}
	f := startDaptinE2E(t, options)
	t.Cleanup(func() {
		if t.Failed() {
			logs := f.Process.logs.String()
			if len(logs) > 30000 {
				logs = logs[len(logs)-30000:]
			}
			t.Log(logs)
		}
	})
	admin := f.SignupAdmin(t)
	caller := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "guard-caller")
	callerID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", "guard-caller@test.local")
	adminID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "name", "E2E Admin")
	createLLME2ECatalog(t, f.Client, f.URL, admin, llmE2ECatalog{name: "guard-model", upstreamURL: upstream.URL, apiKey: "guard-key", upstreamModel: "guard-upstream", operations: []string{"chat", "responses", "embeddings"}, maxConcurrency: 8, capabilities: `{"tools":true}`})
	model := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "llm_model", "name", "guard-model")
	patch := func(fields map[string]interface{}) {
		t.Helper()
		accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/llm_model/"+model, admin, accessGroupsE2ERecordPayload("llm_model", model, fields), 200)
	}
	patch(map[string]interface{}{"guardrails": fmt.Sprintf(`[{"name":"observe","kind":"http","priority":-1,"config":{"endpoint":%q,"allow_insecure":true,"allow_private_network":true}},{"name":"composed","kind":"composite","config":{"any":[{"kind":"phrase","config":{"mode":"allow","patterns":["ACCEPT"],"case_sensitive":true}},{"kind":"phrase","config":{"mode":"deny","patterns":["-deny"],"case_sensitive":true}}]}}]`, policyServer.URL), "permission": 0, "invocation_policy": `{"stream_keepalive_ms":10,"finalization_timeout_ms":1000}`, "default_parameters": `{"chat":{"max_completion_tokens":80},"responses":{"max_output_tokens":80}}`})
	accessGroupsE2EGrantUsersExecute(t, f.Client, f.URL, admin, "llm_model", model)
	accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "cloud_store", map[string]interface{}{"name": "guard-files", "store_type": "local", "store_provider": "local", "root_path": t.TempDir(), "store_parameters": "{}"})
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/llm_model/"+model, caller, accessGroupsE2ERecordPayload("llm_model", model, map[string]interface{}{"guardrails": "[]", "invocation_policy": `{"stream_keepalive_ms":1,"finalization_timeout_ms":1}`}), 403)
	// File-store bindings apply at the owning restart.
	f.Process.stopProcess()
	f = startDaptinE2E(t, options)
	waitForLLME2EModel(t, f.Client, f.URL, admin, "guard-model")
	wait := func(what string, check func() bool) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if check() {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("timed out: %s\n%s", what, f.Process.logs.String())
	}
	chat := func(text string, stream bool) map[string]interface{} {
		return map[string]interface{}{"model": "guard-model", "messages": []interface{}{map[string]interface{}{"role": "user", "content": text}}, "stream": stream}
	}
	for _, stream := range []bool{false, true} {
		status, body := postLLMActionForStatus(t, f.Client, f.URL+"/v1/chat/completions", caller, chat("direct-deny", stream))
		if !strings.Contains(string(body), "request rejected by guardrail") || (!stream && status != 400) {
			t.Fatalf("HTTP denial: %d %s", status, body)
		}
		status, body = postLLMActionForStatus(t, f.Client, f.URL+"/v1/chat/completions", caller, chat(fmt.Sprint("ACCEPT direct-allow-", stream), stream))
		if status != 200 || !strings.Contains(string(body), "done") {
			t.Fatalf("HTTP success: %d %s", status, body)
		}
	}
	for _, route := range []string{"responses", "embeddings"} {
		for _, allow := range []bool{false, true} {
			text := route + "-deny"
			if allow {
				text = "ACCEPT " + route + "-allow"
			}
			status, body := postLLMActionForStatus(t, f.Client, f.URL+"/v1/"+route, caller, map[string]interface{}{"model": "guard-model", "input": text})
			want := 400
			if allow {
				want = 200
			}
			if status != want {
				t.Fatalf("%s: %d %s", route, status, body)
			}
		}
	}
	for _, action := range []string{"llm_e2e_chat", "llm_e2e_embedding", "llm_e2e_switched_chat"} {
		for _, allow := range []bool{false, true} {
			text := action + "-deny"
			if allow {
				text = "ACCEPT " + action + "-allow"
			}
			status, body := postLLMActionForStatus(t, f.Client, f.URL+"/action/world/"+action, admin, map[string]interface{}{"attributes": map[string]interface{}{"model": "guard-model", "prompt": text, "input": text, "user_reference_id": callerID}})
			if allow && status != 200 || !allow && (status < 400 || !strings.Contains(string(body), "guardrail")) {
				t.Fatalf("%s allow=%v: %d %s", action, allow, status, body)
			}
		}
	}
	// Discover the generated action mutation name rather than guessing casing.
	introspection := transportE2EPostJSON(t, f.Client, f.URL+"/graphql", admin, map[string]interface{}{"query": `{ __schema { mutationType { fields { name } } } }`})
	fields, _ := transportE2EPath(introspection, "data.__schema.mutationType.fields")
	mutation := ""
	for _, field := range fields.([]interface{}) {
		name := field.(map[string]interface{})["name"].(string)
		if strings.EqualFold(strings.ReplaceAll(name, "_", ""), "executellme2echatonworld") {
			mutation = name
		}
	}
	if mutation == "" {
		t.Fatalf("LLM action mutation not found: %#v", introspection)
	}
	for _, text := range []string{"graphql-deny", "ACCEPT graphql-allow"} {
		result := transportE2EPostJSON(t, f.Client, f.URL+"/graphql", admin, map[string]interface{}{"query": fmt.Sprintf(`mutation { %s(model: "guard-model", prompt: %q) { ResponseType } }`, mutation, text)})
		_, failed := transportE2EPath(result, "errors")
		if failed == strings.HasPrefix(text, "ACCEPT") {
			t.Fatalf("GraphQL guardrail: %#v", result)
		}
	}
	definition := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "agent", map[string]interface{}{"name": "guard-agent", "config": `{"model":"guard-model","instructions":"Answer briefly.","toolset":{},"limits":{"turns":2,"seconds":30,"output_tokens":64}}`})
	for _, allow := range []bool{false, true} {
		text := "agent-deny"
		if allow {
			text = "ACCEPT agent-allow"
		}
		response := transportE2EPostJSON(t, f.Client, f.URL+"/action/agent/start", admin, map[string]interface{}{"attributes": map[string]interface{}{"agent_id": definition, "messages": []interface{}{map[string]interface{}{"role": "user", "content": text}}}})
		ref, _ := transportE2EPath(response, "0.Attributes.reference_id")
		wanted := "failed"
		if allow {
			wanted = "completed"
		}
		wait("agent "+wanted, func() bool {
			row := transportE2EGetJSON(t, f.Client, f.URL+"/api/agentrun/"+ref.(string), admin)
			state, _ := transportE2EPath(row, "data.attributes.status")
			return state == wanted
		})
	}
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	_ = writer.WriteField("purpose", "batch")
	part, _ := writer.CreateFormFile("file", "guard.jsonl")
	for _, text := range []string{"batch-deny", "ACCEPT batch-allow"} {
		line, _ := json.Marshal(map[string]interface{}{"custom_id": text, "method": "POST", "url": "/v1/chat/completions", "body": chat(text, false)})
		_, _ = part.Write(append(line, '\n'))
	}
	_ = writer.Close()
	upload := requestAssetE2E(t, f.Client, http.MethodPost, f.URL+"/v1/files", admin, &form, writer.FormDataContentType(), 200)
	var file map[string]interface{}
	_ = json.Unmarshal(upload, &file)
	batch := transportE2EPostJSON(t, f.Client, f.URL+"/v1/batches", admin, map[string]interface{}{"input_file_id": file["id"], "endpoint": "/v1/chat/completions", "completion_window": "24h"}).(map[string]interface{})
	var completed interface{}
	wait("batch terminal counts", func() bool {
		completed = transportE2EGetJSON(t, f.Client, f.URL+"/v1/batches/"+batch["id"].(string), admin)
		state, _ := transportE2EPath(completed, "status")
		return state == "completed"
	})
	for key, want := range map[string]float64{"completed": 1, "failed": 1} {
		value, _ := transportE2EPath(completed, "request_counts."+key)
		if value != want {
			t.Fatalf("batch counts: %#v", completed)
		}
	}
	usageRows := accessGroupsE2EDataArray(t, transportE2EGetJSON(t, f.Client, f.URL+"/api/api_usage?page[size]=200", admin))
	batchUsage := 0
	for _, row := range usageRows {
		id, _ := transportE2EPath(row, "attributes.request_id")
		if id == "batch."+batch["id"].(string)+".1" {
			t.Fatal("denied batch input created an inference reservation")
		}
		if id == "batch."+batch["id"].(string)+".2" {
			batchUsage++
			assertTransportE2EString(t, row, "attributes.user_account_id", adminID)
			assertTransportE2EString(t, row, "attributes.state", "completed")
		}
	}
	if batchUsage != 1 {
		t.Fatalf("batch owner usage rows=%d", batchUsage)
	}

	mu.Lock()
	for _, raw := range received {
		if strings.Contains(raw, "-deny") {
			t.Errorf("denied input reached provider: %s", raw)
		}
	}
	foundDefault := false
	for _, n := range budgets {
		if n == 80 {
			foundDefault = true
		}
	}
	mu.Unlock()
	if !foundDefault {
		t.Fatal("model default output budget was not forwarded")
	}
	// Direct inference and SWITCH_USER use the active account; the wrapper
	// action itself continues to meter its original caller separately.
	assertLLMUsageOwnedBy(t, f.Client, f.URL, admin, callerID, 5)
	assertLLMActionMeteringOwnedBy(t, f.Client, f.URL, admin, adminID, 1)
	// Two public models can route to the same provider with different policies.
	provider := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "llm_provider", "name", "guard-model")
	other := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "llm_model", map[string]interface{}{"name": "unguarded-model", "operations": `["chat"]`, "default_parameters": `{"chat":{"max_completion_tokens":31}}`})
	accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "llm_deployment", map[string]interface{}{"name": "unguarded-route", "llm_model_id": other, "llm_provider_id": provider, "upstream_model": "guard-upstream", "operations": `["chat"]`})
	waitForLLME2EModel(t, f.Client, f.URL, admin, "unguarded-model")
	body := chat("different model", false)
	body["model"] = "unguarded-model"
	status, raw := postLLMActionForStatus(t, f.Client, f.URL+"/v1/chat/completions", admin, body)
	if status != 200 {
		t.Fatalf("model isolation: %d %s", status, raw)
	}
	mu.Lock()
	lastBudget := budgets[len(budgets)-1]
	mu.Unlock()
	if lastBudget != 31 {
		t.Fatalf("other model inherited output budget: %v", lastBudget)
	}
	// Persisted tasks are registered by the existing runtime startup path.
	tasks := []string{}
	for _, prompt := range []string{"ACCEPT scheduled-allow", "scheduled-deny"} {
		attrs, _ := json.Marshal(map[string]interface{}{"prompt": prompt, "model": "guard-model"})
		tasks = append(tasks, accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "task", map[string]interface{}{"name": prompt, "job_type": "action", "entity_name": "world", "action_name": "llm_e2e_chat", "schedule": "@every 5s", "active": true, "as_user_id": adminID, "attributes": string(attrs)}))
	}

	f.Process.stopProcess()
	f = startDaptinE2E(t, options)
	wait("scheduled allowed provider and denied policy check", func() bool {
		policyMu.Lock()
		found := false
		for _, raw := range policyInputs {
			if strings.Contains(raw, "scheduled-deny") {
				found = true
			}
		}
		policyMu.Unlock()
		mu.Lock()
		defer mu.Unlock()
		for _, raw := range received {
			if strings.Contains(raw, "scheduled-allow") && found {
				return true
			}
		}
		return false
	})
	for _, id := range tasks {
		accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/task/"+id, admin, accessGroupsE2ERecordPayload("task", id, map[string]interface{}{"active": false}), 200)
	}
	mu.Lock()
	for _, raw := range received {
		if strings.Contains(raw, "scheduled-deny") {
			t.Error("denied scheduled input reached provider")
		}
	}
	mu.Unlock()
	scheduledUsage := false
	for _, row := range accessGroupsE2EDataArray(t, transportE2EGetJSON(t, f.Client, f.URL+"/api/api_usage?page[size]=200", admin)) {
		body, _ := transportE2EPath(row, "attributes.request_body")
		entity, _ := transportE2EPath(row, "attributes.entity_type")
		if entity == "llm_model" && strings.Contains(fmt.Sprint(body), "scheduled-allow") {
			scheduledUsage = true
			assertTransportE2EString(t, row, "attributes.user_account_id", adminID)
			assertTransportE2EString(t, row, "attributes.state", "completed")
		}
	}
	if !scheduledUsage {
		t.Fatal("scheduled inference did not settle usage for its execution account")
	}

	// Output denial still consumes the provider's actual usage and the active
	// account's quota. Input denial above never creates that reservation.
	plan := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "api_plan", map[string]interface{}{
		"name": "guard-output-quota", "limits": `[{"metric":"requests","window":"month","maximum":1,"mode":"hard"}]`,
	})
	transportE2EPostJSON(t, f.Client, f.URL+"/action/world/llm_e2e_assign_plan", admin, map[string]interface{}{
		"attributes": map[string]interface{}{"user_reference_id": callerID, "api_plan_id": plan},
	})
	health := func() interface{} {
		state := transportE2EGetJSON(t, f.Client, f.URL+"/llm/healthz", admin)
		revision, _ := transportE2EPath(state, "revision")
		return revision
	}
	revision := health()
	patch(map[string]interface{}{"guardrails": `[{"name":"output","kind":"phrase","phase":"output","config":{"mode":"deny","patterns":["done"]}}]`})
	wait("output policy activation", func() bool { return health() != revision })
	mu.Lock()
	before := len(received)
	mu.Unlock()
	status, raw = postLLMActionForStatus(t, f.Client, f.URL+"/v1/chat/completions", caller, chat("output-rejected", false))
	if status != 400 || !strings.Contains(string(raw), "request rejected by guardrail") || strings.Contains(string(raw), "done") {
		t.Fatalf("output rejection: %d %s", status, raw)
	}
	status, raw = postLLMActionForStatus(t, f.Client, f.URL+"/v1/chat/completions", caller, chat("quota-denied", false))
	if status != http.StatusPaymentRequired {
		t.Fatalf("output rejection quota: %d %s", status, raw)
	}
	mu.Lock()
	after := len(received)
	mu.Unlock()
	if after != before+1 {
		t.Fatalf("output/quota inference calls=%d, want 1", after-before)
	}
	settled := 0
	for _, row := range accessGroupsE2EDataArray(t, transportE2EGetJSON(t, f.Client, f.URL+"/api/api_usage?page[size]=200", admin)) {
		body, _ := transportE2EPath(row, "attributes.request_body")
		entity, _ := transportE2EPath(row, "attributes.entity_type")
		if entity != "llm_model" || !strings.Contains(fmt.Sprint(body), "output-rejected") {
			continue
		}
		settled++
		assertTransportE2EString(t, row, "attributes.user_account_id", callerID)
		assertTransportE2EString(t, row, "attributes.state", "completed")
		measures, _ := transportE2EPath(row, "attributes.measures")
		if measures.(map[string]interface{})["total_tokens"] != float64(5) {
			t.Fatalf("output rejection measures: %v", measures)
		}
		metadata, _ := transportE2EPath(row, "attributes.metadata")
		if metadata.(map[string]interface{})["status"] != "rejected" {
			t.Fatalf("output rejection metadata: %v", metadata)
		}
		response, _ := transportE2EPath(row, "attributes.response_body")
		if strings.Contains(fmt.Sprint(response), "done") {
			t.Fatal("output rejection retained rejected provider content")
		}
	}
	if settled != 1 {
		t.Fatalf("output rejection settled rows=%d", settled)
	}
	assertLLMUsageOwnedBy(t, f.Client, f.URL, admin, callerID, 6)
}

func TestLLMGuardrailsClusterConfigurationRealE2E(t *testing.T) {
	requireRealE2E(t)
	if os.Getenv("DAPTIN_E2E_MAIL_POSTGRES_BIN") == "" {
		t.Skip("set DAPTIN_E2E_MAIL_POSTGRES_BIN for disposable PostgreSQL/Olric qualification")
	}
	options := mailProtocolDatabase(t)
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if strings.Contains(fmt.Sprint(body["messages"]), "slow-model-policy") {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(250 * time.Millisecond):
			}
		}
		transportE2EWriteJSON(w, map[string]interface{}{"id": "cluster-guard", "object": "chat.completion", "model": "cluster-upstream", "choices": []interface{}{map[string]interface{}{"index": 0, "message": map[string]interface{}{"role": "assistant", "content": fmt.Sprint(body["max_completion_tokens"])}, "finish_reason": "stop"}}, "usage": map[string]interface{}{"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5}})
	}))
	defer upstream.Close()
	startA, startB := transportE2EClusterStarter(t, options)
	first := startA()
	admin := first.SignupAdmin(t)
	createLLME2ECatalog(t, first.Client, first.URL, admin, llmE2ECatalog{name: "cluster-guard", upstreamURL: upstream.URL, apiKey: "cluster-key", upstreamModel: "cluster-upstream", operations: []string{"chat"}, maxConcurrency: 4})
	model := accessGroupsE2EFindResourceID(t, first.Client, first.URL, admin, "llm_model", "name", "cluster-guard")
	patch := func(policy string) {
		t.Helper()
		accessGroupsE2EAssertStatus(t, first.Client, http.MethodPatch, first.URL+"/api/llm_model/"+model, admin, accessGroupsE2ERecordPayload("llm_model", model, map[string]interface{}{"guardrails": policy}), 200)
	}
	patch(`[{"name":"required","kind":"phrase","config":{"mode":"allow","patterns":["FIRST"]}}]`)
	second := startB()
	waitForLLME2ECluster(t, first.Client, first.URL, second.URL, admin)
	invoke := func(node *daptinE2EFixture, text string) (int, []byte) {
		t.Helper()
		return postLLMActionForStatus(t, node.Client, node.URL+"/v1/chat/completions", admin, map[string]interface{}{"model": "cluster-guard", "messages": []interface{}{map[string]interface{}{"role": "user", "content": text}}})
	}
	setDefaults := func(value int) {
		t.Helper()
		raw := fmt.Sprintf(`{"chat":{"max_completion_tokens":%d}}`, value)
		accessGroupsE2EAssertStatus(t, first.Client, http.MethodPatch, first.URL+"/api/llm_model/"+model, admin, accessGroupsE2ERecordPayload("llm_model", model, map[string]interface{}{"default_parameters": raw}), 200)
	}
	setDefaults(81)
	for _, node := range []*daptinE2EFixture{first, second} {
		deadline := time.Now().Add(35 * time.Second)
		for {
			status, body := invoke(node, "FIRST model default")
			if status == 200 && bytes.Contains(body, []byte(`"content":"81"`)) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("model default did not reload at %s: %d %s", node.URL, status, body)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	provider := accessGroupsE2EFindResourceID(t, first.Client, first.URL, admin, "llm_provider", "name", "cluster-guard")
	patient := accessGroupsE2ECreateRecord(t, first.Client, first.URL, admin, "llm_model", map[string]interface{}{"name": "cluster-patient", "operations": `["chat"]`, "invocation_policy": `{"request_timeout_ms":2000}`})
	accessGroupsE2ECreateRecord(t, first.Client, first.URL, admin, "llm_deployment", map[string]interface{}{"name": "patient-route", "llm_model_id": patient, "llm_provider_id": provider, "upstream_model": "cluster-upstream", "operations": `["chat"]`, "circuit": `{"failures":2,"window_ms":2000,"cooldown_ms":1000}`})
	accessGroupsE2EAssertStatus(t, first.Client, http.MethodPatch, first.URL+"/api/llm_model/"+model, admin, accessGroupsE2ERecordPayload("llm_model", model, map[string]interface{}{"invocation_policy": `{"request_timeout_ms":80}`}), 200)
	for _, node := range []*daptinE2EFixture{first, second} {
		waitForLLME2EModel(t, node.Client, node.URL, admin, "cluster-patient")
		deadline := time.Now().Add(35 * time.Second)
		for {
			status, body := invoke(node, "FIRST slow-model-policy")
			if status == 504 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("model deadline did not converge: %d %s", status, body)
			}
			time.Sleep(100 * time.Millisecond)
		}
		status, body := postLLMActionForStatus(t, node.Client, node.URL+"/v1/chat/completions", admin, map[string]interface{}{"model": "cluster-patient", "messages": []interface{}{map[string]interface{}{"role": "user", "content": "slow-model-policy"}}})
		if status != 200 {
			t.Fatalf("model deadline crossed models: %d %s", status, body)
		}
	}
	patch(`[{"name":"required","kind":"phrase","config":{"mode":"allow","patterns":["SECOND"]}}]`)
	deadline := time.Now().Add(35 * time.Second)
	for _, node := range []*daptinE2EFixture{first, second} {
		for {
			status, body := invoke(node, "FIRST revoked")
			if status == 400 && bytes.Contains(body, []byte("guardrail")) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("policy did not converge at %s: %d %s", node.URL, status, body)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	before := calls.Load()
	for _, node := range []*daptinE2EFixture{first, second} {
		status, _ := invoke(node, "FIRST revoked")
		if status != 400 {
			t.Fatal("revoked policy accepted")
		}
	}
	if calls.Load() != before {
		t.Fatal("revoked input reached cluster provider")
	}
	for _, invalid := range []map[string]interface{}{{"invocation_policy": `{"max_attempts":13}`}, {"invocation_policy": `{"request_timeout_ms":80}`, "guardrails": `[{"name":"broken","kind":"regex","config":{"mode":"allow","patterns":["["]}}]`}} {
		previous := transportE2EGetJSON(t, first.Client, first.URL+"/llm/healthz", admin)
		rejected, _ := transportE2EPath(previous, "rejected_revision")
		accessGroupsE2EAssertStatus(t, first.Client, http.MethodPatch, first.URL+"/api/llm_model/"+model, admin, accessGroupsE2ERecordPayload("llm_model", model, invalid), 200)
		// Each node reports rejection while retaining the last valid model policy.
		for _, node := range []*daptinE2EFixture{first, second} {
			deadline := time.Now().Add(35 * time.Second)
			for {
				raw := requestAssetE2E(t, node.Client, http.MethodGet, node.URL+"/llm/healthz", admin, nil, "", 200)
				var state map[string]interface{}
				_ = json.Unmarshal(raw, &state)
				if state["degraded"] == true && state["rejected_revision"] != rejected {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("invalid catalog not reported: %s", raw)
				}
				time.Sleep(100 * time.Millisecond)
			}
			status, _ := invoke(node, "FIRST remains denied")
			if status != 400 {
				t.Fatal("invalid candidate erased active policy")
			}
			status, _ = invoke(node, "SECOND stays allowed")
			if status != 200 {
				t.Fatal("invalid candidate disabled last-good policy")
			}
		}
	}
	patch("[]")
	for _, node := range []*daptinE2EFixture{first, second} {
		deadline := time.Now().Add(35 * time.Second)
		for {
			status, body := invoke(node, "removed policy")
			if status == 200 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("repair did not converge: %d %s", status, body)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
}
