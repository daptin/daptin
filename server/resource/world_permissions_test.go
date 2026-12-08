package resource

import (
	"path/filepath"
	"testing"

	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/database"
)

func TestTablePermissionUsesStartupReferenceAndCanonicalCache(t *testing.T) {
	cache, stop := testOlric(t, "world-permissions")
	defer stop()
	defer swapOlricCache(cache)()

	db, err := database.Open("sqlite3", filepath.Join(t.TempDir(), "world.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		"CREATE TABLE world (id INTEGER PRIMARY KEY, table_name TEXT UNIQUE, reference_id BLOB, permission INTEGER, user_account_id INTEGER)",
		"CREATE TABLE usergroup (id INTEGER PRIMARY KEY, reference_id BLOB)",
		"CREATE TABLE world_world_id_has_usergroup_usergroup_id (world_id INTEGER, usergroup_id INTEGER, reference_id BLOB, permission INTEGER)",
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	original, replacement := makeRefId(), makeRefId()
	if _, err := db.Exec("INSERT INTO world (table_name, reference_id, permission) VALUES (?, ?, ?)", "report", original[:], auth.GuestRead); err != nil {
		t.Fatal(err)
	}
	loadRuntime := func() *DbResource {
		t.Helper()
		cruds := map[string]*DbResource{"report": {}, "renamed": {}}
		if err := LoadWorldReferences(db, cruds); err != nil {
			t.Fatal(err)
		}
		return &DbResource{Cruds: cruds}
	}
	lookup := func(runtime *DbResource, name string) auth.AuthPermission {
		t.Helper()
		tx, err := db.Beginx()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		return runtime.GetTablePermission(name, tx).Permission
	}

	runtime := loadRuntime()
	if got := lookup(runtime, "report"); got != auth.GuestRead {
		t.Fatalf("cold permission = %d", got)
	}
	if _, err := db.Exec("UPDATE world SET permission = ? WHERE table_name = 'report'", auth.UserRead); err != nil {
		t.Fatal(err)
	}
	InvalidateObjectPermissionCache("world", original)
	if got := lookup(runtime, "report"); got != auth.UserRead {
		t.Fatalf("canonical permission did not refresh after invalidation: %d", got)
	}
	closed, err := db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	if err := closed.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got := runtime.GetTablePermission("report", closed).Permission; got != auth.UserRead {
		t.Fatalf("warm lookup attempted SQL or returned the wrong permission: %d", got)
	}

	if _, err := db.Exec("UPDATE world SET table_name = 'renamed' WHERE table_name = 'report'"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO world (table_name, reference_id, permission) VALUES (?, ?, ?)", "report", replacement[:], auth.GuestPeek); err != nil {
		t.Fatal(err)
	}
	InvalidateObjectPermissionCache("world", original)
	if got := lookup(runtime, "report"); got != auth.UserRead {
		t.Fatalf("running runtime picked up a new world binding: %d", got)
	}
	if got := runtime.GetTablePermission("renamed", closed).Permission; got != auth.None {
		t.Fatalf("table not bound at startup has permission: %d", got)
	}
	restarted := loadRuntime()
	if got := lookup(restarted, "report"); got != auth.GuestPeek {
		t.Fatalf("fresh runtime did not bind the replacement world row: %d", got)
	}
	if got := lookup(restarted, "renamed"); got != auth.UserRead {
		t.Fatalf("fresh runtime did not bind the renamed world row: %d", got)
	}
}
