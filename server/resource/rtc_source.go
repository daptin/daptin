package resource

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/table_info"
	"github.com/doug-martin/goqu/v9"
	"github.com/jmoiron/sqlx"
)

func init() {
	col := func(n, k, t string) api2go.ColumnInfo {
		return api2go.ColumnInfo{Name: n, ColumnName: n, ColumnType: k, DataType: t}
	}
	StandardTables = append(StandardTables, table_info.TableInfo{TableName: "rtc_src", DefaultGroups: adminsGroup, DefaultPermission: auth.UserCRUD | auth.UserExecute, Columns: []api2go.ColumnInfo{col("name", "label", "varchar(80)"), col("source_key", "label", "varchar(36)"), {Name: "enable", ColumnName: "enable", ColumnType: "truefalse", DataType: "bool", DefaultValue: "false"}}})
	StandardRelations = append(StandardRelations, api2go.NewTableRelation("rtc_src", "belongs_to", "rtc_room"), api2go.NewTableRelation("rtc_session", "has_one", "rtc_src"))
	for _, op := range []string{"start", "stop"} {
		fields := []api2go.ColumnInfo{col("rtc_src_id", "alias", "varchar(36)")}
		attrs := map[string]interface{}{"subject": "~subject"}
		if op == "start" {
			fields = append(fields, col("request_id", "alias", "varchar(80)"))
			attrs["request_id"] = "~request_id"
		}
		SystemActions = append(SystemActions, actionresponse.Action{Name: op, OnType: "rtc_src", Label: "RTP source " + op, InFields: fields, OutFields: []actionresponse.Outcome{{Type: "rtc_src." + op, Method: "EXECUTE", Attributes: attrs}}})
	}
}

type RTCSource struct {
	Reference, Room, Key string
	Enabled              bool
	User                 *auth.SessionUser
}

func (s *RTCService) source(ref daptinid.DaptinReferenceId, active *auth.SessionUser, tx *sqlx.Tx) (RTCSource, error) {
	user, err := s.user(active, tx)
	if err != nil {
		return RTCSource{}, err
	}
	row, err := s.row("rtc_src", ref, tx)
	if err != nil {
		return RTCSource{}, err
	}
	crud := s.cruds["rtc_src"]
	table := crud.GetTablePermission("rtc_src", tx)
	grant := crud.GetObjectPermissionByReferenceId("rtc_src", ref, tx)
	if !table.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !grant.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !grant.CanRefer(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
		return RTCSource{}, rtcError(403, "RTC source access denied")
	}
	enabled, err := resourceRowBool(row["enable"])
	if err != nil {
		return RTCSource{}, err
	}
	id, err := ResourceRowInt64(row["rtc_room_id"])
	if err != nil {
		return RTCSource{}, err
	}
	room, err := GetIdToReferenceIdWithTransaction("rtc_room", id, tx)
	if err != nil {
		return RTCSource{}, err
	}
	if _, err = s.room(room, user, false, tx); err != nil {
		return RTCSource{}, err
	}
	if s.directRooms[room.String()] {
		return RTCSource{}, rtcError(400, "RTP sources require an SFU room")
	}
	return RTCSource{Reference: ref.String(), Room: room.String(), Key: StringOrEmpty(row["source_key"]), User: user, Enabled: enabled}, nil
}
func (s *RTCService) Source(ctx context.Context, reference string, active *auth.SessionUser) (RTCSource, error) {
	ref, err := rtcReference(reference)
	if err != nil {
		return RTCSource{}, err
	}
	tx, err := s.cruds["rtc_src"].BeginTransaction(ctx)
	if err != nil {
		return RTCSource{}, err
	}
	defer tx.Rollback()
	source, err := s.source(ref, active, tx)
	if err == nil && !source.Enabled {
		return RTCSource{}, rtcError(403, "RTC source disabled")
	}
	return source, err
}

// SourceAdmit composes the existing actions; socket work starts after commit.
func (s *RTCService) sourceAdmit(ctx context.Context, source RTCSource, key, kind string, tx *sqlx.Tx) (RTCSession, string, error) {
	if key == "" || len(key) > 80 {
		return RTCSession{}, "", rtcError(400, "request_id must contain 1 to 80 bytes")
	}
	hash := sha256.Sum256([]byte(source.Reference + "/" + key))
	key = "src/" + hex.EncodeToString(hash[:])
	ref := daptinid.InterfaceToDIR(source.Reference)
	if err := s.cruds["rtc_src"].lockRowByWhereWithTransaction(tx, goqu.Ex{"reference_id": ref[:]}); err != nil {
		return RTCSession{}, "", err
	}
	current, err := s.source(ref, source.User, tx)
	if err != nil {
		return RTCSession{}, "", err
	}
	if !current.Enabled {
		return RTCSession{}, "", rtcError(403, "RTC source disabled")
	}
	if current.Key != source.Key || current.Room != source.Room {
		return RTCSession{}, "", rtcError(409, "source configuration changed")
	}
	sourceID, err := GetReferenceIdToIdWithTransaction("rtc_src", ref, tx)
	if err != nil {
		return RTCSession{}, "", err
	}
	refs, err := getLockedReferenceIdsWithTransaction("rtc_session", tx, 2, goqu.Ex{"rtc_src_id": sourceID, "state": goqu.Op{"neq": "closed"}})
	if err != nil {
		return RTCSession{}, "", err
	}
	response, err := s.dispatch(ctx, source.User, "rtc_room", "join", map[string]interface{}{"rtc_room_id": source.Room, "request_id": key}, tx)
	if err != nil {
		return RTCSession{}, "", err
	}
	sid, err := rtcActionReference(response)
	if err != nil {
		return RTCSession{}, "", err
	}
	if len(refs) > 1 || (len(refs) == 1 && refs[0].String() != sid) {
		return RTCSession{}, "", rtcError(409, "source already has an active run")
	}
	row, err := s.row("rtc_session", daptinid.InterfaceToDIR(sid), tx)
	if err != nil {
		return RTCSession{}, "", err
	}
	if row["state"] == "closed" || row["state"] == "closing" {
		return s.session(row, source.User), "", nil
	}
	if len(refs) == 0 {
		if row["state"] != "pending" {
			return RTCSession{}, "", rtcError(409, "session is already attached")
		}
		if _, err = s.write(ctx, source.User, row, map[string]interface{}{"rtc_src_id": source.Reference, "source_key": source.Key}, tx); err != nil {
			return RTCSession{}, "", err
		}
	}
	response, err = s.dispatch(ctx, source.User, "rtc_session", "publish", map[string]interface{}{"rtc_session_id": sid, "track_id": "src-" + source.Reference, "kind": kind}, tx)
	if err != nil {
		return RTCSession{}, "", err
	}
	stream, err := rtcActionReference(response)
	if err != nil {
		return RTCSession{}, "", err
	}
	row["source_reference"] = source.Reference
	return s.session(row, source.User), stream, nil
}
func (s *RTCService) SourceStop(ctx context.Context, source RTCSource, tx *sqlx.Tx) error {
	ref := daptinid.InterfaceToDIR(source.Reference)
	id, err := GetReferenceIdToIdWithTransaction("rtc_src", ref, tx)
	if err != nil {
		return err
	}
	refs, err := GetLimitedReferenceIdByWhereClauseWithTransaction("rtc_session", tx, 2, goqu.Ex{"rtc_src_id": id, "user_account_id": source.User.UserId, "state": goqu.Op{"neq": "closed"}})
	if err != nil {
		return err
	}
	for _, sid := range refs {
		if _, err = s.dispatch(ctx, source.User, "rtc_session", "close", map[string]interface{}{"rtc_session_id": sid.String()}, tx); err != nil {
			return err
		}
	}
	return nil
}

func (s *RTCService) ConfigureSources(kinds map[string]string) { s.sourceKinds = kinds }
func (s *RTCService) sourceControl(ctx context.Context, ref daptinid.DaptinReferenceId, active *auth.SessionUser, operation string, fields map[string]interface{}, tx *sqlx.Tx) (map[string]interface{}, error) {
	src, err := s.source(ref, active, tx)
	if err != nil {
		return nil, err
	}
	if operation == "stop" {
		err = s.SourceStop(ctx, src, tx)
		return map[string]interface{}{"reference_id": ref.String(), "state": "stopping"}, err
	}
	if !src.Enabled {
		return nil, rtcError(403, "RTC source disabled")
	}
	kind, ok := s.sourceKinds[src.Key]
	if !ok {
		return nil, rtcError(400, "RTP source key is not configured")
	}
	key, _ := fields["request_id"].(string)
	session, stream, err := s.sourceAdmit(ctx, src, key, kind, tx)
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{"reference_id": ref.String(), "session_id": session.Reference, "stream_id": stream, "state": session.State}, nil
}
func (s *RTCService) PendingSources(ctx context.Context) ([]string, error) {
	if len(s.sourceKinds) == 0 {
		return nil, nil
	}
	tx, err := s.cruds["rtc_session"].BeginTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	refs, err := GetLimitedReferenceIdByWhereClauseWithTransaction("rtc_session", tx, 8, goqu.Ex{"node_id": s.node, "state": "pending", "rtc_src_id": goqu.Op{"neq": nil}})
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, ref := range refs {
		out = append(out, ref.String())
	}
	return out, nil
}

// SourceAdmission resolves the server-recorded account for a committed run.
// It supplies no caller-selected identity or alternate permission authority.
func (s *RTCService) SourceAdmission(ctx context.Context, reference string) (RTCSession, error) {
	ref, err := rtcReference(reference)
	if err != nil {
		return RTCSession{}, err
	}
	tx, err := s.cruds["rtc_session"].BeginTransaction(ctx)
	if err != nil {
		return RTCSession{}, err
	}
	defer tx.Rollback()
	row, err := s.row("rtc_session", ref, tx)
	if err != nil {
		return RTCSession{}, err
	}
	id, err := ResourceRowInt64(row["user_account_id"])
	if err != nil {
		return RTCSession{}, err
	}
	userRef, err := GetIdToReferenceIdWithTransaction("user_account", id, tx)
	if err != nil {
		return RTCSession{}, err
	}
	row, user, err := s.authorized(ref, &auth.SessionUser{UserReferenceId: userRef}, tx)
	if err != nil {
		return RTCSession{}, err
	}
	if row["state"] != "pending" || StringOrEmpty(row["source_reference"]) == "" {
		return RTCSession{}, rtcError(409, "source is not pending")
	}
	return s.session(row, user), nil
}

// MediaSource uses the same RTC access path inside the active media-action
// transaction, before reserving a job or calling a model/provider.
func (s *RTCService) MediaSource(table string, ref daptinid.DaptinReferenceId, active *auth.SessionUser, tx *sqlx.Tx) error {
	if table == "rtc_stream" {
		user, err := s.user(active, tx)
		if err != nil {
			return err
		}
		_, err = s.stream(ref, user, tx)
		return err
	}
	row, _, err := s.authorized(ref, active, tx)
	if err != nil {
		return err
	}
	if row["topology"] == "p2p" {
		return rtcError(400, "direct payloads cannot be captured")
	}
	return nil
}
