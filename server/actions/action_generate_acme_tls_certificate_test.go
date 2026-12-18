package actions

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/go-acme/lego/v4/lego"
)

func TestACMEClientVerifiesDirectoryTLS(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	performer := &acmeTlsCertificateGenerateActionPerformer{}
	for _, tc := range []struct {
		name       string
		trustCA    bool
		serverName string
	}{
		{name: "trusted directory", trustCA: true},
		{name: "untrusted directory"},
		{name: "hostname mismatch", trustCA: true, serverName: "different.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"newAccount":"https://acme.example/account","newOrder":"https://acme.example/order"}`)
			}))
			defer server.Close()

			config := newACMEConfig(&acmeUser{key: key})
			transport := config.HTTPClient.Transport.(*http.Transport)
			defer transport.CloseIdleConnections()
			if config.CADirURL != lego.LEDirectoryProduction || transport.TLSClientConfig.RootCAs != nil || transport.TLSClientConfig.MinVersion != tls.VersionTLS12 {
				t.Fatal("production ACME must use the Let's Encrypt directory, system roots, and a TLS 1.2 minimum")
			}

			config.CADirURL = server.URL
			roots := x509.NewCertPool()
			if tc.trustCA {
				roots.AddCert(server.Certificate())
			}
			transport.TLSClientConfig.RootCAs = roots
			transport.TLSClientConfig.ServerName = tc.serverName

			client, err := performer.newACMEClient(config)
			if tc.trustCA && tc.serverName == "" {
				if err != nil || client == nil || requests.Load() != 1 {
					t.Fatalf("expected successful directory initialization, got error %v and %d requests", err, requests.Load())
				}
				return
			}
			if client != nil || requests.Load() != 0 {
				t.Fatalf("expected TLS rejection before any HTTP request, got client %v and %d requests", client != nil, requests.Load())
			}
			if !tc.trustCA {
				var unknownAuthority x509.UnknownAuthorityError
				if !errors.As(err, &unknownAuthority) {
					t.Fatalf("expected an unknown authority error, got %v", err)
				}
			} else {
				var hostnameError x509.HostnameError
				if !errors.As(err, &hostnameError) {
					t.Fatalf("expected a hostname verification error, got %v", err)
				}
			}
		})
	}
}
