package resource

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/database"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/table_info"
	"github.com/doug-martin/goqu/v9"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

// RTCService owns durable admission and access. Pion and transports cannot
// authorize themselves, select a principal, or write execution rows directly.
type RTCService struct {
	cluster         *rtcCluster
	directRooms     map[string]bool
	sourceKinds     map[string]string
	nativeRelay     bool
	cruds           map[string]*DbResource
	meter           *MeteringService
	node            string
	duration, setup time.Duration
	maxBytes        int64
	enabled         bool
	stopping        atomic.Bool
	wake            chan struct{}
}

type RTCSession struct {
	Topology   string            `json:"topology"`
	Source     string            `json:"-"`
	Reference  string            `json:"reference_id"`
	State      string            `json:"state"`
	Signal     string            `json:"signal"`
	Deadline   time.Time         `json:"deadline_at"`
	SetupUntil time.Time         `json:"setup_until"`
	MaxBytes   int64             `json:"max_bytes"`
	User       *auth.SessionUser `json:"-"`
	Started    time.Time         `json:"-"`
	Room       string            `json:"-"`
	Generation string            `json:"-"`
}

func NewRTCService(cruds map[string]*DbResource, enabled bool, duration, setup time.Duration, maxBytes int64) *RTCService {
	return &RTCService{cruds: cruds, meter: NewMeteringService(&cruds), node: uuid.NewString(), enabled: enabled,
		duration: duration, setup: setup, maxBytes: maxBytes, wake: make(chan struct{}, 1)}
}

// RuntimeID is the exact RTC incarnation used by persisted sessions and advertisements.
func (s *RTCService) RuntimeID() string { return s.node }
func (s *RTCService) Quiesce() {
	if s.cluster != nil {
		s.cluster.mu.Lock()
		defer s.cluster.mu.Unlock()
	}
	s.stopping.Store(true)
}
func (s *RTCService) ConfigureNativeRelay(enabled bool) { s.nativeRelay = enabled }
func (s *RTCService) Wakeups() <-chan struct{}          { return s.wake }
func (s *RTCService) notify(ctx context.Context) {
	database.OnCommit(ctx, func() {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	})
}
func rtcError(status int, message string) error { return api2go.NewHTTPError(nil, message, status) }
func rtcReference(value interface{}) (daptinid.DaptinReferenceId, error) {
	text, ok := value.(string)
	id, err := uuid.Parse(text)
	if !ok || len(text) != 36 || err != nil || id == uuid.Nil {
		return daptinid.NullReferenceId, rtcError(400, "invalid RTC reference")
	}
	return daptinid.DaptinReferenceId(id), nil
}

// Execution state uses bounded resource reads; access decisions use the shared
// Daptin permission loaders and their existing cache invalidation semantics.
func (s *RTCService) row(table string, ref daptinid.DaptinReferenceId, tx *sqlx.Tx) (map[string]interface{}, error) {
	crud := s.cruds[table]
	if crud == nil {
		return nil, rtcError(503, "RTC resource unavailable")
	}
	columns := []string{"id", "reference_id", "permission", "user_account_id", "version"}
	for _, c := range crud.tableInfo.Columns {
		found := false
		for _, n := range columns {
			if n == c.ColumnName {
				found = true
				break
			}
		}
		if !found {
			columns = append(columns, c.ColumnName)
		}
	}
	rows, err := GetLimitedOrderedRowsWithTransaction(table, columns, "id", tx, 1, goqu.Ex{"reference_id": ref[:]})
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, rtcError(404, "RTC resource not found")
	}
	return rows[0], nil
}
func (s *RTCService) user(active *auth.SessionUser, tx *sqlx.Tx) (*auth.SessionUser, error) {
	return s.cruds["user_account"].MediaSessionUser(active, tx)
}
func (s *RTCService) room(ref daptinid.DaptinReferenceId, user *auth.SessionUser, update bool, tx *sqlx.Tx) (map[string]interface{}, error) {
	room, err := s.row("rtc_room", ref, tx)
	if err != nil {
		return nil, err
	}

	crud := s.cruds["rtc_room"]
	tablePermission := crud.tablePermission("rtc_room", tx, nil)
	roomPermission := loadObjectPermission("rtc_room", ref, tx, nil)
	if !tablePermission.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) ||
		!roomPermission.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) ||
		(update && (!tablePermission.CanUpdate(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) ||
			!roomPermission.CanUpdate(user.UserReferenceId, user.Groups, crud.AdministratorGroupId))) {
		return nil, rtcError(403, "RTC room access denied")
	}
	return room, nil
}
func (s *RTCService) session(row map[string]interface{}, user *auth.SessionUser) RTCSession {
	ref := daptinid.InterfaceToDIR(row["reference_id"]).String()
	max, _ := ResourceRowInt64(row["max_bytes"])
	return RTCSession{Reference: ref, State: StringOrEmpty(row["state"]), Signal: "/rtc/sessions/" + ref + "/signal",
		Deadline: toTime(row["deadline_at"]), SetupUntil: toTime(row["setup_until"]), MaxBytes: max, Started: toTime(row["started_at"]), User: user, Room: StringOrEmpty(row["room_reference"]), Generation: StringOrEmpty(row["generation"]), Topology: StringOrEmpty(row["topology"]), Source: StringOrEmpty(row["source_reference"])}
}
func (s *RTCService) write(ctx context.Context, user *auth.SessionUser, row, attrs map[string]interface{}, tx *sqlx.Tx) (map[string]interface{}, error) {
	crud := s.cruds["rtc_session"]
	req := api2go.Request{PlainRequest: (&http.Request{Method: "POST", URL: &url.URL{Path: "/api/rtc_session"}}).WithContext(rtcWriteContext(ctx, user))}
	model := api2go.NewApi2GoModelWithData("rtc_session", crud.tableInfo.Columns, int64(crud.tableInfo.DefaultPermission), crud.tableInfo.Relations, attrs)
	var response api2go.Responder
	var err error
	if row == nil {
		response, err = crud.createAfterAuthorizationWithTransaction(model, req, tx)
	} else {
		model = api2go.NewApi2GoModelWithData("rtc_session", crud.tableInfo.Columns, int64(crud.tableInfo.DefaultPermission), crud.tableInfo.Relations, row)
		model.SetAttributes(attrs)
		req.PlainRequest.Method = "PATCH"
		response, err = crud.updateAfterAuthorizationWithTransaction(model, req, tx)
	}
	if err != nil {
		return nil, err
	}
	return response.Result().(api2go.Api2GoModel).GetAllAsAttributes(), nil
}
func rtcMetering() *table_info.MeteringConfig {
	return &table_info.MeteringConfig{Enabled: true, MeterType: "rtc_seconds", CostExpr: "1"}
}
func (s *RTCService) join(ctx context.Context, active *auth.SessionUser, ref daptinid.DaptinReferenceId, requestID string, tx *sqlx.Tx) (RTCSession, error) {
	if !s.enabled || s.stopping.Load() {
		return RTCSession{}, rtcError(503, "RTC admissions unavailable")
	}
	if requestID == "" || len(requestID) > 80 {
		return RTCSession{}, rtcError(400, "request_id must contain 1 to 80 bytes")
	}
	user, err := s.user(active, tx)
	if err != nil {
		return RTCSession{}, err
	}
	room, err := s.room(ref, user, false, tx)
	if err != nil {
		return RTCSession{}, err
	}
	if enabled, err := resourceRowBool(room["enable"]); err != nil || !enabled {
		return RTCSession{}, rtcError(403, "RTC room is disabled")
	}
	key := sha256.Sum256([]byte(user.UserReferenceId.String() + "/" + ref.String() + "/join/" + requestID))
	operation := hex.EncodeToString(key[:])
	existing, err := GetLimitedReferenceIdByWhereClauseWithTransaction("rtc_session", tx, 1, goqu.Ex{"operation_key": operation})
	if err != nil {
		return RTCSession{}, err
	}
	if len(existing) != 0 {
		row, e := s.row("rtc_session", existing[0], tx)
		if e != nil {
			return RTCSession{}, e
		}
		return s.session(row, user), nil
	}
	sessionCRUD := s.cruds["rtc_session"]
	sessionGrant := sessionCRUD.GetTablePermission("rtc_session", tx)
	if !sessionGrant.CanCreate(user.UserReferenceId, user.Groups, sessionCRUD.AdministratorGroupId) {
		return RTCSession{}, rtcError(403, "RTC session create denied")
	}
	topology := "sfu"
	if s.directRooms[ref.String()] {
		topology = "p2p"
	}
	secondsMeasure, bytesMeasure := rtcMeasures(topology)
	meter := rtcMetering()
	meter.MeterType = secondsMeasure
	now := time.Now().UTC()
	deadline := now.Add(s.duration)
	estimated := map[string]int64{secondsMeasure: int64(s.duration / time.Second), bytesMeasure: s.maxBytes}
	if s.nativeRelay {
		estimated["rtc_relay_bytes"] = s.maxBytes
	}
	decision, err := s.meter.Admit(MeteringContext{User: user, RequestID: "rtc/" + operation, RequestType: "rtc_session", EntityType: "rtc_session", Method: "CONNECT", Metering: meter,
		EstimatedMeasures: estimated, ReservationTTL: s.duration + time.Minute}, tx)
	if err != nil {
		return RTCSession{}, err
	}
	if err = s.meter.EnsureReservationDeadline(MeteringContext{User: user}, decision, deadline, tx); err != nil {
		return RTCSession{}, err
	}
	owner, err := s.roomOwner(ctx, ref, user, tx)
	if err != nil {
		return RTCSession{}, err
	}
	if s.cluster != nil {
		roomID, e := GetReferenceIdToIdWithTransaction("rtc_room", ref, tx)
		if e != nil {
			return RTCSession{}, e
		}
		sessions, e := GetLimitedReferenceIdByWhereClauseWithTransaction("rtc_session", tx, uint(s.cluster.max), goqu.Ex{"rtc_room_id": roomID, "generation": owner.Generation, "state": goqu.Op{"neq": "closed"}})
		if e != nil {
			return RTCSession{}, e
		}
		if len(sessions) >= s.cluster.max {
			return RTCSession{}, rtcError(429, "RTC room session capacity reached")
		}
	}
	attrs := map[string]interface{}{"operation_key": operation, "rtc_room_id": ref.String(), "topology": topology,
		"user_account_id": user.UserReferenceId.String(), "state": "pending", "node_id": owner.Node, "node_key": owner.Key, "generation": owner.Generation, "auth_version": user.AuthVersion,
		"deadline_at": deadline, "setup_until": now.Add(s.setup), "max_bytes": s.maxBytes, "used_bytes": 0, "relay_bytes": 0, "used_seconds": 0,
		"reservation_token": decision.ReservationToken}
	if s.cluster != nil {
		attrs["rtc_owner_id"] = owner.Reference
	}
	row, err := s.write(ctx, user, nil, attrs, tx)
	if err != nil {
		return RTCSession{}, err
	}
	s.notify(ctx)
	// Read private columns from the committed resource path, not the public projection.
	row["deadline_at"] = deadline
	row["setup_until"] = now.Add(s.setup)
	return s.session(row, user), nil
}

type rtcAction struct {
	service        func() *RTCService
	table, control string
}

func NewRTCAction(service func() *RTCService, table, control string) actionresponse.ActionPerformerInterface {
	return &rtcAction{service, table, control}
}
func (p *rtcAction) Name() string { return p.table + "." + p.control }
func (p *rtcAction) DoAction(_ actionresponse.Outcome, fields map[string]interface{}, tx *sqlx.Tx) (api2go.Responder, []actionresponse.ActionResponse, []error) {
	service := p.service()
	subject, _ := fields["subject"].(map[string]interface{})
	ref, err := rtcReference(subject["reference_id"])
	if err != nil {
		return nil, nil, []error{err}
	}
	user, _ := fields["sessionUser"].(*auth.SessionUser)
	req, ok := fields["httpRequest"].(*http.Request)
	if !ok || req == nil {
		return nil, nil, []error{rtcError(400, "RTC action context missing")}
	}
	var result map[string]interface{}
	if p.control == "join" {
		requestID, _ := fields["request_id"].(string)
		var session RTCSession
		session, err = service.join(req.Context(), user, ref, requestID, tx)
		result = map[string]interface{}{"reference_id": session.Reference, "state": session.State, "signal": session.Signal,
			"deadline_at": session.Deadline.UTC().Format(time.RFC3339Nano), "setup_until": session.SetupUntil.UTC().Format(time.RFC3339Nano), "max_bytes": session.MaxBytes, "topology": session.Topology}
	} else if p.table == "rtc_src" {
		result, err = service.sourceControl(req.Context(), ref, user, p.control, fields, tx)
	} else if p.control == "connect" || p.control == "disconnect" || p.control == "share" {
		result, err = service.peerControl(req.Context(), ref, user, p.control, fields, tx)
	} else if p.table == "rtc_sub" && p.control == "quality" {
		result, err = service.qualityControl(req.Context(), user, ref, fields, tx)
	} else if p.control == "bind" || p.control == "unbind" {
		result, err = service.dataControl(req.Context(), user, p.table, p.control, ref, fields, tx)
	} else if p.control == "send_file" || (p.table == "rtc_file" && p.control == "cancel") {
		result, err = service.fileControl(req.Context(), user, p.control, ref, fields, tx)
	} else if p.control == "close" {
		result, err = service.close(req.Context(), user, p.table, ref, tx)
	} else {
		result, err = service.streamControl(req.Context(), user, p.table, p.control, ref, fields, tx)
	}
	if err != nil {
		return nil, nil, []error{err}
	}
	if p.control != "join" && p.control != "close" && p.table != "rtc_src" {
		receipt := map[string]interface{}{"reference_id": daptinid.InterfaceToDIR(result["reference_id"]).String(), "state": result["state"]}
		for _, key := range []string{"track_id", "kind", "target_id"} {
			if value, ok := result[key].(string); ok {
				receipt[key] = value
			}
		}
		if p.control == "quality" {
			receipt["max_bitrate"], receipt["max_rid"] = result["max_bitrate"], result["max_rid"]
		}
		result = receipt
	}
	responseType := "rtc.session"
	if p.table == "rtc_src" {
		responseType = "rtc.source"
	}
	if p.table == "rtc_stream" || p.control == "publish" || (p.table == "rtc_room" && p.control == "unpublish") {
		responseType = "rtc.stream"
	}
	if p.control == "connect" || p.control == "disconnect" {
		responseType = "rtc.peer"
	}
	if p.table == "rtc_sub" || p.control == "subscribe" {
		responseType = "rtc.subscription"
	}
	if p.control == "bind" || p.control == "unbind" {
		responseType = "rtc.link"
	}
	if p.control == "send_file" || p.table == "rtc_file" {
		responseType = "rtc.file"
	}
	return api2go.Response{Res: api2go.NewApi2GoModelWithData("$rtc.response", nil, 0, nil, result)}, []actionresponse.ActionResponse{NewActionResponse(responseType, result)}, nil
}

func (s *RTCService) close(ctx context.Context, active *auth.SessionUser, table string, ref daptinid.DaptinReferenceId, tx *sqlx.Tx) (map[string]interface{}, error) {
	user, err := s.user(active, tx)
	if err != nil {
		return nil, err
	}
	if table == "rtc_room" {
		if _, err := s.room(ref, user, true, tx); err != nil {
			return nil, err
		}
		crud := s.cruds["rtc_room"]
		// Disabling the room is the durable shutdown request. Revalidation also
		// catches sessions whose close notification was lost.
		model := api2go.NewApi2GoModelWithData("rtc_room", nil, 0, nil, map[string]interface{}{"reference_id": ref.String()})
		model.SetAttributes(map[string]interface{}{"enable": false})
		req := api2go.Request{PlainRequest: (&http.Request{Method: "PATCH", URL: &url.URL{Path: "/api/rtc_room/" + ref.String()}}).WithContext(context.WithValue(ctx, "user", user))}
		_, err := crud.UpdateWithTransaction(model, req, tx)
		if err != nil {
			return nil, err
		}
	} else {
		crud := s.cruds["rtc_session"]
		// Serialize close against checkpoints, finalization and another close.
		// Read the locked row even when an action established an earlier snapshot.
		if err := crud.lockRowByWhereWithTransaction(tx, goqu.Ex{"reference_id": ref[:]}); err != nil {
			return nil, err
		}
		row, err := getRTCLockedRow("rtc_session", ref, tx)
		if err != nil {
			return nil, err
		}
		tablePermission := crud.GetTablePermission("rtc_session", tx)
		rowPermission := crud.GetObjectPermissionByReferenceId("rtc_session", ref, tx)
		if !tablePermission.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) ||
			!rowPermission.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
			return nil, rtcError(403, "RTC session control denied")
		}
		if StringOrEmpty(row["state"]) == "closed" {
			return map[string]interface{}{"reference_id": ref.String(), "state": "closed"}, nil
		}
		if StringOrEmpty(row["state"]) != "closed" {
			if _, err := s.write(ctx, user, row, map[string]interface{}{"state": "closing"}, tx); err != nil {
				return nil, err
			}
		}
	}
	s.notify(ctx)
	return map[string]interface{}{"reference_id": ref.String(), "state": "closing"}, nil
}
