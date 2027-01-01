package main

import (
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"
)

// Match the failing cluster setup through the administrator claim, without
// starting media or injecting an Olric failure. Allocate all three nodes first,
// as the full scenario does, then start only its first node.
func TestRTCPostgresBootstrapRestartRealE2E(t *testing.T) { postgresBootstrapRestart(t) }

func TestAdministratorBootstrapConcurrentRealE2E(t *testing.T) {
	requireRealE2E(t)
	for i := 0; i < 8; i++ {
		t.Run(fmt.Sprintf("instance-%d", i), func(t *testing.T) { t.Parallel(); postgresBootstrapRestart(t) })
	}
}

func postgresBootstrapRestart(t *testing.T) {
	t.Helper()

	requireRealE2E(t)
	if os.Getenv("DAPTIN_E2E_MAIL_POSTGRES_BIN") == "" {
		t.Skip("private PostgreSQL fixture required")
	}
	options := mailProtocolDatabase(t)
	used := map[int]bool{}
	var nodes [3]struct{ http, https, cache int }
	for i := range nodes {
		nodes[i].http = freeTransportE2EPort(t, used)
		nodes[i].https = freeTransportE2EPort(t, used)
		nodes[i].cache = freeTransportE2EPortPair(t, used)
	}
	n := nodes[0]
	options.olricPort = n.cache
	base := fmt.Sprintf("http://127.0.0.1:%d", n.http)
	process := startTransportE2EDaptin(t, n.http, n.https, base, options)
	f := &daptinE2EFixture{URL: base, Client: &http.Client{Timeout: 35 * time.Second}, Process: process}
	token := f.SignupAdmin(t)
	status := transportE2EGetJSON(t, f.Client, base+"/statistics", token).(map[string]interface{})
	if status["rtc"].(map[string]interface{})["enabled"] != false {
		t.Fatal("bootstrap unexpectedly enabled RTC")
	}
	t.Logf("administrator bootstrap completed on process group %d, HTTP=%d cache=%d", process.processGroupID, n.http, n.cache)
}
