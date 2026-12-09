package resource

import (
	"fmt"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/jmoiron/sqlx"
	"testing"
)

func TestSchemaValidationDiagnostics(t *testing.T) {
	tx := new(sqlx.Tx)
	p := NewSchemaValidationAction(func(name string, body []byte, active *sqlx.Tx) error {
		if name != "schema.json" || string(body) != "{}" || tx != active {
			t.Fatal("unexpected validator input")
		}
		return fmt.Errorf("ticket.count: invalid default")
	})
	_, responses, errs := p.DoAction(actionresponse.Outcome{}, map[string]interface{}{"json_schema": []interface{}{map[string]interface{}{"name": "schema.json", "file": "data:application/json;base64,e30="}}}, tx)
	if len(errs) > 0 || len(responses) != 1 {
		t.Fatalf("%v %v", responses, errs)
	}
	result := responses[0].Attributes.(map[string]interface{})
	if result["valid"] != false || result["errors"].([]string)[0] != "ticket.count: invalid default" {
		t.Fatal(result)
	}
}
