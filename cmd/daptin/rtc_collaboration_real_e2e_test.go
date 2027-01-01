package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
)

func TestRTCCollaborationRealE2E(t *testing.T) {
	requireRealE2E(t)
	module := os.Getenv("DAPTIN_E2E_PLAYWRIGHT_MODULE")
	if module == "" {
		t.Skip("set DAPTIN_E2E_PLAYWRIGHT_MODULE for browser collaboration")
	}
	schema, err := os.ReadFile("examples/webrtc/schema_review.yaml")
	if err != nil {
		t.Fatal(err)
	}
	f := startDaptinE2E(t, transportE2EDaptinOptions{schema: string(schema)})
	admin := f.SignupAdmin(t)
	create := func(table string, attrs map[string]interface{}) string {
		return accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, table, attrs)
	}
	create("cloud_store", map[string]interface{}{"name": "review-files", "store_type": "local", "store_provider": "local", "root_path": t.TempDir(), "store_parameters": "{}"})
	room := create("rtc_room", map[string]interface{}{"name": "File review", "enable": true})
	direct := create("rtc_room", map[string]interface{}{"name": "Direct handoff", "enable": true})
	app := rtcServeBrowserExamples(t, f, admin, direct)
	doc := create("document", map[string]interface{}{"document_name": "review", "document_path": "", "document_extension": "txt", "mime_type": "text/plain", "review_note": "Pending", "document_content": []interface{}{map[string]interface{}{"name": "seed.txt", "type": "text/plain", "file": "data:text/plain;base64,c2VlZA=="}}})
	action := accessGroupsE2EFindActionID(t, f.Client, f.URL, admin, "document", "set_review_note")
	fixed, _ := json.Marshal(map[string]string{"document_id": doc})
	command := create("rtc_chan", map[string]interface{}{"name": "Review note", "kind": "action", "enable": true, "ordered": true, "rtc_room_id": room, "action_id": action, "attributes": string(fixed)})
	files := create("rtc_chan", map[string]interface{}{"name": "Review attachment", "kind": "file", "enable": true, "ordered": true, "rtc_room_id": room, "document_id": doc})
	author, writers := rtcProvisionAccount(t, f, admin, "data", "review-author")
	reviewer, editors := rtcProvisionAccount(t, f, admin, "data", "review-editor")
	reader, readers := rtcProvisionAccount(t, f, admin, "data", "review-reader")
	peers := accessGroupsE2ECreateUsergroup(t, f.Client, f.URL, admin, "Direct handoff")
	// Refer permits selecting the group, never joining it.
	accessGroupsE2EAssertStatus(t, f.Client, "PATCH", f.URL+"/api/usergroup/"+peers, admin, accessGroupsE2ERecordPayload("usergroup", peers, map[string]interface{}{"permission": int64(auth.UserCRUD | auth.GuestRefer)}), 200)
	for _, account := range []rtcTestAccount{author, reviewer} {
		accessGroupsE2EAssertStatus(t, f.Client, "POST", f.URL+"/api/user_account/"+account.Reference+"/relationships/usergroup_id", admin, map[string]interface{}{"data": []map[string]string{{"type": "usergroup", "id": peers}}}, 204)
	}
	mediaHarness(t, f, admin, "provision", "peer", peers, "--room", direct, "--apply")
	mediaHarness(t, f, admin, "provision", "data", writers, "--room", room, "--channel", files, "--channel", command, "--apply")
	mediaHarness(t, f, admin, "provision", "data", editors, "--room", room, "--channel", command, "--apply")
	world := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "world", "table_name", "document")
	for _, group := range []string{writers, editors, readers} {
		rights := auth.GroupRead | auth.GroupPeek
		if group != readers {
			rights |= auth.GroupUpdate | auth.GroupExecute | auth.GroupRefer
		}
		accessGroupsE2ESetGrantPermission(t, f.Client, f.URL, admin, "world", world, group, rights)
		accessGroupsE2ESetGrantPermission(t, f.Client, f.URL, admin, "document", doc, group, rights)
	}
	accessGroupsE2ESetGrantPermission(t, f.Client, f.URL, admin, "action", action, editors, auth.GroupExecute)
	// A document collaborator can see the note and know the room ID without admission.
	if rtcQualificationRow(t, f, reader.Token, "document", doc)["review_note"] != "Pending" {
		t.Fatal("missing initial note")
	}
	denial := accessGroupsE2ERequestJSON(t, f.Client, "POST", f.URL+"/action/rtc_room/join", reader.Token, map[string]interface{}{"attributes": map[string]interface{}{"rtc_room_id": room, "request_id": "note-only"}}, http.StatusBadRequest)
	if !strings.Contains(fmt.Sprint(denial), "(403) ObjectAccessPermissionChecker") {
		t.Fatal("expected denial loading private room")
	}
	users := map[string]map[string]string{}
	for name, user := range map[string]rtcTestAccount{"author": author, "reviewer": reviewer} {
		users[name] = map[string]string{"email": user.Email, "password": user.Password}
	}
	output := rtcRunBrowserRecipe(t, map[string]interface{}{"playwrightModule": module, "baseURL": f.URL, "appURL": app, "users": users,
		"document": doc, "room": room, "direct": direct, "group": peers, "files": files, "command": command})
	var report struct {
		Transfer, Digest string
		Size             int
	}
	if err := json.Unmarshal(output, &report); err != nil {
		t.Fatal(err)
	}
	if rtcQualificationRow(t, f, reader.Token, "document", doc)["review_note"] != "Reviewed" {
		t.Fatal("missing shared note")
	}
	file := rtcQualificationRow(t, f, author.Token, "rtc_file", report.Transfer)
	if file["sha256"] != report.Digest || file["state"] != "completed" || file["received_bytes"] != float64(report.Size) || file["user_account_id"] != author.Reference {
		t.Fatal("incorrect durable file receipt")
	}
	accessGroupsE2EAssertStatus(t, f.Client, "GET", f.URL+"/api/rtc_file/"+report.Transfer, reviewer.Token, nil, 403)
	accessGroupsE2EAssertListCount(t, f.Client, f.URL, admin, "rtc_file", 1)
	accessGroupsE2EAssertListCount(t, f.Client, f.URL, admin, "rtc_session", 5)
	// Three server channels and two signaling-only sessions. Direct bytes never create a file resource.
	deadline := time.Now().Add(10 * time.Second)
	for {
		counts := map[string]int{author.Reference: 2, reviewer.Reference: 1}
		signals := map[string]int{author.Reference: 1, reviewer.Reference: 1}
		transfers := 0
		usage := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/api_usage?page[size]=200", admin, nil, 200))
		for _, v := range usage {
			attrs := v.(map[string]interface{})["attributes"].(map[string]interface{})
			if attrs["state"] != "completed" {
				continue
			}
			owner, _ := attrs["user_account_id"].(string)
			raw, _ := json.Marshal(attrs["measures"])
			if value, ok := attrs["measures"].(string); ok {
				raw = []byte(value)
			}
			var measures map[string]float64
			if err := json.Unmarshal(raw, &measures); err != nil {
				t.Fatal(err)
			}
			switch attrs["request_type"] {
			case "rtc_file":
				if owner != author.Reference || measures["rtc_file_bytes"] != float64(report.Size) {
					t.Fatal("unexpected file usage")
				}
				transfers++
			case "rtc_session":
				if _, ok := measures["rtc_signal_bytes"]; ok {
					if _, ok := measures["rtc_bytes"]; ok || measures["rtc_signal_bytes"] <= 0 {
						t.Fatal("wrong direct metrics")
					}
					signals[owner]--
				} else {
					counts[owner]--
				}
			}
		}
		if transfers == 1 && len(counts) == 2 && len(signals) == 2 && counts[author.Reference] == 0 && counts[reviewer.Reference] == 0 && signals[author.Reference] == 0 && signals[reviewer.Reference] == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("missing or duplicate settlements: %v %v %d", counts, signals, transfers)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("collaboration %s", output)
}
