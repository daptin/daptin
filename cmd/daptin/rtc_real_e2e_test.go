package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/rtc"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"
)

func TestRTCAdmissionSignalingAndRevocationRealE2E(t *testing.T) {
	f := startDaptinE2E(t, transportE2EDaptinOptions{})
	admin := f.SignupAdmin(t)
	member := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "rtc-member")
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.config", `{"udp_address":"127.0.0.1:0","session_seconds":60,"setup_seconds":20,"max_bytes":1048576}`)
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.enabled", "true")
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "graphql.enable", "true")
	transportE2EPostJSON(t, f.Client, f.URL+"/action/world/restart_daptin", admin, map[string]interface{}{"attributes": map[string]interface{}{}})
	waitForAdminRestart(t, f.Client, f.URL)
	room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "rtc_room", map[string]interface{}{"name": "RTC E2E", "enable": true})
	join := func(token, key string) string {
		t.Helper()
		result := accessGroupsE2ERequestJSON(t, f.Client, http.MethodPost, f.URL+"/action/rtc_room/join", token,
			map[string]interface{}{"attributes": map[string]interface{}{"rtc_room_id": room, "request_id": key}}, http.StatusOK)
		ref, ok := accessGroupsE2EFindString(result, "reference_id")
		if !ok {
			t.Fatalf("join result=%+v", result)
		}
		return ref
	}
	session := join(admin, "same-attempt")
	if again := join(admin, "same-attempt"); again != session {
		t.Fatalf("duplicate session=%s, want %s", again, session)
	}
	for _, method := range []string{http.MethodPost, http.MethodPatch} {
		endpoint := f.URL + "/api/rtc_session"
		if method == http.MethodPatch {
			endpoint += "/" + session
		}
		accessGroupsE2EAssertStatus(t, f.Client, method, endpoint, admin, accessGroupsE2ERecordPayload("rtc_session", session, map[string]interface{}{"state": "connected"}), http.StatusForbidden)
	}
	dial := func(token, origin string, want int) *websocket.Conn {
		t.Helper()
		headers := http.Header{}
		if token != "" {
			headers.Set("Authorization", "Bearer "+token)
		}
		if origin != "" {
			headers.Set("Origin", origin)
		}
		ws, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(f.URL, "http")+"/rtc/sessions/"+session+"/signal", headers)
		if response == nil || response.StatusCode != want {
			if ws != nil {
				_ = ws.Close()
			}
			t.Fatalf("RTC upgrade status=%v err=%v want=%d", response, err, want)
		}
		if want != http.StatusSwitchingProtocols {
			_ = response.Body.Close()
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ws.Close() })
		return ws
	}
	dial("", "", http.StatusUnauthorized)
	dial(admin, "https://unrelated.example", http.StatusForbidden)
	dial(member, "", http.StatusForbidden)
	ws := dial(admin, "", http.StatusSwitchingProtocols)
	var ready rtc.Message
	_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	if err := ws.ReadJSON(&ready); err != nil || ready.Type != "ready" {
		t.Fatalf("ready=%+v err=%v", ready, err)
	}
	dial(admin, "", http.StatusConflict)
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	var writes sync.Mutex
	var revision atomic.Int32
	revision.Store(1)
	write := func(message rtc.Message) error { writes.Lock(); defer writes.Unlock(); return ws.WriteJSON(message) }
	pc.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		if candidate == nil {
			return
		}
		value := candidate.ToJSON()
		_ = write(rtc.Message{Version: 1, Type: "ice", Revision: int(revision.Load()), Candidate: &value})
	})
	echo := make(chan string, 1)
	channel, err := pc.CreateDataChannel("echo", nil)
	if err != nil {
		t.Fatal(err)
	}
	channel.OnOpen(func() { _ = channel.SendText("native Daptin") })
	channel.OnMessage(func(message webrtc.DataChannelMessage) {
		select {
		case echo <- string(message.Data):
		default:
		}
	})
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	if err = write(rtc.Message{Version: 1, Type: "offer", Revision: 1, ID: "offer-1", SDP: offer.SDP}); err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	failures := make(chan error, 1)
	answers := make(chan int, 4)
	go func() {
		defer close(closed)
		pending := []webrtc.ICECandidateInit{}
		answered := false
		for {
			var message rtc.Message
			if err := ws.ReadJSON(&message); err != nil {
				return
			}
			switch message.Type {
			case "answer":
				if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: message.SDP}); err != nil {
					failures <- err
					return
				}
				answered = true
				answers <- message.Revision
				for _, candidate := range pending {
					if err := pc.AddICECandidate(candidate); err != nil {
						failures <- err
						return
					}
				}
				pending = nil
			case "ice":
				if message.Candidate != nil {
					if !answered {
						pending = append(pending, *message.Candidate)
					} else if err := pc.AddICECandidate(*message.Candidate); err != nil {
						failures <- err
						return
					}
				}
			}
		}
	}()
	select {
	case value := <-echo:
		if value != "native Daptin" {
			t.Fatalf("echo=%q", value)
		}
	case err := <-failures:
		t.Fatal(err)
	case <-time.After(10 * time.Second):
		t.Fatal("RTC echo timed out")
	}
	<-answers
	revision.Store(2)
	restartOffer, err := pc.CreateOffer(&webrtc.OfferOptions{ICERestart: true})
	if err != nil {
		t.Fatal(err)
	}
	if err = pc.SetLocalDescription(restartOffer); err != nil {
		t.Fatal(err)
	}
	if err = write(rtc.Message{Version: 1, Type: "offer", Revision: 2, SDP: restartOffer.SDP}); err != nil {
		t.Fatal(err)
	}
	select {
	case rev := <-answers:
		if rev != 2 {
			t.Fatalf("restart revision=%d", rev)
		}
	case err := <-failures:
		t.Fatal(err)
	case <-time.After(10 * time.Second):
		t.Fatal("ICE restart answer timed out")
	}
	if err = channel.SendText("after restart"); err != nil {
		t.Fatal(err)
	}
	select {
	case value := <-echo:
		if value != "after restart" {
			t.Fatalf("restart echo=%q", value)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ICE restart lost data channel")
	}
	// A normal resource update revokes the running peer. No special RTC ACL or
	// signaling-only close is needed to enforce the room's persisted state.
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/rtc_room/"+room, admin,
		accessGroupsE2ERecordPayload("rtc_room", room, map[string]interface{}{"enable": false}), http.StatusOK)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("revoked room retained a signaling connection")
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		row := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/rtc_session/"+session, admin, nil, http.StatusOK)
		state, _ := accessGroupsE2EFindString(row, "state")
		if state == "closed" {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("RTC session did not terminalize")
}

func TestRTCGraphQLAndScheduledControlsRealE2E(t *testing.T) {
	f := startDaptinE2E(t, transportE2EDaptinOptions{})
	admin := f.SignupAdmin(t)
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.config", `{"udp_address":"127.0.0.1:0"}`)
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.enabled", "true")
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "graphql.enable", "true")
	transportE2EPostJSON(t, f.Client, f.URL+"/action/world/restart_daptin", admin, map[string]interface{}{"attributes": map[string]interface{}{}})
	waitForAdminRestart(t, f.Client, f.URL)
	room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "rtc_room", map[string]interface{}{"name": "GraphQL RTC", "enable": true})
	query := `mutation { executeJoinOnRtcRoom(rtc_room_id:"` + room + `",request_id:"graphql-attempt") { ResponseType Payload } }`
	result := transportE2EPostJSON(t, f.Client, f.URL+"/graphql", admin, map[string]interface{}{"query": query})
	if errors, ok := result.(map[string]interface{})["errors"]; ok {
		t.Fatalf("GraphQL errors=%+v", errors)
	}
	ref, ok := accessGroupsE2EFindString(result, "reference_id")
	if !ok {
		t.Fatalf("GraphQL result=%+v", result)
	}
	roomRow := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/rtc_room/"+room, admin, nil, http.StatusOK)
	adminID, ok := accessGroupsE2EFindString(roomRow, "user_account_id")
	if !ok {
		t.Fatal("room owner missing")
	}
	// Persisted tasks invoke the same session close action under as_user_id.
	accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "task", map[string]interface{}{
		"name": "rtc-close-" + uuid.NewString(), "entity_name": "rtc_session", "action_name": "close", "schedule": "@every 1s", "active": true,
		"attributes": `{"rtc_session_id":"` + ref + `"}`, "as_user_id": adminID, "job_type": "action",
	})
	// Load the persisted task through the normal runtime restart. Closing a
	// durable session remains authorized even after its media owner has exited.
	transportE2EPostJSON(t, f.Client, f.URL+"/action/world/restart_daptin", admin, map[string]interface{}{"attributes": map[string]interface{}{}})
	waitForAdminRestart(t, f.Client, f.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		row := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/rtc_session/"+ref, admin, nil, http.StatusOK)
		state, _ := accessGroupsE2EFindString(row, "state")
		if state == "closed" {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("GraphQL session close not reconciled")
}

func TestRTCSwitchUserPreservesRoomAndMeteringAuthorityRealE2E(t *testing.T) {
	f := startDaptinE2E(t, transportE2EDaptinOptions{})
	admin := f.SignupAdmin(t)
	_ = accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "rtc-selected")
	selected := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", "rtc-selected@test.local")
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.config", `{"udp_address":"127.0.0.1:0"}`)
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.enabled", "true")
	rtcWaitConfiguration(t, f, admin)
	room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "rtc_room", map[string]interface{}{"name": "Switched account room", "enable": true, "permission": int64(auth.UserRead | auth.UserPeek | auth.UserExecute)})
	world := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "world", "table_name", "rtc_room")
	// Table use is explicitly granted, while the private room stays with admin.
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/world/"+world, admin, accessGroupsE2ERecordPayload("world", world, map[string]interface{}{"permission": int64(auth.GuestPeek | auth.GuestRead | auth.GuestExecute)}), http.StatusOK)
	definition, err := json.Marshal(map[string]interface{}{"Name": "rtc_as_selected", "OnType": "rtc_room", "InstanceOptional": true,
		"OutFields": []interface{}{
			map[string]interface{}{"Type": "__selected", "Method": "SWITCH_USER", "Attributes": map[string]interface{}{"user_reference_id": selected}},
			map[string]interface{}{"Type": "rtc_room.join", "Method": "EXECUTE", "Reference": "admission", "Attributes": map[string]interface{}{"subject": map[string]interface{}{"reference_id": room}, "request_id": "fixed-backend-attempt"}},
			map[string]interface{}{"Type": "rtc.receipt", "Method": "ACTIONRESPONSE", "Attributes": map[string]interface{}{"reference_id": "~admission.reference_id", "state": "~admission.state"}},
		}})
	if err != nil {
		t.Fatal(err)
	}
	accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "action", map[string]interface{}{"action_name": "rtc_as_selected", "label": "RTC switched account", "world_id": world, "instance_optional": true, "action_schema": string(definition)})
	endpoint := f.URL + "/action/rtc_room/rtc_as_selected"
	payload := map[string]interface{}{"attributes": map[string]interface{}{}}
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, endpoint, admin, payload, http.StatusForbidden)
	// Grant the selected account only the room rights it actually needs.
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/rtc_room/"+room, admin, accessGroupsE2ERecordPayload("rtc_room", room, map[string]interface{}{"user_account_id": selected}), http.StatusOK)
	// Room execution does not grant session-table creation, including inside
	// a trusted SWITCH_USER wrapper. Grant that independent authority explicitly.
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, endpoint, admin, payload, http.StatusForbidden)
	sessionWorld := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "world", "table_name", "rtc_session")
	group := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "usergroup", "name", "users")
	accessGroupsE2ESetGrantPermission(t, f.Client, f.URL, admin, "world", sessionWorld, group, auth.GroupCreate|auth.GroupExecute)
	result := accessGroupsE2ERequestJSON(t, f.Client, http.MethodPost, endpoint, admin, payload, http.StatusOK)
	session, ok := accessGroupsE2EFindString(result, "reference_id")
	if !ok {
		t.Fatalf("switched result=%+v", result)
	}
	foundReceipt := false
	for _, value := range result.([]interface{}) {
		response := value.(map[string]interface{})
		if response["ResponseType"] == "rtc.receipt" {
			foundReceipt = true
			attributes := response["Attributes"].(map[string]interface{})
			if attributes["reference_id"] != session || attributes["state"] != "pending" {
				t.Fatalf("ordered action receipt=%+v", attributes)
			}
		}
	}
	if !foundReceipt {
		t.Fatal("RTC result was not available to the next action outcome")
	}
	row := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/rtc_session/"+session, admin, nil, http.StatusOK)
	if owner, _ := accessGroupsE2EFindString(row, "user_account_id"); owner != selected {
		t.Fatalf("RTC owner=%s, want switched %s", owner, selected)
	}
	usages := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/api_usage", admin, nil, http.StatusOK).(map[string]interface{})["data"].([]interface{})
	found := false
	for _, entry := range usages {
		attributes := entry.(map[string]interface{})["attributes"].(map[string]interface{})
		if attributes["request_type"] == "rtc_session" {
			found = true
			if attributes["user_account_id"] != selected {
				t.Fatalf("RTC usage belongs to caller: %+v", attributes)
			}
		}
	}
	if !found {
		t.Fatal("RTC admission usage missing")
	}
}
