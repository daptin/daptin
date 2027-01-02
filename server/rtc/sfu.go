package rtc

import (
	"context"
	"errors"
	"time"

	"github.com/daptin/daptin/server/resource"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// A forwarder is a bounded runtime consumer of an admitted publication. It
// contains no membership authority; its lease is renewed from resource grants.
type admittedPacket struct {
	packet  *rtp.Packet
	expires time.Time
	rid     string
}

type forwarder struct {
	viewer                         *peer
	stream                         resource.RTCStream
	track                          *webrtc.TrackLocalStaticRTP
	sender                         *webrtc.RTPSender
	packets                        chan admittedPacket
	ctx                            context.Context
	cancel                         context.CancelFunc
	validUntil                     time.Time // protected by viewer.mu
	boundRevision                  int       // protected by viewer.mu
	maxBitrate                     int64
	maxRID, wanted, selected       string
	paused                         bool
	bandwidth                      rtpBudget
	remb                           int64 // single-SSRC receiver estimate, protected by viewer.mu
	rembUntil                      time.Time
	loss                           rtpLossWindow // protected by viewer.mu
	translated                     bool
	sequence, sequenceOffset       uint16
	timestampOffset, lastTimestamp uint32
	lastPacket                     time.Time
}

// Called with viewer.mu held. WHEP uses a single HTTP offer before ICE
// connects. WebSocket subscriptions can bind on an already live transport.
func (f *forwarder) readyLocked(now time.Time) bool {
	return now.Before(f.validUntil) && f.stream.State == "published" &&
		(f.viewer.broadcast != nil || (f.boundRevision > 0 && f.boundRevision <= f.viewer.ackRevision))
}

func (p *peer) syncStreams(ctx context.Context) error {
	leaseUntil := time.Now().Add(3 * time.Second)
	publications, subscriptions, err := p.service.store.StreamView(ctx, p.session.Reference, p.session.User)
	if err != nil {
		return err
	}
	return p.applyStreams(ctx, publications, subscriptions, leaseUntil)
}

func (p *peer) applyStreams(ctx context.Context, publications []resource.RTCStream, subscriptions []resource.RTCSubscription, leaseUntil time.Time) error {
	if p.broadcast != nil && p.broadcast.protocol == "whep" && (len(subscriptions) != 1 || subscriptions[0].Stream.Reference != p.broadcast.source) {
		p.stop("broadcast_source_unavailable")
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	p.negotiation.Lock()
	defer p.negotiation.Unlock()
	p.mu.Lock()
	p.publications = map[string]resource.RTCStream{}
	for _, stream := range publications {
		p.publications[stream.Track] = stream
	}
	if p.pc == nil || p.closing || p.ctx.Err() != nil {
		p.mu.Unlock()
		return nil
	}
	if p.forwarders == nil {
		p.forwarders = map[string]*forwarder{}
	}
	desired := map[string]resource.RTCSubscription{}
	for _, sub := range subscriptions {
		desired[sub.Reference] = sub
	}
	remove := []*forwarder{}
	for id, forward := range p.forwarders {
		sub, exists := desired[id]
		stream := sub.Stream
		if !exists || stream.Session != forward.stream.Session || stream.Track != forward.stream.Track || stream.Kind != forward.stream.Kind {
			delete(p.forwarders, id)
			remove = append(remove, forward)
		} else {
			forward.validUntil = leaseUntil
			forward.stream.State = stream.State
			forward.maxBitrate, forward.maxRID = sub.MaxBitrate, sub.MaxRID
			delete(desired, id)
		}
	}
	p.mu.Unlock()
	changed := len(remove) > 0
	for _, forward := range remove {
		forward.cancel()
		p.service.removeForwarder(forward)
		if err := p.pc.RemoveTrack(forward.sender); err != nil && !errors.Is(err, webrtc.ErrConnectionClosed) {
			return err
		}
	}
	for id, sub := range desired {
		stream := sub.Stream
		mime, rate, channels := webrtc.MimeTypeVP8, uint32(90000), uint16(0)
		if stream.Kind == "audio" {
			mime, rate, channels = webrtc.MimeTypeOpus, 48000, 2
		}
		track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: mime, ClockRate: rate, Channels: channels}, stream.Reference, stream.Session)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithCancel(p.ctx)
		forward := &forwarder{viewer: p, stream: stream, track: track, packets: make(chan admittedPacket, 96), ctx: ctx, cancel: cancel, validUntil: leaseUntil, maxBitrate: sub.MaxBitrate, maxRID: sub.MaxRID}
		var sender *webrtc.RTPSender
		local := &sfuTrack{TrackLocalStaticRTP: track, forward: forward}
		if p.broadcast != nil && p.broadcast.protocol == "whep" {
			var transceiver *webrtc.RTPTransceiver
			transceiver, err = p.pc.AddTransceiverFromTrack(local, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
			if err == nil {
				sender = transceiver.Sender()
			}
		} else {
			sender, err = p.pc.AddTrack(local)
		}
		if err != nil {
			cancel()
			return err
		}
		forward.sender = sender

		p.mu.Lock()
		p.forwarders[id] = forward
		p.mu.Unlock()
		p.service.mu.Lock()
		if p.service.routes == nil {
			p.service.routes = map[string]map[*forwarder]bool{}
		}
		if p.service.routes[stream.Reference] == nil {
			p.service.routes[stream.Reference] = map[*forwarder]bool{}
		}
		p.service.routes[stream.Reference][forward] = true
		p.service.mu.Unlock()
		p.worker(func() { forward.write() })
		p.worker(func() { forward.feedback() })
		changed = true
	}
	p.adapt()
	if changed {
		p.mu.Lock()
		revision := p.revision
		p.mu.Unlock()
		if revision > 0 {
			p.send(Message{Version: 1, Type: "negotiate"})
		}
	}
	return nil
}

func (s *Service) removeForwarder(forward *forwarder) {
	s.mu.Lock()
	defer s.mu.Unlock()
	routes := s.routes[forward.stream.Reference]
	delete(routes, forward)
	if len(routes) == 0 {
		delete(s.routes, forward.stream.Reference)
	}
}
func (p *peer) closeForwarders() {
	p.mu.Lock()
	forwards := []*forwarder{}
	for _, f := range p.forwarders {
		forwards = append(forwards, f)
	}
	p.forwarders = nil
	p.mu.Unlock()
	for _, f := range forwards {
		f.cancel()
		p.service.removeForwarder(f)
	}
}

func (p *peer) forward(track, rid string, kind webrtc.RTPCodecType, packet *rtp.Packet) {
	p.mu.Lock()
	stream, allowed := p.publications[track]
	valid := time.Now().Before(p.validUntil)
	expires := p.validUntil
	pc := p.pc
	report := pc != nil && kind == webrtc.RTPCodecTypeVideo && len(stream.Encodings) == 0 && time.Since(p.lastREMB) >= 200*time.Millisecond
	p.mu.Unlock()
	if !allowed || stream.State != "published" || stream.Kind != kind.String() || !valid {
		return
	}
	rids := make([]string, len(stream.Encodings))
	for i, encoding := range stream.Encodings {
		rids[i] = encoding.RID
	}
	if !encodingAllowed(stream.Kind, rids, rid) {
		return
	}
	if !p.consume(len(packet.Payload)) {
		return
	}
	if len(stream.Encodings) == 0 || rid == stream.Encodings[0].RID {
		p.publishMedia(track, kind, packet)
	}
	p.service.mu.Lock()
	routes := make([]*forwarder, 0, len(p.service.routes[stream.Reference]))
	for f := range p.service.routes[stream.Reference] {
		routes = append(routes, f)
	}
	p.service.mu.Unlock()
	var demand int64
	for _, f := range routes {
		f.viewer.mu.Lock()
		now := time.Now()
		valid := f.readyLocked(now)
		if len(f.stream.Encodings) > 0 {
			valid = valid && !f.paused && (rid == f.wanted || rid == f.selected)
		}
		if report && valid && f.ctx.Err() == nil && now.Before(f.viewer.validUntil) {
			if now.Before(f.rembUntil) {
				demand = max(demand, f.remb)
			} else {
				// A viewer without fresh feedback must not be throttled by another.
				demand = p.service.config.EgressBPS
			}
		}
		f.viewer.mu.Unlock()
		if !valid || f.ctx.Err() != nil {
			continue
		}
		select {
		case f.packets <- admittedPacket{packet: packet.Clone(), expires: expires, rid: rid}:
		default:
			f.viewer.stop("slow_subscriber")
		}
	}
	if report {
		if rate := p.publisherBitrate(stream, demand, time.Now()); rate > 0 {
			_ = pc.WriteRTCP([]rtcp.Packet{&rtcp.ReceiverEstimatedMaximumBitrate{Bitrate: float32(rate), SSRCs: []uint32{packet.SSRC}}})
		}
	}
}

// A single-layer source must slow down before the egress bucket empties.
// Only the highest fresh receiver demand may constrain the shared encoder.
// Release our previous cap when the last receiver leaves or a tap starts.
func (p *peer) publisherBitrate(stream resource.RTCStream, demand int64, now time.Time) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	current := p.publications[stream.Track]
	if current.Reference != stream.Reference || current.State != "published" || !now.Before(p.validUntil) ||
		p.ctx.Err() != nil || now.Sub(p.lastREMB) < 200*time.Millisecond {
		return 0
	}
	// Some senders apply REMB to the whole connection.
	for _, other := range p.publications {
		if other.Kind == "video" && other.Reference != stream.Reference && other.State == "published" {
			demand = 0
			break
		}
	}
	if demand <= 0 || demand >= p.service.config.EgressBPS || len(p.taps) > 0 {
		if p.lastREMB.IsZero() {
			return 0
		}
		p.lastREMB = time.Time{}
		return p.service.config.EgressBPS
	}
	p.lastREMB = now
	return demand
}

func (f *forwarder) write() {
	for {
		select {
		case <-f.ctx.Done():
			return
		case admitted := <-f.packets:
			packet := admitted.packet
			f.viewer.mu.Lock()
			if delay := f.pacingDelay(len(packet.Payload), time.Now()); delay > 0 {
				f.viewer.mu.Unlock()
				timer := time.NewTimer(delay)
				select {
				case <-f.ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				f.viewer.mu.Lock()
			}
			valid := f.readyLocked(time.Now())
			f.viewer.mu.Unlock()
			if !valid || time.Now().After(admitted.expires) || f.ctx.Err() != nil {
				continue
			}
			if !f.translate(packet, admitted.rid) {
				continue
			}
			// Pion rewrites payload type and SSRC for this negotiated sender. RTP
			// extension IDs belong to the source transport; do not copy them across.
			packet.CSRC = nil
			packet.Extension = false
			packet.Extensions = nil
			packet.ExtensionProfile = 0
			if err := f.track.WriteRTP(packet); err != nil && !errors.Is(err, webrtc.ErrConnectionClosed) {
				f.viewer.stop("subscriber_write")
				return
			}
		}
	}
}
func (f *forwarder) feedback() {
	// Stop wakes ReadRTCP when a subscription is removed, even if no new offer
	// arrives. Default Pion interceptors own the bounded NACK retransmit cache.
	stop := context.AfterFunc(f.ctx, func() { _ = f.sender.Stop() })
	defer stop()
	for {
		packets, _, err := f.sender.ReadRTCP()
		if err != nil {
			return
		}
		for _, packet := range packets {
			f.feedbackBudget(packet)
			switch packet.(type) {
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				f.viewer.service.mu.Lock()
				publisher := f.viewer.service.peers[f.stream.Session]
				f.viewer.service.mu.Unlock()
				if publisher == nil {
					continue
				}
				f.viewer.mu.Lock()
				rid := f.selected
				f.viewer.mu.Unlock()
				publisher.requestKeyframeRID(f.stream.Track, rid)
			}
		}
	}
}

func (p *peer) requestKeyframe(id string) { p.requestKeyframeRID(id, "") }
func (p *peer) requestKeyframeRID(id, rid string) {
	p.mu.Lock()
	publication, allowed := p.publications[id]
	key := remoteTrackKey(id, rid)
	track := p.remoteTracks[key]
	pc := p.pc
	if p.lastPLI == nil {
		p.lastPLI = map[string]time.Time{}
	}
	valid := allowed && publication.State == "published" && time.Now().Before(p.validUntil) && time.Since(p.lastPLI[key]) >= time.Second
	if valid {
		p.lastPLI[key] = time.Now()
	}
	p.mu.Unlock()
	if valid && track != nil && pc != nil {
		_ = pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(track.SSRC())}})
	}
}
