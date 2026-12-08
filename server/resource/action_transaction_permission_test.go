package resource

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/permission"
	"github.com/daptin/daptin/server/table_info"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	_ "github.com/mattn/go-sqlite3"
)

func TestPermissionLookupsShareCacheAndInvalidation(t *testing.T) {
	dm, cleanup := testOlric(t, "test-tx-permission-read")
	defer cleanup()
	restore := swapOlricCache(dm)
	defer restore()

	db, err := sqlx.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()

	for _, statement := range []string{
		`create table user_account (
			id integer primary key,
			reference_id blob not null unique,
			user_account_id integer,
			permission integer
		)`,
		`create table usergroup (
			id integer primary key,
			reference_id blob not null unique,
			permission integer
		)`,
		`create table user_account_user_account_id_has_usergroup_usergroup_id (
			id integer primary key,
			user_account_id integer,
			usergroup_id integer,
			reference_id blob,
			permission integer
		)`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("setup statement failed: %v", err)
		}
	}

	userRef := daptinid.DaptinReferenceId(uuid.New())
	if _, err := db.Exec(
		`insert into user_account (id, reference_id, user_account_id, permission) values (?, ?, ?, ?)`,
		1, userRef[:], 1, int64(auth.UserRefer),
	); err != nil {
		t.Fatalf("seed user account: %v", err)
	}

	cacheKey := "object-permission-user_account-" + userRef.String()
	if err := dm.Put(context.Background(), cacheKey, permission.PermissionInstance{
		Permission: auth.DEFAULT_PERMISSION,
	}); err != nil {
		t.Fatalf("seed stale permission cache: %v", err)
	}

	tx, err := db.Beginx()
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer tx.Rollback()

	crud := &DbResource{}
	cached := crud.GetRowPermissionWithTransaction(map[string]interface{}{
		"__type": "user_account", "reference_id": userRef,
	}, tx)
	if cached.Permission != auth.DEFAULT_PERMISSION {
		t.Fatalf("row lookup did not reuse canonical cache: %#v", cached)
	}
	InvalidateObjectPermissionCache("user_account", userRef)

	perm := GetObjectPermissionByReferenceIdWithTransaction("user_account", userRef, tx)
	if perm.Permission != auth.UserRefer {
		t.Fatalf("permission was not refreshed after invalidation: got %d, want %d", perm.Permission, auth.UserRefer)
	}
	if perm.UserId != userRef {
		t.Fatalf("owner was not refreshed after invalidation: got %s, want %s", perm.UserId, userRef)
	}
	fromRow := crud.GetRowPermissionWithTransaction(map[string]interface{}{
		"__type": "user_account", "reference_id": userRef,
		"permission": int64(auth.DEFAULT_PERMISSION),
	}, tx)
	fromMethod := crud.GetObjectPermissionByReferenceId("user_account", userRef, tx)
	for _, value := range []permission.PermissionInstance{fromRow, fromMethod} {
		if value.Permission != perm.Permission || value.UserId != perm.UserId {
			t.Fatalf("permission paths diverged: %#v vs %#v", value, perm)
		}
	}
	if _, err := dm.Get(context.Background(), "row-permission-user_account-"+userRef.String()); err == nil {
		t.Fatal("row lookup wrote a second permission entry")
	}

	groupRef := makeRefId()
	effective := auth.GuestPeek | auth.GroupRead
	persisted := effective | auth.UserCRUD | auth.UserExecute
	if _, err := tx.Exec(`insert into usergroup (id, reference_id, permission) values (?, ?, ?)`, 1, groupRef[:], int64(persisted)); err != nil {
		t.Fatal(err)
	}
	group := crud.GetRowPermissionWithTransaction(map[string]interface{}{
		"__type": "usergroup", "reference_id": makeRefId(),
		"relation_reference_id": groupRef, "permission": int64(auth.DEFAULT_PERMISSION),
	}, tx)
	if group.Permission != effective || len(group.UserGroupId) != 1 || group.UserGroupId[0].GroupReferenceId != groupRef {
		t.Fatalf("related group used join permissions instead of group permissions: %#v", group)
	}
	var stored auth.AuthPermission
	if err := tx.Get(&stored, "SELECT permission FROM usergroup WHERE id = 1"); err != nil || stored != persisted {
		t.Fatalf("loading group permissions changed the persisted mask: %d, %v", stored, err)
	}
	// With no transaction, this lookup must use the warmed cache.
	if cached := getRowPermissionByReference("usergroup", groupRef, nil, nil); cached.Permission != effective {
		t.Fatalf("effective group permission from cache = %d, want %d", cached.Permission, effective)
	}
}

func TestUpdateWithoutFiltersReturnsErrorWhenVersionMatchesNoRows(t *testing.T) {
	db, err := sqlx.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()

	if _, err := db.Exec(`create table widget (
		id integer primary key,
		reference_id blob not null unique,
		name text,
		permission integer,
		version integer,
		updated_at timestamp
	)`); err != nil {
		t.Fatalf("create widget table: %v", err)
	}

	ref := daptinid.DaptinReferenceId(uuid.New())
	if _, err := db.Exec(
		`insert into widget (id, reference_id, name, permission, version, updated_at) values (?, ?, ?, ?, ?, ?)`,
		1, ref[:], "old", int64(auth.DEFAULT_PERMISSION), 1, time.Now(),
	); err != nil {
		t.Fatalf("seed widget: %v", err)
	}

	columns := []api2go.ColumnInfo{
		{Name: "name", ColumnName: "name", ColumnType: "label"},
		{Name: "permission", ColumnName: "permission"},
		{Name: "reference_id", ColumnName: "reference_id"},
		{Name: "version", ColumnName: "version"},
		{Name: "updated_at", ColumnName: "updated_at"},
	}
	crud := &DbResource{
		model: api2go.NewApi2GoModel("widget", columns, int64(auth.DEFAULT_PERMISSION), nil),
		tableInfo: &table_info.TableInfo{
			TableName:         "widget",
			Columns:           columns,
			DefaultPermission: auth.DEFAULT_PERMISSION,
		},
		connection: db,
		ms:         &MiddlewareSet{},
		Cruds:      map[string]*DbResource{},
	}
	oldUserAccountCrud := CRUD_MAP[USER_ACCOUNT_TABLE_NAME]
	CRUD_MAP[USER_ACCOUNT_TABLE_NAME] = &DbResource{AdministratorGroupId: daptinid.DaptinReferenceId(uuid.New())}
	defer func() {
		if oldUserAccountCrud == nil {
			delete(CRUD_MAP, USER_ACCOUNT_TABLE_NAME)
			return
		}
		CRUD_MAP[USER_ACCOUNT_TABLE_NAME] = oldUserAccountCrud
	}()

	model := api2go.NewApi2GoModelWithData("widget", columns, int64(auth.DEFAULT_PERMISSION), nil, map[string]interface{}{
		"id":           int64(1),
		"reference_id": uuid.UUID(ref),
		"name":         "old",
		"permission":   int64(auth.DEFAULT_PERMISSION),
		"version":      int64(99),
	})
	model.SetAttributes(map[string]interface{}{
		"reference_id": ref.String(),
		"name":         "new",
		"permission":   int64(auth.DEFAULT_PERMISSION),
		"version":      int64(99),
	})

	req := api2go.Request{
		PlainRequest: (&http.Request{
			Method: http.MethodPatch,
			URL:    &url.URL{Path: "/widget"},
		}).WithContext(context.Background()),
	}
	tx, err := db.Beginx()
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer tx.Rollback()

	_, err = crud.UpdateWithoutFilters(model, req, tx)
	if err == nil {
		t.Fatalf("expected stale version update to fail")
	}
	if !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale version error = %v, want ErrVersionConflict", err)
	}
	wantError := fmt.Sprintf("failed to update widget [%s]: no rows matched current version", ref.String())
	if err.Error() != wantError {
		t.Fatalf("stale version error = %q, want %q", err.Error(), wantError)
	}
}
