package llm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/daptin/daptin/server/resource"
	gateway "github.com/daptin/llmgateway"
	"github.com/daptin/llmgateway/protocol/openai"
)

// Server options are individual backend settings, captured when the runtime
// starts. Model/deployment policy continues to reload through the catalog.
func loadServerOptions(ctx context.Context, world *resource.DbResource) (gateway.Options, openai.Options, error) {
	var engine gateway.Options
	var protocol openai.Options
	transaction, err := world.BeginTransaction(ctx)
	if err != nil {
		return engine, protocol, err
	}
	defer transaction.Rollback()

	var bodyBytes, workers int64
	for _, setting := range []struct {
		name                           string
		defaultValue, minimum, maximum int64
		value                          *int64
	}{
		{"llm.http.max_body_bytes", 16 << 20, 1, math.MaxInt64, &bodyBytes},
		{"llm.health_probe_workers", 8, 1, 64, &workers},
	} {
		value, err := world.ConfigStore.GetConfigValueFor(setting.name, "backend", transaction)
		if errors.Is(err, sql.ErrNoRows) {
			value = strconv.FormatInt(setting.defaultValue, 10)
			err = world.ConfigStore.SetConfigValueFor(setting.name, value, "backend", transaction)
		}
		if err != nil {
			return engine, protocol, fmt.Errorf("configure %s: %w", setting.name, err)
		}
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil || parsed < setting.minimum || parsed > setting.maximum {
			return engine, protocol, fmt.Errorf("%s must be an integer between %d and %d", setting.name, setting.minimum, setting.maximum)
		}
		*setting.value = parsed
	}
	engine.HealthProbeWorkers = int(workers)
	protocol.MaxBodyBytes = bodyBytes
	return engine, protocol, transaction.Commit()
}
