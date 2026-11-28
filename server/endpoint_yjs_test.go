package server

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/permission"
	"github.com/google/uuid"
)

type failingYjsStore struct{ err error }

func (s failingYjsStore) appendUpdate(context.Context, string, []byte) error { return s.err }
func (s failingYjsStore) read(string) ([]byte, error)                        { return nil, s.err }

func yjsTestReferenceId() daptinid.DaptinReferenceId {
	return daptinid.DaptinReferenceId(uuid.MustParse("11111111-1111-1111-1111-111111111111"))
}

func TestCanonicalYjsRoomParts(t *testing.T) {
	referenceId := "11111111-1111-1111-1111-111111111111"
	tests := []struct {
		name      string
		room      string
		canonical bool
	}{
		{name: "database room", room: "document." + referenceId + ".content", canonical: true},
		{name: "standalone name", room: "team-notes", canonical: false},
		{name: "invalid uuid remains standalone", room: "team.shared.notes", canonical: false},
		{name: "extra segment remains standalone", room: "document." + referenceId + ".content.extra", canonical: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			parts, canonical := canonicalYjsRoomParts(test.room)
			if canonical != test.canonical {
				t.Fatalf("canonical=%v, want %v", canonical, test.canonical)
			}
			if canonical && (len(parts) != 3 || parts[0] != "document" || parts[2] != "content") {
				t.Fatalf("unexpected canonical parts: %v", parts)
			}
		})
	}
}

func TestPrepareYjsRoomRejectsUnreadableState(t *testing.T) {
	want := errors.New("malformed resource state")
	if _, err := prepareYjsRoom(failingYjsStore{err: want}, "document.room.content"); !errors.Is(err, want) {
		t.Fatalf("prepareYjsRoom error = %v, want %v", err, want)
	}
}

func TestYjsPermissionAccess(t *testing.T) {
	userReferenceId := yjsTestReferenceId()
	groupReferenceId := daptinid.DaptinReferenceId(uuid.MustParse("22222222-2222-2222-2222-222222222222"))
	otherReferenceId := daptinid.DaptinReferenceId(uuid.MustParse("33333333-3333-3333-3333-333333333333"))
	user := &auth.SessionUser{UserReferenceId: userReferenceId}

	tests := []struct {
		name       string
		permission permission.PermissionInstance
		groups     auth.GroupPermissionList
		allowed    bool
		readOnly   bool
	}{
		{name: "owner update", permission: permission.PermissionInstance{UserId: userReferenceId, Permission: auth.UserUpdate}, allowed: true},
		{name: "owner read", permission: permission.PermissionInstance{UserId: userReferenceId, Permission: auth.UserRead}, allowed: true, readOnly: true},
		{name: "group update", permission: permission.PermissionInstance{UserGroupId: auth.GroupPermissionList{{GroupReferenceId: groupReferenceId, Permission: auth.GroupUpdate}}}, groups: auth.GroupPermissionList{{GroupReferenceId: groupReferenceId}}, allowed: true},
		{name: "group read", permission: permission.PermissionInstance{UserGroupId: auth.GroupPermissionList{{GroupReferenceId: groupReferenceId, Permission: auth.GroupRead}}}, groups: auth.GroupPermissionList{{GroupReferenceId: groupReferenceId}}, allowed: true, readOnly: true},
		{name: "unrelated user", permission: permission.PermissionInstance{UserId: otherReferenceId, Permission: auth.UserCRUD}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			user.Groups = test.groups
			allowed, readOnly := yjsPermissionAccess(permission.PermissionInstance{Permission: auth.GuestPeek | auth.GuestUpdate}, test.permission, user, daptinid.NullReferenceId)
			if allowed != test.allowed || readOnly != test.readOnly {
				t.Fatalf("allowed=%v readOnly=%v, want allowed=%v readOnly=%v", allowed, readOnly, test.allowed, test.readOnly)
			}
		})
	}
}

func TestYjsPermissionAccessEnforcesTablePermissions(t *testing.T) {
	userID := yjsTestReferenceId()
	groupID := daptinid.DaptinReferenceId(uuid.MustParse("22222222-2222-2222-2222-222222222222"))
	adminGroupID := daptinid.DaptinReferenceId(uuid.MustParse("33333333-3333-3333-3333-333333333333"))
	user := &auth.SessionUser{UserReferenceId: userID}
	owner := permission.PermissionInstance{UserId: userID, Permission: auth.UserCRUD}
	editable := permission.PermissionInstance{Permission: auth.GuestPeek | auth.GuestUpdate}
	tests := []struct {
		name              string
		table, row        permission.PermissionInstance
		user              *auth.SessionUser
		allowed, readOnly bool
	}{
		{name: "missing table permission denies owner", row: owner, user: user},
		{name: "table update without peek denies owner", table: permission.PermissionInstance{Permission: auth.GuestUpdate}, row: owner, user: user},
		{name: "table peek alone makes owner read only", table: permission.PermissionInstance{Permission: auth.GuestPeek}, row: owner, user: user, allowed: true, readOnly: true},
		{name: "read only table makes owner read only", table: permission.PermissionInstance{Permission: auth.GuestPeek | auth.GuestRead}, row: owner, user: user, allowed: true, readOnly: true},
		{name: "table and row allow updates", table: editable, row: owner, user: user, allowed: true},
		{name: "table update cannot grant row access", table: editable, user: user},
		{name: "row read only remains read only", table: editable, row: permission.PermissionInstance{UserId: userID, Permission: auth.UserRead}, user: user, allowed: true, readOnly: true},
		{name: "table owner permissions", table: permission.PermissionInstance{UserId: userID, Permission: auth.UserPeek | auth.UserUpdate}, row: owner, user: user, allowed: true},
		{name: "table group permissions", table: permission.PermissionInstance{UserGroupId: auth.GroupPermissionList{{GroupReferenceId: groupID, Permission: auth.GroupPeek | auth.GroupUpdate}}}, row: owner, user: &auth.SessionUser{UserReferenceId: userID, Groups: auth.GroupPermissionList{{GroupReferenceId: groupID}}}, allowed: true},
		{name: "administrator group retains access", user: &auth.SessionUser{UserReferenceId: userID, Groups: auth.GroupPermissionList{{GroupReferenceId: adminGroupID}}}, allowed: true},
		{name: "nil session denied", table: editable, row: owner},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			allowed, readOnly := yjsPermissionAccess(test.table, test.row, test.user, adminGroupID)
			if allowed != test.allowed || readOnly != test.readOnly {
				t.Fatalf("allowed=%v readOnly=%v, want allowed=%v readOnly=%v", allowed, readOnly, test.allowed, test.readOnly)
			}
		})
	}
}

func TestAuthorizeYjsRoomRejectsNilSession(t *testing.T) {
	room, readOnly, status, err := authorizeYjsRoom(nil, nil, "document", yjsTestReferenceId().String(), "content")
	if room != "" || readOnly || status != http.StatusUnauthorized || err != nil {
		t.Fatalf("room=%q readOnly=%v status=%d err=%v", room, readOnly, status, err)
	}
}
