# LLM gateway configuration and guardrail plan

Status: supported Daptin changes implemented; scoped reliability and mixed Boolean
composition are blocked on library support.

Scope: Daptin [#387](https://github.com/daptin/daptin/issues/387) through
[#397](https://github.com/daptin/daptin/issues/397). The working checkout is based
on `94f102d66d9824723a67475c5104ddb570485446`, with llmgateway dev.37.

## Invariant and authorities

A public model owns its invocation policy; a deployment owns route-specific
reliability policy; the server owns shared infrastructure bounds. Every transport
uses the same gateway, catalog snapshots, identity, authorization, and metering.
A library constructor parameter does not establish the correct product scope.

| Authority | Configuration |
|---|---|
| `llm_provider` | Provider account, endpoint, credential, adapter parameters, network access. |
| `llm_model` | Capabilities, operation-specific output defaults, guardrails, and eventually retry/cache/invocation/stream deadline policy. |
| `llm_deployment` | Existing upstream mapping, routing weight/priority, pricing, rate/concurrency limits, request/connect timeout, health checks; eventually circuit policy. |
| Library runtime | Existing infrastructure bounds retain bundled defaults; no new backend settings. |

Two public models can share providers and upstream models while enforcing
different policy. One public model can route across several deployments/providers.
Its invocation policy must survive route selection, retries, and fallback models;
the selected deployment supplies its own circuit and per-attempt controls.

Established paths:

- `server/server.go` constructs one `server/llm.Gateway`; its host constructs one
  library engine and protocol handler. Do not introduce an engine per model.
- `server/endpoint_llm.go` mounts that handler. Actions call `Gateway.Invoke`;
  schedules use those actions; agents invoke the same gateway; batch items use
  its handler under the persisted batch owner's session.
- `auth.SessionUser`, model `CanExecute`, and normal resource update permission
  remain separate authorities. Invoking a model grants no right to edit policy.
- `daptinCatalog.Load` reads through existing resource helpers in a transaction;
  the library validates/builds a candidate and atomically activates it. Existing
  resource versions, events, and 27–33 second reconciliation detect model changes.
- `MeteringService`, `api_usage`, and `api_quota` own durable admission/settlement.
  Olric owns shared operational counters, leases, cache, and event coordination.

## 1. Guardrails on the existing model

Add `llm_model.guardrails`, a JSON array defaulting to `[]`. No new entity,
relationship, authorization mode, membership cache, or policy service is needed.
Each entry is owned and permissioned as part of that model's configuration.

| Entry field | Contract |
|---|---|
| `name` | Unique and nonempty within the model. |
| `kind`, `config` | Registered checker plus its strict library JSON configuration. |
| `phase` | Input by default; output/both where meaningful. Bounds is input-only. |
| `priority` | Ascending library order; ties use stable internal policy ID. |
| `timeout_ms` | Evaluation budget, default 1000 ms, positive effective duration. |
| `fail_mode` | Closed by default; explicit open permits evaluation errors, not ordinary denies. |
| `audit_only`, `enable` | False and true respectively by default. |

Map entries to library Guardrails and the owning model's
GuardrailIDs within the existing candidate. Internal checker IDs combine model
reference and entry name; they are not public Daptin resource IDs. Model version
changes already invalidate the fingerprint; no new scan/subscription is needed.
The library validates names, phases, failure modes, and enabled checkers during
activation. Validate disabled checker configuration in the adapter, using bundled
factories without network calls, because the library skips disabled bindings.

Register phrase, regex, bounds, and HTTP factories before engine construction.
Reuse library request-text extraction, streaming capabilities, cache stability,
ordering, and enforcement. Input rejection must precede model-provider work on
every entry point; output rejection follows inference and preserves real usage.
HTTP checkers transmit extracted text to an explicitly configured endpoint;
retain HTTPS/private-network controls, redirect rejection, response bounds, and
positive evaluation deadlines. Add no prompt/response retention for policy audit.

All enabled entries must pass. Any-match allow patterns implement OR; multiple
entries implement AND. This expresses A AND (B OR C), required-all, and conjoined
forbidden phrases. Mixed conditions such as contains(A) OR NOT contains(X) need
library composition support, tracked in
[llmgateway #2](https://github.com/daptin/llmgateway/issues/2). Do not implement a
Daptin expression evaluator or declare full #387 completion before that dependency.

Malformed candidates retain the last-good snapshot and report degraded readiness.
First startup with an invalid catalog fails. Valid model edits need no restart;
activation is eventual across nodes, and existing requests retain their snapshot.

## 2. Output budgets reuse existing model defaults

Use `llm_model.default_parameters`; do not add a second default-output column or
an adjustable engine-wide output default. Existing operation-scoped fields are:

```json
{
  "chat": {"max_completion_tokens": 80},
  "responses": {"max_output_tokens": 80},
  "text_completion": {"max_tokens": 80}
}
```

Configure defaults only for operations declared on the model. Explicit client
parameters win, aliases normalize through the library, then the model default
applies; omitted model defaults use the bundled 4096-token text output budget.
Admission reserves that effective budget. These are defaults,
not hard caps. Input-phase bounds rules can reject an excessive normalized budget.
Test two models sharing an upstream with different defaults, explicit aliases,
reload/restart independence, and reservations belonging to the active account.

## 3. Model/deployment reliability policy requires library support

The latest published dev.37 catalog does not expose the following scoped fields:

| Future owner | Policy needed |
|---|---|
| Model | Retry attempts and backoff. |
| Model | Invocation, first-event, and stream-idle deadlines. |
| Model | Cache lifetime, cache operation/fill-wait budgets, maximum entry bytes. |
| Deployment | Circuit failure threshold, observation window, cooldown. |

Dependency: [llmgateway #3](https://github.com/daptin/llmgateway/issues/3).
Existing deployment request/connect timeouts and health configuration already
work; preserve them. Existing model defaults and cache capability flags also
remain usable. Do not expose retry/cache/circuit/deadline controls in `_config`
while waiting for the appropriate library catalog contract.

Continue Daptin guardrails and output-default tests now.
Do not add inert resource columns or locally invent the missing library schema.
When a release supplies the contract:

1. Add only necessary configuration to the existing `llm_model` and
   `llm_deployment` definitions, choosing field names/units from that contract.
2. Map through the existing catalog loader and immutable candidate activation.
3. Retain requested model policy across fallback routes; apply selected route
   circuit policy. Keep authorization, credentials, metering, and routing separate.
4. Apply edits via resource versions/events/reconciliation, without server restart.
5. Prove isolation between concurrent models and deployments sharing an upstream,
   rejection/repair, in-flight snapshot retention, and cross-node counters/cache.

The library must reconcile its HTTP total deadline with model invocation policy,
so a protocol default does not silently truncate a longer model deadline. Do not
add an adapter timeout, retry loop, or shared-engine mutation to work around this.
Only Daptin sources may change in this task; the owning library issue records the
blocked work. Full #392–394 and model-deadline portions of #395 remain pending.

## 4. Keep existing infrastructure defaults

Do not introduce a gateway backend configuration key, parser, admin-handler hook,
or startup settings read. Shared protocol body limits and keepalive, probe worker
count, and finalization timeout continue using the bundled library defaults. This
change exposes configuration only through the existing model/deployment resources.
No server-wide override interface is part of this work. Server-wide tuning parts
of #395 and #397 therefore remain outside this change; their configurable behavior
is not claimed as completed.

## Delivery and verification

1. Keep model guardrails and their cross-surface tests, and retain the action
   failure and metering cancellation fixes required by those tests.
2. Remove the proposed backend configuration mechanism completely, including
   constructor loading, validation hooks, and its documentation/tests.
3. Prove output defaults and updates through the existing model field, including
   distinct models sharing one upstream and no server restart.
4. Re-run the ordinary suite, changed-package vet, real all-entry-point SQLite
   tests, and the private PostgreSQL/Olric cluster test. Check production diff
   scope and `git diff --check`.
5. Implement scoped reliability and full Boolean composition after their library
   releases; do not claim blocked issue acceptance from constructor-option tests.

Required behavioral coverage: REST chat/Responses/embeddings, streaming input,
direct Invoke, named REST and GraphQL actions, SWITCH_USER, scheduled actions,
batches, and durable agents. Record independent upstream calls to prove denials
have no inference side effect. Verify model update permissions differ from execute,
usage follows the active user, malformed policies retain last-good state, policy
removal/repair converges across nodes, and ordinary models remain unaffected.

Keep the database accounting regression: a cancelled finalization must neither
hang waiting for a connection nor falsely report settled usage. Existing library
infrastructure behavior remains outside the configuration work.

Production changes should stay in existing schema, catalog, and gateway. The LLM
action helper returns inference errors before opening a continuation transaction (regression tracked in
[Daptin #398](https://github.com/daptin/daptin/issues/398)); the metering adapter
uses the existing context-aware transaction helper for admission and settlement.
No shared resource signature, transport implementation, or unrelated subsystem
needs to change. Public detail belongs in [LLM-Providers.md](../wiki/LLM-Providers.md).

## Evidence and remaining dependencies

Supported Daptin behavior is implemented through existing paths:

- Model phrase/regex/bounds/HTTP policies, defaults, disabled/audit rules,
  input/output phases, fail modes, strict activation, reload and removal.
- Required-any/all, A AND (B OR C), forbidden phrases, case/substring semantics,
  input and normalized output bounds, output rejection accounting and quota.
- REST chat/Responses/embeddings, streaming input, direct invocation, REST/GraphQL
  actions, SWITCH_USER, scheduled actions, uploaded batches, and durable agents.
  Independent provider journals prove denied inputs cause no inference.
- Fallback enforcement, cache/account isolation, permission revocation, dynamic
  HTTP policy decisions bypassing cache, redirect/network controls and timeouts.
- Independent model output defaults and explicit aliases, actual held reservation
  budgets/owners, hot reload, restart and PostgreSQL/Olric convergence.
- Rejected catalog candidates retain last-good state; valid repair/removal converges.
- Cancelled metering finalization stops waiting for a database connection without
  falsely reporting settlement.

[Daptin #399](https://github.com/daptin/daptin/issues/399) is repaired locally:
existing authorization and Responses fixtures use supported relationship APIs,
including permission grants/revocation, instead of unavailable join endpoints.
Both real-process regressions pass. The tests also exposed
[Daptin #400](https://github.com/daptin/daptin/issues/400): wrapper action privileges
could leak into model authorization. The action adapter now resolves persisted
memberships once for the active account; wrapper permission alone cannot grant
model access. SWITCH_USER and usage ownership use that same active account.

Qualification uses `go test ./...`, changed-package vet, the four real SQLite
LLM guardrail/declarative-action/authorization/Responses tests, and the private
PostgreSQL 16/two-node Olric guardrail test. No live installation or persistent
OS service is modified.

Only scoped reliability policy and general mixed Boolean composition remain
blocked within this revised plan, by [llmgateway #3](https://github.com/daptin/llmgateway/issues/3)
and [#2](https://github.com/daptin/llmgateway/issues/2), respectively. Dev.37 remains
the latest published release. Server-wide tuning in #395/#397 is outside the
revised scope: bundled infrastructure defaults remain, with no new configuration
entry or exposed constructor settings.

## Transaction and validation contract

The shared LLM action helper receives an active transaction, request context, and
session from the dispatcher. It resolves persisted memberships for the active
account, commits before provider work, returns inference errors directly, and
opens a continuation transaction only on success. Spent transactions fail through
normal database operations before inference. There is no nil-transaction branch,
background-context fallback, or guest substitution.

Guardrail defaults apply when fields are omitted. Explicit null fields, zero
timeout, and empty phase/failure mode are invalid. Disabled checker construction opens no connections or workers, so it needs no
optional cleanup branch. There are no arbitrary rule-count or name-length caps.
