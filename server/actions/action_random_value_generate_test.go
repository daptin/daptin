package actions

import (
	"encoding/base64"
	"errors"
	"testing"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/resource"
)

func TestRandomValueGeneratePasswordUsesSecureGenerator(t *testing.T) {
	performer, err := NewRandomValueGeneratePerformer()
	if err != nil {
		t.Fatal(err)
	}

	seen := make(map[string]bool)
	for range 2 {
		responder, responses, errs := performer.DoAction(actionresponse.Outcome{}, map[string]interface{}{"type": "password"}, nil)
		if len(errs) != 0 || len(responses) != 0 || responder == nil {
			t.Fatal("expected only an internal password outcome")
		}
		result, ok := responder.Result().(api2go.Api2GoModel)
		if !ok || result.GetName() != "password" {
			t.Fatal("expected a password model")
		}
		password, ok := result.GetAttributes()["value"].(string)
		if !ok {
			t.Fatal("expected a password string")
		}
		decoded, err := base64.RawURLEncoding.DecodeString(password)
		if err != nil || len(decoded) != 32 || seen[password] {
			t.Fatal("expected a fresh, URL-safe password encoding 32 random bytes")
		}
		seen[password] = true
	}
}

func TestRandomValueGeneratePasswordFailureReturnsNoValue(t *testing.T) {
	generationErr := errors.New("random source unavailable")
	performer := &randomValueGeneratePerformer{
		generatePassword: func() (string, error) { return "", generationErr },
	}
	responder, responses, errs := performer.DoAction(actionresponse.Outcome{}, map[string]interface{}{"type": "password"}, nil)
	if responder != nil || len(responses) != 0 || len(errs) != 1 || !errors.Is(errs[0], generationErr) {
		t.Fatal("expected generation failure without a password outcome")
	}
}

func TestRandomValueGenerateNonPasswordUsesColumnGenerator(t *testing.T) {
	original := resource.ColumnManager
	t.Cleanup(func() { resource.ColumnManager = original })
	resource.InitialiseColumnManager()
	performer := &randomValueGeneratePerformer{
		generatePassword: func() (string, error) {
			t.Fatal("ordinary values must use the column generator")
			return "", nil
		},
	}
	responder, _, errs := performer.DoAction(actionresponse.Outcome{}, map[string]interface{}{"type": "json"}, nil)
	if len(errs) != 0 || responder == nil {
		t.Fatal("expected a JSON outcome")
	}
	result := responder.Result().(api2go.Api2GoModel)
	if result.GetName() != "json" || result.GetAttributes()["value"] != "{}" {
		t.Fatal("expected the JSON column generator's value")
	}
}
