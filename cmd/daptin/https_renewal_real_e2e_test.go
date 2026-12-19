package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
)

func TestHTTPSCertificateRenewalRealE2E(t *testing.T) {
	requireRealE2E(t)
	t.Run("SQLite", func(t *testing.T) {
		options := transportE2EDaptinOptions{connectionString: filepath.Join(t.TempDir(), "renewal.db")}
		testHTTPSCertificateRenewal(t, func() *daptinE2EFixture { return startDaptinE2E(t, options) }, nil)
	})
	t.Run("PostgreSQL and Olric", func(t *testing.T) {
		if os.Getenv("DAPTIN_E2E_MAIL_POSTGRES_BIN") == "" {
			t.Skip("set DAPTIN_E2E_MAIL_POSTGRES_BIN for a disposable cluster database")
		}
		start, startPeer := transportE2EClusterStarter(t, mailProtocolDatabase(t))
		testHTTPSCertificateRenewal(t, start, startPeer)
	})
}

func testHTTPSCertificateRenewal(t *testing.T, start, startPeer func() *daptinE2EFixture) {
	t.Helper()
	const primary = "renewal-backend.test"
	const site = "renewal-site.test"
	const homepage = "<html>HTTPS site remains available</html>"
	fixture := start()
	admin := fixture.SignupAdmin(t)
	ftpE2ESetConfig(t, fixture.Client, fixture.URL, admin, "hostname", primary)
	ftpE2ESetConfig(t, fixture.Client, fixture.URL, admin, "enable_https", "true")
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "index.html"), []byte(homepage), 0o600); err != nil {
		t.Fatal(err)
	}
	store := accessGroupsE2ECreateRecord(t, fixture.Client, fixture.URL, admin, "cloud_store", map[string]interface{}{
		"name": "renewal-site-storage", "store_type": "local", "store_provider": "local", "root_path": root, "store_parameters": "{}",
	})
	siteRef := accessGroupsE2ECreateRecord(t, fixture.Client, fixture.URL, admin, "site", map[string]interface{}{
		"name": "Renewal test site", "hostname": site, "enable": true, "site_type": "static", "path": "",
	})
	accessGroupsE2EAssertStatus(t, fixture.Client, http.MethodPatch, fixture.URL+"/api/site/"+siteRef, admin,
		map[string]interface{}{"data": map[string]interface{}{
			"type": "site", "id": siteRef, "attributes": map[string]interface{}{"permission": int64(auth.UserCRUD | auth.UserExecute | auth.GuestExecute)},
			"relationships": map[string]interface{}{"cloud_store_id": map[string]interface{}{"data": map[string]interface{}{"type": "cloud_store", "id": store}}},
		}}, http.StatusOK)
	type renewal struct {
		hostname, ref  string
		attributes     map[string]interface{}
		roots          *x509.CertPool
		old, next      string
		path, wantBody string
	}
	serial := func(attrs map[string]interface{}) string {
		t.Helper()
		block, _ := pem.Decode([]byte(attrs["certificate_pem"].(string)))
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		return cert.SerialNumber.String()
	}
	var renewals []renewal
	for _, hostname := range []string{primary, site} {
		initial, firstRoot := thunderbirdFixtureCertificate(t, hostname)
		replacement, secondRoot := thunderbirdFixtureCertificate(t, hostname)
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM([]byte(firstRoot + secondRoot)) {
			t.Fatal("could not load fixture trust roots")
		}
		ref := accessGroupsE2ECreateRecord(t, fixture.Client, fixture.URL, admin, "certificate", initial)
		path, body := "/ready", "ready"
		if hostname == site {
			path, body = "/", homepage
		}
		renewals = append(renewals, renewal{hostname, ref, replacement, roots, serial(initial), serial(replacement), path, body})
	}

	// Restart once to enable HTTPS. All subsequent updates go through the API
	// while these same listeners and connections are being exercised.
	fixture.Process.stopProcess()
	fixture = start()
	nodes := []*daptinE2EFixture{fixture}
	if startPeer != nil {
		peer := startPeer()
		waitForLLME2ECluster(t, fixture.Client, fixture.URL, peer.URL, admin)
		nodes = append(nodes, peer)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	results := make(chan error, len(nodes)*len(renewals))
	for _, node := range nodes {
		for _, renewal := range renewals {
			observer := newHTTPSRenewalObserver(t, node.Process.httpsURL+renewal.path, renewal.hostname, renewal.wantBody, renewal.roots)
			if got, err := observer.sample(ctx); err != nil || got != renewal.old {
				t.Fatalf("initial TLS for %s at %s: serial %q, error %v", renewal.hostname, node.Process.httpsURL, got, err)
			}
			go func() {
				err := observer.waitForRenewal(ctx, renewal.old, renewal.next)
				if err != nil {
					err = fmt.Errorf("%s at %s: %w", renewal.hostname, node.Process.httpsURL, err)
				}
				results <- err
			}()
		}
	}

	for _, renewal := range renewals {
		accessGroupsE2EAssertStatus(t, fixture.Client, http.MethodPatch, fixture.URL+"/api/certificate/"+renewal.ref, admin,
			accessGroupsE2ERecordPayload("certificate", renewal.ref, renewal.attributes), http.StatusOK)
	}
	for range len(nodes) * len(renewals) {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
}

type httpsRenewalObserver struct {
	url, hostname, wantBody string
	persistent, fresh       *http.Client
	connection              net.Conn
}

func newHTTPSRenewalObserver(t *testing.T, url, hostname, wantBody string, roots *x509.CertPool) *httpsRenewalObserver {
	t.Helper()
	tlsConfig := &tls.Config{ServerName: hostname, RootCAs: roots, MinVersion: tls.VersionTLS12}
	persistent := &http.Transport{TLSClientConfig: tlsConfig}
	fresh := &http.Transport{TLSClientConfig: tlsConfig, DisableKeepAlives: true}
	t.Cleanup(persistent.CloseIdleConnections)
	t.Cleanup(fresh.CloseIdleConnections)
	return &httpsRenewalObserver{url: url, hostname: hostname, wantBody: wantBody, persistent: &http.Client{Transport: persistent, Timeout: 3 * time.Second},
		fresh: &http.Client{Transport: fresh, Timeout: 3 * time.Second}}
}

func (o *httpsRenewalObserver) sample(ctx context.Context) (string, error) {
	var connection net.Conn
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { connection = info.Conn }}
	if _, err := o.request(httptrace.WithClientTrace(ctx, trace), o.persistent); err != nil {
		return "", err
	}
	if o.connection != nil && connection != o.connection {
		return "", fmt.Errorf("the established HTTPS connection was replaced")
	}
	o.connection = connection
	return o.request(ctx, o.fresh)
}

func (o *httpsRenewalObserver) request(ctx context.Context, client *http.Client) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.url, nil)
	if err != nil {
		return "", err
	}
	req.Host = o.hostname
	response, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return "", err
	}
	if response.StatusCode != http.StatusOK || string(body) != o.wantBody || response.TLS == nil || len(response.TLS.VerifiedChains) == 0 {
		return "", fmt.Errorf("expected successful HTTPS with verified certificate and expected body, got status %d and body %q", response.StatusCode, body)
	}
	return response.TLS.PeerCertificates[0].SerialNumber.String(), nil
}

func (o *httpsRenewalObserver) waitForRenewal(ctx context.Context, old, next string) error {
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("did not observe the renewed certificate: %w", ctx.Err())
		case <-ticker.C:
			serial, err := o.sample(ctx)
			if err != nil {
				return err
			}
			if serial == next {
				return nil
			}
			if serial != old {
				return fmt.Errorf("unexpected certificate serial %s", serial)
			}
		}
	}
}
