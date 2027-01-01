package rtc

import (
	"context"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/resource"
	"github.com/google/uuid"
	"github.com/pion/ice/v4"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
)

// HTTP sessions share peer ownership, grants, forwarding and usage with native
// signaling. Only the HTTP negotiation generation lives in this runtime snapshot.
type broadcastPeer struct {
	protocol, source, etag, mid, kind, ufrag, password string
	candidates, requests                               int
	window                                             time.Time
}
type broadcastOffer struct {
	tracks                     []resource.BroadcastTrack
	mid, kind, ufrag, password string
	candidates                 int
}

func parseBroadcastOffer(text, protocol string) (broadcastOffer, error) {
	var result broadcastOffer
	count, err := validateOffer(text)
	if err != nil {
		return result, resourceRTCError(400)
	}
	result.candidates = count
	var offer sdp.SessionDescription
	if err := offer.Unmarshal([]byte(text)); err != nil {
		return result, resourceRTCError(400)
	}
	if len(offer.MediaDescriptions) > 2 {
		return result, resourceRTCError(422)
	}
	bundle, _ := offer.Attribute("group")
	members := strings.Fields(bundle)
	if len(members) != len(offer.MediaDescriptions)+1 || members[0] != "BUNDLE" {
		return result, resourceRTCError(422)
	}
	streamID := ""
	kinds := map[string]bool{}
	ids := map[string]bool{}
	for i, m := range offer.MediaDescriptions {
		for _, a := range m.Attributes {
			if a.Key == "rid" || a.Key == "simulcast" {
				return result, resourceRTCError(422)
			}
		}
		kind := m.MediaName.Media
		mid, _ := m.Attribute("mid")
		if kind != "audio" && kind != "video" || kinds[kind] || mid == "" || members[i+1] != mid {
			return result, resourceRTCError(422)
		}
		kinds[kind] = true
		if m.MediaName.Port.Value == 0 {
			if _, ok := m.Attribute("bundle-only"); !ok {
				return result, resourceRTCError(422)
			}
		}
		if _, ok := m.Attribute("rtcp-mux"); !ok {
			if _, ok = m.Attribute("bundle-only"); !ok {
				return result, resourceRTCError(422)
			}
		}
		if _, ok := m.Attribute("inactive"); ok {
			return result, resourceRTCError(422)
		}
		if protocol == "whip" {
			if _, ok := m.Attribute("recvonly"); ok {
				return result, resourceRTCError(422)
			}
		} else {
			if _, ok := m.Attribute("sendonly"); ok {
				return result, resourceRTCError(422)
			}
		}
		codec := "vp8/90000"
		if kind == "audio" {
			codec = "opus/48000/2"
		}
		supported := false
		for _, a := range m.Attributes {
			if a.Key == "rtpmap" {
				parts := strings.Fields(a.Value)
				if len(parts) == 2 && strings.ToLower(parts[1]) == codec {
					supported = true
				}
			}
		}
		if !supported {
			return result, resourceRTCError(422)
		}
		track := resource.BroadcastTrack{Kind: kind}
		if protocol == "whip" {
			msid, _ := m.Attribute("msid")
			parts := strings.Fields(msid)
			if len(parts) != 2 || parts[0] == "-" || len(parts[1]) > 128 || ids[parts[1]] {
				return result, resourceRTCError(422)
			}
			if streamID != "" && streamID != parts[0] {
				return result, resourceRTCError(422)
			}
			streamID = parts[0]
			track.ID = parts[1]
			ids[track.ID] = true
		}
		result.tracks = append(result.tracks, track)
		if i == 0 {
			result.mid, result.kind = mid, kind
			result.ufrag, _ = m.Attribute("ice-ufrag")
			result.password, _ = m.Attribute("ice-pwd")
			if result.ufrag == "" {
				result.ufrag, _ = offer.Attribute("ice-ufrag")
			}
			if result.password == "" {
				result.password, _ = offer.Attribute("ice-pwd")
			}
		}
	}
	if result.ufrag == "" || result.password == "" || protocol == "whep" && len(result.tracks) != 1 {
		return result, resourceRTCError(422)
	}
	return result, nil
}
func broadcastContent(r *http.Request, expected string) bool {
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && kind == expected
}
func readBroadcast(w http.ResponseWriter, r *http.Request) (string, error) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		return "", resourceRTCError(413)
	}
	return string(data), nil
}

// ServeBroadcast is an HTTP wire adapter, never a second admission authority.
func (s *Service) ServeBroadcast(w http.ResponseWriter, r *http.Request, protocol, reference string, session bool, authenticate func(context.Context) error) {
	if !s.origin(r) {
		http.Error(w, "origin denied", 403)
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Add("Vary", "Origin")
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Access-Control-Expose-Headers", "Location, ETag, Link, Accept-Post, Accept-Patch")
	if session {
		w.Header().Set("Accept-Patch", "application/trickle-ice-sdpfrag")
		w.Header().Set("Allow", "GET, PATCH, DELETE, OPTIONS")
	} else {
		w.Header().Set("Accept-Post", "application/sdp")
		w.Header().Set("Allow", "GET, POST, OPTIONS")
	}
	if r.Method == "OPTIONS" {
		w.Header().Set("Access-Control-Allow-Methods", w.Header().Get("Allow"))
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, If-Match")
		w.WriteHeader(200)
		return
	}
	if err := authenticate(r.Context()); err != nil {
		http.Error(w, "authentication required", 401)
		return
	}
	if !session {
		if r.Method == "GET" {
			w.WriteHeader(204)
			return
		}
		if r.Method != "POST" {
			w.WriteHeader(405)
			return
		}
		if !broadcastContent(r, "application/sdp") {
			w.WriteHeader(415)
			return
		}
		text, err := readBroadcast(w, r)
		if err != nil {
			httpError(w, err)
			return
		}
		offer, err := parseBroadcastOffer(text, protocol)
		if err != nil {
			httpError(w, err)
			return
		}
		user, _ := r.Context().Value("user").(*auth.SessionUser)
		admitted, err := s.store.BroadcastAdmit(r.Context(), user, protocol, reference, offer.tracks)
		if err != nil {
			httpError(w, err)
			return
		}
		generation := &broadcastPeer{protocol: protocol, source: uuid.MustParse(reference).String(), etag: strconv.Quote(uuid.NewString()), mid: offer.mid, kind: offer.kind, ufrag: offer.ufrag, password: offer.password, candidates: offer.candidates}
		p, err := s.attach(r.Context(), admitted.Reference, user, authenticate, generation)
		if err != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = s.store.Finish(ctx, admitted.Reference, "broadcast_setup_failed", time.Time{}, 0, 0)
			httpError(w, err)
			return
		}
		done := false
		defer func() {
			if !done {
				p.stop("broadcast_setup_failed")
				p.finish()
			}
		}()
		if err = p.open(); err != nil {
			httpError(w, err)
			return
		}
		setup, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		if protocol == "whip" {
			for _, track := range offer.tracks {
				kind := webrtc.RTPCodecTypeVideo
				if track.Kind == "audio" {
					kind = webrtc.RTPCodecTypeAudio
				}
				if _, err = p.pc.AddTransceiverFromKind(kind, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
					httpError(w, err)
					return
				}
			}
		}
		if err = p.syncStreams(setup); err != nil {
			httpError(w, err)
			return
		}
		p.negotiation.Lock()
		err = p.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: text})
		var answer webrtc.SessionDescription
		if err == nil {
			answer, err = p.pc.CreateAnswer(nil)
		}
		gathered := webrtc.GatheringCompletePromise(p.pc)
		if err == nil {
			err = p.pc.SetLocalDescription(answer)
		}
		p.negotiation.Unlock()
		if err != nil {
			httpError(w, resourceRTCError(422))
			return
		}
		select {
		case <-gathered:
		case <-setup.Done():
			httpError(w, resourceRTCError(503))
			return
		}
		// No rejected media or opposite-direction flows are admitted by this profile.
		var negotiated sdp.SessionDescription
		if err = negotiated.Unmarshal([]byte(p.pc.LocalDescription().SDP)); err != nil {
			httpError(w, err)
			return
		}
		for _, m := range negotiated.MediaDescriptions {
			if m.MediaName.Port.Value == 0 {
				if _, bundled := m.Attribute("bundle-only"); !bundled {
					httpError(w, resourceRTCError(422))
					return
				}
			}
			direction := "recvonly"
			if protocol == "whep" {
				direction = "sendonly"
			}
			if _, ok := m.Attribute(direction); !ok {
				httpError(w, resourceRTCError(422))
				return
			}
		}
		if err = authenticate(setup); err != nil {
			httpError(w, resourceRTCError(401))
			return
		}
		if _, err = s.store.Authorize(setup, p.session.Reference, user); err != nil {
			httpError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/sdp")
		w.Header().Set("Location", "/rtc/"+protocol+"/"+p.session.Reference)
		w.Header().Set("ETag", p.broadcast.etag)
		for _, server := range s.clientICEServers(p.session) {
			for _, u := range server.URLs {
				link := "<" + u + ">; rel=\"ice-server\""
				if server.Username != "" {
					link += "; username=" + strconv.Quote(server.Username) + "; credential=" + strconv.Quote(toCredential(server.Credential)) + "; credential-type=\"password\""
				}
				w.Header().Add("Link", link)
			}
		}
		done = true
		go func() { <-p.ctx.Done(); p.finish() }()
		w.WriteHeader(201)
		_, _ = io.WriteString(w, p.pc.LocalDescription().SDP)
		return
	}
	s.mu.Lock()
	p := s.peers[reference]
	s.mu.Unlock()
	if p == nil || p.broadcast == nil || p.broadcast.protocol != protocol {
		w.WriteHeader(404)
		return
	}
	user, _ := r.Context().Value("user").(*auth.SessionUser)
	if _, err := s.store.Authorize(r.Context(), reference, user); err != nil {
		httpError(w, err)
		return
	}
	switch r.Method {
	case "GET":
		w.WriteHeader(204)
	case "DELETE":
		if err := s.store.BroadcastClose(r.Context(), reference, user); err != nil {
			httpError(w, err)
			return
		}
		p.stop("broadcast_delete")
		select {
		case <-p.done:
			w.WriteHeader(200)
		case <-r.Context().Done():
		}
	case "PATCH":
		if !broadcastContent(r, "application/trickle-ice-sdpfrag") {
			w.WriteHeader(415)
			return
		}
		text, err := readBroadcast(w, r)
		if err != nil {
			httpError(w, err)
			return
		}
		p.negotiation.Lock()
		defer p.negotiation.Unlock()
		match := r.Header.Get("If-Match")
		if match == "" {
			w.WriteHeader(428)
			return
		}
		if match != p.broadcast.etag && match != "*" {
			w.WriteHeader(412)
			return
		}
		b := p.broadcast
		if time.Since(b.window) >= time.Second {
			b.window = time.Now()
			b.requests = 0
		}
		b.requests++
		if b.requests > 64 {
			w.WriteHeader(429)
			return
		}
		candidates, err := b.fragment(text)
		if err != nil {
			httpError(w, err)
			return
		}
		if b.candidates+len(candidates) > maxICECandidates {
			w.WriteHeader(429)
			return
		}
		b.candidates += len(candidates)
		for _, candidate := range candidates {
			if err = p.pc.AddICECandidate(candidate); err != nil {
				httpError(w, resourceRTCError(400))
				return
			}
		}
		w.WriteHeader(204)
	default:
		w.WriteHeader(405)
	}
}
func toCredential(value interface{}) string { v, _ := value.(string); return v }

func (b *broadcastPeer) fragment(text string) ([]webrtc.ICECandidateInit, error) {
	if len(text) > 64<<10 {
		return nil, resourceRTCError(400)
	}
	prefix := "v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\n"
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "a=") && !strings.HasPrefix(line, "m=") {
			return nil, resourceRTCError(400)
		}
	}
	var fragment sdp.SessionDescription
	if err := fragment.Unmarshal([]byte(prefix + text)); err != nil || len(fragment.MediaDescriptions) != 1 {
		return nil, resourceRTCError(400)
	}
	m := fragment.MediaDescriptions[0]
	mid, _ := m.Attribute("mid")
	if mid != b.mid || m.MediaName.Media != b.kind {
		return nil, resourceRTCError(400)
	}
	u, p := "", ""
	result := []webrtc.ICECandidateInit{}
	attributes := append(append([]sdp.Attribute{}, fragment.Attributes...), m.Attributes...)
	if _, err := countICECandidates(attributes, 0); err != nil {
		return nil, resourceRTCError(400)
	}
	for _, a := range attributes {
		switch a.Key {
		case "ice-ufrag":
			u = a.Value
		case "ice-pwd":
			p = a.Value
		case "group", "mid", "ice-options":
		case "candidate":
			candidate, err := ice.UnmarshalCandidate(a.Value)
			if err != nil {
				return nil, resourceRTCError(400)
			}
			if !candidate.NetworkType().IsUDP() {
				continue
			}
			value := "candidate:" + a.Value
			result = append(result, webrtc.ICECandidateInit{Candidate: value, SDPMid: &b.mid, UsernameFragment: &b.ufrag})
		case "end-of-candidates":
			result = append(result, webrtc.ICECandidateInit{})
		default:
			return nil, resourceRTCError(400)
		}
	}
	if u == "" || p == "" {
		return nil, resourceRTCError(400)
	}
	if u != b.ufrag || p != b.password {
		return nil, resourceRTCError(422)
	}

	return result, nil
}
