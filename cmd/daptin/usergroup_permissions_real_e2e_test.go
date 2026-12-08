package main

import (
	"net/http"
	"testing"

	"github.com/daptin/daptin/server/auth"
)

func TestUsergroupReadPermissionsRealE2E(t *testing.T) {
	fixture := startDaptinE2E(t, transportE2EDaptinOptions{})
	client, base := fixture.Client, fixture.URL
	admin := fixture.SignupAdmin(t)
	member := accessGroupsE2ESignupSigninUser(t, client, base, admin, "group-reader")
	memberID := accessGroupsE2EFindResourceID(t, client, base, admin, "user_account", "email", "group-reader@test.local")
	const groupName = "reporting-team"
	groupID := accessGroupsE2ECreateUsergroup(t, client, base, admin, groupName)
	adminGroupID := accessGroupsE2EFindResourceID(t, client, base, admin, "usergroup", "name", "administrators")
	groupURL := base + "/api/usergroup/" + groupID

	for _, id := range []string{adminGroupID, groupID} {
		accessGroupsE2EAssertStatus(t, client, http.MethodGet, base+"/api/usergroup/"+id, admin, nil, http.StatusOK)
		accessGroupsE2EAssertStatus(t, client, http.MethodGet, base+"/api/usergroup/"+id, "", nil, http.StatusForbidden)
	}
	accessGroupsE2EAssertListCount(t, client, base, "", "usergroup", 0)
	accessGroupsE2EAssertStatus(t, client, http.MethodGet, groupURL, member, nil, http.StatusForbidden)

	membershipURL := base + "/api/user_account/" + memberID + "/relationships/usergroup_id"
	link := map[string]interface{}{"data": []map[string]string{{"type": "usergroup", "id": groupID}}}
	accessGroupsE2EAssertStatus(t, client, http.MethodPost, membershipURL, admin, link, http.StatusNoContent)
	accessGroupsE2EAssertStatus(t, client, http.MethodGet, groupURL, member, nil, http.StatusOK)
	if got := accessGroupsE2EFindResourceID(t, client, base, member, "usergroup", "name", groupName); got != groupID {
		t.Fatalf("member's group reference = %s, want %s", got, groupID)
	}
	accessGroupsE2EAssertStatus(t, client, http.MethodDelete, membershipURL, admin, link, http.StatusNoContent)
	accessGroupsE2EAssertStatus(t, client, http.MethodGet, groupURL, member, nil, http.StatusForbidden)

	public := accessGroupsE2ERecordPayload("usergroup", groupID, map[string]interface{}{
		"permission": int64(auth.DEFAULT_PERMISSION | auth.GuestRead),
	})
	accessGroupsE2EAssertStatus(t, client, http.MethodPatch, groupURL, admin, public, http.StatusOK)
	accessGroupsE2EAssertStatus(t, client, http.MethodGet, groupURL, "", nil, http.StatusOK)
	accessGroupsE2EAssertListCount(t, client, base, "", "usergroup", 1)
}
