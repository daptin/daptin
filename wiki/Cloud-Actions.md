# Cloud Actions

Daptin exposes cloud operations as actions on `cloud_store` and `site`
resources. These routes enter the same action permission and resource context
as other Daptin operations.

## Operational boundaries

- Set `cloud_store.credential_name` to the credential row's exact `name`.
  Cloud-storage operations use this name as their sole credential selector and
  reject missing or unavailable remote-store credentials before invoking
  rclone.
- An HTTP 200 response from `delete_path` may mean that asynchronous rclone
  work was accepted, not that it completed. Verify the resulting object state
  with `list_files` or the provider API.
- The log line `rclone session exitcode - 1` is not sufficient by itself to
  classify an operation. Inspect the surrounding provider error and the actual
  object state.

The public action names below come from the action definitions. Names such as
`cloudstore.file.upload` are internal performers, not public routes.

## Cloud-store actions

All cloud-store actions are instance actions. Pass the store's public
`reference_id` as `cloud_store_id`; do not use an internal numeric ID.

### check_read_access

Call this action after saving a local or S3-compatible cloud store. It checks
whether Daptin can list the saved root using the store's configuration and
credential. The caller needs permission to execute the action on the store.

```http
POST /action/cloud_store/check_read_access
Authorization: Bearer <token>
Content-Type: application/json

{"attributes":{"cloud_store_id":"<cloud_store reference_id>"}}
```

After Daptin authorizes the action, HTTP 200 carries the check result. Read
`Attributes.status` from the `cloudstore.read.check` response. For example,
a successful listing returns the following response.

```json
[
  {
    "ResponseType": "cloudstore.read.check",
    "Attributes": {
      "reference_id": "00000000-0000-4000-8000-000000000001",
      "status": "listable"
    }
  }
]
```

| Status | Meaning |
| --- | --- |
| `listable` | Daptin can list the root, including an empty directory or S3 prefix. |
| `root_missing` | The filesystem or provider reported that the configured directory or bucket is missing or is a file. |
| `access_denied` | The filesystem or provider denied the listing. |
| `provider_unavailable` | A connection, timeout, or provider error prevented the check. |
| `configuration_invalid` | Daptin could not use the saved root or credential configuration. |

Use `listable` to report that Daptin can list the configured root. Download and
write permissions require their own checks. This action reads the saved
configuration on each call, so you can run it immediately after saving a store
and before restarting Daptin, activating a site, or creating a Drive binding.
The response carries only the reference and status.

### upload_file

```bash
curl -X POST http://localhost:6336/action/cloud_store/upload_file \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  --data-binary '{
    "attributes": {
      "cloud_store_id": "CLOUD_STORE_REFERENCE_ID",
      "path": "/uploads",
      "file": [{"name":"document.pdf","file":"data:application/pdf;base64,..."}]
    }
  }'
```

ZIP uploads are extracted with the shared byte and entry limits described in
[[Asset-Columns#zip-extraction|ZIP extraction]].

### delete_path

```bash
curl -X POST http://localhost:6336/action/cloud_store/delete_path \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  --data-binary '{"attributes":{"cloud_store_id":"CLOUD_STORE_REFERENCE_ID","path":"/uploads/old-file.pdf"}}'
```

The response is a queue/dispatch acknowledgement. Verify that the
object is absent.

### create_folder

```bash
curl -X POST http://localhost:6336/action/cloud_store/create_folder \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  --data-binary '{"attributes":{"cloud_store_id":"CLOUD_STORE_REFERENCE_ID","path":"/uploads/2024","name":"january"}}'
```

### move_path

```bash
curl -X POST http://localhost:6336/action/cloud_store/move_path \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  --data-binary '{"attributes":{"cloud_store_id":"CLOUD_STORE_REFERENCE_ID","source":"/uploads/old-name.pdf","destination":"/archive/new-name.pdf"}}'
```

`move_path` completes before returning success. A failed or missing-source move
returns an error, and Daptin confirms the destination exists before reporting
success.

### create_site

```bash
curl -X POST http://localhost:6336/action/cloud_store/create_site \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  --data-binary '{"attributes":{"cloud_store_id":"CLOUD_STORE_REFERENCE_ID","site_type":"static","path":"static-website","hostname":"static.example.com"}}'
```

## Site actions

`get_file`, `list_files`, and `sync_site_storage` are instance actions on
`site`; pass `site_id` as a public reference ID.

```bash
curl -X POST http://localhost:6336/action/site/list_files \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  --data-binary '{"attributes":{"site_id":"SITE_REFERENCE_ID","path":"/assets"}}'

curl -X POST http://localhost:6336/action/site/get_file \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  --data-binary '{"attributes":{"site_id":"SITE_REFERENCE_ID","path":"/index.html"}}'

curl -X POST http://localhost:6336/action/site/sync_site_storage \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  --data-binary '{"attributes":{"site_id":"SITE_REFERENCE_ID"}}'
```

Site sync copies the backing store into the site's local cache. FTP edits use
the configured backing store; see [[FTP-Server]].

## Credential configuration

Credential content is an encrypted JSON string containing rclone-compatible
fields:

```bash
curl -sS -X POST http://localhost:6336/api/credential \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/vnd.api+json' \
  --data-binary '{"data":{"type":"credential","attributes":{"name":"minio-creds","content":"{\"type\":\"s3\",\"provider\":\"Minio\",\"env_auth\":\"false\",\"access_key_id\":\"ACCESS_KEY\",\"secret_access_key\":\"SECRET_KEY\",\"endpoint\":\"http://minio:9000\",\"region\":\"us-east-1\"}"}}}'

curl -sS -X POST http://localhost:6336/api/cloud_store \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/vnd.api+json' \
  --data-binary '{"data":{"type":"cloud_store","attributes":{"name":"minio-store","store_type":"s3","store_provider":"s3","credential_name":"minio-creds","root_path":"minio-store:bucket-name","store_parameters":"{}"}}}'
```

Create the bucket before invoking an action. For self-hosted HTTPS endpoints,
install the endpoint CA in Daptin's trust store; do not disable certificate
verification for production. Restart Daptin after adding or changing a cloud
store because runtime storage composition occurs at startup.

## Asset columns

`column.storage.sync` is an internal performer used by the resource lifecycle,
not a second public cloud API. Configure an asset column's
`ForeignKeyData.Namespace` and create/update rows through the resource API so
validation, ownership, permissions, audit, events, cache invalidation, and
metering stay on the canonical resource path.
