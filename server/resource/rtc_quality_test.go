package resource

import (
	"context"
	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"testing"
)

func TestRTCEncodingValidation(t *testing.T) {
	for _, raw := range []string{`[{"rid":"l","max_bitrate":100000}] garbage`, `[{"rid":"l","max_bitrate":100000,"mode":1}]`, `[{"rid":"l","max_bitrate":100000},{"rid":"l","max_bitrate":200000}]`, `[{"rid":"l","max_bitrate":200000},{"rid":"h","max_bitrate":100000}]`, `[{"rid":"../h","max_bitrate":200000}]`, `[{"rid":"h","max_bitrate":0}]`} {
		if _, e := rtcEncodings(raw); e == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}
func TestRTCQualityRequiresPersistedSubscriptionAndSourceGrants(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	session, e := f.join(t, room, "quality", false)
	if e != nil {
		t.Fatal(e)
	}
	tx, e := f.db.Beginx()
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	ctx := context.Background()
	ref := daptinid.InterfaceToDIR(session.Reference)
	stream, e := f.service.streamControl(ctx, f.user, "rtc_session", "publish", ref, map[string]interface{}{"track_id": "video", "kind": "video", "encodings": `[{"rid":"l","max_bitrate":100000},{"rid":"h","max_bitrate":1000000}]`}, tx)
	if e != nil {
		t.Fatal(e)
	}
	streamRef := daptinid.InterfaceToDIR(stream["reference_id"])
	sub, e := f.service.streamControl(ctx, f.user, "rtc_session", "subscribe", ref, map[string]interface{}{"stream_id": streamRef.String()}, tx)
	if e != nil {
		t.Fatal(e)
	}
	subRef := daptinid.InterfaceToDIR(sub["reference_id"])
	values := map[string]interface{}{"max_bitrate": int64(150000), "max_rid": "l"}
	if _, e = f.service.qualityControl(ctx, f.user, subRef, values, tx); e != nil {
		t.Fatal(e)
	}
	if _, e = f.service.qualityControl(ctx, f.admin, subRef, values, tx); e == nil {
		t.Fatal("administrator implicitly controlled another user's session")
	}
	for _, bad := range []map[string]interface{}{{"max_bitrate": int64(1)}, {"max_bitrate": 150000.5}, {"max_bitrate": int64(150000), "max_rid": "unknown"}} {
		if _, e = f.service.qualityControl(ctx, f.user, subRef, bad, tx); e == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	model := api2go.NewApi2GoModelWithData("world", nil, 0, nil, map[string]interface{}{"reference_id": f.cruds["rtc_sub"].worldReferenceID.String()})
	model.SetAttributes(map[string]interface{}{"permission": int64(auth.UserRead | auth.UserUpdate)})
	if _, e = f.cruds["world"].UpdateWithTransaction(model, rtcRequest(f.admin, "PATCH", "world"), tx); e != nil {
		t.Fatal(e)
	}
	if _, e = f.service.qualityControl(ctx, f.user, subRef, values, tx); e == nil {
		t.Fatal("revoked execute grant ignored")
	}
	current, e := f.service.row("rtc_sub", subRef, tx)
	if e != nil {
		t.Fatal(e)
	}
	n, _ := ResourceRowInt64(current["max_bitrate"])
	if n != 150000 || current["max_rid"] != "l" {
		t.Fatal("denial changed quality")
	}
}
