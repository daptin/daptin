# LLM gateway configuration and guardrail plan

Status: implemented; Daptin now uses llmgateway v0.1.4. The library dependencies for
Boolean composition and scoped invocation/circuit settings are resolved in
[the release](https://github.com/daptin/llmgateway/releases/tag/v0.1.3).
The canonical resource/API guide is [LLM-Providers.md](../wiki/LLM-Providers.md).

## Invariant and authorities

A public model owns its invocation policy; a deployment owns route-specific
reliability policy. Every transport uses the same gateway, catalog snapshot,
identity, model authorization and metering lifecycle.

| Authority | Settings |
|---|---|
| `llm_provider` | Endpoint, credentials, adapter parameters and network access. |
| `llm_model.default_parameters` | Existing operation-specific request/output defaults. |
| `llm_model.guardrails` | Model-owned checker definitions, including composed conditions. |
| `llm_model.invocation_policy` | Retry attempts/backoff, invocation and stream deadlines, SSE keepalive, accounting finalization and cache budgets. |
| `llm_deployment` | Existing routing, pricing, rate/concurrency, request/connect and health controls. |
| `llm_deployment.circuit` | Circuit failure threshold, window and cooldown. |
| Server backend configuration | Raw HTTP body ceiling and aggregate health-probe worker count only. |
| Library runtime | Existing shared infrastructure defaults; model policy overrides remain captured per invocation. |

There is one engine per gateway, composed in the existing lifecycle. HTTP calls,
REST/GraphQL actions, schedules, agents and batch items converge at the library
engine. Daptin supplies resource configuration and persisted identity; it does
not implement Boolean evaluation, retries, timers, cache rules or circuit logic.

## Model guardrails and composition

`guardrails` defaults to `[]`. Omitted entry settings use input phase, enabled,
fail-closed, 1000 ms evaluation timeout, priority 0 and audit-only false.
Null fields, explicit zero evaluation timeout and empty phase/failure mode are
invalid. Phase/name/failure semantics and checker construction belong to library
activation. Daptin validates disabled checker configuration because the library
omits disabled bindings. Its validation-only built-in checker construction opens
no connections or workers, so it needs no optional cleanup path.

The shared registry contains phrase, regex, bounds, HTTP and composite factories.
Composite policies use explicit all/any trees over registered leaves, bounded by
the library's depth, condition-count and configuration-byte limits. Ordinary deny
and evaluation error remain distinct; root failure mode/timeout/audit apply to the
whole tree. Streaming support and cache stability propagate from every leaf.
There is no Daptin expression parser or request-text extractor.

## Scoped reliability and defaults

Invocation and circuit JSON objects default to `{}`. Omitted/zero fields inherit
the existing bundled library defaults. Daptin strictly decodes resource fields
and converts integer milliseconds with overflow checks; the library validates
policy semantics and compiles effective settings into immutable snapshots.

The requested model's retry/cache/deadline policy survives fallback routes. Each
selected deployment supplies its own circuit policy. Explicit client token limits
still precede existing operation-scoped model defaults and the bundled 4096-token
text budget. No second output-default field or server-global LLM key is added.

Valid resource edits use existing versions, events and 27–33 second reconciliation.
Invalid candidates retain the last valid snapshot and expose degraded readiness;
first startup without a valid candidate fails. In-flight calls retain captured
policy. Shared counters/leases retain their existing expiry across policy edits.
The HTTP protocol adds no implicit deadline that truncates a longer model policy;
metadata operations retain a two-minute context deadline. Explicit host caps and
earlier incoming cancellation remain effective.

## Shared action and metering paths

The LLM action helper uses the dispatcher-supplied active transaction, request
and SessionUser, including the administrator role applied by the action handler
after it authorizes the trusted action. It commits before provider work, returns inference errors directly, and opens a
continuation transaction only on success. No nil-transaction, background-context
or guest fallback is present. The LLM performer does not reload membership or
strip the effective action role. SWITCH_USER selects the subsequent active account
for outcomes and usage; guardrails and metering still apply.

Model authorization, metering admission and settlement use the established
context-aware transaction helper. Denied input creates no inference reservation
or provider call; rejected output settles actual usage and consumes quota.
Cancelled settlement cannot hang waiting for the SQL pool or falsely report
completed accounting.

## Qualification

- Library: full suite, race suite, vet and live matrix definition; mixed Boolean
  decisions/errors/timeouts, bounded activation, property propagation and metadata;
  scoped retry/cache/circuit/deadline behavior, fallback, cross-node coordination,
  revocation, invalid reload/repair and retained in-flight snapshots.
- Daptin unit/resource tests: strict units/validation, real resource reloads,
  independently scoped models/deployments sharing one provider, retry/cache/circuit
  effects, default reservation budgets and ownership, disabled composition, and
  authorization pool deadlines with no provider effects.
- Real SQLite processes: REST chat/Responses/embeddings, streaming input,
  REST/GraphQL actions, SWITCH_USER, schedules, uploaded batches and durable agents;
  independent provider journals prove denied inputs have no inference effects.
- Private PostgreSQL/two-node Olric: model defaults and deadline isolation,
  policy revocation, rejected invocation/checker updates and repair/removal.
- Existing authorization and Responses fixtures use relationship APIs (#399).
  Failed-inference cleanup (#398) remains in the shared action adapter. Successful
  inference followed by a later failing outcome is also covered: scheduled tasks,
  GraphQL action resolvers and agent tools roll back the active continuation
  transaction at their existing owning boundaries. The unmetered scheduled-action
  regression reproduced a retained connection before the fix; it now verifies
  connection availability, rolled-back writes and completed inference usage.
  GraphQL sibling mutations and agent failure evidence exercise the other owners.
  The action-specific membership override introduced for #400 is removed: trusted
  action elevation is intentional, and that report is withdrawn.
- Agent tools exercise both empty-string and null assistant content through saved
  canonical history and subsequent tool-result continuation (llmgateway #1).

## Follow-up ownership mapping (#395/#397)

The Daptin follow-up exposes only the raw HTTP body ceiling and
aggregate probe-worker count through existing individual backend settings. See
[Server Configuration](../wiki/Server-Configuration.md#llm-transport-ceiling-and-probe-concurrency)
for defaults, bounds and restart behavior. Resource policies still reload through
the catalog; no LLM config blob or global inference timeout is introduced.

- `stream_keepalive_ms` belongs to the requested public model's invocation policy.
  It controls client SSE heartbeats during setup and between events, retaining the
  15-second protocol default when omitted. Library support for
  [llmgateway #4](https://github.com/daptin/llmgateway/issues/4) is released in v0.1.2.
- `finalization_timeout_ms` belongs to the same model policy, covering accounting
  completion/cancellation and stored-response writes across deployments, independently
  of request cancellation. It retains the 5-second default when omitted. Support for
  [llmgateway #5](https://github.com/daptin/llmgateway/issues/5) is released in v0.1.2.
- Both fields use existing strict integer-millisecond decoding, catalog validation,
  reload and last-valid-snapshot behavior. No additional server config keys are added.
- Inference uses the existing model-owned invocation deadline. Per-deployment
  probe configuration remains in `llm_deployment.health_check`.

The follow-up tests default initialization and invalid startup configuration,
configured aggregate probe concurrency, cancellation and continued inference,
and real SQLite/PostgreSQL admin config writes and restart behavior. Oversized
JSON and multipart bodies reject before provider calls or inference reservations.
Resource-backed tests also verify independent finalization budgets on models
sharing a provider under SQL-pool contention, no false settlement on timeout, and
HTTP keepalive delivery while the provider is silent. Library tests cover fallback,
in-flight reloads, cancellation, revocation and drain. Action and permission
behavior is unchanged. No live installation or persistent OS service is modified.
