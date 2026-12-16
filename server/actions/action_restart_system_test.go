package actions

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/resource"
	"github.com/jmoiron/sqlx"
)

func TestRestartSystemPerformerRequestsLifecycleRestart(t *testing.T) {
	db, err := sqlx.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	config, err := resource.NewConfigStore(db)
	if err != nil {
		t.Fatal(err)
	}
	restart, err := resource.NewRuntimeRestart(db, config)
	if err != nil {
		t.Fatal(err)
	}
	performer, err := NewRestartSystemPerformer(restart, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if performer.Name() != "__restart" {
		t.Fatalf("performer name=%q", performer.Name())
	}
	tx, err := db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, responses, errs := performer.DoAction(actionresponse.Outcome{}, nil, tx)
	if len(errs) != 0 || len(responses) != 1 || responses[0].ResponseType != "Restart" {
		t.Fatalf("responses=%#v errors=%v", responses, errs)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := restart.Check(context.Background()); !errors.Is(err, resource.ErrRestartPending) {
		t.Fatalf("committed restart not observed: %v", err)
	}

	_, responses, errs = performer.DoAction(actionresponse.Outcome{}, nil, tx)
	if len(responses) != 0 || len(errs) != 1 || !errors.Is(errs[0], sql.ErrTxDone) {
		t.Fatalf("unpersisted restart acknowledged: %v %v", responses, errs)
	}
}

func TestRestartSystemPerformerRequiresRuntimeRestart(t *testing.T) {
	if _, err := NewRestartSystemPerformer(nil, nil, nil); err == nil {
		t.Fatal("missing runtime restart service was accepted")
	}
}
