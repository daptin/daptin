package resource

import (
	"context"
	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/table_info"
	"github.com/doug-martin/goqu/v9"
	"github.com/jmoiron/sqlx"
)

func init() {
	col := func(n, t, d string) api2go.ColumnInfo {
		return api2go.ColumnInfo{Name: n, ColumnName: n, ColumnType: t, DataType: d}
	}
	StandardTables = append(StandardTables, table_info.TableInfo{TableName: "rtc_peer", DefaultGroups: adminQueueGroup, DefaultPermission: auth.UserRead | auth.UserPeek | auth.UserExecute, CompositeKeys: [][]string{{"rtc_session_id", "target_id"}}, Columns: []api2go.ColumnInfo{col("state", "label", "varchar(16)")}})
	StandardRelations = append(StandardRelations, api2go.NewTableRelation("rtc_peer", "belongs_to", "rtc_session"), api2go.NewTableRelationWithNames("rtc_peer", "incoming", "has_one", "rtc_session", "target_id"))
	for _, name := range []string{"connect", "disconnect", "share"} {
		fields := []api2go.ColumnInfo{col("rtc_session_id", "alias", "varchar(36)")}
		attrs := map[string]interface{}{"subject": "~subject"}
		if name == "share" {
			fields = append(fields, col("group_id", "alias", "varchar(36)"), col("enable", "truefalse", "bool"))
			attrs["group_id"], attrs["enable"] = "~group_id", "~enable"
		} else {
			fields = append(fields, col("target_id", "alias", "varchar(36)"))
			attrs["target_id"] = "~target_id"
		}
		SystemActions = append(SystemActions, actionresponse.Action{Name: name, OnType: "rtc_session", Label: "Direct peer " + name, InFields: fields, OutFields: []actionresponse.Outcome{{Type: "rtc_session." + name, Method: "EXECUTE", Attributes: attrs}}})
	}
}

// P2P selection is trusted backend configuration, never a join input.
func (s *RTCService) ConfigureDirectRooms(rooms []string) {
	s.directRooms = map[string]bool{}
	for _, room := range rooms {
		s.directRooms[daptinid.InterfaceToDIR(room).String()] = true
	}
}
func rtcMeasures(topology string) (string, string) {
	if topology == "p2p" {
		return "rtc_signaling_seconds", "rtc_signal_bytes"
	}
	return "rtc_seconds", "rtc_bytes"
}

func (s *RTCService) peerRows(ctx context.Context, ref, target daptinid.DaptinReferenceId, active *auth.SessionUser, tx *sqlx.Tx) (map[string]interface{}, map[string]interface{}, *auth.SessionUser, error) {
	own, user, err := s.authorized(ref, active, tx)
	if err != nil {
		return nil, nil, nil, err
	}
	if own["topology"] != "p2p" || ref == target {
		return nil, nil, nil, rtcError(400, "direct peering requires distinct P2P sessions")
	}
	other, err := s.row("rtc_session", target, tx)
	if err != nil {
		return nil, nil, nil, err
	}
	crud := s.cruds["rtc_session"]
	grant := crud.GetObjectPermissionByReferenceId("rtc_session", target, tx)
	table := crud.GetTablePermission("rtc_session", tx)
	if !table.CanPeek(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !grant.CanPeek(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !table.CanRefer(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !grant.CanRead(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !grant.CanRefer(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
		return nil, nil, nil, rtcError(403, "peer session reference denied")
	}
	if own["rtc_room_id"] != other["rtc_room_id"] || own["generation"] != other["generation"] || other["topology"] != "p2p" {
		return nil, nil, nil, rtcError(403, "peer requires the same room generation")
	}
	id, err := ResourceRowInt64(other["user_account_id"])
	if err != nil {
		return nil, nil, nil, err
	}
	userRef, err := GetIdToReferenceIdWithTransaction("user_account", id, tx)
	if err != nil {
		return nil, nil, nil, err
	}
	// The recipient's own current grants remain independent of the sender's.
	if _, _, err = s.authorized(target, &auth.SessionUser{UserReferenceId: userRef}, tx); err != nil {
		return nil, nil, nil, err
	}
	return own, other, user, nil
}
func (s *RTCService) peerControl(ctx context.Context, ref daptinid.DaptinReferenceId, active *auth.SessionUser, operation string, fields map[string]interface{}, tx *sqlx.Tx) (map[string]interface{}, error) {
	if operation == "share" {
		return s.sharePeer(ctx, ref, active, fields, tx)
	}
	target, err := rtcReference(fields["target_id"])
	if err != nil {
		return nil, err
	}
	// Disconnect must still work after the target revokes its grants.
	own, user, err := s.authorized(ref, active, tx)
	if err != nil {
		return nil, err
	}
	if own["topology"] != "p2p" {
		return nil, rtcError(400, "session is not P2P")
	}
	if operation == "connect" {
		own, _, user, err = s.peerRows(ctx, ref, target, user, tx)
		if err != nil {
			return nil, err
		}
	}
	if err = s.cruds["rtc_session"].lockRowByWhereWithTransaction(tx, goqu.Ex{"reference_id": ref[:]}); err != nil {
		return nil, err
	}
	selfGrant := s.cruds["rtc_session"].GetObjectPermissionByReferenceId("rtc_session", ref, tx)
	if !selfGrant.CanRefer(user.UserReferenceId, user.Groups, s.cruds["rtc_session"].AdministratorGroupId) {
		return nil, rtcError(403, "own session refer denied")
	}
	id, _ := ResourceRowInt64(own["id"])
	tid, err := GetReferenceIdToIdWithTransaction("rtc_session", target, tx)
	if err != nil {
		return nil, err
	}
	refs, err := getLockedReferenceIdsWithTransaction("rtc_peer", tx, 2, goqu.Ex{"rtc_session_id": id, "state": "linked"})
	if err != nil {
		return nil, err
	}
	var row map[string]interface{}
	for _, r := range refs {
		v, e := s.row("rtc_peer", r, tx)
		if e != nil {
			return nil, e
		}
		targetID, _ := ResourceRowInt64(v["target_id"])
		if targetID != tid {
			return nil, rtcError(409, "disconnect the existing peer first")
		}
		row = v
	}
	if operation == "disconnect" {
		if row == nil {
			return nil, rtcError(404, "peer link not found")
		}
		return s.streamWrite(ctx, user, "rtc_peer", row, map[string]interface{}{"state": "closed"}, tx)
	}
	crud := s.cruds["rtc_peer"]
	grant := crud.GetTablePermission("rtc_peer", tx)
	if !grant.CanCreate(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
		return nil, rtcError(403, "peer link create denied")
	}
	// Reuse the same relationship after a previous disconnect.
	if row == nil {
		refs, e := GetLimitedReferenceIdByWhereClauseWithTransaction("rtc_peer", tx, 1, goqu.Ex{"rtc_session_id": id, "target_id": tid})
		if e != nil {
			return nil, e
		}
		if len(refs) > 0 {
			row, err = s.row("rtc_peer", refs[0], tx)
			if err != nil {
				return nil, err
			}
		}
	}
	return s.streamWrite(ctx, user, "rtc_peer", row, map[string]interface{}{"rtc_session_id": ref.String(), "target_id": target.String(), "state": "linked"}, tx)
}

func (s *RTCService) sharePeer(ctx context.Context, ref daptinid.DaptinReferenceId, active *auth.SessionUser, fields map[string]interface{}, tx *sqlx.Tx) (map[string]interface{}, error) {
	row, user, err := s.authorized(ref, active, tx)
	if err != nil {
		return nil, err
	}
	if row["topology"] != "p2p" {
		return nil, rtcError(400, "only P2P session metadata can be shared")
	}
	crud := s.cruds["rtc_session"]
	grant := crud.GetObjectPermissionByReferenceId("rtc_session", ref, tx)
	table := crud.GetTablePermission("rtc_session", tx)
	if !grant.CanUpdate(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !table.CanUpdate(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
		return nil, rtcError(403, "peer metadata update denied")
	}
	group, err := rtcReference(fields["group_id"])
	if err != nil {
		return nil, err
	}
	enabled, err := resourceRowBool(fields["enable"])
	if err != nil {
		return nil, err
	}
	groups := s.cruds["usergroup"]
	gt := groups.GetTablePermission("usergroup", tx)
	gg := groups.GetObjectPermissionByReferenceId("usergroup", group, tx)
	if !gt.CanRefer(user.UserReferenceId, user.Groups, groups.AdministratorGroupId) || !gg.CanRefer(user.UserReferenceId, user.Groups, groups.AdministratorGroupId) {
		return nil, rtcError(403, "peer sharing group refer denied")
	}
	id, _ := ResourceRowInt64(row["id"])
	gid, err := GetReferenceIdToIdWithTransaction("usergroup", group, tx)
	if err != nil {
		return nil, err
	}
	name := "rtc_session_rtc_session_id_has_usergroup_usergroup_id"
	refs, err := GetLimitedReferenceIdByWhereClauseWithTransaction(name, tx, 1, goqu.Ex{"rtc_session_id": id, "usergroup_id": gid})
	if err != nil {
		return nil, err
	}
	var old map[string]interface{}
	if len(refs) > 0 {
		old, _, err = s.cruds[name].GetSingleRowByReferenceIdWithTransaction(name, refs[0], nil, tx)
		if err != nil {
			return nil, err
		}
	}
	perm := auth.AuthPermission(0)
	if enabled {
		perm = auth.GroupPeek | auth.GroupRead | auth.GroupRefer
	}
	written, e := s.streamWrite(ctx, user, name, old, map[string]interface{}{"rtc_session_id": ref.String(), "usergroup_id": group.String(), "permission": int64(perm)}, tx)
	if e == nil && old == nil {
		_, e = s.streamWrite(ctx, user, name, written, map[string]interface{}{"permission": int64(perm)}, tx)
	}
	return row, e
}

func (s *RTCService) PeerTarget(ctx context.Context, reference, target string, active *auth.SessionUser) (RTCSession, error) {
	ref, err := rtcReference(reference)
	if err != nil {
		return RTCSession{}, err
	}
	otherRef, err := rtcReference(target)
	if err != nil {
		return RTCSession{}, err
	}
	tx, err := s.cruds["rtc_session"].BeginTransaction(ctx)
	if err != nil {
		return RTCSession{}, err
	}
	defer tx.Rollback()
	own, other, _, err := s.peerRows(ctx, ref, otherRef, active, tx)
	if err != nil {
		return RTCSession{}, err
	}
	recipientID, e := ResourceRowInt64(other["user_account_id"])
	if e != nil {
		return RTCSession{}, e
	}
	recipientRef, e := GetIdToReferenceIdWithTransaction("user_account", recipientID, tx)
	if e != nil {
		return RTCSession{}, e
	}
	if _, _, _, e = s.peerRows(ctx, otherRef, ref, &auth.SessionUser{UserReferenceId: recipientRef}, tx); e != nil {
		return RTCSession{}, e
	}
	id, _ := ResourceRowInt64(own["id"])
	tid, _ := ResourceRowInt64(other["id"])
	for _, pair := range [][2]int64{{id, tid}, {tid, id}} {
		refs, e := GetLimitedReferenceIdByWhereClauseWithTransaction("rtc_peer", tx, 1, goqu.Ex{"rtc_session_id": pair[0], "target_id": pair[1], "state": "linked"})
		if e != nil {
			return RTCSession{}, e
		}
		if len(refs) != 1 {
			return RTCSession{}, rtcError(403, "both peers must consent")
		}
	}
	return s.session(other, nil), nil
}

// DirectPeer discovers only a mutually consented relationship. It never lists
// unrelated sessions or turns a session reference into a bearer credential.
func (s *RTCService) DirectPeer(ctx context.Context, reference string, active *auth.SessionUser) (string, error) {
	ref, err := rtcReference(reference)
	if err != nil {
		return "", err
	}
	tx, err := s.cruds["rtc_session"].BeginTransaction(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	own, _, err := s.authorized(ref, active, tx)
	if err != nil {
		return "", err
	}
	id, _ := ResourceRowInt64(own["id"])
	rows, err := GetLimitedOrderedRowsWithTransaction("rtc_peer", []string{"target_id"}, "id", tx, 1, goqu.Ex{"rtc_session_id": id, "state": "linked"})
	if err != nil || len(rows) == 0 {
		return "", err
	}
	targetID, err := ResourceRowInt64(rows[0]["target_id"])
	if err != nil {
		return "", err
	}
	reverse, err := GetLimitedReferenceIdByWhereClauseWithTransaction("rtc_peer", tx, 1, goqu.Ex{"rtc_session_id": targetID, "target_id": id, "state": "linked"})
	if err != nil || len(reverse) == 0 {
		return "", err
	}
	target, err := GetIdToReferenceIdWithTransaction("rtc_session", targetID, tx)
	_ = tx.Rollback()
	if err != nil {
		return "", err
	}
	if _, err = s.PeerTarget(ctx, reference, target.String(), active); err != nil {
		return "", err
	}
	return target.String(), nil
}
