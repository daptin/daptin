package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/daptin/daptin/server/rtc"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"
)

func rtcQualificationRow(t *testing.T, f *daptinE2EFixture, token, table, ref string) map[string]interface{} {
	t.Helper()
	return accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/"+table+"/"+ref, token, nil, 200).(map[string]interface{})["data"].(map[string]interface{})["attributes"].(map[string]interface{})
}

func rtcQualificationSettled(t *testing.T, f *daptinE2EFixture, token, room, session, requestID, usageState string) map[string]interface{} {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var row map[string]interface{}
	for {
		row = rtcQualificationRow(t, f, token, "rtc_session", session)
		if row["state"] == "closed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("session did not settle: %+v", row)
		}
		time.Sleep(100 * time.Millisecond)
	}
	key := sha256.Sum256([]byte(row["user_account_id"].(string) + "/" + room + "/join/" + requestID))
	requestKey := "rtc/" + hex.EncodeToString(key[:])
	entries := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/api_usage?page[size]=200", token, nil, 200))
	count := 0
	for _, entry := range entries {
		usage := entry.(map[string]interface{})["attributes"].(map[string]interface{})
		if usage["request_id"] != requestKey {
			continue
		}
		count++
		if usage["state"] != usageState || usage["user_account_id"] != row["user_account_id"] {
			t.Fatalf("usage terminalization/owner: %+v", usage)
		}
		if usageState == "completed" {
			measures := usage["measures"].(map[string]interface{})
			if measures["rtc_bytes"] != row["used_bytes"] {
				t.Fatalf("usage differs from session checkpoint: %v %v", measures, row)
			}
		}
	}
	if count != 1 {
		t.Fatalf("got %d usage records for admitted session", count)
	}
	return row
}

func TestRTCTransportQualificationRealE2E(t *testing.T) {
	f := startDaptinE2E(t, transportE2EDaptinOptions{})
	admin := f.SignupAdmin(t)
	rtcApplyConfig(t, f, admin, map[string]interface{}{"udp_address": "127.0.0.1:0", "session_seconds": 30, "setup_seconds": 5, "max_bytes": 65536})
	room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "rtc_room", map[string]interface{}{"name": "transport qualification", "enable": true})
	inline := "v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\n" + strings.Repeat("a=candidate:1 1 udp 2130706431 127.0.0.1 50000 typ host\r\n", 257)
	offer, _ := json.Marshal(rtc.Message{Version: 1, Type: "offer", Revision: 1, SDP: inline})
	for _, test := range []struct {
		name string
		kind int
		body string
	}{
		{"binary", websocket.BinaryMessage, `{"version":1,"type":"close"}`},
		{"identity", websocket.TextMessage, `{"version":1,"type":"close","user_reference_id":"forged"}`},
		{"server_state", websocket.TextMessage, `{"version":1,"type":"close","state":"connected"}`},
		{"premature_ack", websocket.TextMessage, `{"version":1,"type":"answer_applied","revision":1}`},
		{"invalid_ack", websocket.TextMessage, `{"version":1,"type":"answer_applied","revision":1,"sdp":"x"}`},
		{"unexpected_answer", websocket.TextMessage, `{"version":1,"type":"answer","revision":1,"sdp":"x"}`},
		{"stale_revision", websocket.TextMessage, `{"version":1,"type":"offer","revision":2,"sdp":"x"}`},
		{"inline_candidates", websocket.TextMessage, string(offer)},
		{"oversized_message", websocket.TextMessage, strings.Repeat("x", 72<<10)},
		{"idle_setup", websocket.TextMessage, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			key := uuid.NewString()
			session := rtcE2EAction(t, f, admin, "rtc_room", "join", room, map[string]interface{}{"request_id": key})
			ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(f.URL, "http")+"/rtc/sessions/"+session+"/signal", http.Header{"Authorization": {"Bearer " + admin}})
			if err != nil {
				t.Fatal(err)
			}
			defer ws.Close()
			_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
			var message rtc.Message
			if err = ws.ReadJSON(&message); err != nil || message.Type != "ready" {
				t.Fatalf("ready: %+v %v", message, err)
			}
			if test.body != "" {
				_ = ws.WriteMessage(test.kind, []byte(test.body))
			}
			for {
				if err = ws.ReadJSON(&message); err != nil {
					break
				}
				if message.Type == "answer" {
					t.Fatal("denied signaling negotiated a peer")
				}
			}
			if netErr, ok := err.(interface{ Timeout() bool }); ok && netErr.Timeout() {
				t.Fatal("invalid/idle signaling retained a listener")
			}
			row := rtcQualificationSettled(t, f, admin, room, session, key, "cancelled")
			if row["used_bytes"] != float64(0) {
				t.Fatalf("invalid setup billed payload: %+v", row)
			}
			// Named close is idempotent after transport failure and cannot reopen it.
			mediaHarness(t, f, admin, "rtc", "rtc_session", "close", session)
			rtcQualificationSettled(t, f, admin, room, session, key, "cancelled")
		})
	}
	t.Run("inline_and_trickle_share_budget", func(t *testing.T) {
		key := uuid.NewString()
		session := rtcE2EAction(t, f, admin, "rtc_room", "join", room, map[string]interface{}{"request_id": key})
		ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(f.URL, "http")+"/rtc/sessions/"+session+"/signal", http.Header{"Authorization": {"Bearer " + admin}})
		if err != nil {
			t.Fatal(err)
		}
		defer ws.Close()
		_ = ws.SetReadDeadline(time.Now().Add(4 * time.Second))
		var message rtc.Message
		if err = ws.ReadJSON(&message); err != nil || message.Type != "ready" {
			t.Fatalf("ready: %+v %v", message, err)
		}
		pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
		if err != nil {
			t.Fatal(err)
		}
		defer pc.Close()
		if _, err = pc.CreateDataChannel("echo", nil); err != nil {
			t.Fatal(err)
		}
		offer, err := pc.CreateOffer(nil)
		if err != nil {
			t.Fatal(err)
		}
		offer.SDP += strings.Repeat("a=end-of-candidates\r\n", 256)
		if err = ws.WriteJSON(rtc.Message{Version: 1, Type: "offer", Revision: 1, SDP: offer.SDP}); err != nil {
			t.Fatal(err)
		}
		for message.Type != "answer" {
			if err = ws.ReadJSON(&message); err != nil {
				t.Fatal(err)
			}
		}
		if err = ws.WriteJSON(rtc.Message{Version: 1, Type: "end_of_candidates", Revision: 1}); err != nil {
			t.Fatal(err)
		}
		for ws.ReadJSON(&message) == nil {
		}
		row := rtcQualificationSettled(t, f, admin, room, session, key, "cancelled")
		if row["reason"] != "candidate_limit" {
			t.Fatalf("inline SDP escaped the dialog's trickle budget: %+v", row)
		}
	})
	// An admission that is never attached is reconciled without a signaling socket.
	key := "abandoned-" + uuid.NewString()
	pending := rtcE2EAction(t, f, admin, "rtc_room", "join", room, map[string]interface{}{"request_id": key})
	rtcQualificationSettled(t, f, admin, room, pending, key, "cancelled")
}

func TestRTCByteCeilingQualificationRealE2E(t *testing.T) {
	f := startDaptinE2E(t, transportE2EDaptinOptions{})
	admin := f.SignupAdmin(t)
	rtcApplyConfig(t, f, admin, map[string]interface{}{"udp_address": "127.0.0.1:0", "session_seconds": 30, "setup_seconds": 10, "max_bytes": 65536})
	room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "rtc_room", map[string]interface{}{"name": "byte qualification", "enable": true})
	p := newSFUE2EPeer(t, f, admin, room, nil)
	deadline := time.Now().Add(5 * time.Second)
	for p.echo.ReadyState() != webrtc.DataChannelStateOpen {
		if time.Now().After(deadline) {
			t.Fatal("echo did not open")
		}
		time.Sleep(10 * time.Millisecond)
	}
	received := make(chan int, 1)
	p.echo.OnMessage(func(message webrtc.DataChannelMessage) {
		select {
		case received <- len(message.Data):
		default:
		}
	})
	// Ingress fits, but an echo would exceed the same admitted account's ceiling.
	if err := p.echo.Send(make([]byte, 40<<10)); err != nil {
		t.Fatal(err)
	}
	row := rtcQualificationSettled(t, f, admin, room, p.session, p.requestID, "completed")
	if row["used_bytes"] != float64(40<<10) {
		t.Fatalf("byte ceiling accounting: %+v", row)
	}
	select {
	case n := <-received:
		t.Fatalf("over-budget egress delivered %d bytes", n)
	default:
	}
	mediaHarness(t, f, admin, "rtc", "rtc_session", "close", p.session)
	rtcQualificationSettled(t, f, admin, room, p.session, p.requestID, "completed")
	// The failed peer must release its attachment and leave unrelated work usable.
	newSFUE2EPeer(t, f, admin, room, nil)
}

const rtcQualificationPlanSchema = `Actions:
  - Name: rtc_qualification_plan
    OnType: world
    InstanceOptional: true
    Permission: 0
    AccessGroups:
      - Name: administrators
        Permission: 524288
    InFields:
      - Name: user_reference_id
        ColumnType: label
        DataType: varchar(36)
      - Name: api_plan_id
        ColumnType: label
        DataType: varchar(36)
    OutFields:
      - Method: SWITCH_USER
        Type: __as_user
        Attributes:
          user_reference_id: ~user_reference_id
      - Method: POST
        Type: api_member
        Attributes:
          status: active
          api_plan_id: ~api_plan_id
`

func TestRTCQuotaQualificationRealE2E(t *testing.T) {
	requireRealE2E(t)
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			options := transportE2EDaptinOptions{}
			if backend == "postgres" {
				if os.Getenv("DAPTIN_E2E_MAIL_POSTGRES_BIN") == "" {
					t.Skip("private PostgreSQL fixture required")
				}
				options = mailProtocolDatabase(t)
			}
			options.schema = rtcQualificationPlanSchema
			f := startDaptinE2E(t, options)
			admin := f.SignupAdmin(t)
			phase7Grants(t, f, admin, []string{"rtc_room", "rtc_session"}, [][2]string{{"rtc_room", "join"}, {"rtc_session", "publish"}})
			type attempt struct{ metric, token, room string }
			attempts := []attempt{}
			direct := []string{}
			for i, metric := range []string{"rtc_seconds", "rtc_bytes", "rtc_signaling_seconds", "rtc_signal_bytes"} {
				token := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, fmt.Sprintf("rtc-quota-%d", i))
				room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, token, "rtc_room", map[string]interface{}{"name": metric, "enable": true})
				owner := rtcQualificationRow(t, f, admin, "rtc_room", room)["user_account_id"]
				plan := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "api_plan", map[string]interface{}{"name": metric, "limits": fmt.Sprintf(`[{"metric":%q,"window":"day","maximum":1,"mode":"hard"}]`, metric)})
				transportE2EPostJSON(t, f.Client, f.URL+"/action/world/rtc_qualification_plan", admin, map[string]interface{}{"attributes": map[string]interface{}{"user_reference_id": owner, "api_plan_id": plan}})
				attempts = append(attempts, attempt{metric, token, room})
				if i >= 2 {
					direct = append(direct, room)
				}
			}
			rtcApplyConfig(t, f, admin, map[string]interface{}{"udp_address": "127.0.0.1:0", "session_seconds": 30, "setup_seconds": 10, "max_bytes": 65536, "p2p_rooms": direct})
			pc, err := webrtc.NewPeerConnection(webrtc.Configuration{BundlePolicy: webrtc.BundlePolicyMaxBundle})
			if err != nil {
				t.Fatal(err)
			}
			defer pc.Close()
			track, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "camera", "qualification")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = pc.AddTrack(track); err != nil {
				t.Fatal(err)
			}
			offer, err := pc.CreateOffer(nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range attempts {
				t.Run(a.metric, func(t *testing.T) {
					accessGroupsE2EAssertStatus(t, f.Client, "POST", f.URL+"/action/rtc_room/join", a.token, map[string]interface{}{"attributes": map[string]interface{}{"rtc_room_id": a.room, "request_id": "denied"}}, 402)
					if a.metric == "rtc_seconds" || a.metric == "rtc_bytes" {
						broadcastRequest(t, f, a.token, "POST", "/rtc/rooms/"+a.room+"/whip", "application/sdp", offer.SDP, "", 402)
					}
					// The deterministic external harness sees the same quota boundary.
					ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer cancel()
					command := exec.CommandContext(ctx, "python3", "examples/webrtc/media_harness.py", "rtc", "rtc_room", "join", a.room, "--attributes", `{"request_id":"harness-denied"}`)
					command.Env = append(os.Environ(), "DAPTIN_URL="+f.URL, "DAPTIN_TOKEN="+a.token)
					out, err := command.CombinedOutput()
					if err == nil || !strings.Contains(string(out), "402") {
						t.Fatalf("quota harness: %v %s", err, out)
					}
				})
			}
			for _, table := range []string{"rtc_session", "rtc_owner", "rtc_stream", "api_usage"} {
				rows := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/"+table+"?page[size]=200", admin, nil, 200))
				if len(rows) != 0 {
					t.Fatalf("quota denial left %s side effects: %+v", table, rows)
				}
			}
		})
	}
}

func TestRTCConcurrentCloseQualificationRealE2E(t *testing.T) {
	requireRealE2E(t)
	if os.Getenv("DAPTIN_E2E_MAIL_POSTGRES_BIN") == "" {
		t.Skip("private PostgreSQL fixture required")
	}
	f := startDaptinE2E(t, mailProtocolDatabase(t))
	admin := f.SignupAdmin(t)
	rtcApplyConfig(t, f, admin, map[string]interface{}{"udp_address": "127.0.0.1:0", "session_seconds": 30, "setup_seconds": 10})
	room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "rtc_room", map[string]interface{}{"name": "concurrent close", "enable": true})
	p := newSFUE2EPeer(t, f, admin, room, nil)
	// Repeated close is one operation even while checkpoint and teardown run.
	body, err := json.Marshal(map[string]interface{}{"attributes": map[string]interface{}{"rtc_session_id": p.session}})
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 16)
	for i := 0; i < cap(results); i++ {
		go func() {
			<-start
			req, err := http.NewRequest("POST", f.URL+"/action/rtc_session/close", bytes.NewReader(body))
			if err != nil {
				results <- err
				return
			}
			req.Header.Set("Authorization", "Bearer "+admin)
			req.Header.Set("Content-Type", "application/json")
			response, err := f.Client.Do(req)
			if err != nil {
				results <- err
				return
			}
			data, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
			_ = response.Body.Close()
			if err == nil && response.StatusCode != 200 {
				err = fmt.Errorf("concurrent close: HTTP %d: %s", response.StatusCode, data)
			}
			results <- err
		}()
	}
	close(start)
	for i := 0; i < cap(results); i++ {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	rtcQualificationSettled(t, f, admin, room, p.session, p.requestID, "completed")
	mediaHarness(t, f, admin, "rtc", "rtc_session", "close", p.session)
	rtcQualificationSettled(t, f, admin, room, p.session, p.requestID, "completed")
}
