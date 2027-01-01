package resource

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	daptinid "github.com/daptin/daptin/server/id"
	"github.com/doug-martin/goqu/v9"
)

func TestRTCQuotaMeasuresDenyBeforeOwnership(t *testing.T) {
	for _, metric := range []string{"rtc_seconds", "rtc_bytes", "rtc_signaling_seconds", "rtc_signal_bytes"} {
		t.Run(metric, func(t *testing.T) {
			f := newRTCFixture(t)
			room := f.room(t, f.user)
			if metric == "rtc_signaling_seconds" || metric == "rtc_signal_bytes" {
				f.service.ConfigureDirectRooms([]string{room.String()})
			}
			locks := &rtcTestDMap{}
			f.service.cluster = &rtcCluster{values: locks, key: "owner", rooms: map[string]*rtcRoomLease{}, max: 8}
			insertMeteringPlanAndMember(t, f.cruds, f.user, time.Now().Add(-time.Minute), fmt.Sprintf(`[{"metric":%q,"window":"day","maximum":1,"mode":"hard"}]`, metric))
			if _, err := f.join(t, room, "quota-denied", false); err == nil {
				t.Fatal("quota denial admitted a session")
			}
			if locks.calls != 0 {
				t.Fatal("quota denial reached Olric ownership")
			}
			tx, err := f.db.Beginx()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			for _, table := range []string{"rtc_session", "rtc_owner", "api_usage"} {
				refs, err := GetLimitedReferenceIdByWhereClauseWithTransaction(table, tx, 1)
				if err != nil || len(refs) != 0 {
					t.Fatalf("denied admission left %s rows: %v %v", table, refs, err)
				}
			}
		})
	}
}

func TestRTCDatabaseLossCannotExtendOlricOwnership(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	locks := &rtcTestDMap{}
	f.service.cluster = &rtcCluster{values: locks, key: "owner", rooms: map[string]*rtcRoomLease{}, max: 8}
	session, err := f.join(t, room, "before-database-loss", false)
	if err != nil {
		t.Fatal(err)
	}
	if !f.service.RoomLeaseValid(room.String(), session.Generation) {
		t.Fatal("committed lease missing")
	}
	if err = f.db.Close(); err != nil {
		t.Fatal(err)
	}
	// Olric renewal still succeeds, but cannot stand in for the SQL fence.
	if err = f.service.RefreshRoomLeases(context.Background()); err == nil {
		t.Fatal("database failure ignored")
	}
	if f.service.RoomLeaseValid(room.String(), session.Generation) {
		t.Fatal("Olric alone extended forwarding")
	}
	if _, err = f.service.Authorize(context.Background(), session.Reference, f.user); err == nil {
		t.Fatal("database loss authorized work")
	}
	if err = f.service.RefreshRoomLeases(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.service.RoomLeaseValid(room.String(), session.Generation) {
		t.Fatal("later refresh resurrected lost ownership")
	}
}

func TestRTCConcurrentTeardownSettlesOnceAndCannotReopen(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	session, err := f.join(t, room, "teardown", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.service.Claim(context.Background(), session.Reference, f.user); err != nil {
		t.Fatal(err)
	}
	started := time.Now().Add(-2 * time.Second)
	if err = f.service.Checkpoint(context.Background(), session.Reference, f.user, started, 100, 0); err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	for i := 0; i < 8; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if err := f.service.Finish(context.Background(), session.Reference, "teardown", started, 100, 0); err != nil {
				t.Error(err)
			}
		}()
	}
	workers.Wait()
	if err = f.service.Checkpoint(context.Background(), session.Reference, f.user, started, 1000, 0); err == nil {
		t.Fatal("late checkpoint reopened terminal work")
	}
	if _, err = f.service.Claim(context.Background(), session.Reference, f.user); err == nil {
		t.Fatal("terminal session reattached")
	}
	tx, err := f.db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	row, err := f.service.row("rtc_session", daptinid.InterfaceToDIR(session.Reference), tx)
	if err != nil || row["state"] != "closed" {
		t.Fatalf("terminal session: %v %v", row, err)
	}
	rows, _, err := f.cruds["api_usage"].GetRowsByWhereClauseWithTransaction("api_usage", nil, tx, goqu.Ex{"request_type": "rtc_session"})
	if err != nil || len(rows) != 1 || rows[0]["state"] != "completed" {
		t.Fatalf("terminal usage: %v %v", rows, err)
	}
	measures, err := rtcObject(rows[0]["measures"])
	if err != nil || fmt.Sprint(measures["rtc_bytes"]) != "100" {
		t.Fatalf("late teardown changed usage: %v %v", measures, err)
	}
}
