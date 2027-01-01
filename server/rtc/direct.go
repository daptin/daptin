package rtc

import (
	"context"
	"encoding/json"
	"github.com/gorilla/websocket"
	"time"
)

// Direct dialogs carry no payload authority. Every delivery rechecks both
// persisted consents and both accounts, then the live room-generation lease.
func (p *peer) checkDirect(ctx context.Context) error {
	s := p.service
	s.mu.Lock()
	target := p.directTarget
	started := p.directStarted
	s.mu.Unlock()
	if !started {
		return nil
	}
	if target != "" {
		_, err := s.store.PeerTarget(ctx, p.session.Reference, target, p.session.User)
		return err
	}
	target, err := s.store.DirectPeer(ctx, p.session.Reference, p.session.User)
	if err != nil || target == "" {
		return err
	}
	s.mu.Lock()
	other := s.peers[target]
	ready := other != nil && other.directStarted && other.ctx.Err() == nil && p.directTarget == "" && other.directTarget == ""
	if ready {
		p.directTarget = target
		other.directTarget = p.session.Reference
	}
	s.mu.Unlock()
	if ready {
		p.send(Message{Version: 1, Type: "peer_ready", Target: target})
		other.send(Message{Version: 1, Type: "peer_ready", Target: p.session.Reference})
	}
	return nil
}
func (p *peer) runDirect() {
	candidates, messages := 0, 0
	window := time.Now()
	for {
		kind, raw, err := p.ws.ReadMessage()
		if err != nil {
			return
		}
		if kind != websocket.TextMessage {
			p.stop("invalid_signaling")
			return
		}
		if time.Since(window) >= time.Second {
			window = time.Now()
			messages = 0
		}
		messages++
		if messages > 32 {
			p.stop("signaling_rate")
			return
		}
		m, err := decodeMessage(raw)
		if err != nil {
			p.stop("invalid_signaling")
			return
		}
		if m.Type == "close" {
			p.stop("client_close")
			return
		}
		if m.Target == "" {
			p.stop("target_required")
			return
		}
		if m.Type == "offer" || m.Type == "answer" {
			count, err := validateOffer(m.SDP)
			if err != nil {
				p.stop("invalid_sdp")
				return
			}
			candidates += count
			if candidates > maxICECandidates {
				p.stop("candidate_limit")
				return
			}
		}
		ctx, cancel := context.WithTimeout(p.ctx, 2*time.Second)
		err = p.authenticate(ctx)
		if err == nil {
			_, err = p.service.store.PeerTarget(ctx, p.session.Reference, m.Target, p.session.User)
		}
		cancel()
		if err != nil {
			p.stop("peer_access_denied")
			return
		}
		s := p.service
		s.mu.Lock()
		target := s.peers[m.Target]
		if target == nil || !target.directStarted || target.session.Topology != "p2p" || target.ctx.Err() != nil || (p.directTarget != "" && p.directTarget != m.Target) || (target.directTarget != "" && target.directTarget != p.session.Reference) {
			s.mu.Unlock()
			p.stop("peer_unavailable")
			return
		}
		offerer := p
		if target.session.Reference < p.session.Reference {
			offerer = target
		}
		valid := true
		switch m.Type {
		case "offer":
			valid = p == offerer && !offerer.directWaiting && m.Revision == offerer.directRevision+1
			if valid {
				offerer.directRevision = m.Revision
				offerer.directWaiting = true
			}
		case "answer":
			valid = p != offerer && offerer.directWaiting && m.Revision == offerer.directRevision
			if valid {
				offerer.directWaiting = false
			}
		case "ice", "end_of_candidates":
			candidates++
			valid = candidates <= maxICECandidates && m.Revision >= 1 && (m.Revision == offerer.directRevision || (offerer.directRevision == 0 && m.Revision == 1))
		default:
			valid = false
		}
		if valid {
			p.directTarget = target.session.Reference
			target.directTarget = p.session.Reference
		}
		s.mu.Unlock()
		if !valid {
			p.stop("invalid_peer_revision")
			return
		}
		// Replace the requested target with the authenticated sender for delivery.
		m.Target = p.session.Reference
		m.Session = ""
		encoded, _ := json.Marshal(m)
		if !p.consume(len(raw)) || !target.consume(len(encoded)) {
			return
		}
		target.send(m)
	}
}
