package rtc

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/daptin/daptin/server/resource"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

func TestSFUSlowViewerIsIsolatedAndPacketsOwnTheirMemory(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &Service{store: resource.NewRTCService(nil, false, 0, 0, 0), routes: map[string]map[*forwarder]bool{}}
	source := &peer{service: s, ctx: ctx, cancel: cancel, session: resource.RTCSession{MaxBytes: 1024}, validUntil: time.Now().Add(time.Second), publications: map[string]resource.RTCStream{"camera": {Reference: "stream", Kind: "video", State: "published"}}}
	viewer := func(size int) *forwarder {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		p := &peer{ackRevision: 1, ctx: ctx, cancel: cancel, validUntil: time.Now().Add(time.Second)}
		return &forwarder{boundRevision: 1, viewer: p, ctx: ctx, cancel: cancel, stream: resource.RTCStream{State: "published"}, validUntil: time.Now().Add(time.Second), packets: make(chan admittedPacket, size)}
	}
	slow, healthy := viewer(1), viewer(4)
	s.routes["stream"] = map[*forwarder]bool{slow: true, healthy: true}
	packet := &rtp.Packet{Payload: []byte{1, 2, 3}}
	source.forward("camera", "", webrtc.RTPCodecTypeVideo, packet)
	source.forward("camera", "", webrtc.RTPCodecTypeVideo, packet)
	packet.Payload[0] = 9
	if slow.ctx.Err() == nil || healthy.ctx.Err() != nil || source.ctx.Err() != nil {
		t.Fatal("slow subscriber blocked publisher or another viewer")
	}
	if len(healthy.packets) != 2 || (<-healthy.packets).packet.Payload[0] != 1 {
		t.Fatal("fanout reused publisher packet memory")
	}
	if source.bytes != 6 {
		t.Fatalf("ingress was charged per subscriber: %d", source.bytes)
	}
	healthy.validUntil = time.Now().Add(-time.Second)
	before := len(healthy.packets)
	source.forward("camera", "", webrtc.RTPCodecTypeVideo, packet)
	if len(healthy.packets) != before {
		t.Fatal("expired viewer lease accepted RTP")
	}
}

func TestSFUQueuedPacketsCannotOutlivePublisherAuthorization(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	p := &peer{ackRevision: 1, ctx: ctx, cancel: cancel, session: resource.RTCSession{MaxBytes: 1024}, validUntil: time.Now().Add(time.Second)}
	f := &forwarder{boundRevision: 1, viewer: p, ctx: ctx, cancel: cancel, validUntil: time.Now().Add(time.Second), stream: resource.RTCStream{State: "published"}, packets: make(chan admittedPacket, 1)}
	f.packets <- admittedPacket{packet: &rtp.Packet{Payload: []byte{1}}, expires: time.Now().Add(-time.Second)}
	f.write() // An expired packet must not reach the deliberately absent sender.
	if p.bytes != 0 {
		t.Fatal("expired queued media was transmitted or metered")
	}
}

// This measures packet dispatch and allocation, not complete SRTP/network or
// conference capacity. Socket writes and inference are deliberately excluded.
func BenchmarkSFUFanout(b *testing.B) {
	for _, fanout := range []int{1, 8, 32} {
		b.Run(fmt.Sprintf("viewers_%d", fanout), func(b *testing.B) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s := &Service{store: resource.NewRTCService(nil, false, 0, 0, 0), routes: map[string]map[*forwarder]bool{"stream": {}}}
			source := &peer{service: s, ctx: ctx, cancel: cancel, session: resource.RTCSession{MaxBytes: 1 << 60}, validUntil: time.Now().Add(time.Hour), publications: map[string]resource.RTCStream{"camera": {Reference: "stream", Kind: "video", State: "published"}}}
			forwards := []*forwarder{}
			for i := 0; i < fanout; i++ {
				viewer := &peer{ackRevision: 1, ctx: ctx, cancel: cancel}
				f := &forwarder{boundRevision: 1, viewer: viewer, ctx: ctx, stream: resource.RTCStream{State: "published"}, validUntil: time.Now().Add(time.Hour), packets: make(chan admittedPacket, 1)}
				forwards = append(forwards, f)
				s.routes["stream"][f] = true
			}
			packet := &rtp.Packet{Payload: make([]byte, 1200)}
			b.ReportAllocs()
			b.SetBytes(int64(1200 * fanout))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				source.forward("camera", "", webrtc.RTPCodecTypeVideo, packet)
				for _, f := range forwards {
					<-f.packets
				}
			}
		})
	}
}

func TestCameraFeedbackReleaseAndFencing(t *testing.T) {
	now := time.Now()
	stream := resource.RTCStream{Reference: "one", Track: "camera", Kind: "video", State: "published"}
	p := &peer{ctx: context.Background(), service: &Service{config: DefaultConfig()}, publications: map[string]resource.RTCStream{"camera": stream}, validUntil: now.Add(time.Minute)}
	if got := p.publisherBitrate(stream, 500000, now); got != 500000 {
		t.Fatalf("missing feedback: %d", got)
	}
	if got := p.publisherBitrate(stream, 400000, now.Add(time.Millisecond)); got != 0 {
		t.Fatal("feedback was not bounded")
	}
	p.taps = map[*mediaTap]bool{new(mediaTap): true}
	if got := p.publisherBitrate(stream, 400000, now.Add(time.Second)); got != p.service.config.EgressBPS {
		t.Fatal("capture retained viewer feedback")
	}
	p.taps = nil
	p.publications["screen"] = resource.RTCStream{Reference: "two", Kind: "video", State: "published"}
	if p.publisherBitrate(stream, 500000, now.Add(2*time.Second)) != 0 {
		t.Fatal("viewer constrained unrelated source")
	}
	delete(p.publications, "screen")
	if p.publisherBitrate(stream, 500000, now.Add(3*time.Second)) != 500000 {
		t.Fatal("failed to resume")
	}
	if p.publisherBitrate(stream, 0, now.Add(4*time.Second)) != p.service.config.EgressBPS {
		t.Fatal("stale cap after departure")
	}
	if p.publisherBitrate(stream, 500000, p.validUntil) != 0 {
		t.Fatal("expired publisher accepted feedback")
	}
	delete(p.publications, "camera")
	if p.publisherBitrate(stream, 500000, now.Add(5*time.Second)) != 0 {
		t.Fatal("removed publication accepted feedback")
	}
}
