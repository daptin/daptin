# Jev-style decision models in Daptin

Status: implemented for Daptin v0.13.88. [llmgateway PR #8](https://github.com/daptin/llmgateway/pull/8)
resolved [issue #7](https://github.com/daptin/llmgateway/issues/7) and shipped as
[v0.1.4](https://github.com/daptin/llmgateway/releases/tag/v0.1.4).
Daptin pins that tagged release without a local module replacement.

The canonical configuration, request contract, action example, limits, and
budget guide is [Decision models](../wiki/Decision-Models.md).

## Implemented invariant

Decision inference reuses the existing gateway, catalog, provider credentials,
routing, guardrails, cache policy, and metering lifecycle. Direct requests use
model execute permission. Named actions preserve the existing HandleAction
authorization boundary and trusted outcome context; the decision performer does
not repeat authentication or authorization. SWITCH_USER and usage ownership use
the existing shared action context.

## Delivered integration

- The typesafe provider and shared decision decoder support typed choice,
  score, and noul questions through POST /v1/systemone.
- The thin $llm.decision performer uses invokeLLMAction and the shared gateway.
  Conditional outcomes consume typed answers with existing references.
- REST, GraphQL, scheduled tasks, batch items, and agent action tools reuse
  their established invocation paths.
- Agent budgets reserve provider-contract token ceilings configured through
  decision_token_limits and settle usage through MeteringService. Missing
  bounds, missing cost prices, and insufficient quota deny external calls.
- Existing LLM action transaction boundaries remain intact: earlier writes
  commit before inference, and later outcomes use the continuation transaction.

## Validation

The upstream full suite, race detector, live-matrix definition check, and vet
passed. Daptin's full ordinary suite, focused vet checks, build, and
TestLLMDecisionCompositionRealE2E passed against the released dependency.
The deterministic E2E covers direct denial, trusted action context, SWITCH_USER
usage ownership, conditional updates, malformed results, transaction boundaries,
GraphQL, batches, scheduled tasks, and configured/denied agent budgets.

Live Jev qualification remains pending credentials and an explicit spending
scope. No live-provider qualification is implied by the deterministic tests.
