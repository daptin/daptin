package main

import (
	"fmt"
	"net"
	"testing"
)

func TestTransportE2EMembershipPortRejectsOccupiedSockets(t *testing.T) {
	for _, network := range []string{"tcp", "udp"} {
		t.Run(network, func(t *testing.T) {
			var port int
			if network == "tcp" {
				occupied, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer occupied.Close()
				port = occupied.Addr().(*net.TCPAddr).Port
			} else {
				// Allocate TCP first: UDP :0 can choose an existing TCP
				// listener's port, which would not exercise the UDP rejection.
				for attempt := 0; attempt < 100; attempt++ {
					tcp, err := net.Listen("tcp4", "127.0.0.1:0")
					if err != nil {
						t.Fatal(err)
					}
					occupied, err := net.ListenPacket("udp4", tcp.Addr().String())
					if err == nil {
						port = tcp.Addr().(*net.TCPAddr).Port
						defer occupied.Close()
					}
					tcp.Close()
					if port != 0 {
						break
					}
				}
				if port == 0 {
					t.Fatal("allocate UDP-only occupied port")
				}
			}
			if transportE2EMembershipPortAvailable(port) {
				t.Fatalf("accepted occupied %s membership port %d", network, port)
			}
			if network == "udp" {
				// A failed UDP probe must release the temporary TCP listener.
				tcp, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
				if err != nil {
					t.Fatalf("failed probe retained TCP socket: %v", err)
				}
				tcp.Close()
			}
		})
	}
}

func TestTransportE2EPortPairReleasesSocketsAndTracksUsedPorts(t *testing.T) {
	used := map[int]bool{}
	for i := 0; i < 8; i++ {
		port := freeTransportE2EPortPair(t, used)
		if !used[port] || !used[port+1] || len(used) != 2*(i+1) {
			t.Fatalf("pair reused or not tracked: port=%d used=%v", port, used)
		}
		// All three probes must be released so the child can bind them.
		cache, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			t.Fatal(err)
		}
		member, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port+1))
		if err != nil {
			cache.Close()
			t.Fatal(err)
		}
		udp, err := net.ListenPacket("udp4", fmt.Sprintf("127.0.0.1:%d", port+1))
		if err != nil {
			cache.Close()
			member.Close()
			t.Fatal(err)
		}
		udp.Close()
		member.Close()
		cache.Close()
	}
}

// Each scenario has its own used map, but delayed cluster members and process
// replacement can bind their listeners after another scenario allocates ports.
func TestTransportE2EPortsDoNotOverlapAcrossFixtures(t *testing.T) {
	allocated := map[int]bool{}
	for i := 0; i < 256; i++ {
		used := map[int]bool{}
		http := freeTransportE2EPort(t, used)
		cache := freeTransportE2EPortPair(t, used)
		for _, port := range []int{http, cache, cache + 1} {
			if allocated[port] {
				t.Fatalf("independent fixture reused allocated port %d at fixture %d", port, i)
			}
			allocated[port] = true
		}
	}
}

func TestTransportE2EPortAllocationsReleaseOnCleanup(t *testing.T) {
	var http, cache int
	t.Run("fixture", func(t *testing.T) {
		used := map[int]bool{}
		http = freeTransportE2EPort(t, used)
		cache = freeTransportE2EPortPair(t, used)
	})
	transportE2EPorts.Lock()
	defer transportE2EPorts.Unlock()
	for _, port := range []int{http, cache, cache + 1} {
		if transportE2EPorts.used[port] {
			t.Errorf("fixture cleanup retained port allocation %d", port)
		}
	}
}
