package resource

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/statementbuilder"
	"github.com/daptin/daptin/server/table_info"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

func TestOAuthHashTokenIsStableSHA256Hex(t *testing.T) {
	got := OAuthHashToken("test-token")
	want := "4c5dc9b7708905f77f5e5d16316b5dfb425e68cb326dcd55a860e90a7707031e"
	if got != want {
		t.Fatalf("unexpected token hash: got %s want %s", got, want)
	}
}

func TestOAuthPKCES256(t *testing.T) {
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	want := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	if got := OAuthPKCES256(verifier); got != want {
		t.Fatalf("unexpected PKCE challenge: got %s want %s", got, want)
	}
}

func TestValidatePKCES256(t *testing.T) {
	row := map[string]interface{}{
		"code_challenge":        "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM",
		"code_challenge_method": "S256",
	}
	if err := validatePKCE(row, "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"); err != nil {
		t.Fatalf("expected verifier to pass: %v", err)
	}
	if err := validatePKCE(row, "wrong"); err == nil {
		t.Fatalf("expected wrong verifier to fail")
	}
}

func TestOAuthRowBelongsToAppFailsClosedOnInvalidNumericIdentity(t *testing.T) {
	provider := &OAuthProvider{}
	tests := []struct {
		name string
		row  map[string]interface{}
		app  map[string]interface{}
		want bool
	}{
		{name: "equal", row: map[string]interface{}{"oauth_app_id": int64(7)}, app: map[string]interface{}{"id": int64(7)}, want: true},
		{name: "equal string", row: map[string]interface{}{"oauth_app_id": "7"}, app: map[string]interface{}{"id": int64(7)}, want: true},
		{name: "different", row: map[string]interface{}{"oauth_app_id": int64(7)}, app: map[string]interface{}{"id": int64(8)}},
		{name: "missing", row: map[string]interface{}{}, app: map[string]interface{}{}},
		{name: "zero", row: map[string]interface{}{"oauth_app_id": int64(0)}, app: map[string]interface{}{"id": int64(0)}},
		{name: "malformed row", row: map[string]interface{}{"oauth_app_id": "invalid"}, app: map[string]interface{}{"id": int64(7)}},
		{name: "malformed app", row: map[string]interface{}{"oauth_app_id": int64(7)}, app: map[string]interface{}{"id": "invalid"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := provider.RowBelongsToApp(test.row, test.app); got != test.want {
				t.Fatalf("RowBelongsToApp() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestOAuthSingleUseGrantTransactions(t *testing.T) {
	for _, driver := range []string{"sqlite3", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			provider, begin, app, user := newOAuthGrantTestProvider(t, driver)
			const redirect = "https://client.example.test/callback"
			const verifier = "fixture-code-verifier"

			for _, grant := range []struct {
				table, column, hashColumn string
				issue                     func(*sqlx.Tx) (string, error)
				exchange                  func(string, map[string]interface{}, string, *sqlx.Tx) (*OAuthIssuedToken, error)
			}{
				{
					table: "oauth_code", column: "used_at", hashColumn: "code_hash",
					issue: func(tx *sqlx.Tx) (string, error) {
						return provider.CreateCode(user, app, redirect, "profile", OAuthPKCES256(verifier), "S256", "", tx)
					},
					exchange: func(value string, client map[string]interface{}, proof string, tx *sqlx.Tx) (*OAuthIssuedToken, error) {
						token, _, _, err := provider.ExchangeCode(client, value, redirect, proof, tx)
						return token, err
					},
				},
				{
					table: "oauth_refresh", column: "revoked_at", hashColumn: "token_hash",
					issue: func(tx *sqlx.Tx) (string, error) {
						token, err := provider.createTokenPair(user, app, "profile", tx)
						if err != nil {
							return "", err
						}
						return token.RefreshToken, nil
					},
					exchange: func(value string, client map[string]interface{}, _ string, tx *sqlx.Tx) (*OAuthIssuedToken, error) {
						token, _, err := provider.Refresh(client, value, tx)
						return token, err
					},
				},
			} {
				t.Run(grant.table, func(t *testing.T) {
					seed := begin(t)
					value, err := grant.issue(seed)
					if err != nil {
						t.Fatal(err)
					}
					var id int64
					if err := seed.Get(&id, seed.Rebind("SELECT id FROM "+grant.table+" WHERE "+grant.hashColumn+" = ?"), OAuthHashToken(value)); err != nil {
						t.Fatal(err)
					}
					var accessBefore, refreshBefore int
					if err := seed.Get(&accessBefore, "SELECT COUNT(*) FROM oauth_access"); err != nil {
						t.Fatal(err)
					}
					if err := seed.Get(&refreshBefore, "SELECT COUNT(*) FROM oauth_refresh"); err != nil {
						t.Fatal(err)
					}
					if err = seed.Commit(); err != nil {
						t.Fatal(err)
					}
					wrongApp := map[string]interface{}{"id": int64(2)}
					wrongAppTx := begin(t)
					if token, err := grant.exchange(value, wrongApp, verifier, wrongAppTx); err == nil || token != nil {
						t.Fatal("grant accepted for a different app")
					}
					if err = wrongAppTx.Rollback(); err != nil {
						t.Fatal(err)
					}
					if grant.table == "oauth_code" {
						badProof := begin(t)
						if token, err := grant.exchange(value, app, "invalid", badProof); err == nil || token != nil {
							t.Fatal("code accepted without matching PKCE")
						}
						if err = badProof.Rollback(); err != nil {
							t.Fatal(err)
						}
					}

					// The constraint rejects replacement refresh-token inserts, after
					// the grant claim and access-token insert have both succeeded.
					failed := begin(t)
					if _, err := failed.Exec(failed.Rebind("UPDATE "+grant.table+" SET scope = 'reject-insert', expires_at = ? WHERE id = ?"),
						time.Now().Add(time.Minute).Unix(), id); err != nil {
						t.Fatal(err)
					}
					if token, err := grant.exchange(value, app, verifier, failed); err == nil || token != nil || !strings.Contains(err.Error(), "oauth_test_refresh_scope") {
						t.Fatalf("expected replacement insert failure, got %v", err)
					}
					if err = failed.Rollback(); err != nil {
						t.Fatal(err)
					}

					success := begin(t)
					token, err := grant.exchange(value, app, verifier, success)
					if err != nil || token == nil || token.AccessToken == "" || token.RefreshToken == "" {
						t.Fatalf("a rolled-back claim should still be usable: %v", err)
					}
					var after int
					if err = success.Get(&after, "SELECT COUNT(*) FROM oauth_access"); err != nil || after != accessBefore+1 {
						t.Fatalf("replacement access-token count = %d, want %d: %v", after, accessBefore+1, err)
					}
					if err = success.Get(&after, "SELECT COUNT(*) FROM oauth_refresh"); err != nil || after != refreshBefore+1 {
						t.Fatalf("replacement refresh-token count = %d, want %d: %v", after, refreshBefore+1, err)
					}
					if err = success.Commit(); err != nil {
						t.Fatal(err)
					}

					used := begin(t)
					if token, err := grant.exchange(value, app, verifier, used); err == nil || token != nil {
						t.Fatal("committed grant was accepted again")
					}
					if err = used.Rollback(); err != nil {
						t.Fatal(err)
					}

					// Exercise the write guard itself with two independent transactions.
					// The zero timestamp is an eligible legacy value.
					seed = begin(t)
					if _, err := seed.Exec(seed.Rebind("UPDATE "+grant.table+" SET "+grant.column+" = 0, expires_at = 0 WHERE id = ?"), id); err != nil {
						t.Fatal(err)
					}
					row := map[string]interface{}{"id": id}
					if err := claimOAuthGrant(grant.table, grant.column, row, app, seed); err == nil {
						t.Fatal("expired grant was claimed")
					}
					if _, err := seed.Exec(seed.Rebind("UPDATE "+grant.table+" SET expires_at = ? WHERE id = ?"), time.Now().Add(time.Minute).Unix(), id); err != nil {
						t.Fatal(err)
					}
					if err := claimOAuthGrant(grant.table, grant.column, row, wrongApp, seed); err == nil {
						t.Fatal("grant was claimed for a different app")
					}
					if err = seed.Commit(); err != nil {
						t.Fatal(err)
					}

					first, second := begin(t), begin(t)
					if err := claimOAuthGrant(grant.table, grant.column, row, app, first); err != nil {
						t.Fatal(err)
					}
					done := make(chan error, 1)
					started := make(chan struct{})
					go func() {
						close(started)
						done <- claimOAuthGrant(grant.table, grant.column, row, app, second)
					}()
					<-started
					if err := first.Commit(); err != nil {
						t.Fatal(err)
					}
					if err := <-done; err == nil || err.Error() != "invalid grant" {
						t.Fatalf("second claim = %v, want invalid grant", err)
					}
				})
			}
		})
	}
}

func newOAuthGrantTestProvider(t *testing.T, driver string) (*OAuthProvider, func(*testing.T) *sqlx.Tx, map[string]interface{}, *auth.SessionUser) {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "oauth.db") + "?_busy_timeout=5000&_journal_mode=WAL"
	var schema string
	identity, reference := "INTEGER PRIMARY KEY", "BLOB"
	if driver == "postgres" {
		dsn = os.Getenv("DAPTIN_TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("set DAPTIN_TEST_POSTGRES_DSN to run the PostgreSQL OAuth transaction test")
		}
		schema = "oauth_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		identity, reference = "BIGSERIAL PRIMARY KEY", "BYTEA"
	}
	db, err := sqlx.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	original := statementbuilder.Squirrel
	statementbuilder.InitialiseStatementBuilder(driver)
	t.Cleanup(func() { statementbuilder.Squirrel = original })
	if schema != "" {
		if _, err = db.Exec("CREATE SCHEMA " + schema); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := db.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
				t.Error(err)
			}
		})
	}
	begin := func(t *testing.T) *sqlx.Tx {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		t.Cleanup(cancel)
		tx, err := db.BeginTxx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { tx.Rollback() })
		if schema != "" {
			if _, err = tx.Exec("SET LOCAL search_path TO " + schema); err != nil {
				t.Fatal(err)
			}
		}
		return tx
	}
	tx := begin(t)
	common := fmt.Sprintf("id %s, reference_id %s, permission BIGINT, created_at TIMESTAMP, updated_at TIMESTAMP", identity, reference)
	grantFields := ", oauth_app_id BIGINT, user_account_id BIGINT, scope TEXT, expires_at BIGINT"
	for _, query := range []string{
		"CREATE TABLE oauth_app (id BIGINT PRIMARY KEY)",
		"CREATE TABLE user_account (id BIGINT PRIMARY KEY, reference_id " + reference + ")",
		"CREATE TABLE usergroup (id BIGINT PRIMARY KEY, reference_id " + reference + ")",
		"CREATE TABLE user_account_user_account_id_has_usergroup_usergroup_id (user_account_id BIGINT, usergroup_id BIGINT, reference_id " + reference + ", permission BIGINT)",
		"CREATE TABLE oauth_code (" + common + grantFields + ", code_hash TEXT, used_at BIGINT, redirect_uri TEXT, code_challenge TEXT, code_challenge_method TEXT, nonce TEXT)",
		"CREATE TABLE oauth_access (" + common + grantFields + ", token_hash TEXT, token_type TEXT)",
		fmt.Sprintf("CREATE TABLE oauth_refresh (%s%s, token_hash TEXT, revoked_at BIGINT, CONSTRAINT oauth_test_refresh_scope CHECK (scope <> 'reject-insert' OR expires_at < %d))",
			common, grantFields, time.Now().Add(time.Hour).Unix()),
	} {
		if _, err := tx.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	ref := daptinid.DaptinReferenceId(uuid.New())
	if _, err = tx.Exec(tx.Rebind("INSERT INTO user_account (id, reference_id) VALUES (?, ?)"), 1, ref[:]); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}

	cruds := make(map[string]*DbResource)
	owner := api2go.ColumnInfo{ColumnName: "user_account_id", IsForeignKey: true,
		ForeignKeyData: api2go.ForeignKeyData{DataSource: "self", Namespace: USER_ACCOUNT_TABLE_NAME}}
	for _, name := range []string{USER_ACCOUNT_TABLE_NAME, "oauth_code", "oauth_refresh"} {
		columns := []api2go.ColumnInfo{owner}
		cruds[name] = &DbResource{
			model: api2go.NewApi2GoModel(name, columns, 0, nil), Cruds: cruds,
			tableInfo: &table_info.TableInfo{TableName: name, Columns: columns},
		}
	}
	return NewOAuthProvider(cruds, nil), begin, map[string]interface{}{"id": int64(1)}, &auth.SessionUser{UserId: 1, UserReferenceId: ref}
}
