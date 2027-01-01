package resource

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/database"
	storagefs "github.com/daptin/daptin/server/filesystem"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/table_info"
	"github.com/doug-martin/goqu/v9"
	"github.com/jmoiron/sqlx"
)

const RTCFileLimit = 4 << 20

func init() {
	col := func(name, kind, typ string, nullable bool) api2go.ColumnInfo {
		return api2go.ColumnInfo{Name: name, ColumnName: name, ColumnType: kind, DataType: typ, IsNullable: nullable}
	}
	StandardTables = append(StandardTables, table_info.TableInfo{TableName: "rtc_file", DefaultGroups: adminQueueGroup, DefaultPermission: auth.UserRead | auth.UserPeek | auth.UserExecute, Columns: []api2go.ColumnInfo{
		{Name: "request_key", ColumnName: "request_key", ColumnType: "label", DataType: "varchar(64)", IsUnique: true, ExcludeFromApi: true},
		col("name", "label", "varchar(160)", false), col("mime_type", "label", "varchar(80)", false), col("sha256", "label", "varchar(64)", false), col("size", "measurement", "bigint", false),
		col("received_bytes", "measurement", "bigint", false), col("state", "label", "varchar(16)", false), col("deadline_at", "datetime", "timestamp", false), col("config_version", "measurement", "bigint", false), col("document_version", "measurement", "bigint", false),
		{Name: "reservation_token", ColumnName: "reservation_token", ColumnType: "label", DataType: "varchar(36)", IsNullable: true, ExcludeFromApi: true}}})
	StandardRelations = append(StandardRelations, api2go.NewTableRelation("rtc_file", "belongs_to", "rtc_session"), api2go.NewTableRelation("rtc_file", "belongs_to", "rtc_chan"))
	SystemActions = append(SystemActions, actionresponse.Action{Name: "send_file", OnType: "rtc_session", Label: "Admit bounded file transfer", InFields: []api2go.ColumnInfo{col("rtc_session_id", "alias", "varchar(36)", false), col("channel_id", "alias", "varchar(36)", false), col("request_id", "alias", "varchar(80)", false), col("name", "alias", "varchar(160)", false), col("mime_type", "alias", "varchar(80)", false), col("sha256", "alias", "varchar(64)", false), col("size", "measurement", "bigint", false)}, OutFields: []actionresponse.Outcome{{Type: "rtc_session.send_file", Method: "EXECUTE", Attributes: map[string]interface{}{"subject": "~subject", "channel_id": "~channel_id", "request_id": "~request_id", "name": "~name", "mime_type": "~mime_type", "sha256": "~sha256", "size": "~size"}}}},
		actionresponse.Action{Name: "cancel", OnType: "rtc_file", Label: "Cancel file transfer", InFields: []api2go.ColumnInfo{col("rtc_file_id", "alias", "varchar(36)", false)}, OutFields: []actionresponse.Outcome{{Type: "rtc_file.cancel", Method: "EXECUTE", Attributes: map[string]interface{}{"subject": "~subject"}}}})
}

type RTCFile struct {
	Reference, Channel, Name, MIME, SHA256, State string
	Size, Received, ConfigVersion                 int64
	Deadline                                      time.Time
}

func rtcFileValue(row map[string]interface{}) (RTCFile, error) {
	f := RTCFile{Reference: daptinid.InterfaceToDIR(row["reference_id"]).String(), Name: StringOrEmpty(row["name"]), MIME: StringOrEmpty(row["mime_type"]), SHA256: StringOrEmpty(row["sha256"]), State: StringOrEmpty(row["state"]), Deadline: toTime(row["deadline_at"])}
	var err error
	f.Size, err = ResourceRowInt64(row["size"])
	if err != nil {
		return f, err
	}
	f.Received, err = ResourceRowInt64(row["received_bytes"])
	if err != nil {
		return f, err
	}
	f.ConfigVersion, err = ResourceRowInt64(row["config_version"])
	return f, err
}
func rtcFileMeter() *table_info.MeteringConfig {
	return &table_info.MeteringConfig{Enabled: true, MeterType: "rtc_file_bytes", CostExpr: "1"}
}

func (s *RTCService) fileDestination(binding RTCDataBinding, user *auth.SessionUser, tx *sqlx.Tx) (map[string]interface{}, error) {
	if binding.Document == daptinid.NullReferenceId {
		return nil, nil
	}
	crud := s.cruds["document"]
	table := crud.GetTablePermission("document", tx)
	grant := crud.GetObjectPermissionByReferenceId("document", binding.Document, tx)
	if !table.CanUpdate(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !grant.CanUpdate(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !grant.CanRefer(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
		return nil, rtcError(403, "RTC file destination denied")
	}
	if crud.AssetFolderCache["document"]["document_content"] == nil {
		return nil, rtcError(503, "RTC document storage is not configured")
	}
	row, _, err := crud.GetSingleRowByReferenceIdWithTransaction("document", binding.Document, nil, tx)
	return row, err
}

func (s *RTCService) fileControl(ctx context.Context, active *auth.SessionUser, operation string, ref daptinid.DaptinReferenceId, fields map[string]interface{}, tx *sqlx.Tx) (map[string]interface{}, error) {
	user, err := s.user(active, tx)
	if err != nil {
		return nil, err
	}
	if operation == "cancel" {
		row, err := s.row("rtc_file", ref, tx)
		if err != nil {
			return nil, err
		}
		crud := s.cruds["rtc_file"]
		table := crud.GetTablePermission("rtc_file", tx)
		grant := crud.GetObjectPermissionByReferenceId("rtc_file", ref, tx)
		if !table.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !grant.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
			return nil, rtcError(403, "RTC file cancellation denied")
		}
		return s.finishFile(ctx, row, "cancelled", -1, tx)
	}
	session, _, err := s.authorized(ref, user, tx)
	if err != nil {
		return nil, err
	}
	if session["topology"] == "p2p" || StringOrEmpty(session["source_reference"]) != "" {
		return nil, rtcError(400, "this session does not host server file transfer")
	}
	channel, err := rtcReference(fields["channel_id"])
	if err != nil {
		return nil, err
	}
	b, err := s.boundChannel(channel, session, user, tx)
	if err != nil {
		return nil, err
	}
	if b.Kind != "file" {
		return nil, rtcError(400, "RTC channel is not a file binding")
	}
	name, kind, digest, request := StringOrEmpty(fields["name"]), StringOrEmpty(fields["mime_type"]), StringOrEmpty(fields["sha256"]), StringOrEmpty(fields["request_id"])
	clean, e := storagefs.ValidatePath(name)
	if e != nil || clean != name || name == "" || len(name) > 128 || strings.ContainsAny(name, "/\\") {
		return nil, rtcError(400, "RTC file requires a plain filename")
	}
	// The ordinary cloud-store uploader expands .zip attachments. A file
	// binding promises one verified attachment, not an archive extraction job.
	if b.Document != daptinid.NullReferenceId && strings.HasSuffix(name, ".zip") {
		return nil, rtcError(400, "stored RTC .zip archives require the ordinary upload workflow")
	}
	parsed, _, e := mime.ParseMediaType(kind)
	if e != nil || parsed != kind || len(kind) > 80 {
		return nil, rtcError(400, "invalid RTC file media type")
	}
	bytes, e := hex.DecodeString(digest)
	if e != nil || len(bytes) != 32 || digest != strings.ToLower(digest) {
		return nil, rtcError(400, "invalid RTC file SHA-256")
	}
	size, e := ResourceRowInt64(fields["size"])
	if number, ok := fields["size"].(float64); ok && number >= 0 && number <= RTCFileLimit && float64(int64(number)) == number {
		size, e = int64(number), nil
	}
	if e != nil || size < 0 || size > RTCFileLimit || request == "" || len(request) > 80 {
		return nil, rtcError(400, "invalid RTC file size or request_id")
	}
	destination, err := s.fileDestination(b, user, tx)
	if err != nil {
		return nil, err
	}
	docVersion := int64(0)
	if destination != nil {
		docVersion, err = ResourceRowInt64(destination["version"])
		if err != nil {
			return nil, err
		}
	}
	crud := s.cruds["rtc_file"]
	table := crud.GetTablePermission("rtc_file", tx)
	if !table.CanCreate(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
		return nil, rtcError(403, "RTC file admission denied")
	}
	for _, target := range []struct {
		table string
		ref   daptinid.DaptinReferenceId
	}{{"rtc_session", ref}, {"rtc_chan", channel}} {
		g := s.cruds[target.table].GetObjectPermissionByReferenceId(target.table, target.ref, tx)
		if !g.CanRefer(user.UserReferenceId, user.Groups, s.cruds[target.table].AdministratorGroupId) {
			return nil, rtcError(403, "RTC file relation denied")
		}
	}
	sid, err := ResourceRowInt64(session["id"])
	if err != nil {
		return nil, err
	}
	if err := s.cruds["rtc_session"].lockRowByWhereWithTransaction(tx, goqu.Ex{"id": sid}); err != nil {
		return nil, err
	}
	key := sha256.Sum256([]byte(user.UserReferenceId.String() + "/" + ref.String() + "/" + request))
	operationKey := hex.EncodeToString(key[:])
	refs, err := getLockedReferenceIdsWithTransaction("rtc_file", tx, 1, goqu.Ex{"request_key": operationKey})
	if err != nil {
		return nil, err
	}
	if len(refs) > 0 {
		row, err := s.row("rtc_file", refs[0], tx)
		if err != nil {
			return nil, err
		}
		old, err := rtcFileValue(row)
		if err != nil {
			return nil, err
		}
		chanID, err := ResourceRowInt64(row["rtc_chan_id"])
		if err != nil {
			return nil, err
		}
		chanRef, err := GetIdToReferenceIdWithTransaction("rtc_chan", chanID, tx)
		if err != nil {
			return nil, err
		}
		if old.Name != name || old.MIME != kind || old.SHA256 != digest || old.Size != size || old.ConfigVersion != b.Version || chanRef != channel {
			return nil, rtcError(409, "RTC request_id already identifies different file content")
		}
		return row, nil
	}
	id, err := ResourceRowInt64(session["id"])
	if err != nil {
		return nil, err
	}
	refs, err = getLockedReferenceIdsWithTransaction("rtc_file", tx, 1, goqu.Ex{"rtc_session_id": id, "state": "pending"})
	if err != nil {
		return nil, err
	}
	if len(refs) > 0 {
		return nil, rtcError(429, "one pending RTC file per session")
	}
	deadline := time.Now().Add(30 * time.Second)
	if end := toTime(session["deadline_at"]); end.Before(deadline) {
		deadline = end
	}
	metering := MeteringContext{User: user, RequestID: "rtc/file/" + operationKey, RequestType: "rtc_file", EntityType: "rtc_file", Method: "POST", Metering: rtcFileMeter(), EstimatedMeasures: map[string]int64{"rtc_file_bytes": size}, ReservationTTL: time.Minute}
	decision, err := s.meter.Admit(metering, tx)
	if err != nil {
		return nil, err
	}
	if err = s.meter.EnsureReservationDeadline(metering, decision, deadline, tx); err != nil {
		return nil, err
	}
	return s.streamWrite(ctx, user, "rtc_file", nil, map[string]interface{}{"request_key": operationKey, "rtc_session_id": ref.String(), "rtc_chan_id": channel.String(), "name": name, "mime_type": kind, "sha256": digest, "size": size, "received_bytes": 0, "state": "pending", "deadline_at": deadline, "config_version": b.Version, "document_version": docVersion, "reservation_token": decision.ReservationToken}, tx)
}

func (s *RTCService) fileAccess(ctx context.Context, sessionRef, fileRef string, active *auth.SessionUser, tx *sqlx.Tx) (map[string]interface{}, RTCDataBinding, *auth.SessionUser, error) {
	session, user, err := s.authorized(daptinid.InterfaceToDIR(sessionRef), active, tx)
	if err != nil {
		return nil, RTCDataBinding{}, nil, err
	}
	ref, err := rtcReference(fileRef)
	if err != nil {
		return nil, RTCDataBinding{}, nil, err
	}
	row, err := s.row("rtc_file", ref, tx)
	if err != nil {
		return nil, RTCDataBinding{}, nil, err
	}
	crud := s.cruds["rtc_file"]
	table := crud.GetTablePermission("rtc_file", tx)
	grant := crud.GetObjectPermissionByReferenceId("rtc_file", ref, tx)
	if !table.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !grant.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
		return nil, RTCDataBinding{}, nil, rtcError(403, "RTC file execution denied")
	}
	owner, err := ResourceRowInt64(row["user_account_id"])
	if err != nil {
		return nil, RTCDataBinding{}, nil, err
	}
	sid, err := ResourceRowInt64(row["rtc_session_id"])
	if err != nil {
		return nil, RTCDataBinding{}, nil, err
	}
	id, err := ResourceRowInt64(session["id"])
	if err != nil {
		return nil, RTCDataBinding{}, nil, err
	}
	if owner != user.UserId || sid != id {
		return nil, RTCDataBinding{}, nil, rtcError(403, "RTC file belongs to another session")
	}
	cid, err := ResourceRowInt64(row["rtc_chan_id"])
	if err != nil {
		return nil, RTCDataBinding{}, nil, err
	}
	channel, err := GetIdToReferenceIdWithTransaction("rtc_chan", cid, tx)
	if err != nil {
		return nil, RTCDataBinding{}, nil, err
	}
	binding, err := s.boundChannel(channel, session, user, tx)
	if err != nil {
		return nil, binding, nil, err
	}
	file, err := rtcFileValue(row)
	if err != nil {
		return nil, binding, nil, err
	}
	if binding.Kind != "file" || binding.Version != file.ConfigVersion {
		return nil, binding, nil, rtcError(403, "RTC file binding changed")
	}
	if file.State == "pending" && !time.Now().Before(file.Deadline) {
		return nil, binding, nil, rtcError(410, "RTC file expired")
	}
	return row, binding, user, nil
}

// FileProgress checkpoints admitted bytes; waiting for chunks never holds SQL.
func (s *RTCService) FileProgress(ctx context.Context, sessionRef, fileRef string, active *auth.SessionUser, received int64) (RTCFile, error) {
	ctx = database.WithCommitCallbacks(ctx)
	tx, err := s.cruds["rtc_file"].BeginTransaction(ctx)
	if err != nil {
		return RTCFile{}, err
	}
	defer tx.Rollback()
	row, b, user, err := s.fileAccess(ctx, sessionRef, fileRef, active, tx)
	if err != nil {
		return RTCFile{}, err
	}
	file, err := rtcFileValue(row)
	if err != nil {
		return file, err
	}
	file.Channel = b.Reference
	if received >= 0 {
		if file.State != "pending" || received < file.Received || received > file.Size {
			return file, rtcError(409, "RTC file is not accepting these bytes")
		}
		if _, err = s.streamWrite(ctx, user, "rtc_file", row, map[string]interface{}{"received_bytes": received}, tx); err != nil {
			return file, err
		}
		file.Received = received
		if err = tx.Commit(); err != nil {
			return file, err
		}
	}
	return file, nil
}

func (s *RTCService) finishFile(ctx context.Context, row map[string]interface{}, state string, received int64, tx *sqlx.Tx) (map[string]interface{}, error) {
	if StringOrEmpty(row["state"]) != "pending" {
		return row, nil
	}
	owner, err := ResourceRowInt64(row["user_account_id"])
	if err != nil {
		return nil, err
	}
	ref, err := GetIdToReferenceIdWithTransaction("user_account", owner, tx)
	if err != nil {
		return nil, err
	}
	user := &auth.SessionUser{UserId: owner, UserReferenceId: ref}
	previous, err := ResourceRowInt64(row["received_bytes"])
	if err != nil {
		return nil, err
	}
	received = max(previous, received)
	usage := MeteringContext{User: user, Metering: rtcFileMeter(), Measures: map[string]int64{"rtc_file_bytes": received}, Metadata: map[string]interface{}{"state": state}}
	decision := &MeteringDecision{Enabled: true, ReservationToken: StringOrEmpty(row["reservation_token"])}
	if state == "completed" {
		err = s.meter.Complete(usage, decision, tx)
	} else {
		err = s.meter.Cancel(usage, decision, tx)
	}
	if err != nil && !errors.Is(err, errMeteringRequestTerminal) {
		return nil, err
	}
	return s.streamWrite(ctx, user, "rtc_file", row, map[string]interface{}{"state": state, "received_bytes": received}, tx)
}

func (s *RTCService) CompleteFile(ctx context.Context, sessionRef, fileRef string, active *auth.SessionUser, data []byte) (RTCFile, error) {
	ctx = database.WithCommitCallbacks(ctx)
	tx, err := s.cruds["rtc_file"].BeginTransaction(ctx)
	if err != nil {
		return RTCFile{}, err
	}
	defer tx.Rollback()
	row, b, user, err := s.fileAccess(ctx, sessionRef, fileRef, active, tx)
	if err != nil {
		return RTCFile{}, err
	}
	file, err := rtcFileValue(row)
	if err != nil {
		return file, err
	}
	file.Channel = b.Reference
	if file.State == "completed" {
		return file, nil
	}
	sum := sha256.Sum256(data)
	if file.State != "pending" || int64(len(data)) != file.Size || hex.EncodeToString(sum[:]) != file.SHA256 {
		return file, rtcError(400, "RTC file size or checksum mismatch")
	}
	destination, err := s.fileDestination(b, user, tx)
	if err != nil {
		return file, err
	}
	if destination != nil {
		version, err := ResourceRowInt64(destination["version"])
		if err != nil {
			return file, err
		}
		expected, err := ResourceRowInt64(row["document_version"])
		if err != nil {
			return file, err
		}
		if version != expected {
			return file, rtcError(409, "RTC file destination changed")
		}
	}
	if _, err = s.finishFile(ctx, row, "completed", file.Size, tx); err != nil {
		return file, err
	}
	if destination != nil {
		crud := s.cruds["document"]
		model := api2go.NewApi2GoModelWithData("document", crud.tableInfo.Columns, int64(crud.tableInfo.DefaultPermission), crud.tableInfo.Relations, destination)
		model.SetAttributes(map[string]interface{}{"document_content": []interface{}{map[string]interface{}{"name": file.Reference + "-" + file.Name, "type": file.MIME, "file": "data:" + file.MIME + ";base64," + base64.StdEncoding.EncodeToString(data)}}})
		req := api2go.Request{PlainRequest: (&http.Request{Method: "PATCH", URL: &url.URL{Path: "/api/document/" + b.Document.String()}}).WithContext(context.WithValue(ctx, "user", user))}
		if _, err = crud.UpdateWithTransaction(model, req, tx); err != nil {
			return file, err
		}
	}
	if err = tx.Commit(); err != nil {
		return file, err
	}
	file.State = "completed"
	file.Received = file.Size
	return file, nil
}

// CancelFile adapts a transport command to the same permissioned control as the action.
func (s *RTCService) CancelFile(ctx context.Context, sessionRef, fileRef string, active *auth.SessionUser) error {
	ctx = database.WithCommitCallbacks(ctx)
	tx, err := s.cruds["rtc_file"].BeginTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, _, _, err = s.fileAccess(ctx, sessionRef, fileRef, active, tx); err != nil {
		return err
	}
	if _, err = s.fileControl(ctx, active, "cancel", daptinid.InterfaceToDIR(fileRef), nil, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *RTCService) AbortFile(ctx context.Context, sessionRef, fileRef string, active *auth.SessionUser) error {
	ctx = database.WithCommitCallbacks(ctx)
	tx, err := s.cruds["rtc_file"].BeginTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	user, err := s.user(active, tx)
	if err != nil {
		return err
	}
	ref, err := rtcReference(fileRef)
	if err != nil {
		return err
	}
	row, err := s.row("rtc_file", ref, tx)
	if err != nil {
		return err
	}
	owner, err := ResourceRowInt64(row["user_account_id"])
	if err != nil {
		return err
	}
	sid, err := ResourceRowInt64(row["rtc_session_id"])
	if err != nil {
		return err
	}
	session, err := GetIdToReferenceIdWithTransaction("rtc_session", sid, tx)
	if err != nil {
		return err
	}
	if owner != user.UserId || session.String() != sessionRef {
		return rtcError(403, "RTC file abort denied")
	}
	if _, err = s.finishFile(ctx, row, "failed", -1, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *RTCService) SweepFiles(ctx context.Context) error {
	ctx = database.WithCommitCallbacks(ctx)
	tx, err := s.cruds["rtc_file"].BeginTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	refs, err := GetLimitedReferenceIdByWhereClauseWithTransaction("rtc_file", tx, 64, goqu.Ex{"state": "pending", "deadline_at": goqu.Op{"lte": time.Now().UTC()}})
	if err != nil {
		return err
	}
	for _, ref := range refs {
		row, err := s.row("rtc_file", ref, tx)
		if err != nil {
			return err
		}
		if _, err = s.finishFile(ctx, row, "failed", -1, tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}
