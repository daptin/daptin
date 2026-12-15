package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/daptin/daptin/server/auth"
	"github.com/google/uuid"
)

func TestDAVSeriesSplitRealE2E(t *testing.T) {
	requireRealE2E(t)
	t.Run("sqlite", func(t *testing.T) {
		testDAVSeriesSplit(t, transportE2EDaptinOptions{databaseType: "sqlite3", connectionString: filepath.Join(t.TempDir(), "split.db")})
	})
	t.Run("postgres", func(t *testing.T) {
		if os.Getenv("DAPTIN_E2E_MAIL_POSTGRES_BIN") == "" {
			t.Skip("set DAPTIN_E2E_MAIL_POSTGRES_BIN for disposable PostgreSQL")
		}
		testDAVSeriesSplit(t, mailProtocolDatabase(t))
	})
	t.Run("mysql", func(t *testing.T) {
		dsn := os.Getenv("DAPTIN_TEST_DAV_SPLIT_MYSQL_DSN")
		if dsn == "" {
			t.Skip("set DAPTIN_TEST_DAV_SPLIT_MYSQL_DSN to a disposable MariaDB database")
		}
		testDAVSeriesSplit(t, transportE2EDaptinOptions{databaseType: "mysql", connectionString: dsn})
	})
}

func testDAVSeriesSplit(t *testing.T, options transportE2EDaptinOptions) {
	t.Helper()
	options.schema = davE2EAccessSchema + `
Actions:
  - Name: split_rollback_e2e
    OnType: collection
    InstanceOptional: true
    Permission: 0
    AccessGroups:
      - Name: users
        Permission: 524288
    InFields:
      - {Name: calendar_reference_id, ColumnName: calendar_reference_id, ColumnType: alias}
      - {Name: event_reference_id, ColumnName: event_reference_id, ColumnType: alias}
      - {Name: source_etag, ColumnName: source_etag, ColumnType: label}
      - {Name: recurrence_id, ColumnName: recurrence_id, ColumnType: label}
      - {Name: successor_name, ColumnName: successor_name, ColumnType: label}
      - {Name: successor_ical, ColumnName: successor_ical, ColumnType: content}
      - {Name: operation_id, ColumnName: operation_id, ColumnType: alias}
    OutFields:
      - Type: calendar.split_series
        Method: EXECUTE
        Attributes:
          calendar_reference_id: "~calendar_reference_id"
          event_reference_id: "~event_reference_id"
          source_etag: "~source_etag"
          recurrence_id: "~recurrence_id"
          successor_name: "~successor_name"
          successor_ical: "~successor_ical"
          operation_id: "~operation_id"
      - Type: split.rollback.test.unavailable
        Method: EXECUTE
`
	start, _ := transportE2EClusterStarter(t, options)
	initial := start()
	admin := initial.SignupAdmin(t)
	splitAction := accessGroupsE2EFindResourceID(t, initial.Client, initial.URL, admin, "action", "action_name", "split_series")
	accessGroupsE2EGrantUsersExecute(t, initial.Client, initial.URL, admin, "action", splitAction)
	ftpE2ESetConfig(t, initial.Client, initial.URL, admin, "caldav.enable", "true")
	initial.Process.stopProcess()
	fixture := start()
	base, client := fixture.URL, fixture.Client
	owner := accessGroupsE2ESignupSigninUser(t, client, base, admin, "split-owner")
	ownerRef := accessGroupsE2EFindResourceID(t, client, base, admin, "user_account", "email", "split-owner@test.local")
	href := "/caldav/" + ownerRef + "/calendars/series/"
	calendarURL := base + href
	davE2EExpect(t, davE2ERequest(client, "MKCALENDAR", calendarURL, owner, "", "", nil), http.StatusCreated)
	collection := accessGroupsE2EFindResourceID(t, client, base, admin, "collection", "name", "series")
	const original = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Daptin//EN\r\nBEGIN:VEVENT\r\nUID:split-old\r\n" +
		"DTSTAMP:20261001T000000Z\r\nDTSTART:20261001T120000Z\r\nDTEND:20261001T123000Z\r\n" +
		"RRULE:FREQ=WEEKLY;COUNT=6\r\nSUMMARY:Original cadence\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	const successor = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Daptin//EN\r\nBEGIN:VEVENT\r\nUID:split-new\r\n" +
		"DTSTAMP:20261001T000000Z\r\nDTSTART:20261015T120000Z\r\nDTEND:20261015T123000Z\r\n" +
		"RRULE:FREQ=DAILY;COUNT=3\r\nSUMMARY:New cadence\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	sourcePath, destPath := calendarURL+"original.ics", calendarURL+"successor.ics"
	put := davE2EExpect(t, davE2ERequest(client, http.MethodPut, sourcePath, owner, "text/calendar", original, http.Header{"If-None-Match": {"*"}}), http.StatusCreated)
	event := accessGroupsE2EFindResourceID(t, client, base, admin, "calendar", "rpath", href+"original.ics")
	input := map[string]interface{}{
		"calendar_reference_id": collection, "event_reference_id": event, "source_etag": put.header.Get("ETag"),
		"recurrence_id": "20261015T120000Z", "successor_name": "successor.ics",
		"successor_ical": successor, "operation_id": uuid.NewString(),
	}
	accessGroupsE2EAssertStatus(t, client, http.MethodPost, base+"/action/collection/split_series", "",
		map[string]interface{}{"attributes": input}, http.StatusForbidden)
	call := func(action string) davE2EResponse {
		body, err := json.Marshal(map[string]interface{}{"attributes": input})
		if err != nil {
			return davE2EResponse{err: err}
		}
		return davE2ERequest(client, http.MethodPost, base+"/action/collection/"+action, owner, "application/json", string(body), nil)
	}
	assertBefore := func() {
		t.Helper()
		got := davE2EExpect(t, davE2ERequest(client, http.MethodGet, sourcePath, owner, "", "", nil), http.StatusOK)
		if got.header.Get("ETag") != input["source_etag"] || !strings.Contains(got.body, "RRULE:FREQ=WEEKLY;COUNT=6") {
			t.Fatalf("failed split changed predecessor: %+v", got)
		}
		davE2EExpect(t, davE2ERequest(client, http.MethodGet, destPath, owner, "", "", nil), http.StatusNotFound)
	}
	setPermission := func(table, ref string, permission auth.AuthPermission) {
		t.Helper()
		accessGroupsE2EAssertStatus(t, client, http.MethodPatch, base+"/api/"+table+"/"+ref, admin,
			accessGroupsE2ERecordPayload(table, ref, map[string]interface{}{"permission": int64(permission)}), http.StatusOK)
	}
	setPermission("calendar", event, auth.UserRead|auth.UserPeek)
	davE2EExpect(t, call("split_series"), http.StatusForbidden)
	setPermission("calendar", event, auth.UserCRUD)
	setPermission("collection", collection, auth.UserCRUD&^auth.UserCreate)
	davE2EExpect(t, call("split_series"), http.StatusForbidden)
	// The editor has both write grants without the collection sharing grant.
	setPermission("collection", collection, auth.UserCRUD)
	assertBefore()

	input["source_etag"] = `"00000000000000000000000000000000"`
	davE2EExpect(t, call("split_series"), http.StatusPreconditionFailed)
	input["source_etag"] = put.header.Get("ETag")
	occupied := calendarURL + "occupied.ics"
	davE2EExpect(t, davE2ERequest(client, http.MethodPut, occupied, owner, "text/calendar",
		strings.Replace(davE2ECalendarA, "UID:dav-condition-test", "UID:occupied", 1), nil), http.StatusCreated)
	input["successor_name"] = "occupied.ics"
	davE2EExpect(t, call("split_series"), http.StatusPreconditionFailed)
	input["successor_name"] = "successor.ics"
	davE2EExpect(t, call("split_rollback_e2e"), http.StatusServiceUnavailable)
	assertBefore()

	sync := func(token string) davE2EResponse {
		body := fmt.Sprintf(`<D:sync-collection xmlns:D="DAV:"><D:sync-token>%s</D:sync-token><D:sync-level>1</D:sync-level><D:prop><D:getetag/></D:prop></D:sync-collection>`, token)
		return davE2EExpect(t, davE2ERequest(client, "REPORT", calendarURL, owner, "application/xml", body, nil), http.StatusMultiStatus)
	}
	syncToken := regexp.MustCompile(`<sync-token[^>]*>([^<]+)</sync-token>`)
	previousSync := syncToken.FindStringSubmatch(sync("").body)
	if len(previousSync) != 2 {
		t.Fatal("calendar did not return a sync token")
	}
	// Race two identical submissions. A busy SQLite transaction may need a
	// fresh request, which must return the same durable result.
	responses := make(chan davE2EResponse, 2)
	for range 2 {
		go func() { responses <- call("split_series") }()
	}
	one, two := <-responses, <-responses
	replay := davE2EExpect(t, call("split_series"), http.StatusOK)
	successes := 0
	for _, response := range []davE2EResponse{one, two} {
		if response.status == http.StatusServiceUnavailable && response.err == nil {
			continue
		}
		davE2EExpect(t, response, http.StatusOK)
		successes++
		if response.body != replay.body {
			t.Fatalf("split retry returned a different receipt: %s / %s", response.body, replay.body)
		}
	}
	if successes == 0 {
		t.Fatal("neither concurrent request committed the split")
	}
	input["successor_name"] = "different.ics"
	davE2EExpect(t, call("split_series"), http.StatusConflict)

	old := davE2EExpect(t, davE2ERequest(client, http.MethodGet, sourcePath, owner, "", "", nil), http.StatusOK)
	next := davE2EExpect(t, davE2ERequest(client, http.MethodGet, destPath, owner, "", "", nil), http.StatusOK)
	if !strings.Contains(old.body, "UID:split-old") || !strings.Contains(old.body, "RRULE:FREQ=WEEKLY;UNTIL=20261015T115959Z") ||
		!strings.Contains(next.body, "UID:split-new") || !strings.Contains(next.body, "RRULE:FREQ=DAILY;COUNT=3") {
		t.Fatalf("ordinary CalDAV GET returned invalid series\npredecessor: %s\nsuccessor: %s", old.body, next.body)
	}
	var result []struct {
		Attributes struct {
			Source, Successor struct{ Href, ETag string }
		}
	}
	if err := json.Unmarshal([]byte(replay.body), &result); err != nil || len(result) != 1 ||
		result[0].Attributes.Source.Href != href+"original.ics" || result[0].Attributes.Source.ETag != old.header.Get("ETag") ||
		result[0].Attributes.Successor.Href != href+"successor.ics" || result[0].Attributes.Successor.ETag != next.header.Get("ETag") {
		t.Fatalf("split receipt disagrees with CalDAV hrefs or ETags: %s (%v)", replay.body, err)
	}
	delta := sync(previousSync[1])
	if !strings.Contains(delta.body, href+"original.ics") || !strings.Contains(delta.body, href+"successor.ics") {
		t.Fatalf("CalDAV sync did not report both split members: %s", delta.body)
	}
	query := `<C:calendar-query xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:D="DAV:">
<D:prop><D:getetag/></D:prop><C:filter><C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT">
<C:time-range start="20261015T110000Z" end="20261015T130000Z"/>
</C:comp-filter></C:comp-filter></C:filter></C:calendar-query>`
	following := davE2EExpect(t, davE2ERequest(client, "REPORT", calendarURL, owner, "application/xml", query, nil), http.StatusMultiStatus)
	if strings.Contains(following.body, href+"original.ics") || !strings.Contains(following.body, href+"successor.ics") {
		t.Fatalf("CalDAV query found a gap or overlap at the selected occurrence: %s", following.body)
	}

	server := accessGroupsE2ECreateRecord(t, client, base, admin, "mail_server", map[string]interface{}{
		"hostname": "localhost", "is_enabled": false, "listen_interface": "127.0.0.1:0",
		"max_size": 10000, "max_clients": 1, "xclient_on": false, "always_on_tls": false, "authentication_required": false,
	})
	account := accessGroupsE2ECreateRecord(t, client, base, admin, "mail_account", map[string]interface{}{
		"username": "split-organizer@localhost", "password": "fixture-password", "password_md5": "fixture-password", "mail_server_id": server,
	})
	certificate := accessGroupsE2ECreateRecord(t, client, base, admin, "certificate", map[string]interface{}{
		"hostname": "localhost", "issuer": "self",
	})
	accessGroupsE2ERequestJSON(t, client, http.MethodPost, base+"/action/certificate/generate_self_certificate", admin,
		map[string]interface{}{"attributes": map[string]interface{}{"certificate_id": certificate}}, http.StatusOK)
	davE2EExpect(t, davE2ERequest(client, http.MethodPatch, base+"/api/collection/"+collection+"/relationships/scheduling_mail_account_id",
		admin, "application/vnd.api+json", fmt.Sprintf(`{"data":{"type":"mail_account","id":%q}}`, account), nil), http.StatusNoContent)
	scheduled := func(raw, oldUID, newUID string) string {
		body := strings.Replace(raw, "UID:"+oldUID, "UID:"+newUID, 1)
		return strings.Replace(body, "END:VEVENT", "ORGANIZER:mailto:split-organizer@localhost\r\nATTENDEE:mailto:split-guest@localhost\r\nEND:VEVENT", 1)
	}
	scheduledSource := davE2EExpect(t, davE2ERequest(client, http.MethodPut, calendarURL+"scheduled.ics", owner, "text/calendar",
		scheduled(original, "split-old", "scheduled-old"), nil), http.StatusCreated)
	input["event_reference_id"] = accessGroupsE2EFindResourceID(t, client, base, admin, "calendar", "rpath", href+"scheduled.ics")
	input["source_etag"] = scheduledSource.header.Get("ETag")
	input["successor_name"] = "scheduled-successor.ics"
	input["successor_ical"] = scheduled(successor, "split-new", "scheduled-new")
	input["operation_id"] = uuid.NewString()
	messageCounts := func() map[string]int {
		t.Helper()
		messages := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, client, http.MethodGet, base+"/api/cal_mail?page%5Bsize%5D=100", admin, nil, http.StatusOK))
		counts := make(map[string]int)
		for _, row := range messages {
			fields := row.(map[string]interface{})["attributes"].(map[string]interface{})
			if fields["direction"] == "outbound" && fields["method"] == "REQUEST" {
				counts[fmt.Sprint(fields["uid"])]++
			}
		}
		return counts
	}
	before := messageCounts()
	davE2EExpect(t, call("split_rollback_e2e"), http.StatusServiceUnavailable)
	if got := messageCounts(); got["scheduled-old"] != before["scheduled-old"] || got["scheduled-new"] != before["scheduled-new"] {
		t.Fatalf("rolled-back split queued scheduling requests: %v", got)
	}
	first := davE2EExpect(t, call("split_series"), http.StatusOK)
	if replay := davE2EExpect(t, call("split_series"), http.StatusOK); replay.body != first.body {
		t.Fatal("scheduled split replay did not return the committed receipt")
	}
	if got := messageCounts(); got["scheduled-old"] != before["scheduled-old"]+1 || got["scheduled-new"] != before["scheduled-new"]+1 {
		t.Fatalf("split and replay should queue one request for each series: before=%v after=%v", before, got)
	}
}
