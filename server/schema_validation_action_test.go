package server

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/daptin/daptin/server/actionresponse"
)

func TestSchemaValidationDiagnostics(t *testing.T) {
	input := map[string]interface{}{
		"json_schema": []interface{}{map[string]interface{}{
			"name": "schema.yaml",
			"file": "data:application/yaml;base64," + base64.StdEncoding.EncodeToString([]byte("Tables: [")),
		}},
	}
	result, responses, errs := (schemaValidationAction{}).DoAction(actionresponse.Outcome{}, input, nil)
	if result != nil || len(errs) != 0 || len(responses) != 1 || responses[0].ResponseType != "schema.validation" {
		t.Fatalf("unexpected result: %v, responses: %v, errors: %v", result, responses, errs)
	}
	attributes := responses[0].Attributes.(map[string]interface{})
	diagnostics := attributes["errors"].([]string)
	if attributes["valid"] != false || len(diagnostics) != 1 || !strings.Contains(diagnostics[0], "yaml:") {
		t.Fatalf("unexpected validation diagnostics: %v", attributes)
	}
}
