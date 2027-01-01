package resource

import (
	"context"
	"errors"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/table_info"
	"github.com/doug-martin/goqu/v9"
	"github.com/jmoiron/sqlx"
)

const RecordingByteLimit = 4 << 20

func initRecording() {
	col := func(name, kind, typ string, nullable bool) api2go.ColumnInfo {
		return api2go.ColumnInfo{Name: name, ColumnName: name, ColumnType: kind, DataType: typ, IsNullable: nullable}
	}
	for i := range StandardTables {
		if StandardTables[i].TableName == "media_job" {
			StandardTables[i].Columns = append(StandardTables[i].Columns,
				col("artifact", "file.*", "text", true),
				api2go.ColumnInfo{Name: "stop_requested", ColumnName: "stop_requested", ColumnType: "truefalse", DataType: "bool", DefaultValue: "false"},
				api2go.ColumnInfo{Name: "record_started", ColumnName: "record_started", ColumnType: "truefalse", DataType: "bool", DefaultValue: "false"},
				api2go.ColumnInfo{Name: "record_seconds", ColumnName: "record_seconds", ColumnType: "measurement", DataType: "bigint", DefaultValue: "0"},
				api2go.ColumnInfo{Name: "record_bytes", ColumnName: "record_bytes", ColumnType: "measurement", DataType: "bigint", DefaultValue: "0"},
				api2go.ColumnInfo{Name: "reservation_token", ColumnName: "reservation_token", ColumnType: "label", DataType: "varchar(36)", IsNullable: true, ExcludeFromApi: true})
		}
	}
	StandardRelations = append(StandardRelations, api2go.NewTableRelationWithNames("media_job", "audio_job", "has_one", "rtc_stream", "audio_id"), api2go.NewTableRelationWithNames("media_job", "video_job", "has_one", "rtc_stream", "video_id"))
	SystemActions = append(SystemActions,
		actionresponse.Action{Name: "record", OnType: "rtc_session", Label: "Record authorized VP8/Opus clip", InFields: []api2go.ColumnInfo{col("rtc_session_id", "alias", "varchar(36)", false), col("request_id", "alias", "varchar(80)", false)}, OutFields: []actionresponse.Outcome{{Type: "media.rtc_session.record", Method: "EXECUTE", Attributes: map[string]interface{}{"subject": "~subject", "request_id": "~request_id"}}}},
		actionresponse.Action{Name: "stop", OnType: "media_job", Label: "Finalize recording", InFields: []api2go.ColumnInfo{col("media_job_id", "alias", "varchar(36)", false)}, OutFields: []actionresponse.Outcome{{Type: "media.stop", Method: "EXECUTE", Attributes: map[string]interface{}{"subject": "~subject"}}}})
}
func recordingMeter() *table_info.MeteringConfig {
	return &table_info.MeteringConfig{Enabled: true, MeterType: "record_seconds", CostExpr: "1"}
}

// RecordingSources uses real stream resources and their operation grants. Session
// access alone cannot consent to capture each publication.
func (s *MediaStore) RecordingSources(session daptinid.DaptinReferenceId, user *auth.SessionUser, tx *sqlx.Tx) (map[string]interface{}, error) {
	id, err := GetReferenceIdToIdWithTransaction("rtc_session", session, tx)
	if err != nil {
		return nil, err
	}
	refs, err := GetLimitedReferenceIdByWhereClauseWithTransaction("rtc_stream", tx, 9, goqu.Ex{"rtc_session_id": id, "state": "published"})
	if err != nil {
		return nil, err
	}
	result := map[string]interface{}{}
	for _, ref := range refs {
		row, err := s.Source("rtc_stream", ref, user, tx)
		if err != nil {
			return nil, err
		}
		kind := StringOrEmpty(row["kind"])
		if kind != "audio" && kind != "video" {
			return nil, rtcError(400, "unsupported recording publication")
		}
		key := kind + "_id"
		if result[key] != nil {
			return nil, rtcError(400, "recording requires a unique audio and video publication")
		}
		result[key] = ref.String()
	}
	if len(result) != 2 {
		return nil, rtcError(400, "recording requires one published Opus audio and VP8 video stream")
	}
	return result, nil
}
func (s *MediaStore) RecordingStorage() error {
	if s.Cruds["media_job"].AssetFolderCache["media_job"]["artifact"] == nil {
		return rtcError(503, "configure media_job.artifact cloud-store storage before recording")
	}
	return nil
}
func (s *MediaStore) AdmitRecording(ctx context.Context, user *auth.SessionUser, row, sources map[string]interface{}, seconds int64, tx *sqlx.Tx) (map[string]interface{}, error) {
	if seconds < 1 || seconds > 20 {
		return nil, rtcError(400, "recording interval must fit within twenty seconds")
	}
	if StringOrEmpty(row["reservation_token"]) != "" || StringOrEmpty(row["state"]) != "pending" {
		return row, nil
	}
	usage := MeteringContext{User: user, RequestID: "record/" + daptinid.InterfaceToDIR(row["reference_id"]).String(), RequestType: "rtc_record", EntityType: "media_job", Method: "POST", Metering: recordingMeter(), EstimatedMeasures: map[string]int64{"record_seconds": seconds, "record_bytes": RecordingByteLimit}, ReservationTTL: time.Minute}
	meter := NewMeteringService(&s.Cruds)
	decision, err := meter.Admit(usage, tx)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().UTC().Add(45 * time.Second)
	if err = meter.EnsureReservationDeadline(usage, decision, deadline, tx); err != nil {
		return nil, err
	}
	attrs := map[string]interface{}{"reservation_token": decision.ReservationToken, "deadline_at": deadline.Format(time.RFC3339Nano), "audio_id": sources["audio_id"], "video_id": sources["video_id"]}
	return s.Update(ctx, user, row, attrs, tx)
}
func (s *MediaStore) CheckRecording(row map[string]interface{}, user *auth.SessionUser, tx *sqlx.Tx) error {
	crud := s.Cruds["media_job"]
	table := crud.GetTablePermission("media_job", tx)
	grant := crud.GetObjectPermissionByReferenceId("media_job", daptinid.InterfaceToDIR(row["reference_id"]), tx)
	if !table.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !grant.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
		return rtcError(403, "recording execution denied")
	}
	if err := s.RecordingStorage(); err != nil {
		return err
	}
	session := daptinid.InterfaceToDIR(row["rtc_session_id"])
	for _, kind := range []string{"audio", "video"} {
		ref := daptinid.InterfaceToDIR(row[kind+"_id"])
		source, err := s.Source("rtc_stream", ref, user, tx)
		if err != nil {
			return err
		}
		if source["kind"] != kind || daptinid.InterfaceToDIR(source["rtc_session_id"]) != session || source["state"] != "published" {
			return rtcError(403, "recording source changed or was muted")
		}
	}
	return nil
}
func (s *MediaStore) settleRecording(user *auth.SessionUser, row, attrs map[string]interface{}, tx *sqlx.Tx) error {
	if row["operation"] != "record" || row["state"] != "pending" || attrs["state"] == nil || attrs["state"] == "pending" {
		return nil
	}
	seconds, _ := ResourceRowInt64(row["record_seconds"])
	bytes, _ := ResourceRowInt64(row["record_bytes"])
	if value, ok := attrs["record_seconds"]; ok {
		seconds, _ = ResourceRowInt64(value)
	}
	if value, ok := attrs["record_bytes"]; ok {
		bytes, _ = ResourceRowInt64(value)
	}
	usage := MeteringContext{User: user, Metering: recordingMeter(), Measures: map[string]int64{"record_seconds": seconds, "record_bytes": bytes}}
	decision := &MeteringDecision{Enabled: true, ReservationToken: StringOrEmpty(row["reservation_token"])}
	if decision.ReservationToken == "" {
		return nil
	}
	meter := NewMeteringService(&s.Cruds)
	var err error
	if attrs["state"] == "completed" {
		err = meter.Complete(usage, decision, tx)
	} else {
		err = meter.Cancel(usage, decision, tx)
	}
	if errors.Is(err, errMeteringRequestTerminal) {
		return nil
	}
	return err
}

// LockJob serializes recording progress and named stop/cancel transitions using
// the resource layer's portable row lock. Callers still perform normal grants.
func (s *MediaStore) LockJob(ref daptinid.DaptinReferenceId, tx *sqlx.Tx) error {
	return s.Cruds["media_job"].lockRowByWhereWithTransaction(tx, goqu.Ex{"reference_id": ref[:]})
}
