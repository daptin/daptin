# Public appointment booking

Daptin exposes a public booking contract through two resources: `bookable` describes an owner's offer, and `booking` records a confirmed reservation. Every booking belongs to one bookable and one calendar event. The offer uses ordinary Daptin calendar relationships and permissions. Guests use named actions and do not need Daptin accounts.

## Configure an offer

An administrator grants the offer owner the normal `bookable` and `booking` table rights and calendar rights. The owner needs update access to the `bookable` table and row, plus refer access when adding a required calendar; create and refer access to the destination collection; and create and read access to the calendar table. Every required source collection needs peek or read and refer access. A different host may share a collection with the owner using the calendar sharing action. Event rows in that collection must also be peekable or readable by the offer owner. Missing or revoked grants make availability unavailable rather than exposing or ignoring events.

Create a `bookable` through `/api/bookable` with these attributes:

```json
{
  "title": "Consultation",
  "published": true,
  "event_class": "PRIVATE",
  "destination_collection_id": "COLLECTION_REFERENCE_ID",
  "time_zone": "America/New_York",
  "weekly_hours": "{\"mon\":[{\"start\":\"09:00\",\"end\":\"17:00\"}]}",
  "date_overrides": "{}",
  "duration_minutes": 30,
  "increment_minutes": 30,
  "buffer_before_minutes": 10,
  "buffer_after_minutes": 10,
  "minimum_notice_minutes": 60,
  "horizon_days": 30,
  "capacity": 1,
  "daily_limit": 0,
  "weekly_limit": 0
}
```

`weekly_hours` is JSON keyed by lowercase three-letter weekday names. Each day contains one or more local start/end pairs. `date_overrides` is optional JSON keyed by an offer-local `YYYY-MM-DD`. Each entry either closes that date or replaces its weekly opening windows. An absent date uses `weekly_hours`. For example, the owner can update the `bookable` through the normal JSON:API resource with:

```json
{"data":{"type":"bookable","id":"BOOKABLE_REFERENCE_ID","attributes":{"date_overrides":"{\"2026-12-25\":{\"closed\":true},\"2026-12-26\":{\"hours\":[{\"start\":\"10:00\",\"end\":\"14:00\"}]}}"}}}
```

The override JSON is limited to 32 KiB and 366 dates. Replacement hours contain one to eight ordered, nonoverlapping local `HH:MM` windows; `closed:true` has no hours. Invalid overrides are rejected on create or update. Availability and reservation also validate the stored policy and fail closed if it is invalid. Times that do not exist or occur twice at a daylight-saving transition are not offered. Limits of zero mean no daily or weekly count limit. A bookable can include optional `questions` JSON for an external booking UI; Daptin does not render that UI.

Availability allows up to 1,000 event objects contributing busy intervals across required calendars in the checked window. Unrelated calendar history does not consume this limit. Confirmed bookings for this offer are checked separately for capacity and booking limits.

`event_class` accepts `PRIVATE`, `PUBLIC`, or `CONFIDENTIAL` and sets the iCalendar `CLASS` property on new booking events. Calendar table and row permissions still control access. Optional questions use objects such as `{"id":"topic","label":"Topic","required":true}`; reservation sends `answers` as a map from question ID to text.

Add each required source calendar with `POST /action/bookable/set_calendar` as the offer owner:

```json
{"bookable_ref":"BOOKABLE_REFERENCE_ID","calendar_ref":"COLLECTION_REFERENCE_ID","enabled":true}
```

Use `enabled:false` to remove a source calendar. The booking page owner can remove the relationship even after losing access to the calendar. Include the destination collection if its existing events should block slots. Adding a calendar requires permission to peek or read it and to refer to it. An offer without a required calendar cannot serve slots. Set `published` to false to stop new public reservations. Existing guests can still check or cancel their bookings.

## Public actions

An anonymous caller lists slots for one local date:

```http
POST /action/bookable/slots
Content-Type: application/json

{"bookable_ref":"BOOKABLE_REFERENCE_ID","date":"2026-10-12"}
```

The response contains the title, time zone, duration, configured questions, and available starts as RFC 3339 instants. It contains no source calendar reference, event body, busy interval, attendee, or credential. A failed or oversized availability check does not offer a slot.

Reserve a start from that list with a fresh UUIDv4 attempt key:

```http
POST /action/bookable/reserve
Content-Type: application/json

{"bookable_ref":"BOOKABLE_REFERENCE_ID","start":"2026-10-12T13:00:00Z","guest_name":"Guest Name","guest_email":"guest@example.net","attempt_key":"4ac67502-6e5f-487a-8d13-e182910fc05c"}
```

The action locks the offer and all required collections, checks availability again, and writes one booking and its calendar event in the same database transaction. A taken slot returns HTTP 409. Repeating the same attempt key and details returns the same booking reference and guest token, including after a server restart or after the offer is unpublished. Reusing the key with different details returns HTTP 409. Two guests racing for the final place cannot both confirm.

### Recovering an uncertain reservation

Keep the original request body, including its UUIDv4 attempt key, if a reserve
request times out. An availability conflict on retry leaves the original
attempt unresolved. Send that same body to `POST /action/bookable/lookup_attempt`
to read its outcome, or to `POST /action/bookable/fence_attempt` to close it
before choosing another time.

| `Attributes.attempt_state` | Meaning |
| --- | --- |
| `unknown` | Lookup found no outcome. The request can still commit. |
| `committed` | The original booking exists. The response includes its booking reference, current booking state, and private guest token. |
| `rejected` | The attempt is permanently closed. A delayed reserve using its key cannot create a booking. |

In GraphQL, select the action's `Payload` field to receive these values as JSON.

Lookup is read-only. Fence returns the committed receipt if reserve won the
race. Otherwise it records a rejection before replying and creates no booking,
calendar event, or invitation. If the fence itself times out, retry it with the
same body before booking another time. A payload mismatch on a published offer
returns HTTP 409 without a receipt. After unpublishing, the original matching
payload can still retrieve its committed or rejected outcome. Unknown guest
attempts against an unpublished offer return HTTP 404.

Daptin keeps up to 4,096 compact rejection records per bookable. These records
have no time-to-live because a UUIDv4 key has no expiration. A new fence at the
limit returns HTTP 429 and the attempt remains unresolved. The existing
`booking` record holds the receipt for a committed attempt.

### Managing confirmed bookings

Changing `date_overrides` does not move or cancel confirmed bookings. Confirmed bookings continue to count toward capacity and daily or weekly limits, and their calendar events still block overlapping slots when that calendar is required. A closed date offers no new starts, including starts outside the old weekly hours. Reservation and rescheduling recheck the current policy; an existing booking remains available through status and cancellation.

Successful reserve, status, cancel, and reschedule responses include the canonical `bookable_ref` and the offer's `time_zone`, along with the booking reference, state, start, end, and guest token. Use `booking_ref` and `token` with `POST /action/bookable/status`, `/cancel`, or `/reschedule`; reschedule also takes a new `start`. A guest can use the returned `bookable_ref` to request slots for the offer's local date. The offer owner may use the management actions while signed in without the guest token. The token grants access to that booking only. Status also reports whether the event's collection currently has a mail account and counts of the existing calendar-mail delivery states. Keep the token private.

Rescheduling updates the booking's start and end and its calendar event in the
same transaction. Cancellation changes the booking state to `cancelled` and
the event to `STATUS:CANCELLED`. If either resource update fails, both changes
are rolled back. After success, the booking status action and an authorized
CalDAV `GET` reflect the same result.

To retry a cancellation or reschedule after a timeout, include an
`attempt_key` (a UUIDv4) in the first request and reuse it for the same
operation and, for rescheduling, the same start instant. Each key is scoped to
one booking. If the change committed, the retry returns the original receipt
without changing the event or queuing another notification, even after a
restart or a later booking change. If the first request never committed, the
retry can apply the change. A guest token or signed-in offer owner is required
on every request. Reusing a committed key for a different operation or start
returns HTTP 409.

The destination collection's optional `scheduling_mail_account` relationship controls invitations and cancellations through the existing CalDAV scheduling path. Booking works without a connected mail account; then no email invitation is queued. A mail account remains an independent resource and has no booking-specific field.

DAV clients may read booking events according to their normal grants. They cannot directly change, move, copy, overwrite, or delete a booking-linked event; cancellation and rescheduling use the booking actions. Direct JSON:API writes to resources are ordinary resource operations and do not invoke the booking protocol.

## Compose a booking workflow

Use a registered booking performer as an `EXECUTE` outcome in a [[Custom-Actions|custom action]]. Attach the action to the resource that owns your workflow. Give callers Execute on the action and its resource. Each performer checks the booking rules for the operation it runs.

| Performer | Inputs | Result and access |
| --- | --- | --- |
| `bookable.slots` | `bookable_ref`, local `date` | Available starts and form questions for a published offer. |
| `bookable.reserve` | `bookable_ref`, `start`, `guest_name`, `guest_email`, UUIDv4 `attempt_key`, optional `answers` | Booking receipt with a private token. The outcome reference also exposes `created`, true only when this call writes a new booking. |
| `bookable.lookup_attempt`, `bookable.fence_attempt` | The original reservation inputs | `attempt_state` and the receipt if the reservation committed. A fence can close an unresolved attempt. |
| `bookable.status`, `bookable.cancel`, `bookable.reschedule` | `booking_ref` and guest `token`. Reschedule also takes `start`. Cancel and reschedule accept an optional UUIDv4 `attempt_key`. | Booking receipt. The signed-in offer owner can omit the token. Status also reports delivery. |
| `bookable.set_calendar` | `bookable_ref`, `calendar_ref`, boolean `enabled` | Updated linkage state. The offer owner must have the permissions described under [Configure an offer](#configure-an-offer). |

For example, define the inputs on your action and create a record in your application's `appointment_log` resource when the reservation is first made.

```yaml
OutFields:
  - Type: bookable.reserve
    Method: EXECUTE
    Reference: reservation
    Attributes:
      bookable_ref: ~bookable_ref
      start: ~start
      guest_name: ~guest_name
      guest_email: ~guest_email
      attempt_key: ~attempt_key
  - Type: appointment_log
    Method: POST
    Condition: "~reservation.created"
    SkipInResponse: true
    Attributes:
      booking_reference: ~reservation.booking_ref
```

The performer uses the offer owner's persisted calendar permissions for booking work. The log outcome uses your action's active account. If a required database outcome fails, Daptin rolls back the reservation and the log together. Replaying a successful attempt returns the same receipt and skips this log outcome. If the log must also be created for a booking previously made through another action, use the booking reference as the log's deduplication key.

The reservation outcome returns a private guest token. Set `SkipInResponse: true` on that outcome when your workflow should withhold it. Later outcomes can still use `~reservation.booking_ref`. Once defined, the same action can be called over HTTP or GraphQL, or configured as a scheduled task or a data-exchange target.
