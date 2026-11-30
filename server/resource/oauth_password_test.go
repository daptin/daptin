package resource

import (
	"encoding/base64"
	"errors"
	"testing"

	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
)

func oauthAccountCreationOutcome(t *testing.T) (actionresponse.Action, actionresponse.Outcome) {
	t.Helper()
	for _, action := range SystemActions {
		if action.OnType == "oauth_token" && action.Name == "oauth.login.response" {
			for _, outcome := range action.OutFields {
				if outcome.Type == USER_ACCOUNT_TABLE_NAME && outcome.Method == "POST" {
					return action, outcome
				}
			}
		}
	}
	t.Fatal("OAuth account creation outcome missing")
	return actionresponse.Action{}, actionresponse.Outcome{}
}

func TestOAuthAccountPasswordIsIndependentOfProfile(t *testing.T) {
	action, outcome := oauthAccountCreationOutcome(t)
	if !outcome.SkipInResponse || outcome.LogToConsole {
		t.Fatal("account creation must not expose credentials")
	}
	seen := make(map[string]bool)
	for _, profile := range []map[string]interface{}{
		{"id": "109876543210987654321", "email": "oauth@test.local"},
		{"sub": "public-subject", "email": "oauth@test.local"},
		{"id": float64(12345), "email": "oauth@test.local"},
		{"emailAddress": "oauth@test.local"},
	} {
		for i := 0; i < 2; i++ {
			context := map[string]interface{}{"profile": profile, "user": []map[string]interface{}{}}
			create, err := shouldExecuteActionOutcome(action, outcome, context)
			if err != nil || !create {
				t.Fatalf("new account must execute creation: %v", err)
			}
			model, _, err := BuildOutcome(context, outcome, &auth.SessionUser{})
			if err != nil {
				t.Fatalf("build account creation: %v", err)
			}
			password, ok := model.GetAttributes()["password"].(string)
			if !ok {
				t.Fatal("password must be a string, including for numeric provider IDs")
			}
			decoded, err := base64.RawURLEncoding.DecodeString(password)
			if err != nil || len(decoded) != 32 || seen[password] {
				t.Fatal("password must be a fresh 32-byte random secret")
			}
			seen[password] = true
			for _, value := range profile {
				if password == value {
					t.Fatal("profile identifier used as password")
				}
			}
		}
	}
	create, err := shouldExecuteActionOutcome(action, outcome, map[string]interface{}{
		"user": []map[string]interface{}{{"reference_id": "existing-account"}},
	})
	if err != nil || create {
		t.Fatalf("existing account must not execute creation: %v", err)
	}
}

func TestOAuthAccountRandomPasswordFailureStopsCreation(t *testing.T) {
	_, outcome := oauthAccountCreationOutcome(t)
	original := CryptoFuncMap["OAuthRandomToken"]
	CryptoFuncMap["OAuthRandomToken"] = func() (string, error) {
		return "", errors.New("random source unavailable")
	}
	t.Cleanup(func() { CryptoFuncMap["OAuthRandomToken"] = original })
	model, _, err := BuildOutcome(map[string]interface{}{
		"profile": map[string]interface{}{"email": "oauth@test.local"},
	}, outcome, &auth.SessionUser{})
	if err == nil || model != nil {
		t.Fatal("random generation failure must stop creation, without an empty or fallback password")
	}
}
