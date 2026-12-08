# WebSocket API

Real-time pub/sub messaging via WebSocket.

## Endpoint

```
ws://localhost:6336/live
wss://localhost:6443/live
```

## Authentication

Pass JWT token via query parameter, header, or cookie:

```javascript
const ws = new WebSocket(`ws://localhost:6336/live?token=${TOKEN}`);
```

**Token Extraction:** The server accepts JWT tokens from:
- Query parameter: `?token=JWT_TOKEN`
- Authorization header: `Bearer JWT_TOKEN`
- Cookie: `token=JWT_TOKEN`

## Wire Protocol

### Client → Server (request)

All client messages are JSON with `method`, optional `id` for request correlation, and `attributes`:

```json
{ "id": "req-1", "method": "subscribe", "attributes": { "topicName": "user_account" } }
```

For methods that return a response, the server echoes a supplied `id`. `new-message` is fire-and-forget on success; its `id` appears only in an error response.

### Server → Client (four message types)

All server messages have a `type` field that distinguishes the message category.

**Session** — sent once on connection:
```json
{ "type": "session", "status": "open", "data": "eyJ1c2VyIjoiMDE5Li4uIiwiZ3JvdXBzIjpbIjAxOS4uLiJdLCJzZXNzaW9uSWQiOjF9" }
```
Decoded `data`: `{"user": "uuid-string", "groups": ["group-ref-1"], "sessionId": 1}`

**Response** — reply to a client request:
```json
{ "id": "req-1", "type": "response", "method": "subscribe", "ok": true, "data": "eyJ0b3BpYyI6InVzZXJfYWNjb3VudCJ9" }
{ "id": "req-1", "type": "response", "method": "subscribe", "ok": false, "error": "permission denied" }
```
Decoded `data`: `{"topic": "user_account"}`

**Event** — push from a subscription:
```json
{ "type": "event", "topic": "user_account", "event": "create", "data": "eyJpZCI6MSwibmFtZSI6IkpvaG4iLCJfX3R5cGUiOiJ1c2VyX2FjY291bnQifQ==", "source": "database" }
```
Decoded `data`: `{"id": 1, "name": "John", "__type": "user_account"}`

**Pong** — reply to client ping:
```json
{ "type": "pong" }
```

**Note:** The `data` field is base64-encoded on the wire. The server stores `data` as `[]byte` internally, which Go's JSON encoder base64-encodes during serialization. Clients must base64-decode `data` and then JSON-parse the result to access the payload.

## Connection Lifecycle

1. Client opens WebSocket with authentication
2. Server sends `{"type": "session", "status": "open", ...}` with user info
3. Client sends requests; the server sends responses where applicable and push events
4. Client can send `{"method": "ping"}` at any time to check liveness

## Methods

### subscribe

Subscribe to one or more topics for real-time updates.

**Single topic:**
```json
{ "id": "req-1", "method": "subscribe", "attributes": { "topicName": "user_account" } }
```

**Multiple topics (comma-separated):**
```json
{ "id": "req-2", "method": "subscribe", "attributes": { "topicName": "user_account,document,order" } }
```

**Response (per topic):**
```json
{ "id": "req-1", "type": "response", "method": "subscribe", "ok": true, "data": { "topic": "user_account" } }
```

**Error (nonexistent or permission denied):**
```json
{ "id": "req-1", "type": "response", "method": "subscribe", "ok": false, "error": "permission denied: secret_table" }
```

After subscribing, you receive push events when data changes:
```json
{ "type": "event", "topic": "user_account", "event": "create", "data": { ... }, "source": "database" }
```

### unsubscribe

Stop receiving events from topics.

```json
{ "id": "req-3", "method": "unsubscribe", "attributes": { "topicName": "user_account" } }
```

**Response:**
```json
{ "id": "req-3", "type": "response", "method": "unsubscribe", "ok": true, "data": { "topic": "user_account" } }
```

### new-message

Publish a message to a topic.

```json
{
  "id": "req-4",
  "method": "new-message",
  "attributes": {
    "topicName": "chat-room-1",
    "message": { "text": "Hello everyone!", "from": "alice" }
  }
}
```

Subscribers on that topic receive:
```json
{ "type": "event", "topic": "chat-room-1", "event": "new-message", "data": { "text": "Hello everyone!", "from": "alice" }, "source": "user-uuid" }
```

Successful publication sends no response to the publisher. An invalid request, missing topic, or permission denial returns an error response with the request `id` when supplied. Subscribe to the topic if the publisher also needs to receive its events.

**Permission:** Requires CanExecute on user topics (GuestExecute bit for non-owners), CanCreate on system topics.

### publish_to_topic (HTTP Action)

Publish a message to a topic via HTTP without a WebSocket connection. This enables mobile apps, serverless functions, and CLI scripts to push real-time events to WebSocket subscribers.

Permission to invoke this action and permission to publish to the target topic
are checked separately. Topic access uses the active account's persisted group
memberships; trusted action execution does not grant topic access. A preceding
`SWITCH_USER` outcome makes subsequent publishing use the selected account.

```
POST /action/world/publish_to_topic
Authorization: Bearer <token>
Content-Type: application/json
```

```json
{
  "attributes": {
    "topicName": "chat-room-1",
    "message": { "command": "open_tab", "url": "https://example.com" }
  }
}
```

WebSocket subscribers on `chat-room-1` receive the same event as a WebSocket `new-message`:
```json
{ "type": "event", "topic": "chat-room-1", "event": "new-message", "data": "<base64>", "source": "user-uuid" }
```

**Using daptin-cli:**
```bash
daptin-cli execute world publish_to_topic topicName=chat-room-1 message='{"command":"open_tab","url":"https://example.com"}'
```

**Permission:** Same as WebSocket `new-message` — CanExecute on user topics, CanCreate on system topics.

### create-topicName

Create a custom PubSub topic for application-specific messaging.

```json
{ "id": "req-5", "method": "create-topicName", "attributes": { "name": "chat-room-1" } }
```

**Response:**
```json
{ "id": "req-5", "type": "response", "method": "create-topicName", "ok": true, "data": { "topicName": "chat-room-1", "created": true } }
```

The creating user becomes the topic owner. Default permission is owner-only (UserCRUD|UserExecute).

**Errors:**
- Cannot use names that match database table names (reserved for system topics)
- Cannot create a topic that already exists

### destroy-topicName

Delete a custom topic.

```json
{ "id": "req-6", "method": "destroy-topicName", "attributes": { "name": "chat-room-1" } }
```

**Permission:** Requires CanDelete (owner by default). Cannot delete system topics.

### set-topic-permission

Change the permission bitmask on a user-created topic. Only the topic owner or an admin can call this.

```json
{
  "id": "req-7",
  "method": "set-topic-permission",
  "attributes": {
    "topicName": "chat-room-1",
    "permission": 2097151
  }
}
```

**Response:**
```json
{ "id": "req-7", "type": "response", "method": "set-topic-permission", "ok": true, "data": { "topicName": "chat-room-1", "permission": 2097151 } }
```

Cannot modify system topic permissions.

### get-topic-permission

Read the permission bitmask and ownership info of a topic.

```json
{ "id": "req-8", "method": "get-topic-permission", "attributes": { "topicName": "chat-room-1" } }
```

**Response (user topic):**
```json
{ "id": "req-8", "type": "response", "method": "get-topic-permission", "ok": true, "data": { "topicName": "chat-room-1", "owner": "user-uuid", "permission": 2097151, "type": "user" } }
```

**Response (system topic):**
```json
{ "id": "req-8", "type": "response", "method": "get-topic-permission", "ok": true, "data": { "topicName": "user_account", "permission": 262206, "type": "system" } }
```

**Permission:** Requires CanPeek (GuestPeek bit for non-owners).

### ping

Check connection liveness.

```json
{ "method": "ping" }
```

**Response:**
```json
{ "type": "pong" }
```

## Topic Permissions

User-created topics have a permission bitmask that controls access for non-owners. The permission model uses three tiers: Guest (any authenticated user), User (owner), and Group.

### Permission Bits

| Bit | Name | Value | Description |
|-----|------|-------|-------------|
| 0 | GuestPeek | 1 | Non-owner can get-topic-permission |
| 1 | GuestRead | 2 | Non-owner can subscribe |
| 2 | GuestCreate | 4 | Non-owner can publish (system topics) |
| 3 | GuestUpdate | 8 | — |
| 4 | GuestDelete | 16 | Non-owner can destroy |
| 5 | GuestExecute | 32 | Non-owner can publish (user topics) |
| 6 | GuestRefer | 64 | — |
| 7 | UserPeek | 128 | Owner can get-topic-permission |
| 8 | UserRead | 256 | Owner can subscribe |
| 9 | UserCreate | 512 | Owner can publish (system topics) |
| 10 | UserUpdate | 1024 | — |
| 11 | UserDelete | 2048 | Owner can destroy |
| 12 | UserExecute | 4096 | Owner can publish (user topics) |
| 13 | UserRefer | 8192 | — |

### Default Permissions

| Topic Type | Default Permission | Effect |
|------------|-------------------|--------|
| User-created | UserCRUD \| UserExecute (16256) | Owner-only access |
| System | Table permission from database | Follows table-level permissions |

### Common Permission Values

| Value | Name | Effect |
|-------|------|--------|
| 16256 | Owner-only | Only creator can access |
| 16259 | Owner + public read | Anyone can subscribe, owner controls rest |
| 16291 | Owner + public read/write | Anyone can subscribe and publish |
| 2097151 | ALLOW_ALL | Full access for everyone |

### Permission Checks by Method

| Method | System Topic Check | User Topic Check |
|--------|-------------------|-----------------|
| subscribe | CanPeek (table permission) | CanRead (GuestRead for non-owner) |
| new-message | CanCreate (table permission) | CanExecute (GuestExecute for non-owner) |
| publish_to_topic (HTTP) | CanCreate (table permission) | CanExecute (GuestExecute for non-owner) |
| destroy-topicName | Always denied | CanDelete (GuestDelete for non-owner) |
| set-topic-permission | Always denied | Owner or admin only |
| get-topic-permission | CanPeek (table permission) | CanPeek (GuestPeek for non-owner) |

## System Topics

Each database table automatically has a topic:

- `user_account` — User account changes
- `document` — Document changes
- `order` — Order changes
- `world` — Schema/table definition changes
- `credential` — Credential changes
- `cloud_store` — Cloud storage changes
- Join tables also have topics

System topics:
- Cannot be created or destroyed via WebSocket
- Permissions come from the table-level permission in the database
- Events are filtered per-row: users only receive events for records they can read
- For each database event, Daptin loads the subscriber's current group
  memberships and checks table Peek and record Read. Create and update use
  the current record permission. Delete uses the permission captured before
  deletion. Membership changes apply to subsequent database events on an
  open connection. Invalid database
  events are discarded. Database event payloads follow public resource column
  visibility: excluded columns, stored password values, internal numeric IDs,
  and internal authorization metadata are not exposed.

## Event Types

| Event | Description |
|-------|-------------|
| `create` | New record created (system topics) |
| `update` | Record updated (system topics) |
| `delete` | Record deleted (system topics) |
| `new-message` | User-published message (user topics) |

## Complete Working Example

```javascript
const WebSocket = require('ws');
const TOKEN = process.env.DAPTIN_TOKEN;

let reqCounter = 0;
function nextId() { return `req-${++reqCounter}`; }

const ws = new WebSocket(`ws://localhost:6336/live?token=${TOKEN}`);

ws.on('open', () => console.log('WebSocket open, waiting for session...'));

ws.on('message', (raw) => {
  const msg = JSON.parse(raw.toString());

  switch (msg.type) {
    case 'session':
      const session = JSON.parse(atob(msg.data));
      console.log(`Session opened: user=${session.user} sessionId=${session.sessionId}`);

      // Subscribe to user_account changes
      ws.send(JSON.stringify({
        id: nextId(), method: 'subscribe',
        attributes: { topicName: 'user_account' }
      }));

      // Create a custom topic
      ws.send(JSON.stringify({
        id: nextId(), method: 'create-topicName',
        attributes: { name: 'app-notifications' }
      }));
      break;

    case 'response':
      const status = msg.ok ? 'OK' : `ERROR: ${msg.error}`;
      console.log(`Response [${msg.id}] ${msg.method}: ${status}`);

      // After create, subscribe and publish
      if (msg.method === 'create-topicName' && msg.ok) {
        ws.send(JSON.stringify({
          id: nextId(), method: 'subscribe',
          attributes: { topicName: 'app-notifications' }
        }));
        setTimeout(() => {
          ws.send(JSON.stringify({
            id: nextId(), method: 'new-message',
            attributes: {
              topicName: 'app-notifications',
              message: { text: 'Hello from WebSocket!', ts: new Date().toISOString() }
            }
          }));
        }, 500);
      }
      break;

    case 'event':
      const eventData = JSON.parse(atob(msg.data));
      console.log(`Event: ${msg.event} on ${msg.topic}`);
      console.log('  Data:', JSON.stringify(eventData));
      break;

    case 'pong':
      console.log('Pong received');
      break;
  }
});

ws.on('error', (err) => console.error('Error:', err.message));
ws.on('close', () => console.log('Connection closed'));
```

**Run:**
```bash
DAPTIN_TOKEN=$(cat /tmp/daptin-token.txt) node example.js
```

## JavaScript Client

```javascript
class DaptinWebSocket {
  constructor(baseUrl, token) {
    this.url = `${baseUrl}/live?token=${token}`;
    this.handlers = {};
    this.reqCounter = 0;
    this.pendingRequests = {};
    this.connect();
  }

  nextId() { return `req-${++this.reqCounter}`; }

  connect() {
    this.ws = new WebSocket(this.url);

    this.ws.onmessage = (event) => {
      const msg = JSON.parse(event.data);

      // Decode base64 data field
      if (msg.data) {
        try { msg.data = JSON.parse(atob(msg.data)); } catch(e) {}
      }

      if (msg.type === 'session') {
        console.log('Connected, session:', msg.data);
        return;
      }

      if (msg.type === 'response') {
        if (msg.id && this.pendingRequests[msg.id]) {
          this.pendingRequests[msg.id](msg);
          delete this.pendingRequests[msg.id];
        } else if (msg.method === 'new-message' && !msg.ok) {
          console.error(`Publish failed [${msg.id}]: ${msg.error}`);
        }
        return;
      }

      if (msg.type === 'event' && this.handlers[msg.topic]) {
        this.handlers[msg.topic](msg);
      }
    };

    this.ws.onclose = () => {
      setTimeout(() => this.connect(), 5000);
    };
  }

  send(method, attributes) {
    const id = this.nextId();
    return new Promise((resolve) => {
      this.pendingRequests[id] = resolve;
      this.ws.send(JSON.stringify({ id, method, attributes }));
    });
  }

  async subscribe(topics, handler) {
    const topicList = Array.isArray(topics) ? topics : [topics];
    topicList.forEach(topic => { this.handlers[topic] = handler; });
    return this.send('subscribe', { topicName: topicList.join(',') });
  }

  publish(topic, message) {
    this.ws.send(JSON.stringify({
      id: this.nextId(), method: 'new-message',
      attributes: { topicName: topic, message }
    }));
  }

  async createTopic(name) {
    return this.send('create-topicName', { name });
  }

  async setPermission(topicName, permission) {
    return this.send('set-topic-permission', { topicName, permission });
  }

  ping() {
    this.ws.send(JSON.stringify({ method: 'ping' }));
  }
}

// Usage
const ws = new DaptinWebSocket('ws://localhost:6336', TOKEN);

ws.subscribe('order', (event) => {
  console.log('Order event:', event.event, event.data);
});

ws.subscribe(['user_account', 'document'], (event) => {
  console.log('Event:', event.topic, event.event);
});

// Create a public topic
const resp = await ws.createTopic('chat-room-1');
if (resp.ok) {
  await ws.setPermission('chat-room-1', 2097151); // ALLOW_ALL
  ws.publish('chat-room-1', { text: 'Hello!' });
}
```

## React Hook Example

```javascript
import { useEffect, useState, useCallback, useRef } from 'react';

function useDaptinWebSocket(token) {
  const [connected, setConnected] = useState(false);
  const [sessionInfo, setSessionInfo] = useState(null);
  const [messages, setMessages] = useState([]);
  const wsRef = useRef(null);
  const reqCounter = useRef(0);

  useEffect(() => {
    const socket = new WebSocket(`ws://localhost:6336/live?token=${token}`);

    socket.onmessage = (e) => {
      const msg = JSON.parse(e.data);

      // Decode base64 data field
      if (msg.data) {
        try { msg.data = JSON.parse(atob(msg.data)); } catch(e) {}
      }

      if (msg.type === 'session') {
        setSessionInfo(msg.data);
        setConnected(true);
        return;
      }

      if (msg.type === 'event') {
        setMessages(prev => [...prev, msg]);
      }
    };

    socket.onclose = () => setConnected(false);
    wsRef.current = socket;
    return () => socket.close();
  }, [token]);

  const subscribe = useCallback((topics) => {
    if (wsRef.current && connected) {
      const id = `req-${++reqCounter.current}`;
      wsRef.current.send(JSON.stringify({
        id,
        method: 'subscribe',
        attributes: { topicName: Array.isArray(topics) ? topics.join(',') : topics }
      }));
    }
  }, [connected]);

  return { connected, sessionInfo, messages, subscribe };
}
```

## Distributed Architecture

WebSocket events are distributed across cluster nodes using Olric pub/sub:

- All nodes receive events
- Clients can connect to any node
- Messages propagate cluster-wide

## Method Reference

| Method | Purpose | Attributes |
|--------|---------|------------|
| `subscribe` | Subscribe to topics | `{topicName: "topic1,topic2"}` |
| `unsubscribe` | Unsubscribe from topics | `{topicName: "topic1"}` |
| `create-topicName` | Create custom topic | `{name: "my-topic"}` |
| `destroy-topicName` | Delete custom topic | `{name: "my-topic"}` |
| `new-message` | Publish to topic (WebSocket) | `{topicName: "my-topic", message: {...}}` |
| `publish_to_topic` | Publish to topic (HTTP) | `POST /action/world/publish_to_topic` |
| `set-topic-permission` | Set topic permissions | `{topicName: "my-topic", permission: 2097151}` |
| `get-topic-permission` | Get topic permissions | `{topicName: "my-topic"}` |
| `ping` | Connection health check | `{}` |
