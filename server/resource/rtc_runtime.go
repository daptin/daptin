package resource

import (
	"context"
	"errors"
	"time"

	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/database"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/doug-martin/goqu/v9"
	"github.com/jmoiron/sqlx"
)

func (s *RTCService) authorized(ref daptinid.DaptinReferenceId, active *auth.SessionUser, tx *sqlx.Tx) (map[string]interface{}, *auth.SessionUser, error) {
	user, err := s.user(active, tx)
	if err != nil {
		return nil, nil, err
	}
	row, err := s.row("rtc_session", ref, tx)
	if err != nil {
		return nil, nil, err
	}
	owner, err := ResourceRowInt64(row["user_account_id"])
	if err != nil {
		return nil, nil, err
	}
	version, err := ResourceRowInt64(row["auth_version"])
	if err != nil {
		return nil, nil, err
	}
	if owner != user.UserId || version != user.AuthVersion {
		return nil, nil, rtcError(403, "RTC session identity mismatch")
	}
	crud := s.cruds["rtc_session"]
	// A single live refresh revalidates the session, room, streams and channels.
	// Read grants from their active transaction so remote cache round trips
	// cannot consume the peer validation deadline.
	tablePermission := crud.tablePermission("rtc_session", tx, nil)
	rowPermission := loadObjectPermission("rtc_session", ref, tx, nil)
	if !tablePermission.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !rowPermission.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
		return nil, nil, rtcError(403, "RTC session execute denied")
	}
	if err = s.validateOwner(row, tx); err != nil {
		return nil, nil, err
	}
	state := StringOrEmpty(row["state"])
	if state == "closing" || state == "closed" {
		return nil, nil, rtcError(410, "RTC session is closing or closed")
	}
	if !time.Now().Before(toTime(row["deadline_at"])) {
		return nil, nil, rtcError(410, "RTC session expired")
	}
	if state != "connected" && !time.Now().Before(toTime(row["setup_until"])) {
		return nil, nil, rtcError(410, "RTC setup expired")
	}
	roomID, err := ResourceRowInt64(row["rtc_room_id"])
	if err != nil {
		return nil, nil, err
	}
	roomRef, err := GetIdToReferenceIdWithTransaction("rtc_room", roomID, tx)
	if err != nil {
		return nil, nil, err
	}
	room, err := s.room(roomRef, user, false, tx)
	if err != nil {
		return nil, nil, err
	}
	enabled, err := resourceRowBool(room["enable"])
	if err != nil || !enabled {
		return nil, nil, rtcError(403, "RTC room is disabled")
	}

	if sourceID, e := ResourceRowInt64(row["rtc_src_id"]); e == nil && sourceID > 0 {
		ref, e := GetIdToReferenceIdWithTransaction("rtc_src", sourceID, tx)
		if e != nil {
			return nil, nil, e
		}
		src, e := s.source(ref, user, tx)
		if e != nil {
			return nil, nil, e
		}
		if !src.Enabled {
			return nil, nil, rtcError(403, "RTC source disabled")
		}
		if src.Room != roomRef.String() || src.Key != StringOrEmpty(row["source_key"]) {
			return nil, nil, rtcError(409, "source binding changed")
		}
		row["source_reference"] = ref.String()
	} else if StringOrEmpty(row["source_key"]) != "" {
		return nil, nil, rtcError(409, "source binding was removed")
	}
	row["room_reference"] = roomRef.String()
	return row, user, nil
}

// Authorize is also used before the HTTP upgrade. It performs no transport side
// effects and never treats a session reference as a bearer token.
func (s *RTCService) Authorize(ctx context.Context, reference string, active *auth.SessionUser) (RTCSession, error) {
	ref, err := rtcReference(reference)
	if err != nil {
		return RTCSession{}, err
	}
	tx, err := s.cruds["rtc_session"].BeginTransaction(ctx)
	if err != nil {
		return RTCSession{}, err
	}
	defer tx.Rollback()
	row, user, err := s.authorized(ref, active, tx)
	if err != nil {
		return RTCSession{}, err
	}
	// A permission loader can return an empty grant on SQL cancellation.
	// Even an owner or administrator must finish validation within budget.
	if err = ctx.Err(); err != nil {
		return RTCSession{}, err
	}
	return s.session(row, user), nil
}

// Claim consumes the one signaling attachment admitted by join. Reconnects use
// a new session; ICE restarts/renegotiation use the existing signaling channel.
func (s *RTCService) Claim(ctx context.Context, reference string, active *auth.SessionUser) (RTCSession, error) {
	if !s.enabled || s.stopping.Load() {
		return RTCSession{}, rtcError(503, "RTC admissions unavailable")
	}
	ref, err := rtcReference(reference)
	if err != nil {
		return RTCSession{}, err
	}
	ctx = database.WithCommitCallbacks(ctx)
	tx, err := s.cruds["rtc_session"].BeginTransaction(ctx)
	if err != nil {
		return RTCSession{}, err
	}
	defer tx.Rollback()
	row, user, err := s.authorized(ref, active, tx)
	if err != nil {
		return RTCSession{}, err
	}
	if row["node_id"] != s.node {
		return RTCSession{}, rtcError(409, "attach signaling on the RTC owner")
	}
	if StringOrEmpty(row["state"]) != "pending" {
		return RTCSession{}, rtcError(409, "RTC session is already attached")
	}
	if _, err = s.write(ctx, user, row, map[string]interface{}{"state": "negotiating"}, tx); err != nil {
		return RTCSession{}, err
	}
	if err = tx.Commit(); err != nil {
		return RTCSession{}, err
	}
	row["state"] = "negotiating"
	return s.session(row, user), nil
}

// RTCPeerView carries only the bindings authorized by the committed checkpoint.
type RTCPeerView struct {
	Publications  []RTCStream
	Subscriptions []RTCSubscription
	Channels      []RTCDataBinding
}

// RefreshPeer resolves identity, room and session once per peer. No media
// negotiation or transport work runs inside the resource transaction.
func (s *RTCService) RefreshPeer(ctx context.Context, session RTCSession, connected time.Time, bytes, relayBytes int64) (RTCPeerView, error) {
	var view RTCPeerView
	if err := s.checkpoint(ctx, session.Reference, session.User, connected, bytes, relayBytes, &view); err != nil {
		return RTCPeerView{}, err
	}
	return view, nil
}

// Checkpoint both refreshes access and persists measured usage. A failed refresh
// must stop forwarding before any additional provider/transport work is allowed.
func (s *RTCService) Checkpoint(ctx context.Context, reference string, active *auth.SessionUser, connected time.Time, bytes, relayBytes int64) error {
	return s.checkpoint(ctx, reference, active, connected, bytes, relayBytes, nil)
}

func (s *RTCService) checkpoint(ctx context.Context, reference string, active *auth.SessionUser, connected time.Time, bytes, relayBytes int64, view *RTCPeerView) error {
	ref, err := rtcReference(reference)
	if err != nil {
		return err
	}
	ctx = database.WithCommitCallbacks(ctx)
	tx, err := s.cruds["rtc_session"].BeginTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	row, user, err := s.authorized(ref, active, tx)
	if err != nil {
		return err
	}
	max, err := ResourceRowInt64(row["max_bytes"])
	if err != nil {
		return err
	}
	if bytes < 0 || relayBytes < 0 || bytes > max || relayBytes > max-bytes {
		return rtcError(429, "RTC byte limit exceeded")
	}
	if view != nil && row["topology"] != "p2p" {
		view.Publications, view.Subscriptions, err = s.streamView(ref, row, user, tx)
		if err != nil {
			return err
		}
		view.Channels, err = s.channels(ctx, row, user, tx)
		if err != nil {
			return err
		}
	}
	attrs := map[string]interface{}{"used_bytes": bytes, "relay_bytes": relayBytes}
	if !connected.IsZero() {
		attrs["state"] = "connected"
		attrs["started_at"] = connected.UTC().Format(time.RFC3339Nano)
		attrs["used_seconds"] = int64(time.Since(connected) / time.Second)
	}
	if _, err = s.write(ctx, user, row, attrs, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *RTCService) Finish(ctx context.Context, reference, reason string, connected time.Time, bytes, relayBytes int64) error {
	ref, err := rtcReference(reference)
	if err != nil {
		return err
	}
	ctx = database.WithCommitCallbacks(ctx)
	tx, err := s.cruds["rtc_session"].BeginTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.cruds["rtc_session"].lockRowByWhereWithTransaction(tx, goqu.Ex{"reference_id": ref[:]}); err != nil {
		return err
	}
	row, err := s.row("rtc_session", ref, tx)
	if err != nil {
		return err
	}
	if StringOrEmpty(row["state"]) == "closed" {
		return nil
	}
	ownerID, err := ResourceRowInt64(row["user_account_id"])
	if err != nil {
		return err
	}
	ownerRef, err := GetIdToReferenceIdWithTransaction(USER_ACCOUNT_TABLE_NAME, ownerID, tx)
	if err != nil {
		return err
	}
	// Settlement is permitted after auth-version or room revocation; it cannot
	// create new RTC work and uses the original persisted billing owner.
	user := &auth.SessionUser{UserId: ownerID, UserReferenceId: ownerRef}
	seconds, err := ResourceRowInt64(row["used_seconds"])
	if err != nil {
		return err
	}
	checkpointBytes, err := ResourceRowInt64(row["used_bytes"])
	if err != nil {
		return err
	}
	if bytes < checkpointBytes {
		bytes = checkpointBytes
	}
	checkpointRelay, err := ResourceRowInt64(row["relay_bytes"])
	if err != nil {
		return err
	}
	if relayBytes < checkpointRelay {
		relayBytes = checkpointRelay
	}
	// A resumed or fenced runtime cannot extend billed time past its last
	// persisted checkpoint. Terminalization still uses the original account.
	if !connected.IsZero() && s.cluster != nil && s.validateOwner(row, tx) != nil {
		connected = time.Time{}
	}
	if !connected.IsZero() {
		end := time.Now()
		if deadline := toTime(row["deadline_at"]); end.After(deadline) {
			end = deadline
		}
		seconds = int64((end.Sub(connected) + time.Second - 1) / time.Second)
	}
	if seconds < 0 || bytes < 0 || relayBytes < 0 {
		return rtcError(400, "invalid RTC usage")
	}
	token := StringOrEmpty(row["reservation_token"])
	if token != "" {
		secondsMeasure, bytesMeasure := rtcMeasures(StringOrEmpty(row["topology"]))
		meter := rtcMetering()
		meter.MeterType = secondsMeasure
		measures := map[string]int64{secondsMeasure: seconds, bytesMeasure: bytes}
		if s.nativeRelay || relayBytes > 0 {
			measures["rtc_relay_bytes"] = relayBytes
		}
		usage := MeteringContext{User: user, Metering: meter, StatusCode: 200, Measures: measures, Metadata: map[string]interface{}{"reason": reason}}
		decision := &MeteringDecision{Enabled: true, ReservationToken: token}
		if connected.IsZero() && seconds == 0 && bytes == 0 && relayBytes == 0 {
			err = s.meter.Cancel(usage, decision, tx)
		} else {
			err = s.meter.Complete(usage, decision, tx)
		}
		if err != nil && !errors.Is(err, errMeteringRequestTerminal) {
			return err
		}
	}
	if err = s.finishStreams(ctx, user, row, tx); err != nil {
		return err
	}
	_, err = s.write(ctx, user, row, map[string]interface{}{"state": "closed", "reason": reason, "used_seconds": seconds, "used_bytes": bytes, "relay_bytes": relayBytes}, tx)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// Expired scans a bounded set of durable requests, including abandoned requests
// from older runtime incarnations. No peer is resurrected after process loss.
func (s *RTCService) Expired(ctx context.Context) ([]string, error) {
	tx, err := s.cruds["rtc_session"].BeginTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now, err := AgentDatabaseTime(tx)
	if err != nil {
		return nil, err
	}
	result := []string{}
	seen := map[string]bool{}
	for index, filter := range []goqu.Ex{
		{"state": "closing"},
		{"state": goqu.Op{"neq": "closed"}, "deadline_at": goqu.Op{"lte": now}},
		{"state": []string{"pending", "negotiating"}, "setup_until": goqu.Op{"lte": now}},
	} {
		if index == 0 && s.cluster != nil {
			filter["node_id"] = s.node
		}
		rows, err := GetLimitedOrderedRowsWithTransaction("rtc_session", []string{"reference_id"}, "deadline_at", tx, 128, filter)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			ref := daptinid.InterfaceToDIR(row["reference_id"]).String()
			if !seen[ref] {
				result = append(result, ref)
				seen[ref] = true
			}
		}
	}
	return result, nil
}

// DrainLocalSessions settles unattached admissions as well as peers. Room release
// serializes with admission transactions before this bounded, paginated sweep.
func (s *RTCService) DrainLocalSessions(ctx context.Context) error {
	for {
		tx, err := s.cruds["rtc_session"].BeginTransaction(ctx)
		if err != nil {
			return err
		}
		rows, err := GetLimitedOrderedRowsWithTransaction("rtc_session", []string{"reference_id"}, "deadline_at", tx, 128, goqu.Ex{"node_id": s.node, "state": goqu.Op{"neq": "closed"}})
		_ = tx.Rollback()
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for _, row := range rows {
			if err := s.Finish(ctx, daptinid.InterfaceToDIR(row["reference_id"]).String(), "runtime_reconfigured", time.Time{}, 0, 0); err != nil {
				return err
			}
		}
	}
}
