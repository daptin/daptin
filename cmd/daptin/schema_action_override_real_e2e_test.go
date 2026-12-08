package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
)

func TestSchemaActionOverrideRealE2E(t *testing.T) {
	requireRealE2E(t)
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			newDatabase := func(t *testing.T) transportE2EDaptinOptions {
				t.Helper()
				if backend == "sqlite" {
					return transportE2EDaptinOptions{connectionString: filepath.Join(t.TempDir(), "actions.db")}
				}
				if os.Getenv("DAPTIN_E2E_MAIL_POSTGRES_BIN") == "" {
					t.Skip("set DAPTIN_E2E_MAIL_POSTGRES_BIN for disposable PostgreSQL")
				}
				return mailProtocolDatabase(t)
			}
			t.Run("fresh", func(t *testing.T) {
				options := newDatabase(t)
				options.schema = reservationOverrideSchema(auth.GroupExecute)
				fixture := startDaptinE2E(t, options)
				admin := fixture.SignupAdmin(t)
				member := accessGroupsE2ESignupSigninUser(t, fixture.Client, fixture.URL, admin, "override-member")
				assertReservationOverride(t, fixture, member, http.StatusOK)
				assertReservationOverride(t, fixture, "", http.StatusForbidden)
				reservationActionID(t, fixture, admin, "Reservation override")
			})
			t.Run("existing", func(t *testing.T) {
				options := newDatabase(t)
				options.schema = "EnableGraphQL: true\n"
				fixture := startDaptinE2E(t, options)
				admin := fixture.SignupAdmin(t)
				member := accessGroupsE2ESignupSigninUser(t, fixture.Client, fixture.URL, admin, "override-member")
				original := reservationActionID(t, fixture, admin, "Reserve appointment")
				fixture.Process.stopProcess()

				for _, grant := range []auth.AuthPermission{auth.GroupExecute, auth.None} {
					options.schema = reservationOverrideSchema(grant)
					fixture = startDaptinE2E(t, options)
					if id := reservationActionID(t, fixture, admin, "Reservation override"); id != original {
						t.Fatalf("override changed action reference from %s to %s", original, id)
					}
					assertReservationOverride(t, fixture, admin, http.StatusOK)
					if grant == auth.GroupExecute {
						assertReservationOverride(t, fixture, member, http.StatusOK)
					} else {
						assertReservationOverride(t, fixture, member, http.StatusForbidden)
					}
					assertReservationOverride(t, fixture, "", http.StatusForbidden)
					fixture.Process.stopProcess()
				}

				options.schema = "EnableGraphQL: true\n"
				fixture = startDaptinE2E(t, options)
				if id := reservationActionID(t, fixture, admin, "Reserve appointment"); id != original {
					t.Fatalf("removal changed action reference from %s to %s", original, id)
				}
			})
			t.Run("API recovery on fresh startup", func(t *testing.T) {
				options := newDatabase(t)
				options.schema = strings.Replace(reservationOverrideSchema(auth.GroupExecute), "Name: users", "Name: missing-action-override-group", 1)
				fixture := startDaptinE2E(t, options)
				admin := fixture.SignupAdmin(t)
				member := accessGroupsE2ESignupSigninUser(t, fixture.Client, fixture.URL, admin, "recovery-member")
				assertReservationOverride(t, fixture, "", http.StatusNotFound)
				assertReservationOverride(t, fixture, member, http.StatusNotFound)
				assertReservationOverride(t, fixture, admin, http.StatusNotFound)
				ready, err := fixture.Client.Get(fixture.URL + "/ready")
				if err != nil {
					t.Fatal(err)
				}
				ready.Body.Close()
				if ready.StatusCode != http.StatusOK {
					t.Fatalf("readiness returned %d", ready.StatusCode)
				}
				if !strings.Contains(fixture.Process.logs.String(), "initialize action table: default group [missing-action-override-group] not found") {
					t.Fatal("startup did not report the rejected override")
				}
				accessGroupsE2ECreateUsergroup(t, fixture.Client, fixture.URL, admin, "missing-action-override-group")
				transportE2EPostJSON(t, fixture.Client, fixture.URL+"/action/world/restart_daptin", admin, map[string]interface{}{})
				waitForAdminRestart(t, fixture.Client, fixture.URL)
				reservationActionID(t, fixture, admin, "Reservation override")
				assertReservationOverride(t, fixture, admin, http.StatusOK)
				assertReservationOverride(t, fixture, member, http.StatusForbidden)
			})
			t.Run("failed override retains committed catalog", func(t *testing.T) {
				options := newDatabase(t)
				options.schema = reservationOverrideSchema(auth.GroupExecute)
				fixture := startDaptinE2E(t, options)
				admin := fixture.SignupAdmin(t)
				member := accessGroupsE2ESignupSigninUser(t, fixture.Client, fixture.URL, admin, "retained-override-member")
				original := reservationActionID(t, fixture, admin, "Reservation override")
				fixture.Process.stopProcess()

				options.schema = strings.NewReplacer("Name: users", "Name: missing-action-override-group",
					"Label: Reservation override", "Label: Rejected override", "notice", "other_input").
					Replace(reservationOverrideSchema(auth.None))
				fixture = startDaptinE2E(t, options)
				if id := reservationActionID(t, fixture, admin, "Reservation override"); id != original {
					t.Fatalf("failed override changed action reference from %s to %s", original, id)
				}
				assertReservationOverride(t, fixture, member, http.StatusOK)
				assertReservationOverride(t, fixture, "", http.StatusForbidden)
			})
			if backend == "postgres" {
				t.Run("warm peer", func(t *testing.T) {
					options := newDatabase(t)
					usedPorts := map[int]bool{}
					seed := ""
					start := func(schema string) *daptinE2EFixture {
						port := freeTransportE2EPort(t, usedPorts)
						httpsPort := freeTransportE2EPort(t, usedPorts)
						options.olricPort = freeTransportE2EPortPair(t, usedPorts)
						options.olricPeers = seed
						options.schema = schema
						if seed == "" {
							seed = fmt.Sprintf("127.0.0.1:%d", options.olricPort+1)
						}
						base := fmt.Sprintf("http://127.0.0.1:%d", port)
						process := startTransportE2EDaptin(t, port, httpsPort, base, options)
						return &daptinE2EFixture{URL: base, Client: &http.Client{Timeout: 20 * time.Second}, Process: process}
					}
					baseline := fmt.Sprintf("EnableGraphQL: true\nTables:\n  - TableName: bookable\n    Permission: %d\n", auth.GuestExecute|auth.AuthenticatedExecute)
					first := start(baseline)
					admin := first.SignupAdmin(t)
					oldID := reservationActionID(t, first, admin, "Reserve appointment")
					accessGroupsE2ERequestJSON(t, first.Client, http.MethodPost, first.URL+"/action/bookable/reserve", "",
						map[string]interface{}{
							"bookable_ref": "26b4bcca-32d6-4d3e-bfaf-419978316148", "start": "2030-01-01T10:00:00Z",
							"guest_name": "Guest", "guest_email": "guest@example.net", "attempt_key": "dfec808d-1a3f-4be3-90af-fa6fe5023378",
						}, http.StatusNotFound)

					second := start(reservationOverrideSchema(auth.GroupExecute))
					if id := reservationActionID(t, second, admin, "Reservation override"); id != oldID {
						t.Fatalf("override changed action reference from %s to %s", oldID, id)
					}
					assertReservationOverride(t, second, admin, http.StatusOK)
					assertReservationOverride(t, first, "", http.StatusForbidden)
					result := accessGroupsE2ERequestJSON(t, first.Client, http.MethodPost, first.URL+"/action/bookable/reserve", admin,
						map[string]interface{}{"notice": "warm peer sees override"}, http.StatusOK)
					if message, ok := transportE2EFindString(result, "message"); !ok || message != "warm peer sees override" {
						t.Fatalf("warm peer used a stale action: %v", result)
					}
				})
			}
		})
	}
}

func reservationOverrideSchema(groupPermission auth.AuthPermission) string {
	return fmt.Sprintf(`EnableGraphQL: true
Tables:
  - TableName: bookable
    Permission: %d
Actions:
  - Name: reserve
    OnType: bookable
    Label: Reservation override
    InstanceOptional: true
    Permission: 0
    AccessGroups:
      - {Name: users, Permission: %d}
    InFields:
      - {Name: notice, ColumnName: notice, ColumnType: label}
    OutFields:
      - Type: client.notify
        Method: ACTIONRESPONSE
        Attributes:
          type: info
          message: "~notice"
          details:
            confirmed: true
            count: 2
`, auth.GuestExecute|auth.AuthenticatedExecute, groupPermission)
}

func reservationActionID(t *testing.T, fixture *daptinE2EFixture, admin, label string) string {
	t.Helper()
	ready, err := fixture.Client.Get(fixture.URL + "/ready")
	if err != nil {
		t.Fatal(err)
	}
	ready.Body.Close()
	if ready.StatusCode != http.StatusOK {
		t.Fatalf("readiness returned %d", ready.StatusCode)
	}
	response := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodGet, fixture.URL+"/api/action?page%5Bsize%5D=1000", admin, nil, http.StatusOK)
	reserveID, unrelated := "", false
	for _, item := range accessGroupsE2EDataArray(t, response) {
		row := item.(map[string]interface{})
		attributes := row["attributes"].(map[string]interface{})
		switch attributes["action_name"] {
		case "reserve":
			if reserveID != "" || attributes["label"] != label {
				t.Fatalf("unexpected reserve action row: %v", attributes)
			}
			reserveID = row["id"].(string)
		case "signup":
			unrelated = true
		}
	}
	if reserveID == "" || !unrelated {
		t.Fatalf("action catalog missing reserve or signup")
	}
	return reserveID
}

func assertReservationOverride(t *testing.T, fixture *daptinE2EFixture, token string, status int) {
	t.Helper()
	const notice = "selected schema override"
	result := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodPost, fixture.URL+"/action/bookable/reserve", token,
		map[string]interface{}{"notice": notice}, status)
	if status != http.StatusOK {
		return
	}
	if message, ok := transportE2EFindString(result, "message"); !ok || message != notice {
		t.Fatalf("REST did not execute the override: %v", result)
	}
	result = transportE2EPostJSON(t, fixture.Client, fixture.URL+"/graphql", token, map[string]interface{}{
		"query": `mutation { executeReserveOnBookable(notice: "selected schema override") { Attributes { message } Payload } }`,
	})
	const prefix = "data.executeReserveOnBookable.0."
	message, _ := transportE2EPath(result, prefix+"Attributes.message")
	payloadMessage, _ := transportE2EPath(result, prefix+"Payload.message")
	confirmed, _ := transportE2EPath(result, prefix+"Payload.details.confirmed")
	count, _ := transportE2EPath(result, prefix+"Payload.details.count")
	if transportE2EGraphQLHasErrors(result) || message != notice || payloadMessage != notice || confirmed != true || count != float64(2) {
		t.Fatalf("GraphQL did not execute the override: %v", result)
	}
}
