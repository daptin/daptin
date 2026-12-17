package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

func TestCardDAVContactBatchRealE2E(t *testing.T) {
	requireRealE2E(t)
	t.Run("sqlite", func(t *testing.T) {
		testCardDAVContactBatch(t, transportE2EDaptinOptions{databaseType: "sqlite3", connectionString: filepath.Join(t.TempDir(), "contacts.db")})
	})
	t.Run("postgres", func(t *testing.T) {
		if os.Getenv("DAPTIN_E2E_MAIL_POSTGRES_BIN") == "" {
			t.Skip("set DAPTIN_E2E_MAIL_POSTGRES_BIN for disposable PostgreSQL")
		}
		testCardDAVContactBatch(t, mailProtocolDatabase(t))
	})
	t.Run("mysql", func(t *testing.T) {
		dsn := os.Getenv("DAPTIN_TEST_CARDDAV_BATCH_MYSQL_DSN")
		if dsn == "" {
			t.Skip("set DAPTIN_TEST_CARDDAV_BATCH_MYSQL_DSN to a disposable MariaDB database")
		}
		testCardDAVContactBatch(t, transportE2EDaptinOptions{databaseType: "mysql", connectionString: dsn})
	})
}

func testCardDAVContactBatch(t *testing.T, options transportE2EDaptinOptions) {
	t.Helper()
	options.schema = davE2EAccessSchema
	start, _ := transportE2EClusterStarter(t, options)
	fixture := start()
	admin := fixture.SignupAdmin(t)
	ftpE2ESetConfig(t, fixture.Client, fixture.URL, admin, "caldav.enable", "true")
	fixture.Process.stopProcess()
	fixture = start()
	owner := accessGroupsE2ESignupSigninUser(t, fixture.Client, fixture.URL, admin, "contact-batch-owner")
	other := accessGroupsE2ESignupSigninUser(t, fixture.Client, fixture.URL, admin, "contact-batch-other")
	ownerRef := accessGroupsE2EFindResourceID(t, fixture.Client, fixture.URL, admin, "user_account", "email", "contact-batch-owner@test.local")
	bookPath := "/carddav/" + ownerRef + "/addressbooks/batch/"
	davE2EExpect(t, davE2ERequest(fixture.Client, "MKCOL", fixture.URL+bookPath, owner, "", "", nil), http.StatusCreated)
	observer := &http.Client{Timeout: 20 * time.Second}
	get := func(name string) davE2EResponse {
		t.Helper()
		return davE2EExpect(t, davE2ERequest(observer, http.MethodGet, fixture.URL+bookPath+name, owner, "", "", nil), http.StatusOK)
	}
	put := func(name, card, etag string) davE2EResponse {
		t.Helper()
		headers := http.Header{}
		if etag != "" {
			headers.Set("If-Match", etag)
		}
		return davE2EExpect(t, davE2ERequest(fixture.Client, http.MethodPut, fixture.URL+bookPath+name, owner, "text/vcard", card, headers), http.StatusCreated)
	}
	operation := uuid.NewString()
	lookupPath := bookPath + "?action=contact-batch-lookup&operation-id=" + operation
	postPath := bookPath + "?action=contact-batch&operation-id=" + operation
	type update struct {
		Name  string `json:"name"`
		ETag  string `json:"etag"`
		VCard string `json:"vcard"`
	}
	updates := make([]update, 0, 3)
	for i, name := range []string{"one.vcf", "two.vcf", "three.vcf"} {
		card := strings.Replace(davE2ECardA, "UID:dav-condition-test", "UID:"+name, 1)
		card = strings.Replace(card, "END:VCARD", "CATEGORIES:Field Visits\r\nEND:VCARD", 1)
		saved := put(name, card, "")
		if i > 0 {
			card = strings.Replace(card, "END:VCARD", "NOTE:Keep the independent edit\r\nEND:VCARD", 1)
			put(name, card, saved.header.Get("ETag"))
		}
		updates = append(updates, update{name, saved.header.Get("ETag"), strings.ReplaceAll(card, "Field Visits", "Site Visits")})
	}
	payload := func() string {
		t.Helper()
		body, err := json.Marshal(map[string][]update{"updates": updates})
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	lookup := func(token string, status int) davE2EResponse {
		t.Helper()
		return davE2EExpect(t, davE2ERequest(observer, http.MethodGet, fixture.URL+lookupPath, token, "", "", nil), status)
	}
	property := davE2EExpect(t, davE2ERequest(observer, "PROPFIND", fixture.URL+bookPath, owner, "application/xml",
		`<D:propfind xmlns:D="DAV:"><D:prop><D:sync-token/></D:prop></D:propfind>`, nil), http.StatusMultiStatus)
	syncToken := regexp.MustCompile(`<sync-token[^>]*>([^<]+)</sync-token>`).FindStringSubmatch(property.body)
	if len(syncToken) != 2 {
		t.Fatal("address book has no sync token")
	}
	syncReport := func() string {
		t.Helper()
		report := fmt.Sprintf(`<D:sync-collection xmlns:D="DAV:"><D:sync-token>%s</D:sync-token><D:sync-level>1</D:sync-level><D:prop><D:getetag/></D:prop></D:sync-collection>`, syncToken[1])
		return davE2EExpect(t, davE2ERequest(observer, "REPORT", fixture.URL+bookPath, owner, "application/xml", report, nil), http.StatusMultiStatus).body
	}
	lookup(owner, http.StatusNotFound)
	outsideBook := strings.Replace(payload(), "one.vcf", "../other-book/one.vcf", 1)
	davE2EExpect(t, davE2ERequest(fixture.Client, http.MethodPost, fixture.URL+postPath, owner, "application/json", outsideBook, nil), http.StatusBadRequest)
	conflict := davE2EExpect(t, davE2ERequest(fixture.Client, http.MethodPost, fixture.URL+postPath, owner, "application/json", payload(), nil), http.StatusPreconditionFailed)
	var failed struct{ Conflicts []string }
	if err := json.Unmarshal([]byte(conflict.body), &failed); err != nil || !reflect.DeepEqual(failed.Conflicts, []string{"two.vcf", "three.vcf"}) {
		t.Fatalf("expected both stale contacts in the response, got %s", conflict.body)
	}
	lookup(owner, http.StatusNotFound)
	report := syncReport()
	for i := range updates {
		current := get(updates[i].Name)
		if !strings.Contains(current.body, "CATEGORIES:Field Visits") || strings.Contains(report, updates[i].Name) {
			t.Fatal("failed batch changed a contact or its sync history")
		}
		updates[i].ETag = current.header.Get("ETag")
	}

	contactID := accessGroupsE2EFindResourceID(t, fixture.Client, fixture.URL, admin, "contact", "rpath", bookPath+"two.vcf")
	contactPermission := func(grant int64) {
		t.Helper()
		accessGroupsE2EAssertStatus(t, fixture.Client, http.MethodPatch, fixture.URL+"/api/contact/"+contactID, admin,
			accessGroupsE2ERecordPayload("contact", contactID, map[string]interface{}{"permission": grant}), http.StatusOK)
	}
	contactPermission(0)
	davE2EExpect(t, davE2ERequest(fixture.Client, http.MethodPost, fixture.URL+postPath, owner, "application/json", payload(), nil), http.StatusForbidden)
	lookup(owner, http.StatusNotFound)
	if !strings.Contains(get("one.vcf").body, "CATEGORIES:Field Visits") {
		t.Fatal("denied batch changed an authorized contact")
	}
	// The fixture gives each contact owner the standard UserCRUD permissions.
	contactPermission(int64(auth.UserCRUD))

	if options.databaseType == "postgres" {
		t.Run("receipt commit failure", func(t *testing.T) {
			db, err := sqlx.Open(options.databaseType, options.connectionString)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			installBookingCommitProbe(t, db, "calendar_split", true)
			davE2EExpect(t, davE2ERequest(fixture.Client, http.MethodPost, fixture.URL+postPath, owner, "application/json", payload(), nil), http.StatusInternalServerError)
			lookup(owner, http.StatusNotFound)
			report := syncReport()
			for _, item := range updates {
				if current := get(item.Name); current.header.Get("ETag") != item.ETag || strings.Contains(report, item.Name) {
					t.Fatal("failed receipt commit left contact or sync changes")
				}
			}
		})
	}

	upstream := make(chan davE2EResponse, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		upstream <- davE2ERequest(fixture.Client, http.MethodPost, fixture.URL+postPath, owner, "application/json", string(body), nil)
		connection, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = connection.Close()
		}
	}))
	defer proxy.Close()
	lost := davE2ERequest(proxy.Client(), http.MethodPost, proxy.URL, owner, "application/json", payload(), nil)
	if !errors.Is(lost.err, io.EOF) {
		t.Fatalf("expected a lost batch response: status=%d error=%v", lost.status, lost.err)
	}
	committed := davE2EExpect(t, <-upstream, http.StatusOK)
	lookup(other, http.StatusNotFound)
	receipt := lookup(owner, http.StatusOK)
	if receipt.body != committed.body || receipt.header.Get("Cache-Control") != "private, no-store" {
		t.Fatal("lookup did not return the private committed batch receipt")
	}
	var result struct {
		OperationID string   `json:"operation_id"`
		Updates     []update `json:"updates"`
	}
	if err := json.Unmarshal([]byte(receipt.body), &result); err != nil || result.OperationID != operation || len(result.Updates) != len(updates) {
		t.Fatalf("invalid batch receipt: %v", err)
	}
	report = syncReport()
	for i, item := range result.Updates {
		current := get(item.Name)
		if item.Name != updates[i].Name || item.ETag != current.header.Get("ETag") ||
			!strings.Contains(current.body, "CATEGORIES:Site Visits") || !strings.Contains(report, item.Name) {
			t.Fatal("batch receipt and sync history do not match the committed contact")
		}
		if i > 0 && !strings.Contains(current.body, "NOTE:Keep the independent edit") {
			t.Fatal("batch lost the independent edit")
		}
		updates[i].ETag = item.ETag
	}
	updates[0].VCard = strings.ReplaceAll(updates[0].VCard, "Site Visits", "Other")
	davE2EExpect(t, davE2ERequest(fixture.Client, http.MethodPost, fixture.URL+postPath, owner, "application/json", payload(), nil), http.StatusConflict)
	if get("one.vcf").header.Get("ETag") != result.Updates[0].ETag {
		t.Fatal("duplicate operation changed a contact")
	}
	fixture.Process.stopProcess()
	fixture = start()
	if lookup(owner, http.StatusOK).body != receipt.body {
		t.Fatal("receipt changed after restart")
	}
	contactPermission(0)
	lookup(owner, http.StatusNotFound)
}
