package main

import (
	"bytes"
	"github.com/daptin/daptin/server/resource"
	"github.com/daptin/daptin/server/statementbuilder"
	"github.com/jmoiron/sqlx"
	"path/filepath"
	"strings"
	"testing"
)

func TestSchemaValidationActionRealE2E(t *testing.T) {
	requireRealE2E(t)
	path := filepath.Join(t.TempDir(), "schema.db")
	f := startDaptinE2E(t, transportE2EDaptinOptions{connectionString: path})
	admin := f.SignupAdmin(t)
	user := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "schema-user")
	db, err := sqlx.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	statementbuilder.InitialiseStatementBuilder("sqlite3")
	store, err := resource.NewConfigStore(db)
	if err != nil {
		t.Fatal(err)
	}
	restart, err := resource.NewRuntimeRestart(db, store)
	if err != nil {
		t.Fatal(err)
	}
	bad := `{"Tables":[{"TableName":"schema_probe","Columns":[{"Name":"count","ColumnType":"measurement","DataType":"int(11)","DefaultValue":"abc"}]}]}`
	post := func(token, action, schema string) (int, string) {
		status, body := postLLMActionForStatus(t, f.Client, f.URL+"/action/world/"+action, token, reliabilityUpload([]byte(schema)))
		return status, string(body)
	}
	world := func() []byte {
		tx, err := db.Beginx()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		rows, err := resource.GetWorldTableMapBy("table_name", tx)
		if err != nil {
			t.Fatal(err)
		}
		return mustAgentJSON(rows)
	}
	before := world()
	if s, b := post(user, "validate_system_schema", bad); s != 401 && s != 403 {
		t.Fatalf("non-admin validation %d %s", s, b)
	}
	if s, b := post(admin, "validate_system_schema", bad); s != 200 || !strings.Contains(b, `"valid":false`) || !strings.Contains(b, "schema_probe") || !strings.Contains(b, "count") {
		t.Fatalf("invalid preflight %d %s", s, b)
	}
	if s, b := post(admin, "upload_system_schema", bad); s < 400 || !strings.Contains(b, "schema_probe") {
		t.Fatalf("invalid upload %d %s", s, b)
	}
	if !bytes.Equal(before, world()) {
		t.Fatal("invalid schema changed world")
	}
	if err := restart.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	good := strings.Replace(bad, "abc", "1", 1)
	if s, b := post(admin, "validate_system_schema", good); s != 200 || !strings.Contains(b, `"valid":true`) {
		t.Fatalf("valid preflight %d %s", s, b)
	}
	if s, b := post(admin, "upload_system_schema", good); s != 200 {
		t.Fatalf("valid upload %d %s", s, b)
	}
	accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "world", "table_name", "schema_probe")
}
