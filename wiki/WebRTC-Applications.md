# Build and operate WebRTC applications

Daptin supplies HTTPS signaling, a Pion SFU, native TURN, resource permissions,
actions, metering and media workflows in one runtime. Your application defines
who may join, publish, watch, capture, infer or invoke a command. The browser
examples are working reference clients; application recipes below compose the
existing protocols and actions rather than install a second backend.

## Deploy a complete server

Use the normal Daptin database, storage, identity and administrator setup. For a
single public node, give it a stable public IP and a DNS hostname. On GCP a VM
behind 1:1 NAT needs both its public and private address in `advertised_ips`.
Keep the database and Olric cluster ports private. Multiple nodes retain the
[room ownership and fencing contract](WebRTC-Cluster-Forwarding.md).

1. Enable HTTPS using [Daptin certificates](TLS-Certificates.md). The existing
   `certificate.generate_acme_certificate` action can issue a trusted certificate
   when DNS and public HTTP port 80 reach Daptin's challenge handler. Configure
   `hostname` and `enable_https`, and select your HTTP/HTTPS listener ports at
   startup. A trusted HTTPS origin is required for browser camera/screen capture
   outside localhost. TURNS also needs a trusted certificate for its hostname.
2. Create an encrypted `credential` through the normal resource API, with
   `content` containing `{"turn_secret":"RANDOM_SECRET_AT_LEAST_32_BYTES"}`.
   The application never reads this secret. Store the credential's reference.
3. As administrator, POST the following JSON to `/_config/backend/rtc.config`,
   POST `true` to `/_config/backend/rtc.enabled`. Settings apply automatically.
   Replace all example addresses and references:

   ```json
   {
     "udp_address":"0.0.0.0:7882",
     "advertised_ips":["203.0.113.10","10.0.0.2"],
     "session_seconds":600,
     "setup_seconds":30,
     "max_sessions":64,
     "max_bytes":268435456,
     "egress_bps":100000000,
     "origins":["https://rtc.example.com"],
     "turn":{
       "public_ip":"203.0.113.10",
       "hostname":"rtc.example.com",
       "listen":"0.0.0.0:3478",
       "tls_listen":"0.0.0.0:5349",
       "min_port":49160,
       "max_port":49415,
       "credential_id":"CREDENTIAL_REFERENCE",
       "peers":["203.0.113.10/32","10.0.0.2/32"]
     }
   }
   ```

   `public_ip` and `hostname` are persisted backend settings. `hostname` is
   required when `tls_listen` is enabled; its certificate comes from Daptin's
   existing certificate manager. Provision the certificate through its normal
   actions before enabling TLS. Saving settings applies changes through the local
   RTC lifecycle; listener and policy changes drain this node's admitted calls. No TURN environment variables or SSH access are
   required. A Config API administrator can read back the same JSON with
   `GET /_config/backend/rtc.config`.

   For shared-database clusters, each node saves its own `endpoint` and optional
   TURN address in `/_config/backend/rtc.node.<OLRIC_MEMBER>`. Daptin advertises
   that node through Olric; peers maintain no endpoint or node-key map. All RTC
   settings support node overrides and automatic application. New TURN allocations
   and handshakes use the new addresses/certificate; existing connections remain. The
   [cluster setup guide](WebRTC-Cluster-Forwarding.md) defines the per-node JSON,
   advertisement lifecycle and harness commands. All settings use the Config API.

   `turn` is optional. Its secret, bind addresses and allowed peer CIDRs are
   backend configuration. Unknown settings and invalid bounds retain the last working runtime during refresh and reject startup.
   `listen` enables TURN client access over UDP and TCP; `tls_listen` adds TLS.
   All three transports allocate UDP relay sockets. This profile does not offer
   RFC 6062 TCP peer allocations. A node bounds each admitted session to four
   relay sockets and bounds accepted control connections by `max_sessions × 4`.
4. Permit the selected HTTPS port, UDP 7882, UDP/TCP 3478, TCP 5349 and the
   configured **UDP relay port range** through both cloud and host firewalls.
   Relay ports must be reachable at the advertised public IP. Size the pool for
   concurrent allocations; reaching its bound prevents new relay candidates. Allow the server's
   own public/private addresses as peers for SFU traffic. P2P relay needs explicit
   CIDRs covering its permitted remote endpoints; the SFU-only example does not
   authorize arbitrary Internet or private-network destinations. TLS on 5349 is
   not proof that a network allowing only TCP 443 can connect: choose a reachable
   port/address allocation for that deployment.
5. Serve `examples/webrtc` through Daptin itself. An isolated demo server can use
   the existing `-dashboard /absolute/path/to/examples/webrtc` option. A product
   normally deploys its client through a permissioned [static subsite](Subsites.md)
   and [cloud store](Cloud-Storage.md). For a different client origin, configure
   both normal HTTP CORS and RTC `origins`; they protect different transports.

No coturn or separate signaling server is required for this native profile.
Daptin opens and drains its TURN listeners with the RTC runtime; configuration
does not install an operating-system service. Optional external STUN/TURN entries
remain available under [native WebRTC](WebRTC.md).

Native TURN credentials are issued only with an admitted session and expire with
it. Allocation and traffic use that session's account, current permission lease,
room generation and combined byte ceiling. Closing/revoking the session or losing
coordination stops its relays. TURN is not an anonymous general relay endpoint.
The TURN adapter forwards encrypted datagrams. SFU media encryption terminates
at Daptin so authorized server processing can use it; direct P2P endpoints hold
their own transport keys.

## Configure the application team

Use normal `user_account` ↔ `usergroup` relationships for membership and ordinary
resource/group grants for access. Grant the required `world` table permissions
and named action Execute permissions separately. Start with
[room/publication permissions](WebRTC.md#resources-permissions-and-actions);
source capture, job operations, model inference, channel invocation and file
storage each retain their own checks. A room invitation is not an access grant.

For a meeting, the creator needs room Create, room join Execute and session
Create. A publisher also needs publication Create/Execute and the appropriate
session/room Refer rights. A viewer needs subscription Create, session Refer,
stream Peek/Read/Refer and room access. Grant the room's team group
Peek/Read/Refer/Execute and publications Peek/Read/Refer. Grant stream Execute
separately to people allowed to capture or process it. Avoid broad guest grants.
The reference client's team field adds relationship grants only when its signed-in
account already has permission to share that resource; it cannot add membership
or grant table/action rights.

Configure `api_plan`, `api_member` and hard `api_quota` limits through the generic
[metering workflow](API-Metering.md). Native relay adds `rtc_relay_bytes` to the
same session reservation and terminal usage record. Session `relay_bytes` is a
backend checkpoint. `max_bytes` bounds accepted media/DataChannel payload plus
relayed datagram payload, shared across both directions; Outer TURN/STUN control framing and
IP/TCP headers are excluded. Relayed datagrams retain their inner encrypted
media and connectivity payloads. A relayed SFU packet contributes once to the relay
measure and once to the applicable media measure when processed by the SFU.
These are distinct work measures, not two wire-bandwidth estimates.

Admission reserves the configured maximum for each applicable measure; a hard
relay quota can therefore deny a join even if the client might later choose a
direct route. Completion settles observed usage under the admitted account and
releases unused reservation. Native P2P relay is metered too, while direct P2P
payload remains opaque. Operational limits and Olric leases do not replace
customer quotas.

## Provision a first call

For a repeatable local check run this from the repository root with Go, Python 3
and FFmpeg installed. The [shared fixture](../scripts/testing/GO_TESTS.md) creates
and stops a disposable SQLite server. No external accounts or cloud access are
required.

```bash
DAPTIN_REAL_E2E=1 go test -v ./cmd/daptin -count=1 \
  -run '^TestRTCFirstCallAndProvisioningRealE2E$'
```

The test creates a private TURN credential, applies a loopback node override,
checks grants through the public API and forces both Go peers through native UDP
TURN. Look for the `first-call` JSON line and a passing test. Audio and video
each need increasing packet and receiver report counts. The test also denies
an unrelated caller and a viewer publication, checks for unwanted side effects,
and verifies both usage owners and session closure. For HTTPS, real browser
decoding and firewall acceptance use [browser qualification](WebRTC-Qualification.md).

### Apply the same grants on your installation

Use a direct node URL in `DAPTIN_URL` and an administrator sign-in token in
`DAPTIN_TOKEN`. Complete the server setup above. Create **two dedicated groups**
and add the intended accounts using the ordinary
[usergroup relationships](Permissions.md). Keep the presenter and viewer group
references in `PRESENTERS` and `VIEWERS`. Every member inherits the grants.
Existing grants and other memberships remain effective.

```bash
harness=examples/webrtc/media_harness.py
python3 "$harness" config --check
python3 "$harness" provision presenter "$PRESENTERS"
python3 "$harness" provision viewer "$VIEWERS"
# Review the group names and proposed permissions before applying.
python3 "$harness" provision presenter "$PRESENTERS" --apply
python3 "$harness" provision viewer "$VIEWERS" --apply
```

`config --check` succeeds only for an enabled, ready runtime with a matching
applied revision on the selected node. It prints status without saved settings.
Use [node configuration](WebRTC-Cluster-Forwarding.md) to diagnose a failure.

The presenter can create a room, join, publish and close. The viewer can join,
subscribe, adjust quality, unsubscribe and close. These are additive examples
for a one-way presentation. They do not grant group administration, model use
or general recording rights. Use fresh sign-ins after membership changes.

Have the presenter create an enabled room and publish audio and video. Leave
the browser's team field blank for this flow. An administrator can grant access
to the specific room and public stream references using the following commands.
Use the reference IDs from the room and publication action receipts or the
corresponding JSON:API records. A room can be shared before publishing by
omitting both stream options.

```bash
python3 "$harness" provision viewer "$VIEWERS" --room "$ROOM" \
  --stream "$AUDIO" --stream "$VIDEO"
python3 "$harness" provision viewer "$VIEWERS" --room "$ROOM" \
  --stream "$AUDIO" --stream "$VIDEO" --apply
```

The viewer can now join and subscribe. Share new publication IDs explicitly
after republishing. The harness pages through metadata and reads each parent's
group grants. An empty `changes` object means no additions are needed. An
existing grant missing required bits needs manual review. Each relationship
POST commits independently. After an interrupted run, preview again and apply
only the remaining additions. No grant is removed or replaced.

## End-user journey

Open `applications.html` to choose a reference client. Every client offers the
ordinary Daptin sign-in action and keeps its token in memory. When served by
Daptin it defaults to the same API origin; change the API URL only for a
separately configured deployment.

For a first meeting, sign in, open Team sharing setup and enter the authorized
usergroup reference, create an enabled room, choose camera/microphone or screen,
and join. The browser prompts for capture consent. Copy the room invitation to a
teammate. They sign in, join without capture if desired, refresh permitted streams
and subscribe to audio/video. Audio controls require a user playback gesture on
browsers that block autoplay. Mute/unmute and subscription bitrate controls invoke
normal actions. Leave closes the session and stops capture tracks. Reconnect uses
a fresh admission; a disconnected session is not silently resumed.

The meeting reference client uses `bundlePolicy: "max-bundle"` so its reserved
receive slots share one ICE/DTLS transport and a bounded relay allocation set.
Use the same bundled transport profile in derived SFU clients.

Connection details show selected ICE candidate type, relay protocol where exposed,
RTT, inbound packets/loss/jitter and decoded frames. To diagnose a firewall,
explicitly try TURN-only UDP, TCP and TLS. That selector filters only server-issued
ICE URLs; it changes neither backend routing policy nor permission.

## Meeting recipe

Use this for a meeting where either person can publish and subscribe. Start
with [the first-call setup](#provision-a-first-call), a fresh group for the host
and another for the invited peer. Give each account membership in its own group.
Use the administrator's shell for the grants and separate browser profiles for
the two users. Preview each command without `--apply` before granting access.

```bash
harness=examples/webrtc/media_harness.py
python3 "$harness" provision participant "$HOST_GROUP" --apply
python3 "$harness" provision participant "$PEER_GROUP" --apply
```

1. The host signs in to [the meeting client](../examples/webrtc/index.html),
   leaves the team field blank, creates an enabled room, selects camera and
   microphone, and joins. Copy the room invitation. The link contains only
   the room reference. Copy the audio and video IDs from the streams list.
2. The administrator shares the room and the two publications with the peer.
   A participant can mute, unmute and unpublish their own sources. Sharing a
   publication gives the receiving group Peek, Read and Refer. It grants no
   control over someone else's camera.

```bash
python3 "$harness" provision participant "$PEER_GROUP" --room "$ROOM" \
  --stream "$AUDIO" --stream "$VIDEO" --apply
```

3. The peer opens the invitation, signs in, joins and subscribes to both
   sources. Start audio playback if the browser requests a gesture. Choose
   **Publish screen** and select a window. Give the new stream ID to the
   administrator.

```bash
python3 "$harness" provision participant "$HOST_GROUP" --room "$ROOM" \
  --stream "$SCREEN" --apply
```

4. The host refreshes the list and subscribes to the screen. Leaving stops
   capture. After disconnection, join again and resubscribe. Share newly
   published stream IDs separately.
5. To withdraw the peer group's room grant, remove just that relationship.
   With no other effective grant, the active peer loses access and the same
   invitation cannot admit them again. Remove obsolete stream grants separately
   if their metadata must also be private.

```bash
curl --fail -X DELETE "$DAPTIN_URL/api/rtc_room/$ROOM/relationships/usergroup_id" \
  -H "Authorization: Bearer $DAPTIN_TOKEN" -H 'Content-Type: application/json' \
  --data '{"data":[{"type":"usergroup","id":"'"$PEER_GROUP"'"}]}'
```

Keep new outgoing tracks on dedicated send-only transceivers and reserve
receive-only slots for SFU subscriptions. The example can publish a screen after
subscribing without reusing an active receive slot.

## Webinar recipe

1. Provision separate `presenter` and `viewer` groups as in the first-call
   example. The presenter signs in to [the broadcast client](../examples/webrtc/broadcast.html),
   chooses **Create webinar room** and **Publish camera**, and accepts the capture
   prompt. The browser posts a WHIP offer. It looks up the video publication
   belonging to the admitted session and displays its ID and **Viewer link**.
2. Share the room and video ID with the intended audience. A room grant alone
   leaves the video private. Each group member gets their own metered admission.

```bash
python3 "$harness" provision viewer "$VIEWERS" --room "$ROOM" --stream "$VIDEO"
python3 "$harness" provision viewer "$VIEWERS" --room "$ROOM" --stream "$VIDEO" --apply
```

3. Copy the viewer link address and send it to authorized viewers. Each viewer
   signs in and chooses **Watch video**. The link carries only the video reference.
   For a separately hosted client, set the API URL after opening the link.
   This WHEP example plays **video only**. For audio as well, grant the audio
   publication and subscribe to both through the meeting client.
4. Close the viewer and presenter sessions. A subsequent broadcast has new
   stream IDs and needs its own grants. Recording and transcription require
   separate configuration and rights. See [WHIP and WHEP](WebRTC-Recording-Broadcast.md#whip-ingestion-and-whep-playback)
   for HTTP details and the standalone Go client.

### Verify both recipes

Use a local Playwright module with Chromium installed, Node.js, Python 3 and Go.
The shared test fixture creates an isolated server and four accounts. It never
needs a staging administrator token or physical-device access.

```bash
DAPTIN_REAL_E2E=1 \
DAPTIN_E2E_PLAYWRIGHT_MODULE=/absolute/path/to/node_modules/playwright \
go test -v ./cmd/daptin -count=1 -run '^TestRTCMeetingAndWebinarRecipesRealE2E$'
```

The [browser harness](../scripts/testing/webrtc-recipes.cjs) exercises the hosted
pages with synthetic camera, microphone and canvas display input. It verifies
decoded video and audio packet progress, reverse screen playback, fresh admission,
revocation and WHEP denial before sharing. The Go fixture checks ownership and
settlement for five admissions. The JSON test log contains session references
and playback samples. Native screen pickers, physical devices, public TURN
and multi-viewer capacity have separate [qualification requirements](WebRTC-Qualification.md).

## Visual inspection and remote application testing

Use a live video publication to test a visible state change. Here a red panel
needs review. An inspector captures the evidence, a separate operator
acknowledges the panel, and the inspector verifies that it turns green. For
read-only inspection of an existing VP8 screen or [RTP camera](WebRTC-Peers-Sources.md),
skip the panel and command steps and use that publication's reference.

### Prepare the application

1. Complete [first-call setup](#provision-a-first-call). Serve the example
   directory over HTTPS or localhost. Install the optional
   [panel schema](../examples/webrtc/schema_inspection_panel.yaml) in Daptin's
   schema directory for startup synchronization. It defines one application
   resource and an instance action that changes a pending panel to acknowledged.
2. Follow [media configuration](Media-Workflows.md#configure-models-and-storage).
   Configure a vision-capable chat model and a decision model through the LLM
   gateway. Merge these fields into backend `media.config`, using your model
   names, and restart for schema and media configuration changes.

   ```json
   {
     "vision_model": "panel-eye",
     "decision_model": "panel-review",
     "questions": {"review": {"type": "noul", "instructions": "Is the panel red?"}}
   }
   ```

3. As administrator, create a fresh panel. Save the response's `data.id` as
   `PANEL`. Use separate dedicated usergroups for inspector and operator.

   ```bash
   curl -fsS "$DAPTIN_URL/api/inspection_panel" \
     -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' \
     -d '{"data":{"type":"inspection_panel","attributes":{"name":"Review","indicator":"pending"}}}'
   ```

4. Apply the presenter profile to the inspector group with the
   [provisioning harness](#apply-the-same-grants-on-your-installation).
   Use normal [group relationships](Permissions.md) for these additional
   grants. Review existing grants first. In particular remove GuestExecute on
   each restricted model and action, preserving owner access. Removing a group
   grant alone leaves independent grants effective.

| Resource | Inspector | Operator |
|---|---|---|
| Published video | Owner with Peek, Read, Refer, Execute | None required |
| `media_job` table | Peek, Read, Create, Execute | None |
| `rtc_stream.snapshot` and `rtc_stream.observe` action rows | Execute | None |
| Each configured `llm_model` row | Execute | None |
| `inspection_panel` table and selected row | Peek, Read, Execute | Peek, Read, Execute, Update |
| `inspection_panel.acknowledge` action row | None | Execute |

For example, to add a missing Execute grant on one restricted model, use
its public reference and the inspector group's reference. Repeat for the other
model. Check existing group permissions before changing them.

```bash
curl -fsS "$DAPTIN_URL/api/llm_model/$MODEL/relationships/usergroup_id" \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' \
  -d "{\"data\":[{\"type\":\"usergroup\",\"id\":\"$INSPECTORS\",\"attributes\":{\"permission\":524288}}]}"
```

The inspector can read the panel but cannot execute its command. The operator
has ordinary row update rights, including through CRUD. This example tests
independent authorization, with human review outside the action. It does
not enforce a mandatory model verdict or give the model device input access.

### Verify a change

1. Sign in as the inspector at [inspection.html](../examples/webrtc/inspection.html).
   Enter the panel reference and select **Show panel**. Wait for the red
   **Review required** view before sharing. In a second tab sign in to
   [the meeting client](../examples/webrtc/index.html), create an enabled
   room, check **Share screen**, choose **Join** and share only the panel tab.
   Keep both tabs open. Choose **Refresh permitted streams** and set `STREAM`
   to the published video reference. Use VP8 at up to 2560 × 1440.
2. Run the harness with the inspector's `DAPTIN_TOKEN` and the session owner's
   node URL in `DAPTIN_URL`. Save the output's `reference_id` as `BEFORE_JOB`.

   ```bash
   python3 examples/webrtc/media_harness.py inspect "$STREAM" run-42-before \
     --question review --min-noul 0.9
   ```

3. Sign in as the inspector at [evidence.html](../examples/webrtc/evidence.html),
   enter `BEFORE_JOB` under **Job reference** and select **Follow existing job**
   to review the captured image without another inference.
   Calling the following action with the inspector token
   should return HTTP 403 and leave the panel red. After approval, use the
   operator's token to invoke it. Wait for green **Acknowledged**.

   ```bash
   curl -fsS "$DAPTIN_URL/action/inspection_panel/acknowledge" \
     -H "Authorization: Bearer $OPERATOR_TOKEN" -H 'Content-Type: application/json' \
     -d "{\"attributes\":{\"inspection_panel_id\":\"$PANEL\"}}"
   ```

4. With the inspector token, assert a newer frame and the inverse decision.

   ```bash
   python3 examples/webrtc/media_harness.py inspect "$STREAM" run-42-after \
     --question review --max-noul 0.1 --after "$BEFORE_JOB"
   ```

   Compare the JPEG digests and confirm the stored panel state. A newer image
   alone cannot establish what caused a change. Reuse each request ID for
   retries, then use new IDs for a new test. Select **Leave**, close the panel
   tab, remove temporary grants and retain private jobs according to policy.

### Run the automated inspection

Use the same tools as the meeting recipe. The isolated fixture publishes the
panel canvas from Chromium through WebRTC. A deterministic gateway fixture
decodes the actual JPEG and scores its color. No desktop access or external
provider is needed.

```bash
DAPTIN_REAL_E2E=1 \
DAPTIN_E2E_PLAYWRIGHT_MODULE=/absolute/path/to/node_modules/playwright \
go test -v ./cmd/daptin -count=1 -run '^TestRTCVisualInspectionAndControlRealE2E$'
```

Look for the `visual inspection` JSON line and a passing test. It checks
replay, stale evidence, denied control, private job access, decision model
revocation and plain snapshot access. The inspector settles one session,
three media jobs, two vision requests and two decisions.

## Automatic video transcription and live captions

Use the same speech model to review a short uploaded video and caption a live
Opus publication. Each produces a separate private `media_job`. A meeting
invitation does not share either job.

### Set up a dedicated application

1. Start with a new installation or an isolated test environment. Install FFmpeg
   on the server. Create a private [cloud store](Cloud-Storage.md) called
   `media-uploads`. Synchronize the [example document schema](../examples/webrtc/schema_media_upload.yaml)
   at startup. It binds `document_content` to the store's `media` directory
   and gives the document owner CRUD and Execute rights. On an existing
   installation review the current document binding and default permissions
   before changing them. This setting affects new documents across the table.
2. Configure an `audio_transcription` deployment with its backend credential
   in the [LLM gateway](LLM-Providers.md). Merge
   `{"transcription_model":"speech"}` into backend `media.config`, replacing
   `speech` with the public model name. Keep unrelated settings intact.
3. Create a dedicated account and group. For live media, follow the
   [presenter setup](#apply-the-same-grants-on-your-installation). File-only
   applications can leave RTC disabled. Use these additional [grants](Permissions.md).

| Resource | Application group access |
|---|---|
| `document` and `media_job` tables | Peek, Read, Create, Execute |
| `document.transcribe`, `rtc_stream.captions`, `media_job.cancel` action rows | Execute on the operations in use |
| Selected `llm_model` | Execute. Remove unintended guest grants. |
| Document or audio publication | Owner with Peek, Read, Refer, Execute |

4. Install the [automatic upload exchange](Media-Workflows.md#automatic-upload-transcription)
   and restart to activate the exchange and media settings. For this recipe use
   the same non-admin account for upload, `as_user_id` and review. The exchange
   account owns the job and pays for inference. In a multi-user application
   a separate processing account needs its own source grants and a deliberate
   result-sharing workflow. The example exchange matches every document create.
   Scope it before mixing unrelated documents into this application.

### Upload and verify

Sign in at [Media evidence](../examples/webrtc/evidence.html). Choose an
approved WebM or MP4 with one audio track, at most 16 MiB and 60 seconds.
Choose **Upload and follow** once. Save the document and job references.
The browser uploads through JSON:API and waits for the exchange. A successful
job displays the transcript. **Find transcript** resumes by document
reference. If several jobs exist, use **Follow existing job** with the
specific job reference. Check the exchange, model and source grants if no
job appears. Uploading again creates a different document.

For a read-only harness check, set `DAPTIN_URL` to your server and
`DAPTIN_TOKEN` to the reviewing account's token. Use a known phrase from
the approved test clip.

```bash
python3 examples/webrtc/media_harness.py transcript "$DOCUMENT_ID" --contains 'weekly briefing'
```

The command verifies the final text and source version and prints a summary
without transcript text. It never submits a transcription. For a live-provider
evaluation, first configure a dedicated [metered plan](API-Metering.md)
and active membership, limit `media_jobs` to one for the test window and
set a provider-side spending cap. Use a short consented clip and check the
account's `api_usage` after the run. A job limit alone cannot bound provider
charges, particularly when delivery retries are possible.

### Caption a live meeting

Sign in to the [meeting client](../examples/webrtc/index.html) as the presenter,
create an enabled room and join with camera and microphone. After obtaining
consent, choose **Refresh permitted streams**, then **Start captions** on the
audio row. Copy the job reference from the log. A separate harness can read
the same job while the meeting continues.

```bash
python3 examples/webrtc/media_harness.py follow "$JOB_ID" --segments 1
# Set CURSOR to result.cursor from the last successful report.
python3 examples/webrtc/media_harness.py follow "$JOB_ID" --after-sequence "$CURSOR" --segments 1
```

Five-second intervals can have gaps. A committed gap advances the cursor
without inventing speech. Use **Stop captions** and **Leave**. Review history
by job reference, remove temporary grants and apply the application's retention
policy to both jobs and source documents. See [caption limits and recovery](Media-Workflows.md#live-captions-and-reconnects).

### Verify media intelligence locally

Use Go, FFmpeg, Python 3, Node.js and Playwright with Chromium installed.

```bash
DAPTIN_REAL_E2E=1 \
DAPTIN_E2E_PLAYWRIGHT_MODULE=/absolute/path/to/node_modules/playwright \
go test -v ./cmd/daptin -count=1 -run '^TestRTCMediaIntelligenceRealE2E$'
```

The disposable server receives a generated video and real browser RTP with
synthetic audio. A deterministic provider checks extracted WAV payloads.
The test pauses audio, observes a gap, resumes at the next sequence, cancels
and reads retained history. The `media intelligence` report uses references
and sequence numbers. Real speech recognition accuracy requires a separate
approved clip and provider evaluation.

## File review, application commands and direct exchange

Use a shared document for a file that should survive the call. Send a second
file over a direct connection when the endpoints should handle its contents.
The review note is a field on the document. Readers can see the latest saved
note without joining a room. Concurrent updates use ordinary document update
semantics.

### Prepare the review

1. Complete [server setup](#deploy-a-complete-server). On a fresh application,
   synchronize [schema_review.yaml](../examples/webrtc/schema_review.yaml) at
   startup. Create a private [cloud store](Cloud-Storage.md) named `review-files`
   and restart to activate the file binding. The example uses the `reviews`
   directory and owner-only document defaults. If your application already
   binds `document_content`, keep its store and permissions and merge just
   the new column and action. The media upload and review examples specify
   different bindings for the same column.
2. As administrator, create two enabled `rtc_room` rows, **File review** and
   **Direct handoff**. Save their references as `ROOM` and `DIRECT`. Add only
   the direct room to [backend P2P configuration](WebRTC-Peers-Sources.md#select-p2p-rooms-on-the-backend)
   and wait for the configuration to apply before joining.
3. Create a document with a small initial attachment. Keep its `data.id` as
   `DOC`. Look up the `action` row for `document.set_review_note` by its
   `world_id` and `action_name` and keep that row's reference as `ACTION`.

```json
{
  "data": {
    "type": "document",
    "attributes": {
      "document_name": "review",
      "document_path": "",
      "document_extension": "txt",
      "mime_type": "text/plain",
      "review_note": "Pending",
      "document_content": [
        {"name":"seed.txt","type":"text/plain","file":"data:text/plain;base64,c2VlZA=="}
      ]
    }
  }
}
```

Create two [channel records](WebRTC-DataChannels.md#configure-a-channel) by
posting the following attributes separately to `/api/rtc_chan` inside
`{"data":{"type":"rtc_chan","attributes":{...}}}`. Substitute the references
and save the returned IDs as `FILES` and `COMMAND`. Keep channel configuration
under administrator control.

```json
{"name":"Review attachment","rtc_room_id":"ROOM","kind":"file","ordered":true,"enable":true,"document_id":"DOC"}
```

```json
{"name":"Review note","rtc_room_id":"ROOM","kind":"action","ordered":true,"enable":true,"action_id":"ACTION","attributes":"{\"document_id\":\"DOC\"}"}
```

### Provision the accounts

Use separate dedicated groups for authors, reviewers and readers. Add both
the author and reviewer to a fourth group for the direct exchange. Use the
administrator's `DAPTIN_TOKEN` and direct node `DAPTIN_URL` to preview each
grant. Check the group name and changes, then repeat each command with
`--apply`. Existing incomplete grants require manual review.

```bash
h=examples/webrtc/media_harness.py
python3 "$h" provision data "$AUTHORS" --room "$ROOM" --channel "$FILES" --channel "$COMMAND"
python3 "$h" provision data "$REVIEWERS" --room "$ROOM" --channel "$COMMAND"
python3 "$h" provision peer "$PEERS" --room "$DIRECT"
```

The `data` profile grants the session, binding and transfer operations and the
specified room and channels. The `peer` profile enables session sharing,
consent and disconnect. Neither grants the application action or document
rights. Configure these [independent grants](Permissions.md) as well.

| Resource | Grants |
|---|---|
| Document table and selected document | Authors and reviewers get Peek, Read, Update, Refer and Execute. Readers get Peek and Read only. |
| `document.set_review_note` action | Reviewers get Execute. Remove unintended guest or other grants. |
| Selected peer usergroup row | Each endpoint needs Refer on the group it selects for metadata sharing. The harness supplies table Refer. Only intended peers should belong to this group. |

The author can bind the command channel but cannot invoke the review action.
Both writers have ordinary document Update rights, so they can also edit
through CRUD. Use separate resources for independently protected fields.
Sharing a document or sending a room reference grants no room access.

### Exchange and review

1. Sign in as the author at [DataChannels](../examples/webrtc/data.html).
   Enter `ROOM` and `FILES`, connect and send a small text file. Wait for
   **Verified transfer** with the transfer reference, size and SHA-256.
   Disconnect. A document-bound channel stores verified bytes on that
   document. Other channel participants do not receive a broadcast copy.
2. The reviewer can retrieve the attachment with the ordinary asset API.
   Use the exact original filename after the transfer reference. For a file
   named `review.txt`, the path is
   `/asset/document/DOC/document_content?file=TRANSFER-review.txt`.
   The sender's private `rtc_file` receipt remains separately protected.
3. Sign in as the reviewer, connect to `ROOM` and `COMMAND` and send
   `{"note":"Reviewed"}`. Wait for `result`. A caller-supplied `document_id`
   or an unauthorized action returns `error`. Open **Shared document review**,
   enter `DOC` and choose **Read review note**. A reader can do this without
   connecting. Disconnect when finished.

For automation use the same two accounts in separate shells. Set the relevant
user token in each shell. The Go harness joins and binds its own session.

```bash
# Author
go run ./examples/webrtc/harness -room "$ROOM" -channel "$FILES" -mode send-file -file ./review.txt
# Reviewer
go run ./examples/webrtc/harness -room "$ROOM" -channel "$COMMAND" -mode action -attributes '{"note":"Reviewed"}'
```

### Exchange directly with mutual consent

Both users open [Direct peer file exchange](../examples/webrtc/peer.html),
sign in separately, enter `DIRECT` and `PEERS` and choose **Join and share
session reference**. Exchange only the displayed session references. Confirm
the intended peer out of band, enter their reference and select **Consent to
this peer** on both sides. One consent leaves sending disabled. After the
direct channel opens, send a file of 1 byte to 4 MiB. The receiver verifies
the bytes before showing a download link. The sender checks the returned
size and digest. A matching receipt cannot prove the recipient kept a copy.

Choose **Leave** on both endpoints. Remove temporary grants and clean up the
review document under your retention policy. Daptin meters direct signaling
and cannot inspect or stop an already established peer payload path. See
[the two-process peer harness](WebRTC-Peers-Sources.md#direct-signaling-and-peer-applications)
for terminal use and revocation limits.

### Verify collaboration locally

With Go, Python 3, Node.js and Playwright with Chromium installed, run the
isolated browser recipe and the existing Go transport harnesses.

```bash
DAPTIN_REAL_E2E=1 \
DAPTIN_E2E_PLAYWRIGHT_MODULE=/absolute/path/to/node_modules/playwright \
go test -v ./cmd/daptin -count=1 \
  -run '^TestRTC(Collaboration|ApplicationDataFilesAndHarness|DirectConsentFileHarnessAndMetering)RealE2E$'
```

The `collaboration` report contains the document and transfer references,
byte count and digests. Check that only the server transfer created a file
receipt. The three channel sessions, two signaling sessions and file bytes
settle under their respective accounts.

## Application scenarios

| Outcome | Native pieces and user workflow | Additional setup or boundary |
|---|---|---|
| Calls, consultation, remote teaching | Room + camera/mic/screen publications + selective subscriptions; `index.html` | Opus/VP8 SFU profile; no server audio mixing or arbitrary codec transcoding |
| Webinar/live presentation | One publisher, many authorized subscriptions; WHIP ingest and WHEP single-stream viewing in `broadcast.html` | Use measured fan-out limits; WHEP is not a mixed conference feed |
| Inspection with decision evidence | `rtc_stream.snapshot` or `observe`; follow private `media_job` from `evidence.html` | Vision/decision models and source Execute are independent entitlements; decision results do not authorize a later device action |
| Live captions | Audio publication → `rtc_stream.captions`; follow committed sequences and gaps | Configure transcription model and FFmpeg; bounded segments, no invented speaker identity |
| Uploaded video transcription | Upload to configured `document.document_content`, invoke `document.transcribe`, poll job | No RTC listener required; configured cloud-store file column and model access; an ordinary [upload exchange](Media-Workflows.md#automatic-upload-transcription) can invoke it automatically |
| Short review recording | Explicit consent → `rtc_session.record` → stop/finalize → permissioned artifact | Backend opt-in, one Opus + VP8 pair, WebM, at most 20 seconds; no continuous archive/mixing |
| Chat, telemetry, shared controls | Configured `rtc_chan` room/action channel + `rtc_session.bind`; `data.html` | Backend fixes reliability/action/subject; downstream command permissions still apply |
| Server file delivery | File channel + ordinary documents/file columns + verified transfer receipts | Configured destination, file limits, resource permissions and quota |
| Direct peer file exchange | P2P room, mutual consent, `peer.html` or Go peer/file harness | Endpoint verification/backpressure; server revocation cannot terminate a direct endpoint connection |
| Cameras and microphones | Backend-bound `rtc_src` RTP input → normal publications → watch/capture/process | Trusted private UDP input; no caller-selected remote fetch URL |
| Support desk | Ticket resource + room + chat/file channel + optional evidence job | Ticket/room relationships and escalation are product schema/actions |
| Scheduling and follow-up | CalDAV booking + mail invitation action + room reference; approved transcript to a document | Existing CalDAV/mail credentials, permissions and action definitions |
| Collaborative notes | Yjs document + WebRTC meeting + WebSocket resource events | Use each protocol's established document/resource permissions |
| IoT review and audit | Camera evidence → typed decision → review record → explicitly authorized command action; feeds/outbox expose permitted results | Keep human approval where product policy requires it; publish durable outcomes through resources |
| Remote application preview/testing | Screen publication + snapshots/observations + backend-bound action channel + assertion harness | Application supplies explicit permitted controls; no generic remote shell or device-input injection |
| Games and digital twins | Lossy room DataChannel for transient state + video/RTP publication + durable resource outcomes | Application owns state validation and simulation; transport access never grants a control action |
| Harness or agent | CLI submits the same action with stable request ID, waits for committed evidence, checks assertion, invokes next action | No agent required; no private worker entry point or special principal |

[Media Workflows](Media-Workflows.md), [DataChannels](WebRTC-DataChannels.md),
[recording/broadcast](WebRTC-Recording-Broadcast.md) and
[peers/sources](WebRTC-Peers-Sources.md) contain the canonical operation contracts.

A deterministic harness can run, for example:

```bash
export DAPTIN_URL=https://rtc.example.com
# Set DAPTIN_TOKEN from your normal sign-in result, without putting it in URLs.
python3 examples/webrtc/media_harness.py inspect "$STREAM_ID" inspection-42 --question review --min-noul 0.9
python3 examples/webrtc/media_harness.py run document transcribe "$DOCUMENT_ID" video-42 --contains expected
```

The harness prints committed results and exits unsuccessfully on failed jobs or
failed assertions. Tasks, GraphQL mutations and ordered action outcomes use the
same performers; provider configuration stays in the LLM gateway.

## Qualify your deployment

Run the browser matrix, a five-minute soak and the capacity harness described in
[WebRTC qualification](WebRTC-Qualification.md). Retain the raw evidence with the
server version, VM shape, database, workload, concurrency and selected network
path. Current-process CPU, RSS, heap, GC and goroutines are available through the
existing administrator-only `/statistics` endpoint; host metrics retain their
normal cache interval. Compare idle, ramp, steady state and post-close samples.
A passing workload is a measured deployment envelope, not a promised maximum
participant count. Physical camera/microphone, mobile Safari, IPv6, real network
impairment and screen-picker behavior need their own device/network acceptance.
