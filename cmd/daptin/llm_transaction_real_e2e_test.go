package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The wrapper is deliberately unmetered: wrapper metering has its own failure
// cleanup, which would hide a rollback captured before the LLM continuation.
func TestLLMActionContinuationRollbackRealE2E(t *testing.T) {
	requireRealE2E(t)
	var calls atomic.Int64
	upstream := startLLME2EUpstream(t, "continuation-key", "continuation-upstream", "ok", func() bool { calls.Add(1); return true })
	defer upstream.Close()
	schema := "EnableGraphQL: true\n" + strings.Replace(llmE2EActionsSchema, "  - Name: llm_e2e_embedding", `      - Method: POST
        Type: credential
        Attributes:
          name: continuation-must-rollback
          content: '{}'
      - Method: EXECUTE
        Type: $llm.chat
        Attributes: {}
  - Name: llm_e2e_embedding`, 1)
	schema += `
  - Name: llm_e2e_probe
    OnType: world
    InstanceOptional: true
    OutFields:
      - Method: POST
        Type: credential
        Attributes:
          name: continuation-probe
          content: '{}'
`
	options := transportE2EDaptinOptions{schema: schema, connectionString: filepath.Join(t.TempDir(), "continuation.db")}
	f := startDaptinE2E(t, options)
	token := f.SignupAdmin(t)
	adminID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, token, "user_account", "name", "E2E Admin")
	createLLME2ECatalog(t, f.Client, f.URL, token, llmE2ECatalog{name: "continuation-model", upstreamURL: upstream.URL, apiKey: "continuation-key", upstreamModel: "continuation-upstream", operations: []string{"chat"}, maxConcurrency: 2})
	waitForLLME2EModel(t, f.Client, f.URL, token, "continuation-model")
	taskID := accessGroupsE2ECreateRecord(t, f.Client, f.URL, token, "task", map[string]interface{}{
		"name": "continuation-rollback", "job_type": "action", "entity_name": "world", "action_name": "llm_e2e_chat", "schedule": "@every 5s", "active": true, "as_user_id": adminID,
		"attributes": `{"model":"continuation-model","prompt":"hello"}`,
	})
	f.Process.stopProcess()
	f = startDaptinE2E(t, options)
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(f.Process.logs.String(), "scheduled task failed") && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	logs := f.Process.logs.String()
	if calls.Load() != 1 || !strings.Contains(logs, "model is required") || !strings.Contains(logs, "scheduled task failed") {
		t.Fatalf("expected successful inference then later failure; provider calls=%d\n%s", calls.Load(), logs)
	}
	// Bound the probe so the original leak fails here instead of hanging the suite.
	client := &http.Client{Timeout: time.Second}
	request, err := http.NewRequest(http.MethodGet, f.URL+"/api/credential?page[size]=100", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("continuation transaction retained the database connection after action failure: %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("database probe status=%d", response.StatusCode)
	}
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/task/"+taskID, token, accessGroupsE2ERecordPayload("task", taskID, map[string]interface{}{"active": false}), 200)
	rows := accessGroupsE2EDataArray(t, transportE2EGetJSON(t, f.Client, f.URL+"/api/credential?page[size]=100", token))
	for _, row := range rows {
		name, _ := transportE2EPath(row, "attributes.name")
		if name == "continuation-must-rollback" {
			t.Fatal("failed action committed its continuation write")
		}
	}
	assertLLMUsageOwnedBy(t, f.Client, f.URL, token, adminID, 1)

	// GraphQL executes sibling mutation fields in the same live request. The
	// second field must acquire the connection released by the failed first one.
	introspection := transportE2EPostJSON(t, f.Client, f.URL+"/graphql", token, map[string]interface{}{"query": `{ __schema { mutationType { fields { name } } } }`})
	fields, _ := transportE2EPath(introspection, "data.__schema.mutationType.fields")
	mutations := map[string]string{}
	for _, field := range fields.([]interface{}) {
		name := field.(map[string]interface{})["name"].(string)
		mutations[strings.ToLower(strings.ReplaceAll(name, "_", ""))] = name
	}
	chat, probe := mutations["executellme2echatonworld"], mutations["executellme2eprobeonworld"]
	if chat == "" || probe == "" {
		t.Fatalf("missing action mutations: %#v", mutations)
	}
	result := transportE2EPostJSON(t, &http.Client{Timeout: 3 * time.Second}, f.URL+"/graphql", token, map[string]interface{}{
		"query": fmt.Sprintf(`mutation { failed: %s(model: "continuation-model", prompt: "hello") { ResponseType } probe: %s { ResponseType } }`, chat, probe),
	})
	if _, failed := transportE2EPath(result, "errors"); !failed {
		t.Fatalf("expected late outcome failure: %#v", result)
	}
	if value, _ := transportE2EPath(result, "data.probe"); value == nil {
		t.Fatalf("sibling action could not reuse database connection: %#v", result)
	}

	// An agent action tool must release the continuation before writing its
	// existing unknown-outcome evidence and terminal state.
	agentProvider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		args := `{"entity":"world","action":"llm_e2e_chat","attributes":{"model":"continuation-model","prompt":"hello"}}`
		transportE2EWriteJSON(w, map[string]interface{}{
			"id": "agent-action", "object": "chat.completion", "model": "agent-upstream",
			"choices": []interface{}{map[string]interface{}{
				"index": 0, "finish_reason": "tool_calls",
				"message": map[string]interface{}{
					"role": "assistant", "content": "",
					"tool_calls": []interface{}{map[string]interface{}{
						"id": "action-call", "type": "function",
						"function": map[string]interface{}{"name": "daptin_action", "arguments": args},
					}},
				},
			}},
			"usage": map[string]interface{}{"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5},
		})
	}))
	defer agentProvider.Close()
	createLLME2ECatalog(t, f.Client, f.URL, token, llmE2ECatalog{name: "continuation-agent", upstreamURL: agentProvider.URL, apiKey: "agent-key", upstreamModel: "agent-upstream", operations: []string{"chat"}, maxConcurrency: 2, capabilities: `{"tools":true}`})
	waitForLLME2EModel(t, f.Client, f.URL, token, "continuation-agent")
	definition := accessGroupsE2ECreateRecord(t, f.Client, f.URL, token, "agent", map[string]interface{}{"name": "continuation-agent", "config": `{"model":"continuation-agent","instructions":"Call the action.","toolset":{"actions":["world.llm_e2e_chat"]},"limits":{"turns":2,"seconds":30,"output_tokens":64}}`})
	started := transportE2EPostJSON(t, f.Client, f.URL+"/action/agent/start", token, map[string]interface{}{"attributes": map[string]interface{}{"agent_id": definition, "messages": []interface{}{map[string]interface{}{"role": "user", "content": "call"}}}})
	ref, _ := transportE2EPath(started, "0.Attributes.reference_id")
	deadline = time.Now().Add(10 * time.Second)
	for {
		row := transportE2EGetJSON(t, client, f.URL+"/api/agentrun/"+ref.(string), token)
		state, _ := transportE2EPath(row, "data.attributes.status")
		if state == "unknown" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent did not record action failure promptly: %#v", row)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if calls.Load() != 3 {
		t.Fatalf("inner provider calls=%d, want 3", calls.Load())
	}
	rows = accessGroupsE2EDataArray(t, transportE2EGetJSON(t, f.Client, f.URL+"/api/credential?page[size]=100", token))
	for _, row := range rows {
		name, _ := transportE2EPath(row, "attributes.name")
		if name == "continuation-must-rollback" {
			t.Fatal("GraphQL or agent action committed its failed continuation")
		}
	}
	assertLLMUsageOwnedBy(t, f.Client, f.URL, token, adminID, 4)
}
