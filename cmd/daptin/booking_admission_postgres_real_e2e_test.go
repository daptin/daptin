package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
)

// These checks exercise the database admission and commit boundary. The
// disposable PostgreSQL trigger only injects a wait or a commit error. All
// booking, fence, and calendar data comes from the normal HTTP actions.
func testPostgresBookingAdmission(t *testing.T, db *sqlx.DB, first, second *daptinE2EFixture, counts func(*daptinE2EFixture) [4]int, attempts []map[string]interface{}) {
	t.Helper()
	for index, winner := range []string{"reserve", "fence_attempt"} {
		t.Run(winner+" holds admission through commit", func(t *testing.T) {
			table, loser := "booking", "fence_attempt"
			if winner == "fence_attempt" {
				table, loser = "booking_fence", "reserve"
			}
			installBookingCommitProbe(t, db, table, false)
			before := counts(first)
			control, err := db.Beginx()
			if err != nil {
				t.Fatal(err)
			}
			defer control.Rollback()
			var blocker int
			if err := control.Get(&blocker, "select pg_backend_pid() from pg_advisory_xact_lock(73470347)"); err != nil {
				t.Fatal(err)
			}

			payload, err := json.Marshal(attempts[index])
			if err != nil {
				t.Fatal(err)
			}
			submit := func(node *daptinE2EFixture, action string) <-chan davE2EResponse {
				done := make(chan davE2EResponse, 1)
				go func() {
					done <- davE2ERequest(node.Client, http.MethodPost, node.URL+"/action/bookable/"+action, "", "application/json", string(payload), nil)
				}()
				return done
			}
			won := submit(first, winner)
			winnerPID := waitForBookingPostgresBlocker(t, db, blocker)
			lost := submit(second, loser)
			waitForBookingPostgresBlocker(t, db, winnerPID)
			if err := control.Commit(); err != nil {
				t.Fatal(err)
			}

			winnerResult, loserResult := <-won, <-lost
			if winnerResult.err != nil || winnerResult.status != http.StatusOK || loserResult.err != nil {
				t.Fatalf("unexpected %s ordering: winner=%+v loser=%+v", winner, winnerResult, loserResult)
			}
			if winner == "reserve" {
				if loserResult.status != http.StatusOK {
					t.Fatalf("fence did not recover the winning receipt: %d", loserResult.status)
				}
				assertAttemptReceipt(t, bookingAdmissionResponse(t, loserResult), bookingAdmissionResponse(t, winnerResult))
				before[0]++
				before[1]++
				before[2]++
			} else {
				if loserResult.status != http.StatusConflict || bookingAdmissionResponse(t, winnerResult)["attempt_state"] != "rejected" {
					t.Fatalf("reserve did not honor the winning fence: %d", loserResult.status)
				}
				before[3]++
			}
			if got := counts(second); got != before {
				t.Fatalf("unexpected durable side effects: got %v, want %v", got, before)
			}
		})
	}

	t.Run("reserve commit failure rolls back the booking and invitation", func(t *testing.T) {
		installBookingCommitProbe(t, db, "booking", true)
		before := counts(first)
		result := bookingAttemptRequest(t, first, "reserve", "", attempts[2], http.StatusInternalServerError)
		if !strings.Contains(fmt.Sprint(result), "forced booking commit failure") {
			t.Fatal("reservation did not reach the deferred commit fault")
		}
		assertAttemptState(t, second, "lookup_attempt", attempts[2], "unknown")
		if got := counts(second); got != before {
			t.Fatalf("failed reserve commit left durable side effects: before=%v after=%v", before, got)
		}
	})
	t.Run("fence commit failure returns no terminal result on REST or GraphQL", func(t *testing.T) {
		installBookingCommitProbe(t, db, "booking_fence", true)
		before := counts(first)
		attempt := attempts[3]
		rest := bookingAttemptRequest(t, first, "fence_attempt", "", attempt, http.StatusInternalServerError)
		if !strings.Contains(fmt.Sprint(rest), "forced booking commit failure") {
			t.Fatal("REST fence did not reach the deferred commit fault")
		}
		graph := bookingFenceGraphQL(t, second, attempt)
		if !transportE2EGraphQLHasErrors(graph) || !strings.Contains(fmt.Sprint(graph), "forced booking commit failure") {
			t.Fatalf("GraphQL fence did not report the commit failure: %v", graph)
		}
		if state, _ := transportE2EFindString(graph, "attempt_state"); state == "rejected" {
			t.Fatal("GraphQL acknowledged a rejected attempt that did not commit")
		}
		assertAttemptState(t, first, "lookup_attempt", attempt, "unknown")
		if got := counts(second); got != before {
			t.Fatalf("failed fence commit left durable side effects: before=%v after=%v", before, got)
		}
	})
	// Both failed attempts can still be resolved after the fault is removed.
	result := bookingActionAttributes(t, bookingAttemptRequest(t, first, "reserve", "", attempts[2], http.StatusOK))
	assertAttemptReceipt(t, bookingActionAttributes(t, bookingAttemptRequest(t, second, "fence_attempt", "", attempts[2], http.StatusOK)), result)
	assertAttemptState(t, second, "fence_attempt", attempts[3], "rejected")
	bookingAttemptRequest(t, first, "reserve", "", attempts[3], http.StatusConflict)
}

func installBookingCommitProbe(t *testing.T, db *sqlx.DB, table string, fail bool) {
	t.Helper()
	body := "PERFORM pg_advisory_xact_lock(73470347);"
	if fail {
		body = "RAISE EXCEPTION 'forced booking commit failure';"
	}
	// Table names and trigger bodies are fixed by the test above.
	if _, err := db.Exec("CREATE FUNCTION booking_commit_probe() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN " + body + " RETURN NEW; END; $$"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec("DROP FUNCTION booking_commit_probe() CASCADE"); err != nil {
			t.Errorf("remove isolated booking commit probe: %v", err)
		}
	})
	if _, err := db.Exec("CREATE CONSTRAINT TRIGGER booking_commit_probe AFTER INSERT ON " + table +
		" DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION booking_commit_probe()"); err != nil {
		t.Fatal(err)
	}
}

func waitForBookingPostgresBlocker(t *testing.T, db *sqlx.DB, blocker int) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		var pid int
		err := db.GetContext(ctx, &pid, "select pid from pg_stat_activity where datname = current_database() and $1 = any(pg_blocking_pids(pid)) limit 1", blocker)
		if err == nil {
			return pid
		}
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("inspect PostgreSQL blocker %d: %v", blocker, err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no booking transaction waited on PostgreSQL backend %d", blocker)
		case <-ticker.C:
		}
	}
}

func bookingAdmissionResponse(t *testing.T, response davE2EResponse) map[string]interface{} {
	t.Helper()
	var decoded interface{}
	if err := json.Unmarshal([]byte(response.body), &decoded); err != nil {
		t.Fatal(err)
	}
	return bookingActionAttributes(t, decoded)
}
