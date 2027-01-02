package resource

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/doug-martin/goqu/v9"
	"github.com/google/uuid"
)

func TestRTCDataBindingsFilesAndMeteringCompose(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	session, err := f.join(t, room, "data", false)
	if err != nil {
		t.Fatal(err)
	}
	create := func(attrs map[string]interface{}) string {
		t.Helper()
		tx, err := f.db.Beginx()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		attrs["rtc_room_id"] = room.String()
		response, err := f.cruds["rtc_chan"].CreateWithTransaction(api2go.NewApi2GoModelWithData("rtc_chan", nil, 0, nil, attrs), rtcRequest(f.admin, "POST", "rtc_chan"), tx)
		if err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return response.Result().(api2go.Api2GoModel).GetID()
	}
	control := func(op, ref string, fields map[string]interface{}) (map[string]interface{}, error) {
		tx, err := f.db.Beginx()
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		var row map[string]interface{}
		if op == "bind" || op == "unbind" {
			row, err = f.service.dataControl(context.Background(), f.user, "rtc_session", op, daptinid.InterfaceToDIR(ref), fields, tx)
		} else {
			row, err = f.service.fileControl(context.Background(), f.user, op, daptinid.InterfaceToDIR(ref), fields, tx)
		}
		if err == nil {
			err = tx.Commit()
		}
		return row, err
	}
	channel := create(map[string]interface{}{"name": "files", "kind": "file", "enable": true, "ordered": true})
	if _, err = control("bind", session.Reference, map[string]interface{}{"channel_id": channel}); err == nil {
		t.Fatal("private backend channel accepted a non-owner")
	}
	tx, _ := f.db.Beginx()
	// A forged administrator list must not replace persisted membership.
	_, err = f.service.dataControl(context.Background(), &auth.SessionUser{UserReferenceId: f.user.UserReferenceId, Groups: f.admin.Groups}, "rtc_session", "bind", daptinid.InterfaceToDIR(session.Reference), map[string]interface{}{"channel_id": channel}, tx)
	_ = tx.Rollback()
	if err == nil {
		t.Fatal("transient admin group granted a channel")
	}
	tx, _ = f.db.Beginx()
	model := api2go.NewApi2GoModelWithData("rtc_chan", nil, 0, nil, map[string]interface{}{"reference_id": channel})
	model.SetAttributes(map[string]interface{}{"permission": int64(auth.UserCRUD | auth.UserExecute | auth.GuestRead | auth.GuestExecute | auth.GuestRefer)})
	if _, err = f.cruds["rtc_chan"].UpdateWithTransaction(model, rtcRequest(f.admin, "PATCH", "rtc_chan"), tx); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	link, err := control("bind", session.Reference, map[string]interface{}{"channel_id": channel})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.service.Channel(context.Background(), session.Reference, channel, f.user); err != nil {
		t.Fatal(err)
	}
	view, err := f.service.RefreshPeer(context.Background(), session, time.Time{}, 0, 0)
	if err != nil || len(view.Channels) != 1 || view.Channels[0].Reference != channel {
		t.Fatalf("checkpoint lost authorized channel: %+v %v", view, err)
	}
	denied := session
	denied.User = f.admin
	if view, err = f.service.RefreshPeer(context.Background(), denied, time.Time{}, 1, 0); err == nil || len(view.Channels) != 0 {
		t.Fatal("checkpoint disclosed another account's bindings")
	}
	data := []byte("bounded evidence artifact")
	sum := sha256.Sum256(data)
	attrs := map[string]interface{}{"channel_id": channel, "request_id": "file-1", "name": "evidence.txt", "mime_type": "text/plain", "sha256": hex.EncodeToString(sum[:]), "size": int64(len(data))}
	admitted, err := control("send_file", session.Reference, attrs)
	if err != nil {
		t.Fatal(err)
	}
	file := daptinid.InterfaceToDIR(admitted["reference_id"]).String()
	again, err := control("send_file", session.Reference, attrs)
	if err != nil || daptinid.InterfaceToDIR(again["reference_id"]).String() != file {
		t.Fatalf("retry: %v", err)
	}
	attrs["request_id"] = "file-2"
	if _, err = control("send_file", session.Reference, attrs); err == nil {
		t.Fatal("admitted two pending files")
	}
	select {
	case <-f.service.Wakeups():
	default:
	}
	if _, err = f.service.FileProgress(context.Background(), session.Reference, file, f.user, int64(len(data))); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.service.Wakeups():
		t.Fatal("file progress woke all-peer reconciliation")
	default:
	}
	if _, err = f.service.CompleteFile(context.Background(), session.Reference, file, f.user, []byte(strings.Repeat("x", len(data)))); err == nil {
		t.Fatal("checksum mismatch completed")
	}
	completed, err := f.service.CompleteFile(context.Background(), session.Reference, file, f.user, data)
	if err != nil || completed.State != "completed" {
		t.Fatalf("completion: %+v %v", completed, err)
	}
	if _, err = f.service.CompleteFile(context.Background(), session.Reference, file, f.user, data); err != nil {
		t.Fatal(err)
	}
	attrs["name"] = "../escape.txt"
	if _, err = control("send_file", session.Reference, attrs); err == nil {
		t.Fatal("path accepted")
	}
	attrs["name"] = "evidence.txt"
	attrs["size"] = float64(0.5)
	if _, err = control("send_file", session.Reference, attrs); err == nil {
		t.Fatal("fractional size accepted")
	}
	attrs["size"] = int64(len(data))
	cancelled, err := control("send_file", session.Reference, attrs)
	if err != nil {
		t.Fatal(err)
	}
	cancelledRef := daptinid.InterfaceToDIR(cancelled["reference_id"]).String()
	if _, err = f.service.FileProgress(context.Background(), session.Reference, cancelledRef, f.user, 3); err != nil {
		t.Fatal(err)
	}
	if err = f.service.CancelFile(context.Background(), session.Reference, cancelledRef, f.user); err != nil {
		t.Fatal(err)
	}
	if err = f.service.AbortFile(context.Background(), session.Reference, cancelledRef, f.user); err != nil {
		t.Fatal(err)
	}
	tx, _ = f.db.Beginx()
	row, err := f.service.row("rtc_file", daptinid.InterfaceToDIR(cancelledRef), tx)
	if err != nil || StringOrEmpty(row["state"]) != "cancelled" {
		t.Fatalf("cancel: %+v %v", row, err)
	}
	usage, _, err := f.cruds["api_usage"].GetRowsByWhereClauseWithTransaction("api_usage", nil, tx, goqu.Ex{"request_type": "rtc_file"})
	_ = tx.Rollback()
	if err != nil || len(usage) != 2 {
		t.Fatalf("file usage: %+v %v", usage, err)
	}
	for _, row := range usage {
		measures, err := rtcObject(row["measures"])
		if err != nil {
			t.Fatal(err)
		}
		expected := float64(len(data))
		if StringOrEmpty(row["state"]) == "cancelled" {
			expected = 3
		}
		if measures["rtc_file_bytes"] != expected {
			t.Fatalf("accepted bytes not settled: %+v", row)
		}
		if daptinid.InterfaceToDIR(row["user_account_id"]) != f.user.UserReferenceId {
			t.Fatal("file charged to wrong user")
		}
	}
	if _, err = control("unbind", daptinid.InterfaceToDIR(link["reference_id"]).String(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err = f.service.Channel(context.Background(), session.Reference, channel, f.user); err == nil {
		t.Fatal("unbound channel stayed executable")
	}
	if view, err = f.service.RefreshPeer(context.Background(), session, time.Time{}, 0, 0); err != nil || len(view.Channels) != 0 {
		t.Fatalf("checkpoint retained unbound channel: %+v %v", view, err)
	}
	// Durable sweep settles files which never started a transport.
	attrs["request_id"] = uuid.NewString()
	if _, err = control("bind", session.Reference, map[string]interface{}{"channel_id": channel}); err != nil {
		t.Fatal(err)
	}
	pending, err := control("send_file", session.Reference, attrs)
	if err != nil {
		t.Fatal(err)
	}
	tx, _ = f.db.Beginx()
	pending, err = f.service.row("rtc_file", daptinid.InterfaceToDIR(pending["reference_id"]), tx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.service.streamWrite(context.Background(), f.user, "rtc_file", pending, map[string]interface{}{"deadline_at": time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano)}, tx); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = f.service.SweepFiles(context.Background()); err != nil {
		t.Fatal(err)
	}
	tx, _ = f.db.Beginx()
	defer tx.Rollback()
	row, err = f.service.row("rtc_file", daptinid.InterfaceToDIR(pending["reference_id"]), tx)
	if err != nil || StringOrEmpty(row["state"]) != "failed" {
		t.Fatalf("sweep: %+v %v", row, err)
	}
	_ = tx.Rollback()
	insertMeteringPlanAndMember(t, f.cruds, f.user, time.Now().Add(-time.Minute), `[{"metric":"rtc_file_bytes","window":"day","maximum":1,"mode":"hard"}]`)
	attrs["request_id"] = uuid.NewString()
	if _, err = control("send_file", session.Reference, attrs); err == nil {
		t.Fatal("file quota admitted bytes")
	}
	tx, _ = f.db.Beginx()
	defer tx.Rollback()
	refs, err := GetLimitedReferenceIdByWhereClauseWithTransaction("rtc_file", tx, 1, goqu.Ex{"state": "pending"})
	if err != nil || len(refs) != 0 {
		t.Fatalf("quota denial created pending work: %v %v", refs, err)
	}

}

func TestRTCClosedLinkCannotBypassBindingCapacity(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	session, err := f.join(t, room, "capacity", false)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	channels := []daptinid.DaptinReferenceId{}
	for i := 0; i < 9; i++ {
		response, err := f.cruds["rtc_chan"].CreateWithTransaction(api2go.NewApi2GoModelWithData("rtc_chan", nil, 0, nil, map[string]interface{}{"name": "chat", "kind": "room", "enable": true, "ordered": true, "rtc_room_id": room.String()}), rtcRequest(f.user, "POST", "rtc_chan"), tx)
		if err != nil {
			t.Fatal(err)
		}
		channels = append(channels, daptinid.InterfaceToDIR(response.Result().(api2go.Api2GoModel).GetID()))
	}
	var first map[string]interface{}
	for _, channel := range channels[:8] {
		row, err := f.service.dataControl(context.Background(), f.user, "rtc_session", "bind", daptinid.InterfaceToDIR(session.Reference), map[string]interface{}{"channel_id": channel.String()}, tx)
		if err != nil {
			t.Fatal(err)
		}
		if first == nil {
			first = row
		}
	}
	if _, err := f.service.dataControl(context.Background(), f.user, "rtc_session", "bind", daptinid.InterfaceToDIR(session.Reference), map[string]interface{}{"channel_id": channels[8].String()}, tx); err == nil {
		t.Fatal("ninth binding admitted")
	}
	if _, err := f.service.dataControl(context.Background(), f.user, "rtc_link", "unbind", daptinid.InterfaceToDIR(first["reference_id"]), nil, tx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.dataControl(context.Background(), f.user, "rtc_session", "bind", daptinid.InterfaceToDIR(session.Reference), map[string]interface{}{"channel_id": channels[8].String()}, tx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.dataControl(context.Background(), f.user, "rtc_session", "bind", daptinid.InterfaceToDIR(session.Reference), map[string]interface{}{"channel_id": channels[0].String()}, tx); err == nil {
		t.Fatal("closed link rebind bypassed capacity")
	}
}
