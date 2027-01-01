package resource

import (
	"context"
	"testing"
	"time"
)

func TestRTCNativeRelayQuotaAndRecoveryUseGenericMetering(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	f.service.ConfigureNativeRelay(true)
	session, err := f.join(t, room, "relay-usage", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.service.Claim(context.Background(), session.Reference, f.user); err != nil {
		t.Fatal(err)
	}
	if err = f.service.Checkpoint(context.Background(), session.Reference, f.user, time.Time{}, 10, 20); err != nil {
		t.Fatal(err)
	}
	// Reconciliation keeps measured relay usage even if no media connected.
	if err = f.service.Finish(context.Background(), session.Reference, "abandoned", time.Time{}, 0, 0); err != nil {
		t.Fatal(err)
	}
	tx, _ := f.db.Beginx()
	defer tx.Rollback()
	rows, err := GetLimitedOrderedRowsWithTransaction("api_usage", []string{"state", "measures"}, "id", tx, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("usage %v %v", rows, err)
	}
	measures, err := rtcObject(rows[0]["measures"])
	if err != nil || rows[0]["state"] != "completed" || measures["rtc_relay_bytes"] != float64(20) {
		t.Fatalf("relay settlement %v %v", rows, err)
	}
}

func TestRTCNativeRelayQuotaDeniesBeforeAdmission(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	f.service.ConfigureNativeRelay(true)
	insertMeteringPlanAndMember(t, f.cruds, f.user, time.Now().Add(-time.Minute), `[{"metric":"rtc_relay_bytes","window":"day","maximum":1,"mode":"hard"}]`)
	if _, err := f.join(t, room, "relay-denied", false); err == nil {
		t.Fatal("native relay quota was bypassed")
	}
	tx, _ := f.db.Beginx()
	defer tx.Rollback()
	refs, err := GetLimitedReferenceIdByWhereClauseWithTransaction("rtc_session", tx, 1)
	if err != nil || len(refs) != 0 {
		t.Fatalf("quota denial admitted work %v %v", refs, err)
	}
}
