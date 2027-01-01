package resource

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/database"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/doug-martin/goqu/v9"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

type rtcFixture struct {
	db          *sqlx.DB
	cruds       map[string]*DbResource
	service     *RTCService
	user, admin *auth.SessionUser
}

func newRTCFixture(t *testing.T) rtcFixture {
	t.Helper()
	db, err := database.Open("sqlite3", "file:rtc-"+uuid.NewString()+"?mode=memory&cache=shared&_busy_timeout=10000")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return rtcFixtureOnDB(t, db)
}

func rtcFixtureOnDB(t *testing.T, db *sqlx.DB) rtcFixture {
	t.Helper()
	config := initializeCanonicalMeteringSchema(t, db, db.DriverName(), nil)
	cruds, user := newMeteringTestResources(t, db, &config)
	previous := map[string]*DbResource{}
	for _, table := range config.Tables {
		if table.TableName != "world" && table.TableName != "usergroup" && table.TableName != "action" && table.TableName != "media_job" && table.TableName != "document" && table.TableName != "llm_model" &&
			!strings.HasPrefix(table.TableName, "rtc_") && !strings.HasSuffix(table.TableName, "_has_usergroup_usergroup_id") {
			continue
		}
		if cruds[table.TableName] != nil {
			continue
		}
		previous[table.TableName] = CRUD_MAP[table.TableName]
		copy := table
		guard := &RTCLifecycleMiddleware{}
		crud := &DbResource{model: api2go.NewApi2GoModel(table.TableName, table.Columns, int64(table.DefaultPermission), table.Relations),
			connection: db, tableInfo: &copy, Cruds: cruds, ms: &MiddlewareSet{BeforeCreate: []DatabaseRequestInterceptor{guard, &MediaJobMiddleware{}}, BeforeUpdate: []DatabaseRequestInterceptor{guard, &MediaJobMiddleware{}}, BeforeDelete: []DatabaseRequestInterceptor{guard, &MediaJobMiddleware{}}},
			AdministratorGroupId: cruds["user_account"].AdministratorGroupId}
		cruds[table.TableName] = crud
		CRUD_MAP[table.TableName] = crud
	}
	t.Cleanup(func() {
		for name, value := range previous {
			if value == nil {
				delete(CRUD_MAP, name)
			} else {
				CRUD_MAP[name] = value
			}
		}
	})
	if err := LoadWorldReferences(db, cruds); err != nil {
		t.Fatal(err)
	}
	auth.PrepareAuthQueries()
	tx, err := db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ref, err := GetIdToReferenceIdWithTransaction("user_account", 1, tx)
	if err != nil {
		t.Fatal(err)
	}
	admin := &auth.SessionUser{UserId: 1, UserReferenceId: ref, Groups: auth.GroupPermissionList{{GroupReferenceId: cruds["user_account"].AdministratorGroupId}}}
	for _, table := range []string{"rtc_room", "rtc_session", "rtc_stream", "rtc_sub", "rtc_chan", "rtc_link", "rtc_file", "rtc_peer", "rtc_src"} {
		model := api2go.NewApi2GoModelWithData("world", nil, 0, nil, map[string]interface{}{"reference_id": cruds[table].worldReferenceID.String()})
		model.SetAttributes(map[string]interface{}{"permission": int64(auth.GuestCRUD | auth.GuestExecute)})
		if _, err := cruds["world"].UpdateWithTransaction(model, rtcRequest(admin, "PATCH", "world"), tx); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return rtcFixture{db, cruds, NewRTCService(cruds, true, time.Minute, 15*time.Second, 1<<20), user, admin}
}
func rtcRequest(user *auth.SessionUser, method, table string) api2go.Request {
	return api2go.Request{PlainRequest: (&http.Request{Method: method, URL: &url.URL{Path: "/api/" + table}}).WithContext(context.WithValue(context.Background(), "user", user))}
}
func (f rtcFixture) room(t *testing.T, owner *auth.SessionUser) daptinid.DaptinReferenceId {
	t.Helper()
	tx, err := f.db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	response, err := f.cruds["rtc_room"].CreateWithTransaction(api2go.NewApi2GoModelWithData("rtc_room", nil, 0, nil,
		map[string]interface{}{"name": "test room", "enable": true, "user_account_id": owner.UserReferenceId.String(), "permission": int64(auth.UserCRUD | auth.UserExecute)}), rtcRequest(owner, "POST", "rtc_room"), tx)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return daptinid.InterfaceToDIR(response.Result().(api2go.Api2GoModel).GetID())
}
func (f rtcFixture) join(t *testing.T, room daptinid.DaptinReferenceId, id string, rollback bool) (RTCSession, error) {
	t.Helper()
	req := rtcRequest(f.user, "POST", "rtc_room")
	tx, err := f.cruds["rtc_room"].BeginResourceMutation(&req)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	session, err := f.service.join(req.PlainRequest.Context(), f.user, room, id, tx)
	if err == nil && !rollback {
		err = tx.Commit()
	}
	return session, err
}

func TestRTCAdmissionRollbackIdempotencyAndSettlement(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	if _, err := f.join(t, room, "rollback", true); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.service.Wakeups():
		t.Fatal("uncommitted RTC work published")
	default:
	}
	tx, _ := f.db.Beginx()
	refs, err := GetLimitedReferenceIdByWhereClauseWithTransaction("rtc_session", tx, 10)
	_ = tx.Rollback()
	if err != nil || len(refs) != 0 {
		t.Fatalf("rollback retained sessions: %v %v", refs, err)
	}
	session, err := f.join(t, room, "join-1", false)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.service.Wakeups():
	default:
		t.Fatal("committed admission did not wake runtime")
	}
	duplicate, err := f.join(t, room, "join-1", false)
	if err != nil || duplicate.Reference != session.Reference {
		t.Fatalf("idempotency: %+v %v", duplicate, err)
	}
	if _, err = f.service.Claim(context.Background(), session.Reference, f.user); err != nil {
		t.Fatal(err)
	}
	if _, err = f.service.Claim(context.Background(), session.Reference, f.user); err == nil {
		t.Fatal("session attached twice")
	}
	connected := time.Now().Add(-2 * time.Second)
	if err = f.service.Checkpoint(context.Background(), session.Reference, f.user, connected, 100, 0); err != nil {
		t.Fatal(err)
	}
	if err = f.service.Finish(context.Background(), session.Reference, "test", connected, 100, 0); err != nil {
		t.Fatal(err)
	}
	if err = f.service.Finish(context.Background(), session.Reference, "again", connected, 500, 0); err != nil {
		t.Fatal(err)
	}
	tx, _ = f.db.Beginx()
	defer tx.Rollback()
	rows, _, err := f.cruds["api_usage"].GetRowsByWhereClauseWithTransaction("api_usage", nil, tx, goqu.Ex{"request_type": "rtc_session"})
	if err != nil || len(rows) != 1 || StringOrEmpty(rows[0]["state"]) != "completed" {
		t.Fatalf("usage=%+v err=%v", rows, err)
	}
	if owner := daptinid.InterfaceToDIR(rows[0]["user_account_id"]); owner != f.user.UserReferenceId {
		t.Fatalf("usage owner=%s", owner)
	}
}

func TestRTCPersistedPermissionDenialAndRevocation(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.admin)
	transient := *f.user
	transient.Groups = f.admin.Groups
	tx, _ := f.db.Beginx()
	_, err := f.service.join(context.Background(), &transient, room, "denied", tx)
	_ = tx.Rollback()
	if err == nil {
		t.Fatal("temporary action administrator groups granted room access")
	}
	room = f.room(t, f.user)
	session, err := f.join(t, room, "allowed", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.service.Authorize(context.Background(), session.Reference, f.admin); err == nil {
		t.Fatal("another account attached an admitted session")
	}
	tx, _ = f.db.Beginx()
	model := api2go.NewApi2GoModelWithData("rtc_room", nil, 0, nil, map[string]interface{}{"reference_id": room.String()})
	model.SetAttributes(map[string]interface{}{"permission": int64(0), "usergroup": []interface{}{}})
	_, err = f.cruds["rtc_room"].UpdateWithTransaction(model, rtcRequest(f.admin, "PATCH", "rtc_room"), tx)
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err = f.service.Authorize(context.Background(), session.Reference, f.user); err == nil {
		t.Fatal("revoked room permission retained access")
	}
	if err = f.service.Finish(context.Background(), session.Reference, "revoked", time.Time{}, 0, 0); err != nil {
		t.Fatal(err)
	}
}

func TestRTCLifecycleCannotBeForgedByCRUDOrActionPrivilege(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	tx, _ := f.db.Beginx()
	defer tx.Rollback()
	_, err := f.cruds["rtc_session"].CreateWithTransaction(api2go.NewApi2GoModelWithData("rtc_session", nil, 0, nil,
		map[string]interface{}{"state": "connected", "rtc_room_id": room.String()}), rtcRequest(f.admin, "POST", "rtc_session"), tx)
	if err == nil {
		t.Fatal("administrator CRUD forged RTC state")
	}
	performer := NewRTCAction(func() *RTCService { return f.service }, "rtc_room", "join")
	_, _, failures := performer.DoAction(actionresponse.Outcome{}, map[string]interface{}{"subject": map[string]interface{}{"reference_id": room.String()}, "sessionUser": f.user}, tx)
	if len(failures) == 0 {
		t.Fatal("missing server action context accepted")
	}
}

func TestRTCGenericQuotaDeniesBeforeSessionCreation(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	insertMeteringPlanAndMember(t, f.cruds, f.user, time.Now().Add(-time.Minute), `[{"metric":"rtc_seconds","window":"day","maximum":1,"mode":"hard"}]`)
	if _, err := f.join(t, room, "over-budget", false); err == nil {
		t.Fatal("RTC admission exceeded quota")
	}
	tx, _ := f.db.Beginx()
	defer tx.Rollback()
	refs, err := GetLimitedReferenceIdByWhereClauseWithTransaction("rtc_session", tx, 10)
	if err != nil || len(refs) != 0 {
		t.Fatalf("quota denial created sessions: %v %v", refs, err)
	}
}

func TestRTCGroupMembershipRevocationUsesSharedPermissionChecks(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.admin)
	tx, err := f.db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	create := func(table string, attrs map[string]interface{}) daptinid.DaptinReferenceId {
		t.Helper()
		result, err := f.cruds[table].CreateWithTransaction(api2go.NewApi2GoModelWithData(table, nil, 0, nil, attrs), rtcRequest(f.admin, "POST", table), tx)
		if err != nil {
			t.Fatal(err)
		}
		return daptinid.InterfaceToDIR(result.Result().(api2go.Api2GoModel).GetID())
	}
	group := create("usergroup", map[string]interface{}{"name": "RTC participants"})
	membership := create("user_account_user_account_id_has_usergroup_usergroup_id", map[string]interface{}{"user_account_id": f.user.UserReferenceId.String(), "usergroup_id": group.String()})
	create("rtc_room_rtc_room_id_has_usergroup_usergroup_id", map[string]interface{}{"rtc_room_id": room.String(), "usergroup_id": group.String(), "permission": int64(auth.GroupRead | auth.GroupPeek | auth.GroupExecute)})
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	session, err := f.join(t, room, "group-access", false)
	if err != nil {
		t.Fatal(err)
	}
	tx, err = f.db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, err = f.cruds["user_account_user_account_id_has_usergroup_usergroup_id"].DeleteWithTransaction(membership, rtcRequest(f.admin, "DELETE", "user_account_user_account_id_has_usergroup_usergroup_id"), tx)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err = f.service.Authorize(context.Background(), session.Reference, f.user); err == nil {
		t.Fatal("removed group member retained access")
	}
}

func TestRTCEventProjectionKeepsReservationPrivate(t *testing.T) {
	f := newRTCFixture(t)
	private := map[string]interface{}{"reference_id": "public-reference", "state": "pending", "operation_key": "private", "auth_version": 1, "reservation_token": "private"}
	public, err := (&RTCLifecycleMiddleware{}).InterceptAfter(f.cruds["rtc_session"], nil, []map[string]interface{}{private}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"operation_key", "auth_version", "reservation_token"} {
		if _, exists := public[0][field]; exists {
			t.Fatalf("event exposed %s", field)
		}
	}
	if private["reservation_token"] != "private" {
		t.Fatal("public projection mutated durable result")
	}
}

func TestRTCLocalDrainSettlesPendingAdmissionOnce(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	session, err := f.join(t, room, "pending-local-drain", false)
	if err != nil {
		t.Fatal(err)
	}
	f.service.Quiesce()
	if _, err = f.join(t, room, "after-quiesce", false); err == nil {
		t.Fatal("draining generation admitted work")
	}
	for i := 0; i < 2; i++ {
		if err = f.service.DrainLocalSessions(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := f.db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	row, err := f.service.row("rtc_session", daptinid.InterfaceToDIR(session.Reference), tx)
	if err != nil || row["state"] != "closed" {
		t.Fatalf("session: %v %v", row, err)
	}
	rows, _, err := f.cruds["api_usage"].GetRowsByWhereClauseWithTransaction("api_usage", nil, tx, goqu.Ex{"request_type": "rtc_session"})
	if err != nil || len(rows) != 1 || rows[0]["state"] != "cancelled" || daptinid.InterfaceToDIR(rows[0]["user_account_id"]) != f.user.UserReferenceId {
		t.Fatalf("settlement: %v %v", rows, err)
	}
}
