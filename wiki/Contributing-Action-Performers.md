# Contributing action performers

A performer is a Go handler that runs one outcome in a Daptin action. The action
defines who can run the workflow, which inputs it accepts, and how its outcomes
fit together. An outcome with `Method: EXECUTE` selects a registered performer
by its `Type`. Registering the performer makes it available to action
definitions. Clients call the named action through `/action/<OnType>/<Name>`.
See [[Custom-Actions]] for action definitions and outcome syntax.

## Decide where the behavior belongs

Start with the operation and the Daptin component that already owns it. For a
workflow made of existing CRUD operations and outcomes, write an action
definition. Add a performer when an outcome needs Go behavior, such as invoking
a service or applying validation that belongs to an existing subsystem.

Keep the performer small. Have it translate its evaluated attributes into the
inputs that the resource or service accepts. When a feature is also exposed
through an upload, protocol adapter, or worker, reuse the same implementation
at the point where the policy and side effects are enforced.

For example, a schema-validation action could let an admin check a proposed
schema and get diagnostics without saving it. The upload path would run the
same validator against the current schema before writing metadata or requesting
a restart. This matters for admins whose only access is through Daptin APIs,
and it keeps uploads safe when the preflight is skipped or the schema changes
between the two calls.

## Implement and wire the performer

1. Implement `actionresponse.ActionPerformerInterface` with a stable `Name()`
   and a `DoAction(outcome, inFields, tx)` method. Built-in handlers commonly
   live in `server/actions`. The method receives evaluated outcome attributes
   and the active transaction.
2. Register the constructor through `GetActionPerformers` in
   `server/action_provider/action_provider.go`. Pass in the resource, service,
   or callback the handler needs from the existing runtime composition.
3. Wire the named performer into an action with an `EXECUTE` outcome. Declare
   caller inputs in `InFields` and map the values the performer needs in
   `OutFields[].Attributes`. Built-in action definitions live in
   `server/resource/columns.go`. Use existing action permissions and access-group
   configuration for the audience the action is meant to serve.
4. Return useful errors to the action runner. Check evaluated values before
   asserting their types or using them for side effects. Return an
   `ActionResponse` for a client-facing result. If later outcomes need structured
   data, return a responder containing an `api2go.Api2GoModel` and give the
   outcome a `Reference`. The runner stops the `EXECUTE` outcome chain when
   the performer returns an error.

### An existing example

The administrator action `POST /action/world/restart_daptin` has an outcome like
this:

```yaml
OutFields:
  - Type: __restart
    Method: EXECUTE
    Attributes: {}
```

The action definition grants execution through the normal administrator-group
rules. The performer calls the injected restart callback with the action
transaction. The runtime owns the durable restart request and process lifecycle.
See [the action definition](https://github.com/daptin/daptin/blob/master/server/resource/columns.go)
and [the restart performer](https://github.com/daptin/daptin/blob/master/server/actions/action_restart_system.go).

## Preserve identity, permissions, and transactions

- Use the action's existing execute checks for permission to invoke the
  workflow. Downstream resources, credentials, and providers still enforce
  their own access rules.
- Treat the action definition as backend-controlled and values derived from
  caller input as untrusted. Use the server-provided `auth.SessionUser` when an
  operation needs the active account. Outcomes may run with elevated authority,
  and `SWITCH_USER` can select another account for later outcomes. Use the
  owning subsystem's identity context for rules that apply to the originating
  caller. Caller-supplied IDs or group lists carry no authorization authority.
- Use Daptin reference IDs at the feature boundary and pass the active
  transaction into the existing `DbResource` or service operation. Let the
  owning action boundary commit or roll back. Keep permission, validation,
  audit, and events on the established resource path.
- Bound external calls using the active request context and the service's
  timeout. For operations with reservation and completion phases, follow the
  subsystem's existing lifecycle. Use the shared metering service where usage
  is metered.

## Test through the action

Use a unit test for input and error handling and an action-level test for
the behavior callers depend on. Cover the intended caller, a denied caller,
and any failure that must roll back writes or prevent external side effects.
When several entry points expose the same operation, exercise each relevant
entry point. Use the repository's
[shared Go E2E harness](https://github.com/daptin/daptin/blob/master/scripts/testing/GO_TESTS.md)
for executable-package tests.
