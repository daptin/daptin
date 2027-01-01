package rtc

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/daptin/daptin/server/resource"
)

func TestConfigurationStatusRetainsAppliedReceiptOnFailure(t *testing.T) {
	r := &Runtime{applied: settings{revision: "working", enabled: true}}
	r.current.Store(&Service{store: resource.NewRTCService(nil, true, time.Minute, time.Second, 1024)})
	r.report("applied", r.applied, "")
	first := *r.status.Load()
	candidate := settings{revision: "desired", config: Config{TURN: &TURNConfig{secret: []byte("DO_NOT_EXPOSE")}}}
	r.report("applying", candidate, "")
	status := *r.status.Load()
	if status.AppliedRevision != "working" || status.DesiredRevision != "desired" || status.RuntimeID != first.RuntimeID || !status.Enabled {
		t.Fatal(status)
	}
	r.report("failed", candidate, "rebind_failed")
	status = *r.status.Load()
	raw, _ := json.Marshal(status)
	if status.AppliedRevision != "working" || status.LastError != "rebind_failed" || status.AppliedAt != first.AppliedAt || strings.Contains(string(raw), "DO_NOT_EXPOSE") {
		t.Fatal(string(raw))
	}
	r.applied = candidate
	r.report("applied", candidate, "")
	status = *r.status.Load()
	if status.AppliedRevision != "desired" || status.LastError != "" || status.AppliedAt.Before(first.AppliedAt) {
		t.Fatal(status)
	}
}

func TestConfigurationStatusCannotResurrectStoppingRuntime(t *testing.T) {
	r := &Runtime{applied: settings{revision: "working"}}
	r.current.Store(&Service{store: resource.NewRTCService(nil, false, 0, 0, 0)})
	r.report("applied", r.applied, "")
	var work sync.WaitGroup
	work.Add(2)
	go func() {
		defer work.Done()
		for i := 0; i < 50; i++ {
			r.report("applied", r.applied, "")
		}
	}()
	go func() { defer work.Done(); r.Quiesce() }()
	work.Wait()
	if r.status.Load().State != "stopping" {
		t.Fatal("late receipt resurrected stopped runtime", r.status.Load())
	}
}
