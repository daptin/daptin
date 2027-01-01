package rtc

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/resource"
	"github.com/jmoiron/sqlx"
	"github.com/pion/stun/v4"
	"github.com/pion/webrtc/v4"
)

type ICEServer struct {
	URLs         []string `json:"urls"`
	CredentialID string   `json:"credential_id,omitempty"`
	secret       []byte
}

// Config is trusted backend configuration, never a signaling message. Media
// limits bound both the reflection milestone and future capture consumers.
type Config struct {
	TURN           *TURNConfig          `json:"turn,omitempty"`
	Sources        map[string]RTPSource `json:"rtp_sources"`
	DirectRooms    []string             `json:"p2p_rooms"`
	Endpoint       string               `json:"-"`
	EgressBPS      int64                `json:"egress_bps"`
	UDPAddress     string               `json:"udp_address"`
	AdvertisedIPs  []string             `json:"advertised_ips"`
	Origins        []string             `json:"origins"`
	ICEServers     []ICEServer          `json:"ice_servers"`
	MaxSessions    int                  `json:"max_sessions"`
	SessionSeconds int                  `json:"session_seconds"`
	SetupSeconds   int                  `json:"setup_seconds"`
	MaxBytes       int64                `json:"max_bytes"`
}

func DefaultConfig() Config {
	return Config{EgressBPS: 8000000, UDPAddress: "0.0.0.0:7882", MaxSessions: 64, SessionSeconds: 300, SetupSeconds: 30, MaxBytes: 64 << 20}
}

func LoadConfig(store *resource.ConfigStore, cruds map[string]*resource.DbResource, tx *sqlx.Tx, localOlricAddr string) (bool, Config, string, error) {
	cfg := DefaultConfig()
	input, err := readConfigInputs(store, tx, localOlricAddr)
	if err != nil {
		return false, cfg, "", err
	}
	revision := input.revision()
	on := false
	if input.EnabledPresent {
		on, err = strconv.ParseBool(input.Enabled)
		if err != nil {
			return false, cfg, revision, fmt.Errorf("rtc.enabled: %w", err)
		}
	}
	if err := decodeBackendConfig(input.Config, &cfg); err != nil {
		return false, cfg, revision, fmt.Errorf("rtc.config: %w", err)
	}
	override, err := cfg.applyNodeConfig(input.Node)
	if err != nil {
		return false, cfg, revision, err
	}
	if override != nil {
		on = *override
	}
	if !on {
		return false, cfg, revision, nil
	}
	if err := cfg.Validate(); err != nil {
		return false, cfg, revision, err
	}

	for i := range cfg.ICEServers {
		server := &cfg.ICEServers[i]
		if server.CredentialID == "" {
			continue
		}
		ref, err := strictReference(server.CredentialID)
		if err != nil {
			return false, cfg, revision, err
		}
		credential, err := cruds["credential"].GetCredentialByReferenceId(ref, tx)
		if err != nil {
			return false, cfg, revision, fmt.Errorf("RTC TURN credential: %w", err)
		}
		secret, ok := credential.DataMap["turn_secret"].(string)
		if !ok || secret == "" {
			return false, cfg, revision, errors.New("RTC TURN credential requires turn_secret")
		}
		server.secret = []byte(secret)
	}
	if cfg.TURN != nil {
		ref, err := strictReference(cfg.TURN.CredentialID)
		if err != nil {
			return false, cfg, revision, err
		}
		credential, err := cruds["credential"].GetCredentialByReferenceId(ref, tx)
		if err != nil {
			return false, cfg, revision, err
		}
		secret, _ := credential.DataMap["turn_secret"].(string)
		if len(secret) < 32 {
			return false, cfg, revision, errors.New("native TURN requires a turn_secret of at least 32 bytes")
		}
		cfg.TURN.secret = []byte(secret)
	}
	return true, cfg, revision, nil
}

type configInputs struct {
	Enabled, Config, Node string
	EnabledPresent        bool
}

func readConfigInputs(store *resource.ConfigStore, tx *sqlx.Tx, member string) (configInputs, error) {
	input := configInputs{}
	for _, field := range []struct {
		key    string
		target *string
	}{{"rtc.enabled", &input.Enabled}, {"rtc.config", &input.Config}, {"rtc.node." + member, &input.Node}} {
		value, err := store.GetConfigValueFor(field.key, "backend", tx)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return input, err
		}
		*field.target = value
		if field.key == "rtc.enabled" {
			input.EnabledPresent = err == nil
		}
	}
	return input, nil
}

// Revisions identify saved backend inputs, never credential contents or TLS keys.
func (input configInputs) revision() string {
	raw, _ := json.Marshal(input)
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

// Own-node values override shared defaults; lists/maps replace their shared value.
type nodeConfig struct {
	Config
	Endpoint string `json:"endpoint"`
	Enabled  *bool  `json:"enabled,omitempty"`
}

func decodeBackendConfig(raw string, target interface{}) error {
	if raw == "" {
		return nil
	}
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("configuration must be a JSON object")
	}
	decoder := json.NewDecoder(bytes.NewBufferString(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(new(interface{})); err != io.EOF {
		return errors.New("configuration must be one JSON object")
	}
	return nil
}
func (c *Config) applyNodeConfig(raw string) (*bool, error) {
	node := nodeConfig{Config: *c}
	if c.TURN != nil {
		value := *c.TURN
		node.TURN = &value
	}
	// JSON map decoding normally merges entries. A supplied source map is a
	// complete override, including an explicit empty map that removes sources.
	var fields map[string]json.RawMessage
	if err := decodeBackendConfig(raw, &fields); err != nil {
		return nil, err
	}
	if _, ok := fields["rtp_sources"]; ok {
		node.Sources = nil
	}
	if err := decodeBackendConfig(raw, &node); err != nil {
		return nil, fmt.Errorf("RTC node configuration: %w", err)
	}
	if err := resource.ValidateRTCEndpoint(node.Endpoint); err != nil {
		return nil, err
	}
	*c = node.Config
	c.Endpoint = node.Endpoint
	return node.Enabled, nil
}

func strictReference(text string) (daptinid.DaptinReferenceId, error) {
	ref := daptinid.InterfaceToDIR(text)
	if len(text) != 36 || ref == daptinid.NullReferenceId {
		return ref, errors.New("invalid RTC credential reference")
	}
	return ref, nil
}
func (c Config) Validate() error {
	if c.TURN != nil {
		if err := c.TURN.validate(); err != nil {
			return err
		}
	}
	if err := c.validateSources(); err != nil {
		return err
	}
	if len(c.DirectRooms) > 256 {
		return errors.New("too many P2P rooms")
	}
	seenRooms := map[string]bool{}
	for _, room := range c.DirectRooms {
		ref, err := strictReference(room)
		if err != nil || seenRooms[ref.String()] {
			return errors.New("p2p_rooms requires unique room references")
		}
		seenRooms[ref.String()] = true
	}
	if err := resource.ValidateRTCEndpoint(c.Endpoint); err != nil {
		return err
	}
	if c.EgressBPS < 64000 || c.EgressBPS > 100000000 {
		return errors.New("RTC egress_bps must be between 64000 and 100000000")
	}
	if _, _, err := net.SplitHostPort(c.UDPAddress); err != nil {
		return fmt.Errorf("RTC udp_address: %w", err)
	}
	if _, err := net.ResolveUDPAddr("udp", c.UDPAddress); err != nil {
		return err
	}
	if c.MaxSessions < 1 || c.MaxSessions > 1024 || c.SessionSeconds < 1 || c.SessionSeconds > 3600 || c.SetupSeconds < 1 || c.SetupSeconds > c.SessionSeconds || c.MaxBytes < 1 || c.MaxBytes > 1<<40 {
		return errors.New("invalid RTC session, duration, setup or byte limit")
	}
	for _, ip := range c.AdvertisedIPs {
		if net.ParseIP(ip) == nil {
			return errors.New("RTC advertised_ips must contain IP addresses")
		}
	}
	for _, origin := range c.Origins {
		u, err := url.Parse(origin)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			return errors.New("RTC origins must be exact HTTP(S) origins")
		}
	}
	if len(c.ICEServers) > 8 {
		return errors.New("too many RTC ICE servers")
	}
	for _, server := range c.ICEServers {
		if len(server.URLs) == 0 || len(server.URLs) > 8 {
			return errors.New("invalid RTC ICE server URLs")
		}
		for _, raw := range server.URLs {
			if _, err := stun.ParseURI(raw); err != nil {
				return fmt.Errorf("RTC ICE URL: %w", err)
			}
			parts := strings.SplitN(raw, ":", 2)
			if len(parts) != 2 || parts[1] == "" {
				return errors.New("invalid RTC ICE URL")
			}
			switch parts[0] {
			case "stun", "stuns":
				if server.CredentialID != "" {
					return errors.New("STUN must not select a TURN credential")
				}
			case "turn", "turns":
				if server.CredentialID == "" {
					return errors.New("TURN requires a backend credential_id")
				}
			default:
				return errors.New("unsupported RTC ICE URL scheme")
			}
		}
	}
	return nil
}

// servers issues conventional TURN REST credentials only after session
// authorization. The shared secret remains in backend credential storage.
func (c Config) servers(session resource.RTCSession) []webrtc.ICEServer {
	servers := make([]webrtc.ICEServer, 0, len(c.ICEServers))
	for _, configured := range c.ICEServers {
		server := webrtc.ICEServer{URLs: configured.URLs}
		if len(configured.secret) != 0 {
			server.Username = strconv.FormatInt(session.Deadline.Add(time.Minute).Unix(), 10) + ":" + session.User.UserReferenceId.String()
			server.Credential = turnPassword(configured.secret, server.Username)
		}
		servers = append(servers, server)
	}
	return servers
}

func turnPassword(secret []byte, username string) string {
	mac := hmac.New(sha1.New, secret)
	_, _ = mac.Write([]byte(username))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}
