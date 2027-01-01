package resource

import (
	"context"
	daptinid "github.com/daptin/daptin/server/id"
	"testing"
	"time"
)

func TestRTCConsentAndDirectMeteringAreResourceBacked(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	f.service.ConfigureDirectRooms([]string{room.String()})
	first, e := f.join(t, room, "first", false)
	if e != nil {
		t.Fatal(e)
	}
	second, e := f.join(t, room, "second", false)
	if e != nil {
		t.Fatal(e)
	}
	if first.Topology != "p2p" {
		t.Fatal("backend selection not recorded")
	}
	ctx := context.Background()
	a, b := daptinid.InterfaceToDIR(first.Reference), daptinid.InterfaceToDIR(second.Reference)
	control := func(source, target daptinid.DaptinReferenceId, op string) {
		t.Helper()
		tx, _ := f.db.Beginx()
		defer tx.Rollback()
		if _, e := f.service.peerControl(ctx, source, f.user, op, map[string]interface{}{"target_id": target.String()}, tx); e != nil {
			t.Fatal(e)
		}
		if e := tx.Commit(); e != nil {
			t.Fatal(e)
		}
	}
	control(a, b, "connect")
	if _, e = f.service.PeerTarget(ctx, first.Reference, second.Reference, f.user); e == nil {
		t.Fatal("unilateral consent relayed signaling")
	}
	control(b, a, "connect")
	if _, e = f.service.PeerTarget(ctx, first.Reference, second.Reference, f.user); e != nil {
		t.Fatal(e)
	}
	tx, _ := f.db.Beginx()
	if _, e = f.service.streamControl(ctx, f.user, "rtc_session", "publish", a, map[string]interface{}{"track_id": "camera", "kind": "video"}, tx); e == nil {
		t.Fatal("P2P admitted server media")
	}
	_ = tx.Rollback()
	control(b, a, "disconnect")
	if _, e = f.service.PeerTarget(ctx, first.Reference, second.Reference, f.user); e == nil {
		t.Fatal("withdrawn consent kept signaling")
	}
	if e = f.service.Finish(ctx, first.Reference, "done", first.Deadline.Add(-f.service.duration), 123, 0); e != nil {
		t.Fatal(e)
	}
	tx, _ = f.db.Beginx()
	defer tx.Rollback()
	rows, e := GetLimitedOrderedRowsWithTransaction("api_usage", []string{"reserved_measures", "measures", "user_account_id"}, "id", tx, 10)
	if e != nil {
		t.Fatal(e)
	}
	found := false
	for _, row := range rows {
		values, e := rtcObject(row["reserved_measures"])
		if e != nil {
			t.Fatal(e)
		}
		if _, ok := values["rtc_signaling_seconds"]; ok {
			found = true
		}
	}
	if !found {
		t.Fatal("direct admission mislabeled as server media usage")
	}
	// A transient administrator cannot manage another account's session.
	if _, e = f.service.peerControl(ctx, a, f.admin, "share", map[string]interface{}{}, tx); e == nil {
		t.Fatal("transient privilege replaced the session account")
	}
}

func TestRTCDirectSignalingQuotaDeniesAdmission(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	f.service.ConfigureDirectRooms([]string{room.String()})
	insertMeteringPlanAndMember(t, f.cruds, f.user, time.Now().Add(-time.Minute), `[{"metric":"rtc_signaling_seconds","window":"day","maximum":1,"mode":"hard"}]`)
	if _, e := f.join(t, room, "direct-over-budget", false); e == nil {
		t.Fatal("direct signaling exceeded its database quota")
	}
	tx, _ := f.db.Beginx()
	defer tx.Rollback()
	refs, e := GetLimitedReferenceIdByWhereClauseWithTransaction("rtc_session", tx, 10)
	if e != nil || len(refs) != 0 {
		t.Fatalf("quota denial admitted sessions %v %v", refs, e)
	}
}
