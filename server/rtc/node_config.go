package rtc

import (
	"crypto/tls"
	"reflect"
)

// A transport rebuild is required for changes to the Pion API, resource admission
// policy or listeners. Advertised addresses and certificates remain live updates.
func requiresRebind(a, b Config) bool {
	a.Endpoint, b.Endpoint = "", ""
	for _, c := range []*Config{&a, &b} {
		if c.TURN != nil {
			value := *c.TURN
			value.PublicIP = ""
			value.Hostname = ""
			value.TLSConfig = nil
			c.TURN = &value
		}
	}
	return !reflect.DeepEqual(a, b)
}
func sameConfig(a, b Config) bool {
	certs := func(c *tls.Config) [][][]byte {
		if c == nil {
			return nil
		}
		out := [][][]byte{}
		for _, cert := range c.Certificates {
			out = append(out, cert.Certificate)
		}
		return out
	}
	if a.TURN != nil && b.TURN != nil && !reflect.DeepEqual(certs(a.TURN.TLSConfig), certs(b.TURN.TLSConfig)) {
		return false
	}
	for _, c := range []*Config{&a, &b} {
		if c.TURN != nil {
			value := *c.TURN
			value.TLSConfig = nil
			c.TURN = &value
		}
	}
	return reflect.DeepEqual(a, b)
}
func (s *Service) applyLiveConfig(candidate Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return resourceRTCError(503)
	}
	if s.turn != nil {
		if err := s.turn.updateNodeAddress(TURNAddress{PublicIP: candidate.TURN.PublicIP, Hostname: candidate.TURN.Hostname}, candidate.TURN.TLSConfig); err != nil {
			return err
		}
	}
	return s.store.SetNodeEndpoint(candidate.Endpoint)
}
