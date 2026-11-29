package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const actionSessionE2ESchema = `
EnableGraphQL: true
Tables:
  - TableName: session_document
    Permission: 2097025
    DefaultPermission: 16256
    Metering:
      on_actions:
        session_switch:
          capture:
            enabled: true
    AccessGroups:
      - Name: users
        Permission: 2080768
    Columns:
      - Name: title
        DataType: varchar(100)
        ColumnType: label
Actions:
  - Name: session_echo
    OnType: session_document
    InstanceOptional: true
    Permission: 32
    OutFields:
      - Type: client.notify
        Method: ACTIONRESPONSE
        Attributes:
          message: allowed
  - Name: session_private
    OnType: session_document
    InstanceOptional: true
    Permission: 0
    OutFields:
      - Type: client.notify
        Method: ACTIONRESPONSE
        Attributes:
          message: private
  - Name: session_update
    OnType: session_document
    InstanceOptional: true
    Permission: 32
    InFields:
      - Name: document_ref
        ColumnName: document_ref
        ColumnType: label
    OutFields:
      - Type: session_document
        Method: PATCH
        Attributes:
          reference_id: ~document_ref
          title: trusted outcome
  - Name: session_switch
    OnType: session_document
    InstanceOptional: true
    Permission: 32
    InFields:
      - Name: user_ref
        ColumnName: user_ref
        ColumnType: label
    OutFields:
      - Type: __as_user
        Method: SWITCH_USER
        Attributes:
          user_reference_id: ~user_ref
      - Type: session_document
        Method: POST
        Attributes:
          title: switched outcome
`

func TestActionSessionIsolationRealE2E(t *testing.T) {
	f := startDaptinE2E(t, transportE2EDaptinOptions{schema: actionSessionE2ESchema})
	admin := f.SignupAdmin(t)
	user := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "session-user")
	adminID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "name", "E2E Admin")
	userID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", "session-user@test.local")
	document := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "session_document", map[string]interface{}{"title": "original"})
	owned := accessGroupsE2ECreateRecord(t, f.Client, f.URL, user, "session_document", map[string]interface{}{"title": "user original"})
	query := func(t *testing.T, token, fields string) map[string]interface{} {
		t.Helper()
		return transportE2EPostJSON(t, f.Client, f.URL+"/graphql", token,
			map[string]interface{}{"query": "mutation { " + fields + " }"}).(map[string]interface{})
	}
	deniedUpdate := fmt.Sprintf(`b: updateSessionDocument(reference_id: %q, title: "unauthorized") { title }`, document)
	deniedAction := `c: executeSessionPrivateOnSessionDocument { ResponseType }`
	assertDenied := func(t *testing.T, response map[string]interface{}) {
		t.Helper()
		data, ok := response["data"].(map[string]interface{})
		if !ok || data["b"] != nil || data["c"] != nil {
			t.Fatalf("forbidden sibling operation succeeded: %#v", response)
		}
		// Both siblings must actually execute their independent checks.
		paths := map[string]bool{}
		for _, raw := range response["errors"].([]interface{}) {
			entry := raw.(map[string]interface{})
			path := entry["path"].([]interface{})
			field := path[0].(string)
			paths[field] = true
			message := entry["message"].(string)
			if (field == "b" || field == "c") && message != "unauthorized" && !strings.Contains(message, "403") {
				t.Fatalf("sibling failed for a reason other than permission denial: %#v", entry)
			}
		}
		if !paths["b"] || !paths["c"] {
			t.Fatalf("missing independent permission failures: %#v", response)
		}
	}
	assertDenied(t, query(t, user, deniedUpdate+" "+deniedAction))

	for _, test := range []struct {
		name, first string
		fails       bool
	}{
		{"successful action", `a: executeSessionEchoOnSessionDocument { ResponseType }`, false},
		{"failed signin", `a: executeSigninOnUserAccount(email: "session-user@test.local", password: "wrong-password") { ResponseType }`, true},
		{"privileged outcome", fmt.Sprintf(`a: executeSessionUpdateOnSessionDocument(document_ref: %q) { ResponseType }`, document), false},
		{"switched outcome", fmt.Sprintf(`a: executeSessionSwitchOnSessionDocument(user_ref: %q) { ResponseType }`, adminID), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			siblingTitle := "sibling " + test.name
			response := query(t, user, test.first+" "+deniedUpdate+" "+deniedAction+
				fmt.Sprintf(` d: updateSessionDocument(reference_id: %q, title: "still original caller") { title }
                    e: addSessionDocument(title: %q) { title }`, owned, siblingTitle))
			assertDenied(t, response)
			data := response["data"].(map[string]interface{})
			if (data["a"] == nil) != test.fails || data["d"] == nil || data["e"] == nil {
				t.Fatalf("action or authorized sibling result incorrect: %#v", response)
			}
			sibling := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "session_document", "title", siblingTitle)
			assertActionForeachE2EAttribute(t, f.Client, f.URL, admin, "session_document", sibling, "user_account_id", userID)
		})
	}
	assertActionForeachE2EAttribute(t, f.Client, f.URL, admin, "session_document", document, "title", "trusted outcome")
	assertActionForeachE2EAttribute(t, f.Client, f.URL, admin, "session_document", owned, "user_account_id", userID)
	switched := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "session_document", "title", "switched outcome")
	assertActionForeachE2EAttribute(t, f.Client, f.URL, admin, "session_document", switched, "user_account_id", adminID)
	usage := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "api_usage", "action_name", "session_switch")
	assertActionForeachE2EAttribute(t, f.Client, f.URL, admin, "api_usage", usage, "user_account_id", userID)
	assertActionForeachE2EAttribute(t, f.Client, f.URL, admin, "api_usage", usage, "state", "completed")

	// REST uses the same handler and must retain privileged backend outcomes.
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, f.URL+"/action/session_document/session_update", user,
		map[string]interface{}{"attributes": map[string]interface{}{"document_ref": document}}, http.StatusOK)
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/session_document/"+document, user,
		accessGroupsE2ERecordPayload("session_document", document, map[string]interface{}{"title": "unauthorized"}), http.StatusForbidden)
	assertActionForeachE2EAttribute(t, f.Client, f.URL, admin, "session_document", document, "title", "trusted outcome")

	// Revoking execute permission must deny admission before the trusted write.
	actionID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "action", "action_name", "session_update")
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/action/"+actionID, admin,
		accessGroupsE2ERecordPayload("action", actionID, map[string]interface{}{"permission": 0}), http.StatusOK)
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, f.URL+"/action/session_document/session_update", user,
		map[string]interface{}{"attributes": map[string]interface{}{"document_ref": owned}}, http.StatusForbidden)
	response := query(t, user, fmt.Sprintf(`a: executeSessionUpdateOnSessionDocument(document_ref: %q) { ResponseType }`, owned))
	if !transportE2EGraphQLHasErrors(response) || response["data"].(map[string]interface{})["a"] != nil {
		t.Fatalf("revoked action admitted through GraphQL: %#v", response)
	}
	assertActionForeachE2EAttribute(t, f.Client, f.URL, admin, "session_document", owned, "title", "still original caller")
}

func TestActionSessionScheduledMeteringRealE2E(t *testing.T) {
	options := transportE2EDaptinOptions{
		schema: actionSessionE2ESchema, connectionString: filepath.Join(t.TempDir(), "scheduled-session.db"),
	}
	f := startDaptinE2E(t, options)
	admin := f.SignupAdmin(t)
	accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "scheduled-caller")
	accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "scheduled-service")
	callerID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", "scheduled-caller@test.local")
	serviceID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", "scheduled-service@test.local")
	attrs, err := json.Marshal(map[string]interface{}{"user_ref": serviceID})
	if err != nil {
		t.Fatal(err)
	}
	taskID := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "task", map[string]interface{}{
		"name": "scheduled-session-switch", "job_type": "action", "entity_name": "session_document",
		"action_name": "session_switch", "schedule": "@every 1s", "active": true,
		"as_user_id": callerID, "attributes": string(attrs),
	})
	f.Process.stopProcess()
	f = startDaptinE2E(t, options)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		response := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/api_usage", admin, nil, http.StatusOK)
		for _, raw := range response.(map[string]interface{})["data"].([]interface{}) {
			row := raw.(map[string]interface{})["attributes"].(map[string]interface{})
			if row["action_name"] != "session_switch" || row["state"] != "completed" {
				continue
			}
			if row["user_account_id"] != callerID {
				t.Fatalf("scheduled action metered the switched account instead of its caller: %#v", row)
			}
			document := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "session_document", "title", "switched outcome")
			assertActionForeachE2EAttribute(t, f.Client, f.URL, admin, "session_document", document, "user_account_id", serviceID)
			accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/task/"+taskID, admin,
				accessGroupsE2ERecordPayload("task", taskID, map[string]interface{}{"active": false}), http.StatusOK)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("scheduled action did not complete metering and its switched-user outcome")
}
