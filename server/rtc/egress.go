package rtc

import (
	"io"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// Pion's sender context ID binds a local track to its runtime forwarder. This
// adapts the SDK boundary; resource validation still owns the expiring grants.
type sfuTrack struct {
	*webrtc.TrackLocalStaticRTP
	forward *forwarder
}

func (t *sfuTrack) Bind(ctx webrtc.TrackLocalContext) (webrtc.RTPCodecParameters, error) {
	codec, err := t.TrackLocalStaticRTP.Bind(ctx)
	if err != nil {
		return codec, err
	}
	s := t.forward.viewer.service
	s.mu.Lock()
	if s.writers == nil {
		s.writers = map[string]*forwarder{}
	}
	s.writers[ctx.ID()] = t.forward
	s.mu.Unlock()
	return codec, nil
}
func (t *sfuTrack) Unbind(ctx webrtc.TrackLocalContext) error {
	s := t.forward.viewer.service
	s.mu.Lock()
	if s.writers[ctx.ID()] == t.forward {
		delete(s.writers, ctx.ID())
	}
	s.mu.Unlock()
	return t.TrackLocalStaticRTP.Unbind(ctx)
}

type egressFactory struct{ s *Service }

func (f egressFactory) NewInterceptor(string) (interceptor.Interceptor, error) {
	return &egressInterceptor{s: f.s}, nil
}

type egressInterceptor struct {
	interceptor.NoOp
	s *Service
}

func (i *egressInterceptor) BindLocalStream(info *interceptor.StreamInfo, writer interceptor.RTPWriter) interceptor.RTPWriter {
	id := info.ID
	return interceptor.RTPWriterFunc(func(header *rtp.Header, payload []byte, attrs interceptor.Attributes) (int, error) {
		i.s.mu.Lock()
		f := i.s.writers[id]
		var publisher *peer
		if f != nil {
			publisher = i.s.peers[f.stream.Session]
		}
		i.s.mu.Unlock()
		if f == nil || publisher == nil || f.ctx.Err() != nil || publisher.ctx.Err() != nil {
			return 0, nil
		}
		if !publisher.service.store.RoomLeaseValid(publisher.session.Room, publisher.session.Generation) {
			return 0, nil
		}
		f.viewer.mu.Lock()
		valid := time.Now().Before(f.validUntil) && f.stream.State == "published"
		f.viewer.mu.Unlock()
		publisher.mu.Lock()
		source, exists := publisher.publications[f.stream.Track]
		valid = valid && exists && source.Reference == f.stream.Reference && source.State == "published" && time.Now().Before(publisher.validUntil)
		publisher.mu.Unlock()
		if !valid {
			return 0, nil
		}
		if !f.viewer.allowRTP(f, len(payload), header.SequenceNumber) {
			return 0, nil
		}
		if !f.viewer.consume(len(payload)) {
			return 0, io.ErrClosedPipe
		}
		return writer.Write(header, payload, attrs)
	})
}
