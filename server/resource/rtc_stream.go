package resource

import (
	"context"
	"net/http"
	"net/url"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/table_info"
	"github.com/doug-martin/goqu/v9"
	"github.com/jmoiron/sqlx"
)

func init() {
	col := func(name, kind, datatype string) api2go.ColumnInfo {
		return api2go.ColumnInfo{Name: name, ColumnName: name, ColumnType: kind, DataType: datatype}
	}
	// Publication grants use ordinary resource permissions. Publisher bindings and
	// state enter through named actions and are revalidated before forwarding.
	StandardTables = append(StandardTables,
		table_info.TableInfo{TableName: "rtc_stream", DefaultGroups: adminsGroup, DefaultPermission: auth.UserCRUD | auth.UserExecute,
			CompositeKeys: [][]string{{"rtc_session_id", "track_id"}}, Columns: []api2go.ColumnInfo{col("track_id", "label", "varchar(128)"), col("kind", "label", "varchar(8)"), col("state", "label", "varchar(16)")}},
		table_info.TableInfo{TableName: "rtc_sub", DefaultGroups: adminQueueGroup, DefaultPermission: auth.UserRead | auth.UserPeek | auth.UserExecute,
			CompositeKeys: [][]string{{"rtc_session_id", "rtc_stream_id"}}, Columns: []api2go.ColumnInfo{col("state", "label", "varchar(16)")}})
	StandardRelations = append(StandardRelations, api2go.NewTableRelation("rtc_stream", "belongs_to", "rtc_session"), api2go.NewTableRelation("rtc_stream", "belongs_to", "rtc_room"), api2go.NewTableRelation("rtc_sub", "belongs_to", "rtc_session"), api2go.NewTableRelation("rtc_sub", "belongs_to", "rtc_stream"))
	for _, spec := range []struct {
		table, name string
		fields      []api2go.ColumnInfo
	}{
		{"rtc_session", "publish", []api2go.ColumnInfo{col("track_id", "alias", "varchar(128)"), col("kind", "alias", "varchar(8)")}},
		{"rtc_session", "subscribe", []api2go.ColumnInfo{col("stream_id", "alias", "varchar(36)")}},
		{"rtc_stream", "mute", nil}, {"rtc_stream", "unmute", nil}, {"rtc_stream", "unpublish", nil}, {"rtc_sub", "unsubscribe", nil},
		{"rtc_room", "kick", []api2go.ColumnInfo{col("session_id", "alias", "varchar(36)")}},
		{"rtc_room", "unpublish", []api2go.ColumnInfo{col("stream_id", "alias", "varchar(36)")}},
	} {
		fields := append([]api2go.ColumnInfo{col(spec.table+"_id", "alias", "varchar(36)")}, spec.fields...)
		attrs := map[string]interface{}{"subject": "~subject"}
		for _, field := range spec.fields {
			attrs[field.Name] = "~" + field.Name
		}
		SystemActions = append(SystemActions, actionresponse.Action{Name: spec.name, OnType: spec.table, Label: spec.name + " RTC", InFields: fields, OutFields: []actionresponse.Outcome{{Type: spec.table + "." + spec.name, Method: "EXECUTE", Attributes: attrs}}})
	}
	initQuality()
}

// RTCStream is an authorized snapshot, never an alternative permission record.
type RTCStream struct {
	Reference, Session, Track, Kind, State string
	Publisher                              *auth.SessionUser
	Encodings                              []RTCEncoding
}
type RTCSubscription struct {
	Reference  string
	Stream     RTCStream
	MaxBitrate int64
	MaxRID     string
}

type rtcPublisherContext struct {
	session map[string]interface{}
	ref     daptinid.DaptinReferenceId
	user    *auth.SessionUser
}

func (s *RTCService) stream(ref daptinid.DaptinReferenceId, viewer *auth.SessionUser, tx *sqlx.Tx) (RTCStream, error) {
	return s.streamWithContext(ref, viewer, tx, map[int64]rtcPublisherContext{}, map[int64]bool{})
}
func (s *RTCService) streamWithContext(ref daptinid.DaptinReferenceId, viewer *auth.SessionUser, tx *sqlx.Tx, publishers map[int64]rtcPublisherContext, rooms map[int64]bool) (RTCStream, error) {
	row, err := s.row("rtc_stream", ref, tx)
	if err != nil {
		return RTCStream{}, err
	}
	crud := s.cruds["rtc_stream"]
	table := crud.tablePermission("rtc_stream", tx, nil)
	grant := loadObjectPermission("rtc_stream", ref, tx, nil)
	if !table.CanPeek(viewer.UserReferenceId, viewer.Groups, crud.AdministratorGroupId) || !grant.CanRead(viewer.UserReferenceId, viewer.Groups, crud.AdministratorGroupId) {
		return RTCStream{}, rtcError(403, "RTC stream read denied")
	}
	state := StringOrEmpty(row["state"])
	kind := StringOrEmpty(row["kind"])
	track := StringOrEmpty(row["track_id"])
	if (state != "published" && state != "muted") || (kind != "audio" && kind != "video") || track == "" || len(track) > 128 {
		return RTCStream{}, rtcError(410, "RTC stream unavailable")
	}
	sessionID, err := ResourceRowInt64(row["rtc_session_id"])
	if err != nil {
		return RTCStream{}, err
	}
	source, exists := publishers[sessionID]
	if !exists {
		sessionRef, err := GetIdToReferenceIdWithTransaction("rtc_session", sessionID, tx)
		if err != nil {
			return RTCStream{}, err
		}
		session, err := s.row("rtc_session", sessionRef, tx)
		if err != nil {
			return RTCStream{}, err
		}
		owner, err := ResourceRowInt64(session["user_account_id"])
		if err != nil {
			return RTCStream{}, err
		}
		ownerRef, err := GetIdToReferenceIdWithTransaction("user_account", owner, tx)
		if err != nil {
			return RTCStream{}, err
		}
		_, publisher, err := s.authorized(sessionRef, &auth.SessionUser{UserReferenceId: ownerRef}, tx)
		if err != nil {
			return RTCStream{}, err
		}
		source = rtcPublisherContext{session, sessionRef, publisher}
		publishers[sessionID] = source
	}
	session, sessionRef, publisher := source.session, source.ref, source.user
	if !table.CanExecute(publisher.UserReferenceId, publisher.Groups, crud.AdministratorGroupId) || !grant.CanExecute(publisher.UserReferenceId, publisher.Groups, crud.AdministratorGroupId) {
		return RTCStream{}, rtcError(403, "RTC publisher execute denied")
	}

	streamRoom, err := ResourceRowInt64(row["rtc_room_id"])
	if err != nil {
		return RTCStream{}, err
	}
	sessionRoom, err := ResourceRowInt64(session["rtc_room_id"])
	if err != nil {
		return RTCStream{}, err
	}
	if streamRoom != sessionRoom {
		return RTCStream{}, rtcError(403, "RTC stream room mismatch")
	}
	owner, err := ResourceRowInt64(session["user_account_id"])
	if err != nil {
		return RTCStream{}, err
	}
	streamOwner, err := ResourceRowInt64(row["user_account_id"])
	if err != nil {
		return RTCStream{}, err
	}
	if owner != streamOwner {
		return RTCStream{}, rtcError(403, "RTC stream publisher mismatch")
	}
	if !rooms[sessionRoom] {
		roomRef, err := GetIdToReferenceIdWithTransaction("rtc_room", sessionRoom, tx)
		if err != nil {
			return RTCStream{}, err
		}
		if _, err = s.room(roomRef, viewer, false, tx); err != nil {
			return RTCStream{}, err
		}
		rooms[sessionRoom] = true
	}
	encodings, err := rtcEncodings(row["encodings"])
	if err != nil {
		return RTCStream{}, err
	}
	return RTCStream{Reference: ref.String(), Session: sessionRef.String(), Track: track, Kind: kind, State: state, Publisher: publisher, Encodings: encodings}, nil
}

func (s *RTCService) AuthorizeStream(ctx context.Context, reference string, active *auth.SessionUser) (RTCStream, error) {
	ref, err := rtcReference(reference)
	if err != nil {
		return RTCStream{}, err
	}
	tx, err := s.cruds["rtc_stream"].BeginTransaction(ctx)
	if err != nil {
		return RTCStream{}, err
	}
	defer tx.Rollback()
	user, err := s.user(active, tx)
	if err != nil {
		return RTCStream{}, err
	}
	return s.stream(ref, user, tx)
}

// StreamView resolves one session's bounded publications/subscriptions in a
// single transaction. RTP reads only these short-lived admission snapshots.
func (s *RTCService) StreamView(ctx context.Context, reference string, active *auth.SessionUser) ([]RTCStream, []RTCSubscription, error) {
	ref, err := rtcReference(reference)
	if err != nil {
		return nil, nil, err
	}
	tx, err := s.cruds["rtc_session"].BeginTransaction(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	session, user, err := s.authorized(ref, active, tx)
	if err != nil {
		return nil, nil, err
	}
	return s.streamView(ref, session, user, tx)
}

func (s *RTCService) streamView(ref daptinid.DaptinReferenceId, session map[string]interface{}, user *auth.SessionUser, tx *sqlx.Tx) ([]RTCStream, []RTCSubscription, error) {
	id, err := ResourceRowInt64(session["id"])
	if err != nil {
		return nil, nil, err
	}
	rows, err := GetLimitedOrderedRowsWithTransaction("rtc_stream", []string{"reference_id"}, "id", tx, 9, goqu.Ex{"rtc_session_id": id, "state": []string{"published", "muted"}})
	if err != nil {
		return nil, nil, err
	}
	if len(rows) > 8 {
		return nil, nil, rtcError(429, "RTC publication limit exceeded")
	}
	publishers := map[int64]rtcPublisherContext{id: {session, ref, user}}
	// authorized already checked this viewer in the session room in this
	// transaction. Other rooms still require their own viewer check.
	roomID, err := ResourceRowInt64(session["rtc_room_id"])
	if err != nil {
		return nil, nil, err
	}
	rooms := map[int64]bool{roomID: true}
	publications := []RTCStream{}
	for _, row := range rows {
		stream, e := s.streamWithContext(daptinid.InterfaceToDIR(row["reference_id"]), user, tx, publishers, rooms)
		if e == nil {
			publications = append(publications, stream)
		}
	}
	rows, err = GetLimitedOrderedRowsWithTransaction("rtc_sub", []string{"reference_id", "rtc_stream_id", "max_bitrate", "max_rid"}, "id", tx, 9, goqu.Ex{"rtc_session_id": id, "state": "subscribed"})
	if err != nil {
		return nil, nil, err
	}
	if len(rows) > 8 {
		return nil, nil, rtcError(429, "RTC subscription limit exceeded")
	}
	subscriptions := []RTCSubscription{}
	for _, row := range rows {
		streamID, e := ResourceRowInt64(row["rtc_stream_id"])
		if e != nil {
			return nil, nil, e
		}
		streamRef, e := GetIdToReferenceIdWithTransaction("rtc_stream", streamID, tx)
		if e != nil {
			continue
		}
		stream, e := s.streamWithContext(streamRef, user, tx, publishers, rooms)
		if e == nil {
			// A subscriber must also retain access to its own admitted subscription.
			grant := loadObjectPermission("rtc_sub", daptinid.InterfaceToDIR(row["reference_id"]), tx, nil)
			if grant.CanRead(user.UserReferenceId, user.Groups, s.cruds["rtc_sub"].AdministratorGroupId) {
				maxBitrate, e := ResourceRowInt64(row["max_bitrate"])
				if e != nil {
					return nil, nil, e
				}
				subscriptions = append(subscriptions, RTCSubscription{Reference: daptinid.InterfaceToDIR(row["reference_id"]).String(), Stream: stream, MaxBitrate: maxBitrate, MaxRID: StringOrEmpty(row["max_rid"])})
			}
		}
	}
	return publications, subscriptions, nil
}

func (s *RTCService) streamWrite(ctx context.Context, user *auth.SessionUser, table string, row, attrs map[string]interface{}, tx *sqlx.Tx) (map[string]interface{}, error) {
	crud := s.cruds[table]
	req := api2go.Request{PlainRequest: (&http.Request{Method: "POST", URL: &url.URL{Path: "/api/" + table}}).WithContext(rtcWriteContext(ctx, user))}
	model := api2go.NewApi2GoModelWithData(table, crud.tableInfo.Columns, int64(crud.tableInfo.DefaultPermission), crud.tableInfo.Relations, attrs)
	var response api2go.Responder
	var err error
	if row == nil {
		response, err = crud.createAfterAuthorizationWithTransaction(model, req, tx)
	} else {
		model = api2go.NewApi2GoModelWithData(table, crud.tableInfo.Columns, int64(crud.tableInfo.DefaultPermission), crud.tableInfo.Relations, row)
		model.SetAttributes(attrs)
		req.PlainRequest.Method = "PATCH"
		response, err = crud.updateAfterAuthorizationWithTransaction(model, req, tx)
	}
	if err != nil {
		return nil, err
	}
	// Payload checkpoints still use normal resource events. Only control-state
	// transitions need to wake reconciliation of every RTC peer.
	if _, control := attrs["state"]; control {
		s.notify(ctx)
	}
	return response.Result().(api2go.Api2GoModel).GetAllAsAttributes(), nil
}

func (s *RTCService) streamControl(ctx context.Context, active *auth.SessionUser, table, operation string, ref daptinid.DaptinReferenceId, fields map[string]interface{}, tx *sqlx.Tx) (map[string]interface{}, error) {
	user, err := s.user(active, tx)
	if err != nil {
		return nil, err
	}
	if table == "rtc_room" {
		if _, err = s.room(ref, user, true, tx); err != nil {
			return nil, err
		}
		targetTable, targetField := "rtc_stream", "stream_id"
		if operation == "kick" {
			targetTable, targetField = "rtc_session", "session_id"
		}
		target, err := rtcReference(fields[targetField])
		if err != nil {
			return nil, err
		}
		row, err := s.row(targetTable, target, tx)
		if err != nil {
			return nil, err
		}
		session := row
		if targetTable == "rtc_stream" {
			id, e := ResourceRowInt64(row["rtc_session_id"])
			if e != nil {
				return nil, e
			}
			sr, e := GetIdToReferenceIdWithTransaction("rtc_session", id, tx)
			if e != nil {
				return nil, e
			}
			session, err = s.row("rtc_session", sr, tx)
			if err != nil {
				return nil, err
			}
		}
		roomID, err := ResourceRowInt64(session["rtc_room_id"])
		if err != nil {
			return nil, err
		}
		roomRef, err := GetIdToReferenceIdWithTransaction("rtc_room", roomID, tx)
		if err != nil {
			return nil, err
		}
		if roomRef != ref {
			return nil, rtcError(403, "RTC moderation requires the target room")
		}
		state := "closed"
		if targetTable == "rtc_session" {
			state = "closing"
			updated, err := s.write(ctx, user, row, map[string]interface{}{"state": state}, tx)
			if err == nil {
				s.notify(ctx)
			}
			return updated, err
		}
		return s.streamWrite(ctx, user, targetTable, row, map[string]interface{}{"state": state}, tx)
	}
	if operation == "publish" || operation == "subscribe" {
		session, _, err := s.authorized(ref, user, tx)
		if err != nil {
			return nil, err
		}
		if session["topology"] == "p2p" {
			return nil, rtcError(400, "P2P payloads do not use server publications or subscriptions")
		}
		if source := StringOrEmpty(session["source_reference"]); source != "" {
			if operation != "publish" || StringOrEmpty(fields["track_id"]) != "src-"+source || StringOrEmpty(fields["kind"]) != s.sourceKinds[StringOrEmpty(session["source_key"])] {
				return nil, rtcError(400, "RTP source publication is fixed by backend configuration")
			}
		}
		sessionID, err := ResourceRowInt64(session["id"])
		if err != nil {
			return nil, err
		}
		grant := s.cruds["rtc_session"].GetObjectPermissionByReferenceId("rtc_session", ref, tx)
		if !grant.CanRefer(user.UserReferenceId, user.Groups, s.cruds["rtc_session"].AdministratorGroupId) {
			return nil, rtcError(403, "RTC session refer denied")
		}
		attrs := map[string]interface{}{"rtc_session_id": ref.String()}
		filter := goqu.Ex{"rtc_session_id": sessionID}
		target := "rtc_stream"
		if operation == "publish" {
			track, kind := StringOrEmpty(fields["track_id"]), StringOrEmpty(fields["kind"])
			if track == "" || len(track) > 128 || (kind != "audio" && kind != "video") {
				return nil, rtcError(400, "RTC requires a track_id and audio/video kind")
			}
			encodings, err := rtcEncodings(fields["encodings"])
			if err != nil {
				return nil, err
			}
			if kind != "video" && len(encodings) > 0 {
				return nil, rtcError(400, "simulcast requires VP8 video")
			}
			if len(encodings) > 0 {
				attrs["encodings"] = encodings
			}
			roomID, err := ResourceRowInt64(session["rtc_room_id"])
			if err != nil {
				return nil, err
			}
			roomRef, err := GetIdToReferenceIdWithTransaction("rtc_room", roomID, tx)
			if err != nil {
				return nil, err
			}
			roomGrant := s.cruds["rtc_room"].GetObjectPermissionByReferenceId("rtc_room", roomRef, tx)
			if !roomGrant.CanRefer(user.UserReferenceId, user.Groups, s.cruds["rtc_room"].AdministratorGroupId) {
				return nil, rtcError(403, "RTC room refer denied")
			}
			attrs["rtc_room_id"] = roomRef.String()
			attrs["track_id"], attrs["kind"], attrs["state"] = track, kind, "published"
			filter["track_id"] = track
		} else {
			target = "rtc_sub"
			streamRef, err := rtcReference(fields["stream_id"])
			if err != nil {
				return nil, err
			}
			stream, err := s.stream(streamRef, user, tx)
			if err != nil {
				return nil, err
			}
			publisher, err := s.row("rtc_session", daptinid.InterfaceToDIR(stream.Session), tx)
			if err != nil {
				return nil, err
			}
			if publisher["rtc_room_id"] != session["rtc_room_id"] {
				return nil, rtcError(403, "RTC subscriptions must be in the same room")
			}
			grant := s.cruds["rtc_stream"].GetObjectPermissionByReferenceId("rtc_stream", streamRef, tx)
			if !grant.CanRefer(user.UserReferenceId, user.Groups, s.cruds["rtc_stream"].AdministratorGroupId) {
				return nil, rtcError(403, "RTC stream refer denied")
			}
			streamID, err := GetReferenceIdToIdWithTransaction("rtc_stream", streamRef, tx)
			if err != nil {
				return nil, err
			}
			filter["rtc_stream_id"] = streamID
			attrs["rtc_stream_id"], attrs["state"] = streamRef.String(), "subscribed"
		}
		crud := s.cruds[target]
		tableGrant := crud.GetTablePermission(target, tx)
		if !tableGrant.CanCreate(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || (target == "rtc_stream" && !tableGrant.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId)) {
			return nil, rtcError(403, "RTC resource create denied")
		}
		existing, err := GetLimitedReferenceIdByWhereClauseWithTransaction(target, tx, 1, filter)
		if err != nil {
			return nil, err
		}
		if len(existing) > 0 {
			row, err := s.row(target, existing[0], tx)
			if err != nil {
				return nil, err
			}
			if operation == "publish" {
				existingEncodings, e := rtcEncodings(row["encodings"])
				if e != nil {
					return nil, e
				}
				requested, e := rtcEncodings(attrs["encodings"])
				if e != nil {
					return nil, e
				}
				if len(existingEncodings) != len(requested) {
					return nil, rtcError(409, "RTC encodings changed")
				}
				for i := range requested {
					if existingEncodings[i] != requested[i] {
						return nil, rtcError(409, "RTC encodings changed")
					}
				}
				if row["kind"] != attrs["kind"] {
					return nil, rtcError(409, "RTC track kind changed")
				}
				if StringOrEmpty(row["state"]) == "closed" {
					if err := s.streamCapacity(target, sessionID, tx); err != nil {
						return nil, err
					}
					return s.streamWrite(ctx, user, target, row, map[string]interface{}{"state": "published"}, tx)
				}
				return row, nil
			}
			if StringOrEmpty(row["state"]) == "subscribed" {
				return row, nil
			}
			if err := s.streamCapacity(target, sessionID, tx); err != nil {
				return nil, err
			}
			return s.streamWrite(ctx, user, target, row, map[string]interface{}{"state": "subscribed"}, tx)
		}
		if err := s.streamCapacity(target, sessionID, tx); err != nil {
			return nil, err
		}

		return s.streamWrite(ctx, user, target, nil, attrs, tx)
	}
	row, err := s.row(table, ref, tx)
	if err != nil {
		return nil, err
	}
	crud := s.cruds[table]
	tableGrant := crud.GetTablePermission(table, tx)
	grant := crud.GetObjectPermissionByReferenceId(table, ref, tx)
	if !tableGrant.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !grant.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
		return nil, rtcError(403, "RTC stream control denied")
	}
	if table == "rtc_stream" && (operation == "mute" || operation == "unmute") {
		if StringOrEmpty(row["state"]) == "closed" {
			return nil, rtcError(410, "RTC stream is unpublished")
		}
		if operation == "unmute" {
			if _, err = s.stream(ref, user, tx); err != nil {
				return nil, err
			}
		}
	}
	state := "closed"
	switch operation {
	case "mute":
		state = "muted"
	case "unmute":
		state = "published"
	case "unsubscribe":
		state = "closed"
	}
	if table == "rtc_stream" && (!tableGrant.CanUpdate(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !grant.CanUpdate(user.UserReferenceId, user.Groups, crud.AdministratorGroupId)) {
		return nil, rtcError(403, "RTC stream update denied")
	}
	return s.streamWrite(ctx, user, table, row, map[string]interface{}{"state": state}, tx)
}

func (s *RTCService) streamCapacity(table string, sessionID int64, tx *sqlx.Tx) error {
	rows, err := GetLimitedReferenceIdByWhereClauseWithTransaction(table, tx, 9, goqu.Ex{"rtc_session_id": sessionID, "state": []string{"published", "muted", "subscribed"}})
	if err != nil {
		return err
	}
	if len(rows) >= 8 {
		return rtcError(429, "RTC session stream limit reached")
	}
	return nil
}

// Terminalization runs under the original owner even after access revocation.
// It only withdraws admitted intent; it cannot create media or new entitlement.
func (s *RTCService) finishStreams(ctx context.Context, user *auth.SessionUser, session map[string]interface{}, tx *sqlx.Tx) error {
	id, err := ResourceRowInt64(session["id"])
	if err != nil {
		return err
	}
	for _, table := range []string{"rtc_stream", "rtc_sub", "rtc_link", "rtc_peer"} {
		refs, err := GetLimitedReferenceIdByWhereClauseWithTransaction(table, tx, 9, goqu.Ex{"rtc_session_id": id, "state": []string{"published", "muted", "subscribed", "bound", "linked"}})
		if err != nil {
			return err
		}
		if len(refs) > 8 {
			return rtcError(429, "RTC execution resources exceed the session bound")
		}
		for _, ref := range refs {
			row, err := s.row(table, ref, tx)
			if err != nil {
				return err
			}
			if _, err = s.streamWrite(ctx, user, table, row, map[string]interface{}{"state": "closed"}, tx); err != nil {
				return err
			}
		}
	}
	refs, err := GetLimitedReferenceIdByWhereClauseWithTransaction("rtc_file", tx, 1, goqu.Ex{"rtc_session_id": id, "state": "pending"})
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
	return nil
}
