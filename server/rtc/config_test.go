package rtc

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNativeTURNBackendAddressFields(t *testing.T) {
	cfg := DefaultConfig()
	decoder := json.NewDecoder(strings.NewReader(`{"turn":{"listen":"127.0.0.1:3478","public_ip":"203.0.113.10","hostname":"rtc.example.com","tls_listen":"127.0.0.1:5349","min_port":49160,"max_port":49215,"credential_id":"11111111-1111-4111-8111-111111111111","peers":["127.0.0.0/8"]}}`))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg.TURN.PublicIP != "203.0.113.10" || cfg.TURN.Hostname != "rtc.example.com" {
		t.Fatal("backend addresses were not loaded")
	}
	for _, ip := range []string{"", "0.0.0.0", "224.0.0.1", "rtc.example.com"} {
		cfg.TURN.PublicIP = ip
		if err := cfg.Validate(); err == nil {
			t.Fatalf("accepted invalid public IP %q", ip)
		}
	}
	cfg.TURN.PublicIP = "203.0.113.10"
	cfg.TURN.Hostname = ""
	if err := cfg.Validate(); err == nil {
		t.Fatal("TLS accepted without a backend hostname")
	}
}

func TestRTCMemberOwnBackendConfiguration(t *testing.T) {
	cfg := DefaultConfig()
	cfg.TURN = &TURNConfig{Listen: "0.0.0.0:3478", TLSListen: "0.0.0.0:5349", MinPort: 49160, MaxPort: 49215, CredentialID: "11111111-1111-4111-8111-111111111111", Peers: []string{"10.0.0.0/8"}}
	original := cfg.TURN
	var node nodeConfig
	if err := decodeBackendConfig(`{"endpoint":"https://local.example.com","turn":{"public_ip":"203.0.113.10","hostname":"turn.example.com"}}`, &node); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.applyNodeConfig(`{"endpoint":"https://local.example.com","turn":{"public_ip":"203.0.113.10","hostname":"turn.example.com"}}`); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg.Endpoint != node.Endpoint || cfg.TURN.PublicIP != node.TURN.PublicIP || cfg.TURN == original || original.PublicIP != "" {
		t.Fatal("node settings mutated shared policy")
	}
	for _, raw := range []string{`{"nodes":{}}`, `{"node_keys":{}}`, `{"turn":{"addresses":{}}}`, `null`, `{} {}`} {
		c := DefaultConfig()
		if decodeBackendConfig(raw, &c) == nil {
			t.Fatal("manual directory or malformed config accepted", raw)
		}
	}
	for _, endpoint := range []string{"https://user:secret@host", "https://host/path", "ftp://host"} {
		raw, _ := json.Marshal(map[string]string{"endpoint": endpoint})
		if _, err := cfg.applyNodeConfig(string(raw)); err == nil {
			t.Fatal("invalid endpoint accepted", endpoint)
		}
	}
	standalone := DefaultConfig()
	if _, err := standalone.applyNodeConfig(`{}`); err != nil {
		t.Fatal(err)
	}
	_, err := standalone.applyNodeConfig(`{"turn":{"public_ip":"203.0.113.10"}}`)
	if err == nil && standalone.Validate() == nil {
		t.Fatal("address enabled unconfigured TURN")
	}
}

func TestRTCNodeOverridesReplaceCollectionsAndPreserveDefaults(t *testing.T) {
	c := DefaultConfig()
	c.Origins = []string{"https://shared.example.com"}
	c.Sources = map[string]RTPSource{"shared": {Kind: "video"}}
	enabled, err := c.applyNodeConfig(`{"enabled":true,"udp_address":"127.0.0.1:12345","max_sessions":7,"origins":[],"rtp_sources":{}}`)
	if err != nil || enabled == nil || !*enabled || c.MaxSessions != 7 || c.UDPAddress != "127.0.0.1:12345" || c.SessionSeconds != 300 || len(c.Sources) != 0 || len(c.Origins) != 0 {
		t.Fatalf("override: %+v %v", c, err)
	}
	if _, err = c.applyNodeConfig(`{"max_bytes":0}`); err != nil {
		t.Fatal(err)
	}
	if c.Validate() == nil {
		t.Fatal("explicit invalid zero inherited shared limit")
	}
	c = DefaultConfig()
	c.TURN = &TURNConfig{PublicIP: "127.0.0.1"}
	if _, err = c.applyNodeConfig(`{"turn":null}`); err != nil || c.TURN != nil {
		t.Fatal("explicit null did not remove TURN", err)
	}
}

func TestRTCRebindClassification(t *testing.T) {
	base := DefaultConfig()
	for _, raw := range []string{`{"udp_address":"127.0.0.1:0"}`, `{"origins":["https://example.com"]}`, `{"max_bytes":20}`, `{"max_sessions":2}`, `{"session_seconds":60}`, `{"setup_seconds":10}`, `{"egress_bps":64000}`, `{"advertised_ips":["127.0.0.2"]}`, `{"ice_servers":[{"urls":["stun:example.com:3478"]}]}`} {
		c := DefaultConfig()
		if _, err := c.applyNodeConfig(raw); err != nil {
			t.Fatal(err)
		}
		if !requiresRebind(base, c) || sameConfig(base, c) {
			t.Fatal("change did not require rebind", raw)
		}
	}
	c := base
	c.Endpoint = "https://example.com"
	if requiresRebind(base, c) || sameConfig(base, c) {
		t.Fatal("endpoint must apply live")
	}
	base.TURN = &TURNConfig{PublicIP: "127.0.0.1"}
	value := *base.TURN
	c = base
	c.TURN = &value
	c.TURN.PublicIP = "127.0.0.2"
	if requiresRebind(base, c) || sameConfig(base, c) {
		t.Fatal("TURN address must apply live")
	}
	c.TURN.secret = []byte("changed")
	if !requiresRebind(base, c) {
		t.Fatal("TURN credential rotation must replace generation")
	}
}
