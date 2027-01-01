# Native WebRTC

Daptin provides resource-backed rooms, sessions, publications and selective subscriptions through a native Pion SFU with one owning runtime per room. It forwards Opus audio and VP8 video, supports late publication/subscription and renegotiation, and supports permissioned application DataChannels and verified file transfer alongside diagnostic echo. Snapshots, vision observations, typed decisions, transcription and live captions use shared named actions and the LLM gateway. See [Media Workflows](Media-Workflows.md) for processing and harness contracts; recording/broadcast contracts are in [Recording and Broadcast](WebRTC-Recording-Broadcast.md), and ownership routing, simulcast and bandwidth controls are in [Cluster Ownership and Adaptive Forwarding](WebRTC-Cluster-Forwarding.md).

## Enable the protocol

For repeatable release checks and the tested failure boundaries, see
[WebRTC production qualification](WebRTC-Qualification.md).

As an administrator, configure the existing backend settings API:

```bash
curl -X POST "$DAPTIN_URL/_config/backend/rtc.config" \
  -H "Authorization: Bearer $TOKEN" \
  --data-binary '{"udp_address":"0.0.0.0:7882","session_seconds":300,"setup_seconds":30,"max_sessions":64,"max_bytes":67108864}'
curl -X POST "$DAPTIN_URL/_config/backend/rtc.enabled" \
  -H "Authorization: Bearer $TOKEN" --data-binary 'true'
```

RTC defaults to disabled. HTTP/WebSocket signaling uses Daptin's existing HTTP(S) listener; ICE uses the configured UDP address. Expose that UDP port separately from the reverse proxy. `advertised_ips` optionally supplies routable 1:1 NAT addresses. The address may use port zero in isolated tests. Settings apply automatically; listener and policy changes drain and replace only the affected node's RTC component. See [configuration lifecycle and per-node overrides](WebRTC-Cluster-Forwarding.md#configure-the-nodes) for reconnect, validation and bind-failure behavior.

`rtc.config` rejects unknown properties and invalid limits. Session lifetime is bounded to at most 3,600 seconds; setup must fit within it. `max_bytes` bounds the sum of accepted ingress and SFU egress RTP payload/DataChannel bytes plus native relayed datagram payload. It excludes transport headers and does not represent an external TURN provider invoice. A maximum of 1,024 live sessions can be configured per runtime; benchmark capacity before increasing the default of 64.

### STUN and TURN

Daptin can itself provide session-bound TURN over UDP, TCP and TLS. Follow the
[native TURN deployment and application guide](WebRTC-Applications.md) for the
credential, per-node addresses, allowed peers, relay ports, certificates and
`rtc_relay_bytes` quota. The entries below configure an optional external service.


Add backend-controlled ICE entries to `rtc.config`:

```json
{
  "ice_servers": [
    {"urls":["stun:stun.example.com:3478"]},
    {"urls":["turn:turn.example.com:3478?transport=udp"],"credential_id":"CREDENTIAL_REFERENCE"}
  ]
}
```

The referenced permissioned `credential` stores `{"turn_secret":"YOUR_TURN_REST_SHARED_SECRET"}` using the existing encrypted credential workflow. Use a TURN service supporting conventional TURN REST credentials. Only after session authorization does Daptin issue expiring username/password credentials; the shared secret stays on the backend. Their expiry is the session deadline plus one minute. For an external service, TURN deployment and its network reachability remain operator responsibilities; enabling RTC does not install a system service.

Configured direct peers and native RTP camera/microphone sources use the same admission and resource authorities. See [Direct Peers and RTP Sources](WebRTC-Peers-Sources.md) for topology selection, consent, signaling-only metering and application harnesses.

## Resources, permissions, and actions

`rtc_room` has `name` and `enable`. It uses normal ownership and usergroup relationships. Room creation/update and sharing use JSON:API resource operations. A room must be enabled before admission.

`rtc_session` describes one admitted connection attempt. It exposes its state, deadlines, usage checkpoints, and terminal reason through normal resource reads. Session execution fields and relations are backend-owned: direct create/update/delete is denied even to administrators. Use named actions to join and close. Internal reservation/authentication fields are omitted from public results and lifecycle events.

| Action | Inputs | Behavior |
|---|---|---|
| `rtc_room.join` | `rtc_room_id`, `request_id` | Authorizes the room, reserves bounded generic usage, creates or returns a session |
| `rtc_session.close` | `rtc_session_id` | Requests idempotent session closure |
| `rtc_room.close` | `rtc_room_id` | Disables the room and closes its active sessions through revalidation |

Normal subject, table, and action `CanExecute` checks apply. RTC independently uses persisted account memberships and the room's table/row `CanExecute`; transient privileges from an enclosing action do not grant room access. Creating an admitted session also requires `rtc_session` table `CanCreate`; this is separate from room execution and wrapper-action permission. Room shutdown also requires table/row `CanUpdate`. Grant the required table and action permissions separately from the room's owner/group rights. Attaching a signaling channel additionally requires the same account admitted by `join`; possessing its reference or being able to read its metadata is insufficient.

```bash
curl -X POST "$DAPTIN_URL/api/rtc_room" \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/vnd.api+json' \
  -d '{"data":{"type":"rtc_room","attributes":{"name":"Support","enable":true}}}'
curl -X POST "$DAPTIN_URL/action/rtc_room/join" \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"attributes":{"rtc_room_id":"ROOM_REFERENCE","request_id":"client-attempt-1"}}'
```

The action response type is `rtc.session`. Its attributes include `reference_id`, `state`, `signal`, `deadline_at`, `setup_until`, and `max_bytes`, and `topology`. A repeated request ID for the same room/account returns the same session, including its terminal state. Use a new ID for a new connection attempt. Admission is committed before negotiation and never keeps the action transaction open for a call. GraphQL-generated action mutations, persisted tasks, and trusted wrapper actions invoke the same performers.

## Publications, subscriptions and moderation

`rtc_stream` is a publication of one track belonging to a session and room. Its
`track_id`, `kind`, owner and session/room bindings are set through publication
admission, not caller-supplied identity. It uses ordinary `permission` and
`usergroup` relationships for sharing. Those grants can be edited through the
normal resource API; state and identity changes use named actions. Closing a
session also withdraws its publications and subscriptions.

`rtc_sub` is an owner-scoped subscription of an admitted viewing session to one
stream. Its execution fields are backend controlled. Repeated publication of the
same session/track and subscription to the same session/stream are idempotent;
changing a track's kind requires a new track ID.

| Action | Additional inputs | Behavior |
|---|---|---|
| `rtc_session.publish` | `track_id`, `kind` (`audio` or `video`) | Creates a publication for the current account's session |
| `rtc_session.subscribe` | `stream_id` | Creates or resumes a subscription in the same room |
| `rtc_sub.unsubscribe` | None | Withdraws that viewing subscription |
| `rtc_stream.mute` / `unmute` | None | Pauses/resumes an authorized publication |
| `rtc_stream.unpublish` | None | Withdraws a publication |
| `rtc_room.unpublish` | `stream_id` | Room moderator withdraws a publication in that room |
| `rtc_room.kick` | `session_id` | Room moderator closes a session in that room |

Normal table/action/subject checks apply to every action. Publication admission
also requires stream-table Create/Execute and Refer to the owned session and room. The
publisher must retain stream Execute independently of viewers' Read grants. Subscription
admission requires subscription-table Create, session Refer, stream-table Peek,
stream Read/Refer, and access to both accounts' live room. Readable room metadata
never grants stream access. Grant Peek/Read as well when users should discover
streams through `/api/rtc_stream`; filter `rtc_room_id` with the ordinary query
API. Stream mutation requires the operation's Execute/Update checks. Room
moderation requires the room's table/row Update and Execute, and rejects targets
from another room. Persisted memberships are reloaded for forwarding decisions.

For team sharing, use normal relationship grants rather than guest access. For
example, add the permitted usergroup to a room with GroupPeek/GroupRead/
GroupExecute/GroupRefer, and to a publication with GroupPeek/GroupRead/GroupRefer.
Capturing or transcribing someone else's stream additionally requires its
Execute grant and independent model entitlement. See [Permissions](Permissions.md).

```bash
python3 examples/webrtc/media_harness.py rtc rtc_session publish "$SESSION_ID" \
  --attributes '{"track_id":"camera-track-id","kind":"video"}'
python3 examples/webrtc/media_harness.py rtc rtc_session subscribe "$VIEWER_SESSION_ID" \
  --attributes '{"stream_id":"STREAM_REFERENCE"}'
```

The action response types are `rtc.stream` and `rtc.subscription`, respectively.
They return public reference IDs; the WebSocket channel remains bound to its
original session. REST, GraphQL mutations, ordered outcomes, persisted schedules
and harnesses invoke these same performers.

Forwarding uses a separate bounded 96-packet queue per subscription. A slow
viewer is disconnected without blocking a publisher or another viewer. Pion
owns SSRC/payload-type rewriting and its bounded NACK retransmission cache;
source transport extensions are not copied across connections. PLI/FIR feedback
requests a keyframe from the corresponding publisher track, rate limited to
once a second per track. Authorization leases expire three seconds from the start of the last
successful validation; queued packets retain the publisher lease deadline.
SQL/cache failures cannot extend a lease. Resource revocation or mute therefore
stops forwarding without a separate SFU ACL.

## Signaling

Connect to `GET /rtc/sessions/SESSION_REFERENCE/signal` using Daptin's existing bearer header, token cookie, or browser-compatible `?token=...` authentication. Avoid recording token-bearing URLs. An upgraded connection refreshes authentication and resource access; expiry, revocation, disabled rooms, limits, and shutdown terminate it.

Browser requests must use the API origin or an exact entry in `rtc.config.origins`. Configure the browser-visible origin explicitly when using a reverse proxy or hosting the demo on a different origin. Non-browser harnesses can omit `Origin`, but still require authentication and session authorization. No additional identity provider or agent runtime is required.

The first server message is `{"version":1,"type":"ready","session":"...","ice_servers":[...]}`. The client owns offers. Use incrementing revisions starting at one:

```json
{"version":1,"id":"offer-1","type":"offer","revision":1,"sdp":"..."}
```

The server responds with `answer`, trickled `ice`, `end_of_candidates`, `state`, and `negotiate` messages. Client ICE messages contain `candidate` in standard `RTCIceCandidateInit` form and the current offer revision. Candidates before the first offer are buffered within explicit limits.

**SFU viewers must acknowledge each answer after applying it.** Send the acknowledgement on the same authenticated WebSocket before issuing the next offer. For example, the handler for an `answer` message runs these steps.

```js
await pc.setRemoteDescription({type: 'answer', sdp: message.sdp})
ws.send(JSON.stringify({version: 1, type: 'answer_applied', revision: message.revision}))
```

New subscriptions wait for this acknowledgement so their first RTP packets arrive after the receiver knows the new sources. Existing tracks continue during renegotiation while their grants remain valid. Update custom SFU viewers when deploying this server. A viewer that omits the acknowledgement can connect but will receive no new tracks. The [browser example](../examples/webrtc/index.html) handles this automatically. Direct P2P and HTTP WHIP/WHEP keep their own signaling flows.

A `negotiate` message asks the client to issue the next offer after its current negotiation completes. The next revision also supports ICE restart on the same channel. The server serializes offers and closes signaling on stale revisions, repeated acknowledgements or unsupported messages.

One connection supports up to eight active publications and eight selective subscriptions, with at most 25 SDP media sections including the application section. Reserve receiving transceivers in the client offer for the desired audio/video subscriptions; the browser example reserves eight of each kind. Publication IDs must match the sending track IDs. Track identities and publication owners are immutable. Unpublishing and creating a new track uses the same action and offer path; a connection can retain at most 24 remote track bindings over its lifetime, then needs a fresh session. These are protective bounds, not a capacity estimate.

Create at most one DataChannel, named `echo`; it echoes text or binary messages up to 64 KiB. Audio and video enter forwarding only after an explicit publication action. Receiving media also requires an explicit subscription, including when previewing your own media.

A session permits one signaling attachment. Reconnection after channel loss or runtime restart requires a fresh `join` request ID. Sessions remain pinned to their room owner and generation; authenticated entry-node routing and failure/rejoin behavior follow [Cluster Ownership and Adaptive Forwarding](WebRTC-Cluster-Forwarding.md). Durable pending/closing requests are reconciled even if commit notifications are lost. Streaming runs under the runtime context, and drain closes peers before shared SQL/Olric dependencies.

## Recording and broadcast

Use `rtc_session.record` and `media_job.stop`/`cancel` for opt-in VP8/Opus clips.
WHIP ingest and the pinned WHEP playback profile use the same join, publication,
subscription, permissions and metering paths. See [Recording and Broadcast](WebRTC-Recording-Broadcast.md)
for artifact storage, retention, protocol contracts, limits and harnesses.

## Application DataChannels and files

Use permissioned `rtc_chan` bindings for ephemeral room messages, backend-selected
named actions, and verified file transfer. Bind with `rtc_session.bind`; admit
files with `rtc_session.send_file`. See [Application DataChannels](WebRTC-DataChannels.md)
for resource configuration, permissions, wire format, quotas, browser and Go harness.

## Usage and lifecycle

The generic [metering service](API-Metering.md) reserves `rtc_seconds` and `rtc_bytes` before admission, plus `rtc_relay_bytes` when native TURN is enabled. Plans can enforce either metric using ordinary `api_plan`/`api_member` configuration. Room execute permission and quota remain independent. Usage belongs to the active account selected by the action, including an explicit earlier `SWITCH_USER` outcome.

Connected duration is measured in seconds and rounded up at completion. Accepted incoming payload bytes count once at the publisher. Each viewer's accepted outgoing payload bytes count against that viewer's own session, including self-subscriptions. RTP retransmissions pass through the same lease and budget check and count against the receiving session. RTCP and transport encryption overhead are outside this payload meter. Setup-only failures cancel their reservation. Progress is checkpointed for recovery, unused reservations are released on settlement, and abandoned sessions eventually expire. Crash recovery uses observed checkpoints rather than inventing usage for an unknown tail. Current resource cache invalidation semantics apply to permission changes; account memberships/authentication are refreshed from their existing authorities. A short local authorization deadline prevents forwarding indefinitely when refresh fails or stalls.

## Browser demo and harness checks

Use [the browser demo](../examples/webrtc/index.html) from a secure origin or localhost. Host it through the existing Sites/static workflow, or a temporary local HTTP server. If hosted at `http://localhost:8080`, include that exact origin in `rtc.config.origins` and configure the API's normal cross-origin access. Enter the API URL, an authorized Daptin JWT, and a room reference, or use Create enabled room when your account has create permission. Join as a viewer or publish camera/microphone or screen sharing. Use the same room in other accounts, refresh the permitted stream list, and subscribe selectively. The optional team-group field shares newly created rooms/publications through normal relationship grants. Publishers can add camera/screen tracks while connected, mute or unpublish individual tracks, and run captions on authorized audio. Tokens remain in the page's memory; the demo does not save them in browser storage.

Focused automated checks:

```bash
go test ./server/resource ./server/rtc -run '^TestRTC' -count=1
DAPTIN_REAL_E2E=1 go test ./cmd/daptin -run '^TestRTC.*RealE2E$' -count=1
```

The Pion tests exercise actual DataChannel/RTP transport. Executable E2E tests use the [shared Daptin harness](../scripts/testing/GO_TESTS.md) for action admission, signaling, revocation, GraphQL, and scheduled control. The SFU E2E test covers multiple real Pion peers, late publication/subscription, GraphQL, membership revocation, moderation, viewer-owned usage, live caption revisions, and the non-agent Python harness. It drops one real video datagram before decryption to verify NACK recovery. Slow-consumer isolation and expired queued-packet leases have focused unit tests. See [Media Workflows](Media-Workflows.md) for snapshot and transcription checks.

### Measurement scope

`BenchmarkSFUFanout` measures only dispatch of a 1,200-byte RTP payload into
subscriber queues, excluding SRTP, socket IO, decoding and inference. A local
Apple M1 Max run measured 568 ns/1,424 B allocated for one viewer; 3,774 ns/11,456 B
for eight; and 12,988 ns/45,824 B for 32. These are packet-dispatch measurements,
not supported conference sizes or network throughput claims. Run the full peer
workload on the intended deployment before choosing session/byte limits:

```bash
go test ./server/rtc -run '^$' -bench '^BenchmarkSFUFanout$' -benchmem -count=1
DAPTIN_REAL_E2E=1 go test ./cmd/daptin -run '^TestRTCStreamsSFUCaptionsAndHarnessRealE2E$' -count=1
```
