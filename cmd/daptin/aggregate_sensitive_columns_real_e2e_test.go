package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/daptin/daptin/server/auth"
)

func TestAggregateSensitiveColumnsRealE2E(t *testing.T) {
	fixture := startDaptinE2E(t, transportE2EDaptinOptions{schema: "EnableGraphQL: true\n"})
	adminToken := fixture.SignupAdmin(t)

	for _, test := range []struct {
		method  string
		url     string
		payload interface{}
	}{
		{http.MethodGet, fixture.URL + "/aggregate/user_account?group=email&column=email,max(password)", nil},
		{http.MethodPost, fixture.URL + "/aggregate/user_account", map[string]interface{}{
			"group": []string{"email"}, "column": []string{"email", "max(password)"},
		}},
	} {
		accessGroupsE2ERequestJSON(t, fixture.Client, test.method, test.url, adminToken, test.payload, http.StatusBadRequest)
	}

	graphQL := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodPost, fixture.URL+"/graphql", adminToken,
		map[string]interface{}{"query": `query { aggregateUserAccount(group: ["email"], column: ["email", "max(password)"]) { email } }`},
		http.StatusOK)
	if !transportE2EGraphQLHasErrors(graphQL) || !strings.Contains(fmt.Sprint(graphQL), "invalid aggregation query") {
		t.Fatalf("GraphQL aggregate did not reject password: %#v", graphQL)
	}

	accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodGet,
		fixture.URL+"/aggregate/user_account?join=usergroup@eq(user_account.id,usergroup.id)&column=count",
		adminToken, nil, http.StatusOK)
}

func TestAggregateTableReadPermissionRealE2E(t *testing.T) {
	fixture := startDaptinE2E(t, transportE2EDaptinOptions{schema: fmt.Sprintf(`
EnableGraphQL: true
Tables:
  - TableName: aggregate_sample
    IsTopLevel: true
    DefaultPermission: %d
    AccessGroups:
      - Name: users
        Permission: %d
    Columns:
      - Name: value
        DataType: varchar(100)
        ColumnType: label
  - TableName: aggregate_detail
    IsTopLevel: true
    AccessGroups:
      - Name: users
        Permission: %d
  - TableName: aggregate_restricted
    IsTopLevel: true
    AccessGroups:
      - Name: users
        Permission: %d
`, auth.UserRead, auth.GroupRead, auth.GroupRead, auth.GroupRefer)})
	client, base := fixture.Client, fixture.URL
	admin := fixture.SignupAdmin(t)
	user := accessGroupsE2ESignupSigninUser(t, client, base, admin, "aggregate-reader")
	userID := accessGroupsE2EFindResourceID(t, client, base, admin, "user_account", "email", "aggregate-reader@test.local")
	groupID := accessGroupsE2EFindResourceID(t, client, base, admin, "usergroup", "name", "users")
	membershipURL := base + "/api/user_account/" + userID + "/relationships/usergroup_id"
	membership := map[string]interface{}{"data": []map[string]string{{"type": "usergroup", "id": groupID}}}
	accessGroupsE2EAssertStatus(t, client, http.MethodPatch, membershipURL, admin, membership, http.StatusNoContent)
	for _, value := range []string{"first", "second"} {
		accessGroupsE2ECreateRecord(t, client, base, admin, "aggregate_sample", map[string]interface{}{"value": value})
	}

	assertAggregate := func(token, join string, allowed bool) {
		t.Helper()
		query := url.Values{"column": {"count"}}
		payload := map[string]interface{}{"column": []string{"count"}}
		graphArgs := `column: ["count"]`
		if join != "" {
			query.Set("join", join)
			payload["join"] = []string{join}
			graphArgs += fmt.Sprintf(", join: [%q]", join)
		}
		status := http.StatusForbidden
		if allowed {
			status = http.StatusOK
		}
		for _, response := range []interface{}{
			accessGroupsE2ERequestJSON(t, client, http.MethodGet, base+"/aggregate/aggregate_sample?"+query.Encode(), token, nil, status),
			accessGroupsE2ERequestJSON(t, client, http.MethodPost, base+"/aggregate/aggregate_sample", token, payload, status),
		} {
			if allowed {
				rows := accessGroupsE2EDataArray(t, response)
				if len(rows) != 1 || rows[0].(map[string]interface{})["attributes"].(map[string]interface{})["count"] != float64(2) {
					t.Fatalf("expected aggregate over both rows: %#v", response)
				}
			}
		}
		graphQL := accessGroupsE2ERequestJSON(t, client, http.MethodPost, base+"/graphql", token,
			map[string]interface{}{"query": `{ aggregateAggregateSample(` + graphArgs + `) { __typename } }`}, http.StatusOK)
		if allowed {
			result, _ := transportE2EPath(graphQL, "data.aggregateAggregateSample")
			rows, _ := result.([]interface{})
			if transportE2EGraphQLHasErrors(graphQL) || len(rows) != 1 {
				t.Fatalf("expected one GraphQL aggregate result: %#v", graphQL)
			}
		} else if !transportE2EGraphQLHasErrors(graphQL) || !strings.Contains(fmt.Sprint(graphQL), "unauthorized") {
			t.Fatalf("GraphQL aggregate was not denied: %#v", graphQL)
		}
	}

	const readableJoin = "aggregate_detail@eq(aggregate_sample.id,aggregate_detail.id)"
	const restrictedJoin = "aggregate_restricted@eq(aggregate_sample.id,aggregate_restricted.id)"
	assertAggregate(admin, restrictedJoin, true)
	accessGroupsE2EAssertListCount(t, client, base, user, "aggregate_sample", 0)
	assertAggregate(user, "", true)
	assertAggregate(user, readableJoin, true)
	assertAggregate(user, restrictedJoin, false)

	detailID := accessGroupsE2EFindResourceID(t, client, base, admin, "world", "table_name", "aggregate_detail")
	renameDetail := func(name string) {
		t.Helper()
		accessGroupsE2EAssertStatus(t, client, http.MethodPatch, base+"/api/world/"+detailID, admin,
			accessGroupsE2ERecordPayload("world", detailID, map[string]interface{}{"table_name": name}), http.StatusOK)
	}
	renameDetail("aggregate_detail_renamed")
	assertAggregate(user, readableJoin, true)
	renameDetail("aggregate_detail")
	assertAggregate(user, readableJoin, true)

	accessGroupsE2EAssertStatus(t, client, http.MethodDelete, membershipURL, admin, membership, http.StatusNoContent)
	assertAggregate(user, "", false)
}
