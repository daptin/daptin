package resource

import (
	"context"
	stdjson "encoding/json"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/database"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/table_info"
	"github.com/doug-martin/goqu/v9"
	"github.com/jmoiron/sqlx"
)

func init() {
	col := func(name, kind, typ string, nullable bool) api2go.ColumnInfo {
		return api2go.ColumnInfo{Name: name, ColumnName: name, ColumnType: kind, DataType: typ, IsNullable: nullable}
	}
	StandardTables = append(StandardTables,
		table_info.TableInfo{TableName: "rtc_chan", DefaultGroups: adminsGroup, DefaultPermission: auth.UserCRUD | auth.UserExecute, Columns: []api2go.ColumnInfo{
			col("name", "label", "varchar(80)", false), col("kind", "label", "varchar(16)", false),
			{Name: "enable", ColumnName: "enable", ColumnType: "truefalse", DataType: "bool", DefaultValue: "false"},
			{Name: "ordered", ColumnName: "ordered", ColumnType: "truefalse", DataType: "bool", DefaultValue: "true"},
			col("max_retransmits", "measurement", "int", true), col("max_lifetime_ms", "measurement", "int", true), col("attributes", "json", "text", true)}},
		table_info.TableInfo{TableName: "rtc_link", DefaultGroups: adminQueueGroup, DefaultPermission: auth.UserRead | auth.UserPeek | auth.UserExecute, CompositeKeys: [][]string{{"rtc_session_id", "rtc_chan_id"}}, Columns: []api2go.ColumnInfo{col("state", "label", "varchar(16)", false), col("config_version", "measurement", "bigint", false)}})
	StandardRelations = append(StandardRelations, api2go.NewTableRelation("rtc_chan", "belongs_to", "rtc_room"), api2go.NewTableRelation("rtc_chan", "has_one", "action"), api2go.NewTableRelation("rtc_chan", "has_one", "document"), api2go.NewTableRelation("rtc_link", "belongs_to", "rtc_session"), api2go.NewTableRelation("rtc_link", "belongs_to", "rtc_chan"))
	SystemActions = append(SystemActions,
		actionresponse.Action{Name: "bind", OnType: "rtc_session", Label: "Bind application DataChannel", InFields: []api2go.ColumnInfo{col("rtc_session_id", "alias", "varchar(36)", false), col("channel_id", "alias", "varchar(36)", false)}, OutFields: []actionresponse.Outcome{{Type: "rtc_session.bind", Method: "EXECUTE", Attributes: map[string]interface{}{"subject": "~subject", "channel_id": "~channel_id"}}}},
		actionresponse.Action{Name: "unbind", OnType: "rtc_link", Label: "Unbind application DataChannel", InFields: []api2go.ColumnInfo{col("rtc_link_id", "alias", "varchar(36)", false)}, OutFields: []actionresponse.Outcome{{Type: "rtc_link.unbind", Method: "EXECUTE", Attributes: map[string]interface{}{"subject": "~subject"}}}})
}

type RTCDataBinding struct {
	Reference, Room, Kind       string
	Version                     int64
	Ordered                     bool
	MaxRetransmits, MaxLifetime *uint16
	Action, Document            daptinid.DaptinReferenceId
	Attributes                  map[string]interface{}
}

func rtcObject(value interface{}) (map[string]interface{}, error) {
	if value == nil {
		return map[string]interface{}{}, nil
	}
	var raw []byte
	switch v := value.(type) {
	case string:
		raw = []byte(v)
	case []byte:
		raw = v
	default:
		var err error
		raw, err = stdjson.Marshal(v)
		if err != nil {
			return nil, err
		}
	}
	var result map[string]interface{}
	if err := stdjson.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	if result == nil {
		return nil, rtcError(400, "RTC attributes must be an object")
	}
	return result, nil
}

func (s *RTCService) dataBinding(ref daptinid.DaptinReferenceId, session map[string]interface{}, user *auth.SessionUser, tx *sqlx.Tx) (RTCDataBinding, error) {
	row, err := s.row("rtc_chan", ref, tx)
	if err != nil {
		return RTCDataBinding{}, err
	}
	crud := s.cruds["rtc_chan"]
	table := crud.tablePermission("rtc_chan", tx, nil)
	grant := loadObjectPermission("rtc_chan", ref, tx, nil)
	if !table.CanPeek(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !table.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !grant.CanRead(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !grant.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
		return RTCDataBinding{}, rtcError(403, "RTC channel access denied")
	}
	enabled, err := resourceRowBool(row["enable"])
	if err != nil || !enabled {
		return RTCDataBinding{}, rtcError(403, "RTC channel disabled")
	}
	room, err := ResourceRowInt64(row["rtc_room_id"])
	if err != nil {
		return RTCDataBinding{}, err
	}
	ownRoom, err := ResourceRowInt64(session["rtc_room_id"])
	if err != nil {
		return RTCDataBinding{}, err
	}
	if room != ownRoom {
		return RTCDataBinding{}, rtcError(403, "RTC channel belongs to another room")
	}
	version, err := ResourceRowInt64(row["version"])
	if err != nil {
		return RTCDataBinding{}, err
	}
	ordered, err := resourceRowBool(row["ordered"])
	if err != nil {
		return RTCDataBinding{}, err
	}
	b := RTCDataBinding{Reference: ref.String(), Kind: StringOrEmpty(row["kind"]), Version: version, Ordered: ordered}
	roomRef, err := GetIdToReferenceIdWithTransaction("rtc_room", room, tx)
	if err != nil {
		return b, err
	}
	b.Room = roomRef.String()
	for _, spec := range []struct {
		name   string
		target **uint16
	}{{"max_retransmits", &b.MaxRetransmits}, {"max_lifetime_ms", &b.MaxLifetime}} {
		if row[spec.name] != nil {
			n, e := ResourceRowInt64(row[spec.name])
			if e != nil || n < 0 || n > 65535 {
				return b, rtcError(400, "invalid DataChannel reliability")
			}
			v := uint16(n)
			*spec.target = &v
		}
	}
	if b.MaxRetransmits != nil && b.MaxLifetime != nil {
		return b, rtcError(400, "choose one DataChannel reliability limit")
	}
	if b.Kind != "room" && b.Kind != "action" && b.Kind != "file" {
		return b, rtcError(400, "unknown RTC channel kind")
	}
	if b.Kind != "room" && (!b.Ordered || b.MaxRetransmits != nil || b.MaxLifetime != nil) {
		return b, rtcError(400, "action and file channels require ordered reliable delivery")
	}
	for _, spec := range []struct {
		column, table string
		target        *daptinid.DaptinReferenceId
	}{{"action_id", "action", &b.Action}, {"document_id", "document", &b.Document}} {
		if row[spec.column] != nil {
			id, e := ResourceRowInt64(row[spec.column])
			if e != nil {
				return b, e
			}
			*spec.target, e = GetIdToReferenceIdWithTransaction(spec.table, id, tx)
			if e != nil {
				return b, e
			}
		}
	}
	b.Attributes, err = rtcObject(row["attributes"])
	if err != nil {
		return b, err
	}
	if (b.Kind == "action" && b.Action == daptinid.NullReferenceId) || (b.Kind != "action" && b.Action != daptinid.NullReferenceId) || (b.Kind != "file" && b.Document != daptinid.NullReferenceId) {
		return b, rtcError(400, "invalid RTC channel binding")
	}
	return b, nil
}

func (s *RTCService) boundChannel(ref daptinid.DaptinReferenceId, session map[string]interface{}, user *auth.SessionUser, tx *sqlx.Tx) (RTCDataBinding, error) {
	b, err := s.dataBinding(ref, session, user, tx)
	if err != nil {
		return b, err
	}
	id, err := ResourceRowInt64(session["id"])
	if err != nil {
		return b, err
	}
	chanID, err := GetReferenceIdToIdWithTransaction("rtc_chan", ref, tx)
	if err != nil {
		return b, err
	}
	refs, err := GetLimitedReferenceIdByWhereClauseWithTransaction("rtc_link", tx, 1, goqu.Ex{"rtc_session_id": id, "rtc_chan_id": chanID, "state": "bound", "config_version": b.Version})
	if err != nil {
		return b, err
	}
	if len(refs) != 1 {
		return b, rtcError(403, "bind this channel before opening it")
	}
	crud := s.cruds["rtc_link"]
	table := crud.GetTablePermission("rtc_link", tx)
	grant := crud.GetObjectPermissionByReferenceId("rtc_link", refs[0], tx)
	if !table.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !grant.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
		return b, rtcError(403, "RTC channel link denied")
	}
	return b, nil
}

func (s *RTCService) Channel(ctx context.Context, sessionRef, channelRef string, active *auth.SessionUser) (RTCDataBinding, error) {
	ref, err := rtcReference(sessionRef)
	if err != nil {
		return RTCDataBinding{}, err
	}
	channel, err := rtcReference(channelRef)
	if err != nil {
		return RTCDataBinding{}, err
	}
	tx, err := s.cruds["rtc_link"].BeginTransaction(ctx)
	if err != nil {
		return RTCDataBinding{}, err
	}
	defer tx.Rollback()
	session, user, err := s.authorized(ref, active, tx)
	if err != nil {
		return RTCDataBinding{}, err
	}
	return s.boundChannel(channel, session, user, tx)
}

func (s *RTCService) dataControl(ctx context.Context, active *auth.SessionUser, table, operation string, ref daptinid.DaptinReferenceId, fields map[string]interface{}, tx *sqlx.Tx) (map[string]interface{}, error) {
	user, err := s.user(active, tx)
	if err != nil {
		return nil, err
	}
	if operation == "unbind" {
		row, err := s.row("rtc_link", ref, tx)
		if err != nil {
			return nil, err
		}
		crud := s.cruds["rtc_link"]
		t := crud.GetTablePermission("rtc_link", tx)
		g := crud.GetObjectPermissionByReferenceId("rtc_link", ref, tx)
		if !t.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !g.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
			return nil, rtcError(403, "RTC unbind denied")
		}
		return s.streamWrite(ctx, user, "rtc_link", row, map[string]interface{}{"state": "closed"}, tx)
	}
	session, _, err := s.authorized(ref, user, tx)
	if err != nil {
		return nil, err
	}
	if session["topology"] == "p2p" || StringOrEmpty(session["source_reference"]) != "" {
		return nil, rtcError(400, "this session does not host server DataChannels")
	}
	channel, err := rtcReference(fields["channel_id"])
	if err != nil {
		return nil, err
	}
	b, err := s.dataBinding(channel, session, user, tx)
	if err != nil {
		return nil, err
	}
	for _, target := range []struct {
		table string
		ref   daptinid.DaptinReferenceId
	}{{"rtc_session", ref}, {"rtc_chan", channel}} {
		crud := s.cruds[target.table]
		g := crud.GetObjectPermissionByReferenceId(target.table, target.ref, tx)
		if !g.CanRefer(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
			return nil, rtcError(403, "RTC channel relation denied")
		}
	}
	crud := s.cruds["rtc_link"]
	grant := crud.GetTablePermission("rtc_link", tx)
	if !grant.CanCreate(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
		return nil, rtcError(403, "RTC link create denied")
	}
	id, err := ResourceRowInt64(session["id"])
	if err != nil {
		return nil, err
	}
	chanID, err := GetReferenceIdToIdWithTransaction("rtc_chan", channel, tx)
	if err != nil {
		return nil, err
	}
	if err := s.cruds["rtc_session"].lockRowByWhereWithTransaction(tx, goqu.Ex{"id": id}); err != nil {
		return nil, err
	}
	refs, err := getLockedReferenceIdsWithTransaction("rtc_link", tx, 1, goqu.Ex{"rtc_session_id": id, "rtc_chan_id": chanID})
	if err != nil {
		return nil, err
	}
	attrs := map[string]interface{}{"state": "bound", "config_version": b.Version}
	var row map[string]interface{}
	if len(refs) > 0 {
		row, err = s.row("rtc_link", refs[0], tx)
		if err != nil {
			return nil, err
		}
	}
	if row != nil && StringOrEmpty(row["state"]) == "bound" {
		version, err := ResourceRowInt64(row["config_version"])
		if err != nil {
			return nil, err
		}
		if version == b.Version {
			return row, nil
		}
	} else {
		bound, err := getLockedReferenceIdsWithTransaction("rtc_link", tx, 9, goqu.Ex{"rtc_session_id": id, "state": "bound"})
		if err != nil {
			return nil, err
		}
		if len(bound) >= 8 {
			return nil, rtcError(429, "RTC channel limit reached")
		}
	}

	if row == nil {
		attrs["rtc_session_id"], attrs["rtc_chan_id"] = ref.String(), channel.String()
	}
	return s.streamWrite(ctx, user, "rtc_link", row, attrs, tx)
}

// ChannelAction enters the same dispatcher as REST, GraphQL and schedules. The
// backend selects the action and fixed subject; clients supply only InFields.
func (s *RTCService) ChannelAction(ctx context.Context, sessionRef string, binding RTCDataBinding, active *auth.SessionUser, inputs map[string]interface{}) ([]actionresponse.ActionResponse, error) {
	ctx = database.WithCommitCallbacks(ctx)
	tx, err := s.cruds["rtc_link"].BeginTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	session, user, err := s.authorized(daptinid.InterfaceToDIR(sessionRef), active, tx)
	if err != nil {
		return nil, err
	}
	b, err := s.boundChannel(daptinid.InterfaceToDIR(binding.Reference), session, user, tx)
	if err != nil {
		return nil, err
	}
	if b.Kind != "action" || b.Version != binding.Version {
		return nil, rtcError(403, "RTC action binding changed")
	}
	row, err := s.row("action", b.Action, tx)
	if err != nil {
		return nil, err
	}
	worldID, err := ResourceRowInt64(row["world_id"])
	if err != nil {
		return nil, err
	}
	worldRef, err := GetIdToReferenceIdWithTransaction("world", worldID, tx)
	if err != nil {
		return nil, err
	}
	world, err := s.row("world", worldRef, tx)
	if err != nil {
		return nil, err
	}
	onType, name := StringOrEmpty(world["table_name"]), StringOrEmpty(row["action_name"])
	crud := s.cruds[onType]
	if crud == nil {
		return nil, rtcError(400, "RTC action resource unavailable")
	}
	action, err := crud.GetActionByName(onType, name, tx)
	if err != nil {
		return nil, err
	}
	if !action.InstanceOptional && daptinid.InterfaceToDIR(b.Attributes[onType+"_id"]) == daptinid.NullReferenceId {
		return nil, rtcError(400, "RTC action requires a fixed subject")
	}
	allowed := map[string]bool{}
	for _, field := range action.InFields {
		if field.ColumnName != onType+"_id" {
			allowed[field.ColumnName] = true
		}
	}
	attrs := map[string]interface{}{}
	for key, value := range b.Attributes {
		attrs[key] = value
	}
	for key, value := range inputs {
		if !allowed[key] {
			return nil, rtcError(400, "unknown RTC action input")
		}
		if _, fixed := attrs[key]; fixed {
			return nil, rtcError(400, "cannot override fixed RTC action input")
		}
		attrs[key] = value
	}
	response, err := s.dispatch(ctx, user, onType, name, attrs, tx)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return response, nil
}

func (s *RTCService) Channels(ctx context.Context, sessionRef string, active *auth.SessionUser) ([]RTCDataBinding, error) {
	ref, err := rtcReference(sessionRef)
	if err != nil {
		return nil, err
	}
	tx, err := s.cruds["rtc_link"].BeginTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	session, user, err := s.authorized(ref, active, tx)
	if err != nil {
		return nil, err
	}
	return s.channels(ctx, session, user, tx)
}

func (s *RTCService) channels(ctx context.Context, session map[string]interface{}, user *auth.SessionUser, tx *sqlx.Tx) ([]RTCDataBinding, error) {
	id, err := ResourceRowInt64(session["id"])
	if err != nil {
		return nil, err
	}
	rows, err := GetLimitedOrderedRowsWithTransaction("rtc_link", []string{"reference_id", "rtc_chan_id", "config_version"}, "id", tx, 9, goqu.Ex{"rtc_session_id": id, "state": "bound"})
	if err != nil {
		return nil, err
	}
	if len(rows) > 8 {
		return nil, rtcError(429, "RTC channel limit reached")
	}
	result := []RTCDataBinding{}
	crud := s.cruds["rtc_link"]
	table := crud.tablePermission("rtc_link", tx, nil)
	for _, row := range rows {
		id, e := ResourceRowInt64(row["rtc_chan_id"])
		if e != nil {
			return nil, e
		}
		ref, e := GetIdToReferenceIdWithTransaction("rtc_chan", id, tx)
		if e != nil {
			continue
		}
		b, e := s.dataBinding(ref, session, user, tx)
		if e != nil {
			continue
		}
		version, e := ResourceRowInt64(row["config_version"])
		if e != nil || version != b.Version {
			continue
		}
		grant := loadObjectPermission("rtc_link", daptinid.InterfaceToDIR(row["reference_id"]), tx, nil)
		if table.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) && grant.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
			result = append(result, b)
		}
	}
	return result, ctx.Err()
}
