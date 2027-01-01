package rtc

import (
	"context"
	"testing"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

func TestRTCCaptureRejectsMalformedAndOversizedFrames(t *testing.T) {
	for _, input := range [][]byte{nil, []byte("bad"), make([]byte, 5<<20)} {
		if _, err := snapshotJPEG(input); err == nil {
			t.Fatal("invalid VP8 accepted")
		}
	}
}
func TestRTCCaptureTapDoesNotBlockOrSharePacketMemory(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tap := &mediaTap{kind: webrtc.RTPCodecTypeVideo, packets: make(chan *rtp.Packet, 1), failed: make(chan error, 1)}
	p := &peer{ctx: ctx, cancel: cancel, taps: map[*mediaTap]bool{tap: true}}
	packet := &rtp.Packet{Payload: []byte{1, 2, 3}}
	p.publishMedia("", webrtc.RTPCodecTypeVideo, packet)
	packet.Payload[0] = 9
	if copy := <-tap.packets; copy.Payload[0] != 1 {
		t.Fatal("capture shared forwarding buffer")
	}
	p.publishMedia("", webrtc.RTPCodecTypeVideo, packet)
	p.publishMedia("", webrtc.RTPCodecTypeVideo, packet)
	select {
	case <-tap.failed:
	default:
		t.Fatal("slow capture was not detached")
	}
	if len(p.taps) != 0 {
		t.Fatal("slow consumer retained")
	}
}
