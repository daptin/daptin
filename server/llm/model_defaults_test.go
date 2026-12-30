package llm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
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

func TestModelOutputDefaultsReloadIndependently(t *testing.T) {
	database, cruds, embedded, reference := newCatalogTestResources(t)
	owner := &auth.SessionUser{UserId: 1, UserReferenceId: reference, Groups: auth.GroupPermissionList{{GroupReferenceId: cruds["world"].AdministratorGroupId}}}
	rows := catalogVersionFixtures(t, database, cruds, owner)
	var budget atomic.Int64
	reservations := make(chan map[string]interface{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid body", 400)
			return
		}
		budget.Store(int64(body["max_completion_tokens"].(float64)))
		tx, err := database.Beginx()
		if err != nil {
			t.Error(err)
			http.Error(w, "reservation query", 500)
			return
		}
		held, _, err := cruds["api_usage"].GetRowsByWhereClauseWithTransaction("api_usage", nil, tx, goqu.Ex{"state": "held"})
		_ = tx.Rollback()
		if err != nil || len(held) != 1 {
			t.Errorf("active reservations=%d: %v", len(held), err)
			http.Error(w, "missing reservation", 500)
			return
		}
		reservations <- held[0]

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"model-defaults","object":"chat.completion","model":"upstream-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
	}))
	defer upstream.Close()
	tx, err := database.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	updateLLMAuthorizationResource(t, cruds, owner, tx, "llm_provider", rows["llm_provider"], map[string]interface{}{"base_url": upstream.URL + "/v1", "allow_insecure": true, "allow_private_network": true})
	updateLLMAuthorizationResource(t, cruds, owner, tx, "llm_model", rows["llm_model"], map[string]interface{}{"default_parameters": `{"chat":{"max_completion_tokens":77}}`})
	other := createLLMAuthorizationResource(t, cruds, owner, tx, "llm_model", map[string]interface{}{"name": "other-model", "operations": `["chat"]`, "default_parameters": `{"chat":{"max_completion_tokens":31}}`, "enable": true})
	createLLMAuthorizationResource(t, cruds, owner, tx, "llm_deployment", map[string]interface{}{"name": "other-route", "llm_model_id": daptinid.InterfaceToDIR(other["reference_id"]).String(), "llm_provider_id": daptinid.InterfaceToDIR(rows["llm_provider"]["reference_id"]).String(), "operations": `["chat"]`, "upstream_model": "upstream-model", "weight": 1, "enable": true})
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
	check := func(model, extra string, want int64) {
		t.Helper()
		request, err := openai.DecodeChatRequest(contract.ID(fmt.Sprint(time.Now().UnixNano())), []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}]%s}`, model, extra)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := host.Invoke(context.Background(), owner, request); err != nil {
			t.Fatal(err)
		}
		if budget.Load() != want {
			t.Fatalf("%s %s output budget=%d, want %d", model, extra, budget.Load(), want)
		}
		held := <-reservations
		if resource.StringOrEmpty(held["request_id"]) != string(request.ID) || daptinid.InterfaceToDIR(held["user_account_id"]) != reference {
			t.Fatalf("reservation identity/owner: %#v", held)
		}
		var measures map[string]int64
		if err := json.Unmarshal([]byte(resource.StringOrEmpty(held["reserved_measures"])), &measures); err != nil {
			t.Fatal(err)
		}
		if measures["output_tokens"] != want {
			t.Fatalf("reserved output=%d, want %d", measures["output_tokens"], want)
		}

	}
	check("reconciliation-model", "", 77)
	check("other-model", "", 31)
	check("reconciliation-model", `,"max_tokens":12`, 12)
	check("other-model", `,"max_completion_tokens":13`, 13)
	tx, err = database.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	updateLLMAuthorizationResource(t, cruds, owner, tx, "llm_model", rows["llm_model"], map[string]interface{}{"default_parameters": `{"chat":{"max_completion_tokens":88}}`})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := host.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	check("reconciliation-model", "", 88)
	check("other-model", "", 31)
	tx, err = database.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	updateLLMAuthorizationResource(t, cruds, owner, tx, "llm_model", rows["llm_model"], map[string]interface{}{"default_parameters": "{}"})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := host.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	check("reconciliation-model", "", 4096)
	check("other-model", "", 31)
}
