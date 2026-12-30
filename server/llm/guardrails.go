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

func guardrailFactories() map[string]guardrail.Factory {
	return map[string]guardrail.Factory{"phrase": guardrail.PhraseFactory{}, "regex": guardrail.RegexFactory{}, "bounds": guardrail.BoundsFactory{}, "http": guardrail.HTTPFactory{}}
}

// Model policies are embedded values. Their library-local IDs are namespaced by
// the owning Daptin reference, not synthetic resource records.
func modelGuardrails(modelID contract.ID, raw string) ([]catalog.Guardrail, error) {
	var entries []stdjson.RawMessage
	if err := decodeCatalogObject(raw, &entries); err != nil {
		return nil, err
	}
	if entries == nil {
		return nil, errors.New("guardrails must be an array")
	}
	result := make([]catalog.Guardrail, 0, len(entries))
	factories := guardrailFactories()
	for _, rawEntry := range entries {
		var fields map[string]interface{}
		if err := decodeCatalogObject(string(rawEntry), &fields); err != nil {
			return nil, err
		}
		for name, value := range fields {
			if value == nil {
				return nil, fmt.Errorf("guardrail %s cannot be null", name)
			}
		}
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
		if err := decodeCatalogObject(string(rawEntry), &entry); err != nil {
			return nil, err
		}

		if entry.Kind == "bounds" && entry.Phase != "input" {
			return nil, errors.New("bounds guardrails require input phase")
		}
		if entry.TimeoutMS < 1 || entry.TimeoutMS > math.MaxInt64/int64(time.Millisecond) {
			return nil, fmt.Errorf("guardrail %q has invalid timeout_ms", entry.Name)
		}
		policy := catalog.Guardrail{ID: contract.ID(string(modelID) + ":" + entry.Name), Name: entry.Name, Kind: entry.Kind, Config: entry.Config, Phase: entry.Phase, Priority: entry.Priority, Timeout: time.Duration(entry.TimeoutMS) * time.Millisecond, FailMode: entry.FailMode, AuditOnly: entry.AuditOnly, Enabled: entry.Enable}
		// Activation builds enabled checkers. Validate disabled entries here
		// because the library omits them from its runtime bindings. These
		// factories open no connections or workers during construction.
		if !policy.Enabled {
			factory, ok := factories[policy.Kind]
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
