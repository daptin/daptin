# WebRTC production qualification

Phase 8 qualifies a bounded contract: every transport uses the same admitted
account, current resource grants, room generation, generic quota reservation and
terminal usage record. Losing authorization, coordination or an operational
budget must stop work; reconnecting requires a fresh admission. These checks
extend [native WebRTC](WebRTC.md), rather than introducing another permission,
metering or coordination service.

## Transport limits

Native signaling, direct P2P signaling, WHIP offers and HTTP trickle fragments
limit SDP to 64 KiB before parsing it, then bound the parsed ICE attributes before
negotiation or relay. Candidate
attributes are limited to 2,048 bytes including `candidate:`. Each signaling
dialog admits at most 256 candidate/end-of-candidates events, including embedded
SDP, later trickle messages and renegotiation. Duplicate events count toward the
bound. Direct P2P applies this budget to each sending session. WHIP/WHEP count the
initial offer together with later PATCH events.

Malformed or over-budget native/P2P negotiation closes its admitted signaling
session. An HTTP PATCH over its remaining candidate budget receives HTTP 429
without adding candidates. Existing HTTP media sessions retain their current
transport; PATCH does not create a new ICE generation. Origin checks, session
authentication, SDP revisions, bounded queues and the existing setup/session
deadlines continue to apply. A full native signaling queue cancels its peer
instead of blocking forwarding or allocating more queue space.

Use a fresh `rtc_room.join` request ID after a failed or exhausted attempt. Reuse
the original ID only to recover that attempt's receipt; idempotency does not
resurrect a terminal connection. The [broadcast guide](WebRTC-Recording-Broadcast.md)
describes the supported HTTP negotiation profile.

## Qualified failure behavior

| Boundary | Executable evidence |
|---|---|
| Input isolation | Binary/oversized messages, identity/state injection, unexpected answers, stale revisions and excessive embedded candidates close native signaling without a negotiated result. Parser fuzzing covers native messages, SDP and HTTP fragments. |
| ICE budget | Embedded candidates have the same count/size bounds as trickle. A real native offer that spends its budget cannot add another trickled event. UDP and TURN-only loopback DataChannels, candidate reordering and ICE restart retain their existing transport tests. |
| Setup and teardown | Idle negotiation and never-attached admissions expire and cancel unused reservations. Sixteen concurrent HTTP close actions on a live PostgreSQL-backed peer succeed while its runtime checkpoints/finalizes. Concurrent resource finalization produces one settled usage record; late checkpoints and claims cannot reopen it. Startup rollback and repeated drain release the UDP listener. |
| Payload ceiling | A 40 KiB ingress message under a 64 KiB session ceiling cannot also produce a 40 KiB echo. Egress stops before sending; only admitted ingress bytes settle. Another session remains usable. |
| Quotas | Ordinary accounts on SQLite and PostgreSQL receive HTTP 402 for hard limits on `rtc_seconds`, `rtc_bytes`, `rtc_signaling_seconds` and `rtc_signal_bytes`. REST and the Python action harness agree; SFU limits also deny WHIP. Denied attempts leave no sessions, publications, room owners or usage reservations. |
| Coordination | Resource tests fail renewal when Olric fails or SQL disappears, even if the other authority is available. The three-node PostgreSQL/Olric scenario pauses/resumes an owner, performs takeover, drains a node and kills another node. Old generations stop forwarding and settle once under the admitted account. |
| [Visual inspection](WebRTC-Applications.md#run-the-automated-inspection) | A live screen publication produces a private JPEG and typed decision. Check browser review, command denial and approval, a newer frame, model revocation and account settlement in `TestRTCVisualInspectionAndControlRealE2E`. |
| [Media intelligence](WebRTC-Applications.md#verify-media-intelligence-locally) | `TestRTCMediaIntelligenceRealE2E` checks private automatic transcripts, forced audio interruption, cursor recovery, cancellation, replay, plan enforcement and usage ownership. |
| [Data and collaboration](WebRTC-Applications.md#verify-collaboration-locally) | `TestRTCCollaborationRealE2E` verifies stored bytes and a private receipt, a shared note, denied commands, reciprocal browser consent, peer receipt verification and accounting across five sessions. |
| Composition | Existing REST, GraphQL, scheduled actions, `SWITCH_USER`, SFU/captions, files, recording, WHIP/WHEP, P2P file harnesses, RTP sources, snapshots, decisions and transcription run in the same qualification selection. |

The tests create state through schema synchronization, JSON:API resources,
relationship resources and named actions. Source/model/action permissions remain
independent. Actual RTP/SRTP and DataChannels run locally; inference uses
deterministic providers. The Go peer/file harnesses and Python media/action
harness are exercised as external processes, without requiring an agent loop.

Session close takes the existing resource row lock and reads its current locked
version before writing. This serializes it with checkpoints and finalization,
including when an enclosing action already established a database snapshot.
It prevents an idempotent close from failing with a stale resource version; it
does not change the action, table or row permission requirements.

The runtime can defer settlement when the database is unavailable. Reconciliation
uses the existing durable session and reservation; it does not invent usage for
an interval that was never checkpointed. See [cluster ownership](WebRTC-Cluster-Forwarding.md)
for fencing, recovery and billing boundaries, including the distinction between
the SQL fence and the Olric operational lease.

## Run and retain the evidence

Use existing Go, Python 3, FFmpeg and PostgreSQL executables. The qualification
runner starts only isolated test processes and the shared disposable PostgreSQL
fixture; it does not install or register background services.

The release gate requires an explicitly disposable public stage and installed
Playwright Chromium, Firefox and WebKit executables. Browser/API/load targets must
use public HTTPS origins; the release gate rejects HTTP SSH-control URLs. Set its
client-only values:

```bash
export DAPTIN_REAL_E2E=1
export DAPTIN_E2E_MAIL_POSTGRES_BIN=/absolute/path/to/postgresql/bin
export DAPTIN_E2E_PLAYWRIGHT_MODULE=/absolute/path/to/node_modules/playwright
export DAPTIN_RTC_BROWSER_URL=https://rtc.example.com:6338
export DAPTIN_RTC_BROWSER_APP_URL=https://rtc.example.com:6338
export DAPTIN_RTC_LOAD_URL=https://rtc.example.com:6338
# Obtain both tokens through ordinary sign-in; do not put them in URLs.
# Set DAPTIN_RTC_BROWSER_TOKEN and DAPTIN_RTC_LOAD_TOKEN for this disposable stage.
bash scripts/testing/test-webrtc-qualification.sh
```

The gate runs package tests, vet, race and bounded parser fuzzing, then builds
one test executable. Core RTC/media E2E runs include PostgreSQL/Olric cluster
failover and configuration application status. Public browser qualification runs
separately with all three engines and automatic/native TURN UDP/TCP/TLS profiles,
including a 300-second final playback soak. The sequential capacity gate requires
16 viewers for 300 seconds, with the publisher and every viewer forced through
Daptin’s native UDP TURN listener. The script fixes those selections so focused developer
environment overrides cannot silently reduce release coverage.

`check-webrtc-release.py` rejects skipped or failed E2E events, missing required
tests and incomplete package results. Missing prerequisites stop the script before
qualification. Browser/load tests retain their opt-ins when run individually; a
passing core-only developer run is not a passing release gate.

Evidence includes `core.jsonl`, `browser.jsonl`, `load.jsonl`, raw browser and
capacity reports, `release.json`, toolchain and client binary hash in
`manifest.json`. Keep the deployed server's binary hash and configuration with
these artifacts too. Failed commands preserve the evidence directory and return
unsuccessfully. The runner does not provision a stage or install OS services.

For focused development using a previously built executable:

```bash
go build -o /tmp/daptin-rtc-candidate ./cmd/daptin
DAPTIN_REAL_E2E=1 DAPTIN_E2E_BINARY=/tmp/daptin-rtc-candidate \
DAPTIN_E2E_MAIL_POSTGRES_BIN=/absolute/path/to/postgresql/bin \
go test ./cmd/daptin -count=1 -v -timeout=5m \
  -run '^TestRTC(Transport|ByteCeiling|Quota|ConcurrentClose)QualificationRealE2E$'
make quicktest
git diff --check
```

Use the [shared Go test workflow](../scripts/testing/GO_TESTS.md) for process
fixture conventions. Existing media and peer guides remain the canonical
application setup instructions.

## Backend configuration qualification

`TestRTCBackendNodeConfigurationAndHarnessRealE2E` discovers the local Olric
member through administrator statistics, applies complete backend `rtc.config`
and this member's own endpoint with the Python harness, verifying stable node identity across
automatic local policy reloads. The cluster E2E additionally changes an owning
node's endpoint live through the harness, verifies new proxied connections use
it, checks independently owned calls on other nodes remain connected, and
asserts the shared restart marker and runtime/room generations are unchanged.
Invalid updates retain the working route. The native TURN E2E checks a live
per-node address/certificate update without rebinding listeners. These tests
retain denied ordinary-user configuration writes and persisted
session ownership. The cluster ownership and phase-7 routing suites use the
same per-member backend settings, matching configuration receipts and expiring Olric advertisements, including
stale-environment rejection, publication, pause/crash expiry, drain withdrawal,
failover, file exchange and remote source/harness workflows. See
[cluster configuration and harness commands](WebRTC-Cluster-Forwarding.md).

```bash
DAPTIN_REAL_E2E=1 DAPTIN_E2E_BINARY=/path/to/candidate \
DAPTIN_E2E_MAIL_POSTGRES_BIN=/path/to/postgresql/bin \
go test ./cmd/daptin -count=1 -v -timeout=8m \
  -run '^TestRTC(BackendNodeConfigurationAndHarness|NativeTURNBackendConfiguration|ClusterOwnershipFailoverAndHarness|Phase7OwnerRoutingAndHarness)RealE2E$'
```


### Multi-host failure drill

Use an isolated three-host deployment with shared PostgreSQL, per-member
`rtc.node.<member>` endpoints and native UDP TURN on every node. Expose only
the required media ports to the generator. Forward each HTTP control port to
a distinct loopback port over SSH. A, B and C below are in tunnel order. Set
`DAPTIN_RTC_CLUSTER_TOKEN` securely for a disposable administrator. Provide
a second trusted HTTP origin for A on the private network and verify its
traffic counters. The media harness applies that endpoint live and restores
the original after the subscriber attaches.

```bash
export DAPTIN_REAL_E2E=1
export DAPTIN_RTC_CLUSTER_URLS=http://127.0.0.1:58621,http://127.0.0.1:58622,http://127.0.0.1:58623
export DAPTIN_RTC_REPLACEMENT_ENDPOINT=http://10.125.0.3:6337
export DAPTIN_RTC_FAULT_DRIVER=/absolute/path/to/isolated-stage-driver
go test ./cmd/daptin -count=1 -v -timeout=20m -run '^TestDistributedRTCNativeTURNRealE2E$'
```

Use a trusted executable scoped to the disposable hosts. It receives exactly
one operation per invocation, has 30 seconds to finish and must fail on an
incorrect process or unsuccessful operation. Keep the controller independent
of Daptin and the shared database so recovery works during an outage.

| Operation | Driver contract |
| --- | --- |
| `pause`, `resume` | Suspend A's Daptin process including renewals, then continue the same process. |
| `crash`, `restart` | Kill B without graceful shutdown, then start it with the same identity and await readiness. |
| `db-stop`, `db-start` | Stop the private PostgreSQL instance and restart the same data directory. |
| `drain`, `upgrade` | Terminate C gracefully and wait for exit. Start its replacement with the candidate and await readiness. |

Start C on the prior build for upgrade coverage. Record hashes, shaping
filters and queue counters independently. On separate hosts apply 50 ms of
outbound delay on each side to peer Olric command and membership traffic only
for the 100 ms added RTT profile. Preserve the test log and verify actual
execution. A skipped test provides no qualification evidence. Remove the
filters, tunnels and disposable infrastructure even if a test fails.

### Qualifying a delayed cluster link

Use the same PostgreSQL-backed `TestRTCClusterOwnershipFailoverAndHarnessRealE2E`
selection above on a disposable Linux host. Apply delay inside a private network
namespace. The harness runs all three processes on loopback, so delaying the
entire interface would also delay each node's local cache, HTTP requests and
media. For the 100 ms RTT profile, label each child with a distinct group ID,
mark TCP and UDP connections to another node’s Olric command and membership
ports, and restore the connection mark in both directions. Route only marked
traffic through `tc netem delay 50ms`. Keep PostgreSQL on its private Unix
socket. Retain the filter and queue counters with the test log and check that
the delayed queue actually carried packets.

To isolate PostgreSQL row contention, set `DAPTIN_TEST_RTC_POSTGRES_DSN`
to an **empty disposable** PostgreSQL database and run
`go test ./server/resource -count=1 -run '^TestRTCPostgresAdmissionContentionPreservesOnlyExistingLease$'`.
This creates the canonical resource schema. It holds admission open across
renewal, blocks a renewal while a survivor joins, then tests expiry.

Measure admission while the owner is suspended, replacement after the 11-second
pause and readmission after drain. Require the complete test to pass, including
partition agreement, fencing, media delivery and usage settlement. Keep the
original deadlines. A run with simulated network delay cannot establish
cross-region database performance or tolerance of sustained packet loss.

## Deployment acceptance boundaries

The core gate establishes the tested local transport and failure contracts.
The separate browser/public-network and load runs below establish only their
reported workload envelopes, rather than whole-server maximum capacity or
physical-device compatibility. Before releasing a deployment, run its actual
browser capture/playback clients, configured origins and reverse proxy, and a
TURN-only call across its firewall. IPv6, mobile reconnect behavior and hardware
capture require the deployment's own enabled network and devices. Packet-dispatch
benchmarks are not participant-capacity measurements.

P2P payloads remain opaque and endpoint-controlled; server revocation stops
signaling, not an already established endpoint connection. Camera RTP sources
remain backend-bound private UDP inputs. Provider-native duplex voice, arbitrary
codec bridges and transparent peer migration are outside the qualified profile.
The [peer/source guide](WebRTC-Peers-Sources.md) documents those boundaries.

## Browser, native TURN and five-minute soak

The opt-in browser test opens the actual `examples/webrtc/index.html`, signs in
as two ordinary team accounts, creates/shares a room and publishes synthetic
camera/microphone media through the browser capture API. Each viewer subscribes
through the UI and must decode video. The matrix covers Chromium, Firefox and
Playwright WebKit with automatic ICE, forced native TURN/UDP and TURN/TCP. It
checks mute/unmute, signaling-loss cleanup, fresh admission on reconnect, capture
track teardown, settled sessions and generic `rtc_relay_bytes` usage. Relay
profiles require relay-only ICE and the configured TURN transport. A selected
peer-reflexive candidate qualifies only when its TURN URL, allocation port,
ICE username fragment and UDP peer transport match a gathered relay candidate;
optional `relayProtocol` metadata is compared when present. Raw candidate types
and allocation references remain in the report. Each relay session must have
positive durable relay bytes, and session totals/counts must reconcile with the
same accounts' terminal generic usage records. The local
Firefox fixture explicitly enables loopback ICE; public tests use default routing.

Use an existing Playwright installation with its browser executables. The suite
does not install browsers or operate personal browser tabs:

```bash
DAPTIN_REAL_E2E=1 DAPTIN_E2E_BINARY=/tmp/daptin-rtc-candidate \
DAPTIN_E2E_PLAYWRIGHT_MODULE=/absolute/path/to/node_modules/playwright \
DAPTIN_RTC_BROWSER_RESULTS=/tmp/daptin-browser-evidence \
DAPTIN_RTC_BROWSER_SOAK_SECONDS=300 \
go test ./cmd/daptin -count=1 -v -timeout=13m \
  -run '^TestRTCBrowserNetworkAndNativeTURNRealE2E$'
```

Every viewer must advance packet and byte counts on the same audio and video
reports, decode new video frames and render video. The final viewer remains connected for the requested interval. Every five
seconds both inbound packet growth and a newly presented video frame must be
observed. Evidence includes browser versions, selected ICE path, packet/loss/RTT
statistics, sample timestamps, screenshots, silent browser videos and current
server process metrics. Synthetic capture proves the media transport/rendering
path; it does not qualify a physical device or native Safari distribution.

For an **explicitly disposable public stage**, set
`DAPTIN_RTC_BROWSER_URL`, `DAPTIN_RTC_BROWSER_APP_URL` and
`DAPTIN_RTC_BROWSER_TOKEN` (administrator token in the environment). The same
resource/action setup creates ordinary users and group relationships on that
stage. It changes grants and creates test records, so never target production.
The public matrix adds TURN/TLS, uses the stage's trusted HTTPS/TURNS certificates
without certificate exceptions, and leaves Firefox's loopback setting untouched.
Optional `DAPTIN_RTC_BROWSER_ENGINES` and `DAPTIN_RTC_BROWSER_PROFILES` are comma
lists for focused reruns; retain those selections with any report.

`scripts/testing/webrtc-stage.py` can bootstrap/configure such a disposable stage
through normal APIs. `init` requires an email and a private `--state` file;
`configure` requires `--hostname`, `--public-ip`, `--private-ip`; `certificate`
uses Daptin's existing certificate action. The script writes TURN `public_ip`
and `hostname` through `/_config/backend/rtc.config`. Its restart applies
the separate HTTP hostname/HTTPS settings; RTC-only edits apply automatically. The script does not provision cloud resources, install an OS
service, or expose the credential state file as a web asset. Delete the disposable
VM, firewall rules and network after preserving evidence.

### Restricted media and native viewers

Reserve TCP 443 for Daptin's native TURN/TLS listener on the stage. Keep the
HTTPS application, API and WSS on a separate reachable port (6338 in this
example). Pass `--turn-tls-port 443` to the stage helper's `configure` operation.
Confirm that the certificate matches the advertised TURN hostname and that
the process can bind the port. Restrict the client source at the firewall.
For the restricted test, block client UDP and TCP 3478 and all direct UDP
media including the relay range. Keep the stage's own relay-to-SFU path open.
Verify the deny rule and a failed connection to TCP 3478. Run the public
browser command with the following additional environment settings in a fresh
directory. Run this separately from the full release matrix.

```bash
export DAPTIN_RTC_BROWSER_ENGINES=chromium,firefox,webkit
export DAPTIN_RTC_BROWSER_PROFILES=relay-tls
```

A TLS-only run forces the publisher through TURN/TLS as well. Inspect
`publisherStats`, each selected candidate and `browser-settlement.json`.
Both accounts must have positive relay traffic matching durable usage. A
successful signaling connection alone cannot qualify a restricted network.
This setup still requires access to the separate HTTPS port.

For an IPv6 transport check, configure a dedicated stage with the assigned
IPv6 address as both `--public-ip` and `--private-ip` on a directly addressed
host. Confirm the SFU and TURN sockets bind that address and the peer list
contains its exact /128. A dual-stack TLS socket with an IPv4-only relay
allocator can accept TLS and still reject IPv6 allocations with TURN 508. Set `DAPTIN_RTC_BROWSER_ENGINES=chromium`,
`DAPTIN_RTC_BROWSER_PROFILES=relay-tls` and
`DAPTIN_RTC_BROWSER_IPV6` to the stage's literal IPv6 address. Use the same
HTTPS origin for the application and API. This overrides Chromium DNS for
the stage hostname while preserving certificate verification. Deny IPv4
access to the TLS relay from the client and retain failed IPv4 and successful
IPv6 probes alongside the report. The control fixture still needs API access.
This tests client-to-relay reachability, independently of the address family
of the allocated relay-to-SFU socket.

For **native viewers**, use synthetic media, one engine per run, the same
public HTTPS origin for the application and API, and no device capture
setting. Use an isolated test browser. Only attach a trusted loopback driver
with explicit permission. Use the additional focused check below in a new
shell with the public stage settings. The native test has its own disconnect
and fresh admission sequence. Keep the full five-minute desktop run separately.

* On macOS, enable Safari's **Allow Remote Automation** for this run and
  run `safaridriver -p 55689` in a separate terminal. Use `engine=safari`.
  Stop the driver and restore the original setting afterwards.
* For Android, authorize USB debugging, open Chrome on the test phone and
  run `adb -d forward --no-rebind tcp:59222 localabstract:chrome_devtools_remote`.
  Use `engine=android`. Keep the phone unlocked. Remove the forward with
  `adb -d forward --remove tcp:59222` and restore debugging settings.
  Use one USB device with adb on PATH. The harness presses Home for five seconds,
  brings Chrome back and checks visibility and media progress.

```bash
DAPTIN_REAL_E2E=1 DAPTIN_RTC_BROWSER_ENGINES="$engine" \
DAPTIN_RTC_BROWSER_PROFILES=relay-tls DAPTIN_RTC_BROWSER_SOAK_SECONDS=0 \
DAPTIN_RTC_BROWSER_RESULTS="$(mktemp -d)" \
go test ./cmd/daptin -count=1 -v -timeout=13m \
  -run '^TestRTCBrowserNetworkAndNativeTURNRealE2E$'
```

To include a mobile data handoff, explicitly authorize mobile data use, allow
both observed client addresses through the stage firewall and set
`DAPTIN_RTC_ANDROID_HANDOFF=1` only for the Android invocation. Start on
Wi-Fi with mobile data enabled. The test temporarily disables Wi-Fi, verifies
the cellular route, restores Wi-Fi and checks both transitions. Verify Wi-Fi
after any interrupted test. Remove both temporary firewall grants. Use a
Playwright version supporting `connectOverCDP` with `noDefaults` so that
focus emulation cannot hide real visibility changes.

For physical iOS Safari and Android Chrome, also join a synthetic meeting as
an ordinary viewer, subscribe to both streams and record the device, OS,
browser build, server revision, network and selected ICE pair. Capture inbound
audio packet and decoded video frame counters twice before and after each
transition. Background the app, restore it, then switch from Wi-Fi to cellular
and back with both networks authorized on the stage. Record whether the same
session recovered. On terminal loss require the old admission to settle once,
rejoin with a new reference and verify both tracks again. Repeat with a
routable IPv6 endpoint and confirm the selected address family. A tab switch,
IPv6 loopback or a desktop browser engine cannot establish these results.
Keep credentials, device labels and captured media out of reports.

### SFU client rollout and rollback

Run `TestRTCAnswerAppliedCompatibilityRealE2E` and
`TestRTCMeetingAndWebinarRecipesRealE2E` with the real E2E prerequisites.
The custom Pion viewer covers IPv4 and IPv6 loopback. It withholds a new
answer acknowledgement, checks that the established video continues, releases
audio with the current revision and verifies stale-revision closure and usage.
The meeting recipe replaces synthetic camera and microphone sources on the
existing senders and dismisses a simulated screen picker before sharing.
Repeat with two physical inputs and the OS picker for device-specific claims.

Treat clients and signaling servers as a coordinated deployment. After every
successful `setRemoteDescription(answer)`, send
`{"version":1,"type":"answer_applied","revision":N}` for that answer before
offering again. Older clients can connect without receiving new tracks.
Older servers may reject the message. Keep old rooms pinned to their original
build while draining. Pause new admissions during cutover if the routing layer
cannot separate versions. Deploy matching clients and servers, invalidate
cached assets and require open tabs to reload. Canary a fresh room with both
tracks, a second subscription and a disconnect. Check settlement before
resuming admissions. On failure drain the new rooms, roll back both builds
together, refresh clients and repeat the canary with fresh admissions.
Never synthesize acknowledgements for clients that have not applied an answer.

### Physical camera and microphone

Use the same public browser test with an installed Google Chrome and a
dedicated test environment. Get permission to use the devices and transmit
live audio and video to the selected stage. Check the host's default camera
and microphone and grant OS access to Chrome. Set the public URL, app URL,
admin token and Playwright module as above. Supply the exact HTTPS origin
for this invocation only. The example app and API must share that origin.

```bash
DAPTIN_REAL_E2E=1 DAPTIN_RTC_BROWSER_DEVICE_ORIGIN=https://rtc.example.com:6338 \
DAPTIN_RTC_BROWSER_RESULTS="$(mktemp -d)" DAPTIN_RTC_BROWSER_SOAK_SECONDS=300 \
go test ./cmd/daptin -count=1 -v -timeout=13m \
  -run '^TestRTCBrowserNetworkAndNativeTURNRealE2E$'
```

Chrome publishes over native TURN/TLS. Only the isolated publisher context
gets camera and microphone permissions. The test checks for enabled live
tracks, rejects fake or virtual labels, records capture dimensions and sample
rate, and verifies the publisher's TURN selection and metered bytes. Confirm
the physical device separately since labels alone cannot prove hardware
identity. The final viewer must also receive advancing audio packets. This
does not measure intelligibility or speaker output. Device mode disables
screenshots and browser video recording for all participants. Keep the JSON
statistics and settlement reports private.

### Impaired native TURN path

Run a separate public test with synthetic media and the full browser matrix.
Use a disposable Linux stage with iproute2, the default queue configuration,
UDP/TCP port 3478 and TLS port 5349 or 443. Copy
[`webrtc-netem.sh`](../scripts/testing/webrtc-netem.sh) to the stage.
The script temporarily changes the interface's root queue. Never run it
on a shared host or a production server. On the stage, substitute the real
egress interface and the public IPv4 address of the browser client.

```bash
dev=ens4
client=203.0.113.20
tls=443 # match the configured listener
sudo bash webrtc-netem.sh start "$dev" "$client" "$tls"
trap 'sudo bash webrtc-netem.sh stop "$dev" "$client" "$tls"' EXIT
```

Keep that shell open. From the client rerun the public browser test above
without `DAPTIN_RTC_BROWSER_DEVICE_ORIGIN`, using a fresh results directory.
For combined hardware and impairment qualification, repeat this procedure
with the explicit device origin above, keeping all twelve profiles and the
300-second hold. After each run, collect counters on the stage and remove the temporary queues.

```bash
sudo bash webrtc-netem.sh check "$dev" "$client" "$tls" 2>turn-queues.log
sudo bash webrtc-netem.sh stop "$dev" "$client" "$tls"
trap - EXIT
```

The filters target server-to-client TURN responses only. Each transport has
a separate queue with 45 ms added delay, 8 ms jitter, 25% delay correlation,
0.5% random packet loss and a 4 Mbit/s rate limit. Automatic ICE can take
a direct path. The counter check requires traffic on every shaped transport
and at least one actual drop overall. Keep these counters alongside the
browser results. Linux queue drops include TCP segments that may be
retransmitted, so compare playback and receiver statistics separately.

## Capacity measurement

`TestRTCCapacityAndSoakRealE2E` drives real authenticated Pion publishers/viewers
through normal join/publication/subscription/quality/close actions. Its explicit
stress workload repeats a VP8 640×360 intra frame at 10 video samples/s with
Opus silence at 50 audio samples/s. The harness resolves distinct audio and video SSRCs
from each viewer’s received tracks. Every sample must show increasing packet
counts on both tracks and an RTCP receiver report no more than three seconds
old for each SSRC. Both report counters must advance during the measurement.
The evidence includes `audio_packets`, `video_packets` and `reception_reports`
by viewer. The harness polls administrator `/statistics` between samples and verifies
terminal sessions and released reservations. It does not claim browser decode
capacity or model-provider throughput.

```bash
DAPTIN_REAL_E2E=1 DAPTIN_E2E_BINARY=/tmp/daptin-rtc-candidate \
DAPTIN_RTC_LOAD=1 DAPTIN_RTC_LOAD_VIEWERS=1,4,8,16 \
DAPTIN_RTC_LOAD_SECONDS=20 DAPTIN_RTC_LOAD_RESULTS=/tmp/daptin-capacity.json \
go test ./cmd/daptin -count=1 -v -timeout=15m \
  -run '^TestRTCCapacityAndSoakRealE2E$'
```

For a native TURN run, configure the stage's UDP listener and relay range, then
set `DAPTIN_RTC_LOAD_RELAY=1`. Each peer uses the session-bound UDP credential
from signaling. The test checks the selected local ICE candidate on every peer,
positive relay bytes on each closed session and matching `rtc_relay_bytes`
in the account's metering records. The report records `relay_only`. Leave this
variable unset to measure direct UDP separately.

For a disposable external stage, additionally set `DAPTIN_RTC_LOAD_URL` and
`DAPTIN_RTC_LOAD_TOKEN`. It preserves the node's network/TURN configuration but
sets bounded workload limits through the Config API and waits for matching local application status; it does not invoke a cluster restart. Do not run
it concurrently with the browser soak on that server. Compare cumulative CPU
seconds against elapsed seconds (100% is one CPU), RSS, heap, goroutines, media
flow and admission latency at each viewer level. Hardware, database, packet loss,
codec rate and sender concurrency materially change the result. A longer run can
select `DAPTIN_RTC_LOAD_SECONDS=300`; supported counts are 1–32 and duration 5–600
seconds. The report retains raw samples and ordinary usage records.

### Phase 9E capacity and failure drills

Use [the capacity runner](../scripts/testing/test-webrtc-capacity.sh) from
the repository root with Go, Python 3 and FFmpeg with libvpx. Each invocation
prints its private evidence directory. By default it builds Daptin and starts
an isolated database and loopback native TURN listener. No separate TURN
server or machine-wide settings are needed. To reuse an exact build set
`DAPTIN_E2E_BINARY` to its absolute path.

```bash
export DAPTIN_REAL_E2E=1
scripts/testing/test-webrtc-capacity.sh gate
scripts/testing/test-webrtc-capacity.sh churn
scripts/testing/test-webrtc-capacity.sh conference
scripts/testing/test-webrtc-capacity.sh rooms
DAPTIN_E2E_MAIL_POSTGRES_BIN=/path/to/postgresql/bin \
  scripts/testing/test-webrtc-capacity.sh cluster
```

| Profile | Publishers | Viewers | Rooms | Audio + video subscriptions | Measured time |
| --- | ---: | ---: | ---: | ---: | --- |
| gate | 1 | 16 | 1 | 32 | 5 minutes |
| webinar16 / webinar32 / webinar64 | 1 | 16 / 32 / 64 | 1 | 32 / 64 / 128 | 30 minutes |
| conference | 4 | 12 | 1 | 96 | 5 minutes |
| rooms | 4 | 12 | 4 | 24 | 5 minutes |
| churn | 1 | 4 | 1 | 8 | six 10-second waves |
| endurance8h / endurance24h | 1 | 16 | 1 | 32 | 16 / 48 half-hour blocks |

Each conference viewer subscribes to every publisher. The rooms test puts
one publisher and three viewers in each room. Churn closes and settles the
whole wave before fresh admission. Endurance signs the participants back in
and creates fresh rooms and sessions per block. Allow extra wall time for
setup, ramp and settlement. Half-hour measurements use a one-hour session
policy to include ramp time. The gate keeps its original limits and deadlines.

For an external **disposable** deployment set `DAPTIN_RTC_LOAD_URL` to its
HTTPS origin and supply `DAPTIN_RTC_LOAD_TOKEN` from your secret store. Use
an administrator token valid through teardown. The runner changes shared RTC
limits and creates accounts, grants, rooms and usage. Destroy the stage after
collecting evidence. Run profiles separately. Increase load only after checking
the previous run's CPU, memory, generator and relay headroom. One session per
publisher or viewer needs at least one available relay port. The example
49160–49215 pool cannot serve 65 simultaneous allocations. For a 128-port
pool, pass `--turn-max-port 49287` to `scripts/testing/webrtc-stage.py configure`
with the usual stage arguments. This sets `rtc.config.turn` through the
administrator API. Allow UDP 49160–49287 on the disposable stage. Run
`scripts/testing/test-webrtc-capacity.sh webinar32` from a separate network,
verify the public relay address and 33 distinct ports, then run
`scripts/testing/test-webrtc-capacity.sh webinar64` and check for 65.
Each profile measures 30 minutes after ramp-up and retains its 45-minute
test timeout. Use a fresh administrator token if needed between runs.
After each run, set `PUBLIC_IP` to the advertised TURN address and `RUN`
to the printed evidence directory. Verify the nominated UDP relay for
every participant, including the publisher.

```bash
python3 scripts/testing/webrtc-capacity.py "$RUN/load.json" --public-ip "$PUBLIC_IP"
```

Inspect `events.jsonl`, `load.json` and `summary.json`. Endurance writes
per-block samples beside the manifest. Regenerate the summary with
`python3 scripts/testing/webrtc-capacity.py /path/to/load.json`. CPU is mean
cores consumed over the sampled interval. Generator rates measure selected
ICE pair bytes, excluding TURN and wire overhead. Port counts cover selected
allocations only. Compare server RSS and goroutines before admission and
three seconds after close. Record the host, build, database, other workloads
and first saturated resource with each result. Keep raw evidence private.
A failed check stops qualification. Preserve the log and diagnose the first
failure before advancing to a larger workload.

For a stalled call, inspect the first stalled track, the publisher (index
zero for a webinar) and each session's `closed` entry in the load report.
An `authorization_expired` close means media or relay traffic reached the
three-second access deadline. A later TURN permission error can follow the
session closure. Compare `used_bytes` plus `relay_bytes` with `max_bytes`,
then check sample spacing, `statistics_seconds` and changes in the cumulative
`db.WaitCount` and `db.WaitDuration` counters. These cover the whole server.
SQLite serializes database work on one connection. Keep the same deadlines
when reproducing a stall on an isolated host.

The cluster profile always creates three local Daptin processes sharing a
private PostgreSQL socket. It runs direct failover, native TURN failover and
node-local drain/rebind. The TURN case adds 100 ms to the replacement HTTP
route, restarts the drained member, drops a single live
room lock, and stops the disposable database past lease expiry. Verify that
media stops during the outage, that the old publisher and viewer each settle
once and that a fresh generation delivers both tracks. The proxy delay covers
signaling. For a rolling upgrade set `DAPTIN_RTC_PREVIOUS_BINARY` to an
absolute path to the previous Daptin server. Only the member selected for drain
starts on that build. Its replacement and the other members use the candidate.
Without that setting all processes run the candidate. Record both binary
hashes. Separate-host link delay and network partitions require independent
deployment evidence.

Native TURN unit tests additionally cover UDP/TCP/TLS relay, session revocation,
shared payload ceilings, denied/unadmitted allocations, relay port/CIDR limits,
four allocations per session and draining unauthenticated TCP connections. An
upstream limitation for generic very short TURN/TCP ChannelData frames is tracked
in [pion/turn#642](https://github.com/pion/turn/issues/642); the supported WebRTC
packet profile and the test's larger datagrams must not be advertised as general
TURN conformance.

See [application setup and scenarios](WebRTC-Applications.md) for the operator
configuration, end-user journey and composition recipes.

## Receiver-feedback recovery regression

`TestRTCQualityRecoveryAfterLocalLimitingRealE2E` creates a publisher and two
ordinary viewing accounts through the shared resource/action fixture. It lowers
one subscription to 64 kbps for 25 seconds, confirms fresh receiver reports of
the intentional gaps, then restores 8 Mbps through the Python action harness.
Video must promptly return to its offered rate while the independent viewer
continues receiving. An unrelated account's quality update is denied without
changing the subscription, and all three sessions settle exactly one usage
record under their intended owners.

```bash
DAPTIN_REAL_E2E=1 DAPTIN_E2E_BINARY=/tmp/daptin-rtc-candidate \
go test ./cmd/daptin -count=1 -v -timeout=5m \
  -run '^TestRTCQualityRecoveryAfterLocalLimitingRealE2E$'
```

The regression fails against the pre-fix executable. Unit tests independently
cover real versus local loss, repeated/reordered reports, sequence rollover,
unknown/overwritten history, and NACKs for originals rejected before the wire.
The [forwarding guide](WebRTC-Cluster-Forwarding.md) defines the accounting
boundary. The load harness retains per-sample receiver reports with observation
counts/timestamps plus terminal RTP/ICE statistics; it keeps the original
non-advancing-packet assertion.

## Measured deployment envelope — 2026-12-31

A disposable GCP `e2-standard-4` in `us-central1-a` (4 vCPUs, 16 GiB RAM,
Debian 12, Go 1.27.0, SQLite) served both the browser assets and HTTPS/WSS API.
Daptin's certificate action supplied its trusted certificate, and Daptin supplied
TURN/UDP, TURN/TCP and TURN/TLS. The clients ran outside GCP across the public
network. No external TURN or signaling process was used.

Chromium 153.0.8010.12, Firefox 155.0 and Playwright WebKit 26.6 each passed
four profiles: automatic ICE, relay-only UDP, relay-only TCP and relay-only TLS.
The WebKit/TLS viewer additionally passed a 300-second playback soak with 60
packet/frame samples. Ordinary session closure and released reservations were
verified afterward. A local three-engine/nine-profile matrix also passed a
300-second soak. These are synthetic capture and stock Playwright engine results,
not physical-device or native mobile Safari certification.

The public direct-UDP SFU sweep used one 640×360 intra-only VP8 publisher at
10 video frames/s, Opus silence at 50 audio samples/s, and independent accounts
for each viewer. Each level held steady for about 20 seconds after a sequential
admission ramp. Every viewer continued receiving RTP; all sessions and usage
reservations settled after each cohort.

| Viewers + one publisher | Mean process CPU (100% = one CPU) | Peak RSS | Median admission → media |
|---|---:|---:|---:|
| 1 | 7.2% | 275.1 MiB | 3.46 s |
| 4 | 12.2% | 276.9 MiB | 3.44 s |
| 8 | 18.5% | 299.0 MiB | 3.47 s |
| 16 | 32.2% | 342.1 MiB | 3.45 s |

This establishes the measured envelope for that workload. It does not identify
maximum participant capacity, qualify a multi-publisher conference at those
counts, or predict 1080p/full-motion, inference or recording throughput. The
harness preserves the raw samples, packet counts, admission timings and ordinary
usage results for review and comparison.

A subsequent **300-second 16-viewer loaded soak failed**. Two viewers repeatedly
stalled while all 17 sessions remained connected and the other viewers continued
receiving. There were 77 and 63 non-advancing samples for zero-based viewers 2
and 9 respectively, out of 238 total process/media samples. Session closure and
reservation settlement still completed. This exposed the feedback failure tracked in
[daptin/daptin#402](https://github.com/daptin/daptin/issues/402); the short sweep
alone did not establish sustained capacity. The harness
retains the failure and now includes terminal endpoint RTP/ICE statistics for
subsequent investigations. The original failure remains retained with the subsequent correction evidence.

An additional **300-second eight-viewer loaded soak passed** with the same
10,420-byte VP8 frame fixture. All eight viewers advanced throughout 239 samples;
the measured interval was 300.99 seconds. Mean process CPU was 18.5% of one CPU,
peak RSS was 303.1 MiB, and goroutines returned from 125 before the cohort to
125 after closure. Terminal endpoint RTP/ICE statistics were retained for all
nine peers. This is a lower passing observation; it does not resolve #402 or
establish that viewer count is the cause of the 16-viewer failure.


The #402 correction was verified with the unchanged public direct-UDP workload:
**16 viewers plus one publisher passed 300.77 seconds**, with 238 samples and
zero non-advancing viewer samples. Mean per-viewer video delivery was
89.99–90.03 RTP packets/s; the lowest individual sample was 73.75 packets/s.
Mean process CPU was 33.4% of one CPU, peak RSS 349.2 MiB, and all sessions and
reservations settled. Control requests used an SSH-forwarded Daptin HTTP
listener; media crossed the public network. The GCP shape, frame fixture,
subscription ceilings and stall assertion matched the failed workload.

The action/harness recovery regression fails on the original executable and
passes with the complete correction. An accounting-only intermediate revision
recorded one non-advancing sample and remains a failed run in the evidence.
The complete correction also prevents NACKs from sending never-admitted originals.

The ordinary Go suite, transport race checks and vet passed. The complete-build
composition selection passed 16 scenarios and hit an intermittent paused-owner
admission timeout in the cluster-failover scenario; that same scenario passed an
isolated rerun with the identical executable. This separate qualification issue
is tracked in [#403](https://github.com/daptin/daptin/issues/403), with both logs
retained. The follow-up correction bounds permission-cache and HTTP rate-counter
coordination, and accesses the existing permission cache through the managed
Olric cluster client so socket deadlines apply during local-owner replica
lookups. Five consecutive three-node PostgreSQL failover runs passed with the
stronger three-second admission assertion while the owner/cache member was
paused. Admission took 0.42–0.94 seconds; takeover took 11.09–11.13 seconds,
including the intentional 11-second pause. Pending and connected sessions
retained generation fencing and exactly one settled usage record per account.
The follow-up composition sweep passed sixteen scenarios and skipped the two
browser/load opt-ins. The data/file scenario hit a startup UDP bind collision
tracked in [#404](https://github.com/daptin/daptin/issues/404), then passed an
isolated rerun with the identical executable. The failed sweep is retained;
this rerun does not turn it into a clean suite result. The sweep's cluster
scenario passed, adding a sixth successful failover trial.

After the shared allocator correction for #404, a concurrent rerun passed all
seventeen RTC/media scenarios, with the browser/load opt-ins skipped. Three
additional consecutive PostgreSQL/Olric failover trials passed with the same
assertions. The allocator's occupied-socket and release checks passed 100
repetitions and 20 race-enabled repetitions. See the
[shared harness contract](../scripts/testing/GO_TESTS.md#writing-an-http-e2e-test)
for the availability-check boundary before child startup.

These results qualify the measured workload, not a maximum participant
count or every network/device profile. Temporary GCP resources were removed.

## Public network requalification after the harness corrections

A fresh disposable GCP e2-standard-4 (4 vCPU, 16 GiB, Debian 12, SQLite)
passed the local nine-case and public twelve-case Chromium/Firefox/WebKit
matrices. Daptin served the application, trusted HTTPS/WSS and native
TURN/UDP, TCP and TLS. The final WebKit/TURN-TLS viewer held for 300 seconds
with 60 packet/frame samples. Fourteen browser admissions settled with relay
bytes reconciled against their accounts' generic usage. The harness correction
for [#405](https://github.com/daptin/daptin/issues/405) retains raw peer-reflexive
candidate reports and requires matching gathered TURN allocation evidence;
the two earlier false-negative runs remain in the evidence.

The subsequent unchanged public-UDP workload held 16 viewers plus one publisher
for **300.59 seconds**, with **236 samples and zero non-advancing samples** for
every viewer. Mean video delivery was 89.88–89.89 RTP packets/s per viewer.
Mean server CPU was 38.9% of one CPU; peak sampled RSS was 345.5 MiB. Median
admission-to-media time was 4.27 seconds, and goroutines were 124 before the
cohort and 126 after closure. The workload remains 640×360 intra-only VP8 at
10 video frames/s with Opus silence at 50 audio samples/s. Terminal statistics
also recorded audio packets for every viewer. Native TURN remained configured;
this capacity workload used direct public UDP, while the browser matrix
qualified relay paths.

All 49 stage sessions, including earlier failed-run admissions, closed; no RTC
usage reservation remained held. Three unchanged PostgreSQL/Olric cluster
failover repeats passed alongside the initial network setup. Ordinary Go tests,
native TURN tests, browser proof regressions and vet passed. These measurements
qualify this synthetic workload and stock browser builds, not maximum capacity
or physical/mobile devices.
The disposable VM, firewall rules and VPC were removed after evidence collection.

RTC configuration qualification also runs
`TestRTCLocalDrainRebindAndHarnessRealE2E` against two real PostgreSQL/Olric nodes.
It exercises node-local enablement, policy and UDP rebind, pending-admission
settlement, occupied-listener rollback, disable/re-enable and effective-default
isolation. Independent peer calls, process groups and the shared restart marker
are checked across local changes. Existing pause, crash, expiry, fresh-owner
routing and usage coverage stays in the cluster failover suite.

Configuration receipt coverage also exercises pre-poll stale status, invalid-input
rejection without echoing input data, recovery to an applied revision, denied
ordinary-user access and rollback readiness that cannot disguise a failed desired
configuration. Existing media/GraphQL/CORS setup and explicit process-failure tests
retain their normal runtime restart where those separate consumers require it.

## Configuration-status release requalification

The configuration-status candidate passed the full Go suite, affected-package
race/vet checks, parser fuzzing and a clean selection of all 21 core RTC/media
E2E scenarios with no skips. Three additional consecutive PostgreSQL/Olric
failover trials retained the original paused-owner admission, fencing, crash,
drain and settlement assertions. An earlier full selection encountered a
pre-RTC administrator-claim readiness timeout; it remains recorded in
[#407](https://github.com/daptin/daptin/issues/407). A clean rerun does not erase
that intermittent bootstrap finding.

The release gate now also requires
`TestRTCPostgresBootstrapRestartRealE2E`, which matches the cluster's three-node
address allocation through administrator replacement before enabling RTC.
Failed disposable children retain logs, exit state, socket evidence and Go
stacks under the qualification evidence directory. See the shared
[executable test harness diagnostics](../scripts/testing/GO_TESTS.md) for local
reproduction. These diagnostics do not change restart or failover deadlines.

A disposable GCP e2-standard-4 with SQLite and Daptin native TURN passed all
12 public Chromium/Firefox/Playwright-WebKit profiles over trusted HTTPS/WSS.
The final WebKit/native-TURN-TLS viewer passed 300 seconds with 60 frame/packet
samples. All 14 browser admissions settled before the capacity run.

The same synthetic 640×360 VP8/Opus workload then held 16 viewers plus one
publisher for **301.10 seconds**, with **235 samples and zero non-advancing
viewer samples**. Mean CPU was **40.2% of one core**, peak sampled RSS was
**354.43 MiB**, and median admission-to-media was **3.49 seconds**. Mean video
delivery ranged from 84.13 to 89.98 RTP packets/s across viewers; this is not a
zero-packet-loss claim. Goroutines were 125 before and 127 after closure.
All 17 capacity peers selected the public UDP media path. Both browser and
capacity API/signaling used the public trusted HTTPS origin.

All 31 stage sessions closed and no RTC reservation remained held. The loaded
harness applied its configuration through matching local receipts without
changing the RTC runtime ID or shared restart marker. The release evidence
verifier accepted the complete core, browser and load reports; earlier failed or
aborted attempts are retained separately. These results retain the existing
synthetic-device, codec, recording and capacity boundaries.

The disposable VM, boot disk, firewall rules and network were removed after
evidence collection; temporary credentials and the SSH control forward were
cleared.

## Delayed failover and relay-only qualification

Three PostgreSQL-backed cluster trials passed with 50 ms of simulated delay
each way on the Olric link. Admission during suspension took 648–963 ms.
Owner recovery took 12.88–14.00 seconds including the 11-second pause.
Readmission after drain took 442–548 ms. These measurements cover a shared
local database and three processes on one Linux host.

On a dedicated GCE e2-standard-4 with SQLite, all 17 public clients selected
Daptin's native UDP TURN relay. One VP8 intra-only 640×360 publisher at
10 frames/s with Opus silence served 16 independent viewer accounts. After an
87.09-second ramp, the 300.07-second window yielded 233 samples and **zero
stalls across 3,728 viewer intervals**. Median admission to first media was
5.29 seconds. Mean CPU was 63.5% of one core and peak sampled RSS was
342.94 MiB. All 17 sessions closed, billed relay bytes matched per account,
and no RTC usage remained held. Running a second cluster workload on the same
VM had ended an earlier run prematurely. Reserve capacity for other workloads.

The load check measures RTP progress. Playback requires its own browser check.
Before the receiver feedback fix, WebKit over TURN/TLS stopped decoding
despite advancing packet counts in two public runs, including an isolated
repeat. The harness retained sender and receiver statistics and rejected both
runs.

## Single-layer playback requalification

A public reproduction traced the first receiver sequence gap to an original
video packet withheld by the SFU. With a single-SSRC bandwidth estimate,
the sender had also been charged for unrelated audio and lost accumulated
burst credit when the estimate fell. See [adaptive forwarding](WebRTC-Cluster-Forwarding.md)
for the corrected budget and sustained bandwidth limits.

The corrected server passed the 22 core scenarios and all 12 public profiles
using Chromium 149, Firefox 151 and WebKit 26.5. WebKit over native TURN/TLS
completed 60 playback checks in 300 seconds, decoded 6,001 frames and reported
zero lost video packets. A second full matrix after the load test also passed.
Its WebKit/TLS run decoded 6,002 frames across 60 checks and reported one
audio packet lost and zero video packets lost. The test uses synthetic capture.
Qualify real cameras, devices and network paths separately.

On the same GCE e2-standard-4, the relay-only workload above passed a
301.10-second measurement after an 86.87-second ramp. The 16 viewers advanced
in every one of 235 samples, giving 3,760 viewer intervals. Median admission
to media was 5.30 seconds. Mean CPU was 62.4% of one core and peak sampled
RSS was 342.55 MiB. All 17 peers used native UDP TURN. All sessions closed,
relay bytes reconciled by account and no reservation remained held.

## Physical-device and adverse-network measurements

Two separate runs on the same GCE e2-standard-4 build exercised the public
demo over HTTPS and native TURN. Both passed all 12 browser/profile combinations.
The last profile in each run was WebKit 26.5 over TURN/TLS for 300 seconds.
The initial builds stalled under these workloads. The SFU now sends
[receiver feedback to the single-layer publisher](WebRTC-Cluster-Forwarding.md)
so the encoder can respond to sustained bandwidth pressure.

| Publisher and path | Playback checks | Decoded frames | Reported video packet loss |
| --- | ---: | ---: | ---: |
| MacBook Pro, installed Chrome 159, physical 640×480 camera at 30 fps and 48 kHz microphone, native TURN/TLS | 60 | 7,046 | 262 |
| Synthetic Chrome capture, separate impaired TURN egress queues | 60 | 3,021 | 31 |

The impaired path dropped 47 UDP packets and 95 TLS transport packets.
The plain TCP queue carried 654 packets and dropped none in this run.
The hardware test ran after removing the impairment. Both tests passed
per-account relay usage reconciliation. Playback progress at each sample
does not guarantee uninterrupted full-rate playback. These tests did not
exercise iOS Safari, Android, cellular handoff or a simultaneous physical
camera and shaped link.

## Phase 9D qualification on 1 January 2027

The public stage ran Daptin and the browser examples from `dc8ec5df`.
All 11 selected local E2Es passed together, including the cluster failover
harness. The SFU compatibility test passed over IPv4 and IPv6 loopback.
Cross-testing the Pion SFU E2E with `585cd12b` and `dc8ec5df` confirmed
that both matched versions worked. The earlier viewer received no forwarded
RTP from the new server. The new peer timed out connecting to the earlier
server. Follow the [coordinated rollout](#sfu-client-rollout-and-rollback).

| Public network scenario | Result |
| --- | --- |
| Synthetic Chromium 149 publisher, Chromium 149, Firefox 151 and WebKit 26.5 viewers | 12 profiles passed. WebKit decoded 3,460 frames over native TURN/TLS in the five-minute hold. |
| Physical Mac camera at 640×480, 30 fps and 48 kHz microphone using Chrome 159 | 12 profiles passed without added impairment. WebKit decoded 7,622 frames over TURN/TLS in the five-minute hold. |
| Client UDP and TCP 3478 blocked | All three desktop viewers passed with both ends relaying over TLS on TCP 443. HTTPS signaling used 6338. |
| IPv6-only SFU and native TURN, IPv4 TURN denied | Chromium 149 publisher and viewer passed over TLS on TCP 443 with 633,858 relay bytes reconciled. The browser used a test DNS override. |
| Native macOS Safari 18.4 viewer, synthetic Chromium publisher | Playback and fresh admission after signaling loss passed over TURN/TLS on TCP 443. All three sessions settled and 1,160,627 relay bytes reconciled. |
| Samsung SM-S908U1, Android 14, Chrome 159, synthetic publisher | Home and restore, signaling loss, Wi-Fi to cellular and return to Wi-Fi passed. Each network change required a fresh admission. The publisher and four viewer sessions settled with matching relay usage. |
| Physical Mac capture and simultaneous TURN impairment | **Failed twice** on WebKit over TLS, including an isolated repeat. The other 11 profiles delivered both tracks. |

In the isolated failure, audio packets and video packets continued to arrive
while decoded video stopped advancing. The TLS queue dropped 193 packets
and the viewer's selected pair reached 2.729 seconds of round-trip time.
The publisher continued encoding. The [follow-up investigation](#impaired-camera-playback-requalification)
identified the loss sequence and repeated this check after the fix. No hardware run saved video
or screenshots. Audio packet progress does not establish audible quality.
Physical iOS, switching between two physical inputs and OS picker cancellation
still need device-specific runs.

## Impaired camera playback requalification

On 2 January 2027 the focused regression reproduced the WebKit/TLS failure
with a physical Mac camera and microphone. Audio advanced by 253 packets
and video by 534 packets while decoded frames stayed at 696. Publisher
ingress had no sequence gaps. Once the receiver estimate expired, the
camera went from about 25 kbps to 1.7 Mbps. The server's TLS send queue
grew beyond 350 KB. A TURN write blocked for 1.407 seconds and the kernel
reported UDP receive buffer drops before the SFU started withholding
packets. The resulting retransmissions competed with new frames.

WebKit was sending positive single-SSRC estimates below 32 kbps. The
previous filter ignored those reports for long enough to release the
encoder cap. The [feedback fix](WebRTC-Cluster-Forwarding.md) keeps the
estimate current at the existing floor. The instrumented trial counted
651 such reports and passed 60 playback checks. The SFU harness also
replays 9,130 and 17,916 bps from two viewers, then verifies that a higher
estimate restores the shared camera rate.

The release build without instrumentation repeated the public matrix
with a 640×480, 30 fps camera and 48 kHz microphone in Chrome 159.
All 12 profiles passed under the same impairment. The UDP, TCP and TLS
queues dropped 25, 6 and 219 packets respectively. WebKit 26.5 over native
TURN/TLS on TCP 443 completed 60 checks in 300 seconds and decoded 2,829
frames. It reported two lost video packets and zero lost audio packets.
The final video was 320×240. All 14 sessions settled and 39,036,132 relay
bytes reconciled by account. This qualifies sustained playback on this
path, without guaranteeing the original resolution or frame rate.

The unshaped control passed the same 12 profiles. WebKit decoded 8,000
frames in 300 seconds across 60 checks, reporting three lost video packets
and zero lost audio packets. All 14 sessions settled with 129,483,619 relay
bytes reconciled. Neither hardware run retained screenshots or recordings.
Native Safari 18.4 also passed the separate synthetic TURN/TLS playback
and reconnect check with all three sessions settled. Android was unavailable
for this rerun. The earlier Samsung result applies to the previous build.

### Public native TURN capacity on c2cb9638

One Mac running the Pion load generator connected over public HTTPS/WSS
to a disposable e2-standard-4 in us-central1-a running Debian 12, SQLite
and Daptin's native UDP TURN. The two workloads ran consecutively. Both
used one publisher, a 10,420-byte VP8 keyframe at 10 fps, Opus silence
and the 128-port pool described in [Phase 9E](#phase-9e-capacity-and-failure-drills).

| Viewers | Measured seconds | Checks | Subscriptions | Relay ports | Admission p95 | Mean server cores | Peak server RSS |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 32 | 1,800.55 | 1,372 | 64 | 33 | 6.10 s | 1.04 | 434 MiB |
| 64 | 1,800.78 | 1,279 | 128 | 65 | 6.61 s | 1.82 | 605 MiB |

Every peer remained connected at the final sample and nominated a distinct
UDP relay on the stage's public address. All 98 sessions completed billing
and reconciled 23,347,041,445 relay bytes. The largest intervals between
samples were 3.28 and 3.35 seconds, including remote statistics collection.
Every check required advancing audio and video and receiver reports no more
than three seconds old. These results cover synthetic UDP fan-out on this
network. Browser decoding, TCP/TLS capacity and multi-hour endurance need
separate measurements.
