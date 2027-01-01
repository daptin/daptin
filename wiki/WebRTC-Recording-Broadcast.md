# Recording and broadcast interoperability

Recording and HTTP broadcast clients reuse Daptin's RTC resources, named
actions, persisted memberships, `PermissionInstance` checks, generic metering
and ordered runtime shutdown. Begin with [Native WebRTC](WebRTC.md) for rooms,
publication grants, network deployment, TURN and permitted origins.

## Recording is an explicit application operation

Recording is disabled by default. Merge `recording_seconds` into the existing
backend `media.config`, using a value from 1 through 20, then restart through
`world.restart_daptin`. Other media configuration values retain their normal
meaning. Only backend configuration chooses the FFmpeg executable and duration.

Configure the ordinary `media_job.artifact` file column with a cloud store:

```yaml
Tables:
  - TableName: media_job
    Columns:
      - Name: artifact
        ColumnType: file.*
        IsNullable: true
        IsForeignKey: true
        ForeignKeyData:
          DataSource: cloud_store
          Namespace: rtc-recordings
          KeyName: clips
```

Create the corresponding permissioned `cloud_store` resource through JSON:API,
with its existing local/object-store configuration and backend credentials.
Use normal schema installation and runtime restart to activate the column.
A missing artifact cache rejects recording before a sink starts.

A session must contain exactly one published audio stream and one published
video stream. The initial recording profile is **Opus + VP8 → WebM**, without
transcoding. Muted, ambiguous, missing or unsupported sources are rejected.
The operation is bound to the admitted publisher session; knowing its reference
or reading its metadata does not let another account impersonate its owner.

```http
POST /action/rtc_session/record
Authorization: Bearer JWT
Content-Type: application/json

{"attributes":{"rtc_session_id":"SESSION_REFERENCE","request_id":"review-clip-1"}}
```

The `media.job` receipt identifies the durable job. Processing uses the existing
exchange executor and its explicit `SWITCH_USER` to the admitted owner. Source
session access, each audio/video stream's Read/Execute/Refer permissions, job
Create/Execute, room access and recording-action Execute remain distinct.
Transient wrapper-action privileges do not authorize source capture. Applications
should expose recording consent clearly before invoking this action; joining a
room never starts recording.

Read `/api/media_job/JOB_REFERENCE` for `state`, `record_started`,
`record_seconds`, `record_bytes`, `stop_requested`, `result` and `artifact`.
The `audio_id` and `video_id` relationships freeze the selected publications.
They are normal relationships, not another membership or stream authority.

| Operation | Behavior |
|---|---|
| `media_job.stop` | Requests graceful finalization of accepted audio/video into a verified container |
| Configured duration reached | Finalizes automatically |
| `media_job.cancel` | Cancels and discards the partial artifact |
| Source/job permission revocation, source loss, packet gap or shutdown | Stops capture and publishes no artifact |
| Interrupted worker/node | Does not resume or splice a new interval into the old recording; submit a fresh request ID |

A stop is asynchronous. Poll until a terminal job state; stopping before any
complete samples may produce a failed job instead of an empty file. Source and
job permissions are refreshed during capture and before artifact publication.
Stop/cancel and progress use the resource layer's row locking and version checks.
No SQL transaction stays open while waiting for media or running FFmpeg.

The artifact is named `JOB_REFERENCE.webm` and is stored through the normal file
column lifecycle. On completion, use the ordinary authenticated asset API:

```http
GET /asset/media_job/JOB_REFERENCE/artifact?file=JOB_REFERENCE.webm
Authorization: Bearer JWT
```

The default job permissions allow its owner and administrators to read the
artifact and delete the job. Pending recordings must be stopped/cancelled before
deletion. Completed artifacts retain their own resource access context: later
source revocation does not erase an existing clip. Apply application retention
and the configured cloud-store deletion policy explicitly. Deleting metadata
does not promise storage-provider erasure beyond the existing file lifecycle.
Cloud-store transfer may finish asynchronously after the job's resource update;
use the normal asset API when availability matters.

Capture and generated WebM are each bounded to 4 MiB, with at most four media
workers and the existing per-publisher tap limits. Every incomplete/trailing
video frame is omitted; packet gaps, source-generation changes and corrupt
containers fail the clip rather than invent missing samples. Track timing uses
independent RTP clocks and observed arrival offsets. Result metadata reports
those timestamps and their uncertainty; it does not claim precise synchronized
capture time. This profile supports short clips, not continuous conference
recording, mixing, transcoding or crash-resumable archives.

## Recording usage and downstream workflows

`MeteringService` reserves `record_seconds` and `record_bytes` at admission and
completes/cancels the same reservation on terminalization. `record_bytes` measures
accepted RTP payload; output-container overhead is separate. Plans must admit
the configured duration and the 4 MiB capture ceiling; unused reservations are
released. Capture progress is checkpointed about once a second. If cancellation
wins or the process is lost, accounting uses observed durable progress rather
than inventing an unknown tail. The initiating active account owns usage, even
when execution is delivered by a backend exchange. Media-job and source RTC
usage retain their existing independent metrics.

The artifact is an ordinary permissioned file, so a harness can download it and
use existing application document/upload actions, then invoke
`document.transcribe` and the configured LLM gateway. Each resource, credential
and model retains its own permissions and metering. An application after-exchange
may react to a completed recording; it should filter on `operation == record`
and `state == completed`. There is no implicit provider call or automatic sharing
of the clip, transcript or decisions. See [Media Workflows](Media-Workflows.md)
for document transcription, typed decisions and bounded harness recipes.

## WHIP ingestion and WHEP playback

The HTTP adapter targets [WHIP, RFC 9725](https://www.rfc-editor.org/rfc/rfc9725.html)
and the client-offer profile of
[WHEP draft-ietf-wish-whep-05](https://datatracker.ietf.org/doc/html/draft-ietf-wish-whep-05).
WHEP remains a draft; this revision is the profile reference, not a claim that
all later revisions or optional extensions are implemented.

| Endpoint | Operation |
|---|---|
| `POST /rtc/rooms/ROOM_REFERENCE/whip` | Ingest one audio and/or one video track into that room |
| `POST /rtc/streams/STREAM_REFERENCE/whep` | Play one authorized audio **or** video publication |
| `GET` on an endpoint or live HTTP session | Successful empty representation |
| `OPTIONS` | Advertise SDP POST and ICE-fragment PATCH support |
| `PATCH` on the returned session Location | Add ICE candidates for that generation |
| `DELETE` on the returned session Location | Invoke the same normal session-close action and release the Pion peer |

POST requires `Content-Type: application/sdp` and an offer body of at most
64 KiB. Successful responses use `201 Created`, an `application/sdp` answer,
a session `Location` and a strong `ETag`. Server ICE gathering completes before
the response; `Link: rel="ice-server"` advertises configured STUN/TURN servers.
Use Daptin's normal authenticated bearer account for requests.

WHIP accepts modern BUNDLE/RTCP-mux offers, with one MediaStream, distinct
track IDs, at most one Opus audio and one VP8 video track, and sendonly/sendrecv
directions. It answers recvonly and rejects unsupported or partially rejected
media. DataChannels and simulcast/RID are outside this profile. WHEP takes
one matching media section, recvonly/sendrecv, and answers sendonly. It does
not use server counter-offers, source switching, SSE or layer-selection
extensions. For audio/video playback, use separate authorized stream endpoints
or the native selective-subscription client.

The adapter runs the normal `rtc_room.join` and `rtc_session.publish` or
`rtc_session.subscribe` actions in one admission transaction, then commits before
SDP/ICE setup. Missing action execution, table rights, row rights or relation
Refer denies the whole admission; it creates no partial joined session. Failure
after commitment terminalizes that admitted session. WHIP streams remain private
under their normal owner/group grants until the application explicitly shares
them. A room grant alone does not share its publications.

Native and WHEP viewers receive the same SFU RTP path, feedback handling,
authorization leases and recipient-owned `rtc_seconds`/`rtc_bytes` usage.
Revocation/unpublication closes a WHEP session when its fixed source is no
longer available. Native room controls and scheduled actions affect these same
resources. All sessions remain pinned to the single media-owning node; there
is no transparent relocation after a restart.

## ICE fragments, generation checks and deletion

PATCH requires `application/trickle-ice-sdpfrag`, a body at most 64 KiB and
`If-Match` with the returned ETag. Missing validators return 428; stale validators
return 412. Use the original bundle-tagged media section and ICE credentials:

```http
PATCH /rtc/whip/SESSION_REFERENCE
Authorization: Bearer JWT
Content-Type: application/trickle-ice-sdpfrag
If-Match: "RETURNED_ETAG"

m=video 9 UDP/TLS/RTP/SAVPF 96
a=mid:0
a=ice-ufrag:ORIGINAL_UFRAG
a=ice-pwd:ORIGINAL_PASSWORD
a=candidate:1 1 udp 2122260223 192.0.2.10 5000 typ host
a=end-of-candidates
```

Successful trickle returns 204 with no new ETag. The adapter supports UDP
candidates, silently ignores syntactically valid unsupported transports, and
bounds candidates and request rate. It rejects fragments attempting to change
media/identity. Changed ICE credentials are an unsupported restart and return
422 while retaining the existing generation; create a new session to restart.

DELETE ignores If-Match as required for teardown, but still checks the current
account, session ownership and normal close-action permissions. JWT expiry or
authentication-version revocation ends the runtime session. An updated token
does not silently extend the original admission. Browser deployments must
configure both `rtc.config.origins` and the API's normal CORS policy, including
Authorization, Content-Type and If-Match. Responses expose Location, ETag, Link
and the capability headers; no new cross-origin or identity authority is added.

## Browser, deterministic harnesses and checks

Use [broadcast.html](../examples/webrtc/broadcast.html) on localhost/HTTPS to
publish camera audio/video, play a video stream, and start/stop/cancel recordings.
Tokens remain in page memory. The page uses non-trickle gathering; other clients
can use the PATCH contract above.

The Go broadcast harness uses real Pion/HTTP exchanges and checks that playback
receives RTP. Its optional publisher accepts a bounded, constant-rate VP8 IVF
file for a video-only ingest test. Such a source is not the two-track recording
profile. Supply credentials only through the environment:

```bash
export DAPTIN_URL=http://localhost:6336
export DAPTIN_TOKEN=your_token

go run ./examples/webrtc/broadcast -protocol whep -source VIDEO_STREAM -seconds 3
go run ./examples/webrtc/broadcast -protocol whip -source ROOM -ivf ./clip.ivf -seconds 3

python3 examples/webrtc/media_harness.py run rtc_session record SESSION clip-1 --timeout 30
python3 examples/webrtc/media_harness.py stop JOB
python3 examples/webrtc/media_harness.py cancel JOB
```

No agent is required. The media harness waits for committed job results; another
human, scheduler or harness can issue stop/cancel through the same named action.

The shared real E2E test connects a WHIP publisher to native and WHEP viewers,
exercises the Go/Python harnesses, validates stored WebM codecs with ffprobe,
and checks GraphQL recording, private artifacts, stop/cancel, source revocation,
ICE validators/restart rejection, owner usage and denial before admission.
Focused tests cover per-stream operation grants, generic recording quotas,
malformed offers/fragments, keyframes and memory bounds.

```bash
go test ./server/resource ./server/rtc ./server/media ./examples/webrtc/broadcast -count=1
DAPTIN_REAL_E2E=1 go test ./cmd/daptin -count=1 \
  -run '^TestRTCRecordingWHIPWHEPAndHarnessRealE2E$'
```

Tests require FFmpeg/ffprobe for container validation. They use synthetic video
and silence, a local storage fixture and the established isolated Daptin harness.
These are Pion client interoperability checks, not claims of an OBS/hardware
encoder or external TURN deployment certification.
