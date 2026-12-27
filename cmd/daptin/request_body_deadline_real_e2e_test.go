package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func TestRequestBodyDeadlineRealE2E(t *testing.T) {
	requireRealE2E(t)
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			if backend == "postgres" && os.Getenv("DAPTIN_E2E_MAIL_POSTGRES_BIN") == "" {
				t.Skip("set DAPTIN_E2E_MAIL_POSTGRES_BIN for the disposable PostgreSQL fixture")
			}
			if backend == "sqlite" {
				t.Setenv("DAPTIN_E2E_MAIL_POSTGRES_BIN", "")
			}
			// A single available connection makes transaction retention observable
			// on PostgreSQL as well as SQLite, without a connection flood.
			t.Setenv("DAPTIN_MAX_OPEN_CONNECTIONS", "1")
			options := mailProtocolDatabase(t)
			options.schema = `
EnableGraphQL: true
Tables:
  - TableName: body_probe
    Permission: 2097024
    DefaultPermission: 16256
    AccessGroups:
      - Name: users
        Permission: 2080768
    Columns:
      - Name: title
        DataType: varchar(100)
        ColumnType: label
      - Name: attachment
        DataType: text
        ColumnType: file
        IsNullable: true
        IsForeignKey: true
        ForeignKeyData:
          DataSource: cloud_store
          Namespace: localstore
          KeyName: body-probe
`
			f := startDaptinE2E(t, options)
			admin := accessGroupsE2ESignupSigninAdmin(t, f.Client, f.URL)
			owner := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "body-owner")
			outsider := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "body-outsider")
			row := accessGroupsE2ECreateRecord(t, f.Client, f.URL, owner, "body_probe", map[string]interface{}{
				"title": "probe", "attachment": []map[string]interface{}{{"name": "pending.txt", "path": "", "type": "text/plain", "status": "pending", "upload_id": "pending-probe"}},
			})
			ftpE2ESetConfig(t, f.Client, f.URL, admin, "http.buffered_request_timeout_seconds", "1")
			ftpE2ESetConfig(t, f.Client, f.URL, admin, "http.max_buffered_request_bytes", "1024")
			ftpE2ESetConfig(t, f.Client, f.URL, admin, "graphql.max_request_bytes", "1024")
			f.Process.stopProcess()
			f = startDaptinE2E(t, options)
			parsed, err := url.Parse(f.URL)
			if err != nil {
				t.Fatal(err)
			}
			probe := func(t *testing.T) {
				t.Helper()
				req, _ := http.NewRequest("GET", f.URL+"/api/world", nil)
				req.Header.Set("Authorization", "Bearer "+admin)
				response, err := (&http.Client{Timeout: 700 * time.Millisecond}).Do(req)
				if err != nil {
					t.Fatalf("database unavailable while body incomplete: %v", err)
				}
				io.Copy(io.Discard, response.Body)
				response.Body.Close()
				if response.StatusCode != 200 {
					t.Fatalf("database probe status=%d", response.StatusCode)
				}
			}
			open := func(t *testing.T, method, path, token, kind string, length int, partial string) (net.Conn, *bufio.Reader) {
				t.Helper()
				conn, err := net.DialTimeout("tcp", parsed.Host, time.Second)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { conn.Close() })
				conn.SetDeadline(time.Now().Add(5 * time.Second))
				authorization := ""
				if token != "" {
					authorization = "Authorization: Bearer " + token + "\r\n"
				}
				if _, err := fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: %s\r\n%sContent-Type: %s\r\nContent-Length: %d\r\n\r\n%s", method, path, parsed.Host, authorization, kind, length, partial); err != nil {
					t.Fatal(err)
				}
				return conn, bufio.NewReader(conn)
			}
			readStatus := func(t *testing.T, reader *bufio.Reader, want int) {
				t.Helper()
				response, err := http.ReadResponse(reader, nil)
				if err != nil {
					t.Fatal(err)
				}
				io.Copy(io.Discard, response.Body)
				response.Body.Close()
				if response.StatusCode != want {
					t.Fatalf("status=%d want=%d", response.StatusCode, want)
				}
			}
			asset := "/asset/body_probe/" + row + "/attachment/upload"
			for _, tc := range []struct{ path, token, kind, partial string }{
				{"/oauth/token", "", "application/x-www-form-urlencoded", "client_id=probe&"},
				{"/oauth/revoke", "", "application/x-www-form-urlencoded", "client_id=probe&"},
				{"/oauth/introspect", "", "application/x-www-form-urlencoded", "client_id=probe&"},
				{"/auth/signin", "", "application/x-www-form-urlencoded", "email=probe&"},
				{"/aggregate/body_probe", owner, "application/json", "{"},
				{"/_config/backend/slow_body_probe", admin, "text/plain", "x"},
				{asset + "?operation=complete", owner, "application/x-www-form-urlencoded", "upload_id="},
				{asset + "?operation=complete&upload_id=pending-probe", owner, "application/json", "{"},
				{"/action/user_account/signin", "", "application/json", "{"},
				{"/api/body_probe", owner, "application/vnd.api+json", "{"},
				{"/integration/missing/missing", "", "application/json", "{"},
				{"/graphql", "", "application/json", "{"},
			} {
				t.Run(tc.path, func(t *testing.T) {
					conn, reader := open(t, "POST", tc.path, tc.token, tc.kind, 128, tc.partial)
					time.Sleep(150 * time.Millisecond)
					probe(t)
					readStatus(t, reader, 408)
					conn.Close()
					probe(t)
				})
			}
			// An interrupted body must not leave configuration or attachment writes.
			requestAssetE2E(t, f.Client, "GET", f.URL+"/_config/backend/slow_body_probe", admin, nil, "", 404)
			state := accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/body_probe/"+row, admin, nil, 200)
			if status, ok := accessGroupsE2EFindString(state, "status"); !ok || status != "pending" {
				t.Fatalf("incomplete request changed pending upload: %#v", state)
			}
			for _, method := range []string{"POST", "PUT", "PATCH"} {
				conn, reader := open(t, method, "/_config/backend/slow_body_probe", admin, "text/plain", 2048, "")
				readStatus(t, reader, 413)
				conn.Close()
			}
			// Complete requests still enforce independent operation permissions.
			requestAssetE2E(t, f.Client, "PATCH", f.URL+"/_config/backend/slow_body_probe", owner, strings.NewReader("denied"), "text/plain", 403)
			requestAssetE2E(t, f.Client, "POST", f.URL+asset+"?operation=complete&upload_id=pending-probe", outsider, strings.NewReader("{}"), "application/json", 403)
			requestAssetE2E(t, f.Client, "POST", f.URL+asset+"?operation=complete&upload_id=pending-probe", owner, strings.NewReader("{"), "application/json", 400)
			requestAssetE2E(t, f.Client, "POST", f.URL+"/oauth/token", "", strings.NewReader("client_id=bad%zz"), "application/x-www-form-urlencoded", 400)
			accessGroupsE2ERequestJSON(t, f.Client, "POST", f.URL+"/aggregate/body_probe", owner, map[string]interface{}{"column": []string{"count(*) as count"}}, 200)
			// Revocation while the body is incomplete must be seen before completion.
			body := "upload_id=pending-probe"
			conn, reader := open(t, "POST", asset+"?operation=complete", owner, "application/x-www-form-urlencoded", len(body), body[:5])
			time.Sleep(100 * time.Millisecond)
			accessGroupsE2ERequestJSON(t, f.Client, "PATCH", f.URL+"/api/body_probe/"+row, admin,
				accessGroupsE2ERecordPayload("body_probe", row, map[string]interface{}{"permission": 256}), 200)
			io.WriteString(conn, body[5:])
			readStatus(t, reader, 403)
			conn.Close()
			probe(t)
			// Exercise successful authorization-code, refresh, introspection and
			// revocation flows against the same server and bounded form reader.
			// That existing scenario expects its account's email to be test@gmail.com.
			adminID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", "admin@test.local")
			accessGroupsE2ERequestJSON(t, f.Client, "PATCH", f.URL+"/api/user_account/"+adminID, admin,
				accessGroupsE2ERecordPayload("user_account", adminID, map[string]interface{}{"email": "test@gmail.com"}), 200)
			signin := accessGroupsE2ERequestJSON(t, f.Client, "POST", f.URL+"/action/user_account/signin", "",
				map[string]interface{}{"attributes": map[string]interface{}{"email": "test@gmail.com", "password": "testpass123"}}, 200)
			oauthUser, ok := accessGroupsE2EFindString(signin, "value")
			if !ok || oauthUser == "" {
				t.Fatal("OAuth scenario account did not sign in")
			}
			if err := runOAuthProviderE2ETests(t, f.URL, oauthUser); err != nil {
				t.Fatal(err)
			}
		})
	}
}
