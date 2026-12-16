package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
)

func TestRestartActionAuthorizationAndConfigurationReloadRealE2E(t *testing.T) {
	f := startDaptinE2E(t, transportE2EDaptinOptions{})
	endpoint := f.URL + "/action/world/restart_daptin"
	payload := map[string]interface{}{"attributes": map[string]interface{}{}}
	// This maintenance action must be private even during bootstrap.
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, endpoint, "", payload, http.StatusForbidden)
	member := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, "", "restart-member")
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, endpoint, member, payload, http.StatusForbidden)
	admin := accessGroupsE2ESignupSigninAdmin(t, f.Client, f.URL)
	for _, caller := range []string{"", member} {
		accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, endpoint, caller, payload, http.StatusForbidden)
	}

	readLimit := func(want string) {
		t.Helper()
		request, err := http.NewRequest(http.MethodGet, f.URL+"/api/world", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+admin)
		response, err := f.Client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		_, _ = io.Copy(io.Discard, response.Body)
		if response.StatusCode != http.StatusOK || response.Header.Get("X-RateLimit-Limit") != want {
			t.Fatalf("world status=%d limit=%q, want 200 and %s", response.StatusCode, response.Header.Get("X-RateLimit-Limit"), want)
		}
	}
	readLimit("500")
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "limit.rate", `{"version":"1","limits":{"/api/world":17}}`)
	readLimit("500") // Persisting startup configuration alone does not reload it.

	for attempt := 0; attempt < 2; attempt++ {
		result := accessGroupsE2ERequestJSON(t, f.Client, http.MethodPost, endpoint, admin, payload, http.StatusOK)
		if responseType, _ := accessGroupsE2EFindString(result, "ResponseType"); responseType != "Restart" {
			t.Fatalf("restart response=%#v", result)
		}
		waitForAdminRestart(t, f.Client, f.URL)
		readLimit("17") // The same JWT still works, and startup read the new config.
		// The restored action survives schema initialization on every restart.
		accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "action", "action_name", "restart_daptin")
		for _, caller := range []string{"", member} {
			accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, endpoint, caller, payload, http.StatusForbidden)
		}
	}

	// Restart access follows persisted administrator membership, including revocation.
	memberID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", "restart-member@test.local")
	groupID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "usergroup", "name", "administrators")
	link := map[string]interface{}{"data": []interface{}{map[string]interface{}{"type": "usergroup", "id": groupID}}}
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/user_account/"+memberID, admin, map[string]interface{}{
		"data": map[string]interface{}{"type": "user_account", "id": memberID,
			"relationships": map[string]interface{}{"usergroup_id": link}},
	}, http.StatusOK)
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, endpoint, member, payload, http.StatusOK)
	waitForAdminRestart(t, f.Client, f.URL)
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodDelete, f.URL+"/api/user_account/"+memberID+"/relationships/usergroup_id", admin, link, http.StatusNoContent)
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, endpoint, member, payload, http.StatusForbidden)
	readLimit("17")
}

func TestRestartAttemptSurvivesLostReplyRealE2E(t *testing.T) {
	f := startDaptinE2E(t, transportE2EDaptinOptions{})
	member := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, "", "restart-receipt-member")
	admin := accessGroupsE2ESignupSigninAdmin(t, f.Client, f.URL)
	endpoint := f.URL + "/action/world/restart_daptin"
	statusEndpoint := f.URL + "/action/world/restart_attempt_status"
	attemptID := uuid.NewString()
	payload := `{"attributes":{"attempt_id":"` + attemptID + `"}}`
	accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "world", "table_name", "restart_attempt")
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, f.URL+"/api/restart_attempt", member,
		accessGroupsE2ERecordPayload("restart_attempt", "", map[string]interface{}{"attempt_id": attemptID}), http.StatusForbidden)

	attemptPayload := func(id string) map[string]interface{} {
		return map[string]interface{}{"attributes": map[string]interface{}{"attempt_id": id}}
	}
	checkReceipt := func(wantID string) {
		t.Helper()
		response := accessGroupsE2ERequestJSON(t, f.Client, http.MethodPost, statusEndpoint, admin, attemptPayload(wantID), http.StatusOK)
		responseType, _ := accessGroupsE2EFindString(response, "ResponseType")
		id, _ := accessGroupsE2EFindString(response, "attempt_id")
		status, _ := accessGroupsE2EFindString(response, "status")
		if responseType != "restart.accepted" || id != wantID || status != "accepted" {
			t.Fatalf("unexpected restart receipt: %#v", response)
		}
	}
	readMarker := func() string {
		t.Helper()
		response := davE2ERequest(f.Client, http.MethodGet, f.URL+"/_config/backend/runtime.restart", admin, "", "", nil)
		davE2EExpect(t, response, http.StatusOK)
		return response.body
	}
	lookup := func(token string, status int) {
		t.Helper()
		accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, statusEndpoint, token, attemptPayload(attemptID), status)
	}

	before := readMarker()
	lookup(admin, http.StatusNotFound)
	for _, caller := range []string{"", member} {
		lookup(caller, http.StatusForbidden)
		davE2EExpect(t, davE2ERequest(f.Client, http.MethodPost, endpoint, caller, "application/json", payload, nil), http.StatusForbidden)
	}
	davE2EExpect(t, davE2ERequest(f.Client, http.MethodPost, endpoint, admin, "application/json", `{"attributes":{"attempt_id":"invalid"}}`, nil), http.StatusBadRequest)
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, statusEndpoint, admin, attemptPayload("invalid"), http.StatusBadRequest)
	if got := readMarker(); got != before {
		t.Fatal("denied or invalid request changed the restart marker")
	}

	upstream := make(chan davE2EResponse, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstream <- davE2ERequest(f.Client, http.MethodPost, endpoint, admin, "application/json", payload, nil)
		connection, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = connection.Close()
		}
	}))
	defer proxy.Close()
	lost := davE2ERequest(proxy.Client(), http.MethodPost, proxy.URL, "", "application/json", payload, nil)
	if !errors.Is(lost.err, io.EOF) {
		t.Fatalf("expected a lost client reply: %+v", lost)
	}
	davE2EExpect(t, <-upstream, http.StatusOK)
	waitForAdminRestart(t, f.Client, f.URL)
	first := readMarker()
	if first == before {
		t.Fatal("initial request did not change the marker")
	}
	checkReceipt(attemptID)
	lookup(member, http.StatusForbidden)
	memberID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", "restart-receipt-member@test.local")
	groupID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "usergroup", "name", "administrators")
	link := map[string]interface{}{"data": []interface{}{map[string]interface{}{"type": "usergroup", "id": groupID}}}
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/user_account/"+memberID, admin, map[string]interface{}{
		"data": map[string]interface{}{"type": "user_account", "id": memberID,
			"relationships": map[string]interface{}{"usergroup_id": link}},
	}, http.StatusOK)
	lookup(member, http.StatusNotFound)
	if got := readMarker(); got != first {
		t.Fatal("lookup changed the restart marker")
	}

	replay := accessGroupsE2ERequestJSON(t, f.Client, http.MethodPost, endpoint, admin, attemptPayload(attemptID), http.StatusOK)
	if responseType, _ := accessGroupsE2EFindString(replay, "ResponseType"); responseType != "restart.accepted" {
		t.Fatalf("unexpected replay response: %#v", replay)
	}
	if id, _ := accessGroupsE2EFindString(replay, "attempt_id"); id != attemptID {
		t.Fatalf("replay did not return the original receipt: %#v", replay)
	}
	if got := readMarker(); got != first {
		t.Fatal("replay changed the restart marker")
	}

	nextID := uuid.NewString()
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, endpoint, admin, attemptPayload(nextID), http.StatusOK)
	waitForAdminRestart(t, f.Client, f.URL)
	if got := readMarker(); got == first {
		t.Fatal("a new attempt ID did not request another restart")
	}
	checkReceipt(nextID)
	checkReceipt(attemptID)
}
