package server

import (
	jsonstd "encoding/json"
	"reflect"
	"testing"

	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/apiblueprint"
	"github.com/ghodss/yaml"
)

func TestOpenAPIUsesActionDefinitionMetadata(t *testing.T) {
	config, err := parseSchemaDocument("schema_billing.yaml", []byte(`
Actions:
  - Name: upload_file
    Label: Upload invoice
    OnType: invoice
    Description: Attach the original invoice.
    Category: Billing
    InstanceOptional: true
  - Name: upload_file
    Label: Upload return receipt
    OnType: return
    InstanceOptional: true
  - Name: send_invoice_email
    Label: Send invoice
    OnType: invoice
    Category: Billing
    InstanceOptional: true
`))
	if err != nil {
		t.Fatal(err)
	}
	// The action catalog stores each definition as action_schema JSON.
	for i, action := range config.Actions {
		body, err := jsonstd.Marshal(action)
		if err != nil {
			t.Fatal(err)
		}
		var persisted actionresponse.Action
		if err := jsonstd.Unmarshal(body, &persisted); err != nil {
			t.Fatal(err)
		}
		config.Actions[i] = persisted
	}
	type operation struct {
		Summary     string
		Description string
		Tags        []string
	}
	var document struct {
		Paths map[string]struct{ Post operation }
		Tags  []struct{ Name string }
	}
	if err := yaml.Unmarshal([]byte(apiblueprint.BuildApiBlueprint(&config, nil)), &document); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]operation{
		"/action/invoice/upload_file":        {"Upload invoice", "Attach the original invoice.", []string{"invoice", "Billing"}},
		"/action/return/upload_file":         {"Upload return receipt", "Upload return receipt", []string{"return"}},
		"/action/invoice/send_invoice_email": {"Send invoice", "Send invoice", []string{"invoice", "Billing"}},
	} {
		if got := document.Paths[path].Post; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, want %+v", path, got, want)
		}
	}
	billingTags := 0
	for _, tag := range document.Tags {
		if tag.Name == "Billing" {
			billingTags++
		}
	}
	if billingTags != 1 {
		t.Fatalf("OpenAPI has %d Billing tags, want 1", billingTags)
	}
}
