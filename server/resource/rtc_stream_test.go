package resource

import (
	"context"
	"testing"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
)

func TestRTCStreamsUsePersistedGrantsAndTransactionalControls(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	session, err := f.join(t, room, "streams", false)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	stream, err := f.service.streamControl(context.Background(), f.user, "rtc_session", "publish", daptinid.InterfaceToDIR(session.Reference), map[string]interface{}{"track_id": "camera", "kind": "video"}, tx)
	if err != nil {
		t.Fatal(err)
	}
	ref := daptinid.InterfaceToDIR(stream["reference_id"])
	// Public record projection and persisted bindings use the canonical reference helper.
	source, _, readErr := f.cruds["rtc_stream"].GetSingleRowByReferenceIdWithTransaction("rtc_stream", ref, nil, tx)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if daptinid.InterfaceToDIR(source["rtc_session_id"]) != daptinid.InterfaceToDIR(session.Reference) {
		t.Fatal("stream session reference was not preserved")
	}

	again, err := f.service.streamControl(context.Background(), f.user, "rtc_session", "publish", daptinid.InterfaceToDIR(session.Reference), map[string]interface{}{"track_id": "camera", "kind": "video"}, tx)
	if err != nil || daptinid.InterfaceToDIR(again["reference_id"]) != ref {
		t.Fatalf("publish retry: %v", err)
	}
	if _, err = f.service.streamControl(context.Background(), f.user, "rtc_session", "publish", daptinid.InterfaceToDIR(session.Reference), map[string]interface{}{"track_id": "camera", "kind": "audio"}, tx); err == nil {
		t.Fatal("track kind changed")
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	tx, err = f.db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	refs, err := GetLimitedReferenceIdByWhereClauseWithTransaction("rtc_stream", tx, 10)
	if err != nil || len(refs) != 0 {
		t.Fatalf("uncommitted stream survived: %v", err)
	}
	stream, err = f.service.streamControl(context.Background(), f.user, "rtc_session", "publish", daptinid.InterfaceToDIR(session.Reference), map[string]interface{}{"track_id": "camera", "kind": "video"}, tx)
	if err != nil {
		t.Fatal(err)
	}
	ref = daptinid.InterfaceToDIR(stream["reference_id"])

	roomModel := api2go.NewApi2GoModelWithData("rtc_room", nil, 0, nil, map[string]interface{}{"reference_id": room.String()})
	roomModel.SetAttributes(map[string]interface{}{"permission": int64(auth.UserRead | auth.UserPeek | auth.UserExecute | auth.UserUpdate)})
	if _, err = f.cruds["rtc_room"].UpdateWithTransaction(roomModel, rtcRequest(f.admin, "PATCH", "rtc_room"), tx); err != nil {
		t.Fatal(err)
	}
	if _, err = f.service.streamControl(context.Background(), f.user, "rtc_session", "publish", daptinid.InterfaceToDIR(session.Reference), map[string]interface{}{"track_id": "microphone", "kind": "audio"}, tx); err == nil {
		t.Fatal("room execute implicitly granted relation refer")
	}
	// An account created through the resource path is a distinct persisted actor.
	response, err := f.cruds["user_account"].CreateWithTransaction(api2go.NewApi2GoModelWithData("user_account", nil, 0, nil, map[string]interface{}{"name": "Viewer", "email": "rtc-viewer@test.local"}), rtcRequest(f.admin, "POST", "user_account"), tx)
	if err != nil {
		t.Fatal(err)
	}
	viewerRef := daptinid.InterfaceToDIR(response.Result().(api2go.Api2GoModel).GetID())
	viewer, err := f.service.user(&auth.SessionUser{UserReferenceId: viewerRef, Groups: f.admin.Groups}, tx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.service.stream(ref, viewer, tx); err == nil {
		t.Fatal("private stream accepted transient administrator groups")
	}
	model := api2go.NewApi2GoModelWithData("rtc_room", nil, 0, nil, map[string]interface{}{"reference_id": room.String()})
	model.SetAttributes(map[string]interface{}{"permission": int64(auth.UserCRUD | auth.UserExecute | auth.GuestExecute)})
	if _, err = f.cruds["rtc_room"].UpdateWithTransaction(model, rtcRequest(f.admin, "PATCH", "rtc_room"), tx); err != nil {
		t.Fatal(err)
	}
	model = api2go.NewApi2GoModelWithData("rtc_stream", nil, 0, nil, stream)
	model.SetAttributes(map[string]interface{}{"permission": int64(auth.UserCRUD | auth.UserExecute | auth.GuestRead | auth.GuestRefer)})
	if _, err = f.cruds["rtc_stream"].UpdateWithTransaction(model, rtcRequest(f.admin, "PATCH", "rtc_stream"), tx); err != nil {
		t.Fatal(err)
	}
	if _, err = f.service.stream(ref, viewer, tx); err != nil {
		t.Fatal(err)
	}
	model = api2go.NewApi2GoModelWithData("rtc_stream", nil, 0, nil, map[string]interface{}{"reference_id": ref.String()})
	model.SetAttributes(map[string]interface{}{"permission": int64(auth.UserCRUD | auth.UserExecute)})
	if _, err = f.cruds["rtc_stream"].UpdateWithTransaction(model, rtcRequest(f.admin, "PATCH", "rtc_stream"), tx); err != nil {
		t.Fatal(err)
	}
	if _, err = f.service.stream(ref, viewer, tx); err == nil {
		t.Fatal("revoked stream remained readable")
	}
	if _, err = f.service.streamControl(context.Background(), viewer, "rtc_stream", "mute", ref, nil, tx); err == nil {
		t.Fatal("viewer muted another publisher")
	}
}
