package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/resource"
	"github.com/daptin/llmgateway/contract"
	"github.com/daptin/llmgateway/protocol/openai"
)

func TestDecisionReusesCatalogMeteringAndRejectsUnboundedBudgets(t *testing.T) {
	database, cruds, embedded, reference := newCatalogTestResources(t)
	owner := &auth.SessionUser{UserId: 1, UserReferenceId: reference, Groups: auth.GroupPermissionList{{GroupReferenceId: cruds["world"].AdministratorGroupId}}}
	rows := catalogVersionFixtures(t, database, cruds, owner)
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/systemone" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		fmt.Fprint(w, `{"model":"jev-pinned","answers":{"review":{"type":"noul","noul":0.5}},"usage":{"input_tokens":20,"output_tokens":3}}`)
	}))
	defer upstream.Close()
	tx, err := database.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	updateLLMAuthorizationResource(t, cruds, owner, tx, "llm_provider", rows["llm_provider"], map[string]interface{}{"provider_type": "typesafe", "base_url": upstream.URL + "/v1", "allow_insecure": true, "allow_private_network": true})
	updateLLMAuthorizationResource(t, cruds, owner, tx, "llm_model", rows["llm_model"], map[string]interface{}{"operations": `["decision"]`})
	updateLLMAuthorizationResource(t, cruds, owner, tx, "llm_deployment", rows["llm_deployment"], map[string]interface{}{"operations": `["decision"]`, "pricing": `{"input_tokens":1000000,"output_tokens":0}`})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	host, err := NewGateway(context.Background(), cruds, newCatalogClusterClient(t, embedded))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := host.Drain(ctx); err != nil {
			t.Error(err)
		}
	}()
	request, err := openai.DecodeDecisionRequest("decision", []byte(`{"model":"reconciliation-model","state":"invoice","questions":{"review":{"type":"noul","instructions":"Review?"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	budget := resource.WithMeteringBudget(context.Background(), resource.MeteringBudget{Tokens: 1000})
	if _, err := host.Invoke(budget, owner, request); !errors.Is(err, ErrBudgetUnbounded) || calls.Load() != 0 {
		t.Fatalf("budget denial: %v calls=%d", err, calls.Load())
	}
	response, err := host.Invoke(context.Background(), owner, request)
	if err != nil || response.Decision == nil || response.Usage.CostMicros != 20 || calls.Load() != 1 {
		t.Fatalf("response=%+v error=%v calls=%d", response, err, calls.Load())
	}
	tx, err = database.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	usage, _, err := cruds["api_usage"].GetRowsByWhereClauseWithTransaction("api_usage", nil, tx)
	if err != nil || len(usage) != 1 {
		t.Fatalf("usage=%#v err=%v", usage, err)
	}
	if resource.StringOrEmpty(usage[0]["request_type"]) != "llm_"+string(contract.OperationDecision) || resource.StringOrEmpty(usage[0]["state"]) != "completed" {
		t.Fatalf("usage=%#v", usage[0])
	}
}
