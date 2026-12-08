package main

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/daptin/daptin/server/auth"
)

func TestRelationshipWorkflowsRealE2E(t *testing.T) {
	requireRealE2E(t)
	t.Run("sqlite", func(t *testing.T) {
		testRelationshipWorkflows(t, transportE2EDaptinOptions{connectionString: filepath.Join(t.TempDir(), "relationships.db")}, false)
	})
	t.Run("postgres", func(t *testing.T) {
		if os.Getenv("DAPTIN_E2E_MAIL_POSTGRES_BIN") == "" {
			t.Skip("set DAPTIN_E2E_MAIL_POSTGRES_BIN to run on disposable PostgreSQL")
		}
		testRelationshipWorkflows(t, mailProtocolDatabase(t), false)
	})
	t.Run("postgres-cluster", func(t *testing.T) {
		if os.Getenv("DAPTIN_E2E_MAIL_POSTGRES_BIN") == "" {
			t.Skip("set DAPTIN_E2E_MAIL_POSTGRES_BIN to run on disposable PostgreSQL")
		}
		testRelationshipWorkflows(t, mailProtocolDatabase(t), true)
	})
}

func testRelationshipWorkflows(t *testing.T, options transportE2EDaptinOptions, clustered bool) {
	options.schema = "Tables:\n"
	for _, table := range []string{"work_item", "work_label", "work_project", "work_assignment"} {
		grant := auth.GuestCRUD
		if table == "work_item" {
			grant = auth.GuestPeek | auth.GuestRead | auth.GuestRefer
		}
		options.schema += fmt.Sprintf(`  - TableName: %s
    Permission: %d
    DefaultPermission: %d
    Columns:
      - Name: title
        DataType: varchar(100)
        ColumnType: label
`, table, auth.UserCRUD|grant, auth.UserCRUD|auth.GuestPeek|auth.GuestRead|auth.GuestRefer)
	}
	options.schema += `  - TableName: work_space
    Permission: 3
    DefaultPermission: 384
    DefaultGroups:
      - Name: users
        Permission: 49152
    Columns:
      - Name: title
        DataType: varchar(100)
        ColumnType: label
Relations:
  - Subject: work_item
    Object: work_label
    Relation: has_many
  - Subject: work_item
    Object: work_label
    Relation: has_many
    SubjectName: highlighted_items
    ObjectName: highlights
  - Subject: work_item
    Object: work_label
    Relation: has_many_and_belongs_to_many
    SubjectName: archived_items
    ObjectName: archived_labels
  - Subject: work_item
    Object: work_project
    Relation: has_one
    ObjectName: project_id
  - Subject: work_assignment
    Object: work_item
    Relation: belongs_to
    ObjectName: item_id
  - Subject: work_assignment
    Object: work_label
    Relation: belongs_to
    ObjectName: label_id
  - Subject: work_project
    Object: work_project
    Relation: has_one
    SubjectName: child_projects
    ObjectName: parent_id
`
	var start, startPeer func() *daptinE2EFixture
	if clustered {
		start, startPeer = transportE2EClusterStarter(t, options)
	} else {
		start = func() *daptinE2EFixture { return startDaptinE2E(t, options) }
	}
	fixture := start()
	admin := fixture.SignupAdmin(t)
	reader := fixture
	if startPeer != nil {
		reader = startPeer()
	}
	editor := accessGroupsE2ESignupSigninUser(t, fixture.Client, fixture.URL, admin, "link-editor")
	request := func(method, path, token string, payload interface{}, status int) interface{} {
		t.Helper()
		return accessGroupsE2ERequestJSON(t, fixture.Client, method, fixture.URL+"/api/"+path, token, payload, status)
	}
	create := func(kind, title string) string {
		t.Helper()
		return accessGroupsE2ECreateRecord(t, fixture.Client, fixture.URL, admin, kind, map[string]interface{}{"title": title})
	}
	ref := func(kind, id string) map[string]interface{} {
		return map[string]interface{}{"type": kind, "id": id}
	}
	toMany := func(kind string, ids ...string) map[string]interface{} {
		items := make([]map[string]interface{}, 0, len(ids))
		for _, id := range ids {
			items = append(items, ref(kind, id))
		}
		return map[string]interface{}{"data": items}
	}
	parentPayload := func(kind, id string, attrs map[string]interface{}, relations map[string]interface{}) map[string]interface{} {
		payload := accessGroupsE2ERecordPayload(kind, id, attrs)
		payload["data"].(map[string]interface{})["relationships"] = relations
		return payload
	}
	linkage := func(path, token string, want ...string) {
		t.Helper()
		response := request(http.MethodGet, path, token, nil, http.StatusOK).(map[string]interface{})
		rows := accessGroupsE2EDataArray(t, response)
		got := make([]string, 0, len(rows))
		for _, row := range rows {
			got = append(got, row.(map[string]interface{})["id"].(string))
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s linkage = %v, want %v", path, got, want)
		}
	}
	toOne := func(path, token, kind, id string) {
		t.Helper()
		got := request(http.MethodGet, path, token, nil, http.StatusOK).(map[string]interface{})["data"]
		if id == "" {
			if got != nil {
				t.Fatalf("%s linkage = %#v, want null", path, got)
			}
			return
		}
		row, ok := got.(map[string]interface{})
		if !ok || row["type"] != kind || row["id"] != id {
			t.Fatalf("%s linkage = %#v, want %s/%s", path, got, kind, id)
		}
	}
	setPermission := func(kind, id string, permission auth.AuthPermission) {
		t.Helper()
		request(http.MethodPatch, kind+"/"+id, admin,
			accessGroupsE2ERecordPayload(kind, id, map[string]interface{}{"permission": int64(permission)}), http.StatusOK)
	}

	item := create("work_item", "Prepare invoice")
	otherItem := create("work_item", "File receipt")
	a := create("work_label", "Tax")
	b := create("work_label", "Quarterly")
	c := create("work_label", "Restricted")
	parent := "work_item/" + item
	labels := parent + "/relationships/work_label_id"
	highlights := parent + "/relationships/highlights"
	reverse := "work_label/" + a + "/relationships/work_item_id"

	linkage(labels, admin)
	request(http.MethodPatch, parent, editor, parentPayload("work_item", item, nil,
		map[string]interface{}{"work_label_id": toMany("work_label", a)}), http.StatusForbidden)
	// The parent table admits a reference-only writer for to-one below.
	// Creating a generated join row also requires its own table permission.
	request(http.MethodPatch, labels, editor, toMany("work_label", a), http.StatusForbidden)
	request(http.MethodPatch, labels, admin, map[string]interface{}{"data": ref("work_label", a)}, http.StatusBadRequest)
	request(http.MethodPost, labels, admin, toMany("work_project", a), http.StatusConflict)
	missing := "00000000-0000-4000-8000-000000000001"
	request(http.MethodPost, labels, admin, toMany("work_label", a, missing), http.StatusNotFound)
	linkage(labels, admin)
	request(http.MethodPatch, labels, admin, toMany("work_label", a), http.StatusNoContent)
	linkage(reverse, admin, item)
	request(http.MethodPatch, highlights, admin, toMany("work_label", c), http.StatusNoContent)
	request(http.MethodPatch, labels, admin, toMany("work_label", b), http.StatusNoContent)
	linkage(labels, admin, b)
	request(http.MethodPost, labels, admin, toMany("work_label", a, a), http.StatusNoContent)
	request(http.MethodPost, labels, admin, toMany("work_label", a), http.StatusNoContent)
	linkage(labels, admin, a, b)
	linkage(highlights, admin, c)
	linkage("work_label/"+c+"/relationships/highlighted_items", admin, item)
	linkage(parent+"/work_label_id", admin, a, b)
	linkage("work_item/"+otherItem+"/relationships/work_label_id", admin)

	request(http.MethodPatch, labels, admin, toMany("work_label"), http.StatusNoContent)
	linkage(labels, admin)
	request(http.MethodPost, labels, admin, toMany("work_label", a, b), http.StatusNoContent)
	setPermission("work_label", b, auth.UserCRUD|auth.GuestPeek|auth.GuestRead)
	joinTable := accessGroupsE2EFindResourceID(t, fixture.Client, fixture.URL, admin, "world", "table_name",
		"work_item_work_item_id_has_work_label_work_label_id")
	setPermission("world", joinTable, auth.UserCRUD|auth.GuestPeek|auth.GuestRefer)
	request(http.MethodDelete, labels, admin, toMany("work_label", b), http.StatusNoContent)
	request(http.MethodPost, labels, editor, toMany("work_label", b), http.StatusForbidden)
	linkage(labels, admin, a)
	request(http.MethodPost, labels, admin, toMany("work_label", b), http.StatusNoContent)
	request(http.MethodDelete, labels, editor, toMany("work_label", a, b), http.StatusForbidden)
	linkage(labels, admin, a, b)
	request(http.MethodDelete, labels, admin, toMany("work_label", a, b), http.StatusNoContent)
	request(http.MethodDelete, labels, admin, toMany("work_label", a, b), http.StatusNoContent)
	linkage(labels, admin)
	linkage(highlights, admin, c)
	request(http.MethodGet, "work_label/"+a, admin, nil, http.StatusOK)

	archived := parent + "/relationships/archived_labels"
	linkage(archived, admin)
	linkage(parent+"/archived_labels", admin)
	request(http.MethodPost, archived, admin, toMany("work_label", a), http.StatusNoContent)
	linkage(archived, admin, a)
	linkage(parent+"/archived_labels", admin, a)
	linkage("work_label/"+a+"/relationships/archived_items", admin, item)

	project := create("work_project", "Accounting")
	privateProject := create("work_project", "Internal audit")
	link := parent + "/relationships/project_id"
	request(http.MethodPost, link, admin, nil, http.StatusMethodNotAllowed)
	request(http.MethodPatch, link, admin, map[string]interface{}{"data": ref("work_project", missing)}, http.StatusNotFound)
	request(http.MethodPatch, link, editor, map[string]interface{}{"data": ref("work_project", project)}, http.StatusNoContent)
	toOne(link, editor, "work_project", project)
	setPermission("work_project", privateProject, auth.UserCRUD|auth.GuestRefer)
	request(http.MethodPatch, link, editor, map[string]interface{}{"data": ref("work_project", privateProject)}, http.StatusNoContent)
	toOne(link, admin, "work_project", privateProject)
	request(http.MethodGet, "work_project/"+privateProject, editor, nil, http.StatusForbidden)
	toOne(link, editor, "", "")
	related := request(http.MethodGet, parent+"/project_id", editor, nil, http.StatusOK).(map[string]interface{})
	if related["data"] != nil {
		t.Fatalf("related-resource read exposed the private project: %#v", related)
	}
	setPermission("work_project", project, auth.UserCRUD|auth.GuestPeek|auth.GuestRead)
	request(http.MethodPatch, link, editor, map[string]interface{}{"data": ref("work_project", project)}, http.StatusForbidden)
	toOne(link, admin, "work_project", privateProject)
	request(http.MethodPatch, link, admin, map[string]interface{}{"data": nil}, http.StatusNoContent)
	toOne(link, admin, "", "")
	back := "work_project/" + project + "/relationships/work_item_id"
	request(http.MethodPatch, back, admin, map[string]interface{}{"data": ref("work_item", item)}, http.StatusNoContent)
	toOne(back, admin, "work_item", item)
	toOne(link, admin, "work_project", project)
	request(http.MethodPatch, back, admin, map[string]interface{}{"data": nil}, http.StatusNoContent)
	toOne(back, admin, "", "")
	toOne(link, admin, "", "")

	assignment := accessGroupsE2EResourceID(t, request(http.MethodPost, "work_assignment", editor,
		parentPayload("work_assignment", "", map[string]interface{}{"title": "Tax reviewer"}, map[string]interface{}{
			"item_id":  map[string]interface{}{"data": ref("work_item", item)},
			"label_id": map[string]interface{}{"data": ref("work_label", a)},
		}), http.StatusCreated))
	toOne("work_assignment/"+assignment+"/relationships/item_id", editor, "work_item", item)
	reverseAssignments := parent + "/relationships/work_assignment_id"
	linkage(reverseAssignments, editor, assignment)
	request(http.MethodDelete, reverseAssignments, editor, toMany("work_assignment", assignment), http.StatusUnprocessableEntity)
	linkage(reverseAssignments, editor, assignment)
	request(http.MethodPost, "work_item/"+otherItem+"/relationships/work_assignment_id", editor,
		toMany("work_assignment", assignment), http.StatusNoContent)
	linkage(reverseAssignments, editor)
	request(http.MethodPatch, "work_assignment/"+assignment, editor,
		parentPayload("work_assignment", assignment, map[string]interface{}{"title": "Lead reviewer"}, map[string]interface{}{
			"item_id": map[string]interface{}{"data": ref("work_item", otherItem)},
		}), http.StatusOK)
	linkage(parent+"/relationships/work_assignment_id", editor)
	linkage("work_item/"+otherItem+"/relationships/work_assignment_id", editor, assignment)
	request(http.MethodDelete, "work_assignment/"+assignment, editor, nil, http.StatusOK)
	linkage("work_item/"+otherItem+"/relationships/work_assignment_id", editor)
	request(http.MethodGet, "work_item/"+otherItem, admin, nil, http.StatusOK)

	self := "work_project/" + privateProject + "/relationships/parent_id"
	request(http.MethodPatch, self, admin, map[string]interface{}{"data": ref("work_project", project)}, http.StatusNoContent)
	toOne(self, admin, "work_project", project)
	childrenOfProject := url.Values{"query": {fmt.Sprintf(`[{"column":"parent_id","operator":"is","value":%q}]`, project)}}
	linkage("work_project?"+childrenOfProject.Encode(), admin, privateProject)

	space := create("work_space", "Accounting workspace")
	group := accessGroupsE2EFindResourceID(t, fixture.Client, fixture.URL, admin, "usergroup", "name", "users")
	editorID := accessGroupsE2EFindResourceID(t, fixture.Client, fixture.URL, admin, "user_account", "email", "link-editor@test.local")
	membership := "user_account/" + editorID + "/relationships/usergroup_id"
	linkage(membership, admin, group)
	linkage("work_space/"+space+"/relationships/usergroup_id", admin, group)
	relatedGroups := accessGroupsE2EDataArray(t, request(http.MethodGet, "work_space/"+space+"/usergroup_id", admin, nil, http.StatusOK))
	if len(relatedGroups) != 1 {
		t.Fatalf("expected a single sharing link, got %#v", relatedGroups)
	}
	grant := relatedGroups[0].(map[string]interface{})
	attrs := grant["attributes"].(map[string]interface{})
	if grant["id"] == group || attrs["relation_reference_id"] != group || attrs["permission"] != float64(auth.GroupPeek|auth.GroupRead) {
		t.Fatalf("sharing read confused link and group IDs or lost the grant: %#v", grant)
	}
	assertWorkspaceRead := func(status int) {
		t.Helper()
		accessGroupsE2EAssertStatus(t, reader.Client, http.MethodGet, reader.URL+"/api/work_space/"+space, editor, nil, status)
	}
	assertWorkspaceRead(http.StatusOK)
	request(http.MethodDelete, membership, admin, toMany("usergroup", group), http.StatusNoContent)
	linkage(membership, admin)
	linkage("work_space/"+space+"/relationships/usergroup_id", admin, group)
	assertWorkspaceRead(http.StatusForbidden)
	request(http.MethodPost, membership, admin, toMany("usergroup", group), http.StatusNoContent)
	linkage(membership, admin, group)
	assertWorkspaceRead(http.StatusOK)
}

func TestToOneRelationshipMeteringRealE2E(t *testing.T) {
	schema := "Tables:\n"
	for _, entity := range []string{"meter_parent", "meter_target"} {
		schema += fmt.Sprintf(`  - TableName: %[1]s
    Permission: %[2]d
    DefaultPermission: %[2]d
    Metering:
      Enabled: true
      meter_type: %[1]s_requests
      cost_expr: "1"
    Columns:
      - Name: title
        DataType: varchar(100)
        ColumnType: label
`, entity, auth.UserCRUD|auth.GuestPeek|auth.GuestRead|auth.GuestRefer)
	}
	schema += `Relations:
  - Subject: meter_parent
    Object: meter_target
    Relation: has_one
`
	fixture := startDaptinE2E(t, transportE2EDaptinOptions{schema: schema})
	client, base := fixture.Client, fixture.URL
	admin := fixture.SignupAdmin(t)
	member := accessGroupsE2ESignupSigninUser(t, client, base, admin, "meter-link-reader")
	target := accessGroupsE2ECreateRecord(t, client, base, admin, "meter_target", map[string]interface{}{"title": "target"})
	parent := accessGroupsE2ECreateRecord(t, client, base, admin, "meter_parent", map[string]interface{}{"title": "parent", "meter_target_id": target})
	private := accessGroupsE2ECreateRecord(t, client, base, admin, "meter_target", map[string]interface{}{"title": "private"})
	accessGroupsE2EAssertStatus(t, client, http.MethodPatch, base+"/api/meter_target/"+private, admin,
		accessGroupsE2ERecordPayload("meter_target", private, map[string]interface{}{"permission": int64(auth.UserCRUD)}), http.StatusOK)
	privateParent := accessGroupsE2ECreateRecord(t, client, base, admin, "meter_parent", map[string]interface{}{"title": "private target parent", "meter_target_id": private})
	privateLinkURL := base + "/api/meter_parent/" + privateParent + "/relationships/meter_target_id"

	plan := accessGroupsE2ECreateRecord(t, client, base, admin, "api_plan", map[string]interface{}{
		"name": "Link reading", "limits": `[{"metric":"meter_target_requests","window":"day","maximum":1,"mode":"hard"},{"metric":"meter_parent_requests","window":"day","maximum":1,"mode":"hard"}]`,
	})
	accessGroupsE2ECreateRecord(t, client, base, admin, "api_member", map[string]interface{}{"status": "active", "api_plan_id": plan})

	targetURL := base + "/api/meter_target/" + target
	linkURL := base + "/api/meter_parent/" + parent + "/relationships/meter_target_id"
	accessGroupsE2EAssertStatus(t, client, http.MethodGet, targetURL, admin, nil, http.StatusOK)
	accessGroupsE2EAssertStatus(t, client, http.MethodGet, targetURL, admin, nil, http.StatusPaymentRequired)
	link := accessGroupsE2ERequestJSON(t, client, http.MethodGet, linkURL, admin, nil, http.StatusOK).(map[string]interface{})["data"]
	if row, ok := link.(map[string]interface{}); !ok || row["id"] != target {
		t.Fatalf("linkage with exhausted target quota = %#v, want %s", link, target)
	}
	accessGroupsE2EAssertStatus(t, client, http.MethodGet, linkURL, admin, nil, http.StatusPaymentRequired)
	usage := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, client, http.MethodGet, base+"/api/api_usage", admin, nil, http.StatusOK))
	charges := 0
	for _, value := range usage {
		attrs := value.(map[string]interface{})["attributes"].(map[string]interface{})
		if attrs["endpoint"] == "/api/meter_parent/"+parent+"/relationships/meter_target_id" && attrs["state"] == "completed" {
			if attrs["entity_type"] != "meter_parent" {
				t.Fatalf("target was charged for linkage: %#v", attrs)
			}
			charges++
		}
	}
	if charges != 1 {
		t.Fatalf("linkage charged %d completed operations, want one", charges)
	}

	value := accessGroupsE2ERequestJSON(t, client, http.MethodGet, privateLinkURL, member, nil, http.StatusOK)
	if value.(map[string]interface{})["data"] != nil {
		t.Fatalf("private linkage = %#v, want null", value)
	}
}
