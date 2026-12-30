package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/llmgateway/catalog"
	"github.com/daptin/llmgateway/contract"
	"github.com/daptin/llmgateway/protocol/openai"
)

func TestResourceInvocationAndCircuitPolicyUnits(t *testing.T) {
	policy, err := modelInvocationPolicy(`{"max_attempts":2,"base_retry_delay_ms":3,"max_retry_delay_ms":9,"request_timeout_ms":50,"first_event_timeout_ms":11,"stream_idle_timeout_ms":13,"stream_keepalive_ms":19,"finalization_timeout_ms":23,"cache_ttl_ms":100,"cache_timeout_ms":7,"cache_fill_wait_ms":17,"max_cache_entry_bytes":1234}`)
	if err != nil {
		t.Fatal(err)
	}
	want := catalog.InvocationPolicy{MaxAttempts: 2, BaseRetryDelay: 3 * time.Millisecond, MaxRetryDelay: 9 * time.Millisecond, RequestTimeout: 50 * time.Millisecond, FirstEventTimeout: 11 * time.Millisecond, StreamIdleTimeout: 13 * time.Millisecond, StreamKeepalive: 19 * time.Millisecond, FinalizationTimeout: 23 * time.Millisecond, CacheTTL: 100 * time.Millisecond, CacheTimeout: 7 * time.Millisecond, CacheFillWait: 17 * time.Millisecond, MaxCacheEntryBytes: 1234}
	if policy != want {
		t.Fatalf("policy units: %+v", policy)
	}
	circuit, err := deploymentCircuit(`{"failures":2,"window_ms":9000,"cooldown_ms":2000}`)
	if err != nil || circuit != (catalog.CircuitPolicy{Failures: 2, Window: 9 * time.Second, Cooldown: 2 * time.Second}) {
		t.Fatalf("circuit units: %+v %v", circuit, err)
	}
	if p, err := modelInvocationPolicy(`{}`); err != nil || p != (catalog.InvocationPolicy{}) {
		t.Fatalf("omitted policy: %+v %v", p, err)
	}
	for _, raw := range []string{`null`, `[]`, `{"max_attempts":null}`, `{"stream_keepalive_ms":null}`, `{"finalization_timeout_ms":null}`, `{"stream_keepalive_ms":9223372036854775807}`, `{"finalization_timeout_ms":9223372036854775807}`, `{"request_timeout_ms":null}`, `{"request_timeout_ms":9223372036854775807}`, `{"request_timeout_ms":-9223372036854775808}`, `{"cache_timeout_ms":1.5}`, `{"extra":1}`} {
		if _, err := modelInvocationPolicy(raw); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	for _, raw := range []string{`null`, `{"window_ms":null}`, `{"cooldown_ms":9223372036854775807}`, `{"extra":1}`} {
		if _, err := deploymentCircuit(raw); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}

func TestResourceScopedInvocationPoliciesComposeWithRoutingAndReload(t *testing.T) {
	database, cruds, embedded, reference := newCatalogTestResources(t)
	owner := &auth.SessionUser{UserId: 1, UserReferenceId: reference, Groups: auth.GroupPermissionList{{GroupReferenceId: cruds["world"].AdministratorGroupId}}}
	rows := catalogVersionFixtures(t, database, cruds, owner)
	var primary, secondary atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if body["model"] == "primary" {
			primary.Add(1)
			http.Error(w, "retryable", 503)
			return
		}
		secondary.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"policy","object":"chat.completion","model":"secondary","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
	}))
	defer upstream.Close()
	tx, err := database.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	updateLLMAuthorizationResource(t, cruds, owner, tx, "llm_provider", rows["llm_provider"], map[string]interface{}{"base_url": upstream.URL + "/v1", "allow_insecure": true, "allow_private_network": true})
	updateLLMAuthorizationResource(t, cruds, owner, tx, "llm_model", rows["llm_model"], map[string]interface{}{"invocation_policy": `{"max_attempts":1,"base_retry_delay_ms":1,"max_retry_delay_ms":1}`})
	updateLLMAuthorizationResource(t, cruds, owner, tx, "llm_deployment", rows["llm_deployment"], map[string]interface{}{"upstream_model": "primary", "circuit": `{"failures":1,"window_ms":1000,"cooldown_ms":1000}`})
	other := createLLMAuthorizationResource(t, cruds, owner, tx, "llm_model", map[string]interface{}{"name": "patient", "operations": `["chat"]`, "invocation_policy": `{"max_attempts":2,"base_retry_delay_ms":1,"max_retry_delay_ms":1}`, "capabilities": `{"exact_cache":true}`})
	provider := daptinid.InterfaceToDIR(rows["llm_provider"]["reference_id"]).String()
	model := daptinid.InterfaceToDIR(other["reference_id"]).String()
	for i, upstream := range []string{"primary", "secondary"} {
		createLLMAuthorizationResource(t, cruds, owner, tx, "llm_deployment", map[string]interface{}{"name": fmt.Sprint("patient-", i), "llm_model_id": model, "llm_provider_id": provider, "upstream_model": upstream, "operations": `["chat"]`, "priority": i, "circuit": `{"failures":3,"window_ms":2000,"cooldown_ms":1000}`})
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	host, err := NewGateway(context.Background(), cruds, newCatalogClusterClient(t, embedded))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := host.Drain(ctx); err != nil {
			t.Error(err)
		}
	}()
	invoke := func(model string) (contract.Response, error) {
		request, err := openai.DecodeChatRequest(contract.ID(fmt.Sprint(time.Now().UnixNano())), []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}],"temperature":0,"max_tokens":8}`, model)))
		if err != nil {
			t.Fatal(err)
		}
		return host.Invoke(context.Background(), owner, request)
	}
	if _, err := invoke("reconciliation-model"); err == nil || primary.Load() != 1 || secondary.Load() != 0 {
		t.Fatalf("single attempt: %v", err)
	}
	if _, err := invoke("reconciliation-model"); err == nil || primary.Load() != 1 {
		t.Fatalf("deployment circuit ignored: %v", err)
	}
	for i := 0; i < 2; i++ {
		if _, err := invoke("patient"); err != nil {
			t.Fatal(err)
		}
	}
	if primary.Load() != 2 || secondary.Load() != 1 {
		t.Fatalf("independent retry/cache policy: primary=%d secondary=%d", primary.Load(), secondary.Load())
	}
	patch := func(table string, row map[string]interface{}, fields map[string]interface{}) {
		t.Helper()
		tx, err := database.Beginx()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		updateLLMAuthorizationResource(t, cruds, owner, tx, table, row, fields)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	revision := host.Status().Revision
	for _, bad := range []string{`{"stream_keepalive_ms":-1}`, `{"finalization_timeout_ms":-1}`, `{"max_attempts":13}`, `{"cache_timeout_ms":-1}`, `{"request_timeout_ms":9223372036854775807}`} {
		patch("llm_model", other, map[string]interface{}{"invocation_policy": bad})
		if err := host.Reload(context.Background()); err == nil || host.Status().Revision != revision {
			t.Fatalf("invalid model policy accepted: %s %v", bad, err)
		}
	}
	patch("llm_model", other, map[string]interface{}{"invocation_policy": `{"max_attempts":2,"base_retry_delay_ms":1,"max_retry_delay_ms":1,"max_cache_entry_bytes":1}`})
	patch("llm_deployment", rows["llm_deployment"], map[string]interface{}{"circuit": `{"window_ms":500,"cooldown_ms":1000}`})
	if err := host.Reload(context.Background()); err == nil || host.Status().Revision != revision {
		t.Fatal("invalid deployment circuit replaced snapshot")
	}
	patch("llm_deployment", rows["llm_deployment"], map[string]interface{}{"circuit": `{}`})
	if err := host.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := invoke("patient"); err != nil {
			t.Fatal(err)
		}
	}
	if primary.Load() != 4 || secondary.Load() != 3 {
		t.Fatalf("resource update did not apply cache bound: %d %d", primary.Load(), secondary.Load())
	}
	// The HTTP protocol adapter uses the same model policy and metering path.
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"patient","messages":[{"role":"user","content":"HTTP"}],"max_tokens":8}`)).WithContext(context.WithValue(context.Background(), "user", owner))
	response := httptest.NewRecorder()
	host.Handler().ServeHTTP(response, request)
	if response.Code != 200 {
		t.Fatalf("HTTP scoped policy: %d %s", response.Code, response.Body.String())
	}

	t.Run("authorization pool deadline prevents provider effects", func(t *testing.T) {
		database.SetMaxOpenConns(1)
		held, err := database.Beginx()
		if err != nil {
			t.Fatal(err)
		}
		defer held.Rollback()
		beforePrimary, beforeSecondary := primary.Load(), secondary.Load()
		request, err := openai.DecodeChatRequest("pool-deadline", []byte(`{"model":"patient","messages":[{"role":"user","content":"pool contention"}],"max_tokens":8}`))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		done := make(chan error, 1)
		go func() { _, err := host.Invoke(ctx, owner, request); done <- err }()
		select {
		case err := <-done:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("invocation returned %v", err)
			}
		case <-time.After(200 * time.Millisecond):
			_ = held.Rollback()
			<-done
			t.Fatal("invocation ignored authorization pool deadline")
		}
		if primary.Load() != beforePrimary || secondary.Load() != beforeSecondary {
			t.Fatal("timed out authorization reached provider")
		}
	})
}
