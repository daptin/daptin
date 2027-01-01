package rtc

import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"time"

	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/resource"
	"github.com/jmoiron/sqlx"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media/oggwriter"
	"github.com/pion/webrtc/v4/pkg/media/samplebuilder"
	"golang.org/x/image/vp8"
)

type Capture struct {
	Data                          []byte
	Name, ContentType             string
	ObservedAt                    time.Time
	EndedAt                       time.Time
	FirstTimestamp, LastTimestamp uint32
	SSRC                          uint32
}

func (s *Service) AuthorizeMedia(ctx context.Context, reference string, user *auth.SessionUser) (resource.RTCSession, error) {
	session, err := s.store.Authorize(ctx, reference, user)
	if err == nil && session.Topology == "p2p" {
		return resource.RTCSession{}, resourceRTCError(400)
	}
	return session, err
}

func (s *Service) AuthorizeStream(ctx context.Context, reference string, user *auth.SessionUser) (resource.RTCStream, error) {
	return s.store.AuthorizeStream(ctx, reference, user)
}

type mediaTap struct {
	track   string
	kind    webrtc.RTPCodecType
	packets chan *rtp.Packet
	failed  chan error
}

func (s *Service) sessionStream(ctx context.Context, reference string, user *auth.SessionUser, kind string) (string, error) {
	publications, _, err := s.store.StreamView(ctx, reference, user)
	if err != nil {
		return "", err
	}
	source := ""
	for _, stream := range publications {
		if stream.Kind == kind {
			if source != "" {
				return "", errors.New("multiple tracks: select an rtc_stream")
			}
			source = stream.Reference
		}
	}
	if source == "" {
		return "", errors.New("session has no published track of the requested kind")
	}
	return source, nil
}
func (s *Service) tap(ctx context.Context, reference string, user *auth.SessionUser, kind webrtc.RTPCodecType) (*peer, *mediaTap, func(), error) {
	stream, err := s.store.AuthorizeStream(ctx, reference, user)
	if err != nil {
		return nil, nil, nil, err
	}
	if stream.Kind != kind.String() {
		return nil, nil, nil, errors.New("RTC stream kind does not match capture")
	}
	s.mu.Lock()
	p := s.peers[stream.Session]
	s.mu.Unlock()
	if p == nil {
		return nil, nil, nil, errors.New("RTC media source is not live")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx.Err() != nil || p.closing || len(p.taps) >= 4 {
		return nil, nil, nil, errors.New("RTC media capture unavailable")
	}
	if p.taps == nil {
		p.taps = map[*mediaTap]bool{}
	}
	tap := &mediaTap{track: stream.Track, kind: kind, packets: make(chan *rtp.Packet, 96), failed: make(chan error, 1)}
	p.taps[tap] = true
	return p, tap, func() { p.mu.Lock(); delete(p.taps, tap); p.mu.Unlock() }, nil
}
func (p *peer) publishMedia(track string, kind webrtc.RTPCodecType, packet *rtp.Packet) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for tap := range p.taps {
		if tap.kind != kind || tap.track != track {
			continue
		}
		select {
		case tap.packets <- packet.Clone():
		default:
			tap.failed <- errors.New("media capture buffer exceeded")
			delete(p.taps, tap)
		}
	}
}

// Snapshot waits for a fresh complete VP8 keyframe; decoding never blocks RTP
// forwarding. No private image URL or unbounded frame cache is introduced.
func (s *Service) Snapshot(ctx context.Context, reference string, user *auth.SessionUser) (Capture, error) {
	stream, err := s.sessionStream(ctx, reference, user, "video")
	if err != nil {
		return Capture{}, err
	}
	return s.SnapshotStream(ctx, stream, user)
}
func (s *Service) SnapshotStream(ctx context.Context, reference string, user *auth.SessionUser) (Capture, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	p, tap, release, err := s.tap(ctx, reference, user, webrtc.RTPCodecTypeVideo)
	if err != nil {
		return Capture{}, err
	}
	defer release()
	builder := samplebuilder.New(64, &codecs.VP8Packet{}, 90000)
	total := 0
	for {
		select {
		case <-ctx.Done():
			return Capture{}, ctx.Err()
		case <-p.ctx.Done():
			return Capture{}, errors.New("RTC capture source closed")
		case err := <-tap.failed:
			return Capture{}, err
		case packet := <-tap.packets:
			total += len(packet.Payload)
			if total > 8<<20 {
				return Capture{}, errors.New("snapshot input exceeds byte limit")
			}
			builder.Push(packet)
			for sample := builder.Pop(); sample != nil; sample = builder.Pop() {
				if len(sample.Data) == 0 || sample.Data[0]&1 != 0 {
					continue
				}
				data, err := snapshotJPEG(sample.Data)
				if err != nil {
					return Capture{}, err
				}
				// A snapshot represents one frame, so both time ranges are points.
				observed := time.Now().UTC()
				return Capture{Data: data, Name: "snapshot.jpg", ContentType: "image/jpeg", ObservedAt: observed, EndedAt: observed, FirstTimestamp: sample.PacketTimestamp, LastTimestamp: sample.PacketTimestamp, SSRC: packet.SSRC}, nil
			}
		}
	}
}
func snapshotJPEG(data []byte) ([]byte, error) {
	if len(data) > 4<<20 {
		return nil, errors.New("snapshot keyframe exceeds byte limit")
	}
	decoder := vp8.NewDecoder()
	decoder.Init(bytes.NewReader(data), len(data))
	header, err := decoder.DecodeFrameHeader()
	if err != nil {
		return nil, err
	}
	if !header.KeyFrame || header.Width <= 0 || header.Height <= 0 || header.Width > 2560 || header.Height > 1440 {
		return nil, errors.New("snapshot requires a supported keyframe up to 2560x1440")
	}
	frame, err := decoder.DecodeFrame()
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err = jpeg.Encode(&out, frame, &jpeg.Options{Quality: 80}); err != nil {
		return nil, err
	}
	if out.Len() > 2<<20 {
		return nil, errors.New("snapshot output exceeds byte limit")
	}
	return out.Bytes(), nil
}

// Audio records a bounded Opus interval to an ordinary Ogg attachment. The
// initial milestone uses track identity, not voice recognition, for provenance.
func (s *Service) Audio(ctx context.Context, reference string, user *auth.SessionUser, interval time.Duration) (Capture, error) {
	stream, err := s.sessionStream(ctx, reference, user, "audio")
	if err != nil {
		return Capture{}, err
	}
	return s.AudioStream(ctx, stream, user, interval)
}
func (s *Service) AudioStream(ctx context.Context, reference string, user *auth.SessionUser, interval time.Duration) (Capture, error) {
	if interval <= 0 || interval > 10*time.Second {
		return Capture{}, errors.New("audio interval must fit within ten seconds")
	}
	p, tap, release, err := s.tap(ctx, reference, user, webrtc.RTPCodecTypeAudio)
	if err != nil {
		return Capture{}, err
	}
	defer release()
	var out bytes.Buffer
	writer, err := oggwriter.NewWith(&out, 48000, 2)
	if err != nil {
		return Capture{}, err
	}
	result := Capture{Name: "capture.ogg", ContentType: "audio/ogg", ObservedAt: time.Now().UTC()}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	packets := 0
	var lastSequence uint16
	for {
		select {
		case <-ctx.Done():
			return Capture{}, ctx.Err()
		case <-p.ctx.Done():
			return Capture{}, errors.New("RTC audio source closed")
		case err := <-tap.failed:
			return Capture{}, err
		case <-timer.C:
			if packets == 0 {
				return Capture{}, errors.New("RTC source supplied no audio")
			}
			if err := writer.Close(); err != nil {
				return Capture{}, err
			}
			result.Data = out.Bytes()
			result.EndedAt = time.Now().UTC()
			return result, nil
		case packet := <-tap.packets:
			if packets > 0 && packet.SequenceNumber != lastSequence+1 {
				return Capture{}, errors.New("RTC audio contains a packet gap; capture is incomplete")
			}
			if packets == 0 {
				result.FirstTimestamp = packet.Timestamp
				result.SSRC = packet.SSRC
			}
			lastSequence = packet.SequenceNumber
			result.LastTimestamp = packet.Timestamp
			packets++
			if out.Len() > 2<<20 {
				return Capture{}, errors.New("RTC audio capture exceeds byte limit")
			}
			if err := writer.WriteRTP(packet); err != nil {
				return Capture{}, err
			}
		}
	}
}

// AuthorizeMediaAction adapts the resource authority to an already active
// action transaction; it performs no capture or external network work.
func (s *Service) AuthorizeMediaAction(table string, ref daptinid.DaptinReferenceId, user *auth.SessionUser, tx *sqlx.Tx) error {
	return s.store.MediaSource(table, ref, user, tx)
}
