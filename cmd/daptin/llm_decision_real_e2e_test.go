package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const decisionE2EOutcome = `      - Method: EXECUTE
        Type: $llm.decision
        Reference: decision_result
        Attributes:
          model: ~model
          state: ~message
          questions:
            team:
              type: choice
              instructions: Which team handles this?
              criteria: {billing: Invoices, technical: Failures, other: Other}
            severity:
              type: score
              instructions: How severe is this?
              criteria: [Low, High]
            review:
              type: noul
              instructions: Does this need review?
`

func decisionE2ESchema() string {
	schema := "EnableGraphQL: true\n" + strings.Replace(llmE2EActionsSchema, "Tables:\n", `Tables:
  - TableName: document
    Columns:
      - Name: document_content
        IsForeignKey: true
        ForeignKeyData: {DataSource: cloud_store, Namespace: decision-files, KeyName: files}
  - TableName: decision_case
    Columns:
      - {Name: name, ColumnType: label, DataType: varchar(200)}
      - {Name: message, ColumnType: content, DataType: text}
      - {Name: team, ColumnType: label, DataType: varchar(100), IsNullable: true}
      - {Name: review_state, ColumnType: label, DataType: varchar(100), IsNullable: true}
`, 1)
	inputs := `    InFields:
      - {Name: model, ColumnType: label, DataType: varchar(200)}
      - {Name: message, ColumnType: content, DataType: text}
`
	schema += "\n  - Name: decision_e2e\n    OnType: world\n    InstanceOptional: true\n" + inputs + "    OutFields:\n" + decisionE2EOutcome
	schema += "  - Name: decision_switched_e2e\n    OnType: world\n    InstanceOptional: true\n" + inputs + `      - {Name: user_reference_id, ColumnType: label, DataType: varchar(200)}
    OutFields:
      - Method: SWITCH_USER
        Type: __as_user
        Attributes:
          user_reference_id: ~user_reference_id
` + decisionE2EOutcome
	schema += "  - Name: decision_continuation_e2e\n    OnType: world\n    InstanceOptional: true\n" + inputs + `    OutFields:
      - Method: POST
        Type: decision_case
        Attributes:
          name: decision-prior
          message: prior
` + decisionE2EOutcome + `      - Method: POST
        Type: decision_case
        Attributes:
          name: decision-continuation
          message: must roll back
      - Method: EXECUTE
        Type: $llm.decision
        Attributes: {}
`
	schema += `  - Name: triage
    OnType: decision_case
    InstanceOptional: false
    OutFields:
` + strings.ReplaceAll(strings.ReplaceAll(decisionE2EOutcome, "model: ~model", "model: decision-model"), "state: ~message", "state: ~subject.message") + `      - Method: PATCH
        Type: decision_case
        Condition: "!decision_result.answers.review.noul >= 0.9"
        Attributes:
          reference_id: ~subject.reference_id
          team: ~decision_result.answers.team.choice
          review_state: ready
      - Method: PATCH
        Type: decision_case
        Condition: "!decision_result.answers.review.noul < 0.9"
        Attributes:
          reference_id: ~subject.reference_id
          review_state: needs_review
`
	return schema
}

func TestLLMDecisionCompositionRealE2E(t *testing.T) {
	requireRealE2E(t)
	var calls, scheduled atomic.Int64
	var malformed atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/systemone" || r.Header.Get("Authorization") != "Bearer decision-key" {
			t.Error("incorrect provider path or credential")
		}
		var body struct {
			Model     string          `json:"model"`
			State     json.RawMessage `json:"state"`
			Questions map[string]struct {
				Type     string          `json:"type"`
				Criteria json.RawMessage `json:"criteria"`
			} `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			http.Error(w, "bad request", 400)
			return
		}
		if body.Model != "jev-pinned" {
			t.Error("incorrect upstream model")
		}
		if strings.Contains(string(body.State), "scheduled") {
			scheduled.Add(1)
		}
		answers := map[string]interface{}{}
		for id, q := range body.Questions {
			switch q.Type {
			case "choice":
				answers[id] = map[string]interface{}{"type": "choice", "choice": "billing", "confidence": 0.8, "probabilities": map[string]float64{"billing": 0.9, "technical": 0, "other": 0.1}}
			case "score":
				answers[id] = map[string]interface{}{"type": "score", "score": 0.2, "confidence": 0.6, "probabilities": map[string]float64{"0": 0.8, "1": 0.2}, "legend": map[string]string{"0": "Low", "1": "High"}}
			case "noul":
				p := 0.95
				if strings.Contains(string(body.State), "uncertain") {
					p = 0.5
				}
				answers[id] = map[string]interface{}{"type": "noul", "noul": p}
			}
		}
		if malformed.Load() {
			delete(answers, "review")
		}
		transportE2EWriteJSON(w, map[string]interface{}{"model": "jev-pinned", "answers": answers, "usage": map[string]int{"input_tokens": 20, "output_tokens": 3}})
	}))
	defer upstream.Close()
	options := transportE2EDaptinOptions{schema: decisionE2ESchema(), connectionString: filepath.Join(t.TempDir(), "decision.db")}
	f := startDaptinE2E(t, options)
	t.Cleanup(func() {
		if t.Failed() {
			logs := f.Process.logs.String()
			t.Log(logs[max(0, len(logs)-16000):])
		}
	})
	admin := f.SignupAdmin(t)
	accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "cloud_store", map[string]interface{}{"name": "decision-files", "store_type": "local", "store_provider": "local", "root_path": t.TempDir(), "store_parameters": "{}"})
	f.Process.stopProcess()
	f = startDaptinE2E(t, options)
	createLLME2ECatalog(t, f.Client, f.URL, admin, llmE2ECatalog{name: "decision-model", providerType: "typesafe", upstreamURL: upstream.URL, apiKey: "decision-key", upstreamModel: "jev-pinned", operations: []string{"decision"}, maxConcurrency: 4, pricing: `{"input_tokens":1000000,"output_tokens":0}`})
	waitForLLME2EModel(t, f.Client, f.URL, admin, "decision-model")
	model := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "llm_model", "name", "decision-model")
	adminID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "name", "E2E Admin")
	caller := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "decision-caller")
	callerID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", "decision-caller@test.local")
	attributes := map[string]interface{}{"model": "decision-model", "message": "invoice"}
	invoke := func(token, action string, attributes map[string]interface{}) (int, []byte) {
		return postLLMActionForStatus(t, f.Client, f.URL+"/action/world/"+action, token, map[string]interface{}{"attributes": attributes})
	}
	accessGroupsE2EGrantActionsExecute(t, f.Client, f.URL, admin, "world", "decision_e2e")
	accessGroupsE2EAssertStatus(t, f.Client, "PATCH", f.URL+"/api/llm_model/"+model, admin, accessGroupsE2ERecordPayload("llm_model", model, map[string]interface{}{"permission": 0}), 200)
	before := calls.Load()
	if status, body := postLLMActionForStatus(t, f.Client, f.URL+"/v1/systemone", caller, map[string]interface{}{"model": "decision-model", "state": "invoice", "questions": map[string]interface{}{"review": map[string]interface{}{"type": "noul", "instructions": "Review?"}}}); status != http.StatusForbidden || calls.Load() != before {
		t.Fatalf("direct model denial: %d %s", status, body)
	}
	// HandleAction authorizes the wrapper, then supplies trusted outcome authority.
	if status, body := invoke(caller, "decision_e2e", attributes); status != http.StatusOK || calls.Load() != before+1 {
		t.Fatalf("trusted decision action: %d %s", status, body)
	}
	accessGroupsE2EGrantUsersExecute(t, f.Client, f.URL, admin, "llm_model", model)
	result := transportE2EPostJSON(t, f.Client, f.URL+"/action/world/decision_e2e", caller, map[string]interface{}{"attributes": attributes})
	assertTransportE2EString(t, result, "0.Attributes.answers.team.choice", "billing")
	assertLLMActionUsage(t, result, "0.Attributes.usage.input_tokens", 20)
	assertLLMUsageOwnedBy(t, f.Client, f.URL, admin, callerID, 2)
	attributesSwitched := map[string]interface{}{"model": "decision-model", "message": "invoice", "user_reference_id": callerID}
	if status, body := invoke(admin, "decision_switched_e2e", attributesSwitched); status != 200 {
		t.Fatalf("switch: %d %s", status, body)
	}
	assertLLMUsageOwnedBy(t, f.Client, f.URL, admin, callerID, 3)
	// Both confident and uncertain results drive ordinary resource outcomes.
	for _, message := range []string{"invoice", "uncertain invoice"} {
		id := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "decision_case", map[string]interface{}{"name": message, "message": message})
		transportE2EPostJSON(t, f.Client, f.URL+"/action/decision_case/triage", admin, map[string]interface{}{"attributes": map[string]interface{}{"decision_case_id": id}})
		row := transportE2EGetJSON(t, f.Client, f.URL+"/api/decision_case/"+id, admin)
		want := "ready"
		if strings.Contains(message, "uncertain") {
			want = "needs_review"
		} else {
			assertTransportE2EString(t, row, "data.attributes.team", "billing")
		}
		assertTransportE2EString(t, row, "data.attributes.review_state", want)
	}
	malformed.Store(true)
	id := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "decision_case", map[string]interface{}{"name": "malformed", "message": "invoice"})
	status, body := postLLMActionForStatus(t, f.Client, f.URL+"/action/decision_case/triage", admin, map[string]interface{}{"attributes": map[string]interface{}{"decision_case_id": id}})
	if status < 400 {
		t.Fatalf("malformed answer accepted: %d %s", status, body)
	}
	row := transportE2EGetJSON(t, f.Client, f.URL+"/api/decision_case/"+id, admin)
	if value, _ := transportE2EPath(row, "data.attributes.review_state"); value != nil && value != "" {
		t.Fatal("malformed result performed business update")
	}
	malformed.Store(false)
	// Inference commits prior outcomes; a later failure rolls back only continuation writes.
	if status, body := invoke(admin, "decision_continuation_e2e", attributes); status < 400 || !strings.Contains(string(body), "model is required") {
		t.Fatalf("continuation failure: %d %s", status, body)
	}
	cases := accessGroupsE2EDataArray(t, transportE2EGetJSON(t, f.Client, f.URL+"/api/decision_case?page[size]=100", admin))
	foundPrior := false
	for _, row := range cases {
		name, _ := transportE2EPath(row, "attributes.name")
		if name == "decision-prior" {
			foundPrior = true
		}
		if name == "decision-continuation" {
			t.Fatal("failed action committed continuation write")
		}
	}
	if !foundPrior {
		t.Fatal("inference lost the committed prior write")
	}
	// GraphQL uses the same action, including its transaction continuation.
	intro := transportE2EPostJSON(t, f.Client, f.URL+"/graphql", admin, map[string]interface{}{"query": `{ __schema { mutationType { fields { name } } } }`})
	fields, _ := transportE2EPath(intro, "data.__schema.mutationType.fields")
	mutation := ""
	for _, field := range fields.([]interface{}) {
		name := field.(map[string]interface{})["name"].(string)
		if strings.EqualFold(strings.ReplaceAll(name, "_", ""), "executedecisione2eonworld") {
			mutation = name
		}
	}
	if mutation == "" {
		t.Fatal("missing GraphQL action")
	}
	graph := transportE2EPostJSON(t, f.Client, f.URL+"/graphql", admin, map[string]interface{}{"query": fmt.Sprintf(`mutation { %s(model:"decision-model",message:"graphql") { ResponseType } }`, mutation)})
	if failures, found := transportE2EPath(graph, "errors"); found {
		t.Fatalf("GraphQL: %#v", failures)
	}
	// Batch items enter the same HTTP decoder and are metered for the batch owner.
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	_ = writer.WriteField("purpose", "batch")
	part, _ := writer.CreateFormFile("file", "decision.jsonl")
	line := `{"custom_id":"decision","method":"POST","url":"/v1/systemone","body":{"model":"decision-model","state":"batch","questions":{"review":{"type":"noul","instructions":"Review?"}}}}`
	_, _ = io.WriteString(part, line+"\n")
	_ = writer.Close()
	upload := requestAssetE2E(t, f.Client, "POST", f.URL+"/v1/files", admin, &form, writer.FormDataContentType(), 200)
	var file map[string]interface{}
	_ = json.Unmarshal(upload, &file)
	batch := transportE2EPostJSON(t, f.Client, f.URL+"/v1/batches", admin, map[string]interface{}{"input_file_id": file["id"], "endpoint": "/v1/systemone", "completion_window": "24h"}).(map[string]interface{})
	deadline := time.Now().Add(20 * time.Second)
	for {
		batch = transportE2EGetJSON(t, f.Client, f.URL+"/v1/batches/"+batch["id"].(string), admin).(map[string]interface{})
		if batch["status"] == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("batch: %#v", batch)
		}
		time.Sleep(100 * time.Millisecond)
	}
	assertLLMActionUsage(t, batch, "request_counts.completed", 1)

	// Agent action tools reuse the performer; a run budget must survive nesting.
	var agentCalls atomic.Int64
	agentProvider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agentCalls.Add(1)
		var request struct {
			Messages []struct {
				Role string `json:"role"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		hasTool := false
		for _, m := range request.Messages {
			if m.Role == "tool" {
				hasTool = true
			}
		}
		message := map[string]interface{}{"role": "assistant", "content": "done"}
		finish := "stop"
		if !hasTool {
			finish = "tool_calls"
			message["content"] = ""
			message["tool_calls"] = []interface{}{map[string]interface{}{"id": "decision-call", "type": "function", "function": map[string]interface{}{"name": "daptin_action", "arguments": `{"entity":"world","action":"decision_e2e","attributes":{"model":"decision-model","message":"agent"}}`}}}
		}
		transportE2EWriteJSON(w, map[string]interface{}{"id": "agent-decision", "object": "chat.completion", "model": "agent-upstream", "choices": []interface{}{map[string]interface{}{"index": 0, "finish_reason": finish, "message": message}}, "usage": map[string]int{"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5}})
	}))
	defer agentProvider.Close()
	createLLME2ECatalog(t, f.Client, f.URL, admin, llmE2ECatalog{name: "decision-agent", upstreamURL: agentProvider.URL, apiKey: "agent-key", upstreamModel: "agent-upstream", operations: []string{"chat"}, capabilities: `{"tools":true}`, maxConcurrency: 2, pricing: `{"input_tokens":1000000,"output_tokens":0}`})
	waitForLLME2EModel(t, f.Client, f.URL, admin, "decision-agent")
	for index, scenario := range []struct {
		tokens, cost   int
		bounded, allow bool
	}{
		{0, 0, false, true},
		{20000, 0, false, false},
		{20000, 200000, true, true},
		{10000, 0, true, false},
	} {
		tokens := scenario.tokens
		if index == 2 {
			deployment := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "llm_deployment", "name", "decision-model")
			ready := transportE2EGetJSON(t, f.Client, f.URL+"/llm/readyz", admin)
			prior, _ := transportE2EPath(ready, "revision")
			accessGroupsE2EAssertStatus(t, f.Client, "PATCH", f.URL+"/api/llm_deployment/"+deployment, admin, accessGroupsE2ERecordPayload("llm_deployment", deployment, map[string]interface{}{"parameters": `{"decision_token_limits":{"input_tokens":16384,"output_tokens":1024}}`}), 200)
			deadline = time.Now().Add(5 * time.Second)
			for {
				ready = transportE2EGetJSON(t, f.Client, f.URL+"/llm/readyz", admin)
				revision, _ := transportE2EPath(ready, "revision")
				if revision.(float64) > prior.(float64) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("decision token limits did not activate")
				}
				time.Sleep(25 * time.Millisecond)
			}
		}
		config := fmt.Sprintf(`{"model":"decision-agent","instructions":"Call the action.","toolset":{"actions":["world.decision_e2e"]},"limits":{"turns":3,"seconds":30,"output_tokens":64,"tokens":%d,"cost_micros":%d}}`, tokens, scenario.cost)
		definition := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "agent", map[string]interface{}{"name": fmt.Sprintf("decision-agent-%d", index), "config": config})
		beforeDecision, beforeAgent := calls.Load(), agentCalls.Load()
		started := transportE2EPostJSON(t, f.Client, f.URL+"/action/agent/start", admin, map[string]interface{}{"attributes": map[string]interface{}{"agent_id": definition, "messages": []interface{}{map[string]interface{}{"role": "user", "content": "call"}}}})
		ref, _ := transportE2EPath(started, "0.Attributes.reference_id")
		deadline = time.Now().Add(20 * time.Second)
		want := "completed"
		delta := int64(1)
		if !scenario.allow {
			want = "unknown"
			delta = 0
		}
		for {
			run := transportE2EGetJSON(t, f.Client, f.URL+"/api/agentrun/"+ref.(string), admin)
			state, _ := transportE2EPath(run, "data.attributes.status")
			if state == want {
				if scenario.bounded && scenario.allow {
					stored, _ := transportE2EPath(run, "data.attributes.state")
					var state map[string]interface{}
					switch value := stored.(type) {
					case string:
						if err := json.Unmarshal([]byte(value), &state); err != nil {
							t.Fatal(err)
						}
					case map[string]interface{}:
						state = value
					default:
						t.Fatalf("invalid agent state: %#v", stored)
					}
					for metric, consumed := range map[string]int64{"total_tokens": 33, "cost_micros": 26} {
						assertLLMActionUsage(t, state, "budget."+metric+".consumed", consumed)
						assertLLMActionUsage(t, state, "budget."+metric+".reserved", 0)
					}
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("agent tokens=%d wanted %s: %#v", tokens, want, run)
			}
			time.Sleep(50 * time.Millisecond)
		}
		if calls.Load() != beforeDecision+delta || agentCalls.Load() <= beforeAgent {
			t.Fatalf("agent budget path: tokens=%d decisions=%d agentcalls=%d", tokens, calls.Load()-beforeDecision, agentCalls.Load()-beforeAgent)
		}
	}
	// A persisted task reuses the named action on the following runtime startup.
	task := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "task", map[string]interface{}{"name": "decision-scheduled", "job_type": "action", "entity_name": "world", "action_name": "decision_e2e", "schedule": "@every 5s", "active": true, "as_user_id": adminID, "attributes": `{"model":"decision-model","message":"scheduled"}`})
	f.Process.stopProcess()
	f = startDaptinE2E(t, options)
	deadline = time.Now().Add(20 * time.Second)
	for scheduled.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("scheduled decision did not reach provider")
		}
		time.Sleep(100 * time.Millisecond)
	}
	accessGroupsE2EAssertStatus(t, f.Client, "PATCH", f.URL+"/api/task/"+task, admin, accessGroupsE2ERecordPayload("task", task, map[string]interface{}{"active": false}), 200)

	// The asynchronous surfaces settle into the same ledger under their execution account.
	deadline = time.Now().Add(5 * time.Second)
	for {
		foundScheduled, foundBatch := false, false
		usageRows := accessGroupsE2EDataArray(t, transportE2EGetJSON(t, f.Client, f.URL+"/api/api_usage?page[size]=100", admin))
		for _, row := range usageRows {
			entity, _ := transportE2EPath(row, "attributes.entity_type")
			if entity != "llm_model" {
				continue
			}
			requestID, _ := transportE2EPath(row, "attributes.request_id")
			body, _ := transportE2EPath(row, "attributes.request_body")
			state, _ := transportE2EPath(row, "attributes.state")
			if requestID == "batch."+batch["id"].(string)+".1" {
				assertTransportE2EString(t, row, "attributes.user_account_id", adminID)
				foundBatch = state == "completed"
			}
			if strings.Contains(fmt.Sprint(body), "scheduled") {
				assertTransportE2EString(t, row, "attributes.user_account_id", adminID)
				foundScheduled = state == "completed"
			}
		}
		if foundScheduled && foundBatch {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("missing terminal usage: scheduled=%v batch=%v", foundScheduled, foundBatch)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
