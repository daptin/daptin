package main

import (
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/table_info"
)

const removeTableRealE2ESchema = `
Tables:
  - TableName: drop_probe
    IsTopLevel: true
    Permission: 2097151
    DefaultPermission: 2097151
    Columns:
      - Name: value
        DataType: varchar(100)
        ColumnType: label
Relations:
  - Subject: drop_probe
    Object: user_account
    Relation: belongs_to
    ObjectName: user_account_id
  - Subject: drop_probe
    Object: usergroup
    Relation: has_many
`

func TestRemoveColumnThenTablePostgresRealE2E(t *testing.T) {
	requireRealE2E(t)
	dsn := os.Getenv("DAPTIN_TEST_POSTGRES_DSN")
	if dsn == "" {
		if os.Getenv("DAPTIN_E2E_MAIL_POSTGRES_BIN") == "" {
			t.Skip("set DAPTIN_TEST_POSTGRES_DSN or DAPTIN_E2E_MAIL_POSTGRES_BIN for disposable PostgreSQL")
		}
		dsn = mailProtocolDatabase(t).connectionString
	}
	testRemoveColumnThenTableRealE2E(t, transportE2EDaptinOptions{
		databaseType: "postgres", connectionString: dsn, schema: removeTableRealE2ESchema,
	})
}

func TestRemoveColumnThenTableSQLiteRealE2E(t *testing.T) {
	testRemoveColumnThenTableRealE2E(t, transportE2EDaptinOptions{schema: removeTableRealE2ESchema})
}

func testRemoveColumnThenTableRealE2E(t *testing.T, options transportE2EDaptinOptions) {
	t.Helper()
	fixture := startDaptinE2E(t, options)
	token := fixture.SignupAdmin(t)
	worldID := accessGroupsE2EFindResourceID(t, fixture.Client, fixture.URL, token, "world", "table_name", "drop_probe")
	recordID := accessGroupsE2ECreateRecord(t, fixture.Client, fixture.URL, token, "drop_probe", map[string]interface{}{"value": "marker"})

	worldURL := fixture.URL + "/api/world/" + worldID
	readWorld := func(t *testing.T) interface{} {
		t.Helper()
		return accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodGet, worldURL, token, nil, http.StatusOK)
	}
	setSchema := func(t *testing.T, schema interface{}) {
		t.Helper()
		payload := accessGroupsE2ERecordPayload("world", worldID, map[string]interface{}{"world_schema_json": schema})
		accessGroupsE2EAssertStatus(t, fixture.Client, http.MethodPatch, worldURL, token, payload, http.StatusOK)
	}
	assertRemovalRejected := func(t *testing.T, action string, attributes map[string]interface{}, message string) {
		t.Helper()
		before := readWorld(t)
		attributes["world_id"] = worldID
		response := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodPost, fixture.URL+"/action/world/"+action, token,
			map[string]interface{}{"attributes": attributes}, http.StatusBadRequest)
		got, _ := transportE2EFindString(response, "message")
		if !strings.Contains(got, message) {
			t.Fatalf("expected rejection %q, got %#v", message, response)
		}
		if !reflect.DeepEqual(readWorld(t), before) {
			t.Fatalf("rejected %s changed the world row", action)
		}
	}

	assertRemovalRejected(t, "remove_column", map[string]interface{}{"column_name": "invalid column"}, "invalid column identifier")
	world := readWorld(t).(map[string]interface{})["data"].(map[string]interface{})
	originalSchema := world["attributes"].(map[string]interface{})["world_schema_json"]
	setSchema(t, `{"TableName":"different_schema_table","Columns":[{"Name":"value","ColumnName":"value"}]}`)
	assertRemovalRejected(t, "remove_column", map[string]interface{}{"column_name": "value"}, "table schema does not match world table name")
	assertRemovalRejected(t, "remove_table", map[string]interface{}{}, "table schema does not match world table name")

	join := api2go.TableRelation{Subject: "drop_probe", Object: "usergroup", Relation: "has_many"}
	joinName := join.GetJoinTableName()
	joinID := accessGroupsE2EFindResourceID(t, fixture.Client, fixture.URL, token, "world", "table_name", joinName)
	joinURL := fixture.URL + "/api/world/" + joinID
	joinBefore := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodGet, joinURL, token, nil, http.StatusOK)
	recordURL := fixture.URL + "/api/drop_probe/" + recordID
	linkageURL := recordURL + "/relationships/usergroup_id"
	linkageBefore := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodGet, linkageURL, token, nil, http.StatusOK)
	for _, test := range []struct {
		name      string
		relations []api2go.TableRelation
		message   string
	}{
		{"foreign key table", []api2go.TableRelation{
			join,
			{Subject: "invalid table", Object: "drop_probe", Relation: "belongs_to", ObjectName: "probe_id"},
		}, "invalid relation table or column identifier"},
		{"foreign key column", []api2go.TableRelation{
			join,
			{Subject: "usergroup", Object: "drop_probe", Relation: "has_one", ObjectName: "invalid column"},
		}, "invalid relation table or column identifier"},
		{"validate before DDL", []api2go.TableRelation{
			// Attempting DDL for this missing join table would mask the validation error.
			{Subject: "drop_probe", Object: "missing_table", Relation: "has_many"},
			{Subject: "drop_probe", Object: "usergroup", Relation: "has_many", SubjectName: "invalid name"},
		}, "invalid join table identifier"},
	} {
		t.Run(test.name, func(t *testing.T) {
			schema, err := json.Marshal(table_info.TableInfo{
				TableName: "drop_probe",
				Relations: test.relations,
			})
			if err != nil {
				t.Fatal(err)
			}
			setSchema(t, string(schema))
			assertRemovalRejected(t, "remove_table", map[string]interface{}{}, test.message)
			accessGroupsE2EAssertStatus(t, fixture.Client, http.MethodGet, recordURL, token, nil, http.StatusOK)
			linkageAfter := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodGet, linkageURL, token, nil, http.StatusOK)
			if !reflect.DeepEqual(linkageBefore, linkageAfter) {
				t.Fatal("rejected table removal changed the record's related groups")
			}
			joinAfter := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodGet, joinURL, token, nil, http.StatusOK)
			if !reflect.DeepEqual(joinBefore, joinAfter) {
				t.Fatal("rejected table removal changed the join table's world row")
			}
		})
	}
	setSchema(t, originalSchema)

	for _, action := range []struct {
		name       string
		attributes map[string]interface{}
		message    string
	}{
		{"remove_column", map[string]interface{}{"world_id": worldID, "column_name": "value"}, "Column deleted"},
		{"remove_table", map[string]interface{}{"world_id": worldID}, "Table deleted"},
	} {
		response := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodPost,
			fixture.URL+"/action/world/"+action.name, token,
			map[string]interface{}{"attributes": action.attributes}, http.StatusOK)
		message, _ := transportE2EFindString(response, "message")
		if message != action.message {
			t.Fatalf("%s returned %q, want %q: %#v", action.name, message, action.message, response)
		}
	}
	worlds := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodGet, fixture.URL+"/api/world?page[size]=200", token, nil, http.StatusOK)
	for _, item := range accessGroupsE2EDataArray(t, worlds) {
		world, _ := item.(map[string]interface{})
		if world["id"] == worldID {
			t.Fatalf("deleted world %s remains in resource listing", worldID)
		}
	}
}
