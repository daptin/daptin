package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAdminRestartObservationRequiresDrainThenReady(t *testing.T) {
	var probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if probes.Add(1) == 2 {
			http.Error(w, "not ready", 503)
			return
		}
		w.WriteHeader(200)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := observeAdminRestart(ctx, server.Client(), server.URL, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if probes.Load() != 3 {
		t.Fatalf("premature acknowledgement after %d probes", probes.Load())
	}
}
func TestAdminRestartObservationRetainsFailedReadinessResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "not ready", 503) }))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	err := observeAdminRestart(ctx, server.Client(), server.URL, time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "HTTP 503") || !strings.Contains(err.Error(), "not ready") || !strings.Contains(err.Error(), "observed drain: true") {
		t.Fatalf("lost readiness diagnostics: %v", err)
	}
}

func TestAdminRestartObservationBoundsUnresponsiveProbe(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	err := observeAdminRestart(ctx, server.Client(), server.URL, time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "deadline exceeded") || !strings.Contains(err.Error(), "request error") {
		t.Fatalf("lost unresponsive probe diagnostics: %v", err)
	}
	if time.Since(started) > time.Second {
		t.Fatal("readiness probe escaped the restart deadline")
	}
}

func TestTransportE2EDiagnosticsRedactsSecrets(t *testing.T) {
	for _, kind := range []string{"PRIVATE KEY", "RSA PRIVATE KEY", "EC PRIVATE KEY", "OPENSSH PRIVATE KEY", "ENCRYPTED PRIVATE KEY"} {
		t.Run(kind, func(t *testing.T) {
			input := "connection refused\n-----BEGIN " + kind + "-----\nprivate-material\n-----END " + kind + "-----\nBearer eyJ.fake.signature\n/ready?token=eyJ.fake.signature"
			output := redactTransportE2EDiagnostics(input)
			if strings.Contains(output, "private-material") || strings.Contains(output, "eyJ.") || !strings.Contains(output, "connection refused") {
				t.Fatalf("diagnostics leaked secrets or removed the failure: %q", output)
			}
		})
	}
}
