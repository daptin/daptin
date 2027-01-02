package rtc

import (
	"math"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
)

// A receiver reports sequence gaps, including packets deliberately withheld by
// this SFU. Keep the first egress decision in Pion's bounded NACK window so
// retransmissions cannot turn a local rejection into apparent network loss.
type rtpLossWindow struct {
	attempts          [1024]uint32
	first             uint16
	started, reported bool
	lastReport        uint32
}

const rtpLocallyRejected uint32 = 1 << 17

func (w *rtpLossWindow) observe(sequence uint16, admitted bool) {
	if !w.started && admitted {
		w.first = sequence
		w.started = true
	}
	id := uint32(sequence) + 1
	slot := &w.attempts[int(sequence)%len(w.attempts)]
	if *slot&(rtpLocallyRejected-1) == id {
		return
	}
	*slot = id
	if !admitted {
		*slot |= rtpLocallyRejected
	}
}
func (w *rtpLossWindow) rejected(sequence uint16) bool {
	return w.attempts[int(sequence)%len(w.attempts)] == (uint32(sequence)+1)|rtpLocallyRejected
}
func (w *rtpLossWindow) networkFraction(last uint32, fraction uint8) (uint8, bool) {
	if !w.started {
		return fraction, true
	}
	start := uint32(w.first)
	span := uint32(uint16(uint16(last)-w.first)) + 1
	if w.reported {
		if int32(last-w.lastReport) <= 0 {
			return 0, false
		}
		start = w.lastReport + 1
		span = last - w.lastReport
	}
	w.lastReport = last
	w.reported = true
	// A report outside the retained window cannot be corrected reliably.
	if span > uint32(len(w.attempts)) {
		return fraction, true
	}
	withheld := uint32(0)
	for i := uint32(0); i < span; i++ {
		seq := uint16(start + i)
		// Subtract only a known first-attempt rejection. Missing or overwritten
		// slots remain in the receiver's loss signal; they are never guessed away.
		if w.rejected(seq) {
			withheld++
		}
	}
	if withheld == 0 {
		return fraction, true
	}
	lost := (uint32(fraction)*span + 255) / 256
	if lost <= withheld || withheld == span {
		return 0, true
	}
	return uint8(min(uint32(255), (lost-withheld)*256/(span-withheld))), true
}

type rtpBudget struct {
	limit      int64
	carryBytes int64
	tokens     float64
	updated    time.Time
}

func (b *rtpBudget) take(size int, now time.Time) bool {
	if b.limit <= 0 {
		return false
	}
	burst := math.Max(4800, float64(b.limit)/8/5)
	if b.updated.IsZero() {
		b.tokens = burst
	} else {
		// Preserve only previously earned tokens across an estimate dip.
		// Refill still uses the current, lower receiver rate.
		burst = max(burst, float64(b.carryBytes))
		b.tokens = math.Min(burst, b.tokens+now.Sub(b.updated).Seconds()*float64(b.limit)/8)
	}
	b.updated = now
	if float64(size) > b.tokens {
		return false
	}
	b.tokens -= float64(size)
	return true
}

// A transient receiver estimate can drain the video bucket mid-frame.
// Predict the next send time without reserving tokens. The egress interceptor
// still checks both current limits on every original and retransmission.
func (b *rtpBudget) delay(size int, now time.Time) time.Duration {
	if b.limit <= 0 || b.updated.IsZero() || b.tokens >= float64(size) {
		return 0
	}
	refill := time.Duration(math.Ceil((float64(size) - b.tokens) * 8 * float64(time.Second) / float64(b.limit)))
	return max(0, refill-now.Sub(b.updated))
}

// Caller holds viewer.mu. Only single-layer video lacks a lower encoding
// to select. Leave room in the existing queue for incoming frame bursts.
func (f *forwarder) pacingDelay(size int, now time.Time) time.Duration {
	p := f.viewer
	if f.stream.Kind != "video" || len(f.stream.Encodings) != 0 || (p.bandwidth.limit >= p.service.config.EgressBPS && !now.Before(f.rembUntil)) || f.bandwidth.limit >= f.maxBitrate || len(f.packets) >= cap(f.packets)/2 {
		return 0
	}
	wait := max(p.bandwidth.delay(size, now), f.bandwidth.delay(size, now))
	if wait > 50*time.Millisecond {
		return 0
	}
	return wait
}

func (p *peer) allowRTP(f *forwarder, size int, sequence uint16) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	// Pion caches before this guard. A NACK cannot resurrect a packet that
	// never passed its initial egress budget; those holes remain local loss.
	if f.loss.rejected(sequence) {
		return false
	}
	now := time.Now()
	if p.bandwidth.limit == 0 {
		p.bandwidth.limit = p.service.config.EgressBPS
	}
	admitted := false
	if p.bandwidth.take(size, now) {
		admitted = f.bandwidth.take(size, now)
		if !admitted {
			p.bandwidth.tokens += float64(size)
		}
	}
	f.loss.observe(sequence, admitted)
	return admitted
}
func (p *peer) adapt() {
	p.mu.Lock()
	budget := p.service.config.EgressBPS
	if p.estimate > 0 && time.Since(p.feedbackAt) < 10*time.Second {
		budget = min(budget, p.estimate)
	}
	audio, videos, reserve := int64(0), int64(0), int64(0)
	for _, f := range p.forwarders {
		if f.stream.Kind == "audio" {
			audio++
			reserve += min(int64(64000), f.maxBitrate)
		} else {
			videos++
		}
	}
	p.bandwidth.limit = budget
	share := max(int64(0), budget-reserve)
	if videos > 0 {
		share /= videos
	}
	changes := []*forwarder{}
	now := time.Now()
	for _, f := range p.forwarders {
		limit := min(share, f.maxBitrate)
		if f.stream.Kind == "audio" {
			limit = min(int64(64000), f.maxBitrate, budget/max(int64(1), audio))
		}
		f.bandwidth.carryBytes = 0
		if now.Before(f.rembUntil) {
			if f.stream.Kind == "video" && len(f.stream.Encodings) == 0 && f.remb < limit {
				// Preserve up to one second at the receiver rate, never
				// more than the original 200 ms subscription/share burst.
				f.bandwidth.carryBytes = min(limit/40, f.remb/8)
			}
			limit = min(limit, f.remb)
		}
		f.bandwidth.limit = limit
		if len(f.stream.Encodings) == 0 {
			continue
		}
		wanted := ""
		for _, encoding := range f.stream.Encodings {
			if encoding.Bitrate <= limit {
				wanted = encoding.RID
			}
			if f.maxRID != "" && encoding.RID == f.maxRID {
				break
			}
		}
		f.paused = wanted == ""
		if wanted != f.wanted {
			f.wanted = wanted
			changes = append(changes, f)
		}
	}
	p.mu.Unlock()
	for _, f := range changes {
		p.service.mu.Lock()
		publisher := p.service.peers[f.stream.Session]
		p.service.mu.Unlock()
		if publisher != nil {
			p.mu.Lock()
			rid := f.wanted
			p.mu.Unlock()
			publisher.requestKeyframeRID(f.stream.Track, rid)
		}
	}
}
func (f *forwarder) feedbackBudget(packet rtcp.Packet) {
	p := f.viewer
	parameters := f.sender.GetParameters()
	if len(parameters.Encodings) == 0 {
		return
	}
	ssrc := uint32(parameters.Encodings[0].SSRC)
	p.mu.Lock()
	now := time.Now()
	changed := false
	switch report := packet.(type) {
	case *rtcp.ReceiverEstimatedMaximumBitrate:
		applies := false
		for _, id := range report.SSRCs {
			applies = applies || id == ssrc
		}
		bitrate := float64(report.Bitrate)
		// WebKit can keep reporting a positive estimate below the rate floor.
		// Dropping those reports expires the single-layer encoder cap just
		// when the receiver is most congested. Keep the normal expiry for silence.
		const minREMB = 32000
		if len(report.SSRCs) == 1 && f.stream.Kind == "video" && len(f.stream.Encodings) == 0 && bitrate > 0 {
			bitrate = max(bitrate, minREMB)
		}
		if applies && !math.IsNaN(bitrate) && !math.IsInf(bitrate, 0) && bitrate >= minREMB {
			estimate := int64(math.Min(bitrate, float64(p.service.config.EgressBPS)))
			// A report naming only this sender budgets its own payload.
			// Charging other subscriptions against it a second time can
			// starve video as REMB follows the reduced delivery rate.
			if len(report.SSRCs) == 1 {
				f.remb, f.rembUntil = estimate, now.Add(10*time.Second)
			} else {
				f.rembUntil = time.Time{}
				p.estimate, p.feedbackAt = estimate, now
			}
			changed = true
		}
	case *rtcp.ReceiverReport:
		if now.Sub(p.lossAt) >= time.Second {
			for _, block := range report.Reports {
				if block.SSRC != ssrc {
					continue
				}
				fraction, fresh := f.loss.networkFraction(block.LastSequenceNumber, block.FractionLost)
				if !fresh {
					continue
				}
				limit := p.estimate
				if limit <= 0 {
					limit = p.service.config.EgressBPS
				}
				if fraction >= 26 {
					p.estimate = max(int64(32000), limit*4/5)
					p.lossAt = now
					p.feedbackAt = now
					changed = true
				} else if fraction <= 3 && now.Sub(p.lossAt) >= 5*time.Second {
					p.estimate = min(p.service.config.EgressBPS, limit+max(int64(32000), limit/12))
					p.lossAt = now
					p.feedbackAt = now
					changed = true
				}
			}
		}
	}
	p.mu.Unlock()
	if changed {
		p.adapt()
	}
}
func remoteTrackKey(id, rid string) string {
	if rid == "" {
		return id
	}
	return id + "\x00" + rid
}
func encodingAllowed(streamKind string, encodings []string, rid string) bool {
	if len(encodings) == 0 {
		return rid == ""
	}
	if streamKind != "video" {
		return false
	}
	for _, id := range encodings {
		if id == rid {
			return true
		}
	}
	return false
}
func vp8Keyframe(packet *rtp.Packet) bool {
	var frame codecs.VP8Packet
	_, err := frame.Unmarshal(packet.Payload)
	return err == nil && frame.S == 1 && frame.PID == 0 && len(frame.Payload) > 0 && frame.Payload[0]&1 == 0
}

// Each subscriber keeps one RTP sequence space across keyframe-gated RID
// switches. Removing optional VP8 picture IDs avoids independent encoder IDs
// leaking into that sequence space; Pion still owns SRTP/SSRC and retransmits.
func (f *forwarder) translate(packet *rtp.Packet, rid string) bool {
	if len(f.stream.Encodings) == 0 {
		return true
	}
	f.viewer.mu.Lock()
	defer f.viewer.mu.Unlock()
	if f.paused || rid == "" {
		return false
	}
	now := time.Now()
	if f.selected != rid {
		if f.wanted != rid || !vp8Keyframe(packet) {
			return false
		}
		if f.translated {
			f.sequenceOffset = f.sequence + 1 - packet.SequenceNumber
			step := uint32(max(int64(1), min(int64(90000), now.Sub(f.lastPacket).Microseconds()*90000/1000000)))
			f.timestampOffset = f.lastTimestamp + step - packet.Timestamp
		} else {
			f.sequence = packet.SequenceNumber - 1
			f.sequenceOffset = 0
			f.timestampOffset = 0
		}
		f.selected = rid
	}
	var frame codecs.VP8Packet
	if _, err := frame.Unmarshal(packet.Payload); err != nil {
		return false
	}
	payload := make([]byte, 1+len(frame.Payload))
	payload[0] = packet.Payload[0] & 0x3f
	copy(payload[1:], frame.Payload)
	packet.Payload = payload
	packet.SequenceNumber += f.sequenceOffset
	if !f.translated || int16(packet.SequenceNumber-f.sequence) > 0 {
		f.sequence = packet.SequenceNumber
	}
	packet.Timestamp += f.timestampOffset
	if !f.translated || int32(packet.Timestamp-f.lastTimestamp) >= 0 {
		f.lastTimestamp, f.lastPacket = packet.Timestamp, now
	}
	f.translated = true
	return true
}
