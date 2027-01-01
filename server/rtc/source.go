package rtc

import (
	"context"
	"errors"
	"net"
	"strconv"
	"time"

	"github.com/daptin/daptin/server/resource"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// RTPSource is a trusted named ingress, not request-supplied network policy.
// The first adapter accepts VP8/Opus RTP from fixed network/SSRC bindings.
type RTPSource struct {
	Listen      string   `json:"listen"`
	Peers       []string `json:"peers"`
	Kind        string   `json:"kind"`
	SSRC        uint32   `json:"ssrc"`
	PayloadType uint8    `json:"payload_type"`
	networks    []*net.IPNet
}

func (c *Config) validateSources() error {
	if len(c.Sources) > 16 {
		return errors.New("at most 16 RTP sources are supported")
	}
	listeners := map[string]bool{}
	for key, source := range c.Sources {
		host, port, e := net.SplitHostPort(source.Listen)
		n, pe := strconv.Atoi(port)
		if key == "" || len(key) > 36 || e != nil || pe != nil || n < 1 || n > 65535 || net.ParseIP(host) == nil || listeners[source.Listen] || len(source.Peers) == 0 || len(source.Peers) > 8 || source.SSRC == 0 || (source.Kind != "video" && source.Kind != "audio") || source.PayloadType > 127 {
			return errors.New("invalid RTP source binding")
		}
		listeners[source.Listen] = true
		source.networks = nil
		for _, peer := range source.Peers {
			_, network, e := net.ParseCIDR(peer)
			if e != nil {
				return errors.New("RTP source peers require IP CIDRs")
			}
			source.networks = append(source.networks, network)
		}
		c.Sources[key] = source
	}
	return nil
}
func (c RTPSource) accepts(addr *net.UDPAddr, packet *rtp.Packet) bool {
	if packet.Version != 2 || packet.SSRC != c.SSRC || packet.PayloadType != c.PayloadType || len(packet.Payload) == 0 {
		return false
	}
	for _, network := range c.networks {
		if network.Contains(addr.IP) {
			return true
		}
	}
	return false
}

// Source listeners are reconciled from committed session resources. The same
// runtime claim, authorization checkpoints, forwarding and terminalization own
// them as native PeerConnections; no second queue or producer ledger is added.
func (s *Service) startPendingSources(ctx context.Context) {
	refs, err := s.store.PendingSources(ctx)
	if err != nil {
		return
	}
	for _, ref := range refs {
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		exists := s.peers[ref] != nil
		s.mu.Unlock()
		if exists {
			continue
		}
		session, e := s.store.SourceAdmission(ctx, ref)
		if e == nil {
			e = s.attachSource(ctx, session)
		}
		if e != nil {
			_ = s.store.Finish(ctx, ref, "source_setup_failed", time.Time{}, 0, 0)
		}
	}
}
func (s *Service) attachSource(ctx context.Context, session resource.RTCSession) error {
	source, err := s.store.Source(ctx, session.Source, session.User)
	if err != nil {
		return err
	}
	config, ok := s.config.Sources[source.Key]
	if !ok {
		return resourceRTCError(400)
	}
	// The runtime owns this background admission. Checkpoint reloads account,
	// source and room permissions; no inbound bearer is retained by the producer.
	p, err := s.attach(ctx, session.Reference, session.User, func(context.Context) error { return nil }, nil)
	if err != nil {
		return err
	}
	failed := true
	defer func() {
		if failed {
			p.stop("source_setup_failed")
			p.finish()
		}
	}()
	if err = p.syncStreams(ctx); err != nil {
		return err
	}
	addr, err := net.ResolveUDPAddr("udp", config.Listen)
	if err != nil {
		return err
	}
	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		return err
	}
	failed = false
	go func() {
		defer p.finish()
		defer conn.Close()
		closeOnStop := context.AfterFunc(p.ctx, func() { _ = conn.Close() })
		defer closeOnStop()
		buffer := make([]byte, 1501)
		for {
			n, remote, e := conn.ReadFromUDP(buffer)
			if e != nil {
				return
			}
			if n > 1500 {
				continue
			}
			var packet rtp.Packet
			if packet.Unmarshal(buffer[:n]) != nil || !config.accepts(remote, &packet) {
				continue
			}
			p.mu.Lock()
			if p.connected.IsZero() {
				p.connected = time.Now()
			}
			p.mu.Unlock()
			kind := webrtc.RTPCodecTypeVideo
			if config.Kind == "audio" {
				kind = webrtc.RTPCodecTypeAudio
			}
			p.forward("src-"+source.Reference, "", kind, &packet)
		}
	}()
	return nil
}
