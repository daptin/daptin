package rtc

import (
	"context"
	"time"
)

// ConfigurationStatus is operational state. Saved ConfigStore values remain the
// authority; this receipt contains no provider credentials or certificate data.
type ConfigurationStatus struct {
	State           string    `json:"state"`
	DesiredRevision string    `json:"desired_revision"`
	AppliedRevision string    `json:"applied_revision"`
	RuntimeID       string    `json:"runtime_id"`
	Enabled         bool      `json:"enabled"`
	Ready           bool      `json:"ready"`
	LastError       string    `json:"last_error,omitempty"`
	CheckedAt       time.Time `json:"checked_at"`
	AppliedAt       time.Time `json:"applied_at"`
}

func (r *Runtime) report(state string, candidate settings, code string) {
	r.statusMu.Lock()
	defer r.statusMu.Unlock()
	now := time.Now().UTC()
	status := ConfigurationStatus{State: state, DesiredRevision: candidate.revision, AppliedRevision: r.applied.revision, RuntimeID: r.Current().store.RuntimeID(), Enabled: r.applied.enabled, LastError: code, CheckedAt: now}
	if previous := r.status.Load(); previous != nil {
		status.AppliedAt = previous.AppliedAt
		if previous.State == "stopping" {
			status.State = "stopping"
		}
	}
	if state == "applied" && (status.AppliedAt.IsZero() || r.status.Load().AppliedRevision != status.AppliedRevision || r.status.Load().RuntimeID != status.RuntimeID) {
		status.AppliedAt = now
	}
	r.status.Store(&status)
}

// ConfigurationStatus reads saved desired inputs in a bounded transaction so a
// pre-poll receipt can never acknowledge a newly saved configuration.
func (r *Runtime) ConfigurationStatus(parent context.Context) ConfigurationStatus {
	status := *r.status.Load()
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	tx, err := r.cruds["world"].BeginTransaction(ctx)
	if err != nil {
		status.State = "unavailable"
		status.LastError = "configuration_unavailable"
		status.Ready = false
		return status
	}
	input, err := readConfigInputs(r.store, tx, r.member)
	_ = tx.Rollback()
	if err != nil {
		status.State = "unavailable"
		status.LastError = "configuration_unavailable"
		status.Ready = false
		return status
	}
	desired := input.revision()
	if desired != status.DesiredRevision && status.State != "stopping" && status.State != "unavailable" {
		status.State = "pending"
		status.LastError = ""
	}
	status.DesiredRevision = desired
	current := r.Current()
	status.Ready = current.store.RuntimeID() == status.RuntimeID && !r.changing.Load() && current.CheckReady() == nil
	return status
}
