package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

const constraintErrorsRealE2ESchema = `
Tables:
  - TableName: constraint_probe
    IsTopLevel: true
    Permission: 2097151
    DefaultPermission: 2097151
    Columns:
      - Name: name
        DataType: varchar(100)
        ColumnType: label
        IsNullable: false
      - Name: sku
        DataType: varchar(40)
        ColumnType: alias
        IsNullable: false
        IsUnique: true
      - Name: unguarded
        DataType: varchar(40)
        ColumnType: alias
        IsNullable: false
    Validations:
      - ColumnName: name
        Tags: required
      - ColumnName: sku
        Tags: required,alphanum

  - TableName: constraint_required_probe
    IsTopLevel: true
    Permission: 2097151
    DefaultPermission: 2097151
    Columns:
      - Name: name
        DataType: varchar(100)
        ColumnType: label
        IsNullable: false

Actions:
  - Name: create_constraint_probe
    Label: Create constraint probe
    OnType: constraint_probe
    InstanceOptional: true
    InFields:
      - Name: name
        ColumnName: name
        ColumnType: label
        IsNullable: false
      - Name: sku
        ColumnName: sku
        ColumnType: alias
        IsNullable: false
      - Name: unguarded
        ColumnName: unguarded
        ColumnType: alias
        IsNullable: false
    OutFields:
      - Type: constraint_probe
        Method: POST
        Reference: created
        Attributes:
          name: "~name"
          sku: "~sku"
          unguarded: "~unguarded"
`

func TestConstraintErrorsRealE2E(t *testing.T) {
	fixture := startDaptinE2E(t, transportE2EDaptinOptions{schema: "EnableGraphQL: true\n" + constraintErrorsRealE2ESchema})
	baseURL, client, process := fixture.URL, fixture.Client, fixture.Process
	waitForConstraintE2EResource(t, baseURL, process)
	adminToken := fixture.SignupAdmin(t)
	resourceURL := baseURL + "/api/constraint_probe"

	missingRequired := accessGroupsE2ERequestJSON(t, client, http.MethodPost, resourceURL, adminToken,
		constraintE2EPayload("", "SKU1", "value"), http.StatusBadRequest)
	assertConstraintE2EError(t, missingRequired, "required", "NOT NULL constraint failed")

	databaseRequired := accessGroupsE2ERequestJSON(t, client, http.MethodPost, resourceURL, adminToken,
		constraintE2EPayload("First", "SKU1", ""), http.StatusUnprocessableEntity)
	assertConstraintE2EError(t, databaseRequired, requiredValueMessageForE2E, "NOT NULL constraint failed")
	assertConstraintE2EReference(t, databaseRequired, requiredValueCodeForE2E, "/data")
	assertConstraintE2EField(t, databaseRequired, "unguarded")

	for _, test := range []struct {
		name       string
		attributes map[string]interface{}
	}{
		{name: "omitted attributes"},
		{name: "empty attributes", attributes: map[string]interface{}{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			data := map[string]interface{}{"type": "constraint_required_probe"}
			if test.attributes != nil {
				data["attributes"] = test.attributes
			}
			failure := accessGroupsE2ERequestJSON(t, client, http.MethodPost, baseURL+"/api/constraint_required_probe", adminToken,
				map[string]interface{}{"data": data}, http.StatusUnprocessableEntity)
			assertConstraintE2EReference(t, failure, requiredValueCodeForE2E, "/data")
			assertConstraintE2EField(t, failure, "name")
		})
	}

	conformationE2EPostResource(t, client, resourceURL, adminToken,
		constraintE2EPayload("First", "SKU1", "value"), process)

	duplicate := accessGroupsE2ERequestJSON(t, client, http.MethodPost, resourceURL, adminToken,
		constraintE2EPayload("Duplicate", "SKU1", "value"), http.StatusConflict)
	assertConstraintE2EError(t, duplicate, uniqueConstraintMessageForE2E, "UNIQUE constraint failed")
	assertConstraintE2EReference(t, duplicate, uniqueConstraintCodeForE2E, "/data/attributes/sku")

	second := conformationE2EPostResource(t, client, resourceURL, adminToken,
		constraintE2EPayload("Second", "SKU2", "value"), process)
	secondID := accessGroupsE2EResourceID(t, second)
	patchDuplicate := accessGroupsE2ERequestJSON(t, client, http.MethodPatch, resourceURL+"/"+secondID, adminToken,
		accessGroupsE2ERecordPayload("constraint_probe", secondID, map[string]interface{}{"sku": "SKU1"}), http.StatusConflict)
	assertConstraintE2EError(t, patchDuplicate, uniqueConstraintMessageForE2E, "UNIQUE constraint failed")

	actionDuplicate := accessGroupsE2ERequestJSON(t, client, http.MethodPost,
		baseURL+"/action/constraint_probe/create_constraint_probe", adminToken,
		map[string]interface{}{"attributes": map[string]interface{}{
			"name": "Action duplicate", "sku": "SKU1", "unguarded": "value",
		}}, http.StatusConflict)
	assertConstraintE2EPublicMessage(t, actionDuplicate, uniqueConstraintMessageForE2E, "UNIQUE constraint failed")

	// The same action through GraphQL keeps the code and the field in
	// errors[0].extensions; before, the resolver returned the bare error and
	// the extensions were absent (daptin#353 review).
	graphAction := transportE2EPostJSON(t, client, baseURL+"/graphql", adminToken, map[string]interface{}{
		"query": `mutation { executeCreateConstraintProbeOnConstraintProbe(name: "Graph duplicate", sku: "SKU1", unguarded: "value") { ResponseType } }`,
	})
	assertConstraintE2EGraphQLExtensions(t, graphAction, uniqueConstraintCodeForE2E, "sku")
}

// assertConstraintE2EGraphQLExtensions reads errors[0].extensions from a
// GraphQL response and checks the constraint code and field it carries.
func assertConstraintE2EGraphQLExtensions(t *testing.T, response interface{}, code string, field string) {
	t.Helper()
	body, ok := response.(map[string]interface{})
	if !ok {
		t.Fatalf("GraphQL response is %T, want an object: %#v", response, response)
	}
	errorsList, ok := body["errors"].([]interface{})
	if !ok || len(errorsList) == 0 {
		t.Fatalf("GraphQL response has no errors: %#v", body)
	}
	first, ok := errorsList[0].(map[string]interface{})
	if !ok {
		t.Fatalf("GraphQL error is %T, want an object", errorsList[0])
	}
	extensions, ok := first["extensions"].(map[string]interface{})
	if !ok {
		t.Fatalf("GraphQL error has no extensions: %#v", first)
	}
	if got, _ := extensions["code"].(string); got != code {
		t.Fatalf("extensions.code = %q, want %q", got, code)
	}
	if got, _ := extensions["field"].(string); got != field {
		t.Fatalf("extensions.field = %q, want %q", got, field)
	}
}

const (
	uniqueConstraintMessageForE2E = "unique constraint violated"
	requiredValueMessageForE2E    = "required value missing"
	uniqueConstraintCodeForE2E    = "unique_constraint"
	requiredValueCodeForE2E       = "required_value"
)

func constraintE2EPayload(name string, sku string, unguarded string) map[string]interface{} {
	attributes := map[string]interface{}{"sku": sku}
	if name != "" {
		attributes["name"] = name
	}
	if unguarded != "" {
		attributes["unguarded"] = unguarded
	}
	return accessGroupsE2ERecordPayload("constraint_probe", "", attributes)
}

// constraintE2EFirstError returns the first JSON:API error of a response, so the
// helpers below share one decode path.
func constraintE2EFirstError(t *testing.T, response interface{}) map[string]interface{} {
	t.Helper()
	document, ok := response.(map[string]interface{})
	if !ok {
		t.Fatalf("error response is not an object: %#v", response)
	}
	errorsList, ok := document["errors"].([]interface{})
	if !ok || len(errorsList) == 0 {
		t.Fatalf("error response has no JSON:API errors: %#v", response)
	}
	first, ok := errorsList[0].(map[string]interface{})
	if !ok {
		t.Fatalf("first JSON:API error is invalid: %#v", response)
	}
	return first
}

func assertConstraintE2EError(t *testing.T, response interface{}, wantTitle string, forbidden string) {
	t.Helper()
	first := constraintE2EFirstError(t, response)
	title, _ := first["title"].(string)
	if !strings.Contains(title, wantTitle) {
		t.Fatalf("error title = %q, want it to contain %q", title, wantTitle)
	}
	assertConstraintE2ENotLeaked(t, response, forbidden)
}

// assertConstraintE2EReference checks the machine code and the column pointer a
// client can branch on, so it does not have to read the database message.
func assertConstraintE2EReference(t *testing.T, response interface{}, wantCode string, wantPointer string) {
	t.Helper()
	first := constraintE2EFirstError(t, response)
	if code, _ := first["code"].(string); code != wantCode {
		t.Fatalf("error code = %q, want %q", code, wantCode)
	}
	source, ok := first["source"].(map[string]interface{})
	if !ok {
		t.Fatalf("error source is missing: %#v", first)
	}
	if pointer, _ := source["pointer"].(string); pointer != wantPointer {
		t.Fatalf("error source pointer = %q, want %q", pointer, wantPointer)
	}
}

// assertConstraintE2EField checks the field name the required-value error
// carries in its metadata; the pointer names the object, because the client may
// not have sent an attributes member at all.
func assertConstraintE2EField(t *testing.T, response interface{}, want string) {
	t.Helper()
	first := constraintE2EFirstError(t, response)
	meta, ok := first["meta"].(map[string]interface{})
	if !ok {
		t.Fatalf("error meta is missing: %#v", first)
	}
	if field, _ := meta["field"].(string); field != want {
		t.Fatalf("error meta field = %q, want %q", field, want)
	}
}

func assertConstraintE2EPublicMessage(t *testing.T, response interface{}, want string, forbidden string) {
	t.Helper()
	encoded, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), want) {
		t.Fatalf("response %s does not contain public message %q", encoded, want)
	}
	assertConstraintE2ENotLeaked(t, response, forbidden)
}

func assertConstraintE2ENotLeaked(t *testing.T, response interface{}, forbidden string) {
	t.Helper()
	encoded, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), forbidden) {
		t.Fatalf("database detail leaked in response: %s", encoded)
	}
}

func waitForConstraintE2EResource(t *testing.T, baseURL string, process *transportE2EDaptinProcess) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		response, err := http.Get(baseURL + "/api/constraint_probe")
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("constraint_probe resource was not registered\n%s", process.logs.String())
}
