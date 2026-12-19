package resource

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/statementbuilder"
	"github.com/doug-martin/goqu/v9"
	"github.com/jmoiron/sqlx"
	log "github.com/sirupsen/logrus"
)

const httpsCertificateRefreshInterval = 15 * time.Second

// HTTPSCertificates holds the parsed keys for the HTTPS listener's configured SNI names.
type HTTPSCertificates struct {
	manager   *CertificateManager
	names     map[string][]string // persisted hostname to configured SNI names
	hostnames []string
	keys      atomic.Pointer[map[string]*tls.Certificate]
}

func (cm *CertificateManager) NewHTTPSCertificates(initial map[string]*TLSCertificate) *HTTPSCertificates {
	certificates := &HTTPSCertificates{manager: cm, names: make(map[string][]string)}
	keys := make(map[string]*tls.Certificate, len(initial))
	for name, cert := range initial {
		hostname, _, _ := strings.Cut(name, ":") // Match GetTLSConfig's storage lookup.
		certificates.names[hostname] = append(certificates.names[hostname], name)
		keys[name] = &cert.TLSConfig.Certificates[0]
	}
	certificates.hostnames = slices.Sorted(maps.Keys(certificates.names))
	certificates.keys.Store(&keys)
	return certificates
}

func (c *HTTPSCertificates) GetCertificate(info *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if cert := (*c.keys.Load())[info.ServerName]; cert != nil {
		return cert, nil
	}
	return nil, fmt.Errorf("certificate not found for hostname [%s]", info.ServerName)
}

// Run is owned by the HTTPS listener. Each node reads committed versions from
// the database, independently of handshake traffic and cluster notifications.
func (c *HTTPSCertificates) Run(ctx context.Context) {
	versions := make(map[string]certificateVersion, len(c.hostnames))
	for _, hostname := range c.hostnames {
		versions[hostname] = certificateVersion{}
	}
	for {
		// Jitter each poll to spread out reads when a cluster starts together.
		delay := httpsCertificateRefreshInterval + rand.N(5*time.Second)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		refreshCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		current, changed, err := c.readChanges(refreshCtx, versions)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				log.Warnf("Could not refresh HTTPS certificates: %v", err)
			}
			continue
		}
		if len(changed) != 0 || len(current) != len(versions) {
			c.applyChanges(current, changed, versions)
		}
	}
}

type certificateVersion struct {
	Hostname    string
	ReferenceID daptinid.DaptinReferenceId `db:"reference_id"`
	Version     int64
}

type storedTLSCertificate struct {
	CertificateVersion certificateVersion `db:""`
	Certificate        sql.NullString     `db:"certificate_pem"`
	PrivateKey         sql.NullString     `db:"private_key_pem"`
	Issuer             sql.NullString     `db:"root_certificate"`
}

func (c *HTTPSCertificates) readChanges(ctx context.Context, versions map[string]certificateVersion) (map[string]certificateVersion, []storedTLSCertificate, error) {
	tx, err := c.manager.cruds["certificate"].BeginTransaction(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	current := make(map[string]certificateVersion, len(c.hostnames))
	var changed []storedTLSCertificate
	for names := range slices.Chunk(c.hostnames, 500) {
		var rows []certificateVersion
		if err := selectHTTPSCertificates(ctx, tx, &rows, names, "hostname", "reference_id", "version"); err != nil {
			return nil, nil, err
		}
		var updated []string
		for _, row := range rows {
			current[row.Hostname] = row
			if versions[row.Hostname] != row {
				updated = append(updated, row.Hostname)
			}
		}
		if len(updated) == 0 {
			continue
		}
		var certificates []storedTLSCertificate
		if err := selectHTTPSCertificates(ctx, tx, &certificates, updated, "hostname", "reference_id", "version", "certificate_pem", "private_key_pem", "root_certificate"); err != nil {
			return nil, nil, err
		}
		changed = append(changed, certificates...)
	}
	return current, changed, tx.Commit()
}

func selectHTTPSCertificates(ctx context.Context, tx *sqlx.Tx, dest interface{}, names []string, columns ...interface{}) error {
	query, args, err := statementbuilder.Squirrel.Select(columns...).From("certificate").
		Where(goqu.C("hostname").In(names)).Prepared(true).ToSQL()
	if err != nil {
		return err
	}
	return tx.SelectContext(ctx, dest, query, args...)
}

func (c *HTTPSCertificates) applyChanges(current map[string]certificateVersion, changed []storedTLSCertificate, versions map[string]certificateVersion) {
	keys := maps.Clone(*c.keys.Load())
	for hostname := range versions {
		if _, present := current[hostname]; !present {
			delete(versions, hostname)
			for _, name := range c.names[hostname] {
				delete(keys, name)
			}
		}
	}
	for _, row := range changed {
		hostname := row.CertificateVersion.Hostname
		pair, err := c.manager.validHTTPSKeyPair(row)
		if err != nil {
			log.Warnf("Could not replace HTTPS certificate for %q: %v", hostname, err)
			continue
		}
		for _, name := range c.names[hostname] {
			keys[name] = pair
		}
		versions[hostname] = row.CertificateVersion
	}
	c.keys.Store(&keys)
}

func (cm *CertificateManager) validHTTPSKeyPair(row storedTLSCertificate) (*tls.Certificate, error) {
	if row.Certificate.String == "" {
		return nil, fmt.Errorf("certificate PEM is missing")
	}
	pair, _, err := cm.loadTLSKeyPair(row.Certificate.String, row.PrivateKey.String, row.Issuer.String)
	if err != nil {
		return nil, err
	}
	if pair.Leaf == nil {
		pair.Leaf, err = x509.ParseCertificate(pair.Certificate[0])
		if err != nil {
			return nil, err
		}
	}
	if err := pair.Leaf.VerifyHostname(row.CertificateVersion.Hostname); err != nil {
		return nil, err
	}
	now := time.Now()
	if now.Before(pair.Leaf.NotBefore) || !now.Before(pair.Leaf.NotAfter) {
		return nil, fmt.Errorf("certificate is outside its validity period")
	}
	return &pair, nil
}
