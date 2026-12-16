package main

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"
)

func TestResourceDatetimeRealE2E(t *testing.T) {
	requireRealE2E(t)
	t.Setenv("TZ", "Asia/Kolkata")
	for _, backend := range []struct {
		name, driver, dsn, columnType string
	}{
		{name: "sqlite", columnType: "datetime"},
		{name: "postgres", driver: "postgres", dsn: os.Getenv("DAPTIN_IMPORT_POSTGRES_DSN"), columnType: "timestamp(6)"},
		{name: "mariadb", driver: "mysql", dsn: os.Getenv("DAPTIN_IMPORT_MYSQL_DSN"), columnType: "datetime(6)"},
	} {
		t.Run(backend.name, func(t *testing.T) {
			if backend.driver != "" && backend.dsn == "" {
				t.Skip("disposable database connection string is not configured")
			}
			schema := fmt.Sprintf(`
EnableGraphQL: true
Tables:
  - TableName: datetime_probe
    IsTopLevel: true
    Permission: 2097151
    DefaultPermission: 2097151
    Columns:
      - Name: opened_at
        DataType: %s
        ColumnType: datetime
`, backend.columnType)
			fixture := startDaptinE2E(t, transportE2EDaptinOptions{
				databaseType: backend.driver, connectionString: backend.dsn, schema: schema,
			})
			verifyResourceDatetime(t, fixture)
		})
	}
}

func verifyResourceDatetime(t *testing.T, fixture *daptinE2EFixture) {
	t.Helper()
	const resource = "datetime_probe"
	const suppliedAuditTime = "2001-01-02T03:04:05Z"
	suppliedTime, _ := time.Parse(time.RFC3339Nano, suppliedAuditTime)
	admin := fixture.SignupAdmin(t)
	collection := fixture.URL + "/api/" + resource
	request := func(method, path string, payload interface{}, status int) interface{} {
		t.Helper()
		return accessGroupsE2ERequestJSON(t, fixture.Client, method, collection+path, admin, payload, status)
	}
	attributes := func(response interface{}) map[string]interface{} {
		return response.(map[string]interface{})["data"].(map[string]interface{})["attributes"].(map[string]interface{})
	}
	parse := func(value interface{}) time.Time {
		t.Helper()
		text, ok := value.(string)
		if !ok {
			t.Fatalf("expected a datetime string, got %#v", value)
		}
		instant, err := time.Parse(time.RFC3339Nano, text)
		if err != nil {
			t.Fatal(err)
		}
		return instant
	}
	checkInstant := func(location string, value interface{}, want time.Time) {
		t.Helper()
		if got := parse(value); !got.Equal(want) {
			t.Errorf("%s = %s, want instant %s", location, got, want)
		}
	}

	const utc = "2026-12-14T11:23:27.490123Z"
	want, _ := time.Parse(time.RFC3339Nano, utc)
	created := request(http.MethodPost, "", accessGroupsE2ERecordPayload(resource, "", map[string]interface{}{
		"opened_at": utc, "created_at": suppliedAuditTime, "updated_at": suppliedAuditTime,
	}), http.StatusCreated)
	ref := accessGroupsE2EResourceID(t, created)
	createdAttrs := attributes(created)
	checkInstant("create opened_at", createdAttrs["opened_at"], want)
	createdAt := parse(createdAttrs["created_at"])
	if createdAt.Equal(suppliedTime) || parse(createdAttrs["updated_at"]).Equal(suppliedTime) {
		t.Fatal("create accepted supplied audit timestamps")
	}
	checkInstant("detail opened_at", attributes(request(http.MethodGet, "/"+ref, nil, http.StatusOK))["opened_at"], want)

	nextValue := want.Add(time.Hour)
	offset := time.FixedZone("IST", 5*60*60+30*60)
	patched := attributes(request(http.MethodPatch, "/"+ref, accessGroupsE2ERecordPayload(resource, ref, map[string]interface{}{
		"opened_at": nextValue.In(offset).Format(time.RFC3339Nano), "created_at": suppliedAuditTime, "updated_at": suppliedAuditTime,
	}), http.StatusOK))
	checkInstant("patch opened_at", patched["opened_at"], nextValue)
	checkInstant("patch created_at", patched["created_at"], createdAt)
	if parse(patched["updated_at"]).Equal(suppliedTime) {
		t.Fatal("patch echoed the supplied updated_at")
	}
	persisted := attributes(request(http.MethodGet, "/"+ref, nil, http.StatusOK))
	checkInstant("persisted created_at", persisted["created_at"], createdAt)
	checkInstant("patch response updated_at", patched["updated_at"], parse(persisted["updated_at"]))
	if parse(persisted["updated_at"]).Equal(suppliedTime) {
		t.Fatal("patch persisted the supplied updated_at")
	}
	auditOnly := attributes(request(http.MethodPatch, "/"+ref, accessGroupsE2ERecordPayload(resource, ref, map[string]interface{}{
		"created_at": suppliedAuditTime, "updated_at": suppliedAuditTime,
	}), http.StatusOK))
	afterAuditOnly := attributes(request(http.MethodGet, "/"+ref, nil, http.StatusOK))
	for _, field := range []string{"created_at", "updated_at", "version"} {
		if auditOnly[field] != persisted[field] || afterAuditOnly[field] != persisted[field] {
			t.Errorf("audit-only patch changed %s: before=%v response=%v persisted=%v", field, persisted[field], auditOnly[field], afterAuditOnly[field])
		}
	}

	offsetRecord := request(http.MethodPost, "", accessGroupsE2ERecordPayload(resource, "", map[string]interface{}{
		"opened_at": "2026-12-14T16:53:27.490123+05:30",
	}), http.StatusCreated)
	checkInstant("offset create opened_at", attributes(offsetRecord)["opened_at"], want)
	offsetRef := accessGroupsE2EResourceID(t, offsetRecord)
	offsetless := attributes(request(http.MethodPatch, "/"+offsetRef, accessGroupsE2ERecordPayload(resource, offsetRef,
		map[string]interface{}{"opened_at": "2026-12-14T16:53:27.490123"}), http.StatusOK))
	checkInstant("offsetless patch opened_at", offsetless["opened_at"], want)
	checkInstant("offsetless detail opened_at",
		attributes(request(http.MethodGet, "/"+offsetRef, nil, http.StatusOK))["opened_at"], want)

	graphQL := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodPost, fixture.URL+"/graphql", admin,
		map[string]interface{}{"query": `mutation {
			addDatetimeProbe(opened_at: "2026-12-14T16:53:27.490123+05:30") { reference_id opened_at }
		}`}, http.StatusOK).(map[string]interface{})
	if graphQL["errors"] != nil {
		t.Fatalf("GraphQL create: %v", graphQL["errors"])
	}
	graphQLRecord := graphQL["data"].(map[string]interface{})["addDatetimeProbe"].(map[string]interface{})
	checkInstant("GraphQL create opened_at", graphQLRecord["opened_at"], want)
	graphQLRef := graphQLRecord["reference_id"].(string)

	const importRef = "f31c3fed-78c7-443d-86af-8dabfd302357"
	worldID := accessGroupsE2EFindResourceID(t, fixture.Client, fixture.URL, admin, "world", "table_name", resource)
	file := fmt.Sprintf(`[{"reference_id":%q,"opened_at":%q,"created_at":%q,"updated_at":%q}]`, importRef, utc, suppliedAuditTime, suppliedAuditTime)
	accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodPost, fixture.URL+"/action/world/import_data", admin,
		map[string]interface{}{"attributes": map[string]interface{}{
			"world_id":  worldID,
			"dump_file": []map[string]string{{"name": "datetime.json", "file": base64.StdEncoding.EncodeToString([]byte(file))}},
		}}, http.StatusOK)
	imported := attributes(request(http.MethodGet, "/"+importRef, nil, http.StatusOK))
	checkInstant("import opened_at", imported["opened_at"], want)
	if parse(imported["created_at"]).Equal(suppliedTime) || imported["updated_at"] != nil {
		t.Errorf("import audit timestamps = %v / %v", imported["created_at"], imported["updated_at"])
	}

	expected := map[string]time.Time{ref: nextValue, offsetRef: want, graphQLRef: want, importRef: want}
	for _, item := range accessGroupsE2EDataArray(t, request(http.MethodGet, "", nil, http.StatusOK)) {
		row := item.(map[string]interface{})
		id := row["id"].(string)
		if instant, ok := expected[id]; ok {
			checkInstant("listed opened_at", row["attributes"].(map[string]interface{})["opened_at"], instant)
			delete(expected, id)
		}
	}
	if len(expected) != 0 {
		t.Errorf("list omitted rows: %v", expected)
	}
}
