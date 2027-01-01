# Application DataChannels and file transfer

Daptin adapts Pion DataChannels to normal room resources, named actions,
permissions and usage. Applications and deterministic harnesses use the same
operations. Start with [Native WebRTC](WebRTC.md) for runtime, origins, TURN,
room admission and authenticated signaling.

For a complete application with separate sender, reviewer and reader accounts,
follow [file review and direct exchange](WebRTC-Applications.md#file-review-application-commands-and-direct-exchange).

## Configure a channel

Create an ordinary `rtc_chan` resource through JSON:API. Backend operators
control these records and their owner/group grants. Defaults restrict channels
to their owner and administrators, with `enable: false`.

```json
{
  "data": {
    "type": "rtc_chan",
    "attributes": {
      "name": "Review discussion",
      "rtc_room_id": "ROOM_REFERENCE",
      "kind": "room",
      "enable": true,
      "ordered": true
    }
  }
}
```

| Kind | Configuration | Observable operation |
|---|---|---|
| `room` | Room relation and reliability | Ephemeral JSON messages to currently authorized open participants, including the sender |
| `action` | `action_id` relation and fixed `attributes` JSON object | Normal named action under the sending session's current Daptin account |
| `file` | Optional `document_id` relation | Verified ephemeral transfer to existing receivers, or attachment update on that configured document |

For an unordered lossy room channel set `ordered: false` and
`max_retransmits: 0`. A room channel may instead specify `max_lifetime_ms`.
Choose at most one reliability limit, an integer from 0 through 65535.
Omit both for full reliability. Action and file channels require ordered,
fully reliable delivery.

For example, bind an action channel to the existing `rtc_stream.mute` action's
**action reference ID**, with `attributes` containing
`{"rtc_stream_id":"STREAM_REFERENCE"}`. The subject is fixed by the backend.
Clients can supply only the action's declared non-subject inputs, excluding
any inputs already fixed in the channel. Changing the action definition does
not make its permissions optional. Do not grant channel update permission to
an account that should only invoke the configured operation.

Configuration and grant updates increment the channel version. Existing
links/channels are invalidated even when the revised policy would still allow
the user. Bind again and open a fresh DataChannel. In-flight files retain their
original configuration version and cannot silently switch destinations.

## Bind and open

Join the room using `rtc_room.join`, then invoke:

```http
POST /action/rtc_session/bind
Authorization: Bearer JWT
Content-Type: application/json

{"attributes":{"rtc_session_id":"SESSION_REFERENCE","channel_id":"CHANNEL_REFERENCE"}}
```

The `rtc.link` receipt identifies a normal readable `rtc_link` resource. Open
`pc.createDataChannel('rtc/CHANNEL_REFERENCE', options)` with exactly the
backend's reliability options and the default empty protocol. The existing
authenticated offer/answer signaling negotiates SCTP. Later DataChannels can
use that existing SCTP association. Wait for the server's
`{"type":"ready","channel_id":"CHANNEL_REFERENCE","kind":"room"}` frame
before sending application traffic. SCTP open alone does not establish that
backend validation and handlers are ready. Apply a bounded readiness timeout;
a lossy channel can lose control frames as well as application messages.

A session may bind eight application channels. Only one live channel per
binding is accepted. A peer permits 32 DataChannel open attempts over its
lifetime, including rejected attempts and diagnostic `echo`. Use
`rtc_link.unbind` to close a binding. Session closure also closes its links.
Direct CRUD cannot manufacture or edit link/file execution state, including
from a wrapper action with transient privileges.

Room/table/action Execute, session ownership and authentication version remain
independent checks. Binding additionally requires channel table Peek/Execute,
channel row Read/Execute/Refer, session Refer, and link table Create. Opening
and refreshing require the persisted bound link's table/row Execute. Grants
and account memberships are refreshed with the existing Daptin permission
methods. Missing/stalled authorization stops traffic within a three-second
lease. Action calls and file operations refresh authority before their effects.

## Room and action frames

Send text JSON, one object per DataChannel message, with an `id` of 1–80 bytes:

```json
{"id":"review-1","type":"message","data":{"approved":true}}
```

Room replies contain `channel_id`, `sender_session`, `id`, `type` and `data`.
The server supplies sender identity. There is no durable message history or
exactly-once guarantee. Persist business events using resources and actions.

```json
{"id":"command-1","type":"action","attributes":{"question":"review"}}
```

Action replies use `{"type":"result","id":"command-1","responses":[...]}`
with the normal Daptin action responses. Errors return a generic `error`
frame; they do not expose provider details. The channel invokes
`HandleActionRequest` under the authenticated active account. Target row,
table, action, model, credential and downstream permissions/metering retain
their normal authority. Ordered outcomes and explicit backend `SWITCH_USER`
retain their normal semantics. Clients cannot supply another action, subject,
performer or identity. Correlation IDs do not themselves make an action
idempotent; use the target action's request ID where supported.

This lets a human or deterministic harness carry a bounded control/result
message alongside video: invoke a configured snapshot/observe action, read its
`media_job`, evaluate the result, then invoke a separately configured product
action. Captions and transcripts remain permissioned media jobs; sending them
into a room is an explicit application sharing decision. See
[Media Workflows](Media-Workflows.md). Yjs continues to own its existing
collaborative document state; this phase does not add another Yjs authority.

## Admit and transfer a file

Bind/open a `file` channel first. Without `document_id`, other authorized
participants must have opened that same channel before `file.start`. Those
receivers form the transfer's cohort; later joins receive no partial history.
With `document_id`, bytes go only to that backend-selected document, through
its `document_content` attachment column. Configure that column's normal
cloud-store namespace/cache as for ordinary uploads.

```http
POST /action/rtc_session/send_file
Authorization: Bearer JWT
Content-Type: application/json

{"attributes":{"rtc_session_id":"SESSION_REFERENCE","channel_id":"CHANNEL_REFERENCE","request_id":"evidence-1","name":"evidence.txt","mime_type":"text/plain","size":25,"sha256":"LOWERCASE_64_CHARACTER_SHA256"}}
```

The `rtc.file` receipt supplies `reference_id` and `state`. Read `/api/rtc_file/ID`
for size, accepted progress, deadline and terminal state. Repeating the same
request ID with identical content/configuration returns the same transfer;
different content is rejected. A transfer belongs to its initiating session
and account. Another session cannot send its chunks. One pending file is
admitted per session; complete or cancel it before admitting another.

Send these text control messages, each with its own correlation ID:

```json
{"id":"start-1","type":"file.start","transfer_id":"FILE_REFERENCE"}
{"id":"finish-1","type":"file.finish","transfer_id":"FILE_REFERENCE"}
{"id":"cancel-1","type":"file.cancel","transfer_id":"FILE_REFERENCE"}
```

Between start and finish, send binary chunks:

| Bytes | Value |
|---|---|
| 0 | Version `1` |
| 1–16 | Raw 16-byte transfer UUID |
| 17–20 | Zero-based sequence number, unsigned big endian |
| 21 onward | Up to 16 KiB of file data |

Use 16 KiB for every non-final chunk. Start returns `file.ack` with `next: 0`.
Wait for each chunk's `file.ack` containing `next` and `received_bytes` before
sending the next chunk. Repeating the immediately preceding identical chunk
returns its acknowledgment without repeating bytes. Other sequence errors
end the transfer. Respect the transport send-buffer low watermark as well.

Ephemeral receivers receive `file.start` metadata, binary chunks and
`file.complete` or `file.cancelled`. Verify the advertised size and SHA-256
before exposing a received Blob/file. Discard partials on cancellation,
disconnect, malformed chunks, deadline or checksum mismatch. Never trust a
sender filename as a local path. The browser example creates a download link
only after verification; the Go receive harness verifies without saving bytes.

Only a complete, matching size and SHA-256 can complete a transfer. Stored
files additionally require current document table/row Update, row Refer, the
unchanged admitted document version and a configured attachment cache. Denied
or invalid transfers do not enter the upload path. Stored attachment names
are `FILE_REFERENCE-original-name`; existing attachments follow normal merge
semantics. Stored bindings reject names ending in `.zip`, because the ordinary
cloud-store uploader expands those archives. Ephemeral archive transfer remains
available; use the ordinary upload workflow when archive extraction is intended. Other participants do not receive stored-file contents/metadata.

`file.complete` means server verification and normal document update acceptance,
or dispatch into the existing ephemeral receiver transports. Normal cloud-store
uploads may finish asynchronously. It does not promise durable recipient
receipt or completed remote storage replication. Read/download through the
existing storage APIs when storage availability matters.

Limits are 4 MiB per file, a plain filename up to 128 bytes, a canonical MIME
type up to 80 bytes and a deadline of 30 seconds or the session deadline,
whichever is sooner. Zero-byte files are supported. Up to eight files stage in
RAM per node (32 MiB of file payload). Partial bytes are not resumable after
transport/node loss. Retry with a fresh request ID after terminalization;
a repeated `file.start` for an already completed transfer returns its receipt.

HTTP `rtc_file.cancel` and the DataChannel cancel control use the same control
path. Cancellation, expiry, revocation and disconnect release staged bytes and
settle reservations. Durable sweeps also expire admissions which never opened
a transport. File progress uses short transactions; waiting on SCTP holds no
SQL transaction.

For automatic transcription after a stored video transfer, configure the normal
document after-exchange for `patch` updates and the existing transcription action.
Its source contract requires exactly one attachment; use a separate document
per media artifact and preserve that contract when managing attachments. A
multi-attachment document is rejected instead of guessing which file to send
to the model. Model permissions and gateway metering remain separate. See
[Media Workflows](Media-Workflows.md) for exchange configuration and supported
media sources.

## Quotas and bounded delivery

All accepted application/control/chunk payloads use the session's `rtc_bytes`
budget, including each recipient's outbound copy. File admission also reserves
`rtc_file_bytes` through the generic `MeteringService`. Complete/cancel settles
the logical file bytes accepted so far for the initiating account and releases
the rest. Use ordinary `api_plan`, `api_member`, `api_usage` and `api_quota`
resources to constrain and observe these metrics. Action outcomes retain their
own usage. Permission denial precedes admission or downstream upload.

Client application text frames are limited to 20 KiB; server JSON responses
are bounded to 64 KiB so stamped identity metadata fits at the client boundary. Queues hold at most 16 incoming
and 16 outgoing messages per channel, with a peer limit of 512 incoming
messages/second. SCTP output pauses above 256 KiB buffered and resumes at a
64 KiB low watermark. Reliable queue overflow closes the affected channel;
lossy room traffic may drop instead. This meters logical payload, not DTLS,
SCTP retransmission or network overhead. Slow consumers do not create durable
queues or block the Pion reader on application work.

## Browser and deterministic harnesses

Use [data.html](../examples/webrtc/data.html) for message/action controls and
verified file downloads. Configure origins/CORS as described in the native RTC
guide. Enter the room and channel IDs; the page reads backend reliability
settings and invokes the normal bind/admission/cancel actions.

The Go harness uses the same actions, authenticated signaling and real Pion
DataChannels. Supply a JWT in the environment, never in command-line arguments:

```bash
export DAPTIN_URL=http://localhost:6336
export DAPTIN_TOKEN=your_token

go run ./examples/webrtc/harness -room ROOM -channel CHAT \
  -mode message -attributes '{"text":"Review ready"}'
go run ./examples/webrtc/harness -room ROOM -channel COMMAND \
  -mode action -attributes '{"question":"review"}'
go run ./examples/webrtc/harness -room ROOM -channel FILES -mode receive-file
# In another terminal, with another admitted account when appropriate:
go run ./examples/webrtc/harness -room ROOM -channel FILES \
  -mode send-file -file ./evidence.txt
```

For lossy channels supply the exact configured `-ordered=false` and
`-max-retransmits=0`, or `-max-lifetime-ms`. The default workflow deadline is
30 seconds, capped at 60 seconds. Files themselves retain their shorter server
deadline. Successful output is JSON suitable for a harness assertion or a next
workflow step. The existing [Python media harness](../examples/webrtc/media_harness.py)
also exposes `bind`, `unbind`, `send_file` and `cancel` HTTP controls.

The opt-in shared E2E test exercises two Pion clients, REST/GraphQL binding,
reliable/lossy room traffic, target action denial and fixed inputs, the actual
Go harness, ephemeral file verification/duplicate acknowledgment, normal
attachment persistence, checksum failure, destination revocation, cancellation
and usage. Resource tests cover quota denial, ownership, expiry and settlement;
transport tests cover malformed envelopes/chunks, bounded queues and stale leases.

```bash
go test ./server/resource ./server/rtc ./examples/webrtc/harness -count=1
DAPTIN_REAL_E2E=1 go test ./cmd/daptin -count=1 \
  -run '^TestRTCApplicationDataFilesAndHarnessRealE2E$'
```
