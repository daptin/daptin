package rtc

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/daptin/daptin/server/resource"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

func egressFixture(t *testing.T, budget int64) (interceptor.RTPWriter, *forwarder, *peer, *int) {
	t.Helper()
	sourceCtx, sourceCancel := context.WithCancel(context.Background())
	viewerCtx, viewerCancel := context.WithCancel(context.Background())
	t.Cleanup(sourceCancel)
	t.Cleanup(viewerCancel)
	s := &Service{config: DefaultConfig(), store: resource.NewRTCService(nil, false, 0, 0, 0), writers: map[string]*forwarder{}, peers: map[string]*peer{}}
	source := &peer{service: s, ctx: sourceCtx, cancel: sourceCancel, validUntil: time.Now().Add(time.Minute), publications: map[string]resource.RTCStream{"camera": {Reference: "stream", State: "published"}}}
	viewer := &peer{ackRevision: 1, service: s, ctx: viewerCtx, cancel: viewerCancel, validUntil: time.Now().Add(time.Minute), session: resource.RTCSession{MaxBytes: budget}}
	f := &forwarder{boundRevision: 1, viewer: viewer, ctx: viewerCtx, stream: resource.RTCStream{Reference: "stream", Session: "publisher", Track: "camera", State: "published"}, validUntil: time.Now().Add(time.Minute), bandwidth: rtpBudget{limit: 8000000}}
	s.peers["publisher"], s.writers["sender"] = source, f
	writes := new(int)
	engine, _ := (egressFactory{s: s}).NewInterceptor("pc")
	writer := engine.BindLocalStream(&interceptor.StreamInfo{ID: "sender"}, interceptor.RTPWriterFunc(func(_ *rtp.Header, payload []byte, _ interceptor.Attributes) (int, error) {
		*writes++
		return len(payload), nil
	}))
	return writer, f, source, writes
}

func TestSFUEgressRepeatWritesCannotBypassSessionBudget(t *testing.T) {
	writer, f, source, writes := egressFixture(t, 3)
	header := &rtp.Header{SequenceNumber: 7}
	if n, err := writer.Write(header, []byte{1, 2}, nil); err != nil || n != 2 {
		t.Fatal("admitted send failed")
	}
	// Pion's NACK responder invokes this same inner writer with the saved packet.
	if _, err := writer.Write(header, []byte{1, 2}, nil); err == nil {
		t.Fatal("retransmission bypassed the session budget")
	}
	if *writes != 1 || f.viewer.bytes != 2 || f.viewer.ctx.Err() == nil || source.ctx.Err() != nil {
		t.Fatal("egress limit affected the wrong account or reached SRTP")
	}
}

func TestSFUEgressRechecksLeasesForRetransmissions(t *testing.T) {
	for _, revocation := range []string{"subscription", "publisher", "mute", "unbind"} {
		t.Run(revocation, func(t *testing.T) {
			writer, f, source, writes := egressFixture(t, 1024)
			if _, err := writer.Write(&rtp.Header{}, []byte{1}, nil); err != nil {
				t.Fatal(err)
			}
			switch revocation {
			case "subscription":
				f.validUntil = time.Now().Add(-time.Second)
			case "publisher":
				source.validUntil = time.Now().Add(-time.Second)
			case "mute":
				source.publications["camera"] = resource.RTCStream{Reference: "stream", State: "muted"}
			case "unbind":
				delete(f.viewer.service.writers, "sender")
			}
			if _, err := writer.Write(&rtp.Header{}, []byte{1}, nil); err != nil {
				t.Fatal(err)
			}
			if *writes != 1 || f.viewer.bytes != 1 {
				t.Fatal("cached RTP reached SRTP after its grant ended")
			}
		})
	}
}

func TestSFUReceiverFeedbackExcludesLocallyLimitedPackets(t *testing.T) {
	writer, f, _, writes := egressFixture(t, 1<<20)
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8}, "camera", "publisher")
	if err != nil {
		t.Fatal(err)
	}
	f.sender, err = pc.AddTrack(track)
	if err != nil {
		t.Fatal(err)
	}
	f.stream.Kind = "video"
	f.maxBitrate = 64000
	p := f.viewer
	p.service.config.EgressBPS = 100000000
	p.forwarders = map[string]*forwarder{"video": f}
	p.adapt()
	ssrc := uint32(f.sender.GetParameters().Encodings[0].SSRC)
	send := func(seq uint16) {
		t.Helper()
		if _, err := writer.Write(&rtp.Header{SSRC: ssrc, SequenceNumber: seq}, make([]byte, 1200), nil); err != nil {
			t.Fatal(err)
		}
	}
	for seq := uint16(100); seq < 110; seq++ {
		send(seq)
	}
	f.bandwidth.updated = time.Now().Add(-time.Second)
	send(110)
	lost := 11 - *writes
	if lost == 0 {
		t.Fatal("fixture did not exercise local rate limiting")
	}
	f.feedbackBudget(&rtcp.ReceiverReport{Reports: []rtcp.ReceptionReport{{SSRC: ssrc, LastSequenceNumber: 110, FractionLost: uint8(256 * lost / 11)}}})
	if p.estimate != p.service.config.EgressBPS {
		t.Fatalf("local drops became network congestion: estimate=%d, sent=%d, locally lost=%d", p.estimate, *writes, lost)
	}
	// Fresh packets that reached the wire but were lost on the network must still
	// reduce the estimate. Local ceilings never exempt real feedback or usage.
	f.bandwidth.limit = 8000000
	f.bandwidth.updated = time.Time{}
	for seq := uint16(111); seq <= 120; seq++ {
		send(seq)
	}
	p.lossAt = time.Now().Add(-time.Second)
	f.feedbackBudget(&rtcp.ReceiverReport{Reports: []rtcp.ReceptionReport{{SSRC: ssrc, LastSequenceNumber: 120, FractionLost: 51}}})
	if p.estimate != 80000000 {
		t.Fatalf("real network loss did not reduce budget: %d", p.estimate)
	}
	p.lossAt = time.Now().Add(-time.Second)
	f.feedbackBudget(&rtcp.ReceiverReport{Reports: []rtcp.ReceptionReport{{SSRC: ssrc, LastSequenceNumber: 120, FractionLost: 51}}})
	if p.estimate != 80000000 {
		t.Fatal("duplicate feedback reduced budget again")
	}
}

func TestSFUEgressNACKCannotResurrectLocallyRejectedPacket(t *testing.T) {
	writer, f, _, writes := egressFixture(t, 1<<20)
	f.bandwidth.limit = 64000
	send := func(sequence uint16) {
		t.Helper()
		if _, err := writer.Write(&rtp.Header{SequenceNumber: sequence}, make([]byte, 1200), nil); err != nil {
			t.Fatal(err)
		}
	}
	for seq := uint16(0); seq < 5; seq++ {
		send(seq)
	}
	if *writes != 4 {
		t.Fatal("local ceiling not exercised")
	}
	f.bandwidth.updated = time.Time{}
	send(4)
	if *writes != 4 || f.viewer.bytes != 4800 {
		t.Fatal("SDK retry sent or metered a locally rejected original")
	}
	send(5)
	if *writes != 5 || f.viewer.bytes != 6000 {
		t.Fatal("fresh admitted packet did not use the restored budget")
	}
}

func TestVideoREMBDoesNotPayForUnreportedAudio(t *testing.T) {
	_, video, _, _ := egressFixture(t, 1<<20)
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8}, "camera", "publisher")
	if err != nil {
		t.Fatal(err)
	}
	video.sender, err = pc.AddTrack(track)
	if err != nil {
		t.Fatal(err)
	}
	ssrc := uint32(video.sender.GetParameters().Encodings[0].SSRC)
	video.stream.Kind = "video"
	video.maxBitrate = 2000000
	p := video.viewer
	audio := &forwarder{viewer: p, stream: resource.RTCStream{Kind: "audio"}, maxBitrate: 64000}
	p.forwarders = map[string]*forwarder{"camera": video, "mic": audio}
	p.adapt()
	for _, rate := range []int64{473734, 365892, 64000} {
		video.feedbackBudget(&rtcp.ReceiverEstimatedMaximumBitrate{Bitrate: float32(rate), SSRCs: []uint32{ssrc}})
		if video.bandwidth.limit != rate || audio.bandwidth.limit != 64000 {
			t.Fatalf("video-only REMB %d left video=%d audio=%d", rate, video.bandwidth.limit, audio.bandwidth.limit)
		}
	}
	video.feedbackBudget(&rtcp.ReceiverEstimatedMaximumBitrate{Bitrate: 8000000, SSRCs: []uint32{ssrc + 1}})
	if video.bandwidth.limit != 64000 {
		t.Fatal("unrelated feedback changed video")
	}
	// WebKit kept reporting positive estimates below the feedback floor.
	// They must refresh the lease instead of restoring full rate after 10s.
	for _, rate := range []float32{17916, 9130, 31999, 32000} {
		video.rembUntil = time.Now().Add(-time.Second)
		video.feedbackBudget(&rtcp.ReceiverEstimatedMaximumBitrate{Bitrate: rate, SSRCs: []uint32{ssrc}})
		if !video.rembUntil.After(time.Now()) || video.remb != 32000 || video.bandwidth.limit != 32000 || audio.bandwidth.limit != 64000 {
			t.Fatalf("low video REMB %v did not maintain the feedback floor", rate)
		}
	}
	until := video.rembUntil
	for _, rate := range []float32{0, -1, float32(math.NaN()), float32(math.Inf(1))} {
		video.feedbackBudget(&rtcp.ReceiverEstimatedMaximumBitrate{Bitrate: rate, SSRCs: []uint32{ssrc}})
		if video.rembUntil != until || video.remb != 32000 {
			t.Fatalf("invalid feedback %v refreshed the estimate", rate)
		}
	}
	// The floor is specific to a single-layer video estimate. It must not
	// refresh another source or turn a low shared estimate into a video cap.
	video.feedbackBudget(&rtcp.ReceiverEstimatedMaximumBitrate{Bitrate: 9130, SSRCs: []uint32{ssrc + 1}})
	video.feedbackBudget(&rtcp.ReceiverEstimatedMaximumBitrate{Bitrate: 9130, SSRCs: []uint32{ssrc, ssrc + 1}})
	video.stream.Encodings = []resource.RTCEncoding{{RID: "low", Bitrate: 64000}}
	video.feedbackBudget(&rtcp.ReceiverEstimatedMaximumBitrate{Bitrate: 9130, SSRCs: []uint32{ssrc}})
	video.stream.Encodings = nil
	if video.rembUntil != until || p.estimate != 0 {
		t.Fatal("unrelated or shared low report changed feedback")
	}
	video.rembUntil = time.Now().Add(-time.Second)
	p.adapt()
	if video.bandwidth.limit != video.maxBitrate || video.bandwidth.carryBytes != 0 {
		t.Fatal("expired feedback still constrained video")
	}
	video.feedbackBudget(&rtcp.ReceiverEstimatedMaximumBitrate{Bitrate: 8000000, SSRCs: []uint32{ssrc}})
	if video.bandwidth.limit != video.maxBitrate {
		t.Fatal("receiver estimate bypassed subscription limit")
	}
	p.service.config.EgressBPS = 128000
	p.adapt()
	if video.bandwidth.limit != 64000 || p.bandwidth.limit != 128000 {
		t.Fatal("video-only feedback bypassed shared egress ceiling")
	}
	video.feedbackBudget(&rtcp.ReceiverEstimatedMaximumBitrate{Bitrate: 96000, SSRCs: []uint32{ssrc, ssrc + 1}})
	if p.bandwidth.limit != 96000 || video.bandwidth.limit != 32000 || audio.bandwidth.limit != 64000 {
		t.Fatal("shared feedback did not reserve audio")
	}
}

func TestSFUAnswerAppliedGatesOnlyNewBindings(t *testing.T) {
	writer, f, _, writes := egressFixture(t, 100)
	viewer := f.viewer
	viewer.revision = 2
	f.boundRevision = 2
	header := &rtp.Header{SequenceNumber: 3}
	if viewer.applyAnswer(1) || viewer.applyAnswer(3) {
		t.Fatal("accepted stale or future answer acknowledgement")
	}
	if n, err := writer.Write(header, []byte{1}, nil); err != nil || n != 0 || *writes != 0 || viewer.bytes != 0 {
		t.Fatal("unacknowledged RTP reached SRTP or charged the viewer")
	}
	if !viewer.applyAnswer(2) || viewer.applyAnswer(2) {
		t.Fatal("current answer must be acknowledged exactly once")
	}
	viewer.revision = 3
	if n, err := writer.Write(header, []byte{1}, nil); err != nil || n != 1 || *writes != 1 || viewer.bytes != 1 {
		t.Fatal("renegotiation interrupted an existing track")
	}
	f.boundRevision = 3
	if n, err := writer.Write(header, []byte{1}, nil); err != nil || n != 0 || *writes != 1 || viewer.bytes != 1 {
		t.Fatal("prior acknowledgement released a rebound sender")
	}
	if !viewer.applyAnswer(3) || !f.readyLocked(time.Now()) {
		t.Fatal("latest answer did not release the rebound sender")
	}
	f.boundRevision = 0
	if f.readyLocked(time.Now()) {
		t.Fatal("unbound sender accepted media")
	}
}
