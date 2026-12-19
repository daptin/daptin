package resource

import (
	"crypto/tls"
	"database/sql"
	"testing"
)

func TestHTTPSCertificateRefreshKeepsLastValidKeyAndRemovesDeletedHost(t *testing.T) {
	const hostname = "renewal.example.test"
	cm := &CertificateManager{encryptionSecret: "certificate-test"}
	_, privateKey, key, err := CreateNewPublicPrivateKeyPEMBytes()
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := GenerateCertPEMWithKey(hostname, key)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(leaf, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	selector := cm.NewHTTPSCertificates(map[string]*TLSCertificate{
		hostname: {TLSConfig: &tls.Config{Certificates: []tls.Certificate{pair}}},
	})
	hello := &tls.ClientHelloInfo{ServerName: hostname}
	initial, err := selector.GetCertificate(hello)
	if err != nil {
		t.Fatal(err)
	}
	previous := certificateVersion{Hostname: hostname, Version: 1}
	versions := map[string]certificateVersion{hostname: previous}
	changed := storedTLSCertificate{
		CertificateVersion: certificateVersion{Hostname: hostname, Version: 2},
		Certificate:        sql.NullString{String: string(leaf), Valid: true},
	}
	current := map[string]certificateVersion{hostname: changed.CertificateVersion}
	selector.applyChanges(current, []storedTLSCertificate{changed}, versions)
	if got, err := selector.GetCertificate(hello); err != nil || got != initial || versions[hostname] != previous {
		t.Fatalf("invalid replacement changed the live certificate or prevented retry: %v", err)
	}
	selector.applyChanges(nil, nil, versions)
	if _, err := selector.GetCertificate(hello); err == nil || len(versions) != 0 {
		t.Fatal("deleted certificate remained available for new handshakes")
	}
}
