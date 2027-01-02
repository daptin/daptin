package resource

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/buraksezer/olric"
	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/database"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/statementbuilder"
	"github.com/doug-martin/goqu/v9"
	"github.com/jmoiron/sqlx"
	"github.com/mattn/go-sqlite3"
)

type rtcTestLock struct {
	failure  error
	released bool
	renewals int
	onLease  func()
	renew    func(context.Context) error
}

func (l *rtcTestLock) Unlock(context.Context) error { l.released = true; return nil }
func (l *rtcTestLock) Lease(ctx context.Context, _ time.Duration) error {
	l.renewals++
	if l.renew != nil {
		return l.renew(ctx)
	}
	if l.onLease != nil {
		l.onLease()
	}
	return l.failure
}

type rtcTestDMap struct {
	olric.DMap
	locks   []*rtcTestLock
	keys    []string
	calls   int
	onLock  func()
	failure error
}

func (d *rtcTestDMap) LockWithTimeout(_ context.Context, key string, _, _ time.Duration) (olric.LockContext, error) {
	d.keys = append(d.keys, key)
	d.calls++
	l := &rtcTestLock{}
	d.locks = append(d.locks, l)
	if d.onLock != nil {
		d.onLock()
	}
	if d.failure != nil {
		return nil, d.failure
	}
	return l, nil
}

func TestRTCRoomLockReturnsDuringRepair(t *testing.T) {
	for _, same := range []bool{true, false} {
		f := newRTCFixture(t)
		room := f.room(t, f.user)
		locks := &rtcTestDMap{}
		f.service.cluster = &rtcCluster{values: locks, key: "local", rooms: map[string]*rtcRoomLease{}, max: 2}
		session, err := f.join(t, room, "moving-lock", false)
		if err != nil {
			t.Fatal(err)
		}
		original := locks.locks[0]
		original.failure = olric.ErrNoSuchLock
		locks.onLock = func() {
			if same {
				original.failure = nil
			}
			locks.failure = olric.ErrLockNotAcquired
		}
		err = f.service.RefreshRoomLeases(context.Background())
		if (err == nil) != same || f.service.RoomLeaseValid(room.String(), session.Generation) != same || original.renewals != 2 || locks.calls != 2 {
			t.Fatalf("same token %t: renewals=%d locks=%d error=%v", same, original.renewals, locks.calls, err)
		}
	}
}

func TestRTCRoomRenewalLostReply(t *testing.T) {
	for _, outcome := range []string{"recovered", "partition", "expired"} {
		t.Run(outcome, func(t *testing.T) {
			f := newRTCFixture(t)
			room := f.room(t, f.user)
			locks := &rtcTestDMap{}
			f.service.cluster = &rtcCluster{values: locks, key: "local", rooms: map[string]*rtcRoomLease{}, max: 2}
			session, err := f.join(t, room, "lost-reply", false)
			if err != nil {
				t.Fatal(err)
			}
			lock := locks.locks[0]
			lock.renew = func(ctx context.Context) error {
				if lock.renewals == 2 {
					return nil
				}
				<-ctx.Done()
				if outcome == "expired" {
					f.service.cluster.rooms[room.String()].until = time.Now().Add(-time.Second)
				}
				// Remote Olric errors need not preserve the context sentinel.
				return errors.New("lost renewal reply")
			}
			if outcome == "partition" {
				lock.renew = func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
			}
			err = f.service.RefreshRoomLeases(context.Background())
			want := outcome == "recovered"
			if (err == nil) != want || f.service.RoomLeaseValid(room.String(), session.Generation) != want || locks.calls != 1 {
				t.Fatalf("unexpected renewal outcome %v after %d attempts", err, lock.renewals)
			}
			attempts := 2
			if outcome == "expired" {
				attempts = 1
			}
			if lock.renewals != attempts {
				t.Fatalf("unexpected attempts %d", lock.renewals)
			}
		})
	}
}

func TestRTCLockRecoveryRollbackReleasesReplacement(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	locks := &rtcTestDMap{}
	f.service.cluster = &rtcCluster{values: locks, key: "local", rooms: map[string]*rtcRoomLease{}, max: 2}
	session, err := f.join(t, room, "before-cancellation", false)
	if err != nil {
		t.Fatal(err)
	}
	locks.locks[0].failure = olric.ErrNoSuchLock
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	locks.onLock = cancel
	if err = f.service.RefreshRoomLeases(ctx); err == nil {
		t.Fatal("canceled SQL renewal succeeded")
	}
	if locks.calls != 2 || !locks.locks[1].released || f.service.RoomLeaseValid(room.String(), session.Generation) {
		t.Fatalf("uncommitted repair retained ownership or a lock: calls=%d", locks.calls)
	}
}

func TestRTCLockRebalanceRetainsOnlyLiveSQLGeneration(t *testing.T) {
	for _, missing := range []error{olric.ErrNoSuchLock, olric.ErrKeyNotFound} {
		t.Run(missing.Error(), func(t *testing.T) { checkRTCLockRebalance(t, missing) })
	}
}

func checkRTCLockRebalance(t *testing.T, missing error) {
	for _, invalid := range []string{"", "local-deadline", "sql-expiry", "sql-generation", "network-error"} {
		t.Run(invalid, func(t *testing.T) {
			f := newRTCFixture(t)
			room := f.room(t, f.user)
			locks := &rtcTestDMap{}
			f.service.cluster = &rtcCluster{values: locks, key: "local", rooms: map[string]*rtcRoomLease{}, max: 2}
			session, err := f.join(t, room, "before-rebalance", false)
			if err != nil {
				t.Fatal(err)
			}
			lease := f.service.cluster.rooms[room.String()]
			locks.locks[0].failure = missing
			switch invalid {
			case "local-deadline":
				lease.until = time.Now().Add(-time.Second)
			case "sql-expiry", "sql-generation":
				if _, _, err = f.service.writeRoomLease(context.Background(), lease, true); err != nil {
					t.Fatal(err)
				}
				if invalid == "sql-generation" {
					other := f
					other.service = NewRTCService(f.cruds, true, time.Minute, time.Second, 1<<20)
					other.service.cluster = &rtcCluster{values: &rtcTestDMap{}, key: "other-partition", rooms: map[string]*rtcRoomLease{}, max: 2}
					if _, err = other.join(t, room, "new-generation", false); err != nil {
						t.Fatal(err)
					}
				}
			case "network-error":
				locks.locks[0].failure = errors.New("unavailable")
			}
			err = f.service.RefreshRoomLeases(context.Background())
			if invalid != "" {
				if err == nil || locks.calls != 1 || f.service.RoomLeaseValid(room.String(), session.Generation) {
					t.Fatalf("invalid owner recovered: locks=%d error=%v", locks.calls, err)
				}
				return
			}
			if err != nil || locks.calls != 2 || locks.keys[0] != locks.keys[1] || !f.service.RoomLeaseValid(room.String(), session.Generation) {
				t.Fatalf("live generation did not recover: locks=%d error=%v", locks.calls, err)
			}
			if _, err = f.service.Claim(context.Background(), session.Reference, f.user); err != nil {
				t.Fatal("recovered generation could not attach", err)
			}
			if err = f.service.RefreshRoomLeases(context.Background()); err != nil || locks.calls != 2 {
				t.Fatal("recovered lock was not retained", err)
			}
			if err = f.service.ReleaseRooms(context.Background()); err != nil || !locks.locks[1].released || f.service.RoomLeaseValid(room.String(), session.Generation) {
				t.Fatal("drain did not retire recovered lock", err)
			}
		})
	}
}
func TestRTCRoomOwnershipFencesAndRetiresThroughResources(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	locks := &rtcTestDMap{}
	members := func(context.Context) ([]olric.Member, error) {
		return []olric.Member{{Name: "127.0.0.1:5300"}, {Name: "127.0.0.1:5400"}}, nil
	}
	f.service.cluster = &rtcCluster{values: locks, members: members, key: RTCNodeKey("127.0.0.1:5300"), rooms: map[string]*rtcRoomLease{}, max: 2}
	session, err := f.join(t, room, "one", false)
	if err != nil {
		t.Fatal(err)
	}
	if locks.calls != 1 || !f.service.RoomLeaseValid(room.String(), session.Generation) {
		t.Fatal("committed claim not active")
	}
	txPrecision, e := f.db.Beginx()
	if e != nil {
		t.Fatal(e)
	}
	persisted, e := f.service.ownerRow(room, txPrecision)
	_ = txPrecision.Rollback()
	if e != nil {
		t.Fatal(e)
	}
	if f.service.cluster.rooms[room.String()].until.After(toTime(persisted["lease_until"])) {
		t.Fatal("hot deadline outlives persisted timestamp precision")
	}
	if _, err = f.service.Authorize(context.Background(), session.Reference, f.user); err != nil {
		t.Fatal(err)
	}
	other := NewRTCService(f.cruds, true, time.Minute, time.Second, 1<<20)
	other.cluster = &rtcCluster{values: locks, members: members, key: RTCNodeKey("127.0.0.1:5400"), lookup: func(context.Context, string) ([]byte, error) {
		return rtcTestAdvertisement("127.0.0.1:5300", f.service.node, "http://a"), nil
	}, rooms: map[string]*rtcRoomLease{}, max: 2}
	if target, err := other.RouteSource(context.Background(), "rtc_session", session.Reference, f.user); err != nil || target != "http://a" {
		t.Fatalf("remote route %q %v", target, err)
	}
	if _, err = other.Claim(context.Background(), session.Reference, f.user); err == nil {
		t.Fatal("remote runtime attached peer")
	}
	locks.locks[0].failure = errors.New("partition")
	if err = f.service.RefreshRoomLeases(context.Background()); err == nil || f.service.RoomLeaseValid(room.String(), session.Generation) {
		t.Fatal("coordination loss kept media alive")
	}
	// A different Olric partition cannot bypass an unexpired SQL generation.
	ctx := database.WithCommitCallbacks(context.Background())
	tx, _ := f.cruds["rtc_room"].BeginTransaction(ctx)
	current, err := other.roomOwner(ctx, room, f.user, tx)
	_ = tx.Rollback()
	if err != nil || current.Node != f.service.node || locks.calls != 1 {
		t.Fatalf("SQL fence bypass: %+v %v", current, err)
	}
	// A graceful release expires through the same protected resource path.
	lease := &rtcRoomLease{lock: locks.locks[0], owner: current, confirmed: true, born: time.Now().Add(-time.Minute)}
	lease.owner.Room = room.String()
	if _, _, err = f.service.writeRoomLease(context.Background(), lease, true); err != nil {
		t.Fatal(err)
	}
	staleBeforeJoin, e := other.FencedSessions(context.Background())
	if e != nil || len(staleBeforeJoin) != 1 {
		t.Fatalf("expired owner was not reconciled without rejoin: %v %v", staleBeforeJoin, e)
	}
	replacement, err := func() (RTCOwner, error) {
		ctx := database.WithCommitCallbacks(context.Background())
		tx, _ := f.cruds["rtc_room"].BeginTransaction(ctx)
		defer tx.Rollback()
		v, e := other.roomOwner(ctx, room, f.user, tx)
		if e == nil {
			e = tx.Commit()
		}
		return v, e
	}()
	if err != nil || replacement.Generation == session.Generation || replacement.Node != other.node {
		t.Fatalf("takeover %+v %v", replacement, err)
	}
	if len(locks.keys) != 2 || locks.keys[0] != room.String() || locks.keys[1] != room.String()+":"+session.Generation {
		t.Fatalf("unexpected ownership lock keys %v", locks.keys)
	}
	if _, err = f.service.Authorize(context.Background(), session.Reference, f.user); err == nil {
		t.Fatal("stale generation authorized")
	}
	stale, err := other.FencedSessions(context.Background())
	if err != nil || len(stale) != 1 || stale[0] != session.Reference {
		t.Fatalf("fenced sessions %v %v", stale, err)
	}
	if err = other.Finish(context.Background(), session.Reference, "owner_lost", time.Time{}, 0, 0); err != nil {
		t.Fatal(err)
	}
	other.setup = 0
	if err = other.RefreshRoomLeases(context.Background()); err != nil {
		t.Fatal(err)
	}
	if other.RoomLeaseValid(room.String(), replacement.Generation) || !locks.locks[1].released {
		t.Fatal("empty room retained capacity")
	}
	tx, _ = f.db.Beginx()
	defer tx.Rollback()
	row, err := other.row("rtc_session", daptinid.InterfaceToDIR(session.Reference), tx)
	if err != nil || row["state"] != "closed" {
		t.Fatalf("session not terminalized: %v %v", row, err)
	}
}
func TestRTCClusterRoutesAreBackendOrigins(t *testing.T) {
	for _, target := range []string{"http://a/path", "http://user:secret@a", "ftp://a", "http://a?x=1"} {
		if ValidateRTCEndpoint(target) == nil {
			t.Fatalf("accepted %q", target)
		}
	}
	if ValidateRTCEndpoint("https://valid.example.com") != nil {
		t.Fatal("valid routes denied")
	}
}

func TestRTCCapacityAndPermissionDenialDoNotCreateOwnershipOrUsage(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	locks := &rtcTestDMap{}
	f.service.cluster = &rtcCluster{values: locks, key: "a", rooms: map[string]*rtcRoomLease{}, max: 1}
	if route, e := f.service.RouteSource(context.Background(), "rtc_room", room.String(), f.user); e != nil || route != "" || locks.calls != 0 {
		t.Fatalf("read-only routing claimed a room %q %v", route, e)
	}
	// A room's ordinary execute permission is checked before metering or Olric.
	tx, _ := f.db.Beginx()
	model := api2go.NewApi2GoModelWithData("rtc_room", nil, 0, nil, map[string]interface{}{"reference_id": room.String()})
	model.SetAttributes(map[string]interface{}{"permission": int64(auth.UserRead | auth.UserUpdate)})
	if _, e := f.cruds["rtc_room"].UpdateWithTransaction(model, rtcRequest(f.admin, "PATCH", "rtc_room"), tx); e != nil {
		t.Fatal(e)
	}
	if e := tx.Commit(); e != nil {
		t.Fatal(e)
	}
	if _, e := f.join(t, room, "denied", false); e == nil || locks.calls != 0 {
		t.Fatal("denied account reached ownership")
	}
	tx, _ = f.db.Beginx()
	model.SetAttributes(map[string]interface{}{"permission": int64(auth.UserCRUD | auth.UserExecute)})
	if _, e := f.cruds["rtc_room"].UpdateWithTransaction(model, rtcRequest(f.admin, "PATCH", "rtc_room"), tx); e != nil {
		t.Fatal(e)
	}
	if e := tx.Commit(); e != nil {
		t.Fatal(e)
	}
	if _, e := f.join(t, room, "accepted", false); e != nil {
		t.Fatal(e)
	}
	if _, e := f.join(t, room, "capacity", false); e == nil {
		t.Fatal("room session capacity bypassed")
	}
	tx, _ = f.db.Beginx()
	defer tx.Rollback()
	sessions, e := GetLimitedReferenceIdByWhereClauseWithTransaction("rtc_session", tx, 10)
	if e != nil || len(sessions) != 1 {
		t.Fatalf("denial persisted sessions %v %v", sessions, e)
	}
	usages, e := GetLimitedReferenceIdByWhereClauseWithTransaction("api_usage", tx, 10, goqu.Ex{"request_type": "rtc_session"})
	if e != nil || len(usages) != 1 {
		t.Fatalf("denial persisted reservations %v %v", usages, e)
	}
	if locks.calls != 1 {
		t.Fatal("denial changed owner")
	}
}

func TestRTCRolledBackRoomClaimDoesNotBlockNextAdmission(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	locks := &rtcTestDMap{}
	f.service.cluster = &rtcCluster{values: locks, key: "a", rooms: map[string]*rtcRoomLease{}, max: 1}
	if _, e := f.join(t, room, "rolled-back", true); e != nil {
		t.Fatal(e)
	}
	session, e := f.join(t, room, "committed", false)
	if e != nil {
		t.Fatal(e)
	}
	if locks.calls != 2 || !locks.locks[0].released || !f.service.RoomLeaseValid(room.String(), session.Generation) {
		t.Fatal("rolled-back lock obstructed admission")
	}
}

func rtcTestAdvertisement(member, node, endpoint string) []byte {
	payload, _ := json.Marshal(rtcNodeAdvertisement{Member: member, Runtime: node, Endpoint: endpoint, Until: time.Now().Add(time.Minute).UnixMilli()})
	return payload
}
func TestRTCDiscoveryRequiresCurrentAdvertisementAndMembership(t *testing.T) {
	const member = "127.0.0.1:5400"
	s := &RTCService{node: "local", cluster: &rtcCluster{key: RTCNodeKey("127.0.0.1:5300")}}
	payload := rtcTestAdvertisement(member, "remote", "https://remote.example.com")
	s.cluster.lookup = func(ctx context.Context, node string) ([]byte, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("unbounded lookup")
		}
		return payload, nil
	}
	s.cluster.members = func(context.Context) ([]olric.Member, error) { return []olric.Member{{Name: member}}, nil }
	if target, err := s.ownerRoute(context.Background(), "remote", RTCNodeKey(member)); err != nil || target != "https://remote.example.com" {
		t.Fatal(target, err)
	}
	for _, data := range [][]byte{[]byte("bad"), rtcTestAdvertisement(member, "old", "https://remote.example.com"), rtcTestAdvertisement("127.0.0.1:5500", "remote", "https://remote.example.com"), rtcTestAdvertisement(member, "remote", "https://user:secret@host")} {
		payload = data
		if _, err := s.ownerRoute(context.Background(), "remote", RTCNodeKey(member)); err == nil {
			t.Fatal("invalid advertisement routed")
		}
	}
	expired, _ := json.Marshal(rtcNodeAdvertisement{Member: member, Runtime: "remote", Endpoint: "https://remote.example.com", Until: time.Now().Add(-time.Second).UnixMilli()})
	payload = expired
	if _, err := s.ownerRoute(context.Background(), "remote", RTCNodeKey(member)); err == nil {
		t.Fatal("expired advertisement routed")
	}
	payload = rtcTestAdvertisement(member, "remote", "https://remote.example.com")
	s.cluster.members = func(context.Context) ([]olric.Member, error) { return nil, nil }
	if _, err := s.ownerRoute(context.Background(), "remote", RTCNodeKey(member)); err == nil {
		t.Fatal("departed member routed")
	}
	s.cluster.members = func(context.Context) ([]olric.Member, error) { return nil, errors.New("unavailable") }
	if _, err := s.ownerRoute(context.Background(), "remote", RTCNodeKey(member)); err == nil {
		t.Fatal("membership failure routed")
	}
	s.cluster.lookup = func(context.Context, string) ([]byte, error) { return nil, olric.ErrKeyNotFound }
	if _, err := s.ownerRoute(context.Background(), "remote", RTCNodeKey(member)); err == nil {
		t.Fatal("missing advertisement routed")
	}
	if target, err := s.ownerRoute(context.Background(), s.node, s.cluster.key); err != nil || target != "" {
		t.Fatal("local route depended on advertisement", target, err)
	}
	if _, err := s.ownerRoute(context.Background(), "old-local", s.cluster.key); err == nil {
		t.Fatal("old incarnation routed")
	}
}

type rtcTestAdvertisements struct {
	olric.DMap
	payload []byte
	key     string
	err     error
}

func (d *rtcTestAdvertisements) Put(ctx context.Context, key string, value interface{}, options ...olric.PutOption) error {
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("unbounded advertisement")
	}
	if len(options) != 1 {
		return errors.New("missing expiry option")
	}
	d.payload = append([]byte(nil), value.([]byte)...)
	d.key = key
	return d.err
}

func TestRTCAdvertisementLifecycle(t *testing.T) {
	ads := &rtcTestAdvertisements{}
	s := &RTCService{node: "incarnation", cluster: &rtcCluster{member: "127.0.0.1:5400", endpoint: "https://local.example.com", advertisements: ads}}
	if s.NodeAdvertisementReady() == nil {
		t.Fatal("unpublished node ready")
	}
	if err := s.RefreshNodeAdvertisement(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := s.NodeAdvertisementReady(); err != nil {
		t.Fatal(err)
	}
	var ad rtcNodeAdvertisement
	if err := json.Unmarshal(ads.payload, &ad); err != nil {
		t.Fatal(err)
	}
	if ad.Runtime != s.node || ads.key != s.node || ad.Endpoint != s.cluster.endpoint || ad.Member != s.cluster.member || ad.Until <= time.Now().UnixMilli() {
		t.Fatal("wrong advertisement", ad)
	}
	ads.err = errors.New("cache down")
	if s.RefreshNodeAdvertisement(context.Background()) == nil || s.NodeAdvertisementReady() == nil {
		t.Fatal("publication failure stayed ready")
	}
	ads.err = nil
	s.RefreshNodeAdvertisement(context.Background())
	s.Quiesce()
	if err := s.WithdrawNodeAdvertisement(context.Background()); err != nil {
		t.Fatal(err)
	}
	if json.Unmarshal(ads.payload, &ad) != nil || ad.Runtime != s.node || ad.Until != 0 || ad.Endpoint != "" || s.NodeAdvertisementReady() == nil {
		t.Fatal("drain kept advertisement")
	}
	ads.payload = nil
	s.RefreshNodeAdvertisement(context.Background())
	if ads.payload != nil {
		t.Fatal("quiesced runtime republished")
	}
}

func TestRTCNodeEndpointUpdatesAndRemovalUseSameIncarnation(t *testing.T) {
	ads := &rtcTestAdvertisements{}
	s := &RTCService{node: "same-runtime", cluster: &rtcCluster{member: "127.0.0.1:5400", endpoint: "https://old.example.com", advertisements: ads}}
	s.RefreshNodeAdvertisement(context.Background())
	if err := s.SetNodeEndpoint("https://new.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := s.RefreshNodeAdvertisement(context.Background()); err != nil {
		t.Fatal(err)
	}
	var ad rtcNodeAdvertisement
	json.Unmarshal(ads.payload, &ad)
	if ad.Runtime != s.node || ad.Endpoint != "https://new.example.com" {
		t.Fatal("node update replaced runtime", ad)
	}
	if err := s.SetNodeEndpoint("http://user:secret@invalid"); err == nil {
		t.Fatal("invalid endpoint accepted")
	}
	s.RefreshNodeAdvertisement(context.Background())
	json.Unmarshal(ads.payload, &ad)
	if ad.Endpoint != "https://new.example.com" {
		t.Fatal("invalid update replaced working route")
	}
	s.SetNodeEndpoint("")
	s.RefreshNodeAdvertisement(context.Background())
	json.Unmarshal(ads.payload, &ad)
	if ad.Until != 0 || ad.Endpoint != "" || ad.Runtime != s.node {
		t.Fatal("removed endpoint retained route", ad)
	}
}

func TestRTCLocalDrainRetainsLeaseUntilDurableRetirement(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	locks := &rtcTestDMap{}
	f.service.cluster = &rtcCluster{values: locks, key: RTCNodeKey("127.0.0.1:5300"), rooms: map[string]*rtcRoomLease{}, max: 2}
	session, err := f.join(t, room, "before-local-drain", false)
	if err != nil {
		t.Fatal(err)
	}
	f.service.Quiesce()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	// Drain cancels the refresh loop before it retires SQL ownership.
	if err := f.service.RefreshRoomLeases(canceled); err == nil || f.service.RoomLeaseValid(room.String(), session.Generation) {
		t.Fatal("cancelled refresh did not fence local forwarding")
	}
	if f.service.ReleaseRooms(canceled) == nil || len(f.service.cluster.rooms) != 1 || locks.locks[0].released {
		t.Fatal("failed retirement discarded its admission barrier")
	}
	if err := f.service.ReleaseRooms(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.service.cluster.rooms) != 0 || !locks.locks[0].released {
		t.Fatal("retired lease retained operational lock")
	}
	stale, err := f.service.FencedSessions(context.Background())
	if err != nil || len(stale) != 1 || stale[0] != session.Reference {
		t.Fatalf("drain left SQL generation live: %v %v", stale, err)
	}
	if _, err := f.join(t, room, "after-local-drain", false); err == nil {
		t.Fatal("retired generation admitted work")
	}
	if err := f.service.DrainLocalSessions(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestRTCPostgresAdmissionContentionPreservesOnlyExistingLease(t *testing.T) {
	dsn := os.Getenv("DAPTIN_TEST_RTC_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set DAPTIN_TEST_RTC_POSTGRES_DSN to an empty disposable PostgreSQL database")
	}
	db, err := database.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(3)
	t.Cleanup(func() { statementbuilder.InitialiseStatementBuilder("sqlite3") })
	f := rtcFixtureOnDB(t, db)
	room := f.room(t, f.user)
	locks := &rtcTestDMap{}
	f.service.cluster = &rtcCluster{values: locks, key: "local", rooms: map[string]*rtcRoomLease{}, max: 2}
	session, err := f.join(t, room, "busy-room", false)
	if err != nil {
		t.Fatal(err)
	}
	lease := f.service.cluster.rooms[room.String()]
	if !lease.confirmed {
		t.Fatal("initial admission did not commit its lease")
	}
	before := lease.until
	tx, err := db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = f.service.join(context.Background(), f.user, room, "concurrent-admission", tx); err != nil {
		t.Fatal(err)
	}
	if err = f.service.RefreshRoomLeases(context.Background()); err != nil {
		t.Fatal(err)
	}
	if locks.locks[0].renewals != 0 || !before.Equal(lease.until) || !f.service.RoomLeaseValid(room.String(), session.Generation) {
		t.Fatal("busy renewal changed the existing lease")
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err = f.service.RefreshRoomLeases(context.Background()); err != nil {
		t.Fatal(err)
	}
	if locks.locks[0].renewals != 1 || !f.service.RoomLeaseValid(room.String(), session.Generation) {
		t.Fatal("room did not resume renewal after admission released its lock")
	}
	// Simulate SIGSTOP during an Olric renewal. No client cancellation can
	// run on that process. A survivor must still admit the unexpired SQL
	// generation within the same three seconds as the failover harness.
	other := NewRTCService(f.cruds, true, time.Minute, 15*time.Second, 1<<20)
	other.cluster = &rtcCluster{values: &rtcTestDMap{}, key: "survivor", rooms: map[string]*rtcRoomLease{}, max: 2}
	locks.locks[0].onLease = func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		admission, err := f.cruds["rtc_session"].BeginTransaction(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer admission.Rollback()
		joined, err := other.join(ctx, f.user, room, "paused-renewal", admission)
		if err != nil {
			t.Fatal(err)
		}
		if joined.Generation != session.Generation {
			t.Fatal("paused renewal bypassed the existing generation")
		}
	}
	if _, _, err = f.service.writeRoomLease(context.Background(), lease, false); err == nil || locks.locks[0].renewals != 2 {
		t.Fatal("suspended owner committed a renewal after PostgreSQL expired its transaction")
	}
	locks.locks[0].onLease = nil

	tx, err = db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = f.service.join(context.Background(), f.user, room, "expired-admission", tx); err != nil {
		t.Fatal(err)
	}
	lease.until = time.Now().Add(-time.Second)
	if err = f.service.RefreshRoomLeases(context.Background()); err == nil || locks.locks[0].renewals != 2 || f.service.RoomLeaseValid(room.String(), session.Generation) {
		t.Fatal("contended room revived an expired lease")
	}
}

// Observe driver calls, including explicit prepares, without measuring
// machine speed or counting SQLite's internal statement recompilations.
type rtcReadProbe struct {
	sqlite3.SQLiteDriver
	reads      int
	cancelRoom context.CancelFunc
}

func (p *rtcReadProbe) Driver() driver.Driver { return &p.SQLiteDriver }
func (p *rtcReadProbe) Connect(context.Context) (driver.Conn, error) {
	c, err := p.Open(":memory:")
	if err != nil {
		return nil, err
	}
	return &rtcReadConn{c.(*sqlite3.SQLiteConn), p}, nil
}

type rtcReadConn struct {
	*sqlite3.SQLiteConn
	probe *rtcReadProbe
}

func (c *rtcReadConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.probe.reads++
	if c.probe.cancelRoom != nil && strings.Contains(q, "rtc_room_rtc_room_id_has_usergroup_usergroup_id") {
		c.probe.cancelRoom()
		return nil, context.Canceled
	}
	return c.SQLiteConn.QueryContext(ctx, q, args)
}

func (c *rtcReadConn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	c.probe.reads++
	return c.SQLiteConn.PrepareContext(ctx, q)
}

func TestRTCClusterPublisherAttachmentQueryBudget(t *testing.T) {
	probe := &rtcReadProbe{}
	db := sqlx.NewDb(sql.OpenDB(probe), "sqlite3")
	defer db.Close()
	db.SetMaxOpenConns(1)
	f := rtcFixtureOnDB(t, db)
	room := f.room(t, f.user)
	f.service.cluster = &rtcCluster{values: &rtcTestDMap{}, key: "local", rooms: map[string]*rtcRoomLease{}, max: 2}
	session, err := f.join(t, room, "attach", false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tx, err := db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, kind := range []string{"audio", "video"} {
		_, err = f.service.streamControl(ctx, f.user, "rtc_session", "publish", daptinid.InterfaceToDIR(session.Reference), map[string]interface{}{"track_id": kind, "kind": kind}, tx)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err = f.service.Claim(ctx, session.Reference, f.user); err != nil {
		t.Fatal(err)
	}
	// Keep a two-track publisher below 40 driver reads in its initial
	// authorization window, including the owner and both stream grants.
	probe.reads = 0
	streams, _, err := f.service.StreamView(ctx, session.Reference, f.user)
	if err != nil || len(streams) != 2 || probe.reads == 0 || probe.reads > 40 {
		t.Fatalf("publisher attachment: streams=%d driver reads=%d err=%v", len(streams), probe.reads, err)
	}

	// Cancel the final room group lookup. The persisted owner can still
	// match CanExecute, but incomplete validation cannot authorize an offer.
	offer, cancel := context.WithCancel(ctx)
	defer cancel()
	probe.cancelRoom = cancel
	if _, err := f.service.Authorize(offer, session.Reference, f.user); !errors.Is(err, context.Canceled) || offer.Err() == nil {
		t.Fatalf("authorization after cancelled room lookup: %v", err)
	}
}
