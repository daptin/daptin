package main

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
	"github.com/gorilla/websocket"
)

func TestYjsWorldPermissionsRealE2E(t *testing.T) {
	f := startDaptinE2E(t, transportE2EDaptinOptions{schema: `
Tables:
  - TableName: yjs_acl_note
    Columns:
      - Name: content
        DataType: text
        ColumnType: file.txt
        IsNullable: true
`})
	admin := f.SignupAdmin(t)
	owner := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "yjs-owner")
	ownerID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", "yjs-owner@test.local")
	worldID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "world", "table_name", "yjs_acl_note")
	noteID := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "yjs_acl_note", map[string]interface{}{})
	patch := func(entity, id string, attrs map[string]interface{}) {
		t.Helper()
		accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/"+entity+"/"+id, admin,
			accessGroupsE2ERecordPayload(entity, id, attrs), http.StatusOK)
	}
	patch("yjs_acl_note", noteID, map[string]interface{}{
		"user_account_id": ownerID, "permission": int64(auth.UserCRUD), "usergroup": []interface{}{},
	})
	setTablePermission := func(grant auth.AuthPermission) {
		t.Helper()
		patch("world", worldID, map[string]interface{}{"permission": int64(grant), "usergroup": []interface{}{}})
	}
	paths := []string{
		"/live/yjs_acl_note/" + noteID + "/content/yjs",
		"/yjs/yjs_acl_note." + noteID + ".content",
	}
	dial := func(path, token string, want int) *websocket.Conn {
		t.Helper()
		header := http.Header{"Authorization": {"Bearer " + token}}
		conn, response, err := yjsDialer.Dial("ws"+strings.TrimPrefix(f.URL, "http")+path, header)
		if response == nil || response.StatusCode != want {
			if conn != nil {
				_ = conn.Close()
			}
			t.Fatalf("%s: response=%v err=%v, want status %d", path, response, err, want)
		}
		if want == http.StatusSwitchingProtocols {
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
		} else {
			_ = response.Body.Close()
		}
		return conn
	}
	read := func(conn *websocket.Conn, want []byte) {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, got, err := conn.ReadMessage()
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("frame=%x err=%v, want %x", got, err, want)
		}
	}
	write := func(conn *websocket.Conn, frame []byte) {
		t.Helper()
		if err := conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
			t.Fatal(err)
		}
	}
	syncRequest := []byte{0, 0, 1, 0}
	update := buildYjsUpdate([]byte{0, 0})
	// A durable update is replayed across both URL forms.
	setTablePermission(auth.GuestPeek | auth.GuestUpdate)
	observer := dial(paths[0], admin, http.StatusSwitchingProtocols)
	read(observer, syncRequest)
	writer := dial(paths[1], owner, http.StatusSwitchingProtocols)
	read(writer, syncRequest)
	write(writer, update)
	read(observer, update)
	_ = writer.Close()

	setTablePermission(auth.None)
	for _, path := range paths {
		dial(path, owner, http.StatusNotFound)
		// Administrator access survives a table lockdown.
		conn := dial(path, admin, http.StatusSwitchingProtocols)
		read(conn, update)
		read(conn, syncRequest)
		_ = conn.Close()
	}

	setTablePermission(auth.GuestPeek | auth.GuestRead)
	for _, path := range paths {
		reader := dial(path, owner, http.StatusSwitchingProtocols)
		read(reader, update)
		write(reader, buildYjsUpdate([]byte{1, 0}))
		// Presence follows the edit on the same connection. Observing it
		// proves the reader stayed connected and the edit was not relayed.
		presence := buildYjsAwareness(123)
		write(reader, presence)
		read(observer, presence)
		_ = reader.Close()
		// Reopening must replay only the original durable update. An admin
		// then receives the sync request, rather than a denied edit.
		conn := dial(path, admin, http.StatusSwitchingProtocols)
		read(conn, update)
		read(conn, syncRequest)
		_ = conn.Close()
	}
	// Revoking table access after a successful connection denies reconnects.
	setTablePermission(auth.None)
	for _, path := range paths {
		dial(path, owner, http.StatusNotFound)
	}
	setTablePermission(auth.GuestPeek | auth.GuestUpdate)
	patch("yjs_acl_note", noteID, map[string]interface{}{"permission": int64(auth.None)})
	for _, path := range paths {
		dial(path, owner, http.StatusNotFound)
	}
}
