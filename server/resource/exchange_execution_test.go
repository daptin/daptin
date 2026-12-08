package resource

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/statementbuilder"
	"github.com/daptin/daptin/server/table_info"
	"github.com/doug-martin/goqu/v9"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	_ "github.com/mattn/go-sqlite3"
)

func TestExchangeExecutionClaimIsDatabaseAuthoritative(t *testing.T) {
	statementbuilder.InitialiseStatementBuilder("sqlite3")
	database := sqlx.MustOpen("sqlite3", "file:exchange-execution-claim?mode=memory&cache=shared")
	database.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = database.Close() })
	database.MustExec(`create table exchange_run (
		id integer primary key autoincrement,
		source_snapshot text,
		source_reference_id blob,
		source_method text,
		source_version integer,
		state text not null,
		attempt_count integer not null,
		max_attempts integer not null,
		next_attempt_at timestamp,
		lease_token text,
		lease_expires_at timestamp,
		created_at timestamp,
		updated_at timestamp
	)`)

	fixedNow := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	for _, createdAt := range []time.Time{fixedNow, fixedNow.Add(time.Second)} {
		database.MustExec(`insert into exchange_run
			(source_snapshot, source_reference_id, source_method, source_version,
			 state, attempt_count, max_attempts, next_attempt_at, created_at)
			values (?, ?, ?, ?, ?, ?, ?, ?, ?)`, "{}", []byte("same-source-id"), "post", 1,
			exchangeExecutionPending, 0, exchangeExecutionMaxAttempts,
			fixedNow.Add(-time.Minute), createdAt)
	}
	service := NewExchangeExecutionService(nil, &map[string]*DbResource{
		EXCHANGE_RUN_TABLE_NAME: {connection: database},
	})

	first := database.MustBegin()
	claim, err := service.claimNext(first, fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	if claim == nil || claim.attempts != 1 || claim.leaseToken == "" {
		t.Fatalf("invalid first claim: %#v", claim)
	}
	if err := first.Commit(); err != nil {
		t.Fatal(err)
	}

	second := database.MustBegin()
	staleClaim, err := service.claimNext(second, fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	if staleClaim != nil {
		t.Fatalf("next event ran before the first completed: %#v", staleClaim)
	}
	_ = second.Rollback()
	database.MustExec(`update exchange_run set state = ? where id = ?`, exchangeExecutionSucceeded, claim.id)
	third := database.MustBegin()
	nextClaim, err := service.claimNext(third, fixedNow)
	if err != nil || nextClaim == nil || nextClaim.id == claim.id {
		t.Fatalf("next event was not claimed after the first completed: %#v, %v", nextClaim, err)
	}
	_ = third.Rollback()
}

func TestExchangeExecutionExpiredLeaseCanBeReclaimed(t *testing.T) {
	statementbuilder.InitialiseStatementBuilder("sqlite3")
	database := sqlx.MustOpen("sqlite3", "file:exchange-execution-reclaim?mode=memory&cache=shared")
	database.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = database.Close() })
	database.MustExec(`create table exchange_run (
		id integer primary key autoincrement,
		source_snapshot text,
		source_reference_id blob,
		source_method text,
		source_version integer,
		state text not null,
		attempt_count integer not null,
		max_attempts integer not null,
		next_attempt_at timestamp,
		lease_token text,
		lease_expires_at timestamp,
		created_at timestamp,
		updated_at timestamp
	)`)
	now := time.Now().UTC()
	database.MustExec(`insert into exchange_run
		(state, attempt_count, max_attempts, lease_token, lease_expires_at, created_at)
		values (?, ?, ?, ?, ?, ?)`, exchangeExecutionRunning, 1, exchangeExecutionMaxAttempts,
		"expired", now.Add(-time.Minute), now.Add(-time.Hour))
	service := NewExchangeExecutionService(nil, &map[string]*DbResource{
		EXCHANGE_RUN_TABLE_NAME: {connection: database},
	})
	tx := database.MustBegin()
	claim, err := service.claimNext(tx, now)
	if err != nil {
		t.Fatal(err)
	}
	if claim == nil || claim.attempts != 2 || claim.leaseToken == "expired" {
		t.Fatalf("expired execution was not reclaimed: %#v", claim)
	}
	_ = tx.Rollback()
}

func TestExchangeRetryBackoffIsBounded(t *testing.T) {
	if delay := exchangeRetryDelay(1); delay != 2*time.Second {
		t.Fatalf("first retry delay = %s", delay)
	}
	if delay := exchangeRetryDelay(20); delay != time.Hour {
		t.Fatalf("maximum retry delay = %s", delay)
	}
}

func TestExchangeSourceVersionAcceptsResourceRepresentations(t *testing.T) {
	for _, value := range []interface{}{int64(2), 2, float64(2), float32(2), "2", []byte("2")} {
		version, err := exchangeSourceVersion(value)
		if err != nil || version != 2 {
			t.Fatalf("version %T(%v) = %d, %v; want 2", value, value, version, err)
		}
	}
	if _, err := exchangeSourceVersion(2.5); err == nil {
		t.Fatal("fractional source version must be rejected")
	}
}

func TestDataExchangeExecutionSchemaStoresIdentityNotPayload(t *testing.T) {
	var columns map[string]bool
	for _, table := range StandardTables {
		if table.TableName != EXCHANGE_RUN_TABLE_NAME {
			continue
		}
		columns = make(map[string]bool, len(table.Columns))
		for _, column := range table.Columns {
			columns[column.ColumnName] = true
		}
		if table.DefaultPermission != 0 {
			t.Fatalf("execution resource permission = %d, want no implicit row access", table.DefaultPermission)
		}
	}
	if columns == nil || !columns["source_reference_id"] || !columns["source_version"] {
		t.Fatalf("execution identity columns are missing: %#v", columns)
	}
	for _, forbidden := range []string{"envelope", "payload", "exchange_name"} {
		if columns[forbidden] {
			t.Fatalf("execution resource stores forbidden duplicate data column %q", forbidden)
		}
	}

	relations := map[string]bool{}
	for _, relation := range StandardRelations {
		if relation.GetSubject() == EXCHANGE_RUN_TABLE_NAME {
			relations[relation.GetObjectName()] = true
		}
	}
	if !relations["data_exchange_id"] || !relations["as_user_id"] {
		t.Fatalf("execution authority relations are missing: %#v", relations)
	}
}

func TestRetryDataExchangeExecutionUsesTheActionSubject(t *testing.T) {
	for _, action := range SystemActions {
		if action.Name != "retry_data_exchange_execution" || action.OnType != EXCHANGE_RUN_TABLE_NAME {
			continue
		}
		if len(action.OutFields) != 1 || action.OutFields[0].Attributes["subject"] != "~subject" {
			t.Fatalf("retry outcome does not reuse the action subject: %#v", action.OutFields)
		}
		return
	}
	t.Fatal("retry_data_exchange_execution action is missing")
}

func TestManualRetryReturnsTerminalExecutionToScheduledPath(t *testing.T) {
	statementbuilder.InitialiseStatementBuilder("sqlite3")
	database := sqlx.MustOpen("sqlite3", "file:exchange-execution-retry?mode=memory&cache=shared")
	database.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = database.Close() })
	database.MustExec(`create table exchange_run (
		id integer primary key autoincrement,
		reference_id blob not null unique,
		state text not null,
		attempt_count integer not null,
		max_attempts integer not null,
		next_attempt_at timestamp,
		lease_token text,
		lease_expires_at timestamp,
		last_error_code text,
		last_error_summary text,
		completed_at timestamp,
		updated_at timestamp
	)`)
	referenceID := daptinid.DaptinReferenceId(uuid.New())
	database.MustExec(`insert into exchange_run
		(reference_id, state, attempt_count, max_attempts, completed_at)
		values (?, ?, ?, ?, ?)`, referenceID[:], exchangeExecutionTerminalFailed, 5, 5, time.Now())
	service := NewExchangeExecutionService(nil, &map[string]*DbResource{
		EXCHANGE_RUN_TABLE_NAME: {connection: database},
	})
	tx := database.MustBegin()
	if err := service.Retry(referenceID, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var state string
	var attempts, maxAttempts int64
	if err := database.QueryRow(`select state, attempt_count, max_attempts from exchange_run`).
		Scan(&state, &attempts, &maxAttempts); err != nil {
		t.Fatal(err)
	}
	if state != exchangeExecutionPending || attempts != 5 || maxAttempts != 10 {
		t.Fatalf("retry state = %s/%d/%d, want pending/5/10", state, attempts, maxAttempts)
	}
}

func TestExpiredFinalLeaseBecomesTerminal(t *testing.T) {
	statementbuilder.InitialiseStatementBuilder("sqlite3")
	database := sqlx.MustOpen("sqlite3", "file:exchange-execution-terminal?mode=memory&cache=shared")
	database.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = database.Close() })
	database.MustExec(`create table exchange_run (
		id integer primary key autoincrement,
		state text not null,
		attempt_count integer not null,
		max_attempts integer not null,
		lease_token text,
		lease_expires_at timestamp,
		last_error_code text,
		last_error_summary text,
		completed_at timestamp,
		updated_at timestamp
	)`)
	now := time.Now().UTC()
	database.MustExec(`insert into exchange_run
		(state, attempt_count, max_attempts, lease_token, lease_expires_at)
		values (?, ?, ?, ?, ?)`, exchangeExecutionRunning, 5, 5, "abandoned", now.Add(-time.Minute))
	service := NewExchangeExecutionService(nil, &map[string]*DbResource{
		EXCHANGE_RUN_TABLE_NAME: {connection: database},
	})
	tx := database.MustBegin()
	if err := service.terminalizeExhaustedLeases(tx, now); err != nil {
		t.Fatal(err)
	}
	var state, code string
	if err := tx.QueryRow(`select state, last_error_code from exchange_run`).Scan(&state, &code); err != nil {
		t.Fatal(err)
	}
	if state != exchangeExecutionTerminalFailed || code != "lease_expired" {
		t.Fatalf("exhausted lease = %s/%s, want terminal_failed/lease_expired", state, code)
	}
	_ = tx.Rollback()
}

func TestJoinDeletionQueuesOnlyWhenExchangeActorCanReadTheLink(t *testing.T) {
	db, cruds, actor := newCanonicalMeteringDatabase(t)
	const join = "test_parent_parent_id_has_test_target_target_id"
	columns := []api2go.ColumnInfo{{ColumnName: "id"}, {ColumnName: "reference_id"}, {ColumnName: "permission"}}
	source := &DbResource{
		model:      api2go.NewApi2GoModel(join, columns, 0, nil),
		tableInfo:  &table_info.TableInfo{TableName: join, Columns: columns, IsJoinTable: true},
		connection: db, Cruds: cruds, AdministratorGroupId: cruds[USER_ACCOUNT_TABLE_NAME].AdministratorGroupId,
	}
	cruds[join] = source
	CRUD_MAP[join] = source
	t.Cleanup(func() { delete(CRUD_MAP, join) })

	// This database-layer fixture isolates the ownerless source and its
	// durable exchange configuration without executing an external target.
	exchangeRef := daptinid.DaptinReferenceId(uuid.New())
	db.MustExec(`create table test_parent_parent_id_has_test_target_target_id (
		id integer primary key, reference_id blob unique, permission integer)`)
	db.MustExec(`insert into data_exchange (name, reference_id, user_account_id, source_type, target_type,
		source_attributes, target_attributes, attributes, options, permission) values (?, ?, ?, 'self', 'rest', '{}', '{}', '{}', '{}', ?)`,
		"test join delete", exchangeRef[:], actor.UserId, auth.GuestRefer)
	exchange := ExchangeContract{
		Name: "test join delete", SourceType: "self", TargetType: "rest", ReferenceId: exchangeRef.String(),
		Attributes: map[string]interface{}{
			"name": join, "hook": "after", "methods": []interface{}{"delete"}, "event_handler": true,
		},
	}
	source.ms = &MiddlewareSet{AfterDelete: []DatabaseRequestInterceptor{
		NewExchangeMiddleware(&CmsConfig{ExchangeContracts: []ExchangeContract{exchange}}, &cruds),
	}}
	for _, grant := range []struct {
		permission auth.AuthPermission
		wantQueued int
	}{{auth.UserRead, 0}, {auth.GuestRead, 1}} {
		ref := daptinid.DaptinReferenceId(uuid.New())
		db.MustExec(`insert into test_parent_parent_id_has_test_target_target_id (reference_id, permission) values (?, ?)`, ref[:], grant.permission)
		tx := db.MustBegin()
		defer tx.Rollback()
		acl := GetObjectPermissionByReferenceIdWithTransaction(join, ref, tx)
		if grant.wantQueued == 0 && acl.CanRead(daptinid.NullReferenceId, nil, source.AdministratorGroupId) {
			t.Fatal("anonymous identity inherited a missing join owner’s grant")
		}
		req := httptest.NewRequest(http.MethodDelete, "/api/test_parent/relationships/test_target", nil)
		req = req.WithContext(context.WithValue(req.Context(), "user", actor))
		if _, err := source.deleteAfterAuthorizationWithTransaction(ref, api2go.Request{PlainRequest: req}, tx); err != nil {
			t.Fatal(err)
		}
		var queued int
		if err := tx.Get(&queued, `select count(*) from exchange_run where source_reference_id = ?`, ref[:]); err != nil {
			t.Fatal(err)
		}
		if queued != grant.wantQueued {
			t.Fatalf("join permission %d queued %d exchanges, want %d", grant.permission, queued, grant.wantQueued)
		}
		remaining, err := GetObjectByWhereClauseWithTransaction(join, tx, goqu.Ex{"reference_id": ref[:]})
		if err != nil || len(remaining) != 0 {
			t.Fatalf("unlink left rows %#v, error %v", remaining, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
}
