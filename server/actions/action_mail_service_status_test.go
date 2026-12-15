package actions

import (
	"testing"

	"github.com/daptin/daptin/server/actionresponse"
	"github.com/jmoiron/sqlx"
)

func TestMailServiceStatusRejectsMissingIdentity(t *testing.T) {
	db, err := sqlx.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	performer := &mailServiceStatusActionPerformer{}
	// A nil snapshot/resource would panic if denial touched runtime metadata.
	_, responses, errs := performer.DoAction(actionresponse.Outcome{}, map[string]interface{}{"sessionUser": map[string]interface{}{"Groups": []string{"administrators"}}}, tx)
	if len(errs) == 0 || len(responses) != 0 {
		t.Fatalf("missing identity admitted: %v %v", responses, errs)
	}
}
