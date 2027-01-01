package agent

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/artpar/api2go/v2"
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
