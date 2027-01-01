package rtc

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/daptin/daptin/server/resource"
	"github.com/google/uuid"
	"github.com/pion/logging"
	"github.com/pion/turn/v5"
)

func nativeTURNFixture(t *testing.T) (*Service, *peer) {
	t.Helper()
	certificate := httptest.NewTLSServer(nil)
	defer certificate.Close()
	cfg := DefaultConfig()
	cfg.UDPAddress = "127.0.0.1:0"
	cfg.TURN = &TURNConfig{Listen: "127.0.0.1:0", PublicIP: "127.0.0.1", CredentialID: uuid.NewString(), MinPort: 49000, MaxPort: 49100, Peers: []string{"127.0.0.0/8"}, secret: []byte(strings.Repeat("test-key", 8)), TLSListen: "127.0.0.1:0", Hostname: "example.com", TLSConfig: certificate.TLS.Clone()}
	cfg.TURN.TLSConfig.ClientAuth = tls.RequireAndVerifyClientCert // shared manager policy must not become TURN identity
	s, err := New(resource.NewRTCService(nil, true, time.Minute, time.Second, 1<<20), cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &peer{service: s, ctx: ctx, cancel: cancel, session: resource.RTCSession{Reference: uuid.NewString(), Deadline: time.Now().Add(time.Minute), MaxBytes: 1 << 20}, validUntil: time.Now().Add(time.Minute), out: make(chan Message, 128)}
	s.mu.Lock()
	s.peers[p.session.Reference] = p
	s.mu.Unlock()
	t.Cleanup(func() { p.stop("test"); s.turn.close(); _ = s.mux.Close() })
	return s, p
}

func TestNativeTURNRelaysUDPAndTCPWithSessionBudget(t *testing.T) {
	for _, network := range []string{"udp", "tcp", "tls"} {
		t.Run(network, func(t *testing.T) {
			s, p := nativeTURNFixture(t)
			issued := s.clientICEServers(p.session)[0]
			addr := strings.TrimPrefix(s.turn.url, "turn:")
			var control net.PacketConn
			var err error
			if network == "udp" {
				control, err = net.ListenPacket("udp4", "127.0.0.1:0")
			} else {
				var conn net.Conn
				if network == "tcp" {
					conn, err = net.Dial("tcp", addr)
				} else {
					pool := x509.NewCertPool()
					for _, cert := range s.config.TURN.TLSConfig.Certificates {
						parsed, e := x509.ParseCertificate(cert.Certificate[0])
						if e != nil {
							t.Fatal(e)
						}
						pool.AddCert(parsed)
					}
					_, port, _ := net.SplitHostPort(strings.TrimPrefix(s.turn.tlsURL, "turns:"))
					addr = net.JoinHostPort("127.0.0.1", port)
					conn, err = tls.Dial("tcp", addr, &tls.Config{RootCAs: pool, ServerName: "example.com", MinVersion: tls.VersionTLS12})
				}
				if err == nil {
					control = turn.NewSTUNConn(conn)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			defer control.Close()
			logger := logging.NewDefaultLoggerFactory()
			client, err := turn.NewClient(&turn.ClientConfig{Conn: control, TURNServerAddr: addr, Username: issued.Username, Password: issued.Credential.(string), Realm: "daptin", LoggerFactory: logger, RTO: 100 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			if err = client.Listen(); err != nil {
				t.Fatal(err)
			}
			relay, err := client.Allocate()
			if err != nil {
				t.Fatal(err)
			}
			defer relay.Close()
			echo, err := net.ListenPacket("udp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer echo.Close()
			go func() {
				b := make([]byte, 100)
				for {
					n, a, e := echo.ReadFrom(b)
					if e != nil {
						return
					}
					_, _ = echo.WriteTo(b[:n], a)
				}
			}()
			_ = relay.SetDeadline(time.Now().Add(3 * time.Second))
			if _, err = relay.WriteTo([]byte("daptin-relay-test"), echo.LocalAddr()); err != nil {
				t.Fatal(err)
			}
			b := make([]byte, 100)
			n, _, err := relay.ReadFrom(b)
			if err != nil || string(b[:n]) != "daptin-relay-test" {
				t.Fatalf("relay: %q %v", b[:n], err)
			}
			_, payload, relayed := p.usage()
			if payload != 0 || relayed != 2*int64(len("daptin-relay-test")) {
				t.Fatalf("relay mislabeled/double counted payload=%d relay=%d", payload, relayed)
			}
			oldRelay := relay.LocalAddr().String()
			if err := s.turn.updateNodeAddress(TURNAddress{PublicIP: "127.0.0.2", Hostname: "updated.example.com"}, s.config.TURN.TLSConfig); err != nil {
				t.Fatal(err)
			}
			updated := s.clientICEServers(p.session)[0]
			if !strings.Contains(updated.URLs[0], "127.0.0.2:") || !strings.Contains(updated.URLs[2], "updated.example.com:") {
				t.Fatal("new ICE servers not applied", updated)
			}
			if relay.LocalAddr().String() != oldRelay {
				t.Fatal("existing allocation changed")
			}
			if _, err := relay.WriteTo([]byte("still-connected"), echo.LocalAddr()); err != nil {
				t.Fatal(err)
			}
			if n, _, err := relay.ReadFrom(b); err != nil || string(b[:n]) != "still-connected" {
				t.Fatal("live allocation interrupted", err)
			}
			_, _, relayed = p.usage()
			rogue, rogueErr := net.ListenPacket("udp4", "127.0.0.2:0")
			if rogueErr == nil {
				defer rogue.Close()
				_, _ = rogue.WriteTo([]byte("unpermitted"), relay.LocalAddr())
				time.Sleep(50 * time.Millisecond)
				_, _, after := p.usage()
				if after != relayed {
					t.Fatal("unpermitted datagrams spent quota")
				}
			} else {
				t.Log("second loopback address unavailable; continuing relay revocation check")
			}

			p.stop("revoked")
			deadline := time.Now().Add(time.Second)
			for s.turn.server.AllocationCount() != 0 {
				if time.Now().After(deadline) {
					t.Fatal("revoked session retained a TURN allocation")
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

func TestNativeTURNWireFramingAndSharedCeiling(t *testing.T) {
	if relayedPayloadSize([]byte{0x40, 0, 0, 2, 1, 2}) != 2 || relayedPayloadSize([]byte{0x40, 0, 0, 9, 1}) != 0 {
		t.Fatal("channel framing")
	}
	s, p := nativeTURNFixture(t)
	p.session.MaxBytes = 10
	if !p.consume(4) || !p.takeBytes(6, true) || p.takeBytes(1, true) {
		t.Fatal("payload and native relay did not share the admitted ceiling")
	}
	if s.relayPeer(p.session.Reference) != nil {
		t.Fatal("exhausted peer remained usable for TURN")
	}
}

func TestNativeTURNRequiresLiveAdmissionAndBoundsAllocations(t *testing.T) {
	s, p := nativeTURNFixture(t)
	conf := turn.AllocateListenerConfig{UserID: uuid.NewString(), Network: "udp4", RequestedPort: 0}
	if conn, _, err := s.turn.AllocatePacketConn(conf); err == nil {
		conn.Close()
		t.Fatal("unadmitted session allocated a relay")
	}
	conf.UserID = p.session.Reference
	conf.RequestedPort = 1
	if conn, _, err := s.turn.AllocatePacketConn(conf); err == nil {
		conn.Close()
		t.Fatal("relay escaped configured port range")
	}
	conf.RequestedPort = 0
	conns := []net.PacketConn{}
	defer func() {
		for _, conn := range conns {
			_ = conn.Close()
		}
	}()
	for i := 0; i < 4; i++ {
		conn, _, err := s.turn.AllocatePacketConn(conf)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, conn)
	}
	if conn, _, err := s.turn.AllocatePacketConn(conf); err == nil {
		conn.Close()
		t.Fatal("session exceeded relay allocation cap")
	}
	if s.turn.allowedPeer(nil, net.ParseIP("192.0.2.1")) {
		t.Fatal("backend peer CIDR was ignored")
	}
	p.mu.Lock()
	p.validUntil = time.Now().Add(-time.Second)
	p.mu.Unlock()
	if conn, _, err := s.turn.AllocatePacketConn(conf); err == nil {
		conn.Close()
		t.Fatal("expired authorization lease allocated a relay")
	}
}

func TestNativeTURNDrainClosesUnauthenticatedTCP(t *testing.T) {
	s, _ := nativeTURNFixture(t)
	conn, err := net.Dial("tcp", strings.TrimPrefix(s.turn.url, "turn:"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	deadline := time.Now().Add(time.Second)
	for {
		s.turn.mu.Lock()
		n := len(s.turn.connections)
		s.turn.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("control connection was not tracked")
		}
		time.Sleep(time.Millisecond)
	}
	s.turn.close()
	s.turn.close()
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("drain retained an unauthenticated control connection")
	} else if e, ok := err.(net.Error); ok && e.Timeout() {
		t.Fatal("drain did not close TCP")
	}
	s.turn.mu.Lock()
	defer s.turn.mu.Unlock()
	if len(s.turn.connections) != 0 || len(s.turn.slots) != 0 {
		t.Fatal("drain retained control slots")
	}
}

func TestNativeTURNStartupFailureReleasesListeners(t *testing.T) {
	for _, failure := range []string{"tcp", "tls"} {
		t.Run(failure, func(t *testing.T) {
			s, p := nativeTURNFixture(t)
			p.stop("fixture")
			s.turn.close()
			_ = s.mux.Close()
			blocker, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer blocker.Close()
			mux, err := net.ListenPacket("udp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			cfg := s.config
			cfg.UDPAddress = mux.LocalAddr().String()
			_ = mux.Close()
			relay, err := net.ListenPacket("udp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			cfg.TURN.Listen = relay.LocalAddr().String()
			_ = relay.Close()
			if failure == "tcp" {
				cfg.TURN.Listen = blocker.Addr().String()
			} else {
				cfg.TURN.TLSListen = blocker.Addr().String()
			}
			if candidate, err := New(s.store, cfg, true); err == nil {
				candidate.turn.close()
				_ = candidate.mux.Close()
				t.Fatal("occupied listener did not fail startup")
			}
			for _, address := range []string{cfg.UDPAddress, cfg.TURN.Listen} {
				conn, err := net.ListenPacket("udp4", address)
				if err != nil {
					t.Fatalf("startup rollback retained %s: %v", address, err)
				}
				_ = conn.Close()
			}
			if failure == "tls" {
				conn, err := net.Listen("tcp", cfg.TURN.Listen)
				if err != nil {
					t.Fatal("TLS startup failure retained TURN TCP listener", err)
				}
				_ = conn.Close()
			}
		})
	}
}
