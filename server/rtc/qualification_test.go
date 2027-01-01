package rtc

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/daptin/daptin/server/resource"
)

func TestRTCEmbeddedCandidatesHaveTrickleBounds(t *testing.T) {
	offer := broadcastOfferFixture(t, false)
	candidate := "a=candidate:1 1 udp 2130706431 127.0.0.1 50000 typ host\r\n"
	fragment := "m=video 9 UDP/TLS/RTP/SAVPF 96\r\na=mid:0\r\na=ice-ufrag:current\r\na=ice-pwd:secret\r\n"
	b := broadcastPeer{mid: "0", kind: "video", ufrag: "current", password: "secret"}
	for _, test := range []struct {
		name, suffix string
		allowed      bool
	}{
		{"at_limit", strings.Repeat(candidate, 256), true},
		{"over_count", strings.Repeat(candidate, 257), false},
		{"parser_line_endings", strings.Repeat("\r"+candidate, 257), false},
		{"over_size", strings.TrimSuffix(candidate, "\r\n") + " extension " + strings.Repeat("x", 2048) + "\r\n", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := validateOffer(offer + test.suffix); (err == nil) != test.allowed {
				t.Errorf("native/P2P SDP: %v, allowed=%v", err, test.allowed)
			}
			if parsed, err := parseBroadcastOffer(offer+test.suffix, "whip"); (err == nil) != test.allowed {
				t.Errorf("WHIP SDP: %v, allowed=%v", err, test.allowed)
			} else if test.name == "at_limit" && parsed.candidates != 256 {
				t.Errorf("WHIP lost its initial candidate budget: %d", parsed.candidates)
			}
			if _, err := b.fragment(fragment + test.suffix); (err == nil) != test.allowed {
				t.Errorf("HTTP trickle: %v, allowed=%v", err, test.allowed)
			}
		})
	}
}

func TestRTCSlowSignalingAndCancelledWorkerStayBounded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p := &peer{ctx: ctx, cancel: cancel, out: make(chan Message, 128)}
	for i := 0; i < cap(p.out); i++ {
		p.send(Message{Version: 1, Type: "ice"})
	}
	p.send(Message{Version: 1, Type: "ice"})
	if ctx.Err() == nil || p.closeReason() != "slow_signaling" || len(p.out) != 128 {
		t.Fatal("slow signaling did not cancel at its bounded queue")
	}
	p.closing = true
	p.worker(func() { t.Error("worker started after teardown") })
	p.workers.Wait()
}

func TestRTCConcurrentBudgetNeverExceedsAdmission(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &peer{service: &Service{store: resource.NewRTCService(nil, false, 0, 0, 0)}, ctx: ctx, cancel: cancel,
		session: resource.RTCSession{MaxBytes: 100}, validUntil: time.Now().Add(time.Minute)}
	done := make(chan struct{}, 200)
	for i := 0; i < cap(done); i++ {
		go func() { p.consume(1); done <- struct{}{} }()
	}
	for i := 0; i < cap(done); i++ {
		<-done
	}
	_, used, _ := p.usage()
	if used != 100 || ctx.Err() == nil {
		t.Fatalf("concurrent usage=%d, cancelled=%v", used, ctx.Err())
	}
}

func TestRTCStartupRollbackAndRepeatedDrainReleaseUDP(t *testing.T) {
	cfg := DefaultConfig()
	cfg.UDPAddress = "127.0.0.1:0"
	s, err := New(resource.NewRTCService(nil, true, time.Minute, time.Second, 1024), cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	address := s.mux.GetListenAddresses()[0].String()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	t.Cleanup(func() { _ = s.Drain(ctx) })
	// Composition may roll back after construction, before Start is called.
	s.Quiesce()
	if s.CheckReady() == nil {
		t.Fatal("draining runtime remained ready")
	}
	for i := 0; i < 2; i++ {
		if err = s.Drain(ctx); err != nil {
			t.Fatal(err)
		}
	}
	listener, err := net.ListenPacket("udp", address)
	if err != nil {
		t.Fatalf("drain retained UDP listener: %v", err)
	}
	_ = listener.Close()
}

func FuzzRTCSignalingBoundaries(f *testing.F) {
	for _, seed := range []string{`{"version":1,"type":"close"}`, `{"version":1,"type":"ice","revision":1,"candidate":{"candidate":""}}`, "null", "{} {}", "v=0\r\n", "v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\n", "m=video 9 UDP/TLS/RTP/SAVPF 96\r\na=mid:0\r\na=ice-ufrag:current\r\na=ice-pwd:secret\r\na=end-of-candidates\r\n"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		if len(input) > 70<<10 {
			return
		}
		_, _ = decodeMessage([]byte(input))
		_, _ = validateOffer(input)
		_, _ = parseBroadcastOffer(input, "whip")
		b := broadcastPeer{mid: "0", kind: "video", ufrag: "current", password: "secret"}
		_, _ = b.fragment(input)
	})
}
