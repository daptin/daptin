package llm

import (
	stdjson "encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/daptin/llmgateway/catalog"
	"github.com/daptin/llmgateway/contract"
	"github.com/daptin/llmgateway/guardrail"
)

func newGuardrailRegistry() (*guardrail.Registry, error) {
	registry := guardrail.NewRegistry()
	for kind, factory := range map[string]guardrail.Factory{"phrase": guardrail.PhraseFactory{}, "regex": guardrail.RegexFactory{}, "bounds": guardrail.BoundsFactory{}, "http": guardrail.HTTPFactory{}, "composite": guardrail.CompositeFactory{Registry: registry}} {
		if err := registry.Register(kind, factory); err != nil {
			return nil, err
		}
	}
	return registry, nil
}

// Model policies are embedded values. Their library-local IDs are namespaced by
// the owning Daptin reference, not synthetic resource records.
func modelGuardrails(modelID contract.ID, raw string, registry *guardrail.Registry) ([]catalog.Guardrail, error) {
	var entries []stdjson.RawMessage
	if err := decodeCatalogObject(raw, &entries); err != nil {
		return nil, err
	}
	if entries == nil {
		return nil, errors.New("guardrails must be an array")
	}
	result := make([]catalog.Guardrail, 0, len(entries))
	for _, rawEntry := range entries {
		entry := struct {
			Name      string             `json:"name"`
			Kind      string             `json:"kind"`
			Config    stdjson.RawMessage `json:"config"`
			Phase     string             `json:"phase"`
			Priority  int                `json:"priority"`
			TimeoutMS int64              `json:"timeout_ms"`
			FailMode  string             `json:"fail_mode"`
			AuditOnly bool               `json:"audit_only"`
			Enable    bool               `json:"enable"`
		}{Phase: "input", TimeoutMS: 1000, FailMode: "closed", Enable: true}
		if err := decodePolicyObject(string(rawEntry), &entry); err != nil {
			return nil, err
		}

		if entry.TimeoutMS < 1 || entry.TimeoutMS > math.MaxInt64/int64(time.Millisecond) {
			return nil, fmt.Errorf("guardrail %q has invalid timeout_ms", entry.Name)
		}
		policy := catalog.Guardrail{ID: contract.ID(string(modelID) + ":" + entry.Name), Name: entry.Name, Kind: entry.Kind, Config: entry.Config, Phase: entry.Phase, Priority: entry.Priority, Timeout: time.Duration(entry.TimeoutMS) * time.Millisecond, FailMode: entry.FailMode, AuditOnly: entry.AuditOnly, Enabled: entry.Enable}
		// Activation builds enabled checkers. Validate disabled entries here
		// because the library omits them from its runtime bindings. These
		// factories open no connections or workers during construction.
		if !policy.Enabled {
			factory, ok := registry.Factory(policy.Kind)
			if !ok {
				return nil, fmt.Errorf("guardrail %q has unsupported kind %q", policy.Name, policy.Kind)
			}
			if _, err := factory.Build(policy); err != nil {
				return nil, fmt.Errorf("guardrail %q: %w", policy.Name, err)
			}
		}
		result = append(result, policy)
	}
	return result, nil
}
