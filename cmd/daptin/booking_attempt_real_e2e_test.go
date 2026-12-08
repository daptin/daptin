package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

func TestBookingAttemptResolutionRealE2E(t *testing.T) {
	requireRealE2E(t)
	for _, backend := range []string{"sqlite", "postgres", "postgres_cluster", "mysql"} {
		t.Run(backend, func(t *testing.T) {
			options := transportE2EDaptinOptions{databaseType: "sqlite3", connectionString: filepath.Join(t.TempDir(), "booking.db")}
			switch backend {
			case "postgres", "postgres_cluster":
				if os.Getenv("DAPTIN_E2E_MAIL_POSTGRES_BIN") == "" {
					t.Skip("set DAPTIN_E2E_MAIL_POSTGRES_BIN for disposable PostgreSQL")
				}
				options = mailProtocolDatabase(t)
			case "mysql":
				dsn := os.Getenv("DAPTIN_TEST_BOOKING_MYSQL_DSN")
				if dsn == "" {
					t.Skip("set DAPTIN_TEST_BOOKING_MYSQL_DSN to an empty disposable MariaDB database")
				}
				options = transportE2EDaptinOptions{databaseType: "mysql", connectionString: dsn}
			}
			start := bookingE2EServerStarter(t, options.databaseType, options.connectionString)
			var peer func() *daptinE2EFixture
			var faultDB *sqlx.DB
			if options.databaseType == "postgres" {
				var err error
				faultDB, err = sqlx.Open("postgres", options.connectionString)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = faultDB.Close() })
			}
			if backend == "postgres_cluster" {
				start, peer = bookingE2EClusterStarter(t, options)
			}
			fixture := start()
			admin := fixture.SignupAdmin(t)
			ftpE2ESetConfig(t, fixture.Client, fixture.URL, admin, "caldav.enable", "true")
			ftpE2ESetConfig(t, fixture.Client, fixture.URL, admin, "graphql.enable", "true")
			fixture.Process.stopProcess()
			fixture = start()
			owner := accessGroupsE2ESignupSigninUser(t, fixture.Client, fixture.URL, admin, "attempt-owner")
			foreign := accessGroupsE2ESignupSigninUser(t, fixture.Client, fixture.URL, admin, "foreign-account")
			principal := davE2EExpect(t, davE2ERequest(fixture.Client, "PROPFIND", fixture.URL+"/caldav/", owner,
				"application/xml", `<D:propfind xmlns:D="DAV:"><D:prop><D:current-user-principal/></D:prop></D:propfind>`, nil), http.StatusMultiStatus)
			match := regexp.MustCompile(`/caldav/([0-9a-f-]{36})/`).FindStringSubmatch(principal.body)
			if len(match) != 2 {
				t.Fatalf("owner principal missing: %s", principal.body)
			}
			davE2EExpect(t, davE2ERequest(fixture.Client, "MKCOL", fixture.URL+"/caldav/"+match[1]+"/calendars/fence/", owner, "", "", nil), http.StatusCreated)
			calendar := accessGroupsE2EFindResourceID(t, fixture.Client, fixture.URL, admin, "collection", "name", "fence")
			if faultDB != nil {
				enableBookingE2ECalendarMail(t, fixture, admin, calendar)
			}
			if backend == "mysql" {
				peer = start
			}
			runBookingAttemptResolution(t, fixture, start, peer, faultDB, admin, owner, foreign, calendar)
		})
	}
}

func bookingE2EClusterStarter(t *testing.T, options transportE2EDaptinOptions) (func() *daptinE2EFixture, func() *daptinE2EFixture) {
	t.Helper()
	options.schema = bookingE2ESchema()
	type address struct{ http, https, cache int }
	var nodes [2]address
	usedPorts := map[int]bool{}
	for index := range nodes {
		nodes[index] = address{
			http: freeTransportE2EPort(t, usedPorts), https: freeTransportE2EPort(t, usedPorts),
			cache: freeTransportE2EPortPair(t, usedPorts),
		}
	}
	peerStarted := false
	startNode := func(index int) *daptinE2EFixture {
		nodeOptions := options
		addr := nodes[index]
		nodeOptions.olricPort = addr.cache
		if index == 1 || peerStarted {
			nodeOptions.olricPeers = fmt.Sprintf("127.0.0.1:%d", nodes[1-index].cache+1)
		}
		base := fmt.Sprintf("http://127.0.0.1:%d", addr.http)
		process := startTransportE2EDaptin(t, addr.http, addr.https, base, nodeOptions)
		return &daptinE2EFixture{URL: base, Client: &http.Client{Timeout: 20 * time.Second}, Process: process}
	}
	return func() *daptinE2EFixture { return startNode(0) }, func() *daptinE2EFixture {
		node := startNode(1)
		peerStarted = true
		return node
	}
}

func runBookingAttemptResolution(t *testing.T, fixture *daptinE2EFixture, restart, startPeer func() *daptinE2EFixture, faultDB *sqlx.DB, admin, owner, foreign, calendar string) {
	t.Helper()
	day := time.Now().UTC().AddDate(0, 0, 5)
	hours := fmt.Sprintf(`{%q:[{"Start":"09:00","End":"17:00"}]}`, strings.ToLower(day.Weekday().String()[:3]))
	page := accessGroupsE2ECreateRecord(t, fixture.Client, fixture.URL, owner, "bookable", map[string]interface{}{
		"title": "Attempt resolution", "published": true, "destination_collection_id": calendar,
		"time_zone": "UTC", "weekly_hours": hours, "duration_minutes": 30, "increment_minutes": 30,
		"minimum_notice_minutes": 0, "horizon_days": 30, "capacity": 1,
	})
	accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodPost, fixture.URL+"/action/bookable/set_calendar", owner,
		map[string]interface{}{"bookable_ref": page, "calendar_ref": calendar, "enabled": true}, http.StatusOK)
	slots := bookingActionAttributes(t, bookingAttemptRequest(t, fixture, "slots", "", map[string]interface{}{"bookable_ref": page, "date": day.Format("2006-01-02")}, http.StatusOK))["slots"].([]interface{})
	if len(slots) < 11 {
		t.Fatal("need at least eleven available slots")
	}
	request := func(name string, slot interface{}) map[string]interface{} {
		return map[string]interface{}{"bookable_ref": page, "start": slot, "guest_name": name,
			"guest_email": "attempt@example.invalid", "attempt_key": uuid.NewString()}
	}
	counts := func(fixture *daptinE2EFixture) [4]int {
		var result [4]int
		for index, entity := range []string{"booking", "calendar", "cal_mail", "booking_fence"} {
			url := fixture.URL + "/api/" + entity + "?page%5Bsize%5D=1000"
			result[index] = len(accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodGet, url, admin, nil, http.StatusOK)))
		}
		return result
	}
	setPublished := func(fixture *daptinE2EFixture, published bool) {
		t.Helper()
		accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodPatch, fixture.URL+"/api/bookable/"+page, owner,
			accessGroupsE2ERecordPayload("bookable", page, map[string]interface{}{"published": published}), http.StatusOK)
	}

	original, uncertain := request("First guest", slots[0]), request("Uncertain guest", slots[0])
	receipt := bookingActionAttributes(t, bookingAttemptRequest(t, fixture, "reserve", "", original, http.StatusOK))
	assertAttemptReceipt(t, bookingActionAttributes(t, bookingAttemptRequest(t, fixture, "fence_attempt", "", original, http.StatusOK)), receipt)
	equivalent := maps.Clone(original)
	equivalent["guest_name"], equivalent["guest_email"], equivalent["answers"] = " First guest ", "ATTEMPT@example.invalid", "{}"
	assertAttemptReceipt(t, bookingActionAttributes(t, bookingAttemptRequest(t, fixture, "lookup_attempt", "", equivalent, http.StatusOK)), receipt)
	bookingAttemptRequest(t, fixture, "reserve", "", uncertain, http.StatusConflict)
	baseline := counts(fixture)
	assertAttemptState(t, fixture, "lookup_attempt", uncertain, "unknown")
	if got := counts(fixture); got != baseline {
		t.Fatalf("read-only lookup wrote resources: before=%v after=%v", baseline, got)
	}

	// Fence over GraphQL and recover the same result over REST. Success must
	// describe a committed fence before the client books an alternative.
	graph := bookingFenceGraphQL(t, fixture, uncertain)
	if state, _ := transportE2EFindString(graph, "attempt_state"); state != "rejected" || transportE2EGraphQLHasErrors(graph) {
		t.Fatalf("GraphQL fence returned %v", graph)
	}
	assertAttemptState(t, fixture, "lookup_attempt", uncertain, "rejected")
	assertAttemptState(t, fixture, "fence_attempt", uncertain, "rejected")
	afterFence := baseline
	afterFence[3]++
	if got := counts(fixture); got != afterFence {
		t.Fatalf("fence did not create exactly one rejection and no booking side effects: before=%v after=%v", baseline, got)
	}
	accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodGet, fixture.URL+"/api/booking_fence", owner, nil, http.StatusForbidden)
	fences := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodGet, fixture.URL+"/api/booking_fence", admin, nil, http.StatusOK))
	fenceID := fences[0].(map[string]interface{})["id"].(string)
	accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodDelete, fixture.URL+"/api/booking_fence/"+fenceID, owner, nil, http.StatusForbidden)

	for field, value := range map[string]interface{}{"guest_name": "Wrong name", "guest_email": "wrong@example.net", "start": slots[1], "answers": map[string]string{"changed": "yes"}} {
		mismatch := maps.Clone(uncertain)
		mismatch[field] = value
		for _, action := range []string{"lookup_attempt", "fence_attempt", "reserve"} {
			response := bookingAttemptRequest(t, fixture, action, "", mismatch, http.StatusConflict)
			if _, ok := transportE2EFindString(response, "token"); ok {
				t.Fatalf("%s disclosed a token with mismatched %s", action, field)
			}
		}
	}
	wrongReceipt := maps.Clone(original)
	wrongReceipt["guest_email"] = "wrong@example.net"
	for _, action := range []string{"lookup_attempt", "fence_attempt"} {
		response := bookingAttemptRequest(t, fixture, action, "", wrongReceipt, http.StatusConflict)
		if _, ok := transportE2EFindString(response, "token"); ok {
			t.Fatalf("%s disclosed a committed receipt with the wrong payload", action)
		}
		for _, invalid := range []interface{}{nil, "invalid-key"} {
			missingKey := maps.Clone(uncertain)
			missingKey["attempt_key"] = invalid
			bookingAttemptRequest(t, fixture, action, "", missingKey, http.StatusBadRequest)
		}
	}

	alternative := maps.Clone(uncertain)
	alternative["start"], alternative["attempt_key"] = slots[1], uuid.NewString()
	bookingAttemptRequest(t, fixture, "reserve", "", alternative, http.StatusOK)
	bookingAttemptRequest(t, fixture, "cancel", "", map[string]interface{}{"booking_ref": receipt["booking_ref"], "token": receipt["token"]}, http.StatusOK)
	setPublished(fixture, false)
	privateUnknown := request("Other guest", slots[0])
	for _, action := range []string{"lookup_attempt", "fence_attempt"} {
		bookingAttemptRequest(t, fixture, action, foreign, privateUnknown, http.StatusNotFound)
		bookingAttemptRequest(t, fixture, action, owner, wrongReceipt, http.StatusNotFound)
		known := bookingActionAttributes(t, bookingAttemptRequest(t, fixture, action, "", original, http.StatusOK))
		assertAttemptReceipt(t, known, receipt)
		if known["state"] != "cancelled" {
			t.Fatalf("%s did not preserve the original cancelled booking: %v", action, known)
		}
		assertAttemptState(t, fixture, action, uncertain, "rejected")
	}
	var peer *daptinE2EFixture
	if startPeer != nil {
		peer = startPeer()
		if faultDB != nil {
			waitForLLME2ECluster(t, fixture.Client, fixture.URL, peer.URL, admin)
		}
	}
	fixture.Process.stopProcess()
	if peer != nil {
		assertAttemptState(t, peer, "lookup_attempt", uncertain, "rejected")
	}
	fixture = restart()
	if peer != nil && faultDB != nil {
		waitForLLME2ECluster(t, fixture.Client, fixture.URL, peer.URL, admin)
	}
	setPublished(fixture, true)
	if peer != nil && faultDB != nil {
		detach := map[string]interface{}{"bookable_ref": page, "calendar_ref": calendar, "enabled": false}
		bookingAttemptRequest(t, peer, "set_calendar", foreign, detach, http.StatusForbidden)
		bookingAttemptRequest(t, peer, "set_calendar", owner, detach, http.StatusOK)
		bookingAttemptRequest(t, fixture, "slots", "", map[string]interface{}{
			"bookable_ref": page, "date": day.Format("2006-01-02"),
		}, http.StatusConflict)
		detach["enabled"] = true
		bookingAttemptRequest(t, fixture, "set_calendar", owner, detach, http.StatusOK)
	}
	beforeReplay := counts(fixture)
	response := bookingAttemptRequest(t, fixture, "reserve", "", uncertain, http.StatusConflict)
	if !strings.Contains(fmt.Sprint(response), "attempt was rejected") {
		t.Fatalf("delayed reservation reached availability checks: %v", response)
	}
	assertAttemptState(t, fixture, "lookup_attempt", uncertain, "rejected")
	if got := counts(fixture); got != beforeReplay {
		t.Fatalf("delayed reserve wrote resources: before=%v after=%v", beforeReplay, got)
	}

	if peer == nil {
		peer = fixture
	}
	racing := request("Racing guest", slots[2])
	runBookingFenceRace(t, fixture, peer, racing)

	t.Run("lost responses", func(t *testing.T) {
		reserved := request("Lost reserve acknowledgement", slots[3])
		received := loseBookingResponse(t, fixture, "reserve", reserved)
		assertAttemptReceipt(t, bookingActionAttributes(t, bookingAttemptRequest(t, peer, "lookup_attempt", "", reserved, http.StatusOK)), received)
		assertAttemptReceipt(t, bookingActionAttributes(t, bookingAttemptRequest(t, peer, "fence_attempt", "", reserved, http.StatusOK)), received)
		fenced := request("Lost fence acknowledgement", slots[4])
		if result := loseBookingResponse(t, peer, "fence_attempt", fenced); result["attempt_state"] != "rejected" {
			t.Fatalf("unexpected upstream fence response: %v", result["attempt_state"])
		}
		assertAttemptState(t, fixture, "lookup_attempt", fenced, "rejected")
		bookingAttemptRequest(t, fixture, "reserve", "", fenced, http.StatusConflict)
	})
	if faultDB != nil {
		testPostgresBookingAdmission(t, faultDB, fixture, peer, counts, []map[string]interface{}{
			request("Reserve holds admission", slots[5]), request("Fence holds admission", slots[6]),
			request("Failed reserve commit", slots[7]), request("Failed fence commit", slots[8]),
		})
	}
	if faultDB == nil && startPeer == nil {
		t.Run("rejection limit preserves earlier fences", func(t *testing.T) {
			seedBookingFenceLimit(t, fixture, admin, page, counts(fixture)[3])
			last := request("Last accepted fence", slots[9])
			assertAttemptState(t, fixture, "fence_attempt", last, "rejected")
			overflow := request("Over the fence limit", slots[10])
			bookingAttemptRequest(t, fixture, "fence_attempt", "", overflow, http.StatusTooManyRequests)
			assertAttemptState(t, fixture, "lookup_attempt", overflow, "unknown")
			assertAttemptState(t, fixture, "fence_attempt", uncertain, "rejected")
			bookingAttemptRequest(t, fixture, "reserve", "", uncertain, http.StatusConflict)
			bookingAttemptRequest(t, fixture, "reserve", "", overflow, http.StatusOK)
		})
	}
}

func seedBookingFenceLimit(t *testing.T, fixture *daptinE2EFixture, admin, page string, existing int) {
	t.Helper()
	const limit = 4096
	rows := make([]map[string]interface{}, 0, limit-1-existing)
	for i := 1; i < limit-existing; i++ {
		rows = append(rows, map[string]interface{}{
			"bookable_ref": page, "attempt_hash": fmt.Sprintf("%064x", i), "request_hash": strings.Repeat("0", 64),
		})
	}
	path := filepath.Join(t.TempDir(), "fence-capacity.json")
	data, err := json.Marshal(map[string]interface{}{"booking_fence": rows})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	schema := mustAgentJSON(map[string]interface{}{"Imports": []interface{}{
		map[string]interface{}{"Entity": "booking_fence", "FilePath": path, "FileType": "json"},
	}})
	transportE2EPostJSON(t, fixture.Client, fixture.URL+"/action/world/upload_system_schema", admin, map[string]interface{}{
		"schema_file": []interface{}{map[string]interface{}{"name": "fence-capacity.json", "file": base64.StdEncoding.EncodeToString(schema)}},
	})
}

func loseBookingResponse(t *testing.T, node *daptinE2EFixture, action string, request map[string]interface{}) map[string]interface{} {
	t.Helper()
	payload, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	upstream := make(chan davE2EResponse, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstream <- davE2ERequest(node.Client, http.MethodPost, node.URL+"/action/bookable/"+action, "", "application/json", string(payload), nil)
		connection, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = connection.Close()
		}
	}))
	defer proxy.Close()
	lost := davE2ERequest(proxy.Client(), http.MethodPost, proxy.URL, "", "application/json", string(payload), nil)
	if !errors.Is(lost.err, io.EOF) {
		t.Fatalf("client did not lose the %s acknowledgement: status=%d error=%v", action, lost.status, lost.err)
	}
	committed := <-upstream
	if committed.status != http.StatusOK || committed.err != nil {
		t.Fatalf("%s failed upstream: status=%d error=%v", action, committed.status, committed.err)
	}
	var value interface{}
	if err := json.Unmarshal([]byte(committed.body), &value); err != nil {
		t.Fatal(err)
	}
	return bookingActionAttributes(t, value)
}

func bookingAttemptRequest(t *testing.T, fixture *daptinE2EFixture, action, token string, request map[string]interface{}, status int) interface{} {
	t.Helper()
	return accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodPost, fixture.URL+"/action/bookable/"+action, token, request, status)
}

func bookingFenceGraphQL(t *testing.T, fixture *daptinE2EFixture, attempt map[string]interface{}) interface{} {
	t.Helper()
	return transportE2EPostJSON(t, fixture.Client, fixture.URL+"/graphql", "", map[string]interface{}{
		"query": fmt.Sprintf(`mutation { executeFenceAttemptOnBookable(bookable_ref: %q, start: %q, guest_name: %q, guest_email: %q, attempt_key: %q) { Attributes { attempt_state booking_ref token } } }`,
			attempt["bookable_ref"], attempt["start"], attempt["guest_name"], attempt["guest_email"], attempt["attempt_key"]),
	})
}

func bookingActionAttributes(t *testing.T, value interface{}) map[string]interface{} {
	t.Helper()
	items, ok := value.([]interface{})
	if !ok || len(items) != 1 {
		t.Fatalf("expected one action response: %v", value)
	}
	return items[0].(map[string]interface{})["Attributes"].(map[string]interface{})
}

func assertAttemptState(t *testing.T, fixture *daptinE2EFixture, action string, request map[string]interface{}, state string) {
	t.Helper()
	result := bookingActionAttributes(t, bookingAttemptRequest(t, fixture, action, "", request, http.StatusOK))
	if result["attempt_state"] != state || result["booking_ref"] != nil || result["token"] != nil {
		t.Fatalf("%s returned %v, want %s without a receipt", action, result, state)
	}
}

func assertAttemptReceipt(t *testing.T, resolved, receipt map[string]interface{}) {
	t.Helper()
	if resolved["attempt_state"] != "committed" || resolved["booking_ref"] != receipt["booking_ref"] || resolved["token"] != receipt["token"] {
		t.Fatalf("resolution returned %v, want the original private receipt", resolved["attempt_state"])
	}
}

func runBookingFenceRace(t *testing.T, first, second *daptinE2EFixture, request map[string]interface{}) {
	t.Helper()
	payload, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	var reserve, fence davE2EResponse
	start := make(chan struct{})
	var wait sync.WaitGroup
	wait.Add(2)
	go func() {
		defer wait.Done()
		<-start
		reserve = davE2ERequest(first.Client, http.MethodPost, first.URL+"/action/bookable/reserve", "", "application/json", string(payload), nil)
	}()
	go func() {
		defer wait.Done()
		<-start
		fence = davE2ERequest(second.Client, http.MethodPost, second.URL+"/action/bookable/fence_attempt", "", "application/json", string(payload), nil)
	}()
	close(start)
	wait.Wait()
	if reserve.err != nil || fence.err != nil || fence.status != http.StatusOK {
		t.Fatalf("reserve/fence race: reserve=%+v fence=%+v", reserve, fence)
	}
	var decoded interface{}
	if err := json.Unmarshal([]byte(fence.body), &decoded); err != nil {
		t.Fatal(err)
	}
	resolution := bookingActionAttributes(t, decoded)
	switch resolution["attempt_state"] {
	case "committed":
		if reserve.status != http.StatusOK {
			t.Fatalf("fence returned a receipt after reserve failed: %d", reserve.status)
		}
		if err := json.Unmarshal([]byte(reserve.body), &decoded); err != nil {
			t.Fatal(err)
		}
		assertAttemptReceipt(t, resolution, bookingActionAttributes(t, decoded))
	case "rejected":
		if reserve.status != http.StatusConflict {
			t.Fatalf("reserve returned %d after the attempt was fenced", reserve.status)
		}
		assertAttemptState(t, first, "lookup_attempt", request, "rejected")
	default:
		t.Fatalf("unexpected fence result: %v", resolution["attempt_state"])
	}
}
