package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daptin/daptin/server/auth"
)

const accessGroupsE2ESchema = `
Tables:
  - TableName: public_page
    Permission: 3
    DefaultPermission: 2
    Columns:
      - Name: title
        DataType: varchar(100)
        ColumnType: label

  - TableName: private_note
    Permission: 16384
    DefaultPermission: 1
    AccessGroups:
      - Name: users
        Permission: 114688
    DefaultGroups:
      - Name: users
        Permission: 49152
    Columns:
      - Name: title
        DataType: varchar(100)
        ColumnType: label

  - TableName: owner_note
    Permission: 16384
    DefaultPermission: 256
    AccessGroups:
      - Name: users
        Permission: 114688
    Columns:
      - Name: title
        DataType: varchar(100)
        ColumnType: label

  - TableName: mixed_article
    Permission: 3
    DefaultPermission: 2
    Columns:
      - Name: title
        DataType: varchar(100)
        ColumnType: label

  - TableName: workspace_item
    Permission: 16384
    DefaultPermission: 1
    AccessGroups:
      - Name: users
        Permission: 245760
    Columns:
      - Name: title
        DataType: varchar(100)
        ColumnType: label

  - TableName: action_doc
    Permission: 524288
    AccessGroups:
      - Name: users
        Permission: 524288
    Columns:
      - Name: title
        DataType: varchar(100)
        ColumnType: label

Actions:
  - Name: allowed_action
    Label: Allowed action
    OnType: action_doc
    InstanceOptional: true
    Permission: 0
    AccessGroups:
      - Name: users
        Permission: 524288
    OutFields:
      - Method: ACTIONRESPONSE
        Type: client.notify
        Attributes:
          type: success
          title: Access
          message: allowed

  - Name: denied_action
    Label: Denied action
    OnType: action_doc
    InstanceOptional: true
    Permission: 0
    OutFields:
      - Method: ACTIONRESPONSE
        Type: client.notify
        Attributes:
          type: success
          title: Access
          message: denied
`

func TestAccessGroupsRealAuthorizationScenariosE2E(t *testing.T) {
	options := transportE2EDaptinOptions{schema: accessGroupsE2ESchema, connectionString: filepath.Join(t.TempDir(), "access-groups.db")}
	fixture := startDaptinE2E(t, options)
	baseURL, client := fixture.URL, fixture.Client
	parentTest := t
	adminToken := fixture.SignupAdmin(t)
	userToken := accessGroupsE2ESignupSigninUser(t, client, baseURL, adminToken, "user")
	otherUserToken := accessGroupsE2ESignupSigninUser(t, client, baseURL, adminToken, "other")
	editorToken := accessGroupsE2ESignupSigninUser(t, client, baseURL, adminToken, "editor")
	memberToken := accessGroupsE2ESignupSigninUser(t, client, baseURL, adminToken, "member")

	t.Run("public site", func(t *testing.T) {
		accessGroupsE2ECreateRecord(t, client, baseURL, adminToken, "public_page", map[string]interface{}{"title": "public"})

		accessGroupsE2EAssertListCount(t, client, baseURL, "", "public_page", 1)
		accessGroupsE2EAssertStatus(t, client, http.MethodPost, baseURL+"/api/public_page", "", accessGroupsE2ERecordPayload("public_page", "", map[string]interface{}{"title": "guest write"}), http.StatusForbidden)
	})

	t.Run("private site", func(t *testing.T) {
		accessGroupsE2ECreateRecord(t, client, baseURL, adminToken, "private_note", map[string]interface{}{"title": "private"})

		accessGroupsE2EAssertStatus(t, client, http.MethodGet, baseURL+"/api/private_note", "", nil, http.StatusForbidden)
		accessGroupsE2EAssertListCount(t, client, baseURL, userToken, "private_note", 1)
		accessGroupsE2EAssertStatus(t, client, http.MethodPost, baseURL+"/api/private_note", userToken, accessGroupsE2ERecordPayload("private_note", "", map[string]interface{}{"title": "user private"}), http.StatusCreated)
	})

	t.Run("semi private owner rows", func(t *testing.T) {
		accessGroupsE2ECreateRecord(t, client, baseURL, userToken, "owner_note", map[string]interface{}{"title": "owned by user"})

		accessGroupsE2EAssertListCount(t, client, baseURL, userToken, "owner_note", 1)
		accessGroupsE2EAssertListCount(t, client, baseURL, otherUserToken, "owner_note", 0)
	})

	t.Run("mixed public and private rows", func(t *testing.T) {
		accessGroupsE2ECreateRecord(t, client, baseURL, adminToken, "mixed_article", map[string]interface{}{"title": "public article"})
		privateArticleID := accessGroupsE2ECreateRecord(t, client, baseURL, adminToken, "mixed_article", map[string]interface{}{"title": "private article"})
		accessGroupsE2EAssertStatus(t, client, http.MethodPatch, baseURL+"/api/mixed_article/"+privateArticleID, adminToken, accessGroupsE2ERecordPayload("mixed_article", privateArticleID, map[string]interface{}{"permission": 0}), http.StatusOK)

		accessGroupsE2EAssertListCount(t, client, baseURL, "", "mixed_article", 1)
		accessGroupsE2EAssertListCount(t, client, baseURL, adminToken, "mixed_article", 2)
	})

	t.Run("shared group workspace", func(t *testing.T) {
		editorsGroupID := accessGroupsE2ECreateUsergroup(t, client, baseURL, adminToken, "e2e_editors")
		membersGroupID := accessGroupsE2ECreateUsergroup(t, client, baseURL, adminToken, "e2e_members")
		editorUserID := accessGroupsE2EFindResourceID(t, client, baseURL, adminToken, "user_account", "email", "editor@test.local")
		memberUserID := accessGroupsE2EFindResourceID(t, client, baseURL, adminToken, "user_account", "email", "member@test.local")
		for _, membership := range []struct{ account, group string }{
			{editorUserID, editorsGroupID}, {memberUserID, membersGroupID},
		} {
			accessGroupsE2EAssertStatus(t, client, http.MethodPost, baseURL+"/api/user_account/"+membership.account+"/relationships/usergroup_id", adminToken,
				map[string]interface{}{"data": []map[string]string{{"type": "usergroup", "id": membership.group}}}, http.StatusNoContent)
		}

		// Row grants use the application's configured group permission defaults.
		// The named groups must exist before the table resolves those defaults.
		options.schema = strings.Replace(options.schema, "  - TableName: workspace_item\n", `  - TableName: workspace_item
    DefaultGroups:
      - Name: e2e_editors
        Permission: 180224
      - Name: e2e_members
        Permission: 49152
`, 1)
		fixture.Process.stopProcess()
		fixture = startDaptinE2E(parentTest, options)
		baseURL, client = fixture.URL, fixture.Client

		itemID := accessGroupsE2ECreateRecord(t, client, baseURL, adminToken, "workspace_item", map[string]interface{}{"title": "shared"})

		accessGroupsE2EAssertListCount(t, client, baseURL, editorToken, "workspace_item", 1)
		accessGroupsE2EAssertListCount(t, client, baseURL, memberToken, "workspace_item", 1)
		accessGroupsE2EAssertStatus(t, client, http.MethodPatch, baseURL+"/api/workspace_item/"+itemID, editorToken, accessGroupsE2ERecordPayload("workspace_item", itemID, map[string]interface{}{"title": "edited"}), http.StatusOK)
		accessGroupsE2EAssertStatus(t, client, http.MethodPatch, baseURL+"/api/workspace_item/"+itemID, memberToken, accessGroupsE2ERecordPayload("workspace_item", itemID, map[string]interface{}{"title": "member edit"}), http.StatusForbidden)
	})

	t.Run("action two gate", func(t *testing.T) {
		accessGroupsE2EAssertStatus(t, client, http.MethodPost, baseURL+"/action/action_doc/allowed_action", userToken, map[string]interface{}{"attributes": map[string]interface{}{}}, http.StatusOK)
		accessGroupsE2EAssertStatus(t, client, http.MethodPost, baseURL+"/action/action_doc/denied_action", userToken, map[string]interface{}{"attributes": map[string]interface{}{}}, http.StatusForbidden)
		accessGroupsE2EAssertStatus(t, client, http.MethodPost, baseURL+"/action/action_doc/allowed_action", "", map[string]interface{}{"attributes": map[string]interface{}{}}, http.StatusForbidden)
	})
}

func TestUsergroupListReadPermissionsRealE2E(t *testing.T) {
	fixture := startDaptinE2E(t, transportE2EDaptinOptions{})
	client, base := fixture.Client, fixture.URL
	admin := fixture.SignupAdmin(t)
	member := accessGroupsE2ESignupSigninUser(t, client, base, admin, "group-list-member")
	memberID := accessGroupsE2EFindResourceID(t, client, base, admin, "user_account", "email", "group-list-member@test.local")

	createGroup := func(name string, permission auth.AuthPermission) string {
		t.Helper()
		id := accessGroupsE2ECreateUsergroup(t, client, base, admin, name)
		accessGroupsE2EAssertStatus(t, client, http.MethodPatch, base+"/api/usergroup/"+id, admin,
			accessGroupsE2ERecordPayload("usergroup", id, map[string]interface{}{"permission": int64(permission)}), http.StatusOK)
		return id
	}
	peekOnly := createGroup("list-fixture-a-peek", auth.GuestPeek)
	membersOnly := createGroup("list-fixture-b-members", auth.GroupRead)
	public := createGroup("list-fixture-c-public", auth.GuestRead)
	accessGroupsE2EAssertStatus(t, client, http.MethodPost, base+"/api/user_account/"+memberID+"/relationships/usergroup_id", admin,
		map[string]interface{}{"data": []map[string]string{{"type": "usergroup", "id": membersOnly}}}, http.StatusNoContent)

	assertPage := func(token, page, filter string, wantTotal int, wantID string) {
		t.Helper()
		query := url.Values{"page[number]": {page}, "page[size]": {"1"}, "sort": {"name"}, "query": {filter}}
		response := accessGroupsE2ERequestJSON(t, client, http.MethodGet, base+"/api/usergroup?"+query.Encode(), token, nil, http.StatusOK)
		rows := accessGroupsE2EDataArray(t, response)
		links := response.(map[string]interface{})["links"].(map[string]interface{})
		if links["total"] != float64(wantTotal) {
			t.Fatalf("page %s total = %v, want %d", page, links["total"], wantTotal)
		}
		if wantID == "" {
			if len(rows) != 0 {
				t.Fatalf("page %s returned rows without a Read grant: %#v", page, rows)
			}
		} else if len(rows) != 1 || rows[0].(map[string]interface{})["id"] != wantID {
			t.Fatalf("page %s rows = %#v, want only %s", page, rows, wantID)
		}
	}
	const fixtureGroups = `[{"column":"name","operator":"contains_literal","value":"list-fixture-"}]`
	const peekGroup = `[{"column":"name","operator":"eq","value":"list-fixture-a-peek"}]`
	assertPage("", "1", fixtureGroups, 1, public)
	assertPage("", "1", peekGroup, 0, "")
	assertPage(member, "1", fixtureGroups, 2, membersOnly)
	assertPage(member, "2", fixtureGroups, 2, public)
	assertPage(member, "1", peekGroup, 0, "")
	assertPage(admin, "1", fixtureGroups, 3, peekOnly)
}

func accessGroupsE2ESignupSigninAdmin(t *testing.T, client *http.Client, baseURL string) string {
	t.Helper()

	token := accessGroupsE2ESignupSigninUser(t, client, baseURL, "", "admin")
	accessGroupsE2EAssertStatus(t, client, http.MethodPost, baseURL+"/action/world/become_an_administrator", token, map[string]interface{}{"attributes": map[string]interface{}{}}, http.StatusOK)
	waitForAdminRestart(t, client, baseURL)
	return token
}

func accessGroupsE2ESignupSigninUser(t *testing.T, client *http.Client, baseURL string, adminToken string, localPart string) string {
	t.Helper()

	email := localPart + "@test.local"
	password := "testpass123"
	accessGroupsE2EAssertStatus(t, client, http.MethodPost, baseURL+"/action/user_account/signup", adminToken, map[string]interface{}{
		"attributes": map[string]interface{}{
			"email":           email,
			"password":        password,
			"passwordConfirm": password,
			"name":            localPart,
		},
	}, http.StatusOK)

	response := accessGroupsE2ERequestJSON(t, client, http.MethodPost, baseURL+"/action/user_account/signin", "", map[string]interface{}{
		"attributes": map[string]interface{}{
			"email":    email,
			"password": password,
		},
	}, http.StatusOK)
	token, ok := accessGroupsE2EFindString(response, "value")
	if !ok || token == "" {
		t.Fatalf("signin response did not include token: %#v", response)
	}
	return token
}

func accessGroupsE2ECreateRecord(t *testing.T, client *http.Client, baseURL string, token string, entity string, attributes map[string]interface{}) string {
	t.Helper()

	response := accessGroupsE2ERequestJSON(t, client, http.MethodPost, baseURL+"/api/"+entity, token, accessGroupsE2ERecordPayload(entity, "", attributes), http.StatusCreated)
	id := accessGroupsE2EResourceID(t, response)
	if id == "" {
		t.Fatalf("create %s response did not include id: %#v", entity, response)
	}
	return id
}

func accessGroupsE2ECreateUsergroup(t *testing.T, client *http.Client, baseURL string, token string, name string) string {
	t.Helper()

	response := accessGroupsE2ERequestJSON(t, client, http.MethodPost, baseURL+"/api/usergroup", token, accessGroupsE2ERecordPayload("usergroup", "", map[string]interface{}{"name": name}), http.StatusCreated)
	id := accessGroupsE2EResourceID(t, response)
	if id == "" {
		t.Fatalf("create usergroup response did not include id: %#v", response)
	}
	return id
}

func accessGroupsE2ECreateJoin(t *testing.T, client *http.Client, baseURL string, token string, joinEntity string, attributes map[string]interface{}, permission int64) string {
	t.Helper()

	response := accessGroupsE2ERequestJSON(t, client, http.MethodPost, baseURL+"/api/"+joinEntity, token, accessGroupsE2ERecordPayload(joinEntity, "", attributes), http.StatusCreated)
	id := accessGroupsE2EResourceID(t, response)
	if id == "" {
		t.Fatalf("create %s response did not include id: %#v", joinEntity, response)
	}
	if permission != 0 {
		accessGroupsE2EAssertStatus(t, client, http.MethodPatch, baseURL+"/api/"+joinEntity+"/"+id, token, accessGroupsE2ERecordPayload(joinEntity, id, map[string]interface{}{"permission": permission}), http.StatusOK)
	}
	return id
}

func accessGroupsE2EGrantUsersExecute(t *testing.T, client *http.Client, baseURL, admin, entity, ref string) string {
	t.Helper()
	group := accessGroupsE2EFindResourceID(t, client, baseURL, admin, "usergroup", "name", "users")
	accessGroupsE2ESetGrantPermission(t, client, baseURL, admin, entity, ref, group, auth.GroupExecute)
	return group
}

func accessGroupsE2EGrantActionsExecute(t *testing.T, client *http.Client, baseURL, admin, entity string, names ...string) {
	t.Helper()
	group := accessGroupsE2EFindResourceID(t, client, baseURL, admin, "usergroup", "name", "users")
	for _, name := range names {
		action := accessGroupsE2EFindActionID(t, client, baseURL, admin, entity, name)
		accessGroupsE2ESetGrantPermission(t, client, baseURL, admin, "action", action, group, auth.GroupExecute)
	}
}

func accessGroupsE2ESetGrantPermission(t *testing.T, client *http.Client, baseURL, admin, entity, ref, group string, permission auth.AuthPermission) {
	t.Helper()
	payload := map[string]interface{}{"data": []map[string]interface{}{
		{"type": "usergroup", "id": group, "attributes": map[string]interface{}{"permission": permission}},
	}}
	accessGroupsE2EAssertStatus(t, client, http.MethodPost, baseURL+"/api/"+entity+"/"+ref+"/relationships/usergroup_id",
		admin, payload, http.StatusNoContent)
}

func accessGroupsE2EFindActionID(t *testing.T, client *http.Client, baseURL, admin, entity, name string) string {
	t.Helper()
	world := accessGroupsE2EFindResourceID(t, client, baseURL, admin, "world", "table_name", entity)
	data := accessGroupsE2ERequestJSON(t, client, http.MethodGet, baseURL+"/api/action?page%5Bsize%5D=200", admin, nil, http.StatusOK)
	for _, item := range accessGroupsE2EDataArray(t, data) {
		row := item.(map[string]interface{})
		attrs := row["attributes"].(map[string]interface{})
		if attrs["action_name"] == name && attrs["world_id"] == world {
			return row["id"].(string)
		}
	}
	t.Fatalf("action %s on %s not found", name, entity)
	return ""
}

func accessGroupsE2EFindResourceID(t *testing.T, client *http.Client, baseURL string, token string, entity string, attr string, value string) string {
	t.Helper()

	query := url.Values{}
	query.Set("page[size]", "200")
	response := accessGroupsE2ERequestJSON(t, client, http.MethodGet, baseURL+"/api/"+entity+"?"+query.Encode(), token, nil, http.StatusOK)
	for _, item := range accessGroupsE2EDataArray(t, response) {
		itemMap, _ := item.(map[string]interface{})
		attributes, _ := itemMap["attributes"].(map[string]interface{})
		if attributes[attr] == value {
			if id, ok := itemMap["id"].(string); ok && id != "" {
				return id
			}
		}
	}
	t.Fatalf("%s with %s=%s not found in %#v", entity, attr, value, response)
	return ""
}

func accessGroupsE2EAssertListCount(t *testing.T, client *http.Client, baseURL string, token string, entity string, want int) {
	t.Helper()

	response := accessGroupsE2ERequestJSON(t, client, http.MethodGet, baseURL+"/api/"+entity+"?page%5Bsize%5D=100", token, nil, http.StatusOK)
	if got := len(accessGroupsE2EDataArray(t, response)); got != want {
		t.Fatalf("expected %s list count %d, got %d: %#v", entity, want, got, response)
	}
}

func accessGroupsE2EAssertStatus(t *testing.T, client *http.Client, method string, requestURL string, token string, payload interface{}, want int) {
	t.Helper()
	_ = accessGroupsE2ERequestJSON(t, client, method, requestURL, token, payload, want)
}

func accessGroupsE2ERequestJSON(t *testing.T, client *http.Client, method string, requestURL string, token string, payload interface{}, want int) interface{} {
	t.Helper()

	var body io.Reader
	if payload != nil {
		payloadBytes, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		body = bytes.NewReader(payloadBytes)
	}
	req, err := http.NewRequest(method, requestURL, body)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	if payload != nil {
		if strings.Contains(requestURL, "/api/") {
			req.Header.Set("Content-Type", "application/vnd.api+json")
		} else {
			req.Header.Set("Content-Type", "application/json")
		}
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, requestURL, err)
	}
	defer resp.Body.Close()
	responseBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		t.Fatalf("%s %s returned %d, want %d: %s", method, requestURL, resp.StatusCode, want, string(responseBody))
	}
	if len(bytes.TrimSpace(responseBody)) == 0 {
		return nil
	}
	var decoded interface{}
	if err := json.Unmarshal(responseBody, &decoded); err != nil {
		t.Fatalf("%s %s returned invalid JSON: %v\n%s", method, requestURL, err, string(responseBody))
	}
	return decoded
}

func accessGroupsE2ERecordPayload(entity string, id string, attributes map[string]interface{}) map[string]interface{} {
	data := map[string]interface{}{
		"type":       entity,
		"attributes": attributes,
	}
	if id != "" {
		data["id"] = id
	}
	return map[string]interface{}{"data": data}
}

func accessGroupsE2EDataArray(t *testing.T, response interface{}) []interface{} {
	t.Helper()
	responseMap, ok := response.(map[string]interface{})
	if !ok {
		t.Fatalf("response is not an object: %#v", response)
	}
	data, ok := responseMap["data"].([]interface{})
	if !ok {
		t.Fatalf("response data is not an array: %#v", response)
	}
	return data
}

func accessGroupsE2EResourceID(t *testing.T, response interface{}) string {
	t.Helper()
	responseMap, ok := response.(map[string]interface{})
	if !ok {
		t.Fatalf("response is not an object: %#v", response)
	}
	data, ok := responseMap["data"].(map[string]interface{})
	if !ok {
		t.Fatalf("response data is not an object: %#v", response)
	}
	id, ok := data["id"].(string)
	if !ok {
		t.Fatalf("response data id is not a string: %#v", response)
	}
	return id
}

func accessGroupsE2EFindString(value interface{}, key string) (string, bool) {
	switch typed := value.(type) {
	case map[string]interface{}:
		for k, v := range typed {
			if strings.EqualFold(k, key) {
				if str, ok := v.(string); ok {
					return str, true
				}
			}
			if str, ok := accessGroupsE2EFindString(v, key); ok {
				return str, true
			}
		}
	case []interface{}:
		for _, item := range typed {
			if str, ok := accessGroupsE2EFindString(item, key); ok {
				return str, true
			}
		}
	}
	return "", false
}
