// Package rtc adapts Pion connections to Daptin's resource/action authority.
package rtc

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/resource"
	"github.com/gorilla/websocket"
	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/webrtc/v4"
	log "github.com/sirupsen/logrus"
)

type Service struct {
	store       *resource.RTCService
	config      Config
	api         *webrtc.API
	mux         ice.UDPMux
	turn        *nativeTURN
	mu          sync.Mutex
	peers       map[string]*peer
	routes      map[string]map[*forwarder]bool
	writers     map[string]*forwarder
	stopping    bool
	ctx         context.Context
	cancel      context.CancelFunc
	done        chan struct{}
	active      sync.WaitGroup
	fileSlots   atomic.Int32
	workerToken func(context.Context, *auth.SessionUser) (string, error)
}

func New(store *resource.RTCService, config Config, enabled bool) (*Service, error) {
	s := &Service{store: store, config: config, peers: map[string]*peer{}}
	if !enabled {
		return s, nil
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}
	addr, err := net.ResolveUDPAddr("udp", config.UDPAddress)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		return nil, err
	}
	s.mux = ice.NewUDPMuxDefault(ice.UDPMuxParams{UDPConn: conn})
	settings := webrtc.SettingEngine{}
	settings.SetICEUDPMux(s.mux)
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6})
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetSCTPMaxMessageSize(64 << 10)
	settings.SetSCTPMaxReceiveBufferSize(256 << 10)
	settings.SetICETimeouts(5*time.Second, 10*time.Second, 2*time.Second)
	if len(config.AdvertisedIPs) != 0 {
		settings.SetNAT1To1IPs(config.AdvertisedIPs, webrtc.ICECandidateTypeHost)
	}
	engine := &webrtc.MediaEngine{}
	for _, codec := range []struct {
		kind   webrtc.RTPCodecType
		params webrtc.RTPCodecParameters
	}{
		{webrtc.RTPCodecTypeAudio, webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1"}, PayloadType: 111}},
		{webrtc.RTPCodecTypeVideo, webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000, RTCPFeedback: []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}, {Type: "goog-remb"}}}, PayloadType: 96}},
	} {
		if err := engine.RegisterCodec(codec.params, codec.kind); err != nil {
			_ = s.mux.Close()
			return nil, err
		}
	}
	registry := &interceptor.Registry{}
	// Install closest to SRTP, inside Pion's NACK responder, so every RTP
	// transmission traverses the same lease and generic session budget.
	registry.Add(egressFactory{s: s})
	if err := webrtc.RegisterDefaultInterceptors(engine, registry); err != nil {
		_ = s.mux.Close()
		return nil, err
	}
	s.api = webrtc.NewAPI(webrtc.WithSettingEngine(settings), webrtc.WithMediaEngine(engine), webrtc.WithInterceptorRegistry(registry))
	if config.TURN != nil {
		if err := s.openTURN(); err != nil {
			_ = s.mux.Close()
			return nil, err
		}
	}
	return s, nil
}

func (s *Service) Start(parent context.Context) {
	s.ctx, s.cancel = context.WithCancel(parent)
	s.done = make(chan struct{})
	if err := s.store.RefreshNodeAdvertisement(s.ctx); err != nil {
		log.WithError(err).Error("RTC node advertisement failed")
	}
	go func() {
		defer close(s.done)
		interval := time.Second
		if s.api == nil {
			interval = 5 * time.Second
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		runRefresh(s.ctx, ticker.C, s.store.Wakeups(), s.refreshPeers, s.maintain)
	}()
}

// Each worker coalesces ticks and committed changes while it is busy.
// A source admission or settlement can consume its two-second budget
// without blocking the next peer authorization pass.
func runRefresh(ctx context.Context, ticks <-chan time.Time, wake <-chan struct{}, peers, maintain func()) {
	var workers sync.WaitGroup
	start := func(run func()) chan struct{} {
		pending := make(chan struct{}, 1)
		workers.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-pending:
					if ctx.Err() != nil {
						return
					}
					run()
				}
			}
		})
		return pending
	}
	refresh, reconcile := start(peers), start(maintain)
	defer workers.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		case <-wake:
		}
		select {
		case refresh <- struct{}{}:
		default:
		}
		select {
		case reconcile <- struct{}{}:
		default:
		}
	}
}
func (s *Service) Quiesce() {
	s.mu.Lock()
	s.stopping = true
	s.mu.Unlock()
	s.store.Quiesce()
	if err := s.store.WithdrawNodeAdvertisement(context.Background()); err != nil {
		log.WithError(err).Warn("RTC node advertisement withdrawal failed")
	}
}
func (s *Service) Drain(ctx context.Context) error {
	s.Quiesce()
	if s.mux != nil {
		defer s.mux.Close()
	}
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Lock()
	for _, p := range s.peers {
		p.stop("shutdown")
	}
	s.mu.Unlock()
	if s.turn != nil {
		s.turn.close()
	}
	done := make(chan struct{})
	go func() {
		s.active.Wait()
		if s.done != nil {
			<-s.done
		}
		close(done)
	}()
	select {
	case <-done:
		if err := s.store.ReleaseRooms(ctx); err != nil {
			return err
		}
		// A construction rollback has never admitted requests.
		if s.done == nil {
			return nil
		}
		return s.store.DrainLocalSessions(ctx)
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (s *Service) CheckReady() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return errors.New("RTC is draining")
	}
	return s.store.NodeAdvertisementReady()
}

func refreshBatch[T any](ctx context.Context, items []T, run func(T)) {
	jobs := make(chan T, len(items))
	for _, item := range items {
		jobs <- item
	}
	close(jobs)
	var workers sync.WaitGroup
	for range min(8, len(items)) {
		workers.Go(func() {
			for item := range jobs {
				if ctx.Err() != nil {
					return
				}
				run(item)
			}
		})
	}
	workers.Wait()
}

func (s *Service) maintain() {
	if err := s.store.RefreshNodeAdvertisement(s.ctx); err != nil && s.ctx.Err() == nil {
		log.WithError(err).Error("RTC node advertisement refresh failed")
	}
	leaseCtx, leaseCancel := context.WithTimeout(s.ctx, 2*time.Second)
	if err := s.store.RefreshRoomLeases(leaseCtx); err != nil && s.ctx.Err() == nil {
		log.WithError(err).Error("RTC room lease refresh failed")
	}
	leaseCancel()
	sourceCtx, sourceCancel := context.WithTimeout(s.ctx, 2*time.Second)
	s.startPendingSources(sourceCtx)
	sourceCancel()

	ctx, cancel := context.WithTimeout(s.ctx, 2*time.Second)
	defer cancel()
	if err := s.store.SweepFiles(ctx); err != nil && s.ctx.Err() == nil {
		log.WithError(err).Error("RTC file reconciliation failed")
	}
	fenced, err := s.store.FencedSessions(ctx)
	if err != nil {
		if s.ctx.Err() == nil {
			log.WithError(err).Error("RTC fenced session scan failed")
		}
	} else {
		// Independent sessions each lock their own row. A slow settlement
		// must not consume the entire reconciliation window for its siblings.
		refreshBatch(ctx, fenced, func(ref string) {
			if err := s.store.Finish(ctx, ref, "room_generation_fenced", time.Time{}, 0, 0); err != nil && s.ctx.Err() == nil {
				log.WithError(err).WithField("session", ref).Error("RTC fenced session settlement failed")
			}
		})
	}
	refs, err := s.store.Expired(ctx)
	if err != nil {
		if s.ctx.Err() == nil {
			log.WithError(err).Error("RTC session reconciliation failed")
		}
		return
	}
	for _, ref := range refs {
		s.mu.Lock()
		p := s.peers[ref]
		s.mu.Unlock()
		if p != nil {
			p.stop("closed_or_expired")
			continue
		}
		if err := s.store.Finish(ctx, ref, "closed_or_expired", time.Time{}, 0, 0); err != nil {
			log.WithError(err).Error("RTC abandoned session settlement failed")
		}
	}
}

func (s *Service) refreshPeers() {
	s.mu.Lock()
	peers := make([]*peer, 0, len(s.peers))
	for _, p := range s.peers {
		peers = append(peers, p)
	}
	s.mu.Unlock()
	refreshBatch(s.ctx, peers, func(p *peer) {
		ctx, cancel := context.WithTimeout(s.ctx, 2*time.Second)
		validatedAt := time.Now()
		until := validatedAt.Add(3 * time.Second)
		err := p.refreshAccess(ctx, until)
		if err == nil {
			err = ctx.Err()
		}
		cancel()
		if err != nil {
			p.stop("access_or_limit")
		} else {
			p.mu.Lock()
			p.validUntil = until
			p.mu.Unlock()
		}
	})
}

func (p *peer) refreshAccess(ctx context.Context, until time.Time) error {
	if err := p.authenticate(ctx); err != nil {
		return err
	}
	connected, bytes, relayBytes := p.usage()
	view, err := p.service.store.RefreshPeer(ctx, p.session, connected, bytes, relayBytes)
	if err != nil {
		return err
	}
	if p.session.Topology == "p2p" {
		return p.checkDirect(ctx)
	}
	if err = p.applyStreams(ctx, view.Publications, view.Subscriptions, until); err != nil {
		return err
	}
	p.applyData(view.Channels, until)
	return nil
}

func (s *Service) origin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	} // authenticated non-browser harness
	parsed, err := url.Parse(origin)
	if err != nil || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	for _, allowed := range s.config.Origins {
		if origin == allowed {
			return true
		}
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return parsed.Scheme == scheme && parsed.Host == r.Host
}
func httpError(w http.ResponseWriter, err error) {
	code := http.StatusServiceUnavailable
	var typed api2go.HTTPError
	if errors.As(err, &typed) {
		code = typed.Status()
	}
	if code >= http.StatusInternalServerError {
		log.WithError(err).Error("RTC request failed")
	}
	http.Error(w, http.StatusText(code), code)
}

// Serve is called by the authenticated Daptin route. authenticate reuses the
// host middleware for token expiry; RTCService supplies resource authorization.
func (s *Service) Serve(w http.ResponseWriter, r *http.Request, reference string, authenticate func(context.Context) error) {
	if !s.origin(r) {
		http.Error(w, "origin denied", 403)
		return
	}
	user, _ := r.Context().Value("user").(*auth.SessionUser)
	authorized, err := s.store.Authorize(r.Context(), reference, user)
	if err != nil {
		httpError(w, err)
		return
	}
	if authorized.Source != "" {
		httpError(w, resourceRTCError(409))
		return
	}
	reference = authorized.Reference
	p, err := s.attach(r.Context(), reference, user, authenticate, nil)
	if err != nil {
		httpError(w, err)
		return
	}
	defer p.finish()
	if p.session.Source != "" {
		httpError(w, resourceRTCError(409))
		return
	}

	upgrader := websocket.Upgrader{HandshakeTimeout: 5 * time.Second, CheckOrigin: s.origin}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	p.mu.Lock()
	p.ws = ws
	p.mu.Unlock()
	if p.session.Topology == "p2p" {
		p.mu.Lock()
		p.connected = time.Now()
		p.mu.Unlock()
		p.run()
		return
	}
	if err = p.open(); err != nil {
		p.stop("setup_failed")
		return
	}
	setup, end := context.WithTimeout(p.ctx, 2*time.Second)
	err = p.syncStreams(setup)
	end()
	if err != nil {
		p.stop("stream_admission")
		return
	}
	p.run()
}

type peer struct {
	service        *Service
	session        resource.RTCSession
	ctx            context.Context
	cancel         context.CancelFunc
	authenticate   func(context.Context) error
	mu             sync.Mutex
	ws             *websocket.Conn
	pc             *webrtc.PeerConnection
	closing        bool
	connected      time.Time
	validUntil     time.Time
	bytes          int64
	relayBytes     int64
	relayOpening   int
	relays         map[*relayConn]bool
	channels       int
	data           map[string]*dataChannel
	lastPLI        map[string]time.Time
	lastREMB       time.Time
	remoteTracks   map[string]*webrtc.TrackRemote
	publications   map[string]resource.RTCStream
	forwarders     map[string]*forwarder
	negotiation    sync.Mutex
	taps           map[*mediaTap]bool
	dataWindow     time.Time
	dataMessages   int
	revision       int
	ackRevision    int
	reason         string
	out            chan Message
	broadcast      *broadcastPeer
	done           chan struct{}
	bandwidth      rtpBudget
	estimate       int64
	feedbackAt     time.Time
	lossAt         time.Time
	directStarted  bool   // service.mu
	directTarget   string // service.mu
	directRevision int    // service.mu
	directWaiting  bool   // service.mu
	workers        sync.WaitGroup
}

func (p *peer) closeReason() string { p.mu.Lock(); defer p.mu.Unlock(); return p.reason }
func (p *peer) usage() (time.Time, int64, int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.connected, p.bytes, p.relayBytes
}
func (p *peer) stop(reason string) {
	p.mu.Lock()
	if p.ctx.Err() == nil {
		p.reason = reason
	}
	p.cancel()
	ws := p.ws
	p.mu.Unlock()
	if ws != nil {
		_ = ws.Close()
	}
}
func (p *peer) consume(bytes int) bool {
	return p.takeBytes(bytes, false)
}
func (p *peer) takeBytes(bytes int, relay bool) bool {
	p.mu.Lock()
	if !time.Now().Before(p.validUntil) {
		p.mu.Unlock()
		p.stop("authorization_expired")
		return false
	}
	if bytes < 0 || !p.service.store.RoomLeaseValid(p.session.Room, p.session.Generation) || p.ctx.Err() != nil || int64(bytes) > p.session.MaxBytes-p.bytes-p.relayBytes {
		p.mu.Unlock()
		p.stop("access_or_byte_limit")
		return false
	}
	if relay {
		p.relayBytes += int64(bytes)
	} else {
		p.bytes += int64(bytes)
	}
	p.mu.Unlock()
	return true
}
func (p *peer) send(message Message) {
	if p.broadcast != nil {
		return
	}
	select {
	case p.out <- message:
	case <-p.ctx.Done():
	default:
		p.stop("slow_signaling")
	}
}
func (p *peer) worker(work func()) {
	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		return
	}
	p.workers.Add(1)
	p.mu.Unlock()
	go func() { defer p.workers.Done(); work() }()
}

func (p *peer) open() error {
	pc, err := p.service.api.NewPeerConnection(webrtc.Configuration{ICEServers: p.service.config.servers(p.session)})
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.pc = pc
	p.mu.Unlock()
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		p.mu.Lock()
		revision := p.revision
		p.mu.Unlock()
		if c == nil {
			p.send(Message{Version: 1, Type: "end_of_candidates", Revision: revision})
			return
		}
		candidate := c.ToJSON()
		p.send(Message{Version: 1, Type: "ice", Candidate: &candidate, Revision: revision})
	})
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateConnected {
			p.mu.Lock()
			if p.connected.IsZero() {
				p.connected = time.Now()
			}
			p.mu.Unlock()
		}
		p.send(Message{Version: 1, Type: "state", State: state.String()})
		if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed {
			p.stop("transport_closed")
		}
	})
	pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		p.mu.Lock()
		if p.remoteTracks == nil {
			p.remoteTracks = map[string]*webrtc.TrackRemote{}
		}
		key := remoteTrackKey(track.ID(), track.RID())
		duplicate := p.remoteTracks[key] != nil || len(p.remoteTracks) >= 24
		if !duplicate {
			p.remoteTracks[key] = track
		}
		p.mu.Unlock()
		if duplicate {
			p.stop("track_limit")
			return
		}
		p.worker(func() {
			defer func() { p.mu.Lock(); delete(p.remoteTracks, key); p.mu.Unlock() }()
			for {
				packet, _, err := track.ReadRTP()
				if err != nil {
					return
				}
				p.forward(track.ID(), track.RID(), track.Kind(), packet)
			}
		})
		if track.Kind() == webrtc.RTPCodecTypeVideo {
			p.worker(func() {
				ticker := time.NewTicker(2 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-p.ctx.Done():
						return
					case <-ticker.C:
						p.requestKeyframeRID(track.ID(), track.RID())
					}
				}
			})
		}

	})
	pc.OnDataChannel(p.openData)
	return nil
}

// attach and finish own every Pion peer, independently of signaling transport.
func (s *Service) attach(ctx context.Context, reference string, user *auth.SessionUser, authenticate func(context.Context) error, broadcast *broadcastPeer) (*peer, error) {
	s.mu.Lock()
	if s.stopping || s.api == nil || s.ctx == nil {
		s.mu.Unlock()
		return nil, resourceRTCError(503)
	}
	if len(s.peers) >= s.config.MaxSessions || s.peers[reference] != nil {
		s.mu.Unlock()
		return nil, resourceRTCError(409)
	}
	// Serialize claim with other attachments; no transport exists until its
	// resource transition has committed.
	session, err := s.store.Claim(ctx, reference, user)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	ctx, cancel := context.WithDeadline(s.ctx, session.Deadline)
	p := &peer{service: s, session: session, ctx: ctx, cancel: cancel, authenticate: authenticate,
		broadcast: broadcast, out: make(chan Message, 128), done: make(chan struct{}), reason: "disconnect", validUntil: time.Now().Add(3 * time.Second)}
	s.peers[reference] = p
	s.active.Add(1)
	s.mu.Unlock()
	return p, nil
}
func resourceRTCError(code int) error { return api2go.NewHTTPError(nil, http.StatusText(code), code) }
func (p *peer) finish() {
	defer close(p.done)

	p.stop("disconnect")
	p.mu.Lock()
	p.closing = true
	pc := p.pc
	p.mu.Unlock()
	if pc != nil {
		_ = pc.Close()
	}
	p.closeForwarders()
	p.workers.Wait()
	connected, bytes, relayBytes := p.usage()
	settleCtx, finish := context.WithTimeout(context.Background(), 3*time.Second)
	defer finish()
	if err := p.service.store.Finish(settleCtx, p.session.Reference, p.closeReason(), connected, bytes, relayBytes); err != nil {
		log.WithError(err).Error("RTC session settlement deferred to reconciliation")
	}
	p.service.mu.Lock()
	delete(p.service.peers, p.session.Reference)
	p.service.mu.Unlock()
	p.service.active.Done()
}
