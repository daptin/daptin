package llm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/resource"
	gateway "github.com/daptin/llmgateway"
	"github.com/daptin/llmgateway/protocol/openai"
)

func setLLMServerSetting(t *testing.T, world *resource.DbResource, key, value string) {
	t.Helper()
	tx, err := world.BeginTransaction(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := world.ConfigStore.SetConfigValueFor(key, value, "backend", tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestServerOptionsDefaultsAndValidation(t *testing.T) {
	_, cruds, embedded, _ := newCatalogTestResources(t)
	world := cruds["world"]
	engine, protocol, err := loadServerOptions(context.Background(), world)
	if err != nil {
		t.Fatal(err)
	}
	if engine != (gateway.Options{HealthProbeWorkers: 8}) || protocol.MaxBodyBytes != 16<<20 || protocol.TotalRequestTimeout != 0 || protocol.StreamKeepalive != 0 {
		t.Fatalf("unexpected options: engine=%+v protocol=%+v", engine, protocol)
	}
	tx, err := world.BeginTransaction(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for key, want := range map[string]string{"llm.http.max_body_bytes": "16777216", "llm.health_probe_workers": "8"} {
		got, err := world.ConfigStore.GetConfigValueFor(key, "backend", tx)
		if err != nil || got != want {
			t.Errorf("persisted %s=%q, %v", key, got, err)
		}
	}
	for _, key := range []string{"llm.gateway", "llm.http.total_request_timeout_ms", "llm.http.stream_keepalive_ms", "llm.finalization_timeout_ms"} {
		_, err := world.ConfigStore.GetConfigValueFor(key, "backend", tx)
		if !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("unexpected global setting %s: %v", key, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		key, defaultValue string
		invalid, valid    []string
	}{
		{"llm.http.max_body_bytes", "16777216", []string{"", "0", "-1", "1.5", "abc", "9223372036854775808"}, []string{"1", "33554432"}},
		{"llm.health_probe_workers", "8", []string{"", "0", "-1", "1.5", "abc", "65", "9223372036854775808"}, []string{"1", "64"}},
	} {
		for _, value := range test.invalid {
			t.Run(test.key+"/invalid/"+value, func(t *testing.T) {
				setLLMServerSetting(t, world, test.key, value)
				if _, _, err := loadServerOptions(context.Background(), world); err == nil || !strings.Contains(err.Error(), test.key) {
					t.Fatalf("invalid value %q: %v", value, err)
				}
			})
		}
		for _, value := range test.valid {
			setLLMServerSetting(t, world, test.key, value)
			engine, protocol, err := loadServerOptions(context.Background(), world)
			if err != nil {
				t.Fatal(err)
			}
			want, _ := strconv.ParseInt(value, 10, 64)
			if test.key == "llm.http.max_body_bytes" && protocol.MaxBodyBytes != want || test.key == "llm.health_probe_workers" && int64(engine.HealthProbeWorkers) != want {
				t.Fatalf("configured %s=%s was not applied", test.key, value)
			}
		}
		setLLMServerSetting(t, world, test.key, test.defaultValue)
	}
	// Failed startup must not commit a partial set of newly initialized defaults.
	tx, err = world.BeginTransaction(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := world.ConfigStore.DeleteConfigValueFor("llm.http.max_body_bytes", "backend", tx); err != nil {
		t.Fatal(err)
	}
	if err := world.ConfigStore.SetConfigValueFor("llm.health_probe_workers", "65", "backend", tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadServerOptions(context.Background(), world); err == nil {
		t.Fatal("invalid worker count accepted")
	}
	if host, err := NewGateway(context.Background(), cruds, newCatalogClusterClient(t, embedded)); host != nil || err == nil || !strings.Contains(err.Error(), "llm.health_probe_workers") {
		t.Fatalf("invalid startup configuration: host=%v err=%v", host, err)
	}

	tx, err = world.BeginTransaction(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := world.ConfigStore.GetConfigValueFor("llm.http.max_body_bytes", "backend", tx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("failed startup committed a default: %v", err)
	}
}

func TestServerOptionsBoundProbeWorkersAndPreserveServing(t *testing.T) {
	for _, workers := range []int{1, 2} {
		t.Run(strconv.Itoa(workers), func(t *testing.T) {
			database, cruds, embedded, reference := newCatalogTestResources(t)
			owner := &auth.SessionUser{UserId: 1, UserReferenceId: reference, Groups: auth.GroupPermissionList{{GroupReferenceId: cruds["world"].AdministratorGroupId}}}
			rows := catalogVersionFixtures(t, database, cruds, owner)
			started := make(chan struct{}, 4)
			release := make(chan struct{}, 4)
			var active, peak atomic.Int64
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					current := active.Add(1)
					defer active.Add(-1)
					for old := peak.Load(); current > old; old = peak.Load() {
						if peak.CompareAndSwap(old, current) {
							break
						}
					}
					started <- struct{}{}
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
					fmt.Fprint(w, `{"data":[]}`)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"id":"probe-serving","object":"chat.completion","model":"upstream-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
			}))
			defer upstream.Close()
			defer close(release)
			tx, err := database.Beginx()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			updateLLMAuthorizationResource(t, cruds, owner, tx, "llm_provider", rows["llm_provider"], map[string]interface{}{"base_url": upstream.URL + "/v1", "allow_insecure": true, "allow_private_network": true})
			health := `{"enabled":true,"interval_ms":10000,"timeout_ms":2000}`
			updateLLMAuthorizationResource(t, cruds, owner, tx, "llm_deployment", rows["llm_deployment"], map[string]interface{}{"health_check": health})
			for i := 1; i < 4; i++ {
				createLLMAuthorizationResource(t, cruds, owner, tx, "llm_deployment", map[string]interface{}{"name": fmt.Sprint("probe-", i), "llm_model_id": daptinid.InterfaceToDIR(rows["llm_model"]["reference_id"]).String(), "llm_provider_id": daptinid.InterfaceToDIR(rows["llm_provider"]["reference_id"]).String(), "upstream_model": "upstream-model", "operations": `["chat"]`, "health_check": health})
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			setLLMServerSetting(t, cruds["world"], "llm.health_probe_workers", strconv.Itoa(workers))
			host, err := NewGateway(context.Background(), cruds, newCatalogClusterClient(t, embedded))
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				if err := host.Drain(ctx); err != nil {
					t.Error(err)
				}
			}()
			// Control probe timing without a competing periodic sweep.
			host.maintenanceCancel()
			<-host.maintenanceDone
			probeCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				report, err := host.engine.Probe(probeCtx)
				if err == nil && (report.Checked != 4 || report.Healthy != 4) {
					err = fmt.Errorf("probe report: %+v", report)
				}
				done <- err
			}()
			for i := 0; i < workers; i++ {
				select {
				case <-started:
				case <-time.After(time.Second):
					t.Fatal("configured probe workers did not start")
				}
			}
			select {
			case <-started:
				t.Fatal("probe concurrency exceeded configured count")
			case <-time.After(30 * time.Millisecond):
			}
			request, err := openai.DecodeChatRequest("while-probing", []byte(`{"model":"reconciliation-model","messages":[{"role":"user","content":"hello"}],"max_tokens":8}`))
			if err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithTimeout(context.Background(), time.Second)
			_, err = host.Invoke(ctx, owner, request)
			stop()
			if err != nil {
				t.Fatalf("inference blocked by health probes: %v", err)
			}
			if workers == 1 {
				for i := 0; i < 4; i++ {
					release <- struct{}{}
				}
			} else {
				cancel()
			}
			select {
			case err := <-done:
				if workers == 1 && err != nil || workers == 2 && !errors.Is(err, context.Canceled) {
					t.Fatalf("probe completion: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("health probes did not complete or cancel")
			}
			if got := peak.Load(); got != int64(workers) {
				t.Fatalf("peak probe concurrency=%d, want %d", got, workers)
			}
		})
	}
}
