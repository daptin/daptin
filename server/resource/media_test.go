package resource

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
)

func TestMediaJobsUseResourcePermissionsOwnershipAndIdempotency(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	session, err := f.join(t, room, "capture-source", false)
	if err != nil {
		t.Fatal(err)
	}
	store := NewMediaStore(f.cruds)
	tx, err := f.db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// Backend setup grants job-table creation; row execution fields remain guarded.
	world := f.cruds["media_job"].worldReferenceID
	model := api2go.NewApi2GoModelWithData("world", nil, 0, nil, map[string]interface{}{"reference_id": world.String()})
	model.SetAttributes(map[string]interface{}{"permission": int64(auth.GuestCreate | auth.GuestPeek | auth.GuestRead | auth.GuestExecute)})
	if _, err = f.cruds["world"].UpdateWithTransaction(model, rtcRequest(f.admin, "PATCH", "world"), tx); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, err = f.db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	user, err := store.User(f.user, tx)
	if err != nil {
		t.Fatal(err)
	}
	ref := daptinid.InterfaceToDIR(session.Reference)
	job, err := store.Create(context.Background(), user, "rtc_session", ref, 1, "snapshot", "same-request", map[string]interface{}{}, tx)
	if err != nil {
		t.Fatal(err)
	}
	duplicate, err := store.Create(context.Background(), user, "rtc_session", ref, 1, "snapshot", "same-request", map[string]interface{}{}, tx)
	if err != nil {
		t.Fatal(err)
	}
	if daptinid.InterfaceToDIR(job["reference_id"]) != daptinid.InterfaceToDIR(duplicate["reference_id"]) {
		t.Fatal("duplicate evidence job")
	}
	if daptinid.InterfaceToDIR(job["user_account_id"]) != user.UserReferenceId {
		t.Fatal("evidence owner changed")
	}
	_, err = store.Create(context.Background(), user, "rtc_session", ref, 2, "snapshot", "same-request", map[string]interface{}{}, tx)
	if err == nil {
		t.Fatal("changed source version reused request")
	}

	if _, err = store.Update(context.Background(), user, job, map[string]interface{}{"state": "cancelled"}, tx); err != nil {
		t.Fatal(err)
	}
	if _, err = store.Update(context.Background(), user, job, map[string]interface{}{"state": "completed"}, tx); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale completion overwrote cancellation: %v", err)
	}
	guard := &MediaJobMiddleware{}
	req := rtcRequest(f.admin, "DELETE", "media_job")
	req.PlainRequest = f.cruds["media_job"].relationshipMutationRequest(req.PlainRequest)
	if _, err = guard.InterceptBefore(f.cruds["media_job"], &req, nil, tx); err == nil {
		t.Fatal("relationship deletion changed immutable media source")
	}
	_, err = f.cruds["media_job"].CreateWithTransaction(api2go.NewApi2GoModelWithData("media_job", nil, 0, nil, map[string]interface{}{"state": "completed", "operation": "observe"}), rtcRequest(f.admin, http.MethodPost, "media_job"), tx)
	if err == nil {
		t.Fatal("trusted action elevation forged job state")
	}
}
func TestMediaSourceDeniedBeforeReadingAssetOrInferring(t *testing.T) {
	f := newRTCFixture(t)
	store := NewMediaStore(f.cruds)
	tx, err := f.db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	response, err := f.cruds["document"].CreateWithTransaction(api2go.NewApi2GoModelWithData("document", nil, 0, nil, map[string]interface{}{"permission": int64(auth.UserRead | auth.UserRefer), "document_name": "private.wav", "document_path": "", "document_extension": "wav", "mime_type": "audio/wav", "document_content": []interface{}{}}), rtcRequest(f.admin, http.MethodPost, "document"), tx)
	if err != nil {
		t.Fatal(err)
	}
	ref := daptinid.InterfaceToDIR(response.Result().(api2go.Api2GoModel).GetID())
	model := response.Result().(api2go.Api2GoModel)
	model.SetAttributes(map[string]interface{}{"permission": int64(auth.UserRead | auth.UserRefer)})
	if _, err = f.cruds["document"].UpdateWithTransaction(model, rtcRequest(f.admin, http.MethodPatch, "document"), tx); err != nil {
		t.Fatal(err)
	}
	elevated := *f.user
	elevated.Groups = f.admin.Groups
	current, err := store.User(&elevated, tx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Read("document", ref, current, tx); err == nil {
		t.Fatalf("temporary administrator groups read source: current=%+v admin=%+v permission=%+v", current, f.admin, f.cruds["document"].GetObjectPermissionByReferenceId("document", ref, tx))
	}
	if err = store.Model("not-configured", current, tx); err == nil {
		t.Fatal("missing media model allowed")
	}
}
