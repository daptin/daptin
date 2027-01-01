package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/resource"
)

func TestWriteRejection(t *testing.T) {
	missing := fmt.Errorf("private row lookup: %w", sql.ErrNoRows)
	invalid := api2go.NewHTTPError(errors.New("private database detail"), "invalid", 422)
	invalid.Errors = []api2go.Error{{Title: "required value missing", Code: "required_value", Meta: map[string]interface{}{"field": "tea_product_id"}}}
	for _, tc := range []struct {
		tool string
		err  error
		want string
	}{
		{"daptin_create", fmt.Errorf("private: %w", invalid), "(422) required value missing: tea_product_id"},
		{"daptin_update", api2go.NewHTTPError(nil, "", 409), "(409)"},
		{"daptin_create", api2go.NewHTTPError(errors.New("private identity"), "", 403), "(403)"},
		{"daptin_delete", missing, "(404) Cannot find this object"},
		{"daptin_update", missing, ""},
		{"daptin_create", errors.New("http error (422)"), ""},
		{"daptin_update", api2go.NewHTTPError(nil, "timeout", 408), ""},
		{"daptin_delete", api2go.NewHTTPError(nil, "failed", 500), ""},
	} {
		got := writeRejection(tc.tool, tc.err)
		if tc.want == "" {
			if got != nil {
				t.Errorf("%s: uncertain error %v classified as %v", tc.tool, tc.err, got)
			}
		} else if got == nil || !strings.Contains(got.Error(), tc.want) || strings.Contains(got.Error(), "private") {
			t.Errorf("%s: got %v, want public rejection containing %q", tc.tool, got, tc.want)
		}
	}
}

func TestDiscoveryDoesNotRevealUnavailableResources(t *testing.T) {
	ctx := userContext(context.Background(), &auth.SessionUser{})
	// No world permission is available for the exposed resource.
	s := store{cruds: map[string]*resource.DbResource{"hidden": {}, "private": {}}}
	state := &runState{Config: Config{Toolset: Toolset{Resources: []string{"private", "missing"}}}}
	for _, entity := range []string{"missing", "hidden", "private"} {
		result, err := s.discover(ctx, state, entity, 1, nil)
		if err == nil || err.Error() != "resource is not exposed" || result != nil {
			t.Errorf("discover %s: got %v, %v", entity, result, err)
		}
	}
	for _, page := range []int{1, 2} {
		result, err := s.discover(ctx, state, "", page, nil)
		body, _ := encode(result)
		if err != nil || body != `{"resources":[]}` {
			t.Errorf("catalog page %d: got %s, %v", page, body, err)
		}
	}
}

func TestAttemptResultRejectsOnlyTopLevelNullForEmptyValues(t *testing.T) {
	for _, result := range []interface{}{publicResult(nil), []interface{}(nil), map[string]interface{}(nil), json.RawMessage("null")} {
		if validateAttemptResult(result) == nil {
			t.Errorf("accepted null result of type %T", result)
		}
	}
	for _, result := range []interface{}{publicResult(api2go.Response{Res: []api2go.Api2GoModel(nil)}), map[string]interface{}{"data": nil}, []interface{}{}, map[string]interface{}{}} {
		if err := validateAttemptResult(result); err != nil {
			t.Errorf("rejected %#v: %v", result, err)
		}
	}
}
