package resource

import (
	"errors"
	"net/http"
	"testing"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/auth"
	"github.com/jmoiron/sqlx"
)

func TestRowAccessFieldsDistinguishNullFromOmittedFields(t *testing.T) {
	omitted := getRowAccessFields(nil, nil)
	explicit := getRowAccessFields(map[string]interface{}{"permission": nil, USER_ACCOUNT_ID_COLUMN: nil}, nil)
	if !explicit.permissionDiffers(omitted) || !explicit.ownerDiffers(omitted) {
		t.Fatal("explicit null access fields compared equal to omitted fields")
	}
}

func TestUpdateMiddlewareRejectsTemporaryAdministratorAccessChange(t *testing.T) {
	f := newRTCFixture(t)
	ref := f.room(t, f.admin)
	crud := f.cruds["rtc_room"]
	tx, err := f.db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	original, err := crud.GetReferenceIdToObjectWithTransaction("rtc_room", ref, tx)
	if err != nil {
		t.Fatal(err)
	}
	model := api2go.NewApi2GoModelWithData("rtc_room", nil, 0, nil, original)
	model.SetAttributes(map[string]interface{}{"permission": int64(auth.None)})
	elevated := *f.user
	elevated.Groups = auth.GroupPermissionList{{GroupReferenceId: crud.AdministratorGroupId}}
	crud.ms.BeforeUpdate = []DatabaseRequestInterceptor{
		&ObjectAccessPermissionChecker{},
		updateTestHook(func(map[string]interface{}) {
			t.Error("a hook ran after the object permission check denied the update")
		}),
	}
	_, err = crud.UpdateWithTransaction(model, rtcRequest(&elevated, http.MethodPatch, "rtc_room"), tx)
	var httpErr api2go.HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status() != http.StatusForbidden {
		t.Fatalf("update error = %v, want HTTP 403", err)
	}
}

func TestUpdateRejectsAccessChangesIntroducedByMiddleware(t *testing.T) {
	f := newRTCFixture(t)
	ref := f.room(t, f.admin)
	crud := f.cruds["rtc_room"]
	tx, err := f.db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	original, err := crud.GetReferenceIdToObjectWithTransaction("rtc_room", ref, tx)
	if err != nil {
		t.Fatal(err)
	}
	model := api2go.NewApi2GoModelWithData("rtc_room", nil, 0, nil, original)
	model.SetAttributes(map[string]interface{}{"name": "editor's change"})
	crud.ms.BeforeUpdate = []DatabaseRequestInterceptor{
		updateTestHook(func(row map[string]interface{}) { row["permission"] = int64(auth.None) }),
		updateTestHook(func(map[string]interface{}) { t.Error("a subsequent hook ran after the unauthorized ACL change") }),
	}
	_, err = crud.UpdateWithTransaction(model, rtcRequest(f.user, http.MethodPatch, "rtc_room"), tx)
	var httpErr api2go.HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status() != http.StatusForbidden {
		t.Fatalf("update error = %v, want HTTP 403", err)
	}
	stored, err := crud.GetReferenceIdToObjectWithTransaction("rtc_room", ref, tx)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"name", "permission", "version"} {
		if stored[key] != original[key] {
			t.Errorf("%s changed from %v to %v", key, original[key], stored[key])
		}
	}
}

type updateTestHook func(map[string]interface{})

func (updateTestHook) String() string { return "update test hook" }

func (hook updateTestHook) InterceptBefore(_ *DbResource, _ *api2go.Request, rows []map[string]interface{}, _ *sqlx.Tx) ([]map[string]interface{}, error) {
	hook(rows[0])
	return rows, nil
}

func (updateTestHook) InterceptAfter(_ *DbResource, _ *api2go.Request, rows []map[string]interface{}, _ *sqlx.Tx) ([]map[string]interface{}, error) {
	return rows, nil
}
