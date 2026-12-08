package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

const queryFilterValidationRealE2ESchema = `
Tables:
  - TableName: filter_probe
    IsTopLevel: true
    Permission: 2097151
    DefaultPermission: 2097151
    Columns:
      - Name: name
        DataType: varchar(100)
        ColumnType: label
        IsNullable: false
        IsIndexed: true
      - Name: private_label
        DataType: varchar(100)
        ColumnType: label
        IsIndexed: true
        IsNullable: true
        ExcludeFromApi: true
        DefaultValue: "'private-fixture-marker'"
      - Name: credential_value
        DataType: varchar(100)
        ColumnType: password
        IsNullable: true
  - TableName: filter_probe_filter_probe_id_has_usergroup_usergroup_id
    DefaultPermission: 32768

Actions:
  - Name: query_filter_lookup
    OnType: filter_probe
    InstanceOptional: true
    Permission: 0
    AccessGroups:
      - Name: users
        Permission: 524288
    InFields:
      - Name: query_filter
        ColumnName: query_filter
        ColumnType: label
        IsNullable: false
    OutFields:
      - Type: filter_probe
        Method: GET
        Attributes:
          query: ~query_filter
  - Name: relation_filter_lookup
    OnType: filter_probe
    InstanceOptional: true
    Permission: 0
    AccessGroups:
      - Name: users
        Permission: 524288
    InFields:
      - Name: relation_filter
        ColumnName: relation_filter
        ColumnType: label
        IsNullable: false
    OutFields:
      - Type: filter_probe
        Method: GET
        Attributes:
          usergroup_id: ~relation_filter
`

func TestQueryFilterValidationRealE2E(t *testing.T) {
	fixture := startDaptinE2E(t, transportE2EDaptinOptions{schema: queryFilterValidationRealE2ESchema})
	baseURL, client, process := fixture.URL, fixture.Client, fixture.Process
	waitForQueryFilterE2EResource(t, baseURL, process)
	adminToken := fixture.SignupAdmin(t)
	resourceURL := baseURL + "/api/filter_probe"

	validQuery := `[{"column":"name","operator":"is","value":"value"}]`
	accessGroupsE2ERequestJSON(t, client, http.MethodGet, queryFilterE2EURL(resourceURL, validQuery), adminToken, nil, http.StatusOK)

	invalidQueries := []struct {
		name  string
		query string
	}{
		{name: "ordinary", query: `[{"column":"does_not_exist","operator":"is","value":"value"}]`},
		{name: "logical group", query: `[{"column":"name","operator":"is","value":"value","logical_group":"group1"},{"column":"does_not_exist","operator":"is","value":"value","logical_group":"group1"}]`},
		{name: "fuzzy", query: `[{"column":"does_not_exist","operator":"fuzzy","value":"value"}]`},
		{name: "mixed fuzzy columns", query: `[{"column":"name,does_not_exist","operator":"fuzzy","value":"value"}]`},
	}

	for _, test := range invalidQueries {
		t.Run(test.name, func(t *testing.T) {
			response := accessGroupsE2ERequestJSON(t, client, http.MethodGet,
				queryFilterE2EURL(resourceURL, test.query), adminToken, nil, http.StatusBadRequest)
			assertConstraintE2EError(t, response, invalidQueryFilterE2EMessage, "does_not_exist")
		})
	}
}

func TestPrivateListColumnsRealE2E(t *testing.T) {
	fixture := startDaptinE2E(t, transportE2EDaptinOptions{schema: "EnableGraphQL: true\n" + queryFilterValidationRealE2ESchema})
	base, client := fixture.URL, fixture.Client
	admin := fixture.SignupAdmin(t)
	user := accessGroupsE2ESignupSigninUser(t, client, base, admin, "private-list-reader")
	ref := accessGroupsE2ECreateRecord(t, client, base, admin, "filter_probe", map[string]interface{}{"name": "visible"})
	listURL := base + "/api/filter_probe"

	const deniedQuery = `[{"column":"private_label","operator":"is","value":"placeholder"}]`
	for _, query := range []string{
		deniedQuery,
		`[{"column":"credential_value","operator":"is","value":"placeholder","logical_group":"group1"}]`,
		`[{"column":"name, private_label","operator":"fuzzy_any","value":"placeholder"}]`,
		`[{"column":"private_label","operator":"fuzzy","value":" "}]`,
		`[{"column":"id","operator":"is","value":0}]`,
	} {
		accessGroupsE2ERequestJSON(t, client, http.MethodGet, queryFilterE2EURL(listURL, query), user, nil, http.StatusBadRequest)
	}
	for _, column := range []string{"-private_label", "credential_value", "id"} {
		query := url.Values{"sort": {"name," + column}}
		accessGroupsE2ERequestJSON(t, client, http.MethodGet, listURL+"?"+query.Encode(), user, nil, http.StatusBadRequest)
	}
	for _, name := range []string{"filter", "filter[]"} {
		for term, want := range map[string]int{"private-fixture-marker": 0, "visible": 1} {
			query := url.Values{name: {term}}
			response := accessGroupsE2ERequestJSON(t, client, http.MethodGet, listURL+"?"+query.Encode(), user, nil, http.StatusOK)
			if rows := accessGroupsE2EDataArray(t, response); len(rows) != want {
				t.Fatalf("%s returned %d rows, want %d", name, len(rows), want)
			}
		}
	}
	query := fmt.Sprintf(`[{"column":"reference_id","operator":"is","value":%q}]`, ref)
	response := accessGroupsE2ERequestJSON(t, client, http.MethodGet, queryFilterE2EURL(listURL, query)+"&sort=name", user, nil, http.StatusOK)
	if rows := accessGroupsE2EDataArray(t, response); len(rows) != 1 {
		t.Fatalf("reference_id filter returned %d rows, want 1", len(rows))
	}

	graphQL := accessGroupsE2ERequestJSON(t, client, http.MethodPost, base+"/graphql", user,
		map[string]interface{}{"query": `{ filter_probe(query: [{column: "private_label", operator: "is", value: "placeholder"}]) { name } }`}, http.StatusOK)
	if !transportE2EGraphQLHasErrors(graphQL) {
		t.Fatalf("GraphQL accepted a private filter column: %#v", graphQL)
	}
	action := accessGroupsE2ERequestJSON(t, client, http.MethodPost, base+"/action/filter_probe/query_filter_lookup", user,
		map[string]interface{}{"attributes": map[string]interface{}{"query_filter": deniedQuery}}, http.StatusBadRequest)
	if !strings.Contains(fmt.Sprint(action), invalidQueryFilterE2EMessage) {
		t.Fatalf("action did not report an invalid filter column: %#v", action)
	}
}

func TestRelationJoinFilterValidationRealE2E(t *testing.T) {
	fixture := startDaptinE2E(t, transportE2EDaptinOptions{schema: queryFilterValidationRealE2ESchema})
	waitForQueryFilterE2EResource(t, fixture.URL, fixture.Process)
	adminToken := fixture.SignupAdmin(t)
	userToken := accessGroupsE2ESignupSigninUser(t, fixture.Client, fixture.URL, adminToken, "relation-filter-user")
	probeID := accessGroupsE2ECreateRecord(t, fixture.Client, fixture.URL, adminToken, "filter_probe", map[string]interface{}{"name": "visible"})
	groupID := accessGroupsE2ECreateUsergroup(t, fixture.Client, fixture.URL, adminToken, "relation-filter-group")
	accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodPatch, fixture.URL+"/api/filter_probe/"+probeID+"/relationships/usergroup_id", adminToken,
		map[string]interface{}{"data": []map[string]interface{}{{"type": "usergroup", "id": groupID}}}, http.StatusNoContent)

	resourceURL := fixture.URL + "/api/filter_probe"
	filterURL := func(value string) string {
		query := url.Values{}
		query.Set("usergroup_id", value)
		return resourceURL + "?" + query.Encode()
	}

	valid := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodGet,
		filterURL(groupID+"@(permission:32768)"), userToken, nil, http.StatusOK)
	if got := len(accessGroupsE2EDataArray(t, valid)); got != 1 {
		t.Fatalf("valid relation filter returned %d rows, want 1: %#v", got, valid)
	}
	unmatched := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodGet,
		filterURL(groupID+"@(permission:0)"), userToken, nil, http.StatusOK)
	if got := len(accessGroupsE2EDataArray(t, unmatched)); got != 0 {
		t.Fatalf("unmatched relation filter returned %d rows, want 0: %#v", got, unmatched)
	}

	invalid := []struct {
		name  string
		value string
	}{
		{"unknown column", groupID + "@(missing:1)"},
		{"private join column", groupID + "@(id:0)"},
		{"unknown column with missing reference", "00000000-0000-0000-0000-000000000000@(missing:1)"},
		{"backtick injection", groupID + "@(permission`<>-1 AND ((SELECT count(*) FROM user_account)>0) OR `name:x)"},
		{"double quote injection", groupID + "@(permission\" OR (SELECT count(*) FROM user_account)>0 OR \"name:x)"},
		{"missing wrapper", groupID + "@permission:32768"},
		{"missing separator", groupID + "@(permission)"},
		{"empty condition", groupID + "@()"},
		{"invalid reference", "not-a-uuid@(permission:32768)"},
	}
	for _, test := range invalid {
		t.Run(test.name, func(t *testing.T) {
			accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodGet,
				filterURL(test.value), userToken, nil, http.StatusBadRequest)
		})
	}
	accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodGet,
		filterURL(groupID+"@(permission` OR 1=1 OR `name:x)"), "", nil, http.StatusBadRequest)

	actionURL := fixture.URL + "/action/filter_probe/relation_filter_lookup"
	validAction := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodPost, actionURL,
		userToken, map[string]interface{}{"attributes": map[string]interface{}{
			"relation_filter": groupID + "@(permission:32768)",
		}}, http.StatusOK)
	invalidAction := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodPost, actionURL,
		userToken, map[string]interface{}{"attributes": map[string]interface{}{
			"relation_filter": groupID + "@(permission` OR 1=1 OR `name:x)",
		}}, http.StatusBadRequest)
	if got := relationFilterActionRowCount(t, validAction); got != 1 {
		t.Fatalf("valid action relation filter returned %d rows, want 1: %#v", got, validAction)
	}
	if !strings.Contains(fmt.Sprint(invalidAction), invalidQueryFilterE2EMessage) {
		t.Fatalf("action did not report an invalid relation filter column: %#v", invalidAction)
	}
}

func relationFilterActionRowCount(t *testing.T, response interface{}) int {
	t.Helper()
	responses, ok := response.([]interface{})
	if !ok || len(responses) != 1 {
		t.Fatalf("expected one action response, got %#v", response)
	}
	result, ok := responses[0].(map[string]interface{})
	if !ok || result["ResponseType"] != "filter_probe" {
		t.Fatalf("unexpected action response: %#v", response)
	}
	rows, ok := result["Attributes"].([]interface{})
	if !ok {
		t.Fatalf("action response has no row list: %#v", response)
	}
	return len(rows)
}

const invalidQueryFilterE2EMessage = "invalid query filter column"

func queryFilterE2EURL(resourceURL, query string) string {
	return resourceURL + "?query=" + url.QueryEscape(query)
}

func waitForQueryFilterE2EResource(t *testing.T, baseURL string, process *transportE2EDaptinProcess) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		response, err := http.Get(baseURL + "/api/filter_probe")
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("filter_probe resource was not registered\n%s", process.logs.String())
}

func TestQueryFilterOperatorValidationRealE2E(t *testing.T) {
	fixture := startDaptinE2E(t, transportE2EDaptinOptions{schema: "EnableGraphQL: true\n" + queryFilterValidationRealE2ESchema})
	waitForQueryFilterE2EResource(t, fixture.URL, fixture.Process)
	admin := fixture.SignupAdmin(t)
	user := accessGroupsE2ESignupSigninUser(t, fixture.Client, fixture.URL, admin, "operator-filter-user")
	accessGroupsE2ECreateRecord(t, fixture.Client, fixture.URL, admin, "filter_probe", map[string]interface{}{"name": "visible"})

	for _, operator := range []string{"#", "unknown", "", "is invalid"} {
		for _, group := range []string{"", "group1"} {
			for _, token := range []string{"", user} {
				query, err := json.Marshal([]map[string]interface{}{{"column": "name", "operator": operator, "value": "visible", "logical_group": group}})
				if err != nil {
					t.Fatal(err)
				}
				response := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodGet,
					queryFilterE2EURL(fixture.URL+"/api/filter_probe", string(query)), token, nil, http.StatusBadRequest)
				assertConstraintE2EError(t, response, "invalid query filter operator", "interface conversion")
			}
		}
	}

	for _, operator := range []string{"=", "is", "eq", "contains_literal", "fuzzy", "fuzzy_any", "fuzzy_all"} {
		query := fmt.Sprintf(`[{"column":"name","operator":%q,"value":"visible"}]`, operator)
		response := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodGet,
			queryFilterE2EURL(fixture.URL+"/api/filter_probe", query), user, nil, http.StatusOK)
		if got := len(accessGroupsE2EDataArray(t, response)); got != 1 {
			t.Fatalf("operator %s returned %d rows, want 1: %#v", operator, got, response)
		}
	}

	for _, operator := range []string{"is", "#"} {
		graphQL := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodPost, fixture.URL+"/graphql", user,
			map[string]interface{}{"query": fmt.Sprintf(`{ filter_probe(query: [{column: "name", operator: %q, value: "visible"}]) { name } }`, operator)}, http.StatusOK)
		if got := transportE2EGraphQLHasErrors(graphQL); got != (operator == "#") {
			t.Fatalf("GraphQL operator %q errors=%v: %#v", operator, got, graphQL)
		}
		query := fmt.Sprintf(`[{"column":"name","operator":%q,"value":"visible"}]`, operator)
		wantStatus := http.StatusOK
		if operator == "#" {
			wantStatus = http.StatusBadRequest
		}
		action := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodPost,
			fixture.URL+"/action/filter_probe/query_filter_lookup", user,
			map[string]interface{}{"attributes": map[string]interface{}{"query_filter": query}}, wantStatus)
		if operator == "#" {
			if !strings.Contains(fmt.Sprint(action), "invalid query filter operator") {
				t.Fatalf("action did not report invalid operator: %#v", action)
			}
		} else if got := relationFilterActionRowCount(t, action); got != 1 {
			t.Fatalf("action returned %d rows, want 1: %#v", got, action)
		}
	}
}
