# Decision models

Available in Daptin v0.13.88 with llmgateway v0.1.4.

Daptin can evaluate typed questions against text or JSON using Jev-style models.
The answers compose with ordinary action outcomes: select a team, prioritize a
record, or mark an uncertain result for review. Direct inference uses model
execute permission. Named actions use the existing HandleAction authorization
boundary and trusted outcome context; the performer does not repeat authn/authz.

Decision calls use the same gateway, credentials, catalog, routing, guardrails,
cache policy, and `api_usage` metering as other model operations.

## Configure a model

Use the [LLM gateway configuration guide](https://github.com/daptin/daptin/wiki/LLM-Providers) to create the
credential, provider, public model, and deployment through JSON:API resources
and relationships. For Jev, set:

| Resource | Configuration |
|---|---|
| `credential` | `content` containing `{"api_key":"YOUR_KEY"}` |
| `llm_provider` | `provider_type: "typesafe"`, linked to the credential |
| `llm_model` | Public `name`, e.g. `ticket-decider`; `operations: ["decision"]` |
| `llm_deployment` | Links to model and provider; `operations: ["decision"]`; actual Jev version in `upstream_model` |

JSON columns such as `operations` and `pricing` use JSON-encoded strings in the
resource API, following the gateway guide. Grant execute permission on the
model row to its intended accounts through the existing usergroup relationships.
Provider configuration and its credentials remain backend-controlled.

The `typesafe` provider defaults to `https://api.typesafe.ai/v1` and supports
decision inference only. A configured server speaking the same decision wire
protocol can use `openai-compatible` with an explicit base URL. HTTP and private
network access each require their existing explicit provider opt-in. Daptin
does not host or train the model.

Deployment `pricing` uses the gateway's fixed-point rates. Configure current
provider rates; declare a zero output-token rate explicitly when applicable.
An omitted rate is unknown, not an assertion that the work is free.

## Invoke a decision

Send the authenticated request to `POST /v1/systemone`:

```json
{
  "model": "ticket-decider",
  "state": {"message": "I was charged twice"},
  "questions": {
    "team": {
      "type": "choice",
      "instructions": "Which team handles this?",
      "criteria": {"billing": "Invoices", "technical": "Failures", "other": "Other"}
    },
    "review": {"type": "noul", "instructions": "Does this need a person to review it?"}
  }
}
```

The response contains the public `model`, resolved `upstream_model`, `answers`
under the supplied question IDs, and `usage`.

| Question | Criteria | Answer fields |
|---|---|---|
| `choice` | Object mapping option names to descriptions | `choice`, `probabilities`, `confidence` |
| `score` | Ordered descriptions, low to high | `score`, `legend`, `probabilities`, `confidence` |
| `noul` | Optional `true`/`false` descriptions | `noul`, the probability of yes |

Instructions and descriptions may be text, JSON objects, or arrays. A score
ranges from zero to the final level's array index and may be fractional. A
noul value near 0.5 expresses uncertainty; it is not a boolean or an inference
failure. Confidence values describe the provider's judgment, not a guarantee
of correctness. Choose thresholds using representative application examples.

Requests are limited to 1 MiB, 64 questions, 255 options per choice, and 2–10
score levels. Question and option names must be nonblank and at most 200 bytes.
State must be a JSON string, object, or array. Streaming, media inputs, generated
images, chat sampling controls, and output-token controls are unsupported.
URL-like strings in state remain data; the gateway does not fetch them.
Unknown fields, duplicate JSON keys, and malformed or incomplete provider
answers fail the request. Probability distributions must sum to one within
0.001. No replacement answers are synthesized.

## Compose a named action

This schema defines a ticket resource and an action whose question and eligible
team names are controlled by the backend. Subject loading uses the ordinary
resource path. Later conditional outcomes consume typed answers directly:

```yaml
Tables:
  - TableName: ticket
    Columns:
      - {Name: message, ColumnType: content, DataType: text}
      - {Name: team, ColumnType: label, DataType: varchar(100), IsNullable: true}
      - {Name: review_state, ColumnType: label, DataType: varchar(100), IsNullable: true}
Actions:
  - Name: triage
    OnType: ticket
    InstanceOptional: false
    OutFields:
      - Method: EXECUTE
        Type: $llm.decision
        Reference: decision
        Attributes:
          model: ticket-decider
          state: ~subject.message
          questions:
            team:
              type: choice
              instructions: Which team handles this?
              criteria: {billing: Invoices, technical: Failures, other: Other}
      - Method: PATCH
        Type: ticket
        Condition: "!decision.answers.team.confidence >= 0.9"
        Attributes:
          reference_id: ~subject.reference_id
          team: ~decision.answers.team.choice
          review_state: ready
      - Method: PATCH
        Type: ticket
        Condition: "!decision.answers.team.confidence < 0.9"
        Attributes:
          reference_id: ~subject.reference_id
          review_state: needs_review
```

Install the schema through Daptin's ordinary schema workflow, configure the
`ticket-decider` model, and grant the appropriate action, model, and record
permissions according to the existing action execution rules. Once authorized,
the action runs trusted backend outcomes with the dispatcher's administrator
context. Invoke `POST /action/ticket/triage` with
`{"attributes":{"ticket_id":"TICKET_REFERENCE_ID"}}`. The threshold here is
illustrative. The model's option labels are application data, never dynamic
permission grants or arbitrary action names.

The performer returns `model`, `upstream_model`, `answers`, and `usage` as its
action attributes. Existing outcome references and conditions work unchanged.
As with other LLM actions, inference commits earlier action writes before the
provider call and opens a continuation transaction afterward. A later failure
cannot roll back earlier committed work or consumed inference usage. Put the
decision before business writes when that boundary matters.

`SWITCH_USER` changes the active account for subsequent decision outcomes and
their metering through the existing action context. The decision performer
does not reinterpret or replace that context. A named action can be
invoked through REST, GraphQL, or a persisted scheduled task without duplicating
its inference logic. Batch files can contain `/v1/systemone` items and use the
existing batch lifecycle; model access is checked when each item executes.

## Metering and operational boundaries

Decision usage is recorded in `api_usage` for the active account. Provider
token counts and configured deployment prices determine settled usage; an
unreported count uses the gateway's marked estimate. Failed attempts can still
consume provider usage. Payload capture and retention use the model's existing
metering policy. No separate decision history is stored automatically.

### Agent token and cost budgets

`$llm.decision` inherits the enclosing agent run budget through the existing
action context. Configure provider-contract usage ceilings in the deployment's
`parameters` JSON to make its external calls eligible for that budget:

```json
{
  "decision_token_limits": {
    "input_tokens": 16384,
    "output_tokens": 1024
  }
}
```

These numbers are illustrative. Both fields are required; input must be
positive and output may be explicitly zero when the provider guarantees it.
Use the provider's actual per-attempt maximum counts, including preprocessing
and virtual output tokens. This backend configuration declares the upstream
contract; it does not impose a new token cap on the hosted API. Free output
pricing does not mean zero output token usage. Request bodies cannot set these
bounds, and they are never forwarded as provider request fields.

The gateway reserves the sum of the ceilings across its retry/fallback plan,
using each deployment's configured prices. Admission uses the existing
`MeteringService` run quota. An insufficient budget reaches no provider. On
completion the same reservation settles to actual usage and releases the
unused amount. Missing usage retains the selected attempt's ceiling and is
marked estimated. A provider exceeding its declared ceiling produces an error,
retains its reported usage, and returns no answers to subsequent outcomes; the
configuration or upstream contract must be corrected before relying on it.

Every eligible external attempt must have a declared bound. Unconfigured
external calls retain the established unbounded-exposure denial, and cost
budgets also require complete configured prices. A validated cached answer has
known finite usage and makes no external call, so it can use the existing
cached-admission path without a provider ceiling. Authentication, authorization,
`SWITCH_USER`, and the decision performer are unchanged.

Phrase and regex guardrails inspect the decoded decision state, question
descriptions, and typed answers. Input-token bounds use the request estimate.
Output-token bounds cannot be established for decision inference and produce a
guardrail error; the configured guardrail failure policy applies. HTTP and
composite guardrails receive the canonical request and response as usual.

Exact caching is opt-in through existing model policy. Cache keys include the
decision state and question definitions, model catalog revision, and principal
scope unless a public cache is explicitly configured. Revoking execute access
still denies a previously cached answer. Automatic fallback to chat or automatic
tool execution is not part of decision inference; express escalation as an
explicit named action workflow.
