package rtc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
)

const maxICECandidates = 256
const maxICECandidateBytes = 2048

// A channel is bound to one authenticated, single-use session. Revision orders
// client-owned offers (including ICE restart); peers cannot select identity or
// an alternate session/generation through a message.
type Message struct {
	Target     string                   `json:"target,omitempty"`
	Topology   string                   `json:"topology,omitempty"`
	Version    int                      `json:"version"`
	ID         string                   `json:"id,omitempty"`
	Type       string                   `json:"type"`
	Revision   int                      `json:"revision,omitempty"`
	SDP        string                   `json:"sdp,omitempty"`
	Candidate  *webrtc.ICECandidateInit `json:"candidate,omitempty"`
	State      string                   `json:"state,omitempty"`
	Session    string                   `json:"session,omitempty"`
	ICEServers []webrtc.ICEServer       `json:"ice_servers,omitempty"`
	Error      string                   `json:"error,omitempty"`
}

func decodeMessage(raw []byte) (Message, error) {
	var message Message
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&message); err != nil {
		return message, err
	}
	if err := decoder.Decode(new(interface{})); err != io.EOF {
		return message, errors.New("one signaling object required")
	}
	if message.Version != 1 || len(message.ID) > 80 || message.Revision < 0 || message.State != "" || message.Session != "" || len(message.ICEServers) != 0 || message.Error != "" || message.Topology != "" || (message.Target != "" && len(message.Target) != 36) {
		return message, errors.New("invalid signaling envelope")
	}
	switch message.Type {
	case "offer", "answer":
		if message.SDP == "" || len(message.SDP) > 64<<10 || message.Revision < 1 || message.Candidate != nil {
			return message, errors.New("invalid offer")
		}
	case "ice":
		if message.Candidate == nil || len(message.Candidate.Candidate) > maxICECandidateBytes || message.SDP != "" {
			return message, errors.New("invalid ICE candidate")
		}
	case "answer_applied":
		if message.Revision < 1 || message.SDP != "" || message.Candidate != nil || message.Target != "" {
			return message, errors.New("invalid answer acknowledgement")
		}
	case "end_of_candidates", "close":
		if message.SDP != "" || message.Candidate != nil {
			return message, errors.New("unexpected signaling payload")
		}
	default:
		return message, errors.New("unsupported signaling message")
	}
	return message, nil
}

// Count the parser's attributes rather than interpreting SDP lines a second
// time. This also covers direct signaling, where Daptin constructs no peer.
func countICECandidates(attributes []sdp.Attribute, candidates int) (int, error) {
	for _, attribute := range attributes {
		if attribute.Key == "candidate" || attribute.Key == "end-of-candidates" {
			candidates++
			if candidates > maxICECandidates || len(attribute.Key)+1+len(attribute.Value) > maxICECandidateBytes {
				return 0, errors.New("ICE candidate limit exceeded")
			}
		}
	}
	return candidates, nil
}

func validateOffer(text string) (int, error) {
	if len(text) > 64<<10 {
		return 0, errors.New("SDP exceeds byte limit")
	}
	var offer sdp.SessionDescription
	if err := offer.Unmarshal([]byte(text)); err != nil {
		return 0, err
	}
	candidates, err := countICECandidates(offer.Attributes, 0)
	if err != nil {
		return 0, err
	}
	counts := map[string]int{}
	for _, media := range offer.MediaDescriptions {
		candidates, err = countICECandidates(media.Attributes, candidates)
		if err != nil {
			return 0, err
		}
		kind := media.MediaName.Media
		if kind != "audio" && kind != "video" && kind != "application" {
			return 0, errors.New("unsupported media kind")
		}
		counts[kind]++
		if (kind == "application" && counts[kind] > 1) || counts[kind] > 24 || len(offer.MediaDescriptions) > 25 {
			return 0, errors.New("RTC media section limit exceeded")
		}
	}
	if len(offer.MediaDescriptions) == 0 {
		return 0, errors.New("offer has no media")
	}
	return candidates, nil
}

func (p *peer) run() {
	p.ws.SetReadLimit(70 << 10)
	stop := context.AfterFunc(p.ctx, func() { _ = p.ws.Close() })
	defer stop()
	p.worker(func() {
		for {
			select {
			case <-p.ctx.Done():
				return
			case message := <-p.out:
				_ = p.ws.SetWriteDeadline(time.Now().Add(3 * time.Second))
				if err := p.ws.WriteJSON(message); err != nil {
					p.stop("signaling_write")
					return
				}
			}
		}
	})
	p.send(Message{Version: 1, Type: "ready", Session: p.session.Reference, ICEServers: p.service.clientICEServers(p.session), Topology: p.session.Topology})
	if p.session.Topology == "p2p" {
		p.service.mu.Lock()
		p.directStarted = true
		p.service.mu.Unlock()
		p.runDirect()
		return
	}
	revision, candidates, messages := 0, 0, 0
	window := time.Now()
	queued := []webrtc.ICECandidateInit{}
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
		if messages > 64 {
			p.stop("signaling_rate")
			return
		}
		message, err := decodeMessage(raw)
		if err != nil || message.Type == "answer" || message.Target != "" {
			p.stop("invalid_signaling")
			return
		}
		ctx, cancel := context.WithTimeout(p.ctx, 2*time.Second)
		err = p.authenticate(ctx)
		if err == nil {
			_, err = p.service.store.Authorize(ctx, p.session.Reference, p.session.User)
		}
		cancel()
		if err != nil {
			p.stop("access_revoked")
			return
		}
		switch message.Type {
		case "close":
			p.stop("client_close")
			return
		case "offer":
			if message.Revision != revision+1 {
				p.stop("stale_revision")
				return
			}
			count, offerErr := validateOffer(message.SDP)
			if offerErr != nil {
				p.stop("invalid_offer")
				return
			}
			candidates += count
			if candidates > maxICECandidates {
				p.stop("candidate_limit")
				return
			}
			p.mu.Lock()
			p.revision = message.Revision
			p.mu.Unlock()
			err = p.answerOffer(message, queued)
			if err != nil {
				p.stop("answer_failed")
				return
			}
			queued = nil
			revision = message.Revision

		case "answer_applied":
			if !p.applyAnswer(message.Revision) {
				p.stop("stale_revision")
				return
			}
		case "ice", "end_of_candidates":
			if message.Revision != revision && !(revision == 0 && message.Revision == 1) {
				p.stop("stale_revision")
				return
			}
			candidates++
			if candidates > maxICECandidates {
				p.stop("candidate_limit")
				return
			}
			candidate := webrtc.ICECandidateInit{}
			if message.Candidate != nil {
				candidate = *message.Candidate
			}
			if revision == 0 {
				if len(queued) >= 128 {
					p.stop("candidate_limit")
					return
				}
				queued = append(queued, candidate)
			} else if err = p.pc.AddICECandidate(candidate); err != nil {
				p.stop("invalid_candidate")
				return
			}
		}
	}
}

// Called by the serialized signaling reader after normal reauthorization.
// Only the current answer can release its newly negotiated senders.
func (p *peer) applyAnswer(revision int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if revision != p.revision || revision <= p.ackRevision {
		return false
	}
	p.ackRevision = revision
	return true
}

func (p *peer) answerOffer(message Message, queued []webrtc.ICECandidateInit) error {
	p.negotiation.Lock()
	defer p.negotiation.Unlock()
	if err := p.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: message.SDP}); err != nil {
		return err
	}
	for _, candidate := range queued {
		if err := p.pc.AddICECandidate(candidate); err != nil {
			return err
		}
	}
	answer, err := p.pc.CreateAnswer(nil)
	if err != nil {
		return err
	}
	if err = p.pc.SetLocalDescription(answer); err != nil {
		return err
	}
	p.send(Message{Version: 1, ID: message.ID, Type: "answer", Revision: message.Revision, SDP: answer.SDP})
	return nil
}
