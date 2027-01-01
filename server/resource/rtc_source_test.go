package resource

import (
	"context"
	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"testing"
)

func TestRTCSourceAccessAndBindingUsePersistedResources(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	tx, _ := f.db.Beginx()
	result, e := f.cruds["rtc_src"].CreateWithTransaction(api2go.NewApi2GoModelWithData("rtc_src", nil, 0, nil, map[string]interface{}{"name": "camera", "source_key": "camera", "rtc_room_id": room.String(), "enable": true}), rtcRequest(f.user, "POST", "rtc_src"), tx)
	if e != nil {
		t.Fatal(e)
	}
	ref := daptinid.InterfaceToDIR(result.Result().(api2go.Api2GoModel).GetID())
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	source, e := f.service.Source(context.Background(), ref.String(), f.user)
	if e != nil || source.Room != room.String() {
		t.Fatalf("source %v %v", source, e)
	}
	session, e := f.join(t, room, "source-session", false)
	if e != nil {
		t.Fatal(e)
	}
	tx, _ = f.db.Beginx()
	row, e := f.service.row("rtc_session", daptinid.InterfaceToDIR(session.Reference), tx)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.service.write(context.Background(), f.user, row, map[string]interface{}{"rtc_src_id": ref.String(), "source_key": "camera"}, tx); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	f.service.ConfigureSources(map[string]string{"camera": "video"})
	pending, e := f.service.PendingSources(context.Background())
	if e != nil || len(pending) != 1 || pending[0] != session.Reference {
		t.Fatalf("committed source reconciliation %v %v", pending, e)
	}
	if _, e = f.service.Authorize(context.Background(), session.Reference, f.user); e != nil {
		t.Fatal(e)
	}
	tx, _ = f.db.Beginx()
	model := api2go.NewApi2GoModelWithData("rtc_src", nil, 0, nil, map[string]interface{}{"reference_id": ref.String()})
	model.SetAttributes(map[string]interface{}{"source_key": "other-camera"})
	if _, e = f.cruds["rtc_src"].UpdateWithTransaction(model, rtcRequest(f.admin, "PATCH", "rtc_src"), tx); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	if _, e = f.service.Authorize(context.Background(), session.Reference, f.user); e == nil {
		t.Fatal("changed source binding authorized stale capture")
	}
	tx, _ = f.db.Beginx()
	model.SetAttributes(map[string]interface{}{"source_key": "camera", "permission": int64(auth.None)})
	if _, e = f.cruds["rtc_src"].UpdateWithTransaction(model, rtcRequest(f.admin, "PATCH", "rtc_src"), tx); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	if _, e = f.service.Authorize(context.Background(), session.Reference, f.user); e == nil {
		t.Fatal("revoked source grants authorized capture")
	}
}

func TestRTCDetachedSourceCannotBecomeAnOrdinarySession(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	session, e := f.join(t, room, "detached-source", false)
	if e != nil {
		t.Fatal(e)
	}
	tx, _ := f.db.Beginx()
	row, e := f.service.row("rtc_session", daptinid.InterfaceToDIR(session.Reference), tx)
	if e != nil {
		t.Fatal(e)
	}
	// A cleared source relationship retains the protected admission binding.
	if _, e = f.service.write(context.Background(), f.user, row, map[string]interface{}{"source_key": "camera"}, tx); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	if _, e = f.service.Authorize(context.Background(), session.Reference, f.user); e == nil {
		t.Fatal("detached source retained ordinary session authority")
	}
}
