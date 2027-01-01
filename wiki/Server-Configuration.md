# Server Configuration

Configuration API bodies are stored verbatim. Use raw `text/plain` for scalar
strings, integers, and booleans; use `application/json` only when the value
itself is a JSON object. Do not wrap a listener address in JSON quotes. See the
canonical encoding table in [[Configuration]].

**Tested ✓** - All examples on this page were verified against a running Daptin instance (updated 2026-01-26).

---

## Quick Reference

### Command-Line Flags

| Flag | Default | Description |
|------|---------|-------------|
| `-port` | `:6336` | HTTP server port |
| `-https_port` | `:6443` | HTTPS server port (requires certificates) |
| `-db_type` | `sqlite3` | Database: `sqlite3`, `mysql`, `postgres` |
| `-db_connection_string` | `daptin.db` | SQLite path or MySQL/PostgreSQL connection string |
| `-log_level` | `info` | Log level: `debug`, `info`, `warn`, `error` |
| `-runtime` | `release` | Runtime mode: `release`, `debug`, `test`, `profile` |
| `-local_storage_path` | `./storage` | Initial root for the default `localstore` (use `;` to skip creating it) |
| `-dashboard` | `daptinweb` | Path to web dashboard files |
| `-profile_dump_path` | `./` | Directory for CPU/heap profile dumps |
| `-profile_dump_period` | `5` | Minutes between profile dumps |
| `-port_variable` | `DAPTIN_PORT` | Env var name to read port from |
| `-database_url_variable` | `DAPTIN_DB_CONNECTION_STRING` | Env var name to read DB connection from |
| `-olric_peers` | `""` | Comma-separated list of cluster peers |
| `-olric_port` | `5336` | Olric port (membership is automatically olric_port+1) |
| `-olric_bind_addr` | `127.0.0.1` for a single node | IP address for Olric and membership listeners, required with peers or a DNS seed |
| `-olric_seed` | `""` | DNS hostname for peer discovery (resolves A records) |
| `-olric_env` | `local` | Cluster environment: `local`, `lan`, `wan` |

### Environment Variables

All flags can be set via environment variables with `DAPTIN_` prefix:
- `DAPTIN_PORT` → `-port`
- `DAPTIN_DB_TYPE` → `-db_type`
- `DAPTIN_RUNTIME` → `-runtime`
- etc.

**Additional environment variables:**

| Variable | Default | Description |
|----------|---------|-------------|
| `DAPTIN_GOMAXPROCS` | `0` (all cores) | Max CPU cores to use |
| `TZ` | `UTC` | Server timezone (e.g., `America/New_York`) |
| `DAPTIN_LOG_LOCATION` | stdout only | Log file path (supports `${HOSTNAME}`, `${PID}`) |
| `DAPTIN_LOG_MAX_SIZE` | `10` | Max log file size in MB before rotation |
| `DAPTIN_LOG_MAX_BACKUPS` | `10` | Number of old log files to keep |
| `DAPTIN_LOG_MAX_AGE` | `7` | Max days to keep old log files |

---

## Language Preferences

The `Accept-Language` middleware runs before authentication. Parsing is bounded
to 8 KiB, 32 comma-separated language ranges (including wildcards), and 32
combined `-`/`_` separators. Over-limit values are ignored and the request
continues using `language.default` (normally `en`). The same bounds apply to
the configured default before parsing. Malformed values produce a generic
DEBUG diagnostic without logging the header contents. These parser limits
apply independently of request-rate limits.

## Monitoring Endpoints

### Health Check

```bash
curl http://localhost:6336/ping
```

**Response:** `pong`

### Statistics

```bash
curl -H "Authorization: Bearer $ADMIN_TOKEN" http://localhost:6336/statistics
```

**Response (tested):**
```json
{
  "cpu": {"counts": 10, "percent": [...]},
  "db": {
    "MaxOpenConnections": 1,
    "OpenConnections": 1,
    "InUse": 0,
    "Idle": 1,
    "WaitCount": 0
  },
  "disk": {...},
  "host": {"hostname": "...", "uptime": 3790344, "os": "darwin"},
  "load": {"avg": {"load1": 5.56, "load5": 6.30, "load15": 5.96}},
  "memory": {"virtual": {...}, "swap": {...}},
  "web": {
    "pid": 65018,
    "uptime": "1h29m1s",
    "total_count": 204,
    "average_response_time": "26.02ms",
    "total_status_code_count": {"200": 204}
  }
}
```

### OpenAPI Specification

```bash
curl http://localhost:6336/openapi.yaml
```

Returns full OpenAPI 3.0 specification.

### JS Model

```bash
curl http://localhost:6336/jsmodel/world
```

**Response:**
```json
{
  "Actions": [...],
  "ColumnModel": {...},
  "IsStateMachineEnabled": false,
  "StateMachines": [...]
}
```

### Aggregate

```bash
TOKEN="your-jwt-token"
curl http://localhost:6336/aggregate/user_account \
  -H "Authorization: Bearer $TOKEN"
```

**Response:**
```json
{
  "data": [{
    "type": "aggregate_user_account",
    "id": "...",
    "attributes": {
      "__type": "aggregate_user_account",
      "count": 3
    }
  }]
}
```

---

## Runtime Configuration API

Config values are stored in the database. When a change takes effect depends on
the setting's consumer; startup-loaded settings require a restart.
The buffered HTTP request-body limit takes effect after a restart; see
[[Configuration#buffered-request-bodies|Buffered request bodies]].

### Get All Config

```bash
curl http://localhost:6336/_config \
  -H "Authorization: Bearer $TOKEN"
```

**Response (tested):**
```json
{
  "caldav.enable": "false",
  "enable_https": "false",
  "ftp.enable": "false",
  "graphql.enable": "false",
  "gzip.enable": "true",
  "hostname": "Parths-MacBook-Pro.local",
  "imap.enabled": "false",
  "imap.hostname": "imap.Parths-MacBook-Pro.local",
  "jwt.token.issuer": "daptin-019bee",
  "jwt.token.life.hours": "72",
  "language.default": "en",
  "limit.max_connections": "100",
  "http.read_header_timeout_seconds": "2",
  "http.idle_timeout_seconds": "30",
  "http.buffered_request_timeout_seconds": "30",
  "limit.rate": "{\"version\":\"default\"}",
  "rclone.retries": "5",
  "yjs.enabled": "true",
  "yjs.storage.path": "./storage/yjs-documents"
}
```

### Get Specific Value

```bash
curl http://localhost:6336/_config/backend/graphql.enable \
  -H "Authorization: Bearer $TOKEN"
```

**Response:** `false`

### Set Value (POST)

```bash
curl -X POST http://localhost:6336/_config/backend/my.setting \
  -H "Authorization: Bearer $TOKEN" \
  -d 'my_value'
```

**Response:** `my_value`

### Update Value (PUT)

```bash
curl -X PUT http://localhost:6336/_config/backend/my.setting \
  -H "Authorization: Bearer $TOKEN" \
  -d 'updated_value'
```

**Response:** `updated_value`

### Delete Value

```bash
curl -X DELETE http://localhost:6336/_config/backend/my.setting \
  -H "Authorization: Bearer $TOKEN"
```

After deletion, GET returns HTTP 404.

---

## What Requires Restart

Use the administrator-only [[Admin-Actions#restarting-daptin|restart action]] to
apply startup-loaded configuration, or restart through the process supervisor.
Changes to process arguments or environment also require updating that external
configuration.

### Requires Restart

- Enabling/disabling GraphQL (`graphql.enable`)
- Any route-level changes
- New schema files (`schema_*.json`, `schema_*.yaml`, or `schema_*.yml`)
- Port changes
- Database connection changes
- Database pool environment variables (see [[Database-Setup#connection-pool]])
- `limit.max_connections` (maximum concurrent HTTP requests across this server process)
- LLM body ceiling and probe concurrency (`llm.http.max_body_bytes`, `llm.health_probe_workers`); see [settings and bounds](#llm-transport-ceiling-and-probe-concurrency)
- HTTP header, idle, and buffered-body timeout changes (`http.read_header_timeout_seconds`, `http.idle_timeout_seconds`, `http.buffered_request_timeout_seconds`)

### Takes Effect Immediately

- `jwt.token.life.hours` - New tokens use new value
- `gzip.enable` - Compression

Application-defined keys take effect when their consumer reads them; storing a
value does not itself activate new behavior.

### HTTP connection deadlines

`http.read_header_timeout_seconds` (default `2`) limits the time to receive
request headers on both HTTP and HTTPS. It also bounds the TLS handshake.
`http.idle_timeout_seconds` (default `30`) limits how long a keep-alive
connection may wait for another request. Both values must be positive integer
seconds and take effect after a process restart.

`http.buffered_request_timeout_seconds` (default `30`) limits the complete body
read for buffered control requests. It must be a positive integer number of
seconds; invalid values prevent startup. Changes take effect after a restart.
The deadline applies to action and JSON:API writes, integration POSTs, state
machine starts, OAuth token/revoke/introspect forms, browser sign-in, aggregate
POSTs, configuration writes, asset upload completion, and GraphQL POSTs.
An expired read returns **408**, an oversized body returns **413**, and malformed
or interrupted input returns **400**. Rejected bodies do not reach the database
write or execution step. HTTP/1 connections carrying rejected bodies are closed.

These routes use `http.max_buffered_request_bytes` (default 10 MiB, maximum
16 MiB), except GraphQL and authenticated mail draft saves, which retain their
separate byte limits. OAuth forms, aggregate input, config values, and upload
completion metadata are read before their write/execution transactions open;
permission preflights release their connection before input is read, and writes
retain their normal permission checks.

Forms and control JSON are parsed directly through a byte-limited reader without
a middleware replay buffer. Any unread body tail must also pass the byte and time
limits before database work begins. Existing action, JSON:API, integration, and
GraphQL buffering remains where those paths need replayable input.

With the default settings, the form limit remains 10 MiB. Raising
`http.max_buffered_request_bytes` above 10 MiB also raises the accepted form size;
the configured reader supplies the limit instead of Go's implicit form limit.
Authorization or syntax errors can be returned before the entire body arrives.
For config writes and upload completion, the read deadline starts before the
short permission preflight, so that preflight consumes part of the time budget.

Successful body reads clear their read deadline before operation execution.
Long response streams and direct streaming/multipart file uploads retain their
existing behavior. This setting does not impose a server-wide body or response
deadline on other protocols. Header and idle deadlines alone do not limit how
long an active request body can take; apply appropriate network controls to
other exposed streaming services.

### LLM transport ceiling and probe concurrency

These two individual `backend` settings take effect when the runtime starts.
Changing them through the administrator-only config API requires a runtime
restart through the existing `world/restart_daptin` action, or a process restart.

| Key | Default | Valid values | Scope |
|---|---|---|---|
| `llm.http.max_body_bytes` | `16777216` (16 MiB) | Positive integer bytes, up to `9223372036854775807` | Raw LLM HTTP request-body ceiling, including JSON inference, multipart uploads and batch creation. |
| `llm.health_probe_workers` | `8` | Integer `1`–`64` | Aggregate health-probe concurrency across eligible deployments in this runtime. |

Missing settings are initialized to these defaults. Invalid stored values prevent
gateway startup; they are not silently replaced. Config writes store the value,
and validation occurs at startup. A running gateway retains its captured settings.

For example, set a 32 MiB body ceiling with the existing config endpoint:

```bash
curl -X PUT http://localhost:6336/_config/backend/llm.http.max_body_bytes \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: text/plain" \
  --data '33554432'
```

Oversized LLM HTTP bodies return **413** before inference or file/batch creation.
The body ceiling protects parsing before a model is known; it does not set a
model's input-token policy or change direct action/agent invocation limits.
Probe concurrency does not alter deployment-specific probe enablement, interval,
timeout or failure thresholds. Normal requests continue to use the same gateway
while probes run.

Inference deadlines remain on `llm_model.invocation_policy`; this adds no global
inference timeout. For model/deployment policies and the current keepalive and
finalization defaults, see [[LLM-Providers#scoped-invocation-and-circuit-settings]].

---

## Known Issues

### Restart ownership

The administrator-only `world/restart_daptin` action requests a graceful restart
of processes sharing its configured database, through their existing readiness
and drain lifecycle. See
[[Admin-Actions#restarting-daptin]] for the curl command and readiness checks.
A supervisor restart through the normal shutdown signal remains available.

---

## Command-Line Flags (Tested)

### Port

```bash
./daptin -port :8080
```

**Tested:** Server listens on port 8080, `/ping` returns `pong`.

### Database Connection

```bash
./daptin -db_connection_string ./myapp.db
```

**Tested:** Creates SQLite database at specified path.

### Log Level

```bash
./daptin -log_level debug
```

**Tested:** Shows `DEBU` log messages in addition to `INFO` and `WARN`.

Valid values: `debug`, `info`, `warn`, `error`

### Runtime Mode

```bash
./daptin -runtime release
```

**Tested values:**

| Mode | Effect |
|------|--------|
| `release` | Default. Standard logging, no debug features |
| `debug` | Verbose Gin framework logging |
| `test` | Test mode (minimal output) |
| `profile` | Creates CPU/heap profile dump files |

**Profile mode** creates files in current directory:
- `daptin_hostname_profile_cpu.0` - CPU profile
- `daptin_hostname_profile_heap.0` - Heap profile

---

## Environment Variables (Tested)

### DAPTIN_PORT

```bash
DAPTIN_PORT=:9090 ./daptin
```

**Tested:** Server listens on port 9090. Overrides default port.

### DAPTIN_SCHEMA_FOLDER

```bash
DAPTIN_SCHEMA_FOLDER=/path/to/schemas ./daptin
```

**Tested:**
1. Created `/tmp/test-schemas/schema_mytest.yaml`:
   ```yaml
   Tables:
     - TableName: test_products
       Columns:
         - Name: name
           ColumnType: label
           DataType: varchar(200)
         - Name: price
           ColumnType: measurement
           DataType: int
   ```

2. Started server:
   ```bash
   DAPTIN_SCHEMA_FOLDER=/tmp/test-schemas ./daptin
   ```

3. Server logs show:
   ```
   Found files to load: [/tmp/test-schemas/schema_mytest.yaml]
   Process file: /tmp/test-schemas/schema_mytest.yaml
   ```

4. API confirms table exists:
   ```bash
   curl http://localhost:6336/api/test_products
   # Returns: {"data":[],...}  (empty but table exists)
   ```

5. Creating records works:
   ```bash
   curl -X POST http://localhost:6336/api/test_products \
     -H "Authorization: Bearer $TOKEN" \
     -H "Content-Type: application/vnd.api+json" \
     -d '{"data":{"type":"test_products","attributes":{"name":"Widget","price":999}}}'
   # Returns: created record with id, reference_id, timestamps
   ```

**Schema file naming:** Must match pattern `schema_*.json`, `schema_*.yaml`, or `schema_*.yml`

### DAPTIN_GOMAXPROCS

```bash
DAPTIN_GOMAXPROCS=4 ./daptin
```

**Tested:** Sets Go runtime GOMAXPROCS (max CPU cores to use). Default is number of CPU cores. Set to `0` to use Go's default behavior.

### TZ

```bash
TZ=America/New_York ./daptin
```

**Tested:** Sets server timezone. Logs show: `Setting timezone: America/New_York`. Affects timestamp display and scheduling.

**Common timezones:**
- `America/New_York` (US Eastern)
- `America/Los_Angeles` (US Pacific)
- `Europe/London` (UK)
- `Asia/Tokyo` (Japan)
- `UTC` (Default if not set)

### DAPTIN_LOG_LOCATION

```bash
DAPTIN_LOG_LOCATION=/tmp/daptin-custom.log ./daptin
```

**Tested:** Sets log file path. Logs written to both file and stdout. Supports variable substitution:
- `${HOSTNAME}` - Server hostname
- `${PID}` - Process ID

**Example:**
```bash
DAPTIN_LOG_LOCATION=/var/log/daptin-${HOSTNAME}-${PID}.log ./daptin
# Creates: /var/log/daptin-myserver-12345.log
```

### DAPTIN_LOG_MAX_SIZE

```bash
DAPTIN_LOG_MAX_SIZE=5 ./daptin
```

**Tested:** Maximum log file size in megabytes before rotation. Default: `10`.

### DAPTIN_LOG_MAX_BACKUPS

```bash
DAPTIN_LOG_MAX_BACKUPS=3 ./daptin
```

**Tested:** Number of old log files to keep. Default: `10`.

### DAPTIN_LOG_MAX_AGE

```bash
DAPTIN_LOG_MAX_AGE=2 ./daptin
```

**Tested:** Maximum days to keep old log files. Default: `7`.

**Complete log rotation example:**
```bash
DAPTIN_LOG_LOCATION=/var/log/daptin.log \
DAPTIN_LOG_MAX_SIZE=5 \
DAPTIN_LOG_MAX_BACKUPS=3 \
DAPTIN_LOG_MAX_AGE=7 \
./daptin
```

**Result:** Logs rotate when reaching 5MB, keep 3 backups, delete files older than 7 days.

### DAPTIN_DB_CONNECTION_STRING

```bash
DAPTIN_DB_CONNECTION_STRING=/tmp/test-db.db ./daptin
```

**Tested:** Sets database path (SQLite) or connection string (MySQL/PostgreSQL). Overrides `-db_connection_string` flag.

**Examples:**
```bash
# SQLite
DAPTIN_DB_CONNECTION_STRING=./myapp.db

# MySQL
DAPTIN_DB_CONNECTION_STRING="user:password@tcp(localhost:3306)/daptin"

# PostgreSQL
DAPTIN_DB_CONNECTION_STRING="host=localhost port=5432 user=daptin password=secret dbname=daptin sslmode=disable"
```

**Note:** MySQL/PostgreSQL require `-db_type` flag as well.

---

## Additional Command-Line Flags (Tested)

### local_storage_path

```bash
./daptin -local_storage_path /tmp/custom-storage
```

For file columns, this sets the initial `root_path` when Daptin creates the
default `localstore`. An existing store uses its saved `root_path`. See
[[Cloud-Storage-Complete-Guide#restoring-a-sqlite-workspace-to-a-new-storage-path|Restoring a SQLite workspace to a new storage path]]
to update that path after a move.

To skip creating the default store, start Daptin with `;`.

```bash
./daptin -local_storage_path ";"
```

### dashboard

```bash
./daptin -dashboard /path/to/dashboard/dist
```

**Tested:** Sets custom path for web dashboard files. Default: `daptinweb` (embedded). Useful for custom dashboards or local development.

Dashboard request paths are normalized within the dashboard root. Root-escaping
traversal paths return HTTP 404 before cached content or files are served,
including when a source build loads an on-disk go.rice dashboard. Normal static
assets and dashboard SPA routes remain available.

### profile_dump_path

```bash
./daptin -runtime profile -profile_dump_path /tmp/profile-data/
```

**Tested:** Directory for CPU/heap profile dumps in profile mode. Creates files:
- `daptin_{hostname}_profile_cpu.0`
- `daptin_{hostname}_profile_heap.0`

### profile_dump_period

```bash
./daptin -runtime profile -profile_dump_period 5
```

**Tested:** Minutes between profile dumps in profile mode. Default: `5`.

### port_variable

```bash
MY_CUSTOM_PORT=:9999 ./daptin -port_variable MY_CUSTOM_PORT
```

**Tested:** Name of environment variable to read port from. Default: `DAPTIN_PORT`. Server logs show: `Looking up variable [MY_CUSTOM_PORT] for port: :9999`.

**Use case:** Deploy same binary to different environments with different port env var names.

### database_url_variable

```bash
MY_DB_PATH=/tmp/mydb.db ./daptin -database_url_variable MY_DB_PATH
```

**Tested:** Name of environment variable to read database connection string from. Default: `DAPTIN_DB_CONNECTION_STRING`.

---

## HTTPS/TLS Configuration

HTTPS is controlled via database configuration and certificates. See [[TLS-Certificates|TLS-Certificates.md]] for complete TLS setup guide.

### Enable HTTPS

```bash
# Set enable_https config value
curl -X POST http://localhost:6336/_config/backend/enable_https \
  -H "Authorization: Bearer $TOKEN" \
  -d 'true'

# Restart server
./scripts/testing/test-runner.sh stop && ./scripts/testing/test-runner.sh start
```

**Tested:** HTTPS server starts on port 6443 (default). Check with:
```bash
lsof -i :6443
```

### Change HTTPS Port

```bash
./daptin -https_port :8443
```

**Default:** `:6443`

**Note:** Requires certificates in database and `enable_https=true`. See [[TLS-Certificates|TLS-Certificates.md]] for certificate generation.

---

## Olric Clustering Configuration

Daptin uses Olric for distributed caching. These flags configure clustering across multiple Daptin instances.

### olric_peers

```bash
./daptin -olric_bind_addr 192.168.1.12 -olric_peers "192.168.1.10:5337,192.168.1.11:5337"
```

**Format:** Comma-separated list of `ip:membership_port` addresses of other Daptin instances. The membership port is `olric_port + 1`.

### olric_port

```bash
./daptin -olric_port 5336
```

**Default:** `5336`

**Purpose:** Port for Olric cluster communication. The membership/gossip port is automatically derived as `olric_port + 1` (e.g., 5336 gives membership port 5337).

### olric_bind_addr

```bash
./daptin -port 127.0.0.1:6336 -olric_bind_addr 127.0.0.1
```

**Default:** `127.0.0.1` when neither static peers nor a DNS seed is configured.

**Purpose:** Bind both the embedded Olric TCP listener and its membership listener. With `-olric_peers` or `-olric_seed`, set a specific node IP here or in `DAPTIN_OLRIC_BIND_ADDR`. Startup rejects wildcard addresses such as `0.0.0.0` and `::`. See [[Clustering#network-trust-boundary|Network Trust Boundary]] for cluster network requirements.

### olric_seed

```bash
./daptin -olric_bind_addr "$POD_IP" -olric_seed "daptin-headless.default.svc.cluster.local"
```

**Default:** `""` (disabled)

**Purpose:** DNS hostname for automatic peer discovery. Daptin resolves the A records for this hostname and uses the returned IPs as cluster peers. This is the preferred method for Kubernetes (headless service) and Docker Compose deployments where peer IPs are not known in advance.

When set, `-olric_peers` is not required -- peers are discovered dynamically via DNS.

### olric_env

```bash
./daptin -olric_env lan
```

**Options:**
- `local` - Local testing timing profile (default)
- `lan` - Local area network timing profile
- `wan` - Wide area network timing profile

**Effect:** Adjusts timeouts and retry behavior for network latency. All profiles use the same address rules described under [`olric_bind_addr`](#olric_bind_addr).

**Example multi-node setup:**

**Node 1:**
```bash
./daptin -olric_bind_addr 192.168.1.10 -olric_peers "192.168.1.11:5337" -olric_port 5336 -olric_env lan
```

**Node 2:**
```bash
./daptin -olric_bind_addr 192.168.1.11 -olric_peers "192.168.1.10:5337" -olric_port 5336 -olric_env lan
```

**Logs show:** `olric peers: [192.168.1.11:5337]`

---

## MySQL / PostgreSQL Databases (Tested ✓)

Daptin supports MySQL and PostgreSQL for production deployments requiring concurrent access or larger datasets.

###MySQL/MariaDB

**Tested with MariaDB 10.11** (MySQL-compatible)

```bash
# Start MySQL container for testing
docker run -d --name daptin-mysql \
  -e MYSQL_ROOT_PASSWORD=password \
  -e MYSQL_DATABASE=daptin_db \
  -e MYSQL_USER=daptin \
  -e MYSQL_PASSWORD=password \
  -p 3306:3306 \
  mariadb:10.11

# Start Daptin with MySQL
./daptin -db_type mysql \
  -db_connection_string "daptin:password@tcp(localhost:3306)/daptin_db"
```

**Connection String Format:**
```
username:password@tcp(hostname:port)/database_name
```

**Example:**
```
daptin:secret@tcp(mysql.example.com:3306)/production_db
```

**Key Differences from SQLite:**
- Max Open Connections: `50` (vs `1` for SQLite)
- Supports true concurrent writes from multiple Daptin instances
- All standard tables created successfully
- Some SQL syntax differences handled automatically by statementbuilder

**Verified Operations:**
- ✓ Table creation and schema initialization
- ✓ User signup and authentication
- ✓ CRUD operations via REST API
- ✓ Data persistence across restarts

### PostgreSQL

**Tested with PostgreSQL 15**

```bash
# Start PostgreSQL container
docker run -d --name daptin-postgres \
  -e POSTGRES_PASSWORD=password \
  -e POSTGRES_DB=daptin_db \
  -e POSTGRES_USER=daptin \
  -p 5432:5432 \
  postgres:15

# Start Daptin with PostgreSQL
./daptin -db_type postgres \
  -db_connection_string "host=localhost port=5432 user=daptin password=password dbname=daptin_db sslmode=disable"
```

**Connection String Format:**
```
host=hostname port=5432 user=username password=password dbname=database_name sslmode=disable
```

**For SSL/TLS connections:**
```
host=hostname port=5432 user=username password=password dbname=database_name sslmode=require
```

**Key Differences from SQLite:**
- Max Open Connections: `50` (vs `1` for SQLite)
- Native support for concurrent connections
- Better performance for complex queries
- JSONB support for efficient JSON storage

**Verified Operations:**
- ✓ Table creation and schema initialization
- ✓ User signup and authentication
- ✓ CRUD operations via REST API
- ✓ Data persistence across restarts
- ✓ Concurrent access from multiple clients

### Database Comparison

| Feature | SQLite | MySQL/MariaDB | PostgreSQL |
|---------|--------|---------------|------------|
| Setup Complexity | Simple (file-based) | Moderate (server required) | Moderate (server required) |
| Concurrent Writes | Limited (1 connection) | Excellent (50 connections) | Excellent (50 connections) |
| Production Ready | Development only | Yes | Yes |
| Clustering Support | No | Yes (with Olric) | Yes (with Olric) |
| File Size Limit | ~281 TB | Server dependent | Server dependent |
| Best For | Development, prototyping | Production, web apps | Production, complex queries |

For multi-node setup and verification, see [[Clustering]].

---

## WebRTC

Native RTC is disabled by default. Configure `rtc.enabled` and `rtc.config` through the backend settings API; changes apply automatically through each node's RTC lifecycle. Signaling shares HTTP(S); media requires the configured UDP port. See [Native WebRTC](WebRTC.md) for room permissions, TURN credentials, actions, limits, and the browser example.

WebRTC nodes advertise their own backend-configured endpoint through expiring
Olric entries. Set `endpoint` and optional `turn.public_ip`/`turn.hostname` in
`/_config/backend/rtc.node.<OLRIC_MEMBER>`; these settings apply live on that
node through the RTC refresh lifecycle. Endpoint and TURN advertised-address changes preserve calls; listener and policy edits drain and rebind only the local RTC component.
Invalid updates keep the working settings. Shared `rtc.config` changes
also apply automatically on affected nodes; see the canonical [RTC configuration lifecycle](WebRTC-Cluster-Forwarding.md#configure-the-nodes).
Peers discover endpoints automatically; no `rtc.config.nodes` or node-key map
is accepted. [Cluster setup](WebRTC-Cluster-Forwarding.md) covers the lifecycle
and harness. Common limits and TURN bind/credential settings remain in
`rtc.config`. WebRTC environment variables are not read.

Native `rtc.config.turn` adds UDP/TCP/TLS relay listeners using the existing
credential and certificate resources. See the
[complete deployment and application guide](WebRTC-Applications.md).

Backend `rtc.config.p2p_rooms` selects direct rooms; `rtc.config.rtp_sources`
binds native camera/microphone ingress. See [Direct Peers and RTP Sources](WebRTC-Peers-Sources.md).

## Not Yet Tested

- **FTP/CalDAV servers:** Runtime configuration values (documented in respective feature docs)

**Note:** SMTP and IMAP are documented separately in [[SMTP-Server|SMTP-Server.md]] and [[IMAP-Support|IMAP-Support.md]].

Backend `media.config` binds media actions to existing gateway models and the server FFmpeg executable. It takes effect on runtime restart; file transcription works with RTC disabled. See [Media Workflows](Media-Workflows.md).
