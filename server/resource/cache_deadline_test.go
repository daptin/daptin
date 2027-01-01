package resource

import (
	"context"
	"testing"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/buraksezer/olric"
	"github.com/daptin/daptin/server/auth"
)

// Model a partition owner that accepts a connection but never answers.
// The finite fallback keeps the pre-fix regression from hanging the suite.
type stalledPermissionCache struct {
	olric.DMap
	unbounded int
}

func (c *stalledPermissionCache) wait(ctx context.Context) error {
	if _, ok := ctx.Deadline(); !ok {
		c.unbounded++
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(300 * time.Millisecond):
		return context.DeadlineExceeded
	}
}
func (c *stalledPermissionCache) Get(ctx context.Context, _ string) (*olric.GetResponse, error) {
	return nil, c.wait(ctx)
}
func (c *stalledPermissionCache) Put(ctx context.Context, _ string, _ interface{}, _ ...olric.PutOption) error {
	return c.wait(ctx)
}
func (c *stalledPermissionCache) Delete(ctx context.Context, _ ...string) (int, error) {
	return 0, c.wait(ctx)
}

func TestPermissionCacheStallUsesDurableAuthority(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	tx, err := f.db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	expectedAdmins := GetAdminReferenceIdWithTransaction(tx)
	cache := &stalledPermissionCache{}
	restore := swapOlricCache(cache)
	defer restore()
	started := time.Now()
	grant := f.cruds["rtc_room"].GetObjectPermissionByReferenceId("rtc_room", room, tx)
	if !grant.CanExecute(f.user.UserReferenceId, f.user.Groups, f.cruds["rtc_room"].AdministratorGroupId) {
		t.Fatal("cache loss denied persisted owner")
	}
	stranger := *f.user
	stranger.UserReferenceId = makeRefId()
	stranger.Groups = nil
	if grant.CanExecute(stranger.UserReferenceId, stranger.Groups, f.cruds["rtc_room"].AdministratorGroupId) {
		t.Fatal("cache loss granted stranger access")
	}
	// Missing SQL authority still denies; a cache timeout is never a grant.
	missing := f.cruds["rtc_room"].GetObjectPermissionByReferenceId("rtc_room", makeRefId(), tx)
	if missing.CanExecute(stranger.UserReferenceId, nil, f.cruds["rtc_room"].AdministratorGroupId) {
		t.Fatal("missing authority granted access")
	}
	// Revocation through the ordinary resource path must remain effective
	// while the cache member is unavailable.
	model := api2go.NewApi2GoModelWithData("rtc_room", nil, 0, nil, map[string]interface{}{"reference_id": room.String()})
	model.SetAttributes(map[string]interface{}{"permission": int64(auth.UserRead | auth.UserUpdate)})
	if _, err := f.cruds["rtc_room"].UpdateWithTransaction(model, rtcRequest(f.admin, "PATCH", "rtc_room"), tx); err != nil {
		t.Fatal(err)
	}
	revoked := f.cruds["rtc_room"].GetObjectPermissionByReferenceId("rtc_room", room, tx)
	if revoked.CanExecute(f.user.UserReferenceId, f.user.Groups, f.cruds["rtc_room"].AdministratorGroupId) {
		t.Fatal("cache loss bypassed persisted execute revocation")
	}
	InvalidateObjectPermissionCache("rtc_room", room)
	InvalidateObjectGroupsCache("rtc_room", 1)
	InvalidateAdminCacheForUser(f.user.UserReferenceId)
	admins := GetAdminReferenceIdWithTransaction(tx)
	if len(admins) != len(expectedAdmins) {
		t.Fatal("cache loss changed persisted administrator membership")
	}
	for ref := range expectedAdmins {
		if !admins[ref] {
			t.Fatal("cache loss changed administrator membership")
		}
	}
	if IsAdminWithTransaction(&auth.SessionUser{UserId: f.user.UserId, UserReferenceId: f.user.UserReferenceId}, tx) {
		t.Fatal("cache loss granted administrator access")
	}
	if cache.unbounded != 0 {
		t.Fatalf("%d unbounded permission cache operations (elapsed %s)", cache.unbounded, time.Since(started))
	}
	if time.Since(started) > 2*time.Second {
		t.Fatal("permission cache waits exceeded bounded budget")
	}
}

// One live tick checks the session for checkpoint, stream and channel access.
// A separate cache timeout per grant used to exhaust the shared peer deadline.
func TestRTCLiveRefreshWithStalledPermissionCache(t *testing.T) {
	f := newRTCFixture(t)
	room := f.room(t, f.user)
	session, err := f.join(t, room, "refresh", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.service.Claim(context.Background(), session.Reference, f.user); err != nil {
		t.Fatal(err)
	}
	defer swapOlricCache(&stalledPermissionCache{})()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err = f.service.Checkpoint(ctx, session.Reference, f.user, time.Now(), 10, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.service.StreamView(ctx, session.Reference, f.user); err != nil {
		t.Fatal(err)
	}
	if _, err = f.service.Channels(ctx, session.Reference, f.user); err != nil {
		t.Fatal(err)
	}
	if err = ctx.Err(); err != nil {
		t.Fatal(err)
	}
}
