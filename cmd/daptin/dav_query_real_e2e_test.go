package main

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestDAVReadTransactionMeteringRealE2E(t *testing.T) {
	schema := strings.Replace(davE2EAccessSchema, "  - TableName: collection\n", `  - TableName: collection
    Metering:
      Enabled: true
      MeterType: requests
      CostExpr: "1"
`, 1)
	fixture := startDaptinE2E(t, transportE2EDaptinOptions{schema: schema})
	base, client := fixture.URL, fixture.Client
	admin := fixture.SignupAdmin(t)
	ftpE2ESetConfig(t, client, base, admin, "caldav.enable", "true")
	transportE2EPostJSON(t, client, base+"/action/world/restart_daptin", admin, map[string]interface{}{"attributes": map[string]interface{}{}})
	waitForAdminRestart(t, client, base)
	owner := accessGroupsE2ESignupSigninUser(t, client, base, admin, "dav-read-tx-owner")
	outsider := accessGroupsE2ESignupSigninUser(t, client, base, admin, "dav-read-tx-outsider")
	ownerID := accessGroupsE2EFindResourceID(t, client, base, admin, "user_account", "email", "dav-read-tx-owner@test.local")
	outsiderID := accessGroupsE2EFindResourceID(t, client, base, admin, "user_account", "email", "dav-read-tx-outsider@test.local")
	collection := "/caldav/" + ownerID + "/calendars/read-tx/"
	event := collection + "event.ics"
	davE2EExpect(t, davE2ERequest(client, "MKCOL", base+collection, owner, "", "", nil), http.StatusCreated)
	davE2EExpect(t, davE2ERequest(client, http.MethodPut, base+event, owner, "text/calendar", davE2ECalendarA, nil), http.StatusCreated)

	readCounts := func(t *testing.T, path, account string) map[string]int {
		t.Helper()
		query := url.QueryEscape(fmt.Sprintf(`[{"column":"endpoint","operator":"is","value":%q}]`, path))
		ledger := accessGroupsE2ERequestJSON(t, client, http.MethodGet, base+"/api/api_usage?query="+query, admin, nil, http.StatusOK)
		counts := map[string]int{}
		for _, row := range accessGroupsE2EDataArray(t, ledger) {
			attrs := row.(map[string]interface{})["attributes"].(map[string]interface{})
			if attrs["method"] != http.MethodGet || attrs["user_account_id"] != account {
				continue
			}
			if attrs["state"] != "completed" {
				t.Fatalf("lookup left incomplete metering: %#v", attrs)
			}
			counts[attrs["entity_type"].(string)]++
		}
		return counts
	}
	checkRead := func(t *testing.T, path, token, account string, status, calendarReads int) {
		t.Helper()
		before := readCounts(t, path, account)
		davE2EExpect(t, davE2ERequest(client, http.MethodGet, base+path, token, "", "", nil), status)
		after := readCounts(t, path, account)
		if collections, calendars := after["collection"]-before["collection"], after["calendar"]-before["calendar"]; collections != 1 || calendars != calendarReads {
			t.Fatalf("lookup added %d collection and %d calendar reads, want 1 and %d", collections, calendars, calendarReads)
		}
	}

	t.Run("found", func(t *testing.T) {
		checkRead(t, event, owner, ownerID, http.StatusOK, 1)
	})
	t.Run("missing event", func(t *testing.T) {
		checkRead(t, collection+"missing.ics", owner, ownerID, http.StatusNotFound, 1)
	})
	t.Run("hidden collection", func(t *testing.T) {
		checkRead(t, event, outsider, outsiderID, http.StatusForbidden, 0)
	})
	t.Run("malformed event", func(t *testing.T) {
		brokenEvent := collection + "broken.ics"
		broken := strings.Replace(davE2ECalendarA, "UID:dav-condition-test", "UID:dav-read-tx-broken", 1)
		davE2EExpect(t, davE2ERequest(client, http.MethodPut, base+brokenEvent, owner, "text/calendar", broken, nil), http.StatusCreated)
		id := accessGroupsE2EFindResourceID(t, client, base, admin, "calendar", "rpath", brokenEvent)
		accessGroupsE2EAssertStatus(t, client, http.MethodPatch, base+"/api/calendar/"+id, admin,
			accessGroupsE2ERecordPayload("calendar", id, map[string]interface{}{"content": base64.StdEncoding.EncodeToString([]byte("malformed iCalendar data"))}), http.StatusOK)
		checkRead(t, brokenEvent, owner, ownerID, http.StatusInternalServerError, 1)
	})
	t.Run("event quota denial keeps completed collection metering", func(t *testing.T) {
		plan := accessGroupsE2ECreateRecord(t, client, base, admin, "api_plan", map[string]interface{}{
			"name": "One remaining calendar read", "limits": `[{"metric":"requests","window":"day","maximum":1,"mode":"hard"}]`,
		})
		member := accessGroupsE2ECreateRecord(t, client, base, admin, "api_member", map[string]interface{}{
			"api_plan_id": plan, "status": "active",
		})
		accessGroupsE2EAssertStatus(t, client, http.MethodPatch, base+"/api/api_member/"+member, admin,
			accessGroupsE2ERecordPayload("api_member", member, map[string]interface{}{"user_account_id": ownerID}), http.StatusOK)
		checkRead(t, event, owner, ownerID, http.StatusPaymentRequired, 0)
		before := readCounts(t, event, ownerID)
		davE2EExpect(t, davE2ERequest(client, http.MethodGet, base+event, owner, "", "", nil), http.StatusPaymentRequired)
		after := readCounts(t, event, ownerID)
		if after["collection"] != before["collection"] || after["calendar"] != before["calendar"] {
			t.Fatalf("retry at exhausted quota changed metering: before %v, after %v", before, after)
		}
	})
}

func TestDAVCalendarQuerySelectionRealE2E(t *testing.T) {
	requireRealE2E(t)
	usedPorts := make(map[int]bool)
	databasePath := filepath.Join(t.TempDir(), "dav-query.db")
	client := &http.Client{Timeout: 30 * time.Second}
	start := func() (string, *transportE2EDaptinProcess) {
		port := freeTransportE2EPort(t, usedPorts)
		httpsPort := freeTransportE2EPort(t, usedPorts)
		olricPort := freeTransportE2EPortPair(t, usedPorts)
		base := fmt.Sprintf("http://127.0.0.1:%d", port)
		process := startTransportE2EDaptin(t, port, httpsPort, base, transportE2EDaptinOptions{
			databaseType: "sqlite3", connectionString: databasePath, olricPort: olricPort, schema: davE2EAccessSchema,
		})
		return base, process
	}
	firstURL, first := start()
	admin := transportE2ESignupSigninAdmin(t, client, firstURL)
	ftpE2ESetConfig(t, client, firstURL, admin, "caldav.enable", "true")
	first.stopProcess()
	base, process := start()
	defer process.stopProcess()
	owner := accessGroupsE2ESignupSigninUser(t, client, base, admin, "dav-query-owner")
	outsider := accessGroupsE2ESignupSigninUser(t, client, base, admin, "dav-query-outsider")
	principal := davE2EExpect(t, davE2ERequest(client, "PROPFIND", base+"/caldav/", owner,
		"application/xml", `<D:propfind xmlns:D="DAV:"><D:prop><D:current-user-principal/></D:prop></D:propfind>`, nil), http.StatusMultiStatus)
	match := regexp.MustCompile(`/caldav/([0-9a-f-]{36})/`).FindStringSubmatch(principal.body)
	if len(match) != 2 {
		t.Fatalf("missing owner principal: %s", principal.body)
	}
	collection := base + "/caldav/" + match[1] + "/calendars/query/"
	davE2EExpect(t, davE2ERequest(client, "MKCOL", collection, owner, "", "", nil), http.StatusCreated)
	task := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Daptin//EN\r\nBEGIN:VTODO\r\nUID:query-task\r\nDTSTAMP:20261009T000000Z\r\nDUE:20261010T120000Z\r\nSUMMARY:Team Meeting\r\nLOCATION:Private room\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"
	davE2EExpect(t, davE2ERequest(client, http.MethodPut, collection+"task.ics", owner, "text/calendar", task, nil), http.StatusCreated)
	properties := davE2EExpect(t, davE2ERequest(client, "PROPFIND", collection, owner, "application/xml",
		`<D:propfind xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:prop><C:supported-collation-set/></D:prop></D:propfind>`, http.Header{"Depth": {"0"}}), http.StatusMultiStatus)
	if !strings.Contains(properties.body, "i;ascii-casemap") || !strings.Contains(properties.body, "i;octet") {
		t.Fatalf("missing supported collations: %s", properties.body)
	}
	query := `<C:calendar-query xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:D="DAV:"><D:prop><D:getetag/></D:prop><C:filter><C:comp-filter name="VCALENDAR"><C:comp-filter name="VTODO"><C:time-range start="20261010T000000Z" end="20261011T000000Z"/><C:prop-filter name="SUMMARY"><C:text-match>meeting</C:text-match></C:prop-filter></C:comp-filter></C:comp-filter></C:filter></C:calendar-query>`
	result := davE2EExpect(t, davE2ERequest(client, "REPORT", collection, owner, "application/xml", query, nil), http.StatusMultiStatus)
	if !strings.Contains(result.body, "task.ics") {
		t.Fatalf("task time range and default collation did not match: %s", result.body)
	}
	octetQuery := strings.Replace(query, `<C:text-match>meeting</C:text-match>`, `<C:text-match collation="i;octet">meeting</C:text-match>`, 1)
	result = davE2EExpect(t, davE2ERequest(client, "REPORT", collection, owner, "application/xml", octetQuery, nil), http.StatusMultiStatus)
	if strings.Contains(result.body, "task.ics") {
		t.Fatalf("octet collation matched different case: %s", result.body)
	}
	multiget := `<C:calendar-multiget xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:D="DAV:"><D:prop><C:calendar-data><C:comp name="VCALENDAR"><C:prop name="VERSION"/><C:comp name="VTODO"><C:prop name="SUMMARY"/></C:comp></C:comp></C:calendar-data></D:prop><D:href>/caldav/` + match[1] + `/calendars/query/task.ics</D:href></C:calendar-multiget>`
	selected := davE2EExpect(t, davE2ERequest(client, "REPORT", collection, owner, "application/xml", multiget, nil), http.StatusMultiStatus)
	if !strings.Contains(selected.body, "Team Meeting") || strings.Contains(selected.body, "Private room") || strings.Contains(selected.body, "UID:query-task") {
		t.Fatalf("partial calendar-data response is wrong: %s", selected.body)
	}
	noValue := strings.Replace(multiget, `<C:prop name="SUMMARY"/>`, `<C:prop name="SUMMARY" novalue="yes"/>`, 1)
	selected = davE2EExpect(t, davE2ERequest(client, "REPORT", collection, owner, "application/xml", noValue, nil), http.StatusMultiStatus)
	if !strings.Contains(selected.body, "SUMMARY:") || strings.Contains(selected.body, "Team Meeting") {
		t.Fatalf("novalue calendar-data response is wrong: %s", selected.body)
	}
	propfindData := davE2EExpect(t, davE2ERequest(client, "PROPFIND", collection+"task.ics", owner, "application/xml",
		`<D:propfind xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:prop><C:calendar-data/></D:prop></D:propfind>`, nil), http.StatusMultiStatus)
	if !strings.Contains(propfindData.body, "404 Not Found") || strings.Contains(propfindData.body, "Team Meeting") {
		t.Fatalf("calendar-data was returned as a PROPFIND property: %s", propfindData.body)
	}
	expand := strings.Replace(multiget, `</C:calendar-data>`, `<C:expand start="20261010T000000Z" end="20261011T000000Z"/></C:calendar-data>`, 1)
	unsupported := davE2ERequest(client, "REPORT", collection, owner, "application/xml", expand, nil)
	if unsupported.err != nil || unsupported.status != http.StatusMultiStatus || !strings.Contains(unsupported.body, "501 Not Implemented") {
		t.Fatalf("unsupported recurrence expansion returned %+v", unsupported)
	}
	recurrence := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Daptin//EN\r\nBEGIN:VTODO\r\nUID:query-recurring-task\r\nDTSTAMP:20261009T000000Z\r\nDTSTART:20261008T120000Z\r\nDUE:20261008T130000Z\r\nRRULE:FREQ=DAILY;COUNT=4\r\nSUMMARY:Recurring task\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"
	davE2EExpect(t, davE2ERequest(client, http.MethodPut, collection+"recurring.ics", owner, "text/calendar", recurrence, nil), http.StatusCreated)
	recurringQuery := strings.Replace(query, `<C:prop-filter name="SUMMARY"><C:text-match>meeting</C:text-match></C:prop-filter>`, "", 1)
	result = davE2EExpect(t, davE2ERequest(client, "REPORT", collection, owner, "application/xml", recurringQuery, nil), http.StatusMultiStatus)
	if !strings.Contains(result.body, "recurring.ics") {
		t.Fatalf("recurring task did not match time range: %s", result.body)
	}
	if denied := davE2ERequest(client, "REPORT", collection, outsider, "application/xml", query, nil); denied.err != nil || denied.status == http.StatusMultiStatus && strings.Contains(denied.body, "Team Meeting") {
		t.Fatalf("outsider read query data: %+v", denied)
	}
}
