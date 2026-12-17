package main

import (
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

func TestBookingChangeRetryRealE2E(t *testing.T) {
	requireRealE2E(t)
	t.Run("sqlite", func(t *testing.T) {
		runBookingChangeRetry(t, "sqlite3", filepath.Join(t.TempDir(), "booking.db"))
	})
	t.Run("postgres", func(t *testing.T) {
		if os.Getenv("DAPTIN_E2E_MAIL_POSTGRES_BIN") == "" {
			t.Skip("set DAPTIN_E2E_MAIL_POSTGRES_BIN for disposable PostgreSQL")
		}
		options := mailProtocolDatabase(t)
		runBookingChangeRetry(t, options.databaseType, options.connectionString)
	})
	t.Run("mysql", func(t *testing.T) {
		dsn := os.Getenv("DAPTIN_TEST_BOOKING_MYSQL_DSN")
		if dsn == "" {
			t.Skip("set DAPTIN_TEST_BOOKING_MYSQL_DSN to an empty disposable MariaDB database")
		}
		runBookingChangeRetry(t, "mysql", dsn)
	})
}

func runBookingChangeRetry(t *testing.T, databaseType, dsn string) {
	t.Helper()
	start := bookingE2EServerStarter(t, databaseType, dsn)
	fixture := start()
	admin := fixture.SignupAdmin(t)
	action := accessGroupsE2EFindActionID(t, fixture.Client, fixture.URL, admin, "bookable", "set_calendar")
	accessGroupsE2EGrantUsersExecute(t, fixture.Client, fixture.URL, admin, "action", action)
	ftpE2ESetConfig(t, fixture.Client, fixture.URL, admin, "caldav.enable", "true")
	ftpE2ESetConfig(t, fixture.Client, fixture.URL, admin, "graphql.enable", "true")
	fixture.Process.stopProcess()
	fixture = start()
	owner := accessGroupsE2ESignupSigninUser(t, fixture.Client, fixture.URL, admin, "change-owner")
	foreign := accessGroupsE2ESignupSigninUser(t, fixture.Client, fixture.URL, admin, "change-foreign")
	principal := davE2EExpect(t, davE2ERequest(fixture.Client, "PROPFIND", fixture.URL+"/caldav/", owner,
		"application/xml", `<D:propfind xmlns:D="DAV:"><D:prop><D:current-user-principal/></D:prop></D:propfind>`, nil), http.StatusMultiStatus)
	match := regexp.MustCompile(`/caldav/([0-9a-f-]{36})/`).FindStringSubmatch(principal.body)
	if len(match) != 2 {
		t.Fatal("owner principal missing")
	}
	calendarURL := fixture.URL + "/caldav/" + match[1] + "/calendars/changes/"
	davE2EExpect(t, davE2ERequest(fixture.Client, "MKCOL", calendarURL, owner, "", "", nil), http.StatusCreated)
	calendar := accessGroupsE2EFindResourceID(t, fixture.Client, fixture.URL, admin, "collection", "name", "changes")
	enableBookingE2ECalendarMail(t, fixture, admin, calendar)
	day := time.Now().UTC().AddDate(0, 0, 5)
	hours := fmt.Sprintf(`{%q:[{"Start":"09:00","End":"17:00"}]}`, strings.ToLower(day.Weekday().String()[:3]))
	page := accessGroupsE2ECreateRecord(t, fixture.Client, fixture.URL, owner, "bookable", map[string]interface{}{
		"title": "Change retries", "published": true, "destination_collection_id": calendar,
		"time_zone": "UTC", "weekly_hours": hours, "duration_minutes": 30, "increment_minutes": 30,
		"minimum_notice_minutes": 0, "horizon_days": 30, "capacity": 1,
	})
	bookingAttemptRequest(t, fixture, "set_calendar", owner, map[string]interface{}{"bookable_ref": page, "calendar_ref": calendar, "enabled": true}, http.StatusOK)
	slots := bookingActionAttributes(t, bookingAttemptRequest(t, fixture, "slots", "", map[string]interface{}{
		"bookable_ref": page, "date": day.Format("2006-01-02"),
	}, http.StatusOK))["slots"].([]interface{})
	if len(slots) < 3 {
		t.Fatal("need three available slots")
	}
	reservation := bookingActionAttributes(t, bookingAttemptRequest(t, fixture, "reserve", "", map[string]interface{}{
		"bookable_ref": page, "start": slots[0], "guest_name": "Guest", "guest_email": "guest@example.invalid", "attempt_key": uuid.NewString(),
	}, http.StatusOK))
	calendars := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodGet,
		fixture.URL+"/api/calendar", admin, nil, http.StatusOK))
	eventPath := calendars[0].(map[string]interface{})["attributes"].(map[string]interface{})["rpath"].(string)
	calendarBody := func(messages int) string {
		t.Helper()
		event := davE2EExpect(t, davE2ERequest(fixture.Client, http.MethodGet, fixture.URL+eventPath, owner, "", "", nil), http.StatusOK)
		accessGroupsE2EAssertListCount(t, fixture.Client, fixture.URL, admin, "cal_mail", messages)
		return event.body
	}
	initialEvent := calendarBody(1)

	guest := map[string]interface{}{"booking_ref": reservation["booking_ref"], "token": reservation["token"]}
	sharedKey := uuid.NewString()
	fence := map[string]interface{}{
		"bookable_ref": page, "start": slots[1], "guest_name": "Guest", "guest_email": "guest@example.invalid", "attempt_key": sharedKey,
	}
	assertAttemptState(t, fixture, "fence_attempt", fence, "rejected")
	move := maps.Clone(guest)
	move["attempt_key"], move["start"] = sharedKey, slots[1]
	invalid := maps.Clone(move)
	invalid["attempt_key"] = "invalid"
	bookingAttemptRequest(t, fixture, "reschedule", "", invalid, http.StatusBadRequest)
	if databaseType == "postgres" {
		t.Run("commit failure", func(t *testing.T) {
			db, err := sqlx.Open(databaseType, dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			installBookingCommitProbe(t, db, "booking_fence", true)
			result := bookingAttemptRequest(t, fixture, "reschedule", "", move, http.StatusInternalServerError)
			if !strings.Contains(fmt.Sprint(result), "forced booking commit failure") {
				t.Fatal("reschedule did not reach the deferred receipt commit fault")
			}
		})
		if calendarBody(1) != initialEvent {
			t.Fatal("failed receipt commit changed the calendar event")
		}
	}
	moved := loseBookingResponse(t, fixture, "reschedule", move)
	if moved["start"] != slots[1] {
		t.Fatal("reschedule did not return the new start")
	}
	movedEvent := calendarBody(2)
	if movedEvent == initialEvent {
		t.Fatal("reschedule did not update the calendar event")
	}

	changed := maps.Clone(move)
	changed["start"] = slots[2]
	bookingAttemptRequest(t, fixture, "reschedule", "", changed, http.StatusConflict)
	bookingAttemptRequest(t, fixture, "cancel", "", move, http.StatusConflict)
	ownerMove := maps.Clone(move)
	delete(ownerMove, "token")
	bookingAttemptRequest(t, fixture, "reschedule", foreign, ownerMove, http.StatusForbidden)
	instant, err := time.Parse(time.RFC3339, slots[1].(string))
	if err != nil {
		t.Fatal(err)
	}
	ownerMove["start"] = instant.In(time.FixedZone("offset", 3600)).Format(time.RFC3339)
	replay := bookingActionAttributes(t, bookingAttemptRequest(t, fixture, "reschedule", owner, ownerMove, http.StatusOK))
	if !reflect.DeepEqual(replay, moved) {
		t.Fatal("authorized owner replay did not return the original reschedule receipt")
	}
	if calendarBody(2) != movedEvent {
		t.Fatal("reschedule replay changed the calendar event")
	}

	cancel := maps.Clone(guest)
	cancel["attempt_key"] = uuid.NewString()
	cancelled := loseBookingResponse(t, fixture, "cancel", cancel)
	if cancelled["state"] != "cancelled" {
		t.Fatal("cancel did not return a cancellation receipt")
	}
	cancelledEvent := calendarBody(3)
	if !strings.Contains(cancelledEvent, "STATUS:CANCELLED") {
		t.Fatal("cancel did not update the calendar event")
	}
	fixture.Process.stopProcess()
	fixture = start()

	graph := transportE2EPostJSON(t, fixture.Client, fixture.URL+"/graphql", "", map[string]interface{}{
		"query": fmt.Sprintf(`mutation { executeRescheduleOnBookable(booking_ref: %q, token: %q, start: %q, attempt_key: %q) { Payload } }`,
			move["booking_ref"], move["token"], move["start"], move["attempt_key"]),
	})
	if state, _ := transportE2EFindString(graph, "state"); state != "confirmed" || transportE2EGraphQLHasErrors(graph) {
		t.Fatal("GraphQL replay did not return the original reschedule state after cancellation and restart")
	}
	replay = bookingActionAttributes(t, bookingAttemptRequest(t, fixture, "reschedule", "", move, http.StatusOK))
	if !reflect.DeepEqual(replay, moved) {
		t.Fatal("reschedule replay did not return the original receipt after cancellation and restart")
	}
	assertAttemptState(t, fixture, "lookup_attempt", fence, "rejected")
	delete(cancel, "token")
	replay = bookingActionAttributes(t, bookingAttemptRequest(t, fixture, "cancel", owner, cancel, http.StatusOK))
	if !reflect.DeepEqual(replay, cancelled) {
		t.Fatal("cancel replay did not return the original receipt after restart")
	}
	status := bookingActionAttributes(t, bookingAttemptRequest(t, fixture, "status", "", guest, http.StatusOK))
	if status["state"] != "cancelled" {
		t.Fatal("replaying the reschedule changed current booking state")
	}
	if calendarBody(3) != cancelledEvent {
		t.Fatal("replays after restart changed the calendar event")
	}
	if databaseType == "sqlite3" {
		seedBookingFenceLimit(t, fixture, admin, page, 1)
		lastFence := maps.Clone(fence)
		lastFence["attempt_key"] = uuid.NewString()
		assertAttemptState(t, fixture, "fence_attempt", lastFence, "rejected")
		lastFence["attempt_key"] = uuid.NewString()
		bookingAttemptRequest(t, fixture, "fence_attempt", "", lastFence, http.StatusTooManyRequests)
	}
}
