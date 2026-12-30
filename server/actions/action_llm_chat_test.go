package actions

import (
	"database/sql"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/llmgateway/contract"
	"github.com/jmoiron/sqlx"
	_ "github.com/mattn/go-sqlite3"
)

func TestLLMChatActionRejectsUnsupportedActionShapesBeforeInvocation(t *testing.T) {
	performer := &llmChatActionPerformer{}
	for _, test := range []struct {
		name  string
		input map[string]interface{}
		want  string
	}{
		{name: "stream", input: map[string]interface{}{"model": "model", "stream": true}, want: "does not support streaming"},
		{name: "multiple choices", input: map[string]interface{}{
			"model": "model", "n": 2.0, "messages": []interface{}{map[string]interface{}{"role": "user", "content": "hello"}},
		}, want: "exactly one choice"},
		{name: "arbitrary parameters", input: map[string]interface{}{"model": "model", "extra_params": map[string]interface{}{}}, want: "extra_params is not supported"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, _, failures := performer.DoAction(actionresponse.Outcome{}, test.input, nil)
			if len(failures) != 1 || !strings.Contains(failures[0].Error(), test.want) {
				t.Fatalf("failures = %v, want %q", failures, test.want)
			}
		})
	}
}

func TestLLMActionRejectsSpentTransactionBeforeInvocation(t *testing.T) {
	database, err := sqlx.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	for _, commit := range []bool{true, false} {
		transaction, err := database.Beginx()
		if err != nil {
			t.Fatal(err)
		}
		if commit {
			err = transaction.Commit()
		} else {
			err = transaction.Rollback()
		}
		if err != nil {
			t.Fatal(err)
		}
		// A nil gateway is intentional: a spent transaction must fail before
		// any gateway invocation.
		_, err = invokeLLMAction(nil, nil, map[string]interface{}{"sessionUser": &auth.SessionUser{}, "httpRequest": httptest.NewRequest("POST", "/action/world/test", nil)}, transaction, contract.Request{})
		if !errors.Is(err, sql.ErrTxDone) {
			t.Fatalf("spent transaction commit=%v: %v", commit, err)
		}
	}
}
