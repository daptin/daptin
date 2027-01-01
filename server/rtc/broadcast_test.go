package rtc

import (
	"errors"
	"strings"
	"testing"

	"github.com/artpar/api2go/v2"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

func broadcastOfferFixture(t *testing.T, playback bool) string {
	t.Helper()
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{BundlePolicy: webrtc.BundlePolicyMaxBundle})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	if playback {
		_, err = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	} else {
		track, e := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "camera", "broadcast")
		if e != nil {
			t.Fatal(e)
		}
		_, err = pc.AddTrack(track)
	}
	if err != nil {
		t.Fatal(err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	return offer.SDP
}
func TestRTCBroadcastOffersPinMediaIdentityAndDirection(t *testing.T) {
	offer := broadcastOfferFixture(t, false)
	parsed, err := parseBroadcastOffer(offer, "whip")
	if err != nil || len(parsed.tracks) != 1 || parsed.tracks[0].ID != "camera" {
		t.Fatalf("WHIP offer: %+v %v", parsed, err)
	}
	for _, text := range []string{strings.ReplaceAll(offer, "a=sendrecv", "a=recvonly"), strings.ReplaceAll(offer, "VP8/90000", "H264/90000"), strings.ReplaceAll(offer, "a=group:BUNDLE", "a=group:LS"), strings.ReplaceAll(offer, "a=msid:broadcast camera", "a=msid:- camera"), "not SDP"} {
		if _, err := parseBroadcastOffer(text, "whip"); err == nil {
			t.Fatal("unsupported WHIP offer admitted")
		}
	}
	if _, err := parseBroadcastOffer(broadcastOfferFixture(t, true), "whep"); err != nil {
		t.Fatal(err)
	}
}
func TestRTCBroadcastFragmentsAreGenerationBoundAndNeverRenegotiate(t *testing.T) {
	b := broadcastPeer{mid: "0", kind: "video", ufrag: "current", password: "secret"}
	fragment := "m=video 9 UDP/TLS/RTP/SAVPF 96\r\na=mid:0\r\na=ice-ufrag:current\r\na=ice-pwd:secret\r\na=end-of-candidates\r\n"
	values, err := b.fragment(fragment)
	if err != nil || len(values) != 1 {
		t.Fatalf("trickle: %+v %v", values, err)
	}
	for _, text := range []string{strings.ReplaceAll(fragment, "mid:0", "mid:1"), fragment + "a=sendonly\r\n", fragment + "a=msid:other source\r\n", strings.ReplaceAll(fragment, "m=video", "m=audio"), "invalid"} {
		if _, err := b.fragment(text); err == nil {
			t.Fatal("fragment changed media or identity")
		}
	}
	_, err = b.fragment(strings.ReplaceAll(fragment, "ufrag:current", "ufrag:restart"))
	var typed api2go.HTTPError
	if !errors.As(err, &typed) || typed.Status() != 422 {
		t.Fatalf("unsupported restart: %v", err)
	}
}
func TestRTCRecordingKeyframesAndContainerBounds(t *testing.T) {
	packet := &rtp.Packet{Payload: []byte{0x10, 0, 0, 0, 0x9d, 1, 0x2a, 32, 0, 32, 0}}
	w, h, ok := recordingKeyframe(packet)
	if !ok || w != 32 || h != 32 {
		t.Fatal("valid VP8 keyframe header rejected")
	}
	packet.Payload[1] = 1
	if _, _, ok := recordingKeyframe(packet); ok {
		t.Fatal("delta frame started a recording")
	}
	buffer := &recordingBuffer{}
	if _, err := buffer.Write(make([]byte, 4<<20)); err != nil {
		t.Fatal(err)
	}
	if _, err := buffer.Write([]byte{1}); err == nil {
		t.Fatal("unbounded recording sink")
	}
}
