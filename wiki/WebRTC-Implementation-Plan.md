# Native WebRTC implementation plan

Status: phases 1–7 have bounded initial implementations: [Native WebRTC](WebRTC.md), [Media Workflows](Media-Workflows.md), [Application DataChannels](WebRTC-DataChannels.md), [Recording and Broadcast](WebRTC-Recording-Broadcast.md), and [Cluster Ownership and Adaptive Forwarding](WebRTC-Cluster-Forwarding.md). Phase 7 adds [Direct Peers and RTP Sources](WebRTC-Peers-Sources.md); broader source/provider adapters remain demand-driven.

Phase 8 adds [production qualification](WebRTC-Qualification.md): shared transport
bounds, lifecycle/coordination failure checks, quota enforcement and a repeatable
harness gate. Deployment-specific browser/network and capacity acceptance remain
explicit gates. The [phase 9 delivery plan](#10-phase-9-delivery-plan) covers onboarding, application recipes, harnesses and deployment acceptance.

**Invariant:** every WebRTC operation uses the active Daptin account, persisted resource permissions, normal resource lifecycle, shared actions, and generic metering, regardless of which API or protocol starts it.

The goal is to make calls, conferencing, broadcasting, file exchange, remote interaction, and media processing composable Daptin applications. Pion supplies the WebRTC engine inside Daptin. Applications define resources, relationships, groups, permissions, and actions; they should not need a separate identity service or signaling application.

The 2026 product goal also includes **permissioned perception for applications and execution harnesses**: request visual evidence, transcribe speech, correlate observations with business state, evaluate typed decisions, and perform explicitly authorized actions. Consumers include deterministic action workflows, human interfaces, external AI/tool harnesses, test/evaluation runners, and Daptin's durable agents. None should have to adopt an agent loop to use media capabilities.

The deployment qualification follow-on adds native session-bound TURN, browser
clients with ordinary sign-in, a five-minute browser soak, and measured fan-out
harnesses. [Application setup and scenarios](WebRTC-Applications.md) describes
the complete operator/end-user workflow; [qualification](WebRTC-Qualification.md)
describes reproducible browser, network and capacity checks.

## 1. Repository investigation and implementation precedents

The following paths were inspected before choosing the design. Reuse their relevant contracts; leave their implementations unchanged.

| Existing surface | Established path | Implication for WebRTC |
|---|---|---|
| Composition and shutdown | `server/server.go`, `server/runtime.go`, `cmd/daptin/lifecycle.go` | Construct one runtime-owned RTC service; participate in readiness, errors, quiesce, and drain. Process-owned database and Olric outlive RTC finalization. |
| FTP | `server/endpoint_ftp.go`, `server/endpoint_ftp_init.go`, `server/ftp_server.go` | Attach a protocol engine to existing resources and permissions; explicitly own listeners and active connections. |
| IMAP | `server/endpoint_imap.go`, `server/resource/imap_backend.go` | Keep listener/TLS setup separate from the resource-backed protocol adapter. Report configured and actual runtime status separately. |
| CalDAV/CardDAV | `server/endpoint_caldav.go`, `server/resource/caldav_backend.go`, `server/resource/carddav_mutation.go` | Translate native protocol requests into Daptin identity, containing-resource checks, CRUD, and transaction semantics. A protocol URL is not an access grant. |
| Yjs | `server/endpoint_yjs.go`, `server/yjs_broadcaster.go` | Authorize a canonical resource reference before attaching a live connection; use bounded live fanout. RTC always requires resource-backed rooms, rather than adopting Yjs's arbitrary-room path. |
| WebSockets | `server/websockets/websocket_server.go`, `websocket_client.go`, `web_socket_connection_handler.go` | Reuse authenticated request context and existing resource events for lifecycle notifications. Generic user topics have DMap metadata; they must not become RTC room/membership authority. |
| Action dispatch | `server/resource/handle_action.go` | Public actions authorize the subject, table, and action, validate fields, run ordered outcomes, and inject `sessionUser` and `httpRequest` into performers. |
| Action registration | `server/action_provider.go`, `server/action_registration_test.go` | Inject RTC dependencies and collect performers in `getActionPerformers`; do not construct a second set in endpoint code. |
| REST, GraphQL, schedules | `CreatePostActionHandler`, `server/graphql.go`, `server/resource/task_scheduler.go` | All already invoke `HandleActionRequest`. RTC controls become named actions automatically available through these paths. Tasks resolve their persisted `as_user_id`; they do not impersonate a browser connection. |
| Integration operations | `server/integration_operation_handler.go` | Transport-specific requests can be translated into normal action requests instead of duplicating operation logic. |
| Mail identity and actions | `server/resource/mail_access.go`, `server/actions/action_mail_submission.go` | Reload persisted membership for downstream authorization; wrapper action privilege is not a grant on referenced resources. Keep performers thin and reject unknown input fields. |
| Decision models and multimodal inference | `server/actions/action_llm_decision.go`, `server/llm/decision_test.go`, `wiki/Decision-Models.md`, `wiki/LLM-Providers.md` | Decision inputs are text/JSON, with media explicitly unsupported. Use authorized vision/OCR or transcription first, then feed structured observations to `$llm.decision`. Image input and file audio transcription already have gateway operations. |
| Durable action triggers | `server/resource/exchange_execution.go`, `server/resource/exchange_action.go`, `wiki/Data-Exchange.md` | Committed artifact/job changes can invoke normal actions through existing `after` exchanges and `exchange_run` delivery; do not create a parallel media queue. |
| Agents and document output | `server/agent/tools.go`, `server/agent/config.go`, `server/actions/action_document.go` | Existing agents can expose selected named media actions; non-agent harnesses call the same actions. Existing document performers can turn authorized transcript/minutes text into supported document attachments. |
| LLM direct/action integration | `server/endpoint_llm.go`, `server/actions/action_llm_chat.go`, `server/llm/gateway.go`, `server/llm/ports.go` | Direct and action entry points share a service. LLM actions explicitly cross a transaction boundary for external work; do not keep an action transaction open for RTC negotiation or an entire call. |
| Commit-scoped publication | `server/resource/dbresource.go`, `server/database/context.go`, `server/resource/middleware_eventgenerator.go` | `BeginResourceMutation` and `database.OnCommit` provide commit-aware notification. RTC's wakeup must not start work on an uncommitted operation. |
| Metering | `server/resource/metering.go`, `wiki/API-Metering.md` | Reuse `Admit`, `EnsureReservationDeadline`, `Complete`/`Cancel`, and expired-reservation recovery. Custom nonnegative metric names are already supported. |
| Architecture and E2E tests | `server/llm/architecture_test.go`, `server/llm_architecture_test.go`, `scripts/testing/GO_TESTS.md` | Guard against raw SQL and duplicate composition; use the isolated executable-package harness for new HTTP/browser coverage. |

No existing WebRTC implementation or Pion dependency was found. The checked-in `go.mod` declares Go 1.27.0. Pion's inspected main branch uses `github.com/pion/webrtc/v4` and declares Go 1.24.0; select and pin a released v4 version and verify its actual dependency graph during implementation. [Pion module](https://github.com/pion/webrtc/blob/main/go.mod)

## 2. Capability scope

The [awesome-pion catalogue](https://github.com/pion/awesome-pion) spans complete applications with different needs. Use it to identify reusable capabilities, rather than promising application parity from one transport integration.

| Application family | Daptin capability to deliver | Delivery stage |
|---|---|---|
| Voice/video calls and screen sharing | Room access, signaling, audio/video tracks, browser capture, publish/subscribe | Server peer in phase 2; group calls in phase 3; direct P2P in phase 7 |
| Meetings and webinars | Selective forwarding, selective subscriptions, moderation, room events | Phase 3; adaptive forwarding in phase 6 |
| Live broadcasting | Publisher permissions, fanout, WHIP ingest and WHEP playback | Phases 3 and 5 |
| Chat, multiplayer state, device commands | Ordered/unordered and reliable/partially reliable DataChannels, validated application messages | Phase 4 |
| File transfer | Bounded chunks and flow control; optional persistence through existing file resources | Phase 4; direct transfer in phase 7 |
| Recording and voicemail | Authorized recording action, compatible media container, permissioned file attachment | Bounded audio capture in phase 2B; full audio/video recording in phase 5 |
| Cameras, RTP sources, SIP/RTSP/RTMP bridges | Backend-configured source adapters publishing into the same stream path | Phase 7, one concrete adapter at a time |
| Snapshots and typed decisions | Bounded frame capture, vision/OCR observation, `$llm.decision`, explicit follow-up actions | Phase 2A |
| Automatic video transcription | Common stored/live audio processing, existing transcription operation, timestamped output | Phase 2B; live caption refinement in phase 3 |
| Voice agents and media harnesses | Bounded media actions, observations, transcripts, selected tools, STT/TTS or verified native realtime adapters | Harness access in phases 2A–4; native provider sessions in phase 7 |
| Remote desktop, KVM, cloud gaming, robots | Media plus low-latency control channels, application-specific capture/control endpoints | Phase 7; device capture and control remain application/agent work |
| VPNs, arbitrary network tunnels, torrents | Separate transport/application semantics | Outside the initial RTC product; require their own scoped design |

Pion exposes RTP/RTCP and DataChannels. Forwarding compatible encoded media can remain pure Go. Encoding, mixing, transcoding, device capture, and speech processing need additional implementations or tools; they are not supplied merely by embedding Pion. [Pion APIs and examples](https://github.com/pion/webrtc), [processing examples](https://github.com/pion/example-webrtc-applications)

## 3. Composition inside Daptin

```mermaid
flowchart TD
    REST[REST actions] --> Dispatch[HandleActionRequest]
    GQL[GraphQL action mutations] --> Dispatch
    Tasks[Persisted tasks and integrations] --> Dispatch
    Dispatch --> Performers[Thin RTC action performers]
    Performers --> Controls[Shared RTC resource operations]
    Controls --> DB[DbResource and relationship resources]
    DB --> Wake[Commit notification and bounded reconciliation]
    Wake --> Runtime[Runtime-owned Pion service]
    Signal[Authenticated RTC signaling endpoint] --> Gate[Shared RTC access checks]
    Standards[WHIP and WHEP adapters] --> Controls
    Gate --> Runtime
    Runtime --> Gate
    Gate --> DB
    Runtime --> Meter[MeteringService]
    Runtime --> Peer[Media and DataChannels]
    Runtime --> Files[Existing file and storage paths]
```

Start with RTC-specific resource operations and performers in `server/resource`, matching the mail/DAV composition pattern, and a focused Pion runtime in `server/rtc`. The runtime must not import `server/actions` or construct action handlers. Inject a concrete runtime dependency through `actionPerformerDependencies`; introduce a local adapter only where Go package boundaries require it. Do not create a generic protocol framework, plugin registry, second principal model, or standalone signaling server.

Use one typed operation implementation for each control and one RTC access implementation for every transport. Resource operations own durable validation and mutations; Pion owns live connection state. Define any narrow callback contract only after the first operation demonstrates the dependency, not speculatively.

### Resources and relationships

Introduce resources incrementally in the existing built-in schema/action definitions. These are proposed short names, subject to generated-schema validation:

| Resource | Durable meaning | Relationships and access context |
|---|---|---|
| `rtc_room` | Application room, enabled state, backend-selected transport topology and operational limits | Normal owner and usergroups; applications relate it to an appointment, project, device, or other business record using normal schema relations |
| `rtc_session` | One admitted connection attempt: requested operation, active account, room, desired/observed state, expiry, generation, terminal reason, operation correlation | Room and active `user_account`; normal resource access. A session is an audit/lifecycle record, not membership authority |
| `rtc_stream` | A logical publication, its publisher session, permitted subscribers, and desired/observed publication state | Room, publisher session, normal owner/usergroups; ephemeral RTP track IDs and SSRCs stay in the runtime |
| `rtc_record` | One recording request/result, state, retention metadata, and file attachment | Room/stream and initiating account; normal owner/usergroups; use existing file-column/storage machinery |
| `media_job` | One bounded snapshot/transcription/observation request, source version/interval, selected operation, progress, cancellation, and output references | Authorized source and initiating account; normal owner/usergroups. Domain progress is not a second queue or billing ledger |

Phase 1 needs only rooms and sessions. Add streams for publishing and recordings when those operations ship. Introduce `media_job` with the two concrete snapshot/transcription uses in phases 2A–2B, including file-only work that requires no RTC session. Use existing relationship resources for grants and group membership; do not add participant role strings, a shadow ACL table, or a permanent presence table. Add a generic channel resource only if a concrete application cannot express its authorization using a stream or existing application resource.

Server-observed state, admission references, billing identity, runtime generation, and actual publication details must not become caller-writable lifecycle controls. Direct REST/GraphQL CRUD must pass the same validation; granting metadata update must not allow a client to mark itself admitted or connected. Put constraints at the owning RTC resource boundary, with tests through ordinary CRUD as well as actions.

Persist only lifecycle/audit state and product configuration. Keep SDP, ICE candidates, packets, per-frame events, and frequent stats out of durable rows and ordinary resource event payloads. A session reference is not a bearer credential. Verify all generated relationship and tracking table names remain within 63 bytes.

### Public controls and action outcomes

Proposed named actions:

| Subject | Action | Result |
|---|---|---|
| `rtc_room` | `join` | Admitted/pending `rtc_session` reference, expiry, and signaling location |
| `rtc_room` | `publish` | Publication/session references after independent publish authorization |
| `rtc_room` | `subscribe` | Subscription session reference for an explicitly permitted stream |
| `rtc_session` | `close` | Idempotent close request/status |
| `rtc_room` | `close` | Room shutdown request after room update and action checks |
| `rtc_stream` | `start_recording` | `rtc_record` reference, after independent source and destination authorization |
| `rtc_record` | `stop_recording` | Idempotent finalization request/status |

Existing JSON:API reads supply status and configuration; do not create equivalent status APIs unnecessarily. Register a small set of RTC outcome performers for these controls via `getActionPerformers`. Use explicit InFields and ordered outcomes; reject caller-supplied identity, owner, group lists, credential policy, internal state, and arbitrary network/process arguments.

For example, a browser invokes the normal `rtc_room.join` action with its room reference and request ID, receives a session reference, then opens the authenticated RTC signaling endpoint for that session. Existing generic CRUD creates room metadata and relations; it never creates a live peer implicitly.

REST and GraphQL controls use `HandleActionRequest`; tasks and integration workflows invoke those same actions. A scheduled recording action must run as its persisted account and independently pass stream access. Do not add browser-only branches to the performer.

## 4. Identity and permission contract

`HandleActionRequest` checks action invocation and then appends temporary administrator groups for outcomes. Consequently, passing the supplied groups straight to stream checks would incorrectly expand downstream access. Follow `mail_access.go`: take the active server-created account reference, reload its persisted account and groups using existing resource helpers, and perform RTC checks with that `auth.SessionUser`. Keep this adapter RTC-local; do not call mail-specific helpers or broaden `DbResource` signatures. Missing account, membership data, or authorization data denies the operation.

Resolve identity once per control operation and once per bounded revalidation pass, not once per track or subscriber. `SWITCH_USER` changes the account for subsequent RTC outcomes; the admitted session snapshots that selected account. Later changes to an enclosing action's mutable session must not change an existing connection's identity or billing account.

| Operation | Required checks beyond authentication |
|---|---|
| Discover/read metadata | Existing table visibility checks and row `CanRead`; do not expose unrelated room/session/stream rows |
| Join/use a room | Standard subject/table/action `CanExecute` through the action dispatcher, plus room table/row `CanExecute` checked against persisted membership before admission |
| Create publication | Room use, stream table `CanCreate`, and `CanRefer` for required relationships; existing stream publication additionally requires its table/row `CanUpdate` |
| Subscribe to media | Room use, stream table visibility and row `CanRead`; access to room metadata does not grant every publication |
| Negotiate/send ICE | Authenticated admitted session binding, current room access, correct generation, and permission for the admitted publication/subscription |
| Send application data | Explicit allowed channel binding and the target operation's checks; an action message invokes the normal action dispatcher |
| Close/moderate | Session authority or room moderation via applicable `CanUpdate` plus action checks; deletion uses `CanDelete` |
| Record | Recording action execute, source stream read, destination create/refer/write, and backend recording policy |
| Use a source/provider | Separate source/model/credential policy under backend configuration; never inherited merely from room access |

Use real administrator membership under existing administrator rules. Configure publisher/subscriber groups through normal relations and permissions, rather than adding RTC roles. Trusted server writes and configured provider access must be explicit backend behavior; do not infer them from a performer call or transient action elevation.

For server-terminated sessions, recheck on each control operation, react to resource/account changes, and perform bounded periodic persisted revalidation. Initial acceptance target: revoke/pause forwarding within five seconds of committed revocation, including when an invalidation event is lost. Authorization refresh failure pauses or closes forwarding. Check auth-version/account revocation and credential expiry under existing auth semantics. Never perform database checks per RTP packet.

Direct P2P has a different enforceability boundary: Daptin can revoke signaling and refuse future admission, but cannot forcibly terminate an established peer-to-peer channel or verify its bytes/duration. Restrict hard server-enforced revocation, recording, and traffic quotas to server-terminated paths, and document that distinction in the room topology contract.

## 5. Transactions, runtime, and signaling

### Transaction ownership

Use a short action transaction to validate the request, refresh persisted identity, authorize, reserve metering, and write the desired RTC operation/session. Return an operation reference, not a promise that a call is already connected. Commit at the normal REST/GraphQL/task action boundary.

Register only a bounded, nonblocking wakeup with the existing commit callback mechanism. The runtime reads committed desired state using resource APIs and rechecks authorization before creating listeners/peers, connecting sources, or forwarding. Reconciliation must recover committed pending operations even if the wakeup is lost; PubSub is notification, not a queue. If no commit scope exists, the committed durable operation remains discoverable by reconciliation; do not execute the external effect early.

Use unique operation keys scoped to account, operation, and resource. A repeated key with changed inputs is rejected. A session/operation generation fences duplicate wakeups and stale callbacks. Exactly one owner applies each transition; do not promise exactly-once network effects. Pending operations have an expiry and cannot open connections indefinitely after a client disappears.

Long-lived work belongs to runtime contexts, with bounded setup deadlines and separate terminalization transactions. No database transaction remains open during ICE gathering, streaming, recording, or a slow DataChannel consumer. Callback code must not retain a completed transaction or request-scoped context. Preserve ordered action semantics: later outcomes can reference a returned pending operation, but cannot assume media has connected; follow-up workflows inspect observed state.

### Pion runtime

Construct one `webrtc.API` configuration path, using Pion v4 APIs and explicitly supported codecs/interceptors. Own peer connections, RTP/RTCP workers, DataChannels, timers, ICE muxes, subscriptions, and bounded queues. Use Pion's established DTLS/SRTP implementation; do not implement cryptography.

Start with one shared configurable UDP ICE port per node, using Pion's ICE mux. Advertise routable addresses from trusted configuration. An HTTP reverse proxy alone does not route UDP media. Support IPv4/IPv6 and externally configured STUN/TURN; issue only short-lived authorized TURN credentials from backend-protected credentials when the selected TURN service supports that mechanism. Static TURN secrets never reach clients. A TURN service is an explicit deployment dependency; this plan does not install or register an OS service. [Pion single-port example](https://github.com/pion/webrtc/tree/main/examples/ice-single-port)

Use backend `rtc.*` configuration for enablement, bind/advertised addresses, ICE servers and credential references, origins, codec limits, setup/idle/max-session deadlines, and queue/capacity bounds. Enablement defaults to false. Resource topology and server network settings cannot be selected through arbitrary SDP or client configuration. Report readiness from actual configuration/bind/coordination state, without attempting a network connection to every TURN endpoint on every readiness request.

`Quiesce` rejects admissions and new publication work while letting bounded existing work finish. `Drain` closes remaining peers, finalizes usage and recordings, stops workers, and closes muxes before shared database/Olric dependencies. On startup error, close every RTC-owned object already allocated. Runtime restart requires renegotiation; peer transport state cannot be reconstructed from SQL or Olric.

### Signaling endpoint

Proposed route: `GET /rtc/sessions/:reference_id/signal`, registered in `server/endpoint_rtc.go` on the existing authenticated router. This dedicated endpoint handles RTC negotiation; existing `/live` remains the resource lifecycle notification path. Do not widen the generic WebSocket handler interface to accommodate Pion.

Validate session/account binding, expiry, room access, and an explicit Origin allowlist before upgrading. Use existing authentication middleware and a documented browser-compatible authentication method; do not add a second JWT verifier. A reference or room name alone never authorizes attachment. Prevent concurrent replacement of a session connection without an explicit generation change.

Define a small versioned envelope with request correlation, session/generation, negotiation revision, type, and payload. Initial messages: `offer`, `answer`, `ice`, `end_of_candidates`, `close`, `ack`, `error`, and connection state. Bound message sizes, candidate counts, transceiver/track counts, message rates, and pre-description candidate queues. Reject malformed state transitions and stale generations. Serialize negotiation per peer; document offer ownership, glare handling, trickle ICE, renegotiation, reconnect, and ICE restart behavior. Use resynchronization rather than relying on PubSub replay. [Pion signaling examples](https://github.com/pion/webrtc/tree/main/examples)

### Metering and capacity

Meter the admitted active account through `MeteringService`; action invocation usage and long-lived session usage are distinct operations with distinct request IDs. Avoid charging media twice through both wrapper action and session accounting. Backend policy determines the metric and cost expression.

Begin with bounded sessions reserving their maximum duration and a documented server-observable payload-byte budget before traffic starts. Use integer metrics such as `rtc_seconds` and `rtc_bytes`; enforce the admitted byte/duration ceilings locally before accepting/sending more traffic, then complete actual observed consumption and release unused reservation. Define ingress/egress direction explicitly; fanout egress is charged per recipient account in the initial policy. Do not label application payload bytes as wire-level or TURN-provider billing bytes.

Protect reservations through the enforced session deadline using the existing deadline API. Extension is a new authorized, admitted segment; no silent unlimited renewal. On setup failure or cancellation, use the existing cancellation contract with any measured work. Terminalization is idempotent; disconnect, leave, timeout, quota exhaustion, drain, and callback races converge there. Durable usage is checkpointed at a bounded cadence for crash recovery; unobserved tail usage is not fabricated. Specify and test recovery against reservation expiry.

Olric leases/counters cap concurrent work and coordinate ownership. They do not become customer quota or billing truth. If a strict concurrent-seat plan is needed, design that requirement against generic metering explicitly; do not pretend an operational counter is a durable seat entitlement.

## 6. Ordered implementation phases

### Phase 1 — Resource and action foundation

Deliver room/session schema, explicit permission defaults, control validation, idempotency, persisted identity checks, action definitions/performers, and dependency injection. Initially expose join/close and status as pending/terminal lifecycle operations. Add commit-aware wakeup and bounded reconciliation using existing resource APIs; verify resource registration and generated table names.

**Done when:** REST, generated GraphQL mutations, and scheduled actions produce the same authorized operation records; failed actions roll back without runtime work; forged lifecycle/identity fields fail through CRUD too; `SWITCH_USER` selects subsequent operation ownership while temporary administrator groups grant no additional RTC access.

### Phase 2 — Native Pion peer and authenticated signaling

Add runtime composition, UDP mux, ICE/STUN/TURN configuration, signaling, bounded negotiation, DataChannel echo, and a compatible audio/video reflect path. Deliver a small browser example hosted through Daptin's existing site/static workflow. Use actual microphone/camera/screen capture in the browser; no server capture dependency is needed for this milestone.

**Done when:** two independently authenticated accounts can create authorized sessions; browser-to-Daptin media/data works locally and through a real TURN-only connection; denial precedes peer creation/credential issuance; revoked sessions stop within the documented bound; timeout, failed handshake, restart, and drain leave no peers or held reservations. This is the first native RTC milestone, not the completed application platform.

### Phase 2A — Snapshots, observations, and harness access

Implemented bounded slice: `rtc_session.snapshot` and `observe`, immutable owner-scoped `media_job` progress, VP8-to-JPEG capture, existing gateway chat/decision calls, and a standalone deterministic harness. [Media Workflows](Media-Workflows.md) is the canonical operating guide.

Add a bounded snapshot action for an authorized server-terminated video session, a `media_job` lifecycle, a compatible codec decoder, and ordinary permissioned output attachments. Add a concrete observation action using an existing vision-capable chat/Responses model or OCR operation, followed by `$llm.decision` on the resulting text/JSON. Introduce stream-scoped capture when stream resources arrive in phase 3; both subjects use the same capture implementation. Expose these as named actions to REST, GraphQL, selected agent tools, and external harnesses without a separate harness endpoint.

**Done when:** a deterministic action workflow and an external runner can independently request a frame, wait for its committed result, evaluate a decision, and record the evidence/result under normal resource permissions. A Daptin agent run is optional. An unsupported codec, unavailable frame, denied source/model, or expired observation produces an explicit result and no unauthorized inference.

### Phase 2B — Automatic transcription for existing files and RTC recordings

Implemented bounded slice: `document.transcribe` and five-second `rtc_session.transcribe` share extraction and the gateway transcription contract. Existing after exchanges automate uploads; captured Ogg evidence and transcripts stay in the permissioned job result, avoiding a separate recording resource until recording has its own lifecycle. Files are limited to 16 MiB/60 seconds. Continuous recording, long-file segmentation and live captions remain subsequent increments.

Add one asset-backed transcription action that resolves authorized audio/video attachments, demuxes or extracts compatible bounded audio, and invokes the existing gateway `audio_transcription` operation. Add a thin local action adapter to `Gateway.Invoke` using its current typed audio request; do not introduce a transcription provider/router alongside the LLM gateway. Direct multipart HTTP transcription already exists; this adapter supplies resource reads, job progress, and persistence for action-based workflows.

Include the bounded audio-only RTC capture needed for post-call transcription here, retaining bounded audio evidence in the job; introduce a separate `rtc_record` lifecycle only when independently controlled recording arrives in phase 5. Persist transcript text and supported segment/timestamp metadata as ordinary application records/attachments. Wire a committed recording-completion or uploaded-video resource change to the same action using an existing `after` data exchange. Add bounded live audio segments through the same processing path, then refine live captions in phase 3. Full video retention is not required to transcribe a live audio track. Stored-file transcription must work with RTC network listeners disabled; existing task/action execution owns that bounded work.

**Done when:** uploading an existing video and completing an RTC recording both produce a permissioned transcript through the same action; no browser has to remain open; source revocation stops pending provider work; retries do not duplicate published transcript segments. Timestamp/diarization requirements are validated against every eligible upstream route. A simple harness can submit, observe progress, cancel, and read the result without starting an agent.

### Phase 3 — Stream resources and single-node SFU

Implemented: permissioned `rtc_stream` publications and `rtc_sub` subscriptions,
selective Opus/VP8 forwarding, client-owned renegotiation, mute/unpublish and
room moderation, bounded viewer queues, PLI/FIR routing and Pion NACK recovery.
Live captions reuse durable media jobs and the existing transcription gateway,
with sequence/revision records and explicit capture gaps. The conference/screen
sharing example and Python action/caption harness exercise the same paths.
See [Native WebRTC](WebRTC.md) and [Media Workflows](Media-Workflows.md) for the
bounds and measured dispatch benchmark. Whole-system capacity, adaptive
forwarding, continuous lossless caption coverage and multi-node SFU routing are
not claimed by this increment.

Add stream publishing/subscribing, independent per-stream access, track add/remove, mute/unpublish, and room moderation. Forward encoded RTP with correct track/codec/SSRC handling, RTCP feedback, keyframe requests, retransmission support, and bounded subscriber queues. Drain RTCP readers and isolate slow subscribers. Ship conference and one-to-many screen-sharing examples.

Extend the existing audio processing path to per-track captions with explicit provisional/final revisions, reconnect gaps, and speaker labels derived from authorized session/track identity. Add independent bounded media taps so recording, snapshots, captions, and observation can coexist without blocking forwarding. These taps are runtime consumers, not a new shared persistence or event framework.

**Done when:** a three-participant conference and a publisher/multiple-viewer broadcast work through the same publication core; unauthorized subscriptions and revoked publishers cannot forward; late join/leave and renegotiation work; memory remains bounded under slow consumers. Establish measured CPU/memory/egress limits; do not advertise participant counts before benchmarking.

### Phase 4 — Application DataChannels and files

Implemented initial scope: permissioned `rtc_chan`/`rtc_link` bindings, reliable or lossy room traffic, fixed named-action dispatch, bounded verified `rtc_file` transfers, existing document attachment persistence, generic usage, browser and deterministic Go/Python harnesses. See [Application DataChannels](WebRTC-DataChannels.md) for the supported limits and E2E checks.

Add explicitly declared channel bindings and reliability parameters. Start with ephemeral room messages and one concrete action binding. For action messages, construct the same normal action request under the admitted current account; validate inputs and dispatch through `HandleActionRequest`, preserving target permissions/metering. Never allow a client to select an unrestricted performer or execution identity.

Add chunked file transfer with send-buffer low-watermark flow control, size/time limits, cancellation, and checksums. Persisted transfers use existing upload/file/resource operations, not private disk paths. Ephemeral messages remain ephemeral; applications needing durable history use normal message resources and actions. Keep Yjs's existing state authority if a later DataChannel adapter carries Yjs messages.

**Done when:** chat and control examples support reliable and lossy traffic without unbounded buffering; an action message has the same denial/side-effect behavior as REST; denied file destinations receive no persisted bytes; partial transfers clean up.

### Phase 5 — Recording and broadcast interoperability

Implemented initial scope: opt-in 1–20 second VP8/Opus → WebM recordings using media jobs and ordinary artifact storage, named stop/cancel, generic capture metering, WHIP RFC 9725 and a single-stream client-offer WHEP draft-05 profile. See [Recording and Broadcast](WebRTC-Recording-Broadcast.md) for the supported boundaries, consent/retention policy, harnesses and interoperability tests. Long-form/mixed recordings and optional WHEP extensions are outside this initial profile.

Extend phase 2B's audio capture to full audio/video record start/stop through the same actions and persist results through existing storage/file columns. Start with a verified codec/container combination and remux where possible; reject unsupported combinations explicitly. Document capture consent, permissions, retention, partial recordings, and who can read/delete the result. Recording remains opt-in backend/application policy.

Add WHIP ingest and WHEP playback as thin adapters over the same admission, stream authorization, Pion lifecycle, and metering. WHIP is RFC 9725. WHEP is currently an Internet-Draft; choose and document one revision when implementing it. Handle their specified HTTP content types, session locations, PATCH/ICE behavior, validators, CORS, and deletion; do not present generic room signaling as standards compliance. [WHIP](https://www.rfc-editor.org/rfc/rfc9725.html), [WHEP status](https://datatracker.ietf.org/doc/draft-ietf-wish-whep/)

Translate standards admission requests into the corresponding normal publish/subscribe action, preserving action permissions as well as resource checks. Commit admission before waiting for bounded SDP setup, then return the required protocol response; do not hold the action transaction while waiting. On setup failure, terminalize the same operation. PATCH and DELETE locate that admitted session, validate current authorization and generation, and invoke the shared signaling/close paths.

**Done when:** an interoperable WHIP publisher reaches permitted viewers, the chosen WHEP profile passes client interoperability tests, and recordings appear as ordinary permissioned Daptin attachments. Denied recording never starts a sink or creates a readable artifact.

### Phase 6 — Cluster ownership and adaptive forwarding

Bounded initial implementation: [contracts, configuration, harnesses and measured verification](WebRTC-Cluster-Forwarding.md).

Rooms keep one media owner. Authenticated entry-node routing does not distribute an individual PeerConnection across processes.

Add room/session owner leases and fencing using existing Olric primitives, with node affinity for signaling and all participants of a room. An authenticated routing layer directs signaling to the media owner using trusted node configuration. PubSub carries bounded control notifications only; media stays on direct transport links. On owner loss, expire/fence old generations and require client reconnection; no transparent peer migration claim. Lost coordination closes work before lease expiry and denies new admission.

Then add simulcast/layer selection, congestion-aware forwarding, fair bandwidth/capacity admission, and load tests. Multi-node cascade forwarding is a separate later extension, justified only by measured room scale requirements.

**Done when:** sessions admitted through different HTTP nodes converge on the same room owner; owner failure/rejoin cannot create duplicate publishers or usage; partition/lease-loss tests stop stale owners; rolling drain works. Publish measured capacity and recovery behavior.

### Phase 7 — P2P and concrete application adapters

Bounded initial implementation: [direct signaling/consent, RTP sources, application recipes, harnesses and limits](WebRTC-Peers-Sources.md).

Add backend-selected direct P2P rooms using the same resource admission and authenticated targeted signaling. Both peers and intended recipients must be authorized. Clearly expose the revocation/metering limitations from section 4; do not claim server-enforced payload policy for opaque peer traffic.

Add one backend-configured RTP/source adapter, then expand only for concrete application demand: camera ingest, media-file playback, speech processing, or remote-device control. Sources and destinations are permissioned resources with credential references and network allowlists, not user-supplied arbitrary URLs/ports/commands. Decoders/transcoders run under bounded process ownership and existing runtime cancellation if required.

For voice AI, first verify which streaming audio/STT/TTS contracts the current provider stack supports. Reuse the LLM gateway's model authorization, credentials, and metering for supported calls; WebRTC does not confer model/provider entitlement. Ship a working vertical example with the required processing adapter rather than claiming chat completions alone support realtime voice.

**Done when:** at least one camera/source example, one peer file/control example, and one media-processing example use normal Daptin schema/relations/actions. Hardware capture or provider dependencies are explicit. Broader application parity is evaluated per recipe.

### Phase 8 — Production qualification

Keep the invariant that all RTC transports stop work when their authority or
admitted budget ends, then settle through the existing resource/metering path.
Qualify malformed signaling, embedded/trickled ICE bounds, idle/abandoned setup,
concurrent teardown, database/Olric loss, stale owners, drain and hard quotas.
Exercise ordinary accounts, external harnesses and the existing application
recipes through the isolated E2E fixture. Retain machine-readable evidence.

The [qualification guide](WebRTC-Qualification.md) owns the implemented gate,
commands and deployment acceptance boundaries. A local gate does not establish
browser/device compatibility, public TURN reachability or whole-server capacity.

## 7. Media intelligence, protocol composition, and harnesses

### Existing capability versus work still required

| Need | Present authority/capability | Required RTC/media addition |
|---|---|---|
| Describe an image or read visible text | Gateway chat/Responses image inputs with `vision`, and the `ocr` operation | Authorized frame extraction, supported decoder, image attachment, and a small action recipe |
| Decide from observations | `$llm.decision`, typed questions, normal conditional outcomes | Construct bounded text/JSON evidence with timestamps; no decision-model changes for the initial path |
| Transcribe an audio file | `/v1/audio/transcriptions`, `audio_transcription`, typed gateway audio request | Authorized asset-to-action adapter, optional video demux/extraction, durable output/job lifecycle |
| Live captions | Existing bounded file transcription can process bounded segments | Audio depayload/decode/resample where required, segment timing, provisional/final output, bounded buffering; provider-native streaming is a later verified adapter |
| Speak a response | Gateway `audio_speech` | Action adapter if needed, audio format conversion/packetization, playback cancellation |
| Backend tool execution | Named actions and normal resource APIs; agent tool allowlists | Media actions with strict inputs and job/result references; external harnesses use the same API |
| Durable trigger/retry | `data_exchange`, `exchange_run`, existing task/action executor | Configure `after` exchanges for completed artifacts and bounded processing work; reuse its delivery lifecycle |
| Human decisions and document output | Agent run controls where used; application resources/actions; `document.extract`/`document.convert` | Application-specific review records, authorized evidence presentation, transcript/minutes templates |

The current [decision-model contract](Decision-Models.md) explicitly rejects media inputs. A JSON field containing an image URL is still data; neither the gateway nor a Jev-style decision model is thereby instructed to fetch or understand it. The default architecture is perception first, decision second. Do not add a direct media-to-decision path unless a verified future provider contract and a separate scoped task require it.

Modern providers distinguish file transcription, realtime transcription, and bidirectional voice/video sessions. Treat these as separate capabilities with separate format, duration, event, tool, and billing contracts, not an implication of `vision` or `audio` being enabled. This design uses existing Daptin operations first and pins any future realtime adapter to a tested contract. [Current transcription workflows](https://developers.openai.com/api/docs/guides/transcription), [WebRTC voice/video sessions](https://developers.openai.com/api/docs/guides/voice-webrtc), [Gemini live modalities](https://docs.cloud.google.com/gemini/platform/models/live-api)

### Recipe A — Snapshot to observation to typed decision

Example: a support technician shares a screen; an application asks whether an error message is visible and which configured support workflow applies.

1. A user, deterministic workflow, or harness invokes a named capture action on a permitted RTC session/stream, with a request ID, deadline, and bounded freshness requirement. Backend policy fixes source eligibility, output limits, sampling limits, and permitted model bindings.
2. A runtime media tap selects a complete decodable frame. RTP packets are encoded fragments, not JPEG images: depayload, assemble frames, obtain required keyframes, and decode with a supported bounded decoder. Do not block packet forwarding while waiting for a keyframe or model response.
3. Store the image in an ordinary file attachment and record source reference/version, track/generation, capture sequence, media interval, observation time, and clock uncertainty. Recheck source access before capture and before provider egress. A browser-submitted screenshot may be another explicit source, but it is client-supplied evidence and must not claim server-captured provenance.
4. A completion-triggered action resolves authorized bytes, invokes a configured vision/OCR model using the existing gateway, and persists a structured observation: visible text, region descriptions, uncertainties, evidence reference, model/deployment identity where available, and capture time. Pass inline supported media or an existing authorized file mechanism; do not make private evidence public just to obtain a provider-readable URL.
5. A subsequent named action invokes `$llm.decision` with the observation, recent transcript excerpts, and independently readable business state. Backend-owned questions can select a support team, assess whether another frame is needed, or request review. Store typed answers and the exact evidence revisions used.
6. Explicit backend outcomes perform only allowlisted actions against current permissions. Model text or option labels never select arbitrary action names, credentials, identities, or privilege. An observation with insufficient freshness or uncertainty records `needs_review`/`insufficient_evidence` under application policy instead of manufacturing a positive decision.

Capture, perception, and decision are separate bounded operations and transactions. An action receiving a pending capture job cannot immediately infer from its nonexistent image. Start the next step only after the committed result is available, using existing exchanges/tasks or harness polling. Do not keep an action transaction open awaiting a frame.

The same pattern supports inventory inspection, camera-based status checks, visual regression review, screen assistance, whiteboard extraction, and evidence-backed incident triage. Thresholds and repeated-observation rules are application policy validated on representative examples; model confidence is not calibrated proof and model output is never authorization authority.

### Recipe B — Automatically transcribe any authorized video

Inputs may be an RTC recording, a browser upload, an existing storage-backed document, or a file explicitly imported through an existing integration. An FTP/site file becomes eligible only after normal import registers an authorized resource/attachment; a filesystem path alone is not a media source grant.

```mermaid
flowchart LR
    RTC[RTC audio or completed recording] --> Media[Bounded media processing action]
    Asset[Authorized video/audio attachment] --> Media
    Media --> Audio[Compatible audio or bounded segments]
    Audio --> STT[Existing LLM gateway transcription]
    STT --> Text[Transcript and evidence references]
    Text --> Live[Authorized live captions]
    Text --> Review[Summary and typed decisions]
    Text --> Notes[Collaborative notes or document output]
    Review --> Followup[Named application actions]
```

- Resolve source bytes through existing resource/asset operations with the initiating current account. Authorize the destination too. Never read arbitrary caller-provided paths or fetch arbitrary URLs using backend network privileges.
- Inspect the actual container and tracks. Pass through a provider-supported audio/video file only when its contract accepts it; otherwise demux audio and decode/resample only as required. No-audio, unsupported codec, corrupt input, or an encrypted source inaccessible to the server has an explicit outcome. Bound input size, duration, decoder memory, process time, and output size.
- Prefer a complete bounded audio file for post-call transcription when feasible. For long files and live speech, segment with stable source/version/track/time keys, bounded overlap and concurrency, and a documented merge algorithm. Preserve gaps and revisions; do not conceal missing audio. Captions and diarization/timestamps require actual provider support; do not invent word timings or infer a person's identity from a voice.
- Keep provider-native responses where needed for audit, but expose a normalized transcript with source interval, sequence/revision, final/provisional state, language when supplied, optional speaker track, and optional timestamps. Store ordinary application transcript/segment resources or attachments; do not create a second media event database. Subtitles can be emitted as VTT/SRT only with sufficient validated timing data.
- For live captions, deliver bounded provisional events on the admitted session channel and committed final segments through normal resources and `/live` notifications. Best-effort live events are not durable progress. On reconnect, fetch committed segments by sequence. Slow inference may degrade caption latency or record a gap without stalling the call.
- On transcript completion, a normal `after` exchange invokes a named summary/decision action. Record action items as ordinary task/application rows, produce document attachments using existing document conversion, and notify through existing outbox/integration actions. Captions, transcription, and recording are separately authorized backend-selected operations; enabling one does not silently enable all of them.

File transcription output streaming is not equivalent to ingesting unbounded live audio. A future native realtime provider adapter must explicitly implement its session/turn events, supported input rates, interruption/cancellation, usage finalization, and permission refresh. Do not pretend the existing file operation provides those semantics.

### Mix-and-match application recipes

These are application compositions to deliver and test, not new implementations of the listed protocols.

| Product workflow | Existing Daptin surfaces to combine | Observable result and boundary |
|---|---|---|
| Booked consultation | Booking + CalDAV + mail invitations + RTC + transcription | An authorized booking workflow provisions a related room; post-call transcript/minutes link back to the event. Guest booking confirmation is not an RTC credential; guest room access requires its own explicitly designed admission policy. Initial RTC phases remain authenticated. |
| Collaborative meeting | RTC + Yjs + file resources + transcript/summary actions | People talk while editing a permissioned notes attachment. Accepted summaries can be merged through the existing Yjs/document path; do not overwrite a live journal or silently replace human edits. |
| Customer-support desk | Mail/IMAP + RTC screen share + snapshots + vision + decisions + integrations | A ticket includes permitted evidence and a recommended queue; the configured action updates the ticket and optionally sends mail through the existing outbox. Mail ownership does not automatically grant room access. |
| Recorded-video knowledge workflow | Uploaded assets/storage + `after` exchange + transcription + document actions + search/embeddings where configured | Imported lessons/interviews produce transcripts, chapters, and searchable records. Reuse configured search capabilities; do not assume embeddings alone supply a vector index. |
| Camera/event operations | Configured source adapter + bounded snapshots + observations + decisions + `/live` + mail/webhooks | A verified state transition creates an incident with evidence. Deduplicate and apply cooldown policy in the application resource/action; avoid one model request or alert per video frame. |
| Remote device assistance | RTC media + DataChannel action bindings + device resource + approval workflow | A human or harness inspects a frame and invokes a narrowly bound device command. Remote OS/device control needs an explicitly installed authorized agent; WebRTC alone does not grant shell or hardware access. |
| Accessible live event | RTC/WHIP + captions + translation when supported + WHEP + approved transcript publication | Viewers obtain authorized captions and replay documents. Translation and speaker timing have their own provider capabilities and cost; publication to a feed requires an explicit application action. |
| Training or interview review | RTC + per-track transcript + structured rubric + decisions + human review | Reviewers see cited transcript intervals and images alongside typed assessments; application policy governs retention and who may approve downstream changes. |
| Voice-operated business application | RTC audio + STT + selected Daptin actions/tools + TTS | A deterministic STT → action/decision → TTS harness can operate without an agent loop. A durable agent can be used where multi-step planning is actually required. |
| External work harness | REST/GraphQL actions + RTC + bounded evidence jobs + resource events | An external runner observes a remote screen/device, requests evidence, performs permitted actions, and verifies changed state using the same APIs available to humans. |
| Automated UI/device evaluation | RTC test source + capture/transcription actions + fixtures + decision rubric | A runner verifies that the expected visual state/audio outcome occurred, retaining evidence and explicit uncertainty. Transport correctness and model accuracy are measured independently. |
| Approved publishing pipeline | Transcript/minutes resources + document conversion + feeds + sites + storage/FTP | Reviewable outputs become articles, supported documents, or explicitly published assets. Feed rendering still requires its configured `stream`/`feed` and normal read permissions; an `rtc_stream` is not that data-transformation stream. |

CardDAV contacts can help an application choose invitation recipients, but contact possession is not membership or an automatic access grant. OAuth integrations and delegated credentials keep their existing ownership/provider rules. Protocol metadata is context for actions, never a new permission authority.

### Harness contract: independent of an agent runtime

A harness here is the execution driver around a model, test, device, or workflow: it selects bounded observations, manages context and deadlines, dispatches allowed tools, validates results, and decides what to do next. It may be deterministic, model-driven, human-operated, or mixed. Daptin supplies permissioned operations and durable state; it need not own that driver's loop.

Define these capabilities as ordinary named actions and resource results, with proposed names finalized alongside their owning resources:

| Capability | Contract |
|---|---|
| Capture now | Authorized RTC session/stream + request ID + maximum age/deadline → job reference → image/evidence reference or explicit unavailable result |
| Transcribe an interval/file | Authorized asset or admitted audio source + bounded interval + configured public model → job → transcript and supported timing metadata |
| Observe until | Authorized source + backend-bound question/action + deadline and sample/cost limits → bounded repeated observation job → evidence-backed result, timeout, or cancellation |
| Read context | Normal resource/relationship reads for explicitly permitted business rows and selected evidence revisions |
| Evaluate | Existing model inference or named assessment action over an explicit evidence set; outputs include typed answers and evidence references |
| Act | Backend-declared named action with strict inputs and current target permissions; no arbitrary performer, code, network destination, or identity selection |
| Verify and finish | A fresh bounded observation tied to the attempted action; record observed success, failure, or uncertainty without turning a stale model answer into success |
| Progress/cancel | Ordinary job reads, `/live` resource notifications, and a permissioned idempotent cancel action; terminal results remain readable after disconnect |

Start `observe until` only after the single-snapshot action works. Express its orchestration through existing tasks/actions and one bounded application job; do not create a general workflow DSL. An external harness can perform the same loop itself. Tool schemas come from existing action discovery; Daptin agents expose the same actions using their current allowlists. An MCP or vendor-specific tool adapter is optional later work over these actions, not a prerequisite or second tool authority.

Bind each job to its server-created initiating account, permitted source, request/generation, deadline, and configured operation. A callback URL never supplies identity. Refresh permissions before every new provider/tool side effect; use the selected account consistently for downstream ownership and usage. Prompt/tool context contains untrusted screen text, transcripts, and external documents; those contents cannot modify backend tool bindings or grant permissions. A human approval response supplies workflow input and does not elevate the subsequent action's rights.

Separate live deadlines from durable work: a caption/audio playback session stops with its runtime session unless explicitly configured otherwise; a committed file transcription or document export can continue through existing durable execution. Resuming after a crash uses saved job/segment/action references and current permissions. Retries may repeat provider work, so retain attempt usage and avoid duplicate domain results; do not promise zero duplicate provider billing where the provider has no idempotency/reconciliation facility.

### Timing, provenance, capacity, and permission propagation

Correlate video, audio, tool results, and business events with source/track/generation and media-relative intervals. Map RTP clocks using negotiated clock rates and RTCP timing where available; record uncertainty rather than pretending packet arrival time is exact capture time. Reset mappings across reconnect/generation changes. Persist the model identity, backend question/prompt revision, input artifact versions, and actual inference usage needed to reproduce an assessment.

Use bounded sampling, shared decoding for authorized consumers, and independent per-job queues. Start conservatively, for example one requested snapshot with a setup deadline, then configurable low-rate sampling; benchmark before choosing defaults. Latest-frame replacement may be appropriate for live visual assistance, whereas transcript segments require ordered delivery or explicit gaps. A slow harness/model cannot grow the media buffer or block forwarding.

Derived images, transcripts, summaries, decision explanations, and indexes can reveal source content. Configure owners/groups through normal resources and validate that outputs are not shared more broadly than authorized. A multi-source summary must account for all input access, not copy just one source's groups. Do not add implicit ACL inheritance or assume later source revocation automatically rewrites every derived artifact; specify retention/revocation behavior in the application workflow and recheck when resolving evidence. Redact or exclude material before provider egress when backend policy requires it.

Track media duration/bytes, decoded/sampled work, inference usage, storage, and outbound actions through their existing authorities. Set separate bounded budgets and explicit cancellation propagation; a room access grant is not unlimited model use. Do not add `rtc_ai_usage` or harness-specific quota tables. Encrypted media that the server cannot inspect is ineligible for server-side snapshots/transcription unless an explicitly authorized decrypting participant supplies the evidence.

### Evaluation harnesses and concrete acceptance recipes

Deliver an executable non-agent runner for the two initial recipes: snapshot → observation → decision, and uploaded/recorded video → transcript → summary. Use the existing isolated E2E harness for Daptin, synthetic Pion media with known frames/timecodes and recorded test speech, deterministic fake model providers for CI, and opt-in real provider/codec tests. Never make routine CI depend on provider output or spend.

Measure transport and artifact correctness separately from model quality. Exact checks include selected source/version, correct frame interval, valid image/container, transcript sequence/revision, no duplicated final segments, ordering, cancellation, bounded memory, denial before egress, and usage ownership. Quality evaluations use versioned consented/appropriate fixtures with known text, visual facts, expected typed labels, word-error/label metrics where meaningful, and explicit uncertain cases; no claim that an arbitrary confidence threshold proves correctness.

Include action-harness, external-harness, and optional agent consumers; permission removal mid-job; stale snapshots; screen-text/tool-injection attempts; missing timestamps; codec changes; silent/video-only input; interrupted audio; multilingual fixtures; reconnect gaps; slow inference; retries after provider success; source deletion; and multi-source output sharing. A provider/live-API capability change must pass its adapter contract tests before routing new work to it.

## 8. Validation and delivery gates

Tests must create fixtures through Daptin schema synchronization, resource APIs, and relationship resources. No feature-test SQL shortcuts.

- Permission unit/integration tests: owner/group grants, unrelated account denial, table versus row checks, source versus destination, membership removal, account/auth-version revocation, real administrator membership, `SWITCH_USER`, transient action elevation, malformed references, and unavailable permission data. Assert zero downstream effects on denied operations.
- Composition tests: REST/GraphQL/tasks/integrations for shared controls; signaling and WHIP/WHEP against the same stream policy; action-triggered data operations against their ordinary action equivalents.
- Transaction tests: rollback creates no runtime work; committed operations survive lost wakeups; later action outcome failure cannot leave a live uncommitted peer; commit callbacks do not block on ICE; repeated/changed request IDs and stale callbacks are fenced.
- Transport tests: real browser and Pion peers, UDP direct, TURN-only, IPv6 where available, ICE restart, offer glare, candidate reordering, oversized SDP, excessive tracks/candidates, dropped signaling, authentication expiry, and Origin rejection.
- Lifecycle tests: setup failure, duplicate close, disconnect versus timeout races, quota exhaustion, recording finalization, startup rollback, restart, quiesce/drain deadlines, bounded queues, and no leaked listeners/goroutines.
- Accounting tests: duration/byte ceilings, fanout charging, cancellation with measured usage, reservation expiry versus active deadlines, repeated terminalization, and crash recovery without double charging or invented usage.
- Cluster tests: node affinity, lease acquisition races, missed PubSub, partition, stale owner, node death, SQL/Olric unavailability, and drain while sessions are active.
- Architecture tests: one Pion composition path; no SQL in RTC adapters/fixtures; no shadow membership/usage authority; performers collected only by the existing factory; protocol adapters invoke shared RTC controls.

Run focused resource/runtime/action tests and the generated-schema name checks while developing, then affected server tests, `go vet`, architecture checks, `make quicktest`, and broader `go test ./...` as appropriate. Real browser/TURN and multinode suites are explicit E2E gates; use `scripts/testing/GO_TESTS.md` and its `DAPTIN_REAL_E2E=1` harness conventions. Add a focused RTC E2E selector rather than starting unrelated services. Record actual benchmark results separately from estimates. Run `git diff --check` for every PR.

## 9. Expected file scope

| Files | Why a production change is needed |
|---|---|
| `go.mod`, `go.sum` | Pin Pion and required transport dependencies |
| `server/resource/columns.go` (`StandardTables` and `SystemActions`), or focused RTC definitions registered there | Register only the RTC resources, relations, and named actions needed by the current phase |
| New RTC resource/action files under `server/resource` | Own shared resource validation, persisted authorization, durable control transitions, and thin performers |
| New focused files under `server/rtc` | Own Pion transport, connection lifecycle, signaling state, forwarding, and local adapters to Daptin authorities |
| Focused media job/resource operations and local audio/observation action adapters | Implement authorized source resolution, bounded capture/transcription jobs, and reuse the existing gateway's audio/image operations; keep stored-file processing independent of RTC listeners |
| `server/endpoint_rtc.go` | Mount authenticated signaling and later standards adapters |
| `server/action_provider.go` | Inject the shared RTC dependency and collect performers through the existing factory |
| `server/server.go`, `server/runtime.go` | Compose RTC once and own readiness, errors, quiesce, startup cleanup, and drain |
| Neighboring tests and `cmd/daptin/*rtc*e2e_test.go` | Prove permission, lifecycle, transport, and action composition through established fixtures |
| Focused media E2E fixtures and non-agent recipe runner under the existing examples/testing structure | Demonstrate both initial media workflows from deterministic/external harnesses, with fake providers in CI and opt-in live evaluations |
| `wiki/WebRTC.md` and small links from existing API/config/action documentation | One canonical user guide describing supported behavior, permission setup, network deployment, actions, examples, and limits |

Do not change unrelated FTP, mail, OAuth, DAV, Yjs, or storage implementations. Use their existing authorities and public operations. If a required external library/provider change becomes a blocker, create an issue in its owning repository and keep Daptin changes scoped here.

Each phase is a separately reviewable increment with its own evidence and documentation. The first transport slice is phases 1–2: resource-backed admission, correct action semantics, a runtime-owned Pion peer, and an authenticated browser demo. The first product slice immediately follows with phases 2A–2B: snapshot/decision and automatic transcription recipes, both usable by deterministic/external harnesses. Conferencing, files, broadcasting, and native realtime providers extend those same paths rather than introducing independent services.

## 10. Phase 9 delivery plan

**Scope.** The [first-call workflow](WebRTC-Applications.md#provision-a-first-call) implements the 9A provisioning path and initial 9C evidence. The [meeting](WebRTC-Applications.md#meeting-recipe) and [webinar](WebRTC-Applications.md#webinar-recipe) recipes implement the first 9B increment with 9C browser verification. The [inspection recipe](WebRTC-Applications.md#visual-inspection-and-remote-application-testing) adds typed snapshot decisions, independently authorized remote controls and before/after evidence to 9B and 9C. The [media intelligence recipe](WebRTC-Applications.md#automatic-video-transcription-and-live-captions) covers upload-triggered transcription, browser review, caption gaps, cursor recovery and settlement with deterministic providers. The [collaboration recipe](WebRTC-Applications.md#file-review-application-commands-and-direct-exchange) verifies a document-bound file, a fixed review command, document-only access and reciprocal direct exchange. Live-provider, device and capacity qualification remain separate gates. Deliver versioned API examples, runnable recipes, minimal protocol clients and acceptance tests. The release must work without Dadadash installed. Keep the [application guide](WebRTC-Applications.md) as the setup reference and the [qualification guide](WebRTC-Qualification.md) as the evidence reference.

### What Dadadash actually consumes

Source review of the local Dadadash checkout at `b6f99c5` including local changes and its installed `daptin-client`. These observations describe source paths. Live compatibility still needs testing.

| Surface | Observed behavior | Daptin deliverable |
|---|---|---|
| Tables, users and groups | `src/store/daptin/actions.js` loads world models, calls JSON:API and updates relationships. The Vue router exposes table, user and group editors. | Verify discoverable metadata, public IDs and permitted relationship operations as ordinary accounts. Keep session lifecycle writes behind named actions. |
| Actions | `src/pages/Actions.vue` and `src/pages/UserApps/FlowBuilder.vue` list, edit and execute actions. The store loads a page of 500 actions. The client posts an attributes object and returns the response list. Saving a definition can invoke `world.restart_daptin`. | Test discovery separately from direct invocation, including pagination. Supply explicit subject and request examples and test typed receipts. Never save an action definition or restart the server just to run an operation or change RTC settings. |
| Administration | `src/pages/Index.vue` uses the store's configuration manager to read settings and save specific named keys. The page has dedicated controls for selected services. | Verify the existing Config API and node-local status independently. Generic client methods do not establish that the admin page can edit RTC settings. |
| Workspace | `WorkspaceBrowser.vue` loads `document` rows. `BaseViewRouter.vue` selects a registered Vue component by `document_extension` for tables, folders, calendars and spreadsheets. | Use ordinary permissioned documents for evidence where appropriate. A schema alone cannot install a meeting view. Serve [reference clients](../examples/webrtc/applications.html) through a Daptin subsite or the documented isolated demo. |

No RTC signaling or peer connection implementation was found in Dadadash's `src`. A successful join action creates an admission. The browser must still attach signaling, negotiate, acknowledge answers and render media. Keep capture and playback in the actual client. Do not put tokens in workspace links, expose credentials in configuration diagnostics or treat a visible action as proof of permission.

### 9A — Fresh installation to first call

1. Audit the existing [stage setup](../scripts/testing/webrtc-stage.py), [configuration harness](../examples/webrtc/media_harness.py) and [node application status](WebRTC-Cluster-Forwarding.md). Reuse them for a documented preflight. Add status fields only for demonstrated diagnostic gaps. Separate local readiness from external reachability.
2. Provide repeatable, previewable provisioning examples for a host, viewer and unrelated account. Use normal account, group, table, row, relation and action grants. Show quota assignment and secret references. Reapplying the example must preserve unrelated grants and avoid duplicate records.
3. Test the request shapes seen in Dadadash against a fresh Daptin instance. Read world and action metadata, page through actions, make authorized relationship updates, POST configuration and invoke an action with an attributes envelope. Check both successful receipts and denial. Record any client display limitations separately. Keep the public API identical for all callers.
4. Read the desired settings back and verify matching applied and desired revisions, ready state and target member via administrator `/statistics`. Exercise a rejected configuration, restoration and a node-only change. Never infer application from a successful save.

**Exit test.** Starting with DNS and network access provisioned, configure HTTPS and native TURN using documented APIs. Two ordinary accounts complete a call through the hosted example, including a forced relay path. Verify distinct audio/video progress and receiver reports, deny the unrelated account before side effects, close and reconcile usage. Repeat without a global restart or a required frontend build.

### 9B — Reproducible application recipes

Deliver each recipe with required resources, grants, named actions, example inputs, expected receipts, terminal evidence, failure behavior and cleanup. Reuse [existing application examples](WebRTC-Applications.md#application-scenarios). Add a schema only when the application needs durable domain records.

| Increment | Acceptance scenario |
|---|---|
| Meeting and webinar | Sign in, invite an authorized teammate, publish, subscribe, share a screen, revoke access and reconnect with fresh admission. Separately test WHIP ingest and WHEP playback with an independent client. |
| Inspection and remote testing | Capture an authorized screen or RTP source, run a typed decision, persist evidence and require a separately authorized control action. Verify a denied command causes no effect even after a positive decision. |
| Media intelligence | Upload a document through the normal file path, trigger automatic transcription, follow the private job and verify readable results and denied access. Test caption sequencing and gaps separately. Use deterministic providers in CI and opt-in real gateway evaluations with approved fixtures and a cost limit. |
| Data and collaboration | Transfer a file, verify receipts and document access, exercise a bound command channel and a consented P2P exchange. Demonstrate a calendar invitation or collaborative note through existing application relationships without granting room access via the invitation. |

**Exit test.** An external caller can reproduce each advertised recipe from its documentation, verify the result as the intended account and prove denial and settlement. Keep the current recording duration and format limits explicit. Longer segmented recordings need separate consent, storage, crash recovery and quota design before advertising archival support.

### 9C — Harnesses and evidence

Start the first 9C fixture alongside 9A and add one test per 9B recipe. Extend the existing Python action harness, Go peers and browser checks. Reuse the shared executable E2E fixture. Keep orchestration in tests and application logic in Daptin actions and tasks. No new workflow language, agent runtime or privileged test route is required.

- Run external clients with independent accounts and stable request IDs. Assert typed receipts, committed job states, retries, cancellation, revocation, downstream effects and account-specific settlement.
- Collect redacted configuration revisions, build identifiers, selected transport, per-track feedback, decoded frames, assertion outcomes and cleanup in the existing evidence directory. Keep raw user media out by default.
- Include negative controls for missing audio reports with healthy video, unacknowledged answers, unauthorized evidence access and incomplete test evidence.

**Exit test.** Each scenario runs standalone and under the release runner. An absent required scenario, failed assertion, skipped mandatory test or leaked reservation fails the run. Verify failure by exercising the negative controls.

### 9D — Client and network compatibility

Repeat the desktop matrix, physical capture and impaired links on the release candidate. Test the bundled SFU client and a custom viewer sending `answer_applied` after each applied answer. Cover missing, delayed and stale acknowledgements, existing subscriptions during renegotiation, device switching, screen picker cancellation and mixed client/server upgrades. Document the coordinated rollout and rollback procedure.

Test native Safari, physical iOS and Android, backgrounding, network handoff, IPv6 and a restricted network with a reachable TURN/TLS endpoint on TCP 443. Combine real hardware with impairment. Record actual ICE selection, audio continuity, decoded video, failure and fresh admission after disruption.

**Exit test.** Retain evidence by device, build and network for each claimed profile. Mark untested combinations explicitly. A desktop engine run cannot qualify a mobile device.

### 9E — Capacity and distributed failures

Keep the five-minute 16-viewer native TURN gate unchanged. Extend measurement separately to 30 minutes at 16 viewers, then 32 and 64 where headroom allows. Add four publishers with twelve viewers, concurrent rooms, churn and an 8–24 hour endurance run with fresh admissions at session boundaries. Record media format, active subscriptions, relay use and generator saturation. These are test targets, not supported limits.

Run a shared-database cluster on separate hosts under media load. Exercise delayed links, owner suspension and death, partial Olric loss, database interruption, endpoint replacement, drain and rolling upgrades. Preserve existing takeover deadlines, generation fencing and exactly-once settlement checks.

**Exit test.** Publish the largest passing workload per tested deployment, including admission latency, track health, CPU, RSS, bandwidth, relay pool usage and return to idle. Record the first limiting resource and recovery outcome. Do not extrapolate webinar capacity to conferencing.

### 9F — Operations and release decision

Audit existing administrator statistics against observed failures before adding metrics. Fill only actionable gaps for relay exhaustion, missing feedback, owner changes and pending settlement. Exercise certificate renewal, TURN secret rotation, client/server rollback and evidence retention. Document symptoms, checks and recovery steps without exposing credentials or private media.

**Exit test.** Extend [the release runner](../scripts/testing/test-webrtc-qualification.sh) and [evidence checker](../scripts/testing/check-webrtc-release.py) to bind required scenarios to the candidate build, deployment and supported profiles. Reject missing, failed or skipped required evidence. Preserve phase 8 assertions and timeouts. Publish supported limits, excluded profiles and remaining risks.

**Delivery order.** Land the 9A first-call test with the smallest 9C fixture. Deliver 9B recipes one at a time with their 9C assertions. Run 9D and 9E against the resulting candidate, then use 9F to decide which deployment profiles can ship. No Dadadash release is a prerequisite.
