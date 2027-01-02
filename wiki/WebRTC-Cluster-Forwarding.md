# Cluster ownership and adaptive forwarding

Every participant in a room uses one media-owning runtime. SQL stores the
protected `rtc_owner` relation and generation; Olric coordinates its renewable
lock. HTTP entry nodes retain ordinary Daptin authentication, resource
permissions, action execution and metering. Shared SQL and PubSub do not carry
RTP or distribute a PeerConnection across processes.

## Configure the nodes

Use shared SQL and Daptin's existing private Olric cluster. Keep common RTC
policy in `/_config/backend/rtc.config`, for example:

```json
{
  "udp_address":"0.0.0.0:7882",
  "egress_bps":8000000,
  "max_sessions":64,
  "session_seconds":300,
  "setup_seconds":30
}
```

Configure **only this node's own endpoint**. As administrator, get `olric.member`
from `/statistics` on its direct HTTP URL. If the member is `10.0.0.2:5336`, POST
its settings to `/_config/backend/rtc.node.10.0.0.2:5336`:

```json
{
  "endpoint":"https://rtc-a.internal.example",
  "turn":{"public_ip":"203.0.113.10","hostname":"turn-a.example.com"}
}
```

Each node reads its own `rtc.node.<member>` entry over the shared defaults in
`rtc.config` and `rtc.enabled`. All RTC fields can be overridden here, including
`enabled`, `udp_address`, limits, origins, ICE servers, sources and TURN settings.
Omitted fields inherit common values; lists and maps replace the inherited
collection. Partial `turn` objects inherit unspecified fields; `"turn":null`
disables native TURN on that node. The key uses the literal member/cache address,
not the gossip port. The harness selects it automatically. No peer list is needed.

Each node polls its effective configuration once per second, even while RTC is
disabled. Saving settings does not write the shared restart marker. Changes to
shared defaults apply independently on nodes whose effective configuration changes.
A local override shields that field from shared-default changes.

Endpoint and native TURN public IP/hostname/certificate edits apply to the same
RTC generation. Existing calls, relay sockets and TLS connections remain open;
new allocations and TLS handshakes use the new values. Provision the certificate
through the existing certificate actions before changing a TURN hostname.

Other edits use a node-local RTC drain and rebind: admissions stop, local peers
close, pending and connected usage settles through the existing metering service,
room leases release and listeners rebuild. Only this node's RTC component is
replaced. HTTP, other protocols and independent calls owned by other nodes keep
running. Participants in rooms owned by the changed node must reconnect with a
fresh `join` request ID, even when they entered through another node.

Validation and credential/certificate resolution precede draining. Invalid
updates retain the working generation and log an error. If a valid update cannot
bind its listeners, Daptin restores the last working settings after the local
drain. Calls already closed must reconnect. The same failed desired settings do
not repeatedly drain a restored generation; change the saved settings to retry.
If restoration also fails, RTC stays unready and retries on the bounded lifecycle
loop. Check `/ready` on each direct node after changes and verify fresh admissions.
Config readback reports saved desired values. Administrator `/statistics` exposes
`rtc` application status: `desired_revision`, `applied_revision`, the exact
`runtime_id`, applied `enabled`, `ready`, `state`, `checked_at`, `applied_at` and
an optional safe `last_error` code. Revisions identify saved settings and contain
no credential or certificate contents. Status reads the current saved revision,
so an older successful poll cannot acknowledge a newly saved change.

`pending` means the watcher has not processed the current saved revision;
`applying` means a local drain/rebind is underway. Success requires `state` to be
`applied`, both revisions to match and `ready` to be true. `rejected` reports an
invalid configuration or unavailable configured credential/certificate. `failed`
reports local application failure, including a restored prior configuration.
A restored listener may be ready while the desired configuration remains failed.
`unavailable` means configuration state cannot currently be read; `stopping`
means the component is shutting down. Inspect the server log for detailed errors;
status uses safe codes such as `invalid_configuration`, `drain_failed`,
`rebind_failed`, `restore_failed` and `configuration_unavailable`.
Status is node-local operational state, not a durable configuration resource.

Removing an endpoint withdraws its advertisement without stopping existing calls.
Deleting a node entry restores valid common defaults. Keep one complete node entry
when changing multiple fields together. For coordinated shared changes, save node
overrides first when you need to control the order of local drains. Common-setting
changes do not provide a cluster-wide atomic cutover.

The runtime publishes its endpoint, Olric member, exact runtime incarnation and
expiry into the existing cluster's `rtc-nodes` DMap. It refreshes this expiring
advertisement through the existing RTC lifecycle. Ads expire after ten seconds
without renewal; drain withdraws the runtime's own entry by writing a short-lived
expired record. This prevents cache read repair from reviving a deleted route. A failed publication
makes an advertising runtime unready, and the existing refresh loop retries.
A stopped runtime cannot republish after withdrawal.

Routing resolves the SQL owner's exact incarnation from its advertisement,
checks expiry, member identity and current Olric membership, and uses the
advertised HTTP origin. Missing, expired, malformed or mismatched ads fail closed
before proxying. Discovery is bounded to one second and runs outside the read
transaction. No request field supplies endpoint configuration or advertisement
data. The registry is live coordination, never durable ownership authority.

Use a direct HTTP(S) origin reaching this node, with no credentials, path, query
or fragment. Keep Olric private and use protected links/TLS for bearer tokens;
cluster members are trusted backend infrastructure. Never use a load-balanced
origin as a node's direct endpoint. Existing proxy-loop protection still applies.
Browser origins remain in `rtc.config.origins`; HTTP endpoint discovery does
not grant browser, resource, action, model or provider access.

A standalone server may omit its node entry; it does not advertise a remote
route. Configure the own endpoint before admitting cluster participants. If its
Olric address changes, save the new local entry; peers discover the new runtime
automatically. Static shared `advertised_ips` applies to every node; use STUN/TURN
for distinct NAT addresses. Use shared cloud storage for recording/file artifacts.
No WebRTC environment settings or manually maintained peer lists are required.

## Admission, routing and recovery

The first successful `rtc_room.join` admission claims its room under the normal
transaction. A locked room row serializes generation changes and per-room
session capacity. Subsequent admissions on any HTTP node retain that owner.
The protected `rtc_owner` resource records `node_id`, `node_key`, `generation`
and `lease_until`; sessions retain the owner relation and generation. These
fields cannot be modified through resource writes, including by administrators.
Resource reads retain ordinary owner/group permissions.

Signaling, WHIP and WHEP requests entering another node proxy to the configured
owner. Both entry and owner use the existing account and operation-specific
permission checks. The original bearer credential continues across signaling;
no caller identity/group header or user-selected route grants authority.
Metadata actions still execute through the normal named action path on any
entry node. Applications keep using the same relative signaling and broadcast
URLs. A session permits one signaling attachment.

Permission-cache reads, fills and invalidations use a 100 ms deadline. The
runtime accesses the existing cache through its managed Olric cluster client,
so the deadline also applies when the local member owns the partition and a
replica is unavailable. Cache read failures resolve permissions from the active
SQL transaction, using the same `PermissionInstance` checks as other protocols.
During live session refresh the room, session, publication, subscription and
channel checks load grants directly from their active transactions. This
avoids a separate remote cache wait for each grant during a single refresh.
Missing permission data still denies access. This requires no application
configuration and does not change room leases, generation fencing or quotas.

Snapshot, observation/decision, transcription, recording and caption jobs can
also enter through any node. After normal job/source authorization, execution
on a non-owner invokes the existing `media_job.process` action on the owner,
before taking the shared job lock. The selected persisted account authenticates
with a short-lived token from Daptin's normal JWT issuer. That token is never
returned or stored. Source, model/provider and credential authorization remain
independent, and the LLM gateway retains its normal metering. See
[Media Workflows](Media-Workflows.md) for those contracts.

On PostgreSQL a renewal encountering a room row locked by admission leaves
the existing expiry intact. The next scheduled refresh can renew only while
the previous generation remains valid. PostgreSQL also enforces a transaction-local
idle limit of at most one second during renewal, so a suspended process cannot
hold the room row indefinitely while contacting Olric. A stricter database
setting still applies. Admission and explicit drain retain blocking row locks.

The Olric lock lasts ten seconds. Renewals maintain SQL and monotonic media deadlines up to seven seconds,
with at least a three-second safety margin. SQL deadlines are rounded to whole
seconds and local deadlines use their actual remaining interval, preserving
fencing on databases with second-precision timestamp columns. RTC uses its local
Olric member's current routing and membership. The first claim locks the room
reference. Each takeover appends the previous committed SQL generation to
that reference. Contenders for the same transition share a key, while an old
token migrating from a rejoining node cannot overwrite its successor.

If a renewal reply stalls during
a partition move, the owner reserves half of the existing one-second refresh
budget for one more attempt with the same token. Both attempts share the
locked SQL generation and the original deadline. An unconfirmed renewal
cannot extend media authority. A missing operational lock during
rebalancing can be replaced only while the local deadline is live and the same
unexpired SQL generation is locked and verified. The replacement becomes live
only after the resource update commits. Other coordination failures, deadline
expiry or loss of the SQL generation stop local work; cached/retransmitted RTP
and DataChannel work also check the live room deadline. Renewal uses bounded
workers and timeouts. Rooms with no active sessions retire after the setup
grace period, releasing ownership capacity. The runtime drains peers before
expiring its room leases and releasing locks.

On a crash, paused process or lost lease, old sessions are fenced and settled
through the ordinary session/metering terminalization path. Reconciliation also
covers expired owners whose rooms nobody rejoins. A bounded worker pool settles
independent sessions concurrently. If a settlement fails, the surviving node
logs the session reference. The next sweep can retry any session still open.
Concurrent teardown and sweeping lock the session row and cannot produce a
second usage record. A stale runtime cannot extend billed time beyond its
persisted checkpoint. A resumed process cannot restore an old generation's
media. Rejoining Olric membership can invalidate a lock. Clients must reconnect
if the bounded recovery above fails.

Clients reconnect with a fresh `join` request ID after closure or a generation
error. During lease expiry or routing failure, expect bounded unavailability
and retry with backoff. Reusing an old request ID returns its original session,
including terminal state. There is no transparent PeerConnection migration or
inter-node media cascade. A restarting node cannot attach an earlier
incarnation's session merely because it has the same stable node key.

## Publish VP8 simulcast

An ordinary `rtc_session.publish` action can declare up to three independent
VP8 encodings in ascending bitrate order. They share one publication's owner,
room and permissions:

```json
{
  "attributes": {
    "rtc_session_id": "SESSION_REFERENCE",
    "track_id": "CAMERA_TRACK_ID",
    "kind": "video",
    "encodings": "[{\"rid\":\"l\",\"max_bitrate\":150000},{\"rid\":\"h\",\"max_bitrate\":1500000}]"
  }
}
```

RIDs are unique ASCII letters/digits/underscore/hyphen, at most 16 characters.
Declared bitrates range from 32,000 to 8,000,000 bits/second. Declarations are
immutable; a changed encoding layout needs a new track/publication. They do not
create additional principals or resource ACLs. Undeclared incoming RIDs do not
enter forwarding or capture. A publication without encodings remains a single
Opus/VP8 source. This implementation does not add temporal SVC selection,
transcoding, AV1/H264 or spatial mixing.

The sender must negotiate the same RIDs and VP8 codec. The browser example uses
`addTransceiver` with `sendEncodings` and a lower-resolution encoding. Go/Pion
publishers must supply the negotiated MID/RID RTP extension headers; assigning
`WithRTPStreamID` alone does not add those packet headers. Snapshots, recording
and other capture taps use the lowest declared encoding, retaining one coherent
RTP source for decoding.

## Subscription quality and bandwidth

Use `rtc_sub.quality` through REST actions, GraphQL actions, tasks or a trusted
wrapper action:

```json
{
  "attributes": {
    "rtc_sub_id": "SUBSCRIPTION_REFERENCE",
    "max_bitrate": 150000,
    "max_rid": "l"
  }
}
```

`max_bitrate` is required, between 32,000 and 8,000,000 bits/second. New
subscriptions default to 2,000,000. Optional `max_rid` is a declared layer
ceiling; an empty value clears it. The action checks subscription table/row
`CanExecute`, the admitted session account, room access and current source
access. Permission to start a wrapper action grants no extra subscription or
source entitlement. Quality changes affect the existing subscription without
another SDP offer.

`egress_bps` is a backend per-connection operational ceiling, default 8 Mbps,
configurable from 64 kbps to 100 Mbps. The forwarder combines it with recent
connection-wide feedback, reserves up to 64 kbps for each audio subscription,
and shares the remaining budget across video subscriptions. A receiver
estimated maximum bitrate (REMB) naming a single SSRC further limits only
the corresponding sender for up to ten seconds. For example, a 400 kbps
video-only report leaves up to 400 kbps for that video if the connection
and subscription permit it. A shared 400 kbps report with a 64 kbps audio
reservation leaves 336 kbps for video. Each video uses the
highest declared encoding fitting that share and its own ceilings. If none
fits, it pauses. Layer changes wait for a base-partition VP8 keyframe and
request PLI, preserving the output RTP sequence/timestamp space. Receiver
reports reduce the estimate under loss and allow gradual recovery. Reports must
advance the extended sequence number; duplicate or reordered reports do not
compound an earlier loss estimate. A bounded 1,024-packet history discounts only
known first-attempt rate rejections from reported gaps. Missing or overwritten
decisions remain in the loss signal; intervals beyond the retained window use
the original receiver fraction.

Pion caches packets before the egress guard. A NACK cannot send a cached original
that was never admitted by that guard. Retries of previously sent packets retain
the same current publisher/subscription leases, operational rate limits and
metered byte checks. This prevents local packet shedding from creating a
self-reinforcing congestion estimate without raising any configured ceiling.

For single-layer video, a temporary drop in the receiver estimate can
interrupt a frame. The sender refills its budget at the lower rate while
retaining credit within the original 200 ms subscription and fair-share
burst. Retained credit is also capped at one second of the receiver estimate,
subject to the existing 4,800-byte minimum burst. This helps bridge short
dips. Use simulcast when the path cannot sustain a single encoding.

A positive, finite REMB for a single SSRC on a single-layer video keeps
feedback current even below 32 kbps. Daptin applies the existing 32 kbps
floor to that estimate before enforcing the connection and subscription
limits. This prevents a congested receiver that continues to report a low
rate from appearing silent and triggering a return to full camera bitrate.
Image detail or frame rate may decrease while the receiver reports pressure.
A higher estimate can raise the rate again. Without valid reports, the
estimate still expires after ten seconds.

For a publisher sending one single-layer video, the SFU also sends RTCP
bandwidth feedback to the encoder. It uses the highest fresh video estimate
among live viewers, so a slower viewer cannot dictate the rate for a faster
one. A viewer without current feedback, a second active video publication
or a server media tap releases the requested reduction. The publisher may
ignore feedback. Packet admission, subscription and connection limits, grants
and metering still apply independently. Use multiple layers when viewers
need different sustained rates.

When the next packet needs more credit, the forwarder can wait up to
50 ms for that packet in its existing bounded queue. It stops pacing once
the queue reaches half capacity. The same lease, permission and rate checks
still apply when the packet is sent.

Bounded token buckets apply to original sends and NACK retransmissions before
SRTP and before accepted egress payload bytes enter the generic RTC meter.
These bandwidth safeguards do not replace database-backed customer quotas.
`rtc_seconds`/`rtc_bytes`, active-account ownership and admit/complete/cancel
remain unchanged. `max_sessions` bounds attached peers per runtime, admitted
sessions per room and locally owned rooms. Per-session publication/subscription,
queue and byte limits also remain in force. These protective ceilings are not
a qualified conference capacity claim.

P2P room leases fence signaling; endpoint-to-endpoint payloads retain the distinct
[direct-peer revocation and metering boundary](WebRTC-Peers-Sources.md).

## Harnesses and verification

The [conference example](../examples/webrtc/index.html) publishes two layers and
offers a subscription bandwidth selector. The deterministic Python harness
uses the same quality action, without requiring an agent:

```bash
export DAPTIN_URL=https://entry.example.com DAPTIN_TOKEN=YOUR_TOKEN
python3 examples/webrtc/media_harness.py rtc rtc_sub quality SUBSCRIPTION_REFERENCE \
  --attributes '{"max_bitrate":150000,"max_rid":"l"}'
python3 examples/webrtc/media_harness.py run rtc_session snapshot SESSION_REFERENCE capture-1
```

The same harness manages RTC settings through the administrator Config API:

```bash
# Run against each direct node URL to discover its local member address.
python3 examples/webrtc/media_harness.py config
# Save/apply only this node's endpoint; peers discover its advertisement.
python3 examples/webrtc/media_harness.py config --endpoint https://rtc-a.internal.example
# Shared policy and this node's complete settings can also come from JSON files.
python3 examples/webrtc/media_harness.py config --node-file node.json
# Shared defaults also apply automatically on affected nodes.
python3 examples/webrtc/media_harness.py config --file rtc.json
```

`config` prints Olric membership, shared policy and this member's node settings.
`--file` replaces shared `rtc.config`; `--node-file` replaces only this member's
`rtc.node.<member>` entry. `--endpoint` updates that entry's HTTP origin.
Enable `rtc.enabled` through the Config API, or set `"enabled":true` in the
node file. Configuration writes wait for a matching applied, ready status on the selected
node (default 30 seconds; override with `--timeout`). Rejection or rollback makes
the command fail. Read-only `config` returns saved values and `status` for diagnosis.
The harness also rejects a response from a different Olric member; use each
node's direct URL. For shared changes, check every affected node separately and
perform fresh admissions. Ordinary users
cannot read or write these settings or inspect administrator statistics.
The `DAPTIN_URL` and `DAPTIN_TOKEN` variables configure this local client only;
they are not server policy. Browser/load-test variables likewise control the
test runner, rather than the deployed runtime.

The existing [DataChannel/file harness](WebRTC-DataChannels.md) and
[broadcast/recording harness](WebRTC-Recording-Broadcast.md) can also enter
through another node. Their action, permission and byte-meter contracts remain
the same.

The opt-in E2Es use the shared executable harness, disposable PostgreSQL and
three Olric nodes. They cover affinity, proxied signaling and WHIP/WHEP,
remote media processing/harness execution, stale-generation denial, owner pause,
hard crash, rejoin, rolling drain, terminalization and billing ownership.
Admission while the owner/cache member is paused has a three-second client
bound and must retain the unexpired SQL generation. After takeover, both that
pending session and the connected publisher must close and settle exactly one
usage record on the admitted account. After a hard crash, the harness checks
that the pending session, publisher and both tracks close before another join.
It also checks that the publisher has one terminal usage record on the original
account.
Adaptive tests use real SRTP, independent viewer ceilings and RTCP REMB.

```bash
go build -o /tmp/daptin-rtc-test ./cmd/daptin
DAPTIN_REAL_E2E=1 DAPTIN_E2E_BINARY=/tmp/daptin-rtc-test \
DAPTIN_E2E_MAIL_POSTGRES_BIN=/absolute/path/to/postgresql/bin \
DAPTIN_RTC_LOAD_VIEWERS=8 \
go test ./cmd/daptin -count=1 -timeout=5m -v \
  -run '^TestRTC(AdaptiveForwardingAndHarness|ClusterOwnershipFailoverAndHarness)RealE2E$'
```

`DAPTIN_RTC_LOAD_VIEWERS` accepts 2–16 subscribers, default two. On an Apple M1
Max, the eight-subscriber case forwarded synthetic 32/64-pixel VP8 keyframes at
10 fps and completed six additional subscriber setups in about one second.
This validates composition under that small workload, not production video
capacity. A paused-owner recovery run took about 11.1 seconds including its
intentional 11-second pause; graceful drain readmitted a session in about 1.1 seconds, including routing
convergence, without waiting for the lock TTL.

The dispatch-only `BenchmarkSFUFanout` with 1,200-byte payloads measured roughly
0.50 / 4.28 / 18.09 microseconds per packet for 1 / 8 / 32 viewers on that
machine, allocating 1,424 / 11,456 / 45,824 bytes respectively. It excludes
SRTP, sockets, decoding and provider processing. Run your own realistic
bitrate, loss, CPU/memory and recovery qualification before raising limits or
planning cascaded forwarding.
