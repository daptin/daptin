package rtc

import (
	"github.com/pion/rtp"
	"net"
	"strings"
	"testing"
)

func TestRTPSourcesUseExplicitBindings(t *testing.T) {
	valid := RTPSource{Listen: "127.0.0.1:7885", Peers: []string{"127.0.0.1/32"}, Kind: "video", SSRC: 73, PayloadType: 96}
	cfg := DefaultConfig()
	cfg.Sources = map[string]RTPSource{"camera": valid}
	if e := cfg.Validate(); e != nil {
		t.Fatal(e)
	}
	source := cfg.Sources["camera"]
	packet := &rtp.Packet{Header: rtp.Header{Version: 2, SSRC: 73, PayloadType: 96}, Payload: []byte{1}}
	if !source.accepts(&net.UDPAddr{IP: net.ParseIP("127.0.0.1")}, packet) {
		t.Fatal("configured source rejected")
	}
	if source.accepts(&net.UDPAddr{IP: net.ParseIP("127.0.0.2")}, packet) {
		t.Fatal("network allowlist bypass")
	}
	packet.SSRC = 74
	if source.accepts(&net.UDPAddr{IP: net.ParseIP("127.0.0.1")}, packet) {
		t.Fatal("SSRC binding bypass")
	}
	for _, mutate := range []func(*RTPSource){func(s *RTPSource) { s.Listen = "localhost:7885" }, func(s *RTPSource) { s.Listen = "127.0.0.1:0" }, func(s *RTPSource) { s.Peers = nil }, func(s *RTPSource) { s.Peers = []string{"http://example.test"} }, func(s *RTPSource) { s.SSRC = 0 }, func(s *RTPSource) { s.Kind = "h264" }, func(s *RTPSource) { s.PayloadType = 200 }} {
		bad := valid
		mutate(&bad)
		cfg.Sources = map[string]RTPSource{"camera": bad}
		if cfg.Validate() == nil {
			t.Fatal("accepted invalid source policy")
		}
	}
}

func TestDirectRoomConfigurationCanonicalizesReferences(t *testing.T) {
	cfg := DefaultConfig()
	ref := "01a2c84f-05a6-750c-be54-6ad71735f7ab"
	cfg.DirectRooms = []string{ref, strings.ToUpper(ref)}
	if cfg.Validate() == nil {
		t.Fatal("duplicate room identity accepted")
	}
}
