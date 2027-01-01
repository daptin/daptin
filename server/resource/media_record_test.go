package resource

import (
	"context"
	"testing"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
)

func TestRecordingRequiresPerStreamOperationGrants(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	session, err := f.join(t, room, "record-grants", false)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	store := NewMediaStore(f.cruds)
	if err = store.RecordingStorage(); err == nil {
		t.Fatal("recording started without configured artifact storage")
	}
	refs := map[string]daptinid.DaptinReferenceId{}
	for _, kind := range []string{"audio", "video"} {
		row, err := f.service.streamControl(context.Background(), f.user, "rtc_session", "publish", daptinid.InterfaceToDIR(session.Reference), map[string]interface{}{"track_id": kind, "kind": kind}, tx)
		if err != nil {
			t.Fatal(err)
		}
		refs[kind] = daptinid.InterfaceToDIR(row["reference_id"])
	}
	sources, err := store.RecordingSources(daptinid.InterfaceToDIR(session.Reference), f.user, tx)
	if err != nil || daptinid.InterfaceToDIR(sources["video_id"]) != refs["video"] {
		t.Fatalf("sources: %+v %v", sources, err)
	}
	model := api2go.NewApi2GoModelWithData("rtc_stream", nil, 0, nil, map[string]interface{}{"reference_id": refs["video"].String()})
	model.SetAttributes(map[string]interface{}{"permission": int64(auth.UserCRUD)})
	if _, err = f.cruds["rtc_stream"].UpdateWithTransaction(model, rtcRequest(f.admin, "PATCH", "rtc_stream"), tx); err != nil {
		t.Fatal(err)
	}
	if _, err = store.RecordingSources(daptinid.InterfaceToDIR(session.Reference), f.user, tx); err == nil {
		t.Fatal("readable publication implicitly consented to recording")
	}
}
func TestRecordingGenericQuotaDeniesBeforeJobCommit(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	session, err := f.join(t, room, "record-quota", false)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	model := api2go.NewApi2GoModelWithData("world", nil, 0, nil, map[string]interface{}{"reference_id": f.cruds["media_job"].worldReferenceID.String()})
	model.SetAttributes(map[string]interface{}{"permission": int64(auth.GuestCRUD | auth.GuestExecute)})
	if _, err = f.cruds["world"].UpdateWithTransaction(model, rtcRequest(f.admin, "PATCH", "world"), tx); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	insertMeteringPlanAndMember(t, f.cruds, f.user, time.Now().Add(-time.Minute), `[{"metric":"record_seconds","window":"day","maximum":1,"mode":"hard"}]`)
	tx, err = f.db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	store := NewMediaStore(f.cruds)
	row, err := store.Create(context.Background(), f.user, "rtc_session", daptinid.InterfaceToDIR(session.Reference), 1, "record", "quota", map[string]interface{}{"record_seconds": 2}, tx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.AdmitRecording(context.Background(), f.user, row, map[string]interface{}{}, 2, tx); err == nil {
		t.Fatal("recording exceeded its database-backed quota")
	}
	_ = tx.Rollback()
	tx, err = f.db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	refs, err := GetLimitedReferenceIdByWhereClauseWithTransaction("media_job", tx, 1)
	if err != nil || len(refs) != 0 {
		t.Fatalf("denied job survived rollback: %v %v", refs, err)
	}
}
