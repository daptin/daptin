package main

import (
	"encoding/binary"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/rtc"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
	pionmedia "github.com/pion/webrtc/v4/pkg/media"
)

// Drop one real SRTP datagram before decryption. Successful recovery therefore
// exercises the receiver NACK generator and the server's retransmission cache.
type sfuLossConn struct {
	net.PacketConn
	count              int
	sequence           uint16
	ssrc               uint32
	dropped, recovered atomic.Bool
}

func (c *sfuLossConn) ReadFrom(buffer []byte) (int, net.Addr, error) {
	for {
		n, addr, err := c.PacketConn.ReadFrom(buffer)
		if err != nil {
			return n, addr, err
		}
		if n >= 12 && buffer[0]&0xc0 == 0x80 && buffer[1]&0x7f == 96 {
			seq, ssrc := binary.BigEndian.Uint16(buffer[2:4]), binary.BigEndian.Uint32(buffer[8:12])
			c.count++
			if c.count == 10 {
				c.sequence, c.ssrc = seq, ssrc
				c.dropped.Store(true)
				continue
			}
			if c.dropped.Load() && seq == c.sequence && ssrc == c.ssrc {
				c.recovered.Store(true)
			}
		}
		return n, addr, nil
	}
}

type sfuE2EPeer struct {
	loss       *sfuLossConn
	session    string
	requestID  string
	streams    map[string]string
	pc         *webrtc.PeerConnection
	echo       *webrtc.DataChannel
	ws         *websocket.Conn
	mu         sync.Mutex
	reports    map[uint32]sfuReceptionReport
	counts     map[string]int
	headers    map[string]rtp.Header
	widths     map[string]int
	pli        atomic.Int64
	remb       atomic.Int64
	stop       chan struct{}
	shutdown   func()
	holdAnswer atomic.Bool
	held       chan rtc.Message
	signal     func(rtc.Message)
}

type sfuReceptionReport struct {
	rtcp.ReceptionReport
	Count int
	At    time.Time
}

// Observe the SDK's receiver reports without altering feedback or forwarding.
type sfuReportObserverFactory struct{ peer *sfuE2EPeer }

func (f sfuReportObserverFactory) NewInterceptor(string) (interceptor.Interceptor, error) {
	return &sfuReportObserver{peer: f.peer}, nil
}

type sfuReportObserver struct {
	interceptor.NoOp
	peer *sfuE2EPeer
}

func (o *sfuReportObserver) BindRTCPWriter(writer interceptor.RTCPWriter) interceptor.RTCPWriter {
	return interceptor.RTCPWriterFunc(func(packets []rtcp.Packet, attrs interceptor.Attributes) (int, error) {
		o.peer.mu.Lock()
		if o.peer.reports == nil {
			o.peer.reports = map[uint32]sfuReceptionReport{}
		}
		for _, packet := range packets {
			if report, ok := packet.(*rtcp.ReceiverReport); ok {
				for _, block := range report.Reports {
					observation := o.peer.reports[block.SSRC]
					observation.ReceptionReport = block
					observation.Count++
					observation.At = time.Now().UTC()
					o.peer.reports[block.SSRC] = observation
				}
			}
		}
		o.peer.mu.Unlock()
		return writer.Write(packets, attrs)
	})
}
func (p *sfuE2EPeer) receptionReports() map[uint32]sfuReceptionReport {
	p.mu.Lock()
	defer p.mu.Unlock()
	result := map[uint32]sfuReceptionReport{}
	for id, report := range p.reports {
		result[id] = report
	}
	return result
}

func rtcE2EAction(t *testing.T, f *daptinE2EFixture, token, table, action, source string, attrs map[string]interface{}) string {
	t.Helper()
	if attrs == nil {
		attrs = map[string]interface{}{}
	}
	attrs[table+"_id"] = source
	response := transportE2EPostJSON(t, f.Client, f.URL+"/action/"+table+"/"+action, token, map[string]interface{}{"attributes": attrs})
	ref, ok := accessGroupsE2EFindString(response, "reference_id")
	if !ok {
		t.Fatalf("missing RTC action receipt: %+v", response)
	}
	return ref
}
func newSFUE2EPeer(t *testing.T, f *daptinE2EFixture, token, room string, frame []byte, layers ...[]byte) *sfuE2EPeer {
	return newSFUE2EPeerOn(t, f, token, room, frame, "127.0.0.1:0", false, layers...)
}

// Public-network load must bind a routable interface; isolated fixtures retain loopback.
func newSFUE2EPeerOn(t *testing.T, f *daptinE2EFixture, token, room string, frame []byte, listen string, relay bool, layers ...[]byte) *sfuE2EPeer {
	t.Helper()
	p := &sfuE2EPeer{streams: map[string]string{}, counts: map[string]int{}, headers: map[string]rtp.Header{}, widths: map[string]int{}, stop: make(chan struct{})}
	p.requestID = uuid.NewString()
	p.session = rtcE2EAction(t, f, token, "rtc_room", "join", room, map[string]interface{}{"request_id": p.requestID})
	network, kind := "udp4", webrtc.NetworkTypeUDP4
	if strings.HasPrefix(listen, "[") {
		network, kind = "udp6", webrtc.NetworkTypeUDP6
	}
	socket, err := net.ListenPacket(network, listen)
	if err != nil {
		t.Fatal(err)
	}
	p.loss = &sfuLossConn{PacketConn: socket}
	mux := ice.NewUDPMuxDefault(ice.UDPMuxParams{UDPConn: p.loss})
	settings := webrtc.SettingEngine{}
	settings.SetICEUDPMux(mux)
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetNetworkTypes([]webrtc.NetworkType{kind})
	engine := &webrtc.MediaEngine{}
	if err := engine.RegisterDefaultCodecs(); err != nil {
		t.Fatal(err)
	}
	registry := &interceptor.Registry{}
	registry.Add(sfuReportObserverFactory{p}) // closest to the RTCP writer, including SDK-generated reports
	if err := webrtc.RegisterDefaultInterceptors(engine, registry); err != nil {
		t.Fatal(err)
	}
	api := webrtc.NewAPI(webrtc.WithSettingEngine(settings), webrtc.WithMediaEngine(engine), webrtc.WithInterceptorRegistry(registry))
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	p.pc = pc
	tracks := []*webrtc.TrackLocalStaticSample{}
	if frame != nil {
		for _, kind := range []string{"audio", "video"} {
			capability := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}
			if kind == "video" {
				capability = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}
			}
			opts := []func(*webrtc.TrackLocalStaticRTP){}
			if kind == "video" && len(layers) > 0 {
				opts = append(opts, webrtc.WithRTPStreamID("l"))
			}
			track, err := webrtc.NewTrackLocalStaticSample(capability, kind+"-"+uuid.NewString(), "publisher", opts...)
			if err != nil {
				t.Fatal(err)
			}
			attrs := map[string]interface{}{"track_id": track.ID(), "kind": kind}
			if kind == "video" && len(layers) > 0 {
				attrs["encodings"] = `[{"rid":"l","max_bitrate":100000},{"rid":"h","max_bitrate":1000000}]`
			}
			p.streams[kind] = rtcE2EAction(t, f, token, "rtc_session", "publish", p.session, attrs)
			var local webrtc.TrackLocal = track
			if track.RID() != "" {
				local = &sfuRIDSample{TrackLocalStaticSample: track, pc: pc}
			}
			sender, err := pc.AddTrack(local)
			if err != nil {
				t.Fatal(err)
			}
			tracks = append(tracks, track)
			if kind == "video" && len(layers) > 0 {
				high, e := webrtc.NewTrackLocalStaticSample(capability, track.ID(), "publisher", webrtc.WithRTPStreamID("h"))
				if e != nil {
					t.Fatal(e)
				}
				if e = sender.AddEncoding(&sfuRIDSample{TrackLocalStaticSample: high, pc: pc}); e != nil {
					t.Fatal(e)
				}
				tracks = append(tracks, high)
			}
			go func() {
				for {
					packets, _, err := sender.ReadRTCP()
					if err != nil {
						return
					}
					for _, packet := range packets {
						if report, ok := packet.(*rtcp.ReceiverEstimatedMaximumBitrate); ok {
							p.remb.Store(int64(report.Bitrate))
						}
						if _, ok := packet.(*rtcp.PictureLossIndication); ok {
							p.pli.Add(1)
						}
					}
				}
			}()
		}
	}
	// Client-owned offers reserve receive slots for selective subscriptions.
	for i := 0; i < 4; i++ {
		for _, kind := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeAudio, webrtc.RTPCodecTypeVideo} {
			if _, err := pc.AddTransceiverFromKind(kind, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if p.echo, err = pc.CreateDataChannel("echo", nil); err != nil {
		t.Fatal(err)
	}
	pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			packet, _, err := track.ReadRTP()
			if err != nil {
				return
			}
			p.mu.Lock()
			p.counts[track.ID()]++
			p.headers[track.ID()] = packet.Header
			var vp8 codecs.VP8Packet
			if _, e := vp8.Unmarshal(packet.Payload); e == nil && vp8.S == 1 && len(vp8.Payload) >= 10 && vp8.Payload[0]&1 == 0 {
				p.widths[track.ID()] = int(binary.LittleEndian.Uint16(vp8.Payload[6:8]) & 0x3fff)
			}
			p.mu.Unlock()
		}
	})
	ws, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(f.URL, "http")+"/rtc/sessions/"+p.session+"/signal", http.Header{"Authorization": {"Bearer " + token}})
	if err != nil {
		t.Fatalf("signal %v: %v\n%s", response, err, f.Process.logs.String())
	}
	p.ws = ws
	var ready rtc.Message
	if err = ws.ReadJSON(&ready); err != nil {
		t.Fatal(err)
	}
	if relay {
		cfg := webrtc.Configuration{ICETransportPolicy: webrtc.ICETransportPolicyRelay}
		for _, server := range ready.ICEServers {
			if !strings.HasSuffix(server.Username, ":"+p.session) {
				continue
			}
			for _, url := range server.URLs {
				if strings.HasPrefix(url, "turn:") && strings.HasSuffix(url, "?transport=udp") {
					server.URLs = []string{url}
					cfg.ICEServers = append(cfg.ICEServers, server)
				}
			}
		}
		if len(cfg.ICEServers) != 1 {
			t.Fatal("expected one session-bound native TURN UDP endpoint")
		}
		if err := pc.SetConfiguration(cfg); err != nil {
			t.Fatal(err)
		}
	}
	var writes sync.Mutex
	var revision atomic.Int64
	send := func(message rtc.Message) { writes.Lock(); defer writes.Unlock(); _ = ws.WriteJSON(message) }
	p.signal = send
	p.held = make(chan rtc.Message, 1)
	pc.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		if candidate != nil {
			value := candidate.ToJSON()
			send(rtc.Message{Version: 1, Type: "ice", Revision: int(revision.Load()), Candidate: &value})
		}
	})
	offer := func() error {
		rev := revision.Add(1)
		value, err := pc.CreateOffer(nil)
		if err != nil {
			return err
		}
		if err = pc.SetLocalDescription(value); err != nil {
			return err
		}
		send(rtc.Message{Version: 1, Type: "offer", Revision: int(rev), SDP: value.SDP})
		return nil
	}
	if err = offer(); err != nil {
		t.Fatal(err)
	}
	errors := make(chan error, 1)
	connected := make(chan struct{})
	var once sync.Once
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateConnected {
			once.Do(func() { close(connected) })
		}
	})
	go func() {
		pending := []webrtc.ICECandidateInit{}
		again := false
		for {
			var message rtc.Message
			if err := ws.ReadJSON(&message); err != nil {
				return
			}
			switch message.Type {
			case "negotiate":
				if pc.SignalingState() != webrtc.SignalingStateStable {
					again = true
				} else {
					if err := offer(); err != nil {
						errors <- err
						return
					}
				}
			case "answer":
				if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: message.SDP}); err != nil {
					errors <- err
					return
				}
				ack := rtc.Message{Version: 1, Type: "answer_applied", Revision: message.Revision}
				if p.holdAnswer.Load() {
					select {
					case p.held <- ack:
					case <-p.stop:
						return
					}
				} else {
					send(ack)
				}
				for _, candidate := range pending {
					_ = pc.AddICECandidate(candidate)
				}
				pending = nil
				if again {
					again = false
					if err := offer(); err != nil {
						errors <- err
						return
					}
				}
			case "ice":
				if message.Candidate != nil {
					if pc.RemoteDescription() == nil {
						pending = append(pending, *message.Candidate)
					} else {
						_ = pc.AddICECandidate(*message.Candidate)
					}
				}
			}
		}
	}()
	var stopOnce sync.Once
	p.shutdown = func() { stopOnce.Do(func() { close(p.stop); _ = ws.Close(); _ = pc.Close(); _ = mux.Close() }) }
	t.Cleanup(p.shutdown)
	select {
	case <-connected:
	case err := <-errors:
		t.Fatal(err)
	case <-time.After(10 * time.Second):
		t.Fatalf("SFU peer connection timed out\n%s", f.Process.logs.String())
	}
	if frame != nil {
		go func() {
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			i := 0
			for {
				select {
				case <-p.stop:
					return
				case <-ticker.C:
					i++
					for _, track := range tracks {
						if track.Kind() == webrtc.RTPCodecTypeAudio {
							_ = track.WriteSample(pionmedia.Sample{Data: []byte{0xf8, 0xff, 0xfe}, Duration: 20 * time.Millisecond})
						} else if i%5 == 0 {
							data := frame
							if track.RID() == "h" && len(layers) > 0 {
								data = layers[0]
							}
							_ = track.WriteSample(pionmedia.Sample{Data: data, Duration: 100 * time.Millisecond})
						}
					}
				}
			}
		}()
	}
	return p
}
func (p *sfuE2EPeer) count(stream string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.counts[stream]
}
func waitSFUPackets(t *testing.T, p *sfuE2EPeer, stream string) {
	t.Helper()
	before := p.count(stream)
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if p.count(stream) > before+2 {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("no forwarded RTP for %s", stream)
}

func TestRTCStreamsSFUCaptionsAndHarnessRealE2E(t *testing.T) {
	requireRealE2E(t)
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		transportE2EWriteJSON(w, map[string]interface{}{"text": "live caption", "segments": []interface{}{map[string]interface{}{"start": 0, "end": 5, "text": "live caption"}}})
	}))
	defer upstream.Close()
	f := startDaptinE2E(t, transportE2EDaptinOptions{})
	admin := f.SignupAdmin(t)
	viewer := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "sfu-viewer")
	createLLME2ECatalog(t, f.Client, f.URL, admin, llmE2ECatalog{name: "live-transcriber", upstreamURL: upstream.URL, apiKey: "fixture", upstreamModel: "transcriber", operations: []string{"audio_transcription"}, maxConcurrency: 4})
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "media.config", `{"transcription_model":"live-transcriber"}`)
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.config", `{"udp_address":"127.0.0.1:0","session_seconds":180,"setup_seconds":30}`)
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "rtc.enabled", "true")
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "graphql.enable", "true")
	transportE2EPostJSON(t, f.Client, f.URL+"/action/world/restart_daptin", admin, map[string]interface{}{"attributes": map[string]interface{}{}})
	waitForAdminRestart(t, f.Client, f.URL)
	setPermission := func(table, id string, permission auth.AuthPermission) {
		t.Helper()
		accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/"+table+"/"+id, admin, accessGroupsE2ERecordPayload(table, id, map[string]interface{}{"permission": int64(permission)}), http.StatusOK)
	}
	for _, table := range []string{"rtc_room", "rtc_session", "rtc_stream", "rtc_sub"} {
		world := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "world", "table_name", table)
		setPermission("world", world, auth.GuestCRUD|auth.GuestExecute)
	}
	for _, spec := range [][2]string{{"rtc_room", "join"}, {"rtc_session", "publish"}, {"rtc_session", "subscribe"}, {"rtc_sub", "unsubscribe"}} {
		action := accessGroupsE2EFindActionID(t, f.Client, f.URL, admin, spec[0], spec[1])
		setPermission("action", action, auth.UserCRUD|auth.UserExecute|auth.GuestExecute)
	}
	room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "rtc_room", map[string]interface{}{"name": "SFU conference", "enable": true})
	setPermission("rtc_room", room, auth.UserCRUD|auth.UserExecute|auth.GuestRead|auth.GuestPeek|auth.GuestRefer|auth.GuestExecute)
	ivf := mediaFixtureBytes(t, "ivf")
	size := int(binary.LittleEndian.Uint32(ivf[32:36]))
	frame := ivf[44 : 44+size]
	publisher := newSFUE2EPeer(t, f, admin, room, frame)
	first := newSFUE2EPeer(t, f, viewer, room, nil)
	// Room access and session admission do not grant a private publication.
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, f.URL+"/action/rtc_session/subscribe", viewer, map[string]interface{}{"attributes": map[string]interface{}{"rtc_session_id": first.session, "stream_id": publisher.streams["video"]}}, http.StatusForbidden)
	if first.count(publisher.streams["video"]) != 0 {
		t.Fatal("private publication forwarded")
	}
	for _, stream := range publisher.streams {
		setPermission("rtc_stream", stream, auth.UserCRUD|auth.UserExecute|auth.GuestRead|auth.GuestPeek|auth.GuestRefer)
	}
	sub := rtcE2EAction(t, f, viewer, "rtc_session", "subscribe", first.session, map[string]interface{}{"stream_id": publisher.streams["video"]})
	second := newSFUE2EPeer(t, f, admin, room, nil)
	graph := transportE2EPostJSON(t, f.Client, f.URL+"/graphql", admin, map[string]interface{}{"query": `mutation { executeSubscribeOnRtcSession(rtc_session_id:"` + second.session + `",stream_id:"` + publisher.streams["video"] + `") { ResponseType Payload } }`})
	if _, ok := accessGroupsE2EFindString(graph, "reference_id"); !ok {
		t.Fatalf("GraphQL subscription failed: %+v", graph)
	}
	for _, peer := range []*sfuE2EPeer{first, second} {
		waitSFUPackets(t, peer, publisher.streams["video"])
	}
	recoveryDeadline := time.Now().Add(4 * time.Second)
	for !first.loss.recovered.Load() && time.Now().Before(recoveryDeadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !first.loss.dropped.Load() || !first.loss.recovered.Load() {
		t.Fatal("SFU did not retransmit the deliberately lost video packet")
	}
	first.mu.Lock()
	header := first.headers[publisher.streams["video"]]
	first.mu.Unlock()
	_ = first.pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: header.SSRC}})
	// A camera can only slow down to the highest demand across live
	// subscribers. Exercise both REST and GraphQL admissions over real RTCP.
	second.mu.Lock()
	other := second.headers[publisher.streams["video"]]
	second.mu.Unlock()
	if err := first.pc.WriteRTCP([]rtcp.Packet{&rtcp.ReceiverEstimatedMaximumBitrate{Bitrate: 500000, SSRCs: []uint32{header.SSRC}}}); err != nil {
		t.Fatal(err)
	}
	if err := second.pc.WriteRTCP([]rtcp.Packet{&rtcp.ReceiverEstimatedMaximumBitrate{Bitrate: 1200000, SSRCs: []uint32{other.SSRC}}}); err != nil {
		t.Fatal(err)
	}
	rembDeadline := time.Now().Add(3 * time.Second)
	for publisher.remb.Load() != 1200000 && time.Now().Before(rembDeadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := publisher.remb.Load(); got != 1200000 {
		t.Fatalf("publisher received REMB %d, want 1200000", got)
	}
	// Replay the sub-floor estimates observed on impaired WebKit TURN/TLS.
	// Both viewers must report pressure before the shared camera slows down.
	for _, rate := range []int64{17916, 1200000} {
		if err := first.pc.WriteRTCP([]rtcp.Packet{&rtcp.ReceiverEstimatedMaximumBitrate{Bitrate: 9130, SSRCs: []uint32{header.SSRC}}}); err != nil {
			t.Fatal(err)
		}
		if err := second.pc.WriteRTCP([]rtcp.Packet{&rtcp.ReceiverEstimatedMaximumBitrate{Bitrate: float32(rate), SSRCs: []uint32{other.SSRC}}}); err != nil {
			t.Fatal(err)
		}
		want := max(rate, 32000)
		deadline := time.Now().Add(3 * time.Second)
		for publisher.remb.Load() != want && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if got := publisher.remb.Load(); got != want {
			t.Fatalf("shared camera REMB %d, want %d", got, want)
		}
	}
	// A late publisher joins the same path; existing viewers renegotiate.
	late := newSFUE2EPeer(t, f, admin, room, frame)
	viewerRecord := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/rtc_session/"+first.session, admin, nil, http.StatusOK)
	viewerID, ok := accessGroupsE2EFindString(viewerRecord, "user_account_id")
	if !ok {
		t.Fatal("viewer owner missing")
	}
	group := accessGroupsE2ECreateUsergroup(t, f.Client, f.URL, admin, "SFU audience")
	membership := map[string]interface{}{"data": []map[string]interface{}{{"type": "usergroup", "id": group}}}
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, f.URL+"/api/user_account/"+viewerID+"/relationships/usergroup_id", admin, membership, http.StatusNoContent)
	accessGroupsE2ESetGrantPermission(t, f.Client, f.URL, admin, "rtc_stream", late.streams["video"], group, auth.GroupPeek|auth.GroupRead|auth.GroupRefer)
	rtcE2EAction(t, f, viewer, "rtc_session", "subscribe", first.session, map[string]interface{}{"stream_id": late.streams["video"]})
	waitSFUPackets(t, first, late.streams["video"])

	rtcE2EAction(t, f, admin, "rtc_session", "subscribe", publisher.session, map[string]interface{}{"stream_id": late.streams["audio"]})
	rtcE2EAction(t, f, admin, "rtc_session", "subscribe", second.session, map[string]interface{}{"stream_id": late.streams["video"]})
	waitSFUPackets(t, publisher, late.streams["audio"])
	waitSFUPackets(t, second, late.streams["video"])
	// Mute and read revocation stop only the affected source, with a bounded lease.
	rtcE2EAction(t, f, admin, "rtc_stream", "mute", publisher.streams["video"], nil)
	time.Sleep(3500 * time.Millisecond)
	before := first.count(publisher.streams["video"])
	time.Sleep(300 * time.Millisecond)
	if first.count(publisher.streams["video"]) != before {
		t.Fatal("muted stream kept forwarding")
	}
	waitSFUPackets(t, second, late.streams["video"])
	rtcE2EAction(t, f, admin, "rtc_stream", "unmute", publisher.streams["video"], nil)
	waitSFUPackets(t, first, publisher.streams["video"])
	setPermission("rtc_stream", publisher.streams["video"], auth.UserCRUD|auth.UserExecute)
	time.Sleep(3500 * time.Millisecond)
	before = first.count(publisher.streams["video"])
	time.Sleep(300 * time.Millisecond)
	if first.count(publisher.streams["video"]) != before {
		t.Fatal("revoked publication kept forwarding")
	}
	waitSFUPackets(t, second, publisher.streams["video"])
	waitSFUPackets(t, first, late.streams["video"])
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodDelete, f.URL+"/api/user_account/"+viewerID+"/relationships/usergroup_id", admin, membership, http.StatusNoContent)
	time.Sleep(3500 * time.Millisecond)
	before = first.count(late.streams["video"])
	time.Sleep(300 * time.Millisecond)
	if first.count(late.streams["video"]) != before {
		t.Fatal("revoked persisted membership kept forwarding")
	}
	waitSFUPackets(t, second, late.streams["video"])

	rtcE2EAction(t, f, viewer, "rtc_sub", "unsubscribe", sub, nil)
	// Caption progress is durable, sequence/revision based, and runs without an agent.
	report := mediaHarness(t, f, admin, "run", "rtc_stream", "captions", publisher.streams["audio"], "live-1", "--segments", "2", "--contains", "live caption")
	caption := report["reference_id"].(string)
	deadline := time.Now().Add(24 * time.Second)
	finalSegments := 0
	for time.Now().Before(deadline) {
		row := mediaJobRow(t, f, admin, caption)
		if result, ok := row["result"].(map[string]interface{}); ok {
			segments, _ := result["segments"].([]interface{})
			finalSegments = 0
			for _, value := range segments {
				segment := value.(map[string]interface{})
				if segment["state"] == "final" {
					finalSegments++
					if segment["revision"] != float64(1) || segment["text"] != "live caption" {
						t.Fatalf("invalid caption: %+v", segment)
					}
				}
			}
			if finalSegments >= 2 {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if finalSegments < 2 || calls.Load() < 2 {
		t.Fatalf("live caption continuation failed, calls=%d row=%+v\n%s", calls.Load(), mediaJobRow(t, f, admin, caption), f.Process.logs.String())
	}
	snapshot := mediaHarness(t, f, admin, "run", "rtc_stream", "snapshot", publisher.streams["video"], "stream-snapshot")
	if snapshot["state"] != "completed" {
		t.Fatal("snapshot did not coexist with live captions")
	}
	mediaHarness(t, f, admin, "cancel", caption)
	cancelled := waitMediaJob(t, f, admin, caption, "cancelled")
	if result, ok := cancelled["result"].(map[string]interface{}); !ok || result["final"] != true {
		t.Fatal("caption cancellation lost committed history")
	}
	rtcE2EAction(t, f, admin, "rtc_room", "unpublish", room, map[string]interface{}{"stream_id": late.streams["video"]})
	time.Sleep(3500 * time.Millisecond)
	before = second.count(late.streams["video"])
	time.Sleep(300 * time.Millisecond)
	if second.count(late.streams["video"]) != before {
		t.Fatal("room moderator failed to unpublish")
	}
	rtcE2EAction(t, f, admin, "rtc_room", "kick", room, map[string]interface{}{"session_id": late.session})
	// Closing a viewing session settles its own egress under its original account.
	rtcE2EAction(t, f, admin, "rtc_session", "close", first.session, nil)
	deadline = time.Now().Add(8 * time.Second)
	var sessionRow map[string]interface{}
	for time.Now().Before(deadline) {
		sessionRow = accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/rtc_session/"+first.session, admin, nil, http.StatusOK).(map[string]interface{})["data"].(map[string]interface{})["attributes"].(map[string]interface{})
		if sessionRow["state"] == "closed" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if sessionRow["state"] != "closed" || sessionRow["used_bytes"].(float64) <= 0 {
		t.Fatal("viewer egress was not settled")
	}
	usages := accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/api_usage?page[size]=200", admin, nil, http.StatusOK))
	foundUsage := false
	for _, item := range usages {
		attrs := item.(map[string]interface{})["attributes"].(map[string]interface{})
		if attrs["request_type"] == "rtc_session" && attrs["user_account_id"] == sessionRow["user_account_id"] {
			foundUsage = true
		}
	}
	if !foundUsage {
		t.Fatal("viewer RTC accounting was assigned to the publisher")
	}

	// Persisted schedules use the same publication control after runtime reload.
	// This intent has no attached transport, so shutdown cannot withdraw it on
	// behalf of the task; the scheduled action supplies the observable change.
	pendingSession := rtcE2EAction(t, f, admin, "rtc_room", "join", room, map[string]interface{}{"request_id": "scheduled-stream"})
	pendingStream := rtcE2EAction(t, f, admin, "rtc_session", "publish", pendingSession, map[string]interface{}{"track_id": "scheduled-camera", "kind": "video"})
	pendingRecord := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/rtc_session/"+pendingSession, admin, nil, http.StatusOK)
	adminID, ok := accessGroupsE2EFindString(pendingRecord, "user_account_id")
	if !ok {
		t.Fatal("schedule owner missing")
	}
	accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "task", map[string]interface{}{"name": "unpublish-" + uuid.NewString(), "entity_name": "rtc_stream", "action_name": "unpublish", "schedule": "@every 1s", "active": true, "attributes": `{"rtc_stream_id":"` + pendingStream + `"}`, "as_user_id": adminID, "job_type": "action"})
	transportE2EPostJSON(t, f.Client, f.URL+"/action/world/restart_daptin", admin, map[string]interface{}{"attributes": map[string]interface{}{}})
	waitForAdminRestart(t, f.Client, f.URL)
	deadline = time.Now().Add(10 * time.Second)
	closed := false
	for time.Now().Before(deadline) {
		row := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/rtc_stream/"+pendingStream, admin, nil, http.StatusOK).(map[string]interface{})["data"].(map[string]interface{})["attributes"].(map[string]interface{})
		if row["state"] == "closed" {
			closed = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !closed {
		t.Fatal("scheduled publication control did not run")
	}
	rtcE2EAction(t, f, admin, "rtc_session", "close", pendingSession, nil)

}

// Pion static sample tracks leave MID/RID packet headers to the publisher.
// Browsers supply these automatically; this Go fixture supplies negotiated IDs.
type sfuRIDSample struct {
	*webrtc.TrackLocalStaticSample
	pc *webrtc.PeerConnection
}
type sfuRIDContext struct {
	webrtc.TrackLocalContext
	writer webrtc.TrackLocalWriter
}

func (c sfuRIDContext) WriteStream() webrtc.TrackLocalWriter { return c.writer }

type sfuRIDWriter struct {
	webrtc.TrackLocalWriter
	midID, ridID uint8
	rid          string
	mid          func() string
}

func (w sfuRIDWriter) WriteRTP(h *rtp.Header, payload []byte) (int, error) {
	if e := h.SetExtension(w.midID, []byte(w.mid())); e != nil {
		return 0, e
	}
	if e := h.SetExtension(w.ridID, []byte(w.rid)); e != nil {
		return 0, e
	}
	return w.TrackLocalWriter.WriteRTP(h, payload)
}
func (t *sfuRIDSample) Bind(c webrtc.TrackLocalContext) (webrtc.RTPCodecParameters, error) {
	writer := sfuRIDWriter{TrackLocalWriter: c.WriteStream(), rid: t.RID()}
	for _, ext := range c.HeaderExtensions() {
		if ext.URI == sdp.SDESMidURI {
			writer.midID = uint8(ext.ID)
		}
		if ext.URI == sdp.SDESRTPStreamIDURI {
			writer.ridID = uint8(ext.ID)
		}
	}
	writer.mid = func() string {
		for _, tr := range t.pc.GetTransceivers() {
			if tr.Sender() != nil && tr.Sender().Track() != nil && tr.Sender().Track().ID() == t.ID() {
				return tr.Mid()
			}
		}
		return ""
	}
	return t.TrackLocalStaticSample.Bind(sfuRIDContext{TrackLocalContext: c, writer: writer})
}

// A custom viewer may apply the SDP before it tells the SFU to start egress.
func TestRTCAnswerAppliedCompatibilityRealE2E(t *testing.T) {
	requireRealE2E(t)
	for _, listen := range []string{"127.0.0.1:0", "[::1]:0"} {
		t.Run(listen, func(t *testing.T) { checkRTCAnswerApplied(t, listen) })
	}
}

func checkRTCAnswerApplied(t *testing.T, listen string) {
	f := startDaptinE2E(t, transportE2EDaptinOptions{})
	admin := f.SignupAdmin(t)
	rtcApplyConfig(t, f, admin, map[string]interface{}{"udp_address": listen, "session_seconds": 60, "setup_seconds": 10})
	room := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "rtc_room", map[string]interface{}{"name": "answer compatibility", "enable": true})
	ivf := mediaFixtureBytes(t, "ivf")
	pub := newSFUE2EPeerOn(t, f, admin, room, ivf[44:44+int(binary.LittleEndian.Uint32(ivf[32:36]))], listen, false)
	video, audio := pub.streams["video"], pub.streams["audio"]
	subscribe := func(p *sfuE2EPeer, stream string) {
		rtcE2EAction(t, f, admin, "rtc_session", "subscribe", p.session, map[string]interface{}{"stream_id": stream})
	}
	withhold := func(p *sfuE2EPeer, stream string) rtc.Message {
		t.Helper()
		p.holdAnswer.Store(true)
		subscribe(p, stream)
		select {
		case ack := <-p.held:
			time.Sleep(500 * time.Millisecond)
			if p.count(stream) != 0 {
				t.Fatal("media escaped before answer_applied")
			}
			return ack
		case <-time.After(5 * time.Second):
			t.Fatal("missing renegotiation answer")
			return rtc.Message{}
		}
	}
	old := newSFUE2EPeerOn(t, f, admin, room, nil, listen, false)
	withhold(old, video)
	old.shutdown()
	rtcQualificationSettled(t, f, admin, room, old.session, old.requestID, "completed")
	viewer := newSFUE2EPeerOn(t, f, admin, room, nil, listen, false)
	if viewer.session == old.session {
		t.Fatal("reused closed admission")
	}
	subscribe(viewer, video)
	waitSFUPackets(t, viewer, video)
	ack := withhold(viewer, audio)
	waitSFUPackets(t, viewer, video)
	if viewer.count(audio) != 0 {
		t.Fatal("unacknowledged audio escaped during video playback")
	}
	viewer.signal(ack)
	waitSFUPackets(t, viewer, audio)
	waitSFUPackets(t, viewer, video)
	ack.Revision--
	viewer.signal(ack)
	if row := rtcQualificationSettled(t, f, admin, room, viewer.session, viewer.requestID, "completed"); row["reason"] != "stale_revision" {
		t.Fatalf("unexpected close reason: %v", row["reason"])
	}
}
