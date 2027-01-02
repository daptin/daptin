package resource

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/buraksezer/olric"
	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/database"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/table_info"
	"github.com/doug-martin/goqu/v9"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	log "github.com/sirupsen/logrus"
)

const rtcOwnerTTL = 10 * time.Second
const rtcOwnerSafety = 3 * time.Second
const rtcLeaseRefreshTimeout = time.Second

type RTCOwner struct {
	Reference, Room, Node, Key, Generation string
	Until                                  time.Time
}
type rtcRoomLease struct {
	lock      olric.LockContext
	lockKey   string
	owner     RTCOwner
	until     time.Time
	confirmed bool
	born      time.Time
}
type rtcCluster struct {
	mu             sync.Mutex
	values         olric.DMap
	key            string
	member         string
	endpoint       string
	advertisements olric.DMap
	lookup         func(context.Context, string) ([]byte, error)
	adMu           sync.Mutex
	adUntil        time.Time
	advertised     bool // a timed-out publication may still have committed
	members        func(context.Context) ([]olric.Member, error)
	rooms          map[string]*rtcRoomLease
	max            int
	claiming       int
}

func init() {
	col := func(name, kind, typ string) api2go.ColumnInfo {
		return api2go.ColumnInfo{Name: name, ColumnName: name, ColumnType: kind, DataType: typ, IsIndexed: name == "lease_until"}
	}
	StandardTables = append(StandardTables, table_info.TableInfo{TableName: "rtc_owner", DefaultGroups: adminQueueGroup, DefaultPermission: auth.UserRead | auth.UserPeek, CompositeKeys: [][]string{{"rtc_room_id"}}, Columns: []api2go.ColumnInfo{col("node_id", "label", "varchar(36)"), col("node_key", "label", "varchar(36)"), col("generation", "label", "varchar(36)"), col("lease_until", "datetime", "timestamp")}})
	StandardRelations = append(StandardRelations, api2go.NewTableRelation("rtc_owner", "belongs_to", "rtc_room"), api2go.NewTableRelation("rtc_session", "has_one", "rtc_owner"))
}

// ConfigureCluster attaches the existing Olric client. SQL owns durable fencing;
// the lock and monotonic deadlines guard the live media owner under partitions.
func (s *RTCService) ConfigureCluster(client olric.Client, member, endpoint string, maxRooms int) error {
	if err := ValidateRTCEndpoint(endpoint); err != nil {
		return err
	}
	values, err := client.NewDMap("rtc-rooms")
	if err != nil {
		return err
	}
	ads, err := client.NewDMap("rtc-nodes")
	if err != nil {
		return err
	}
	s.cluster = &rtcCluster{values: values, key: RTCNodeKey(member), member: member, endpoint: endpoint, advertisements: ads, members: client.Members, rooms: map[string]*rtcRoomLease{}, max: maxRooms}
	s.cluster.lookup = func(ctx context.Context, node string) ([]byte, error) {
		value, err := ads.Get(ctx, node)
		if err != nil {
			return nil, err
		}
		return value.Byte()
	}
	return nil
}

type rtcNodeAdvertisement struct {
	Member   string `json:"member"`
	Runtime  string `json:"runtime"`
	Endpoint string `json:"endpoint"`
	Until    int64  `json:"until"`
}

// RefreshNodeAdvertisement shares the runtime's existing bounded refresh lifecycle.
func (s *RTCService) RefreshNodeAdvertisement(ctx context.Context) error {
	c := s.cluster
	if c == nil {
		return nil
	}
	c.adMu.Lock()
	defer c.adMu.Unlock()
	if s.stopping.Load() {
		return nil
	}
	if c.endpoint == "" {
		return s.withdrawNodeAdvertisement(ctx)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	until := time.Now().Add(rtcOwnerTTL)
	payload, err := json.Marshal(rtcNodeAdvertisement{Member: c.member, Runtime: s.node, Endpoint: c.endpoint, Until: until.UnixMilli()})
	if err == nil {
		c.advertised = true
		err = c.advertisements.Put(ctx, s.node, payload, olric.EX(rtcOwnerTTL))
	}
	if err != nil {
		c.adUntil = time.Time{}
		return err
	}
	c.adUntil = until.Add(-rtcOwnerSafety)
	return nil
}
func (s *RTCService) NodeAdvertisementReady() error {
	c := s.cluster
	if c == nil {
		return nil
	}
	c.adMu.Lock()
	defer c.adMu.Unlock()
	if c.endpoint == "" {
		return nil
	}
	if !time.Now().Before(c.adUntil) {
		return errors.New("RTC node advertisement unavailable")
	}
	return nil
}
func (s *RTCService) WithdrawNodeAdvertisement(ctx context.Context) error {
	c := s.cluster
	if c == nil {
		return nil
	}
	c.adMu.Lock()
	defer c.adMu.Unlock()
	return s.withdrawNodeAdvertisement(ctx)
}

// Caller holds adMu, serializing withdrawal with publication and endpoint changes.
func (s *RTCService) withdrawNodeAdvertisement(ctx context.Context) error {
	c := s.cluster
	if !c.advertised {
		return nil
	}
	c.adUntil = time.Time{}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	// Retain an expired version through the old advertisement window so read
	// repair cannot restore a usable value from a stale replica after deletion.
	payload, err := json.Marshal(rtcNodeAdvertisement{Member: c.member, Runtime: s.node})
	if err != nil {
		return err
	}
	err = c.advertisements.Put(ctx, s.node, payload, olric.EX(rtcOwnerTTL))
	if err == nil {
		c.advertised = false
	}
	return err
}

// SetNodeEndpoint changes only this runtime's advertised origin, not room leases.
func (s *RTCService) SetNodeEndpoint(endpoint string) error {
	if err := ValidateRTCEndpoint(endpoint); err != nil {
		return err
	}
	c := s.cluster
	if c == nil {
		return nil
	}
	c.adMu.Lock()
	defer c.adMu.Unlock()
	if c.endpoint != endpoint {
		c.endpoint = endpoint
		c.adUntil = time.Time{}
	}
	return nil
}

func ownerValue(row map[string]interface{}, room string) RTCOwner {
	return RTCOwner{Reference: daptinid.InterfaceToDIR(row["reference_id"]).String(), Room: room, Node: StringOrEmpty(row["node_id"]), Key: StringOrEmpty(row["node_key"]), Generation: StringOrEmpty(row["generation"]), Until: toTime(row["lease_until"])}
}
func (s *RTCService) ownerRow(room daptinid.DaptinReferenceId, tx *sqlx.Tx) (map[string]interface{}, error) {
	id, err := GetReferenceIdToIdWithTransaction("rtc_room", room, tx)
	if err != nil {
		return nil, err
	}
	refs, err := getLockedReferenceIdsWithTransaction("rtc_owner", tx, 1, goqu.Ex{"rtc_room_id": id})
	if err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return nil, nil
	}
	return getRTCLockedRow("rtc_owner", refs[0], tx)
}
func (s *RTCService) roomOwner(ctx context.Context, room daptinid.DaptinReferenceId, user *auth.SessionUser, tx *sqlx.Tx) (RTCOwner, error) {
	if s.cluster == nil {
		return RTCOwner{Node: s.node}, nil
	}
	c := s.cluster
	started := time.Now()
	if err := s.cruds["rtc_room"].lockRowByWhereWithTransaction(tx, goqu.Ex{"reference_id": room[:]}); err != nil {
		return RTCOwner{}, err
	}
	if s.stopping.Load() {
		return RTCOwner{}, rtcError(503, "RTC admissions unavailable")
	}
	row, err := s.ownerRow(room, tx)
	if err != nil {
		return RTCOwner{}, err
	}
	now, err := AgentDatabaseTime(tx)
	if err != nil {
		return RTCOwner{}, err
	}
	if row != nil {
		owner := ownerValue(row, room.String())
		if owner.Until.After(now) {
			if owner.Node == s.node {
				c.mu.Lock()
				lease := c.rooms[room.String()]
				valid := lease != nil && lease.owner.Generation == owner.Generation && time.Now().Before(lease.until)
				c.mu.Unlock()
				if !valid {
					return owner, rtcError(503, "RTC room lease unavailable")
				}

			}
			return owner, nil
		}
	}
	// Holding the room's SQL lock proves a previous claim has finished. If
	// its generation was never persisted, release that rolled-back operational
	// lock before admitting the next attempt; no transaction hook is needed.
	c.mu.Lock()
	abandoned := c.rooms[room.String()]
	if abandoned != nil && !abandoned.confirmed && (row == nil || row["generation"] != abandoned.owner.Generation) {
		abandoned.until = time.Time{}
		delete(c.rooms, room.String())
	} else {
		abandoned = nil
	}
	c.mu.Unlock()
	if abandoned != nil {
		release, cancelRelease := context.WithTimeout(ctx, time.Second)
		_ = abandoned.lock.Unlock(release)
		cancelRelease()
	}
	c.mu.Lock()
	if len(c.rooms)+c.claiming >= c.max && c.rooms[room.String()] == nil {
		c.mu.Unlock()
		return RTCOwner{}, rtcError(429, "RTC room capacity reached")
	}
	c.claiming++
	c.mu.Unlock()
	defer func() { c.mu.Lock(); c.claiming--; c.mu.Unlock() }()
	lockCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	// All contenders for the same SQL transition must use the same key.
	// A rejoining member can migrate a retired generation's token back
	// into the DMap. Keep that token out of the successor's lease.
	lockKey := room.String()
	if row != nil {
		lockKey += ":" + StringOrEmpty(row["generation"])
	}
	lock, err := c.values.LockWithTimeout(lockCtx, lockKey, rtcOwnerTTL, time.Second)
	if err != nil {
		log.WithError(err).Warn("RTC room claim coordination failed")
		return RTCOwner{}, rtcError(503, "RTC room coordination unavailable")
	}
	// Persist an exact second; SQL timestamp precision must never make the
	// stored expiry earlier than the monotonic forwarding deadline.
	until := now.Add(rtcOwnerTTL - rtcOwnerSafety).Truncate(time.Second)
	attrs := map[string]interface{}{"rtc_room_id": room.String(), "node_id": s.node, "node_key": c.key, "generation": uuid.NewString(), "lease_until": until.Format(time.RFC3339Nano)}
	written, err := s.streamWrite(ctx, user, "rtc_owner", row, attrs, tx)
	if err != nil {
		release, cancelRelease := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		_ = lock.Unlock(release)
		cancelRelease()
		return RTCOwner{}, err
	}
	owner := ownerValue(written, room.String())
	owner.Until = until
	// A rolled-back admission leaves only a short operational lock. It cannot
	// authorize anything without the matching committed SQL generation.
	lease := &rtcRoomLease{lock: lock, lockKey: lockKey, owner: owner, until: started.Add(until.Sub(now) - time.Millisecond), born: started}
	c.mu.Lock()
	if s.stopping.Load() {
		c.mu.Unlock()
		release, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_ = lock.Unlock(release)
		return RTCOwner{}, rtcError(503, "RTC admissions unavailable")
	}
	c.rooms[room.String()] = lease
	c.mu.Unlock()
	database.OnCommit(ctx, func() {
		c.mu.Lock()
		if c.rooms[room.String()] == lease {
			lease.confirmed = true
		}
		c.mu.Unlock()
	})

	return owner, nil
}
func (s *RTCService) validateOwner(row map[string]interface{}, tx *sqlx.Tx) error {
	if s.cluster == nil {
		if row["node_id"] != s.node {
			return rtcError(409, "RTC session belongs to another runtime; join again with a new request_id")
		}
		return nil
	}
	ownerID, err := ResourceRowInt64(row["rtc_owner_id"])
	if err != nil || ownerID <= 0 {
		return rtcError(409, "RTC session has no room generation; join again")
	}
	ref, err := GetIdToReferenceIdWithTransaction("rtc_owner", ownerID, tx)
	if err != nil {
		return err
	}
	owner, err := s.row("rtc_owner", ref, tx)
	if err != nil {
		return err
	}
	now, err := AgentDatabaseTime(tx)
	if err != nil {
		return err
	}
	if owner["node_id"] != row["node_id"] || owner["generation"] != row["generation"] || !toTime(owner["lease_until"]).After(now) {
		return rtcError(409, "RTC room generation expired; join again")
	}
	roomID, err := ResourceRowInt64(row["rtc_room_id"])
	if err != nil {
		return err
	}
	room, err := GetIdToReferenceIdWithTransaction("rtc_room", roomID, tx)
	if err != nil {
		return err
	}
	if row["node_id"] == s.node && !s.RoomLeaseValid(room.String(), StringOrEmpty(row["generation"])) {
		return rtcError(503, "RTC room coordination unavailable")
	}
	return nil
}
func (s *RTCService) RoomLeaseValid(room, generation string) bool {
	if s.cluster == nil {
		return true
	}
	c := s.cluster
	c.mu.Lock()
	defer c.mu.Unlock()
	lease := c.rooms[room]
	return lease != nil && lease.owner.Generation == generation && time.Now().Before(lease.until)
}

var errRTCRoomBusy = errors.New("RTC room row locked by another transaction")

// RefreshRoomLeases is called by the existing RTC runtime. Losing either the
// Olric lease or the SQL generation fences the local room before its deadline.
func (s *RTCService) RefreshRoomLeases(ctx context.Context) error {
	if s.cluster == nil {
		return nil
	}
	c := s.cluster
	c.mu.Lock()
	leases := make([]*rtcRoomLease, 0, len(c.rooms))
	abandoned := []*rtcRoomLease{}
	for room, v := range c.rooms {
		if v.confirmed {
			leases = append(leases, v)
		} else if !time.Now().Before(v.until) {
			delete(c.rooms, room)
			v.until = time.Time{}
			abandoned = append(abandoned, v)
		}
	}

	c.mu.Unlock()
	for _, v := range abandoned {
		_ = v.lock.Unlock(ctx)
	}
	var workers sync.WaitGroup
	var resultMu sync.Mutex
	var joined error
	jobs := make(chan *rtcRoomLease)
	for i := 0; i < min(8, len(leases)); i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for lease := range jobs {
				started := time.Now()
				leaseCtx, cancel := context.WithTimeout(ctx, rtcLeaseRefreshTimeout)
				retire, validity, err := s.writeRoomLease(leaseCtx, lease, false)
				cancel()
				// Admission holds the same row through all action outcomes. A
				// busy row leaves the previous deadline untouched. Never renew
				// media authority without a committed SQL and Olric renewal.
				if errors.Is(err, errRTCRoomBusy) && ctx.Err() == nil && s.RoomLeaseValid(lease.owner.Room, lease.owner.Generation) {
					continue
				}
				c.mu.Lock()
				if c.rooms[lease.owner.Room] == lease {
					if err != nil || retire {
						lease.until = time.Time{}
						// Drain cancels refresh before ReleaseRooms. Fence media
						// immediately, but keep the token and generation so drain
						// can retire SQL ownership with its own live context.
						if err == nil || !s.stopping.Load() {
							delete(c.rooms, lease.owner.Room)
						}
					} else {
						lease.until = started.Add(validity)
					}
				}
				c.mu.Unlock()
				if retire {
					_ = lease.lock.Unlock(ctx)
				}
				resultMu.Lock()
				joined = errors.Join(joined, err)
				resultMu.Unlock()
			}
		}()
	}
	for _, lease := range leases {
		jobs <- lease
	}
	close(jobs)
	workers.Wait()
	return joined
}

// Both renewal and drain mutate the same protected resource path. Locking the
// room before its owner serializes retirement against new session admission.
func (s *RTCService) writeRoomLease(ctx context.Context, lease *rtcRoomLease, retire bool) (bool, time.Duration, error) {
	started := time.Now()
	ctx = database.WithCommitCallbacks(ctx)
	tx, err := s.cruds["rtc_owner"].BeginTransaction(ctx)
	if err != nil {
		return false, 0, err
	}
	defer tx.Rollback()
	room := daptinid.InterfaceToDIR(lease.owner.Room)
	wait := goqu.Wait
	if !retire && tx.DriverName() == "postgres" {
		// A stopped process cannot cancel its transaction while contacting
		// Olric. PostgreSQL must release that room even before it resumes.
		if err = limitPostgresTransactionIdle(tx, rtcLeaseRefreshTimeout); err != nil {
			return false, 0, err
		}
		wait = goqu.NoWait
	}
	if err = s.cruds["rtc_room"].lockRowWithWait(tx, goqu.Ex{"reference_id": room[:]}, wait); err != nil {
		var state interface{ SQLState() string }
		if wait == goqu.NoWait && errors.As(err, &state) && state.SQLState() == "55P03" {
			return false, 0, errRTCRoomBusy
		}
		return false, 0, err
	}
	row, err := s.ownerRow(room, tx)
	if err != nil {
		return false, 0, err
	}
	now, err := AgentDatabaseTime(tx)
	if err != nil {
		return false, 0, err
	}
	if row == nil || row["node_id"] != s.node || row["generation"] != lease.owner.Generation {
		if retire {
			return true, 0, nil
		} // Another incarnation already fenced this lease.
		return false, 0, rtcError(409, "RTC room ownership lost")
	}
	if !retire && !toTime(row["lease_until"]).After(now) {
		return false, 0, rtcError(409, "RTC room ownership lost")
	}
	if !retire && time.Since(lease.born) > s.setup {
		id, e := GetReferenceIdToIdWithTransaction("rtc_room", room, tx)
		if e != nil {
			return false, 0, e
		}
		active, e := GetLimitedReferenceIdByWhereClauseWithTransaction("rtc_session", tx, 1, goqu.Ex{"rtc_room_id": id, "generation": lease.owner.Generation, "state": goqu.Op{"neq": "closed"}})
		if e != nil {
			return false, 0, e
		}
		retire = len(active) == 0
	}
	var replacement olric.LockContext
	installed := false
	defer func() {
		if replacement != nil && !installed {
			release, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer cancel()
			_ = replacement.Unlock(release)
		}
	}()
	if !retire {
		if !s.RoomLeaseValid(room.String(), lease.owner.Generation) {
			return false, 0, rtcError(409, "RTC room ownership lost")
		}
		// A moving partition can strand a remote renewal until the caller's
		// deadline. Reserve half of the existing budget to resolve the new
		// route with the same token, under the same locked SQL generation.
		attempt, cancel := context.WithTimeout(ctx, rtcLeaseRefreshTimeout/2)
		err = lease.lock.Lease(attempt, rtcOwnerTTL)
		timedOut := errors.Is(attempt.Err(), context.DeadlineExceeded)
		cancel()
		if err != nil && timedOut && ctx.Err() == nil && s.RoomLeaseValid(room.String(), lease.owner.Generation) {
			err = lease.lock.Lease(ctx, rtcOwnerTTL)
		}
		// A partition move can also lose the key between token lookup and expiry update.
		if errors.Is(err, olric.ErrNoSuchLock) || errors.Is(err, olric.ErrKeyNotFound) {
			// Rebalancing can discard an operational lock. The locked,
			// unexpired SQL generation and live local deadline above are
			// required before replacing it; an expired owner cannot revive.
			// Try once. Migration may have restored the key since Lease.
			// Waiting for it to expire would exhaust the refresh budget.
			replacement, err = s.cluster.values.LockWithTimeout(ctx, lease.lockKey, rtcOwnerTTL, 0)
			if errors.Is(err, olric.ErrLockNotAcquired) && ctx.Err() == nil && s.RoomLeaseValid(room.String(), lease.owner.Generation) {
				// Only the original token can confirm a restored lock.
				err = lease.lock.Lease(ctx, rtcOwnerTTL)
			}
		}
		if err != nil {
			return false, 0, err
		}
		if !s.RoomLeaseValid(room.String(), lease.owner.Generation) {
			return false, 0, rtcError(409, "RTC room ownership lost")
		}
	}
	ownerID, err := ResourceRowInt64(row["user_account_id"])
	if err != nil {
		return false, 0, err
	}
	ownerRef, err := GetIdToReferenceIdWithTransaction("user_account", ownerID, tx)
	if err != nil {
		return false, 0, err
	}
	until := now.Add(rtcOwnerTTL - rtcOwnerSafety).Truncate(time.Second)
	if retire {
		until = now.Add(-time.Second)
	}
	_, err = s.streamWrite(ctx, &auth.SessionUser{UserId: ownerID, UserReferenceId: ownerRef}, "rtc_owner", row, map[string]interface{}{"lease_until": until.Format(time.RFC3339Nano)}, tx)
	if err != nil {
		return false, 0, err
	}
	if err = tx.Commit(); err != nil {
		return false, 0, err
	}
	validity := until.Sub(now) - time.Millisecond
	if replacement != nil {
		c := s.cluster
		c.mu.Lock()
		if c.rooms[lease.owner.Room] == lease {
			owner := lease.owner
			owner.Until = until
			c.rooms[lease.owner.Room] = &rtcRoomLease{lock: replacement, lockKey: lease.lockKey, owner: owner, until: started.Add(validity), confirmed: true, born: lease.born}
			installed = true
		}
		c.mu.Unlock()
		if !installed {
			return false, 0, rtcError(409, "RTC room ownership lost")
		}
	}
	return retire, validity, nil
}
func (s *RTCService) ReleaseRooms(ctx context.Context) error {
	if s.cluster == nil {
		return nil
	}
	c := s.cluster
	c.mu.Lock()
	leases := make(map[string]*rtcRoomLease, len(c.rooms))
	for key, lease := range c.rooms {
		leases[key] = lease
	}
	c.mu.Unlock()
	var failures []error
	for key, lease := range leases {
		if _, _, err := s.writeRoomLease(ctx, lease, true); err != nil {
			failures = append(failures, err)
			continue
		}
		c.mu.Lock()
		current := c.rooms[key]
		if current != nil && current.owner.Generation == lease.owner.Generation {
			delete(c.rooms, key)
		} else {
			current = nil
		}
		c.mu.Unlock()
		if current != nil {
			_ = current.lock.Unlock(ctx)
		}
		if current != lease {
			_ = lease.lock.Unlock(ctx)
		}
	}
	return errors.Join(failures...)
}

// RouteSource resolves only backend-owned routing data after the caller's
// normal operation checks. A route never confers resource or account rights.
func (s *RTCService) RouteSource(ctx context.Context, table, reference string, active *auth.SessionUser) (string, error) {
	if s.cluster == nil {
		return "", nil
	}
	ref, err := rtcReference(reference)
	if err != nil {
		return "", err
	}
	tx, err := s.cruds["rtc_session"].BeginTransaction(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	user, err := s.user(active, tx)
	if err != nil {
		return "", err
	}
	var row map[string]interface{}
	switch table {
	case "rtc_session":
		row, _, err = s.authorized(ref, user, tx)
	case "rtc_stream":
		var stream RTCStream
		stream, err = s.stream(ref, user, tx)
		if err == nil {
			row, _, err = s.authorized(daptinid.InterfaceToDIR(stream.Session), stream.Publisher, tx)
		}
	case "rtc_room":
		var room map[string]interface{}
		room, err = s.room(ref, user, false, tx)
		if err != nil {
			return "", err
		}
		if enabled, e := resourceRowBool(room["enable"]); e != nil || !enabled {
			return "", rtcError(403, "RTC room is disabled")
		}
		// Routing is read-only. The normal join action owns first admission,
		// permissions, quota and any room claim in one transaction.
		row, err = s.ownerRow(ref, tx)
		if err != nil {
			return "", err
		}
		now, e := AgentDatabaseTime(tx)
		if e != nil {
			return "", e
		}
		if row == nil || !toTime(row["lease_until"]).After(now) {
			return "", nil
		}
	default:
		return "", rtcError(400, "unsupported RTC route")
	}
	if err != nil {
		return "", err
	}
	// Discovery is bounded network work; release the read transaction first.
	if err := tx.Rollback(); err != nil {
		return "", err
	}
	return s.ownerRoute(ctx, StringOrEmpty(row["node_id"]), StringOrEmpty(row["node_key"]))
}
func (s *RTCService) ownerRoute(ctx context.Context, node, key string) (string, error) {
	if node == s.node {
		return "", nil
	}
	if key == s.cluster.key {
		return "", rtcError(409, "RTC owner incarnation changed; reconnect after fencing")
	}
	lookup, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	payload, err := s.cluster.lookup(lookup, node)
	if err != nil {
		return "", rtcError(503, "RTC owner advertisement unavailable")
	}
	var ad rtcNodeAdvertisement
	if json.Unmarshal(payload, &ad) != nil || ad.Runtime != node || RTCNodeKey(ad.Member) != key || ad.Until <= time.Now().UnixMilli() || ad.Endpoint == "" || ValidateRTCEndpoint(ad.Endpoint) != nil {
		return "", rtcError(503, "RTC owner advertisement invalid or expired")
	}
	members, err := s.cluster.members(lookup)
	if err != nil {
		return "", rtcError(503, "RTC node discovery unavailable")
	}
	for _, member := range members {
		if member.Name == ad.Member {
			return strings.TrimRight(ad.Endpoint, "/"), nil
		}
	}

	return "", rtcError(503, "RTC owner is not a discovered Olric member")
}

// RTCNodeKey keeps the existing bounded persistent key independent of runtime incarnation.
func RTCNodeKey(member string) string {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("daptin/rtc/"+member)).String()
}
func ValidateRTCEndpoint(endpoint string) error {
	if endpoint == "" {
		return nil
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("RTC endpoint requires a trusted HTTP origin")
	}
	return nil
}

func (s *RTCService) FencedSessions(ctx context.Context) ([]string, error) {
	if s.cluster == nil {
		return nil, nil
	}
	tx, err := s.cruds["rtc_session"].BeginTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now, err := AgentDatabaseTime(tx)
	if err != nil {
		return nil, err
	}
	return getRTCFencedSessionReferences(tx, now)
}
