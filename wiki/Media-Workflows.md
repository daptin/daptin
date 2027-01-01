# Snapshots, decisions and video transcription

Daptin media operations are named actions. REST, generated GraphQL actions,
scheduled tasks, ordered action outcomes, agents and external harnesses use the
same performers. A private `media_job` resource holds progress and results; the
existing durable `exchange_run` executor delivers processing work. Olric locks
coordinate execution, while SQL resources remain the durable authority.

## Configure models and storage

Configure ordinary `llm_provider`, `llm_model` and `llm_deployment` resources as
described in [LLM Gateway](LLM-Providers.md). Use a vision-capable `chat` model, a
`decision` model, and an `audio_transcription` model. Provider credentials and
network policy stay in the gateway. Set backend `media.config` using the normal
configuration administration workflow, then restart Daptin:

```json
{
  "ffmpeg": "ffmpeg",
  "vision_model": "camera-observer",
  "decision_model": "review-decision",
  "transcription_model": "meeting-transcriber",
  "questions": {
    "review": {"type": "noul", "instructions": "Does the observation require human review?"}
  }
}
```

FFmpeg must already be installed on the server for transcription. Only backend
configuration selects its executable. Input arrives over stdin, with file and
network protocols disabled. Snapshot-only operation needs neither FFmpeg nor
an inference model. Document transcription works with RTC listeners disabled.

Bind `document.document_content` to an ordinary cloud-store file column through
schema configuration before uploading files. The adapter uses its existing
asset cache; caller paths and URLs are never accepted as media sources. See
[Cloud Storage](Cloud-Storage.md) for storage configuration.

## Permissions and accounting

Grant the application account the appropriate table, action and row permissions:

| Authority | Required access |
|---|---|
| Source table and row | Table Peek/Execute; row Peek/Read/Refer/Execute; normal action invocation permissions |
| Live RTC session and room | Existing RTC authorization, active session and node affinity |
| `media_job` table | Create for admission, Peek/Read and Execute for the exposed operations |
| Inference model | Execute on every selected `llm_model`, independently of action permission |
| Job row | Owner Read/Peek/Execute/Delete by default; execution fields are backend controlled |

Persisted account groups are reloaded; temporary action elevation grants no
source or model entitlement. The built-in processing action explicitly switches
to the admitted owner. Jobs pin that account's authentication version, the source
version, model names and question definitions. Permissions are checked again
before external work and before publishing results. Revoked or changed sources
produce a failed job without publishing gathered output.

Admission charges the active account through generic `MeteringService` using
`media_jobs`. Each inference uses the LLM gateway's existing admission and usage
accounting; RTC duration and bytes retain their existing meters. Granting access
does not bypass those quotas.

## Submit and observe work

These actions return a `media.job` action response containing `reference_id`,
`operation` and `state`:

| Action | Result |
|---|---|
| `rtc_session.snapshot` | Fresh VP8 keyframe decoded to JPEG with session/RTP provenance |
| `rtc_session.observe` | Same JPEG, vision observation, then typed decision answers |
| `rtc_session.transcribe` | Next five seconds of Opus as an Ogg attachment, plus transcription |
| `rtc_stream.snapshot` / `observe` / `transcribe` | Same processing for an explicitly selected publication |
| `rtc_stream.captions` | Successive bounded audio segments with durable revisions and gaps |
| `document.transcribe` | Extracted audio from one uploaded audio/video attachment, plus transcription |
| `media_job.cancel` | Persisted cancellation; local active work is interrupted after commit |

```http
POST /action/document/transcribe
Authorization: Bearer <token>
Content-Type: application/json

{"attributes":{"document_id":"<reference_id>","request_id":"meeting-42-v1"}}
```

Poll `GET /api/media_job/<reference_id>`. State progresses from `pending` to
`completed`, `failed`, or `cancelled`. `result.text` is the final transcript.
`result.provider_transcript` preserves supported provider segment/timestamp
metadata; Daptin does not invent timing, diarization or voice identity. An
observation contains `observation`, `answers`, model usage, an image attachment
and evidence. Images and captured audio use ordinary inline file values in
`result.file`; they can be supplied to an application's normal file column.
Results inherit job permissions and are never published at an unauthenticated
media URL. Deleting a completed job removes its inline evidence too.

Reuse a request ID for retries of the same source and operation. The key is
scoped to the admitted account. Reusing it after a source version change returns
a conflict. Jobs do not rerun completed inference. The processing deadline is
30 seconds per attempt and ten minutes from admission; the existing exchange
executor owns delivery retries. A crash during inference can cause a provider
request to be repeated; this is not an exactly-once provider guarantee.
Concurrent `media_job.process` deliveries serialize on the same expiring Olric
lock and recheck the job and its permissions after waiting. Terminal jobs return
their existing receipt. A pending job is not
acknowledged merely because another executor is active; errors remain retryable
through the existing exchange workflow.

## Automatic upload transcription

Create an ordinary `data_exchange` through JSON:API with these attributes, using
an explicitly selected Daptin account for `as_user_id`:

```json
{
  "name": "transcribe-video-upload",
  "source_type": "self",
  "source_attributes": "{}",
  "target_type": "action",
  "target_attributes": "{\"type\":\"document\",\"action\":\"transcribe\",\"attributes\":{\"request_id\":\"upload-v1\"}}",
  "attributes": "{\"name\":\"document\",\"hook\":\"after\",\"methods\":[\"post\"]}",
  "options": "{}",
  "as_user_id": "<service-account-reference>"
}
```

Activate the exchange through the normal runtime restart. It runs only when that
account can read/refer to the document, execute transcription and access the
configured model. Restrict the exchange's source/condition for applications
that also upload non-media files. A committed `media_job` update can in turn
trigger an ordinary conditioned after-event workflow for summaries, review
tasks, notifications or further decisions. See [Data Exchange](Data-Exchange.md).

The [upload and caption recipe](WebRTC-Applications.md#automatic-video-transcription-and-live-captions)
includes a file binding, browser client and account grants. The harness command
`transcript DOCUMENT_ID --contains PHRASE` polls for a single visible job
for that document. It rejects ambiguity, blank text, source mismatch or a failed
job. The phrase must occur in the final transcript itself.

## Harnesses and ordered workflows

No agent is required. The standard-library
[media harness](../examples/webrtc/media_harness.py) submits actions and polls
durable results:

```bash
export DAPTIN_URL=http://localhost:6336
export DAPTIN_TOKEN='<application-account-token>'
python3 examples/webrtc/media_harness.py run document transcribe "$DOCUMENT_ID" meeting-42-v1 --contains 'meeting'
python3 examples/webrtc/media_harness.py run rtc_session observe "$SESSION_ID" frame-42
python3 examples/webrtc/media_harness.py cancel "$JOB_ID"
```

It prints a JSON report and exits unsuccessfully on failed work or a failed
expected-text assertion. Keep tokens in the environment, not runner arguments.
The same actions can be outcomes of a trusted backend action; consume the
admission response immediately and continue downstream work on committed job
completion. A schedule or external evaluator can request periodic observations
with stable request IDs. Use explicit application actions to interpret decisions
and create follow-up records; model output itself grants no authority.

For [visual inspection](WebRTC-Applications.md#visual-inspection-and-remote-application-testing),
`inspect STREAM REQUEST_ID --question review --min-noul 0.9` submits one
`rtc_stream.observe` job. Its snapshot, vision description and typed decision
refer to the same frame. Choose one inclusive probability bound (`--min-noul`
or `--max-noul`) or an exact `--choice`. The question selects a configured
answer locally. An assertion failure exits nonzero after processing and does
not undo charges. Use `--after JOB_ID` to require a later server observation
of the same stream, session and track with a distinct RTP sample. The report
includes model names, evidence, JPEG digest and answer, omitting the private
image and description. The general `run` command prints the full result.

## Live captions and reconnects

`rtc_stream.captions` admits one private media job for an authorized Opus
publication. The existing durable exchange executor captures a five-second
interval and invokes the same extraction/transcription gateway path. A committed
final segment schedules the next bounded interval through an after exchange;
no browser or agent loop is required. An owner can cancel through
`media_job.cancel`. Source/model/authentication revocation stops subsequent work
and prevents publication of newly gathered output. Earlier committed caption
segments remain in the owner's job history.

Each segment contains `sequence`, `revision`, `state`, `final`, server observation
times and source session/stream/track evidence. Revision zero is a provisional
capture/inference record, with no invented interim speech. Revision one contains
final provider text or an explicit `gap`. `gap_before_ms` records time between
captured intervals: inference and queue delays can leave uncaptured audio. This
initial caption workflow is sequential and does not promise continuous audio
coverage or word-by-word streaming. Provider timestamps remain relative to the
submitted clip; track IDs identify sources, not a person recognized by voice.

Read `/api/media_job/<reference_id>` after reconnecting and resume after the
last committed sequence. Resource updates use Daptin's existing live events;
events are notifications, while the resource row is durable progress. Captions
stop at 128 segments, a 3 MiB accumulated result, the job deadline (ten minutes),
source termination or cancellation. An interrupted provisional segment becomes
a gap on retry; a lost provider acknowledgement may cause a repeated upstream
request, while committed sequence numbers are not duplicated. A runtime restart
ends its RTC sessions; rejoin and start a new job for the new publication.

```bash
python3 examples/webrtc/media_harness.py run rtc_stream captions "$AUDIO_STREAM_ID" call-42 --segments 2 --contains 'meeting'
python3 examples/webrtc/media_harness.py follow "$JOB_ID" --after-sequence 1 --segments 2
python3 examples/webrtc/media_harness.py cancel "$JOB_ID"
```

The harness reports committed segments and a `cursor`. Both final speech
and explicit gaps count towards `--segments`. Only committed speech text can
satisfy `--contains`. A terminal job with fewer than the requested number of
new segments fails the assertion. Caption reports include private text. Follow accepts a running
job or reads retained history after cancellation. Authorization and gateway usage
are charged to the account that admitted the caption job. Caption jobs and
results are private to that account and Daptin administrators by default;
subscribing to media does not automatically reveal another account's transcripts.
Use explicitly authorized application workflows to distribute transcript output.

## Bounds and verification

The initial slice accepts one document attachment up to 16 MiB and at most 60
seconds of decoded audio. Longer audio fails rather than being silently
truncated. Live transcription records a five-second interval, requires an Opus
track, and reports packet gaps as incomplete capture. Snapshots require a fresh
VP8 keyframe within five seconds, up to 2560×1440 and a 2 MiB JPEG. Capture uses
bounded taps independent of forwarding; four jobs run concurrently per node.
Server observation time and RTP timestamps are provenance, not exact wall-clock
camera timing. Capture execution follows the room owner through the ordinary process action;
see [cluster routing](WebRTC-Cluster-Forwarding.md). Session-based capture resolves one publication of the requested kind; select
`rtc_stream` when a session publishes multiple audio or video tracks. Continuous
recording, long-file segmentation, diarization and automatic subtitles remain
later work.

Run the real-server test with FFmpeg and Python 3 installed:

```bash
DAPTIN_REAL_E2E=1 go test ./cmd/daptin -run '^TestMediaSnapshotsDecisionsAndAutomaticTranscriptionRealE2E$' -count=1
```

It uses real Pion media, real file upload/extraction, actions and durable jobs,
with deterministic HTTP inference providers. It validates composition and
permissions, not recognition quality on speech or live-provider accuracy.

Native [RTP camera/microphone sources](WebRTC-Peers-Sources.md) publish ordinary
streams for these workflows. Direct P2P payloads cannot be captured by server
media actions; those rooms meter signaling only.
