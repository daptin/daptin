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
	"github.com/daptin/llmgateway/contract"
	"github.com/daptin/llmgateway/protocol/openai"
)

func TestModelGuardrailsDefaultsAndNullFields(t *testing.T) {
	registry, err := newGuardrailRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := modelGuardrails("model", `null`, registry); err == nil {
		t.Fatal("null guardrails treated as an array")
	}
	for _, field := range []string{"phase", "fail_mode", "timeout_ms", "enable", "audit_only", "priority", "config"} {
		config := `,"config":{"mode":"allow","patterns":["A"]}`
		if field == "config" {
			config = ""
		}
		raw := fmt.Sprintf(`[{"name":"null-field","kind":"phrase"%s,"%s":null}]`, config, field)
		if _, err := modelGuardrails("model", raw, registry); err == nil {
			t.Fatalf("null %s treated as omitted", field)
		}
	}
	policies, err := modelGuardrails("model", `[{"name":"first","kind":"phrase","config":{"mode":"allow","patterns":["A"]}}]`, registry)
	if err != nil || len(policies) != 1 || !policies[0].Enabled || policies[0].FailMode != "closed" || policies[0].Phase != "input" || policies[0].Timeout != time.Second {
		t.Fatalf("policy defaults: %#v %v", policies, err)
	}
	other, err := modelGuardrails("other", `[{"name":"first","kind":"phrase","config":{"mode":"allow","patterns":["A"]}}]`, registry)
	if err != nil || other[0].ID == policies[0].ID {
		t.Fatal("policy identity escaped model scope")
	}
}

func TestModelGuardrailsCatalogAndInvocation(t *testing.T) {
	database, cruds, embedded, reference := newCatalogTestResources(t)
	owner := &auth.SessionUser{UserId: 1, UserReferenceId: reference, Groups: auth.GroupPermissionList{{GroupReferenceId: cruds["world"].AdministratorGroupId}}}
	rows := catalogVersionFixtures(t, database, cruds, owner)
	patch := func(table string, changes map[string]interface{}) {
		t.Helper()
		tx, err := database.Beginx()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		rows[table] = updateLLMAuthorizationResource(t, cruds, owner, tx, table, rows[table], changes)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"guard-response","object":"chat.completion","model":"upstream-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
	}))
	defer upstream.Close()
	patch("llm_provider", map[string]interface{}{"base_url": upstream.URL + "/v1", "allow_insecure": true, "allow_private_network": true})
	policy := `[{"name":"a","kind":"phrase","config":{"mode":"allow","patterns":["A"],"case_sensitive":true}},{"name":"bc","kind":"phrase","config":{"mode":"allow","patterns":["B","C"],"case_sensitive":true}}]`
	patch("llm_model", map[string]interface{}{"guardrails": policy})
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
	revision := host.Status().Revision
	for _, raw := range []string{
		`[{"name":"","kind":"phrase","config":{"mode":"allow","patterns":["A"]}}]`,
		`[{"name":"a","kind":"unknown","enable":false}]`,
		`[{"name":"disabled-composite","kind":"composite","enable":false,"config":{"any":[{"kind":"regex","config":{"mode":"allow","patterns":["["]}}]}}]`,
		`[{"name":"a","kind":"http","config":{"endpoint":"https://127.0.0.1/policy"}}]`,
		`[{"name":"a","kind":"http","config":{"endpoint":"https://example.test/policy?key=secret"}}]`,
		`[{"name":"a","kind":"http","config":{"endpoint":"https://user:secret@example.test/policy"}}]`,
		`[{"name":"a","kind":"phrase","phase":"","config":{"mode":"allow","patterns":["A"]}}]`,
		`[{"name":"a","kind":"phrase","fail_mode":"","config":{"mode":"allow","patterns":["A"]}}]`,
		`[{"name":"a","kind":"phrase","timeout_ms":0,"config":{"mode":"allow","patterns":["A"]}}]`,
		`{}`,
		`[null]`,
		`[{"name":"a","kind":"unknown"}]`,
		`[{"name":"a","kind":"phrase","config":{"mode":"allow","patterns":[]}}]`,
		`[{"name":"a","kind":"regex","enable":false,"config":{"mode":"allow","patterns":["["]}}]`,
		`[{"name":"a","kind":"bounds","phase":"output","config":{"max_input_tokens":1}}]`,
		`[{"name":"a","kind":"phrase","timeout_ms":-1}]`,
		`[{"name":"a","kind":"phrase","timeout_ms":9223372036854775807}]`,
		`[{"name":"a","kind":"phrase","fail_mode":"maybe"}]`,
		`[{"name":"a","kind":"phrase","phase":"maybe"}]`,
		`[{"name":"a","kind":"phrase","extra":true}]`,
		`[{"name":"a","kind":"phrase","config":{"mode":"allow","patterns":["A"]}},{"name":"a","kind":"phrase","config":{"mode":"allow","patterns":["B"]}}]`,
		`[{"name":"a","kind":"http","config":{"endpoint":"http://localhost/check"}}]`,
		`[{"name":"a","kind":"phrase","config":{"mode":"allow","patterns":["A"],"expression":{}}}]`,
	} {
		t.Run(raw, func(t *testing.T) {
			patch("llm_model", map[string]interface{}{"guardrails": raw})
			if err := host.Reload(context.Background()); err == nil {
				t.Fatal("accepted invalid policy")
			}
			if host.Status().Revision != revision {
				t.Fatal("invalid policy replaced active snapshot")
			}
		})
	}
	patch("llm_model", map[string]interface{}{"guardrails": policy})
	if err := host.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	request := func(text string) contract.Request {
		t.Helper()
		r, err := openai.DecodeChatRequest(contract.ID(fmt.Sprint(time.Now().UnixNano())), []byte(fmt.Sprintf(`{"model":"reconciliation-model","messages":[{"role":"user","content":%q}],"max_tokens":20}`, text)))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for _, text := range []string{"A", "B C", "a B", ""} {
		if _, err := host.Invoke(context.Background(), owner, request(text)); err == nil {
			t.Fatalf("accepted %q", text)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("denied invocation reached upstream")
	}
	if _, err := host.Invoke(context.Background(), owner, request("A C")); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("valid input did not reach upstream")
	}
	// HTTP and the batch processor's handler share enforcement with Invoke.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"reconciliation-model","messages":[{"role":"user","content":"missing"}],"stream":true}`)).WithContext(context.WithValue(context.Background(), "user", owner))
	rec := httptest.NewRecorder()
	host.Handler().ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "request rejected by guardrail") || calls.Load() != 1 {
		t.Fatalf("stream input denial: %d %s calls=%d", rec.Code, rec.Body.String(), calls.Load())
	}
	revision = host.Status().Revision
	patch("llm_model", map[string]interface{}{"guardrails": `[{"name":"broken","kind":"regex","config":{"mode":"deny","patterns":["["]}}]`})
	if err := host.Reload(context.Background()); err == nil {
		t.Fatal("invalid candidate accepted")
	}
	if host.Status().Revision != revision {
		t.Fatal("invalid policy replaced active snapshot")
	}
	if _, err := host.Invoke(context.Background(), owner, request("A")); err == nil {
		t.Fatal("rejected candidate erased old policy")
	}
	patch("llm_model", map[string]interface{}{"guardrails": "[]"})
	if err := host.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Invoke(context.Background(), owner, request("now permitted")); err != nil {
		t.Fatal(err)
	}

	// The remaining checker kinds and output behavior use the same candidate
	// activation path; denied input must never create a provider side effect.
	for _, tc := range []struct {
		name, policy, text string
		allowed            bool
		providerCalls      int64
	}{
		{"mixed disjunction positive", `[{"name":"mixed","kind":"composite","config":{"any":[{"kind":"phrase","config":{"mode":"allow","patterns":["A"],"case_sensitive":true}},{"kind":"phrase","config":{"mode":"deny","patterns":["X"],"case_sensitive":true}}]}}]`, "A X", true, 1},
		{"mixed disjunction negative", `[{"name":"mixed","kind":"composite","config":{"any":[{"kind":"phrase","config":{"mode":"allow","patterns":["A"],"case_sensitive":true}},{"kind":"phrase","config":{"mode":"deny","patterns":["X"],"case_sensitive":true}}]}}]`, "neither", true, 1},
		{"mixed disjunction denial", `[{"name":"mixed","kind":"composite","config":{"any":[{"kind":"phrase","config":{"mode":"allow","patterns":["A"],"case_sensitive":true}},{"kind":"phrase","config":{"mode":"deny","patterns":["X"],"case_sensitive":true}}]}}]`, "X", false, 0},
		{"required any", `[{"name":"any","kind":"phrase","config":{"mode":"allow","patterns":["A","B"],"case_sensitive":true}}]`, "A", true, 1},
		{"required all", `[{"name":"a","kind":"phrase","config":{"mode":"allow","patterns":["A"],"case_sensitive":true}},{"name":"b","kind":"phrase","config":{"mode":"allow","patterns":["B"],"case_sensitive":true}}]`, "A", false, 0},
		{"substring and default case", `[{"name":"substring","kind":"phrase","config":{"mode":"allow","patterns":["ALPHA"]}}]`, "alphabet", true, 1},
		{"output budget boundary", `[{"name":"bounds","kind":"bounds","config":{"max_output_tokens":20}}]`, "hello", true, 1},
		{"both phases", `[{"name":"both","kind":"phrase","phase":"both","config":{"mode":"allow","patterns":["hello"]}}]`, "hello", false, 1},
		{"regex allow", `[{"name":"regex","kind":"regex","config":{"mode":"allow","patterns":["^allowed"]}}]`, "allowed input", true, 1},
		{"regex deny", `[{"name":"regex","kind":"regex","config":{"mode":"deny","patterns":["blocked"]}}]`, "blocked input", false, 0},
		{"forbidden phrase", `[{"name":"deny","kind":"phrase","config":{"mode":"deny","patterns":["BLOCKED"]}}]`, "blocked input", false, 0},
		{"input bounds", `[{"name":"bounds","kind":"bounds","config":{"max_input_tokens":1}}]`, strings.Repeat("long input ", 100), false, 0},
		{"output budget bounds", `[{"name":"bounds","kind":"bounds","config":{"max_output_tokens":10}}]`, "hello", false, 0},
		{"output denial", `[{"name":"output","kind":"phrase","phase":"output","config":{"mode":"deny","patterns":["ok"]}}]`, "hello", false, 1},
		{"audit denial", `[{"name":"audit","kind":"phrase","audit_only":true,"config":{"mode":"deny","patterns":["hello"]}}]`, "hello", true, 1},
		{"disabled rule", `[{"name":"disabled","kind":"phrase","enable":false,"config":{"mode":"deny","patterns":["hello"]}}]`, "hello", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			patch("llm_model", map[string]interface{}{"guardrails": tc.policy})
			if err := host.Reload(context.Background()); err != nil {
				t.Fatal(err)
			}
			before := calls.Load()
			response, err := host.Invoke(context.Background(), owner, request(tc.text))
			if (err == nil) != tc.allowed || calls.Load()-before != tc.providerCalls {
				t.Fatalf("response=%#v err=%v provider delta=%d", response, err, calls.Load()-before)
			}
			if !tc.allowed && response.Chat != nil {
				t.Fatal("denied output escaped gateway")
			}
		})
	}
	var redirected atomic.Int64
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected.Add(1); fmt.Fprint(w, `{"allowed":true}`) }))
	defer redirectTarget.Close()
	var checks atomic.Int64
	var decision atomic.Value
	decision.Store("allow")
	policyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checks.Add(1)
		switch decision.Load().(string) {
		case "allow":
			fmt.Fprint(w, `{"allowed":true}`)
		case "deny":
			fmt.Fprint(w, `{"allowed":false}`)
		case "redirect":
			http.Redirect(w, r, redirectTarget.URL, http.StatusTemporaryRedirect)
		case "malformed":
			fmt.Fprint(w, `not-json`)
		case "oversize":
			fmt.Fprint(w, strings.Repeat("x", 65537))
		case "non-2xx":
			w.WriteHeader(503)
		case "slow":
			select {
			case <-r.Context().Done():
			case <-time.After(200 * time.Millisecond):
			}
			fmt.Fprint(w, `{"allowed":true}`)
		}
	}))
	defer policyServer.Close()
	for _, mode := range []string{"allow", "deny", "malformed", "oversize", "non-2xx", "slow", "redirect"} {
		for _, failMode := range []string{"closed", "open"} {
			decision.Store(mode)
			raw := fmt.Sprintf(`[{"name":"external","kind":"http","timeout_ms":20,"fail_mode":%q,"config":{"endpoint":%q,"allow_insecure":true,"allow_private_network":true}}]`, failMode, policyServer.URL)
			patch("llm_model", map[string]interface{}{"guardrails": raw})
			beforeChecks := checks.Load()
			if err := host.Reload(context.Background()); err != nil {
				t.Fatal(err)
			}
			if checks.Load() != beforeChecks {
				t.Fatal("activation contacted policy service")
			}
			before := calls.Load()
			_, err := host.Invoke(context.Background(), owner, request("external policy input"))
			allowed := mode == "allow" || (failMode == "open" && mode != "deny")
			delta := int64(0)
			if allowed {
				delta = 1
			}
			if (err == nil) != allowed || calls.Load()-before != delta {
				t.Fatalf("HTTP policy %s/%s: err=%v delta=%d", mode, failMode, err, calls.Load()-before)
			}
		}
	}
	if redirected.Load() != 0 {
		t.Fatal("HTTP guardrail followed a redirect")
	}
	decision.Store("malformed")
	patch("llm_model", map[string]interface{}{"guardrails": fmt.Sprintf(`[{"name":"audit-http","kind":"http","audit_only":true,"config":{"endpoint":%q,"allow_insecure":true,"allow_private_network":true}}]`, policyServer.URL)})
	if err := host.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	beforeAudit := calls.Load()
	if _, err := host.Invoke(context.Background(), owner, request("HTTP audit error")); err != nil || calls.Load() != beforeAudit+1 {
		t.Fatalf("HTTP audit-only evaluation error: %v", err)
	}
	patch("llm_model", map[string]interface{}{"guardrails": `[{"name":"output","kind":"phrase","phase":"output","config":{"mode":"deny","patterns":["ok"]}}]`})
	if err := host.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := calls.Load()
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"reconciliation-model","messages":[{"role":"user","content":"hello"}],"stream":true}`)).WithContext(context.WithValue(context.Background(), "user", owner))
	rec = httptest.NewRecorder()
	host.Handler().ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "streaming is incompatible") || calls.Load() != before {
		t.Fatalf("output streaming denial: %s", rec.Body.String())
	}
	patch("llm_model", map[string]interface{}{"guardrails": "[]"})
	if err := host.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Updates need no new fingerprint authority, and policy IDs stay internal.
	source := newTestCatalog(t, cruds)
	doc, err := source.Load(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Guardrails) != 0 || len(doc.Models[0].GuardrailIDs) != 0 {
		t.Fatal("removed policy remains in catalog")
	}
}
