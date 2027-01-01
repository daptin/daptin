package rtc

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buraksezer/olric"
	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/resource"
	log "github.com/sirupsen/logrus"
)

type settings struct {
	enabled  bool
	config   Config
	revision string
}

// Runtime owns replaceable RTC generations; other protocols and the process
// lifecycle remain owned by server.Runtime.
type Runtime struct {
	current      atomic.Pointer[Service]
	changing     atomic.Bool
	mu           sync.Mutex
	stopping     bool
	cancel       context.CancelFunc
	done         chan struct{}
	issuer       func(context.Context, *auth.SessionUser) (string, error)
	store        *resource.ConfigStore
	cruds        map[string]*resource.DbResource
	certificates *resource.CertificateManager
	cache        olric.Client
	member       string
	applied      settings
	failed       *settings
	recovering   bool
	status       atomic.Pointer[ConfigurationStatus]
	statusMu     sync.Mutex
}

func NewRuntime(store *resource.ConfigStore, cruds map[string]*resource.DbResource, certificates *resource.CertificateManager, cache olric.Client, member string) (*Runtime, error) {
	r := &Runtime{store: store, cruds: cruds, certificates: certificates, cache: cache, member: member}
	cfg, err := r.load(context.Background(), true)
	if err != nil {
		return nil, err
	}
	service, err := r.build(cfg)
	if err != nil {
		return nil, err
	}
	r.applied = cfg
	r.current.Store(service)
	r.report("applied", cfg, "")
	return r, nil
}
func (r *Runtime) load(ctx context.Context, createCertificate bool) (settings, error) {
	tx, err := r.cruds["world"].BeginTransaction(ctx)
	if err != nil {
		return settings{}, err
	}
	defer tx.Rollback()
	on, cfg, revision, err := LoadConfig(r.store, r.cruds, tx, r.member)
	if err != nil {
		return settings{on, cfg, revision}, err
	}
	if on && cfg.TURN != nil && cfg.TURN.TLSListen != "" {
		cert, err := r.certificates.GetTLSConfig(cfg.TURN.Hostname, createCertificate, tx)
		if err != nil {
			return settings{on, cfg, revision}, err
		}
		cfg.TURN.TLSConfig = cert.TLSConfig
	}
	if err := tx.Commit(); err != nil {
		return settings{on, cfg, revision}, err
	}
	return settings{on, cfg, revision}, nil
}
func (r *Runtime) build(cfg settings) (*Service, error) {
	c := cfg.config
	store := resource.NewRTCService(r.cruds, cfg.enabled, time.Duration(c.SessionSeconds)*time.Second, time.Duration(c.SetupSeconds)*time.Second, c.MaxBytes)
	store.ConfigureDirectRooms(c.DirectRooms)
	store.ConfigureNativeRelay(c.TURN != nil)
	kinds := map[string]string{}
	for key, source := range c.Sources {
		kinds[key] = source.Kind
	}
	store.ConfigureSources(kinds)
	if cfg.enabled {
		if err := store.ConfigureCluster(r.cache, r.member, c.Endpoint, c.MaxSessions); err != nil {
			return nil, err
		}
	}
	service, err := New(store, c, cfg.enabled)
	if err != nil {
		return nil, err
	}
	service.SetWorkerTokenIssuer(r.issuer)
	return service, nil
}
func (r *Runtime) Current() *Service               { return r.current.Load() }
func (r *Runtime) Resources() *resource.RTCService { return r.Current().store }
func (r *Runtime) SetWorkerTokenIssuer(issuer func(context.Context, *auth.SessionUser) (string, error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.issuer = issuer
	r.Current().SetWorkerTokenIssuer(issuer)
}
func (r *Runtime) Start(parent context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopping || r.done != nil {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	r.cancel = cancel
	r.done = make(chan struct{})
	r.Current().Start(parent)
	go func() {
		defer close(r.done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.reload(ctx, parent)
			}
		}
	}()
}
func equalSettings(a, b settings) bool {
	return a.enabled == b.enabled && sameConfig(a.config, b.config)
}
func (r *Runtime) reload(ctx, parent context.Context) {
	loadCtx, loadCancel := context.WithTimeout(ctx, 5*time.Second)
	candidate, err := r.load(loadCtx, false)
	loadCancel()
	if err != nil {
		if ctx.Err() == nil {
			if candidate.revision == "" {
				r.report("unavailable", candidate, "configuration_unavailable")
			} else {
				r.report("rejected", candidate, "invalid_configuration")
			}
			log.WithError(err).Warn("RTC configuration rejected; retaining current settings")
		}
		return
	}
	if equalSettings(candidate, r.applied) && !r.recovering {
		r.failed = nil
		r.applied = candidate
		r.report("applied", candidate, "")
		return
	}
	if r.failed != nil && equalSettings(candidate, *r.failed) {
		r.report("failed", candidate, "rebind_failed")
		return
	}
	if candidate.enabled == r.applied.enabled && !requiresRebind(candidate.config, r.applied.config) && !r.recovering {
		if err := r.Current().applyLiveConfig(candidate.config); err != nil {
			r.report("failed", candidate, "live_update_failed")
			log.WithError(err).Warn("RTC live configuration failed")
			return
		}
		r.applied = candidate
		r.report("applied", candidate, "")
		return
	}
	r.report("applying", candidate, "")
	r.recovering = true
	r.changing.Store(true)
	defer r.changing.Store(false)
	drainCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = r.Current().Drain(drainCtx)
	cancel()
	if err != nil {
		r.report("failed", candidate, "drain_failed")
		log.WithError(err).Error("RTC local drain incomplete; waiting before rebind")
		return
	}
	if ctx.Err() != nil {
		return
	}
	next, err := r.build(candidate)
	restored := false
	if err != nil {
		log.WithError(err).Error("RTC rebind failed; restoring previous working settings")
		next, err = r.build(r.applied)
		restored = true
	}
	if err != nil {
		r.report("failed", candidate, "restore_failed")
		log.WithError(err).Error("RTC previous listener restoration failed")
		return
	}
	r.mu.Lock()
	if r.stopping {
		r.mu.Unlock()
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = next.Drain(cleanup)
		return
	}
	next.Start(parent)
	r.current.Store(next)
	r.recovering = false
	r.mu.Unlock()
	if restored {
		r.failed = &candidate
		r.report("failed", candidate, "rebind_failed")
	} else {
		r.applied = candidate
		r.failed = nil
		r.report("applied", candidate, "")
	}
}
func (r *Runtime) Quiesce() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopping = true
	if r.cancel != nil {
		r.cancel()
	}
	r.Current().Quiesce()
	r.statusMu.Lock()
	defer r.statusMu.Unlock()
	if previous := r.status.Load(); previous != nil {
		copy := *previous
		copy.State = "stopping"
		r.status.Store(&copy)
	}
}
func (r *Runtime) Drain(ctx context.Context) error {
	r.Quiesce()
	r.mu.Lock()
	done := r.done
	r.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return r.Current().Drain(ctx)
}
func (r *Runtime) CheckReady() error {
	if r.changing.Load() {
		return fmt.Errorf("RTC local rebind in progress")
	}
	return r.Current().CheckReady()
}
