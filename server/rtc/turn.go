package rtc

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/daptin/daptin/server/resource"
	"github.com/pion/stun/v4"
	"github.com/pion/turn/v5"
	"github.com/pion/webrtc/v4"
)

// TURNConfig is backend configuration. TURN adapts the already admitted RTC
// peer, including its current account/room lease and reserved generic budget.
type TURNConfig struct {
	Listen       string      `json:"listen"`
	PublicIP     string      `json:"public_ip,omitempty"`
	Hostname     string      `json:"hostname,omitempty"`
	TLSListen    string      `json:"tls_listen,omitempty"`
	TLSConfig    *tls.Config `json:"-"`
	MinPort      uint16      `json:"min_port"`
	MaxPort      uint16      `json:"max_port"`
	CredentialID string      `json:"credential_id"`
	Peers        []string    `json:"peers"`
	secret       []byte
	networks     []*net.IPNet
}

// TURNAddress is the public relay address in this member's backend configuration.
type TURNAddress struct {
	PublicIP string `json:"public_ip"`
	Hostname string `json:"hostname,omitempty"`
}

func (c *TURNConfig) validate() error {
	host, port, e := net.SplitHostPort(c.Listen)
	n, pe := strconv.Atoi(port)
	if e != nil || pe != nil || n < 0 || n > 65535 || net.ParseIP(host) == nil || net.ParseIP(c.PublicIP) == nil || c.MinPort < 1024 || c.MaxPort < c.MinPort || int(c.MaxPort)-int(c.MinPort) > 4095 || len(c.Peers) == 0 || len(c.Peers) > 16 {
		return errors.New("native TURN requires literal listen/public IPs, bounded relay ports and peer CIDRs")
	}
	if _, err := strictReference(c.CredentialID); err != nil {
		return err
	}
	if net.ParseIP(c.PublicIP).IsUnspecified() || net.ParseIP(c.PublicIP).IsMulticast() {
		return errors.New("native TURN public IP must be a unicast address")
	}
	if c.TLSListen != "" {
		host, port, err := net.SplitHostPort(c.TLSListen)
		n, e := strconv.Atoi(port)
		if err != nil || e != nil || n < 0 || n > 65535 || net.ParseIP(host) == nil || c.Hostname == "" || strings.ContainsAny(c.Hostname, "/: ") {
			return errors.New("native TURN TLS requires a literal listen address and backend hostname")
		}
	}
	c.networks = nil
	for _, value := range c.Peers {
		_, network, err := net.ParseCIDR(value)
		if err != nil {
			return errors.New("native TURN peers must be CIDRs")
		}
		c.networks = append(c.networks, network)
	}
	return nil
}

type nativeTURN struct {
	s           *Service
	server      *turn.Server
	mu          sync.Mutex
	closing     bool
	closeOnce   sync.Once
	clients     map[string]*peer // TURN allocation tuple -> existing admitted peer
	connections map[string]*turnTCPConn
	slots       chan struct{}
	generator   *turn.RelayAddressGeneratorPortRange
	url         string
	tlsURL      string
	port        string
	tlsPort     string
	tlsConfig   *tls.Config
}

func (n *nativeTURN) close() {
	n.closeOnce.Do(func() {
		n.mu.Lock()
		n.closing = true
		connections := make([]*turnTCPConn, 0, len(n.connections))
		for _, c := range n.connections {
			connections = append(connections, c)
		}
		n.mu.Unlock()
		_ = n.server.Close()
		for _, c := range connections {
			_ = c.Close()
		}
	})
}

func (s *Service) clientICEServers(session resource.RTCSession) []webrtc.ICEServer {
	servers := s.config.servers(session)
	if s.turn != nil {
		s.turn.mu.Lock()
		defer s.turn.mu.Unlock()
		username := strconv.FormatInt(session.Deadline.Unix(), 10) + ":" + session.Reference
		urls := []string{s.turn.url + "?transport=udp", s.turn.url + "?transport=tcp"}
		if s.turn.tlsURL != "" {
			urls = append(urls, s.turn.tlsURL+"?transport=tcp")
		}
		servers = append(servers, webrtc.ICEServer{URLs: urls, Username: username, Credential: turnPassword(s.config.TURN.secret, username)})
	}
	return servers
}

func (s *Service) relayPeer(ref string) *peer {
	s.mu.Lock()
	p := s.peers[ref]
	stopping := s.stopping
	s.mu.Unlock()
	if stopping || p == nil {
		return nil
	}
	p.mu.Lock()
	valid := p.ctx.Err() == nil && time.Now().Before(p.validUntil)
	p.mu.Unlock()
	if !valid || !s.store.RoomLeaseValid(p.session.Room, p.session.Generation) {
		return nil
	}
	return p
}

func (s *Service) openTURN() error {
	c := s.config.TURN
	if len(c.secret) < 32 {
		return errors.New("native TURN credential was not loaded")
	}
	conn, err := net.ListenPacket("udp", c.Listen)
	if err != nil {
		return err
	}
	host, _, _ := net.SplitHostPort(c.Listen)
	_, port, _ := net.SplitHostPort(conn.LocalAddr().String())
	n := &nativeTURN{s: s, clients: map[string]*peer{}, connections: map[string]*turnTCPConn{}, slots: make(chan struct{}, s.config.MaxSessions*4), url: "turn:" + net.JoinHostPort(c.PublicIP, port), port: port, generator: &turn.RelayAddressGeneratorPortRange{RelayAddress: net.ParseIP(c.PublicIP), Address: host, MinPort: c.MinPort, MaxPort: c.MaxPort}}
	tcp, err := net.Listen("tcp", net.JoinHostPort(host, port))
	if err != nil {
		_ = conn.Close()
		return err
	}
	listeners := []turn.ListenerConfig{{Listener: &turnTCPListener{Listener: tcp, turn: n}, RelayAddressGenerator: n, PermissionHandler: n.allowedPeer}}
	if c.TLSListen != "" {
		if c.TLSConfig == nil {
			_ = tcp.Close()
			_ = conn.Close()
			return errors.New("native TURN TLS certificate was not loaded")
		}
		// TURN authenticates admitted sessions with message integrity, not client
		// certificates. The shared certificate manager also serves mTLS-capable
		// protocols, so adapt its certificate without inheriting their policy.
		tlsConfig := c.TLSConfig.Clone()
		tlsConfig.ClientAuth = tls.NoClientCert
		if tlsConfig.MinVersion < tls.VersionTLS12 {
			tlsConfig.MinVersion = tls.VersionTLS12
		}
		n.tlsConfig = tlsConfig
		listener, e := tls.Listen("tcp", c.TLSListen, &tls.Config{MinVersion: tls.VersionTLS12, GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			n.mu.Lock()
			defer n.mu.Unlock()
			return n.tlsConfig, nil
		}})
		if e != nil {
			_ = tcp.Close()
			_ = conn.Close()
			return e
		}
		_, tlsPort, _ := net.SplitHostPort(listener.Addr().String())
		n.tlsPort = tlsPort
		n.tlsURL = "turns:" + net.JoinHostPort(c.Hostname, tlsPort)
		listeners = append(listeners, turn.ListenerConfig{Listener: &turnTCPListener{Listener: listener, turn: n}, RelayAddressGenerator: n, PermissionHandler: n.allowedPeer})
	}
	server, err := turn.NewServer(turn.ServerConfig{Realm: "daptin", AllocationLifetime: time.Minute, AuthHandler: func(request *turn.RequestAttributes) (string, []byte, bool) {
		parts := strings.Split(request.Username, ":")
		if len(parts) != 2 || request.Realm != "daptin" {
			return "", nil, false
		}
		p := s.relayPeer(parts[1])
		if p == nil || parts[0] != strconv.FormatInt(p.session.Deadline.Unix(), 10) || !time.Now().Before(p.session.Deadline) {
			return "", nil, false
		}
		return p.session.Reference, turn.GenerateAuthKey(request.Username, "daptin", turnPassword(c.secret, request.Username)), true
	}, ListenerConfigs: listeners, PacketConnConfigs: []turn.PacketConnConfig{{PacketConn: &turnListener{PacketConn: conn, turn: n}, RelayAddressGenerator: n, PermissionHandler: n.allowedPeer}}, EventHandler: turn.EventHandler{OnAllocationCreated: func(src, dst net.Addr, protocol, user, realm string, relay net.Addr, port int) {
		p := s.relayPeer(user)
		if p != nil {
			n.mu.Lock()
			n.clients[relayClientKey(src)] = p
			conn := n.connections[relayClientKey(src)]
			n.mu.Unlock()
			if conn != nil {
				_ = conn.SetDeadline(p.session.Deadline)
			}
		}
	}, OnAllocationDeleted: func(src, dst net.Addr, protocol, user, realm string) {
		n.mu.Lock()
		conn := n.connections[relayClientKey(src)]
		if p := n.clients[relayClientKey(src)]; p != nil && p.session.Reference == user {
			delete(n.clients, relayClientKey(src))
		}
		n.mu.Unlock()
		if conn != nil {
			_ = conn.Close()
		}
	}}})
	if err != nil {
		_ = conn.Close()
		for _, listener := range listeners {
			_ = listener.Listener.Close()
		}
		return err
	}
	n.server = server
	s.turn = n
	return nil
}

func relayClientKey(addr net.Addr) string { return addr.Network() + "|" + addr.String() }
func (n *nativeTURN) allowedPeer(_ net.Addr, ip net.IP) bool {
	for _, network := range n.s.config.TURN.networks {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

func (n *nativeTURN) Validate() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.generator.Validate()
}
func (*nativeTURN) AllocateListener(turn.AllocateListenerConfig) (net.Listener, net.Addr, error) {
	return nil, nil, errors.New("native TURN supports UDP relay allocations")
}
func (*nativeTURN) AllocateConn(turn.AllocateConnConfig) (net.Conn, error) {
	return nil, errors.New("native TURN supports UDP relay allocations")
}
func (n *nativeTURN) AllocatePacketConn(conf turn.AllocateListenerConfig) (net.PacketConn, net.Addr, error) {
	p := n.s.relayPeer(conf.UserID)
	if p == nil {
		return nil, nil, errors.New("RTC relay session unavailable")
	}
	c := n.s.config.TURN
	if conf.RequestedPort != 0 && (conf.RequestedPort < int(c.MinPort) || conf.RequestedPort > int(c.MaxPort)) {
		return nil, nil, errors.New("relay port outside configured range")
	}
	p.mu.Lock()
	if len(p.relays)+p.relayOpening >= 4 {
		p.mu.Unlock()
		return nil, nil, errors.New("RTC relay allocation limit")
	}
	p.relayOpening++
	p.mu.Unlock()
	n.mu.Lock()
	var conn net.PacketConn
	var addr net.Addr
	var err error
	if n.closing {
		err = net.ErrClosed
	} else {
		conn, addr, err = n.generator.AllocatePacketConn(conf)
	}
	n.mu.Unlock()
	p.mu.Lock()
	p.relayOpening--
	if err != nil {
		p.mu.Unlock()
		return nil, nil, err
	}
	r := &relayConn{PacketConn: conn, p: p}
	if p.relays == nil {
		p.relays = map[*relayConn]bool{}
	}
	p.relays[r] = true
	p.mu.Unlock()
	r.stop = context.AfterFunc(p.ctx, func() { _ = conn.Close() })
	return r, addr, nil
}

type relayConn struct {
	net.PacketConn
	p    *peer
	once sync.Once
	stop func() bool
}

func (r *relayConn) ReadFrom(b []byte) (int, net.Addr, error) {
	n, addr, err := r.PacketConn.ReadFrom(b)
	if err == nil && !r.p.takeBytes(0, true) {
		return 0, nil, io.ErrClosedPipe
	}
	return n, addr, err
}
func (r *relayConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	if !r.p.takeBytes(len(b), true) {
		return 0, io.ErrClosedPipe
	}
	return r.PacketConn.WriteTo(b, addr)
}
func (r *relayConn) Close() error {
	var err error
	r.once.Do(func() { r.stop(); err = r.PacketConn.Close(); r.p.mu.Lock(); delete(r.p.relays, r); r.p.mu.Unlock() })
	if errors.Is(err, net.ErrClosed) {
		err = nil
	}
	return err
}

// Meter peer -> client only after Pion has checked TURN channel/permission.
// Unsolicited datagrams received at a relay port must not spend a user's quota.
type turnListener struct {
	net.PacketConn
	turn *nativeTURN
}

func (c *turnListener) WriteTo(b []byte, addr net.Addr) (int, error) {
	size := relayedPayloadSize(b)
	if size > 0 {
		c.turn.mu.Lock()
		p := c.turn.clients[relayClientKey(addr)]
		c.turn.mu.Unlock()
		if p == nil || !p.takeBytes(size, true) {
			return 0, io.ErrClosedPipe
		}
	}
	return c.PacketConn.WriteTo(b, addr)
}

type turnTCPListener struct {
	net.Listener
	turn *nativeTURN
}

func (l *turnTCPListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.turn.slots <- struct{}{}:
		default:
			_ = conn.Close()
			continue
		}
		_ = conn.SetDeadline(time.Now().Add(time.Duration(l.turn.s.config.SetupSeconds) * time.Second))
		wrapped := &turnTCPConn{Conn: conn, turn: l.turn}
		l.turn.mu.Lock()
		if l.turn.closing {
			l.turn.mu.Unlock()
			_ = wrapped.Close()
			return nil, net.ErrClosed
		}
		l.turn.connections[relayClientKey(conn.RemoteAddr())] = wrapped
		l.turn.mu.Unlock()
		return wrapped, nil
	}
}

type turnTCPConn struct {
	net.Conn
	turn *nativeTURN
	once sync.Once
}

func (c *turnTCPConn) Close() error {
	var err error
	c.once.Do(func() {
		err = c.Conn.Close()
		<-c.turn.slots
		c.turn.mu.Lock()
		if c.turn.connections[relayClientKey(c.RemoteAddr())] == c {
			delete(c.turn.connections, relayClientKey(c.RemoteAddr()))
		}
		c.turn.mu.Unlock()
	})
	return err
}
func (c *turnTCPConn) Write(b []byte) (int, error) {
	if size := relayedPayloadSize(b); size > 0 {
		c.turn.mu.Lock()
		p := c.turn.clients[relayClientKey(c.RemoteAddr())]
		c.turn.mu.Unlock()
		if p == nil || !p.takeBytes(size, true) {
			return 0, io.ErrClosedPipe
		}
	}
	return c.Conn.Write(b)
}
func relayedPayloadSize(b []byte) int {
	if len(b) >= 4 && binary.BigEndian.Uint16(b[:2])&0xc000 == 0x4000 {
		n := int(binary.BigEndian.Uint16(b[2:4]))
		if n <= len(b)-4 {
			return n
		}
		return 0
	}
	if !stun.IsMessage(b) {
		return 0
	}
	m := &stun.Message{Raw: b}
	if m.Decode() != nil || m.Type != stun.NewType(stun.MethodData, stun.ClassIndication) {
		return 0
	}
	data, err := m.Get(stun.AttrData)
	if err != nil {
		return 0
	}
	return len(data)
}

// Existing relay sockets and TLS connections retain their negotiated state.
func (n *nativeTURN) updateNodeAddress(address TURNAddress, certificate *tls.Config) error {
	var tlsConfig *tls.Config
	if certificate != nil {
		tlsConfig = certificate.Clone()
		tlsConfig.ClientAuth = tls.NoClientCert
		if tlsConfig.MinVersion < tls.VersionTLS12 {
			tlsConfig.MinVersion = tls.VersionTLS12
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closing {
		return net.ErrClosed
	}
	n.generator.RelayAddress = net.ParseIP(address.PublicIP)
	n.url = "turn:" + net.JoinHostPort(address.PublicIP, n.port)
	if n.tlsPort != "" {
		n.tlsURL = "turns:" + net.JoinHostPort(address.Hostname, n.tlsPort)
		n.tlsConfig = tlsConfig
	}
	return nil
}
