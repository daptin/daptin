package rtc

import (
	"context"
	"github.com/daptin/daptin/server/resource"
	"github.com/pion/rtp"
	"testing"
	"time"
)

func TestAdaptiveForwardingFairShareAndKeyframeSwitch(t *testing.T) {
	s := &Service{config: DefaultConfig(), peers: map[string]*peer{}}
	p := &peer{service: s, forwarders: map[string]*forwarder{}}
	enc := []resource.RTCEncoding{{RID: "l", Bitrate: 100000}, {RID: "h", Bitrate: 1000000}}
	a := &forwarder{viewer: p, stream: resource.RTCStream{Kind: "video", Encodings: enc}, maxBitrate: 2000000}
	b := &forwarder{viewer: p, stream: resource.RTCStream{Kind: "video", Encodings: enc}, maxBitrate: 2000000}
	p.forwarders["a"], p.forwarders["b"] = a, b
	p.estimate, p.feedbackAt = 300000, time.Now()
	p.adapt()
	if a.wanted != "l" || b.wanted != "l" || a.bandwidth.limit != 150000 {
		t.Fatal("fair share not applied")
	}
	packet := func(seq uint16, ts uint32, key bool) *rtp.Packet {
		v := byte(1)
		if key {
			v = 0
		}
		return &rtp.Packet{Header: rtp.Header{SequenceNumber: seq, Timestamp: ts}, Payload: []byte{0x10, v, 1, 2}}
	}
	if a.translate(packet(10, 100, false), "l") {
		t.Fatal("started without keyframe")
	}
	first := packet(10, 100, true)
	if !a.translate(first, "l") {
		t.Fatal("initial keyframe denied")
	}
	a.maxRID = "h"
	p.estimate = 4000000
	p.adapt()
	if a.wanted != "h" {
		t.Fatal("higher budget did not select high")
	}
	if a.translate(packet(90, 9000, false), "h") {
		t.Fatal("switched on delta frame")
	}
	next := packet(90, 9000, true)
	if !a.translate(next, "h") || next.SequenceNumber != first.SequenceNumber+1 || int32(next.Timestamp-first.Timestamp) <= 0 {
		t.Fatalf("switch broke RTP continuity: %+v %+v", first.Header, next.Header)
	}
	if a.translate(packet(11, 200, true), "l") {
		t.Fatal("obsolete layer forwarded")
	}
	a.maxRID = "l"
	p.adapt()
	if a.wanted != "l" {
		t.Fatal("explicit ceiling bypassed")
	}
	audio := &forwarder{viewer: p, stream: resource.RTCStream{Kind: "audio"}, maxBitrate: 32000}
	p.forwarders["audio"] = audio
	p.adapt()
	if audio.bandwidth.limit != 32000 {
		t.Fatal("audio subscription ceiling bypassed")
	}
	a.maxBitrate = 32000
	p.adapt()
	if !a.paused {
		t.Fatal("insufficient budget forwarded a layer")
	}
}
func TestAdaptiveBudgetIncludesRetransmissionsAndLease(t *testing.T) {
	b := rtpBudget{limit: 64000}
	now := time.Now()
	for i := 0; i < 4; i++ {
		if !b.take(1200, now) {
			t.Fatal("initial burst")
		}
	}
	if b.take(1, now) {
		t.Fatal("unbounded retransmission burst")
	}
	if !b.take(800, now.Add(100*time.Millisecond)) {
		t.Fatal("budget did not refill")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &Service{config: DefaultConfig()}
	p := &peer{service: s, ctx: ctx, cancel: cancel}
	f := &forwarder{viewer: p, bandwidth: rtpBudget{limit: 64000}}
	for i := 0; i < 4; i++ {
		if !p.allowRTP(f, 1200, uint16(i)) {
			t.Fatal("per-stream budget")
		}
	}
	if p.allowRTP(f, 1200, 4) {
		t.Fatal("per-stream ceiling bypass")
	}
}

func TestRTPFeedbackWindowSeparatesLocalAndNetworkLoss(t *testing.T) {
	var w rtpLossWindow
	for seq := uint16(10); seq <= 13; seq++ {
		w.observe(seq, seq != 11)
	}
	w.observe(11, true) // SDK retry must not rewrite the first egress decision.
	if fraction, fresh := w.networkFraction(13, 64); !fresh || fraction != 0 {
		t.Fatalf("local loss: %d %v", fraction, fresh)
	}
	for seq := uint16(14); seq <= 17; seq++ {
		w.observe(seq, true)
	}
	w.observe(15, false) // A rate-limited retransmit of a sent packet is not a local original gap.
	if fraction, fresh := w.networkFraction(17, 64); !fresh || fraction != 64 {
		t.Fatalf("network loss: %d %v", fraction, fresh)
	}
	if _, fresh := w.networkFraction(17, 64); fresh {
		t.Fatal("duplicate report treated as fresh loss")
	}
	if _, fresh := w.networkFraction(16, 64); fresh {
		t.Fatal("reordered report treated as fresh loss")
	}
	for seq := uint16(18); seq <= 21; seq++ {
		w.observe(seq, seq != 18)
	}
	if fraction, fresh := w.networkFraction(21, 128); !fresh || fraction != 85 {
		t.Fatalf("mixed loss: %d %v", fraction, fresh)
	}
	// Missing decisions must not be guessed away, even inside a short interval.
	w.observe(22, true)
	w.observe(24, true)
	if fraction, fresh := w.networkFraction(24, 85); !fresh || fraction != 85 {
		t.Fatalf("unknown source gap: %d %v", fraction, fresh)
	}
}

func TestRTPFeedbackWindowWrapAndBoundedHistory(t *testing.T) {
	var w rtpLossWindow
	for _, seq := range []uint16{65534, 65535, 0, 1} {
		w.observe(seq, seq != 65535)
	}
	if fraction, fresh := w.networkFraction(65537, 64); !fresh || fraction != 0 {
		t.Fatalf("sequence wrap: %d %v", fraction, fresh)
	}
	for seq := uint16(2); seq < 2050; seq++ {
		w.observe(seq, seq%2 == 0)
	}
	if fraction, fresh := w.networkFraction(67585, 128); !fresh || fraction != 128 {
		t.Fatalf("unretained interval was guessed: %d %v", fraction, fresh)
	}
	w.observe(2050, true)
	if fraction, fresh := w.networkFraction(67586, 32); !fresh || fraction != 32 {
		t.Fatalf("fresh interval after overflow: %d %v", fraction, fresh)
	}
}

func TestRTPFeedbackWindowDoesNotGuessOverwrittenDecisions(t *testing.T) {
	var w rtpLossWindow
	for seq := uint16(0); seq < 16; seq++ {
		w.observe(seq, true)
	}
	for seq := uint16(1024); seq < 1040; seq++ {
		w.observe(seq, false)
	}
	// The interval is short, but its slots were overwritten by newer packets.
	if fraction, fresh := w.networkFraction(15, 64); !fresh || fraction != 64 {
		t.Fatalf("overwritten history concealed loss: %d %v", fraction, fresh)
	}
}

func TestSingleLayerVideoPacesTransientReceiverDip(t *testing.T) {
	p := &peer{service: &Service{config: DefaultConfig()}, estimate: 365892, feedbackAt: time.Now()}
	video := &forwarder{viewer: p, stream: resource.RTCStream{Kind: "video"}, maxBitrate: 2000000, packets: make(chan admittedPacket, 96)}
	audio := &forwarder{viewer: p, stream: resource.RTCStream{Kind: "audio"}, maxBitrate: 64000}
	p.forwarders = map[string]*forwarder{"video": video, "audio": audio}
	p.adapt()
	now := time.Now()
	// A WebKit REMB drop left 301892 bits/s for video. A keyframe
	// crossed the available burst, so immediate dispatch lost its tail.
	for i := 0; i < 7; i++ {
		if !video.bandwidth.take(1000, now) || !p.bandwidth.take(1000, now) {
			t.Fatal("initial video burst")
		}
	}
	delay := video.pacingDelay(1000, now)
	if delay <= 0 || delay > 50*time.Millisecond {
		t.Fatalf("unexpected pacing delay %s", delay)
	}
	before := video.bandwidth
	if video.bandwidth.take(1000, now) {
		t.Fatal("unpaced packet exceeded rate")
	}
	if !video.bandwidth.take(1000, now.Add(delay)) || !p.bandwidth.take(1000, now.Add(delay)) {
		t.Fatal("paced packet did not fit both unchanged budgets")
	}
	video.bandwidth = before
	if video.pacingDelay(1000, now.Add(delay)) != 0 {
		t.Fatal("already refilled packet delayed")
	}
	for len(video.packets) < cap(video.packets)/2 {
		video.packets <- admittedPacket{}
	}
	if video.pacingDelay(1000, now) != 0 {
		t.Fatal("pacing added backpressure to a full frame queue")
	}
	<-video.packets
	video.maxBitrate = video.bandwidth.limit
	if video.pacingDelay(1000, now) != 0 {
		t.Fatal("pacing applied to an explicit hard ceiling")
	}
}

func TestSingleLayerREMBDipKeepsEarnedCredit(t *testing.T) {
	p := &peer{service: &Service{config: DefaultConfig()}}
	f := &forwarder{viewer: p, stream: resource.RTCStream{Kind: "video"}, maxBitrate: 2000000}
	p.forwarders = map[string]*forwarder{"camera": f}
	p.adapt()
	now := time.Now()
	if !f.bandwidth.take(1000, now) {
		t.Fatal("initial send")
	}
	// WebKit fell from 524420 to 377534 bps. Replay 20 fps at 480 kbps
	// for two seconds. The previous 200 ms bucket discarded the credit
	// needed to finish frames while the estimate was recovering.
	for _, rate := range []int64{524420, 377534} {
		f.remb, f.rembUntil = rate, now.Add(10*time.Second)
		p.adapt()
	}
	for frame := 1; frame <= 40; frame++ {
		for packet := 0; packet < 3; packet++ {
			if !f.bandwidth.take(1000, now.Add(time.Duration(frame)*50*time.Millisecond)) {
				t.Fatalf("partial frame %d packet %d", frame, packet)
			}
		}
	}
	// Sustained oversupply still has to exhaust the receiver budget.
	for i := 0; f.bandwidth.take(1000, now.Add(2*time.Second)); i++ {
		if i >= 29 {
			t.Fatal("unbounded credit")
		}
	}
	f.maxBitrate = 64000
	p.adapt()
	if f.bandwidth.take(4801, now.Add(3*time.Second)) {
		t.Fatal("lowered subscription limit retained old burst credit")
	}
}
