package llm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/resource"
	"github.com/daptin/llmgateway/contract"
	"github.com/daptin/llmgateway/protocol/openai"
	"github.com/doug-martin/goqu/v9"
)

func TestGuardrailOutputRejectionSettlesUsageAndQuota(t *testing.T) {
	database, cruds, embedded, reference := newCatalogTestResources(t)
	owner := &auth.SessionUser{UserId: 1, UserReferenceId: reference, Groups: auth.GroupPermissionList{{GroupReferenceId: cruds["world"].AdministratorGroupId}}}
	rows := catalogVersionFixtures(t, database, cruds, owner)
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"rejected-output","object":"chat.completion","model":"upstream-model","choices":[{"index":0,"message":{"role":"assistant","content":"blocked-provider-secret"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
	}))
	defer upstream.Close()
	tx, err := database.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	updateLLMAuthorizationResource(t, cruds, owner, tx, "llm_provider", rows["llm_provider"], map[string]interface{}{"base_url": upstream.URL + "/v1", "allow_insecure": true, "allow_private_network": true})
	updateLLMAuthorizationResource(t, cruds, owner, tx, "llm_model", rows["llm_model"], map[string]interface{}{"guardrails": `[{"name":"output","kind":"phrase","phase":"output","config":{"mode":"deny","patterns":["blocked-provider-secret"]}}]`})
	updateLLMAuthorizationResource(t, cruds, owner, tx, "llm_deployment", rows["llm_deployment"], map[string]interface{}{"pricing": `{"input_tokens":1000000,"output_tokens":2000000}`})
	plan := createLLMAuthorizationResource(t, cruds, owner, tx, "api_plan", map[string]interface{}{"name": "one-inference", "limits": `[{"metric":"requests","window":"month","maximum":1,"mode":"hard"}]`})
	createLLMAuthorizationResource(t, cruds, owner, tx, "api_member", map[string]interface{}{"api_plan_id": daptinid.InterfaceToDIR(plan["reference_id"]).String(), "status": "active"})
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
	invoke := func(id string) (contract.Response, error) {
		request, err := openai.DecodeChatRequest(contract.ID(id), []byte(`{"model":"reconciliation-model","messages":[{"role":"user","content":"hello"}],"max_tokens":8}`))
		if err != nil {
			t.Fatal(err)
		}
		return host.Invoke(context.Background(), owner, request)
	}
	response, err := invoke("output-rejection")
	if err == nil || response.Chat != nil || strings.Contains(err.Error(), "blocked-provider-secret") || calls.Load() != 1 {
		t.Fatalf("output rejection leaked or skipped inference: %#v %v calls=%d", response, err, calls.Load())
	}
	if _, err := invoke("after-output-rejection"); err == nil || calls.Load() != 1 {
		t.Fatalf("rejected output did not consume quota: %v calls=%d", err, calls.Load())
	}
	tx, err = database.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	usage, _, err := cruds["api_usage"].GetRowsByWhereClauseWithTransaction("api_usage", nil, tx, goqu.Ex{"request_id": "output-rejection"})
	if err != nil || len(usage) != 1 {
		t.Fatalf("usage: %#v %v", usage, err)
	}
	row := usage[0]
	if resource.StringOrEmpty(row["state"]) != "completed" || daptinid.InterfaceToDIR(row["user_account_id"]) != reference {
		t.Fatalf("rejected output owner/state: %#v", row)
	}
	var measures map[string]int64
	if err := json.Unmarshal([]byte(resource.StringOrEmpty(row["measures"])), &measures); err != nil {
		t.Fatal(err)
	}
	if measures["input_tokens"] != 3 || measures["output_tokens"] != 2 || measures["total_tokens"] != 5 || measures["cost_micros"] != 7 {
		t.Fatalf("rejected output consumption: %#v", measures)
	}
	var metadata map[string]interface{}
	if err := json.Unmarshal([]byte(resource.StringOrEmpty(row["metadata"])), &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata["status"] != "rejected" || strings.Contains(resource.StringOrEmpty(row["response_body"]), "blocked-provider-secret") {
		t.Fatalf("rejection retention/status: %#v", row)
	}
	quotas, _, err := cruds["api_quota"].GetRowsByWhereClauseWithTransaction("api_quota", nil, tx)
	if err != nil || len(quotas) != 1 {
		t.Fatalf("quota rows=%#v %v", quotas, err)
	}
	consumed, _ := resource.ResourceRowInt64(quotas[0]["consumed"])
	reserved, _ := resource.ResourceRowInt64(quotas[0]["reserved"])
	if consumed != 1 || reserved != 0 {
		t.Fatalf("quota consumed=%d reserved=%d", consumed, reserved)
	}
}

func TestGuardrailsSurviveFallbackAndCache(t *testing.T) {
	database, cruds, embedded, reference := newCatalogTestResources(t)
	owner := &auth.SessionUser{UserId: 1, UserReferenceId: reference, Groups: auth.GroupPermissionList{{GroupReferenceId: cruds["world"].AdministratorGroupId}}}
	rows := catalogVersionFixtures(t, database, cruds, owner)
	var primary, fallback, checks atomic.Int64
	var allow atomic.Bool
	allow.Store(true)
	policyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checks.Add(1)
		fmt.Fprintf(w, `{"allowed":%t}`, allow.Load())
	}))
	defer policyServer.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		if body["model"] == "upstream-model" {
			primary.Add(1)
			http.Error(w, "retryable failure", 503)
			return
		}
		fallback.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"fallback","object":"chat.completion","model":"fallback-model","choices":[{"index":0,"message":{"role":"assistant","content":"fallback answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
	}))
	defer upstream.Close()
	tx, err := database.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	updateLLMAuthorizationResource(t, cruds, owner, tx, "llm_provider", rows["llm_provider"], map[string]interface{}{"base_url": upstream.URL + "/v1", "allow_insecure": true, "allow_private_network": true})
	other := createLLMAuthorizationResource(t, cruds, owner, tx, "user_account", map[string]interface{}{"name": "cache-member", "email": "cache-member@example.test"})
	otherReference := daptinid.InterfaceToDIR(other["reference_id"])
	otherID, err := resource.GetReferenceIdToIdWithTransaction("user_account", otherReference, tx)
	if err != nil {
		t.Fatal(err)
	}
	alternate := createLLMAuthorizationResource(t, cruds, owner, tx, "llm_model", map[string]interface{}{"name": "fallback-public", "operations": `["chat"]`, "enable": true})
	createLLMAuthorizationResource(t, cruds, owner, tx, "llm_deployment", map[string]interface{}{"name": "fallback-route", "llm_model_id": daptinid.InterfaceToDIR(alternate["reference_id"]).String(), "llm_provider_id": daptinid.InterfaceToDIR(rows["llm_provider"]["reference_id"]).String(), "upstream_model": "fallback-model", "operations": `["chat"]`, "weight": 1, "enable": true})
	updateLLMAuthorizationResource(t, cruds, owner, tx, "llm_model", rows["llm_model"], map[string]interface{}{"capabilities": `{"exact_cache":true}`, "fallback_models": `["fallback-public"]`, "permission": int64(auth.GuestExecute), "guardrails": `[{"name":"required","kind":"phrase","config":{"mode":"allow","patterns":["allowed"]}}]`})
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
	invoke := func(user *auth.SessionUser, text string) (contract.Response, error) {
		request, err := openai.DecodeChatRequest(contract.ID(fmt.Sprint(time.Now().UnixNano())), []byte(fmt.Sprintf(`{"model":"reconciliation-model","messages":[{"role":"user","content":%q}],"max_tokens":16,"temperature":0}`, text)))
		if err != nil {
			t.Fatal(err)
		}
		return host.Invoke(context.Background(), user, request)
	}
	patch := func(changes map[string]interface{}) {
		t.Helper()
		tx, err := database.Beginx()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		updateLLMAuthorizationResource(t, cruds, owner, tx, "llm_model", rows["llm_model"], changes)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := host.Reload(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := invoke(owner, "missing phrase"); err == nil || primary.Load() != 0 || fallback.Load() != 0 {
		t.Fatal("fallback escaped input policy")
	}
	response, err := invoke(owner, "allowed cache")
	if err != nil || response.Model != "reconciliation-model" || primary.Load() != 1 || fallback.Load() != 1 {
		t.Fatalf("fallback request: %#v %v primary=%d fallback=%d", response, err, primary.Load(), fallback.Load())
	}
	if _, err := invoke(owner, "allowed cache"); err != nil || primary.Load() != 1 || fallback.Load() != 1 {
		t.Fatalf("expected guarded cache hit: %v", err)
	}
	member := &auth.SessionUser{UserId: otherID, UserReferenceId: otherReference}
	if _, err := invoke(member, "allowed cache"); err != nil || primary.Load() != 2 || fallback.Load() != 2 {
		t.Fatalf("cache was not account-isolated: %v", err)
	}
	patch(map[string]interface{}{"permission": 0})
	before := primary.Load() + fallback.Load()
	if _, err := invoke(member, "allowed cache"); err == nil || primary.Load()+fallback.Load() != before {
		t.Fatal("cached result bypassed permission revocation")
	}
	patch(map[string]interface{}{"guardrails": `[{"name":"changed","kind":"phrase","config":{"mode":"allow","patterns":["different"]}}]`})
	if _, err := invoke(owner, "allowed cache"); err == nil || primary.Load()+fallback.Load() != before {
		t.Fatal("cache/fallback bypassed changed input policy")
	}
	patch(map[string]interface{}{"guardrails": fmt.Sprintf(`[{"name":"external","kind":"http","config":{"endpoint":%q,"allow_insecure":true,"allow_private_network":true}}]`, policyServer.URL)})
	for i := 0; i < 2; i++ {
		if _, err := invoke(owner, "dynamic policy"); err != nil {
			t.Fatal(err)
		}
	}
	if primary.Load()+fallback.Load() != before+4 || checks.Load() != 2 {
		t.Fatal("HTTP policy incorrectly permitted cache eligibility")
	}
	allow.Store(false)
	before = primary.Load() + fallback.Load()
	if _, err := invoke(owner, "dynamic policy"); err == nil || primary.Load()+fallback.Load() != before || checks.Load() != 3 {
		t.Fatal("cached result bypassed changed HTTP decision")
	}
	patch(map[string]interface{}{"guardrails": `[{"name":"output","kind":"phrase","phase":"output","config":{"mode":"deny","patterns":["fallback answer"]}}]`})
	response, err = invoke(owner, "output policy")
	if err == nil || response.Chat != nil || fallback.Load() != 5 {
		t.Fatalf("fallback bypassed output policy: %#v %v fallback=%d", response, err, fallback.Load())
	}
}
