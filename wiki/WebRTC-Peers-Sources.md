# Direct peers and RTP application sources

Direct peers and attached RTP sources reuse Daptin session admission, persisted
permissions, room ownership, actions, and generic metering. They have different
payload boundaries: direct peer traffic stays between endpoints; an RTP source
feeds the existing server forwarding and media-processing path.

## Select P2P rooms on the backend

Create an enabled `rtc_room` through JSON:API, then add its reference to backend
`rtc.config.p2p_rooms`. The local RTC lifecycle applies changes automatically; affected rooms must rejoin. See [configuration lifecycle](WebRTC-Cluster-Forwarding.md#configure-the-nodes):

```json
{
  "udp_address": "0.0.0.0:7882",
  "p2p_rooms": ["ROOM_REFERENCE"],
  "session_seconds": 300,
  "setup_seconds": 60
}
```

Room references must be unique UUIDs; at most 256 can be configured. Rooms
outside this list use the SFU. A `join` input cannot select the topology.
The admitted session stores `topology`, also included in its action receipt
and signaling `ready` message. A fresh request ID creates a fresh attempt;
replaying an earlier request ID returns its original session and topology.

P2P signaling follows the same SQL room generation, Olric lease and authenticated
owner routing as [cluster forwarding](WebRTC-Cluster-Forwarding.md). Signaling
through different entry nodes converges on the room owner. Runtime loss or
revocation ends server signaling and requires fresh admitted sessions.

## Share references and consent independently

Each endpoint first invokes `rtc_room.join` under its own account. The usual
room/action `CanExecute`, session table `CanCreate`, and later session execution
checks apply. Knowing another session reference grants no access to it.

Use the named `rtc_session.share` action to share your own P2P session's metadata
with a normal, persisted usergroup:

```json
{
  "attributes": {
    "rtc_session_id": "MY_SESSION",
    "group_id": "TEAM_GROUP",
    "enable": true
  }
}
```

The active account must own the admitted session, pass its table/row `CanUpdate`
checks, and pass table/row `CanRefer` for the selected group. The action grants
only group read/peek/reference rights using the ordinary relationship resource.
It does not grant session execution or impersonation. Setting `enable` to
`false` revokes that grant. Session state, account, source bindings and generation
remain protected from direct CRUD, including administrator CRUD.

Each endpoint then invokes the normal `rtc_session.connect` action:

```json
{
  "attributes": {
    "rtc_session_id": "MY_SESSION",
    "target_id": "INTENDED_PEER_SESSION"
  }
}
```

`rtc_peer` records the consent as a protected relationship between the two
session resources. One active target is supported per session. The caller must
have source session execution/reference rights, target session read/peek/reference
rights, and peer relationship table creation rights. The target account's own
current session/room grants are checked separately. Both sessions must be P2P
sessions in the same room generation. The reciprocal `connect` must exist
before either endpoint receives signaling. `rtc_session.disconnect` withdraws
your own consent; use a fresh session to select another peer.

Applications grant table/action permissions and resource group relationships
through Daptin's normal APIs. Grant the intended users permission to invoke
`join`, `share`, `connect`, `disconnect` and `close`; separately grant the
required room, session, peer-table and group-reference permissions. A wrapper
action or administrator identity does not bypass the admitted account check.
Trusted `SWITCH_USER` outcomes still use the selected account's persisted grants.

## Direct signaling and peer applications

Open the normal authenticated `/rtc/sessions/SESSION/signal` WebSocket. After
`ready`, wait for `peer_ready` containing the mutually authorized target.
The lexicographically smaller session reference is the offerer, preventing
initial glare. SDP/ICE messages use the existing envelope plus `target`:

```json
{"version":1,"type":"offer","target":"PEER_SESSION","revision":1,"sdp":"..."}
```

The answerer sends `answer` with the same revision. Subsequent offers increment
the revision after the preceding answer. Trickle `ice` and `end_of_candidates`
are supported within bounded candidate/revision limits. Relayed messages replace
`target` with the authenticated sender's session reference; recipients must check
that sender against their intended peer. SDP and candidates are not persisted.
Each delivery refreshes both accounts, resource grants, reciprocal consent and
the live generation lease. Queues and signaling rates remain bounded.

The [browser file example](../examples/webrtc/peer.html) and
[Go peer harness](../examples/webrtc/peer/main.go) gather ICE into SDP, exchange a
reliable ordered `file` DataChannel, limit files to 4 MiB and verify SHA-256 at
the receiving endpoint. Senders check the acknowledgement against the size and
digest of their outgoing file. The [collaboration recipe](WebRTC-Applications.md#exchange-directly-with-mutual-consent)
covers browser setup with dedicated groups. The receiver's local output path is explicit; a remote
filename cannot select it. Their file envelope is an application example,
not a server-enforced P2P payload protocol.

Prepare two sessions and reciprocal consent, then run the two harnesses with
the appropriate account's JWT in each environment:

```bash
DAPTIN_URL=https://entry.example DAPTIN_TOKEN=FIRST_TOKEN \
  go run ./examples/webrtc/peer -session FIRST_SESSION -peer SECOND_SESSION \
  -file ./evidence.bin
DAPTIN_URL=https://entry.example DAPTIN_TOKEN=SECOND_TOKEN \
  go run ./examples/webrtc/peer -session SECOND_SESSION -peer FIRST_SESSION \
  -out ./received-evidence.bin
```

### Metering and revocation boundary

P2P reserves/completes/cancels usage through `MeteringService` under the admitted
account. Its measures are `rtc_signaling_seconds` and `rtc_signal_bytes`.
Seconds measure the attached signaling lifetime. Bytes measure accepted relayed
SDP/ICE ingress and delivery, not peer media, files or encrypted wire overhead.
Configure database-backed plan/quota rules for those measures independently of
SFU `rtc_seconds`/`rtc_bytes` rules.

Closing or revoking a Daptin session stops further server signaling. The supplied
clients also close their PeerConnection. The server cannot force endpoints to
close an already established direct connection, measure their payload bytes,
inspect their file/control messages, record/transcribe their media, or enforce
resource policy on those opaque payloads. Existing TURN credentials can remain
usable until their issued expiry. Choose this topology only when that endpoint
trust model is appropriate.

Server publications/subscriptions, bound `rtc_chan` workflows, server-metered
file transfer and media jobs are rejected for P2P sessions. Use the existing
[server DataChannel/file actions](WebRTC-DataChannels.md) and
[media actions](Media-Workflows.md) when payload operations need server checks.

## Configure a concrete RTP camera or microphone source

The first native source adapter receives one VP8 video or Opus audio RTP stream
per run. Backend configuration fixes its bind address, allowed sender networks,
SSRC and payload type. Requests select a permissioned `rtc_src` resource;
they cannot provide listener addresses, remote URLs, commands or codecs.

```json
{
  "udp_address": "0.0.0.0:7882",
  "rtp_sources": {
    "camera": {
      "listen": "0.0.0.0:7885",
      "peers": ["10.20.0.0/24"],
      "kind": "video",
      "ssrc": 73,
      "payload_type": 96
    },
    "microphone": {
      "listen": "0.0.0.0:7886",
      "peers": ["10.20.0.0/24"],
      "kind": "audio",
      "ssrc": 74,
      "payload_type": 111
    }
  }
}
```

Use explicit IP addresses and fixed nonzero ports, not DNS names. Up to 16
bindings and eight CIDRs per binding are accepted. The UDP ingress is plain RTP;
CIDR/SSRC checks are not cryptographic sender authentication. Restrict it to a
trusted private network with appropriate ingress controls. Use authenticated
[WHIP ingest](WebRTC-Recording-Broadcast.md) for sources that need WebRTC
transport security. RTP decoding, transcoding, RTSP/SIP authentication and
arbitrary network bridges are not supplied by this adapter.

Create an enabled `rtc_src` with `name`, `source_key` and an ordinary
`rtc_room_id` relationship. The room must use the SFU. Its owner/groups control
source operation access. Source table/row execution and source reference rights
remain independent of room access, join/publish action rights, model permissions
and quotas.

```bash
curl "$DAPTIN_URL/api/rtc_src" -H "Authorization: Bearer $DAPTIN_TOKEN" \
  -H 'Content-Type: application/vnd.api+json' -d \
  '{"data":{"type":"rtc_src","attributes":{"name":"Inspection camera","source_key":"camera","rtc_room_id":"ROOM_REFERENCE","enable":true}}}'
python3 examples/webrtc/media_harness.py rtc rtc_src start SOURCE_REFERENCE \
  --attributes '{"request_id":"camera-run-1"}'
```

`rtc_src.start` invokes the existing join and publish actions in the active
transaction, and links the source to that session. It returns the source,
session and stream references. The owning runtime reconciles committed pending
source sessions, claims them through the normal lifecycle, then opens a bounded
listener. A later failed action outcome rolls back the desired session,
publication and quota reservation before a listener can start. Polling recovers
missed commit notifications. One active run per source resource is allowed.
Repeated request IDs reuse the admitted attempt; closed attempts require a new
request ID for another run.

Send paced RTP after admission. Initial UDP packets may precede listener startup;
provide frequent complete video keyframes. The session becomes connected when
eligible RTP arrives. A failed bind closes the admitted session with its terminal
reason. Without traffic, the normal setup deadline expires it.

The admitted source runs as a bounded background session. Expiry of the HTTP
token used to start it does not stop that session; current account authorization,
source and room grants, session limits and metering remain enforced during it.

All room participants and the source use the existing room owner. In a cluster,
start can enter through any HTTP node; the selected owner reconciles the desired
session. Configure binding reachability on every eligible owner and send the
camera's packets to that owner's address. Root configuration must be reloaded
on the runtimes as described in [cluster configuration](WebRTC-Cluster-Forwarding.md).

### Hardware capture and file playback examples

Run capture on the machine owning the device, with explicit device permission.
For a camera exposed through FFmpeg's macOS `avfoundation` input:

```bash
ffmpeg -f avfoundation -framerate 10 -i '0:none' -an \
  -c:v libvpx -deadline realtime -g 10 -f rtp -payload_type 96 -ssrc 73 \
  'rtp://OWNER_ADDRESS:7885?pkt_size=1200'
```

On Linux, choose the corresponding `v4l2` device input. For a file the application
is authorized to read, use `-re -i ./input.webm` in place of the device input.
For an audio-only file/device, select its audio track, encode `libopus` at
48 kHz and use the microphone binding's payload type/SSRC/port. Encoders and
device access are external dependencies; Daptin does not execute supplied
commands or install a device/background service.

The adapter forwards accepted RTP through the existing publication,
subscription, media tap, egress guard and meter. Packets outside the configured
CIDRs/SSRC/payload type are discarded. Packets over 1,500 bytes are discarded;
use a sender packet size such as 1,200 bytes. Upstream RTP retransmission/control
is not implemented; use a suitable keyframe interval and account for packet loss.
SFU retransmissions and adaptive subscriber forwarding retain their normal path.

`rtc_src.stop` closes the active account's source session through the existing
close action. Disabling the source, changing its room/key, revoking its producer's
grants or authentication version, reaching limits, losing the room lease, or
runtime drain stops the producer and listener. Another account can use existing
room moderation rights to kick a run; source execution alone does not grant
ownership of somebody else's session. `rtc_seconds` and `rtc_bytes` use the
normal source/session account and admit/complete/cancel lifecycle.

## A media-processing and voice harness without an agent

Source streams are ordinary `rtc_stream` resources. Share their normal grants
and subscribe using existing actions, or request bounded media processing:

```bash
python3 examples/webrtc/media_harness.py run rtc_stream snapshot VIDEO_STREAM capture-1
python3 examples/webrtc/media_harness.py run rtc_stream observe VIDEO_STREAM inspect-1
python3 examples/webrtc/media_harness.py run rtc_stream transcribe AUDIO_STREAM speech-1
python3 examples/webrtc/media_harness.py run rtc_stream captions AUDIO_STREAM captions-1 \
  --segments 2
```

Observation/typed decisions and speech processing keep the configured gateway's
model, provider, credential and metering checks. A source start grant does not
confer inference entitlement. Media admission and processing refresh the source
through the same RTC authority, so a revoked source cannot reach a provider.
Snapshots/observations use complete VP8 frames; microphone transcription/captions
use bounded Opus intervals. These workflows can be driven by humans, schedules,
ordered actions, exchanges, deterministic test/tool harnesses or agents.

The checked gateway contract exposes file-backed `audio_transcription` /
`audio_translation` and `audio_speech`. Its streaming request contract currently
supports chat/text/Responses operations, not those audio operations or a native
realtime session. This example therefore implements bounded microphone capture
and transcription. Provider-native duplex speech/video requires a separately
verified adapter; chat completion support alone does not provide that contract.
See [Media Workflows](Media-Workflows.md) for configuration and output semantics.

## Verification

The shared opt-in E2E harness exercises distinct accounts, private-target denial,
unilateral-consent denial, real peer file/hash exchange, grant revocation,
signaling-only usage, configured source forwarding, snapshots, gateway
transcription, action-denied/rolled-back source startup and listener cleanup.
A private PostgreSQL/Olric test crosses HTTP nodes for both peer harnesses and
source-to-snapshot processing. Fixtures use normal resource/action APIs.

```bash
go build -o /tmp/daptin-rtc-test ./cmd/daptin
DAPTIN_REAL_E2E=1 DAPTIN_E2E_BINARY=/tmp/daptin-rtc-test \
DAPTIN_E2E_MAIL_POSTGRES_BIN=/absolute/path/to/postgresql/bin \
go test ./cmd/daptin -count=1 -timeout=6m -v \
  -run '^Test(RTCDirectConsentFileHarnessAndMetering|RTPCameraSourceSnapshotTranscriptionAndHarness|RTCPhase7OwnerRoutingAndHarness)RealE2E$'
```
