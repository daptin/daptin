package llm

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/daptin/llmgateway/catalog"
)

// Resource policy durations use milliseconds; library catalog durations use Go
// durations. Validate the conversion here and leave policy semantics to activation.
type policyMilliseconds time.Duration

func (d *policyMilliseconds) UnmarshalJSON(raw []byte) error {
	var value int64
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	if value > math.MaxInt64/int64(time.Millisecond) || value < math.MinInt64/int64(time.Millisecond) {
		return errors.New("policy duration overflows milliseconds")
	}
	*d = policyMilliseconds(time.Duration(value) * time.Millisecond)
	return nil
}

func decodePolicyObject(raw string, destination interface{}) error {
	var fields map[string]interface{}
	if err := decodeCatalogObject(raw, &fields); err != nil {
		return err
	}
	if fields == nil {
		return errors.New("policy must be an object")
	}
	for field, value := range fields {
		if value == nil {
			return fmt.Errorf("policy %s cannot be null", field)
		}
	}
	return decodeCatalogObject(raw, destination)
}

func modelInvocationPolicy(raw string) (catalog.InvocationPolicy, error) {
	var fields struct {
		MaxAttempts         int                `json:"max_attempts"`
		BaseRetryDelay      policyMilliseconds `json:"base_retry_delay_ms"`
		MaxRetryDelay       policyMilliseconds `json:"max_retry_delay_ms"`
		RequestTimeout      policyMilliseconds `json:"request_timeout_ms"`
		FirstEventTimeout   policyMilliseconds `json:"first_event_timeout_ms"`
		StreamIdleTimeout   policyMilliseconds `json:"stream_idle_timeout_ms"`
		StreamKeepalive     policyMilliseconds `json:"stream_keepalive_ms"`
		FinalizationTimeout policyMilliseconds `json:"finalization_timeout_ms"`
		CacheTTL            policyMilliseconds `json:"cache_ttl_ms"`
		CacheTimeout        policyMilliseconds `json:"cache_timeout_ms"`
		CacheFillWait       policyMilliseconds `json:"cache_fill_wait_ms"`
		MaxCacheEntryBytes  int                `json:"max_cache_entry_bytes"`
	}
	if err := decodePolicyObject(raw, &fields); err != nil {
		return catalog.InvocationPolicy{}, err
	}
	return catalog.InvocationPolicy{
		MaxAttempts: fields.MaxAttempts, BaseRetryDelay: time.Duration(fields.BaseRetryDelay), MaxRetryDelay: time.Duration(fields.MaxRetryDelay),
		RequestTimeout: time.Duration(fields.RequestTimeout), FirstEventTimeout: time.Duration(fields.FirstEventTimeout), StreamIdleTimeout: time.Duration(fields.StreamIdleTimeout),
		StreamKeepalive: time.Duration(fields.StreamKeepalive), FinalizationTimeout: time.Duration(fields.FinalizationTimeout),
		CacheTTL: time.Duration(fields.CacheTTL), CacheTimeout: time.Duration(fields.CacheTimeout), CacheFillWait: time.Duration(fields.CacheFillWait), MaxCacheEntryBytes: fields.MaxCacheEntryBytes,
	}, nil
}

func deploymentCircuit(raw string) (catalog.CircuitPolicy, error) {
	var fields struct {
		Failures int64              `json:"failures"`
		Window   policyMilliseconds `json:"window_ms"`
		Cooldown policyMilliseconds `json:"cooldown_ms"`
	}
	if err := decodePolicyObject(raw, &fields); err != nil {
		return catalog.CircuitPolicy{}, err
	}
	return catalog.CircuitPolicy{Failures: fields.Failures, Window: time.Duration(fields.Window), Cooldown: time.Duration(fields.Cooldown)}, nil
}
