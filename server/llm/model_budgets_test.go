package llm

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/resource"
	"github.com/daptin/llmgateway/contract"
	"github.com/daptin/llmgateway/protocol/openai"
)

func TestResourceModelStreamAndFinalizationBudgets(t *testing.T) {
	database, cruds, embedded, reference := newCatalogTestResources(t)
	owner := &auth.SessionUser{UserId: 1, UserReferenceId: reference, Groups: auth.GroupPermissionList{{GroupReferenceId: cruds["world"].AdministratorGroupId}}}
	rows := catalogVersionFixtures(t, database, cruds, owner)
	entered := make(chan struct{}, 2)
	releaseJSON := make(chan struct{})
	releaseStream := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			http.Error(w, "invalid body", 400)
			return
		}
		if body["stream"] == true {
			select {
			case <-releaseStream:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"id\":\"budget-stream\",\"object\":\"chat.completion.chunk\",\"model\":\"upstream-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"budget-stream\",\"object\":\"chat.completion.chunk\",\"model\":\"upstream-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\ndata: [DONE]\n\n")
			return
		}
		entered <- struct{}{}
		select {
		case <-releaseJSON:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"budget-chat","object":"chat.completion","model":"upstream-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
	}))
	defer upstream.Close()
	tx, err := database.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	updateLLMAuthorizationResource(t, cruds, owner, tx, "llm_provider", rows["llm_provider"], map[string]interface{}{"base_url": upstream.URL + "/v1", "allow_insecure": true, "allow_private_network": true})
	updateLLMAuthorizationResource(t, cruds, owner, tx, "llm_model", rows["llm_model"], map[string]interface{}{"invocation_policy": `{"stream_keepalive_ms":10,"finalization_timeout_ms":30}`})
	patient := createLLMAuthorizationResource(t, cruds, owner, tx, "llm_model", map[string]interface{}{"name": "patient-finalization", "operations": `["chat"]`, "invocation_policy": `{"stream_keepalive_ms":200,"finalization_timeout_ms":1000}`})
	createLLMAuthorizationResource(t, cruds, owner, tx, "llm_deployment", map[string]interface{}{"name": "patient-budget-route", "llm_model_id": daptinid.InterfaceToDIR(patient["reference_id"]).String(), "llm_provider_id": daptinid.InterfaceToDIR(rows["llm_provider"]["reference_id"]).String(), "upstream_model": "upstream-model", "operations": `["chat"]`})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	host, err := NewGateway(context.Background(), cruds, newCatalogClusterClient(t, embedded))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := host.Drain(ctx); err != nil {
			t.Error(err)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	shortDone, patientDone := make(chan error, 1), make(chan error, 1)
	for _, call := range []struct {
		id, model string
		done      chan error
	}{{"short-budget", "reconciliation-model", shortDone}, {"patient-budget", "patient-finalization", patientDone}} {
		request, err := openai.DecodeChatRequest(contract.ID(call.id), []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}],"max_tokens":8}`, call.model)))
		if err != nil {
			t.Fatal(err)
		}
		go func(request contract.Request, done chan error) {
			_, err := host.Invoke(ctx, owner, request)
			done <- err
		}(request, call.done)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("both models did not reach provider")
		}
	}
	// One connection makes accounting contention visible. Inference holds no SQL tx.
	held, err := cruds["world"].BeginTransaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Rollback()
	close(releaseJSON)
	select {
	case err := <-shortDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("short accounting budget: %v", err)
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("model finalization budget did not bound SQL pool wait")
	}
	select {
	case err := <-patientDone:
		t.Fatalf("patient model did not retain its independent accounting budget: %v", err)
	default:
	}
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-patientDone:
		if err != nil {
			t.Fatalf("patient accounting failed: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("patient accounting did not finish")
	}
	tx, err = database.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	usage, _, err := cruds["api_usage"].GetRowsByWhereClauseWithTransaction("api_usage", nil, tx)
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]string{}
	for _, row := range usage {
		states[resource.StringOrEmpty(row["request_id"])] = resource.StringOrEmpty(row["state"])
	}
	if states["short-budget"] != "held" || states["patient-budget"] != "completed" {
		t.Fatalf("expired accounting falsely settled: %v", states)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// The same resource policy controls real HTTP heartbeat delivery during setup.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host.Handler().ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), "user", owner)))
	}))
	defer server.Close()
	streamCtx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	request, err := http.NewRequestWithContext(streamCtx, http.MethodPost, server.URL+"/v1/chat/completions", strings.NewReader(`{"model":"reconciliation-model","messages":[{"role":"user","content":"stream"}],"stream":true,"max_tokens":8}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	line, err := reader.ReadString('\n')
	if err != nil || line != ": keep-alive\n" {
		t.Fatalf("model heartbeat not delivered before upstream response: %q %v", line, err)
	}
	releaseStream <- struct{}{}
	raw, err := io.ReadAll(reader)
	if err != nil || !strings.Contains(string(raw), "data: [DONE]") {
		t.Fatalf("stream completion after heartbeat: %v %s", err, raw)
	}
}
