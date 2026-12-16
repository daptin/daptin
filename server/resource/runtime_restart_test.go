package resource

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/artpar/api2go/v2"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

func TestRuntimeRestartRequiresCommittedRequestAndNewSnapshot(t *testing.T) {
	db, err := sqlx.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	config, err := NewConfigStore(db)
	if err != nil {
		t.Fatal(err)
	}
	first, err := NewRuntimeRestart(db, config)
	if err != nil {
		t.Fatal(err)
	}
	tx, _ := db.Beginx()
	_, missing := config.GetConfigValueFor(restartGenerationKey, "backend", tx)
	_ = tx.Rollback()
	if !errors.Is(missing, sql.ErrNoRows) {
		t.Fatalf("startup wrote a restart marker: %v", missing)
	}
	if err := first.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	tx, _ = db.Beginx()
	if err := first.Request(tx); err != nil {
		t.Fatal(err)
	}
	tx.Rollback()
	if err := first.Check(context.Background()); err != nil {
		t.Fatal("rolled back restart became visible", err)
	}
	tx, _ = db.Beginx()
	if err := first.Request(tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := first.Check(context.Background()); !errors.Is(err, ErrRestartPending) {
		t.Fatalf("old snapshot: %v", err)
	}
	next, err := NewRuntimeRestart(db, config)
	if err != nil {
		t.Fatal(err)
	}
	if err := next.Check(context.Background()); err != nil {
		t.Fatal("new snapshot not ready", err)
	}
}

func TestRestartAttemptRollsBackWithMarker(t *testing.T) {
	db, cruds, admin := newCanonicalMeteringDatabase(t)
	schema := CmsConfig{Tables: standardTablesForTest(nil)}
	CheckRelations(&schema)
	table := tableFromConfig(t, &schema, RestartAttemptTable)
	attempts := &DbResource{
		model:     api2go.NewApi2GoModel(table.TableName, table.Columns, int64(table.DefaultPermission), table.Relations),
		tableInfo: table, connection: db, Cruds: cruds, ms: &MiddlewareSet{},
		AdministratorGroupId: cruds[USER_ACCOUNT_TABLE_NAME].AdministratorGroupId,
	}
	cruds[RestartAttemptTable] = attempts
	config, err := NewConfigStore(db)
	if err != nil {
		t.Fatal(err)
	}
	restart, err := NewRuntimeRestart(db, config)
	if err != nil {
		t.Fatal(err)
	}
	begin := func() *sqlx.Tx {
		t.Helper()
		tx, err := db.Beginx()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		return tx
	}
	bootstrap := begin()
	if !cruds[USER_ACCOUNT_TABLE_NAME].BecomeAdmin(admin.UserId, bootstrap) {
		t.Fatal("grant administrator membership")
	}
	if err := bootstrap.Commit(); err != nil {
		t.Fatal(err)
	}

	id := uuid.New()
	tx := begin()
	if _, started, err := restart.RequestAttempt(attempts, id, admin, tx); err != nil || !started {
		t.Fatalf("request before rollback: started=%v err=%v", started, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := restart.Check(context.Background()); err != nil {
		t.Fatalf("rolled back request changed the restart marker: %v", err)
	}
	read := begin()
	_, err = restart.LookupAttempt(id, admin, read)
	var httpErr api2go.HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status() != 404 {
		t.Fatalf("rolled back receipt was visible: %v", err)
	}
	if err := read.Rollback(); err != nil {
		t.Fatal(err)
	}

	retry := begin()
	if _, started, err := restart.RequestAttempt(attempts, id, admin, retry); err != nil || !started {
		t.Fatalf("retry after rollback: started=%v err=%v", started, err)
	}
	if err := retry.Commit(); err != nil {
		t.Fatal(err)
	}
}
