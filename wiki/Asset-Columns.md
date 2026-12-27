# Asset Columns

**Tested ✓** - Inline, cloud storage, and image processing verified on 2026-01-26

File and media handling in Daptin.

## Two Storage Modes

Daptin supports two ways to store files:

1. **Inline (Default)** - Files stored as base64 in database column
2. **Cloud Storage** - Files stored in external storage (S3, GCS, local filesystem)

Cloud columns reference a shared storage namespace. For private uploads from
mutually untrusted users, use
[[Asset-Columns#private-cloud-uploads-through-constrained-actions|constrained upload actions]]
that control attachment metadata and withhold direct writes.

## Asset Column Types

| Type | Description | Storage |
|------|-------------|---------|
| `file` | General file upload | Inline base64 |
| `image` | Image asset storage | Inline base64 |
| `video` | Video asset storage | Inline base64 |
| `blob` | Binary data | Inline base64 |

**Note:** For large files, use Cloud Storage instead of inline storage.
`image`, `video`, and restricted `file.<extension>` columns require a filename
and declared MIME type. Daptin checks the allowed extension and compares its
MIME type against Daptin's built-in extension mappings before storing a resource
or accepting a direct upload. Host MIME files and registry settings do not affect
validation. Image and video extensions require a known matching media MIME type.
Supported image suffixes are `avif`, `bmp`, `gif`, `ico`, `jpeg`, `jpg`, `png`,
`tif`, `tiff`, and `webp`. Supported video suffixes are `avi`, `m4v`, `mkv`,
`mov`, `mp4`, `mpeg`, `mpg`, `ogv`, and `webm`. An explicitly allowed file
suffix without a built-in mapping requires a valid declared MIME type but has
no extension-to-MIME comparison.
If a file object uses a data URL, its MIME type must also agree. A mismatch or
missing metadata returns HTTP 400. Plain `file` and `file.*` columns are
unrestricted. These checks use metadata; they do not verify the file's bytes.
Presigned uploads check metadata when the upload is initialized; completing the
upload does not inspect the stored object to confirm its format.
Inline binary values have no file metadata and keep their existing behavior;
these checks apply to file-object arrays and direct uploads.

## Safe Asset Responses

`GET /asset/{table}/{reference_id}/{column}` uses bounded content inspection to
choose a response type. PNG, JPEG, GIF, WebP, AIFF, MPEG audio, MIDI, Ogg,
WAV, AVI, MP4, and WebM can render inline. Other files, including SVG, HTML,
XML, JavaScript, and PDF, download as `application/octet-stream`. An uploaded
filename or declared MIME type cannot enable inline rendering. This policy
also applies to files uploaded before an upgrade and to cached responses.

Asset responses include `X-Content-Type-Options: nosniff` and
`Content-Security-Policy: sandbox; default-src 'none'`. Byte-detected audio and
video use `sandbox allow-same-origin; default-src 'none'; media-src 'self'` so
native players can load authenticated streams; scripts remain disabled.
Markdown previews remain escaped HTML under the strict sandbox. Image
processing continues to return server-encoded raster images.

SVG filenames and MIME declarations are rejected in `image` columns with
HTTP 400. Use a general `file` column when an SVG must be stored and downloaded.

Asset GET requests retain normal Daptin authentication through the bearer
header, `token` query parameter, or session cookie, in that order. Table and
row permissions still govern access. Query-token links cannot enable active
content rendering; the response policy applies independently of authentication.

## Defining Asset Columns

```yaml
Tables:
  - TableName: product
    Columns:
      - Name: photo
        DataType: text
        ColumnType: image

      - Name: attachment
        DataType: text
        ColumnType: file
```

## Uploading Files (Inline Storage)

### File Data Format

Asset columns expect an **array of file objects**, each containing:

| Field | Required | Description |
|-------|----------|-------------|
| `name` | Yes | Filename with extension |
| `file` | Yes | Data URL: `data:mimetype;base64,CONTENT` |
| `type` | For restricted columns | MIME type (e.g., `image/png`) |

### Upload Example

```bash
# Encode file to base64
IMG_BASE64=$(base64 < /path/to/image.png | tr -d '\n')

curl -X POST http://localhost:6336/api/product \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/vnd.api+json" \
  -d '{
    "data": {
      "type": "product",
      "attributes": {
        "name": "Widget",
        "photo": [
          {
            "name": "product-photo.png",
            "file": "data:image/png;base64,'"$IMG_BASE64"'",
            "type": "image/png"
          }
        ]
      }
    }
  }'
```

**Response:**
```json
{
  "data": {
    "type": "product",
    "id": "019bf4b2-f2b4-767c-b174-825880ac0fac",
    "attributes": {
      "name": "Widget",
      "photo": "[{\"file\":\"data:image/png;base64,iVBOR...\",\"name\":\"product-photo.png\",\"type\":\"image/png\"}]"
    }
  }
}
```

**Note:** The response stores files as a JSON string. Parse it to access individual files.

## Accessing Inline Files

For inline storage, files are returned as a JSON string containing the array:

```bash
curl http://localhost:6336/api/product/ID \
  -H "Authorization: Bearer $TOKEN"
```

```json
{
  "data": {
    "attributes": {
      "photo": "[{\"file\":\"data:image/png;base64,iVBOR...\",\"name\":\"product-photo.png\",\"type\":\"image/png\"}]"
    }
  }
}
```

Parse and decode to use the file:

```javascript
// JavaScript example
const photoData = JSON.parse(response.data.attributes.photo);
const base64Content = photoData[0].file.split(',')[1];
// Use base64Content as needed
```

---

## Cloud Storage (For Large Files)

For files larger than a few KB, use cloud storage instead of inline.

See [[Cloud-Storage|Cloud Storage]] for setup instructions.

### How Cloud Storage Works

1. Create a `cloud_store` record (S3, GCS, local filesystem)
2. Define column with `ForeignKeyData` pointing to cloud store
3. Files are uploaded to storage; only metadata is stored in DB

### ZIP extraction

REST create/update attachments and the cloud-store `upload_file` action extract
files whose names end in `.zip` into the configured shared storage namespace.
The archive itself is copied too. Direct streaming uploads store the supplied
bytes without extracting them.

ZIP extraction is limited to **1 GiB of expanded file data and 10,000 archive
entries across all ZIPs in one upload performer call**. Directory entries and
repeated names count toward the entry limit; actual decompressed bytes count
toward the size limit. Exceeding either limit returns HTTP 413 before any files
from that call are copied into storage. Archive permission bits are not applied;
extracted files use server-controlled permissions.

Staging is removed when the background transfer finishes or fails. A successful
queue response acknowledges dispatch; it does not confirm the transfer completed.
An abrupt process termination can still leave staging for operator cleanup.

Extracted members are shared storage objects, not additional row attachments.
Deleting the uploading row does not remove those members. Manage published
content through the configured store and its permissioned cloud actions; see
[[Cloud-Actions]] and the shared namespace explanation below.

### Define Cloud Storage Column

Configure cloud storage at schema level using `ForeignKeyData`:

```json
{
  "Tables": [
    {
      "TableName": "product",
      "Columns": [
        {
          "Name": "photo",
          "DataType": "text",
          "ColumnType": "file",
          "IsForeignKey": true,
          "ForeignKeyData": {
            "DataSource": "cloud_store",
            "Namespace": "my-storage",
            "KeyName": "photo"
          }
        }
      ]
    }
  ]
}
```

#### ForeignKeyData Configuration

| Field | Required | Description |
|-------|----------|-------------|
| `DataSource` | Yes | Must be `"cloud_store"` to trigger cloud storage logic |
| `Namespace` | Yes | Name of the `cloud_store` record (matches `name` column in cloud_store table) |
| `KeyName` | Yes | Subfolder within cloud storage root path. Files stored at `{root_path}/{KeyName}/` |

### Built-in Mail Message Storage

The built-in `mail.mail` and `outbox.mail` columns use the same file-column
storage path as any other table column. There is no separate mail storage
configuration key. Point those columns at a `cloud_store` by setting
`IsForeignKey: true` and `ForeignKeyData.DataSource: cloud_store`.

```yaml
Tables:
  - TableName: mail
    Columns:
      - Name: mail
        ColumnName: mail
        DataType: blob
        ColumnType: gzip
        IsForeignKey: true
        ForeignKeyData:
          DataSource: cloud_store
          Namespace: mail-storage
          KeyName: mail-messages

  - TableName: outbox
    Columns:
      - Name: mail
        ColumnName: mail
        DataType: blob
        ColumnType: gzip
        IsForeignKey: true
        ForeignKeyData:
          DataSource: cloud_store
          Namespace: mail-storage
          KeyName: outbox-messages
```

`Namespace` must match the `name` of an existing `cloud_store`. `KeyName` is
the folder/prefix under that store. Daptin stores the raw RFC 822 message body
as a `message/rfc822` `.eml` object and keeps the normal mail metadata, flags,
UID, spam fields, mailbox relation, and usergroup relations in the database.

SMTP delivery, IMAP `FETCH`, `COPY`, `APPEND`, and outbox processing all use
this column configuration. If the column is not configured with
`ForeignKeyData.DataSource: cloud_store`, Daptin stores the message body in the
database column.

To read the stored message body through the JSON:API, include the `mail`
relation so the file content is loaded from the configured store. The same
query form works for list endpoints and single-row endpoints:

```bash
curl "http://localhost:6336/api/mail/$MAIL_ID?included_relations=mail" \
  -H "Authorization: Bearer $TOKEN"
```

Without `included_relations=mail`, the API response contains the stored file
metadata but not the file contents.

If you configure these built-in mail columns for cloud storage after messages
already exist, existing database-backed base64 values are still readable.
Daptin returns them as inline `message/rfc822` `.eml` file payloads on API
reads, and IMAP `COPY` stores copied messages through the current column
configuration.

**Path Construction:**
```
Final path = cloud_store.root_path + "/" + ForeignKeyData.KeyName + "/" + [file.path] + "/" + file.name
```

Example with `root_path="/tmp/storage"` and `KeyName="photo"`:
- `/tmp/storage/photo/image.png`
- `/tmp/storage/photo/thumbnails/thumb.png` (if `path: "thumbnails"` is set)

### File Object Fields

#### Input Fields (when creating/updating)

| Field | Required | Description |
|-------|----------|-------------|
| `name` | Yes | Filename with extension (e.g., `"image.png"`) |
| `file` | Yes | Data URL containing base64 content: `data:mimetype;base64,CONTENT` |
| `contents` | Alt | Alternative to `file` - just the base64 content without data URL prefix |
| `type` | For restricted columns | MIME type (e.g., `"image/png"`). |
| `path` | No | Subdirectory within cloud storage. Allows organizing files in folders. |

#### Output Fields (in API response)

| Field | Description |
|-------|-------------|
| `name` | Filename |
| `type` | MIME type |
| `size` | File size in bytes (computed from decoded content) |
| `md5` | MD5 hash of file content (for integrity/deduplication) |
| `path` | Subdirectory path (empty string if not specified) |
| `src` | Same as `name` - used by frontend for display |

**Note:** The `file`/`contents` fields are **removed** from the stored data. Only metadata is kept in the database.
Malformed base64 is rejected with HTTP 400; it does not create an asset. A valid empty payload creates a zero-byte file. MIME metadata is optional for unrestricted `file` columns. Restricted columns require a separate `type` field; if a data URL supplies a MIME type, it must match.

### Upload Example

```bash
curl -X POST http://localhost:6336/api/product \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/vnd.api+json" \
  -d '{
    "data": {
      "type": "product",
      "attributes": {
        "name": "Widget",
        "photo": [
          {
            "name": "product-photo.png",
            "file": "data:image/png;base64,'"$IMG_BASE64"'",
            "type": "image/png"
          }
        ]
      }
    }
  }'
```

### Using the Path Field

Organize files into subdirectories:

```json
{
  "photo": [
    {
      "name": "original.png",
      "file": "data:image/png;base64,...",
      "path": "originals"
    },
    {
      "name": "thumb.png",
      "file": "data:image/png;base64,...",
      "path": "thumbnails"
    }
  ]
}
```

Results in cloud storage:
```
/root_path/KeyName/originals/original.png
/root_path/KeyName/thumbnails/thumb.png
```

### Cloud Storage Response Format

When cloud storage is configured, API returns metadata (not base64):

```json
{
  "data": {
    "attributes": {
      "photo": [
        {
          "name": "product-photo.png",
          "type": "image/png",
          "size": 70,
          "md5": "02c4278e5dc76862c17c04b3bd51946d",
          "src": "product-photo.png"
        }
      ]
    }
  }
}
```

**Note:** The `file` field (base64 content) is removed from the response.

### Asset Endpoint (Cloud Storage Only)

Access files directly via the asset endpoint:

```
GET http://localhost:6336/asset/{table}/{record_id}/{column}
```

Example:
```bash
curl -o photo.png "http://localhost:6336/asset/product/019bf4b7-3cb9-7c11-9b75-fdddd94daeec/photo" \
  -H "Authorization: Bearer $TOKEN"
```

**Note:** This endpoint only works with cloud storage, not inline base64.

For an existing row with a cloud-store file column, upload a file directly:

```bash
curl -X POST "http://localhost:6336/asset/product/$PRODUCT_ID/photo/upload" \
  -H "Authorization: Bearer $TOKEN" \
  -F 'file=@photo.png;type=image/png'
```

The response reports `status: completed` only after the file has been stored
and its metadata attached to the row. Read a particular attachment with
`GET /asset/product/$PRODUCT_ID/photo?file=photo.png`.

Delete an attached file using that same `file` selector:

```bash
curl -X DELETE "http://localhost:6336/asset/product/$PRODUCT_ID/photo/upload?file=photo.png" \
  -H "Authorization: Bearer $TOKEN"
```

DELETE returns 202 after removing the row attachment and queuing storage
deletion through Daptin's file-delete action. It is safe to repeat (204 when
the attachment is already absent). If the column contains only one file, `file` may be omitted;
if two attachments share a name, include `path` from the chosen row metadata
entry as well. `index` may also be supplied with `file` and `path`; the path
keeps a repeated request from selecting a different file after the array
shrinks. These values only select a row attachment, not an arbitrary storage
path. Deleting a pending upload is not supported.

For a direct-to-S3 upload, start with `POST .../upload?operation=init&filename=photo.png`
and `X-File-Size`/`X-File-Type` headers. PUT the bytes to the returned
`presigned_data.presigned_url`, then POST the returned `complete_url` with your
Daptin bearer token. Completion looks up the pending row entry by `upload_id`,
checks that the object exists, and attaches its actual size. For an upload over
100 MiB, use the returned `get_part_url` with `part_number` for each part, then
POST `complete_url` with JSON `parts` entries containing `part_number` and
`etag`. The URLs are valid for one hour.

The S3 credential's `endpoint` must be reachable by the client using the
presigned URL. If Daptin reaches storage through an internal address, set
`public_endpoint` in the same credential to the client-reachable address;
Daptin signs against that address. Do not rewrite a signed URL's host.

#### Authorization & Permissions

Upload completion requests (`POST .../upload?operation=complete`) use the
buffered request byte limit and read timeout described in
[[Server-Configuration#http-connection-deadlines|HTTP connection deadlines]].
Completion form/JSON input is parsed before opening the metadata transaction;
malformed JSON returns HTTP 400. Direct streaming and multipart byte uploads
retain their existing transfer behavior.

Asset downloads require table `CanPeek` and row `CanRead`. Direct uploads
and attachment deletion require table and row `CanUpdate`. These decisions use
the active Daptin account, ownership, and usergroup grants described in
[[Permissions|Permissions]]. Setting `DefaultPermission: 0` alone does not
revoke separate owner or relationship grants.

##### Shared storage namespace by design

Cloud-store asset columns adapt a configured file namespace. A file's physical
key is `{root_path}/{KeyName}/{path}/{name}`. The row's public `reference_id`
is not automatically included: attaching an existing storage object to a row
does not create a private copy or transfer exclusive ownership of the object.

Multiple rows may intentionally reference the same file. Rows with the same
storage prefix, `path`, and `name` address the same object, so reading,
replacing, or deleting that object through one row affects the file referenced
by the others. Row deletion can also remove a shared object listed in that
row's attachment metadata.

Row permissions govern access to the requested record and its attachment
metadata. They do not create a separate storage namespace for each row. This
sharing behavior is intentional; per-row cloud-object isolation is not part of
the asset-column contract.

Configure sharing through the schema's `cloud_store`, `Namespace`, and `KeyName`
settings, and grant table, row, and relationship permissions to writers who
are trusted within that namespace. Use separately configured storage prefixes
and appropriately restricted writers for different trust boundaries. A
client-selected `path` or unique filename convention organizes files but does
not enforce ownership within a shared namespace.

Validate the intended sharing and deletion behavior with disposable files
before granting write access. See [[Cloud-Storage|Cloud Storage]] for store
configuration and [[Permissions|Permissions]] for resource grants.

##### Private cloud uploads through constrained actions

For mutually untrusted uploaders, keep the shared storage adapter and constrain
the resource writes with named actions. The backend action constructs the
attachment's storage key from its authorized subject; callers supply content,
not a storage reference. This uses the same resource lifecycle as ordinary
attachments. See [[Actions-Overview#constrained-record-edits|Constrained Record Edits]].

The following complete schema stores one small attachment per `private_file`
record in the built-in `localstore`. Save it as `schema_private_upload.yaml` in
the deployment schema folder and restart Daptin. Complete administrator setup
before opening the instance to users, and provision ordinary accounts into the
`users` group through the normal account and membership resources.

```yaml
Tables:
  - TableName: private_file
    Permission: 573440 # GroupPeek + GroupRead + GroupExecute
    DefaultPermission: 4480 # UserPeek + UserRead + UserExecute
    AccessGroups:
      - Name: users
        Permission: 573440
    Columns:
      - Name: title
        DataType: varchar(200)
        ColumnType: label
      - Name: attachment
        DataType: text
        ColumnType: file
        IsNullable: true
        IsForeignKey: true
        ForeignKeyData:
          DataSource: cloud_store
          Namespace: localstore
          KeyName: private-uploads
Actions:
  - Name: create_private_file
    OnType: private_file
    InstanceOptional: true
    Permission: 0
    AccessGroups:
      - Name: users
        Permission: 524288 # GroupExecute
    InFields:
      - Name: title
        ColumnName: title
        ColumnType: label
        IsNullable: false
    Validations:
      - ColumnName: title
        Tags: required,max=200
    OutFields:
      - Type: private_file
        Method: POST
        Reference: created
        SkipInResponse: true
        Attributes:
          title: "~title"
      - Type: client.notify
        Method: ACTIONRESPONSE
        Attributes:
          reference_id: "~created.reference_id"
          message: File record created
  - Name: upload_private_file
    OnType: private_file
    InstanceOptional: false
    Permission: 0
    AccessGroups:
      - Name: users
        Permission: 524288
    InFields:
      - Name: contents
        ColumnName: contents
        ColumnType: label
        IsNullable: false
    Validations:
      - ColumnName: contents
        Tags: required,base64,max=87384
    OutFields:
      - Type: private_file
        Method: PATCH
        Attributes:
          reference_id: "$.reference_id"
          attachment: "![{name: 'attachment.txt', path: subject.reference_id, type: 'text/plain', contents: contents}]"
  - Name: delete_private_file
    OnType: private_file
    InstanceOptional: false
    Permission: 0
    AccessGroups:
      - Name: users
        Permission: 524288
    OutFields:
      - Type: private_file
        Method: DELETE
        Attributes:
          reference_id: "$.reference_id"
```

The table grant lets members reach Read and Execute operations. The row grant
limits those operations to the owner. There are no row `DefaultGroups` granting
other users access. Direct Create, Update, and Delete are withheld; each action
maps only its intended fields. In particular, the instance actions load the
subject through the resource read path and check its Execute permission before
any upload or deletion. The newly created record remains owned by the calling
account; these actions do not switch users.

Create a record, then use the returned `reference_id` as `FILE_ID`:

```bash
curl -X POST http://localhost:6336/action/private_file/create_private_file \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  --data-binary '{"attributes":{"title":"My attachment"}}'

curl -X POST http://localhost:6336/action/private_file/upload_private_file \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  --data-binary "{\"attributes\":{\"private_file_id\":\"$FILE_ID\",\"contents\":\"aGVsbG8=\"}}"

curl "http://localhost:6336/asset/private_file/$FILE_ID/attachment" \
  -H "Authorization: Bearer $TOKEN"

curl -X POST http://localhost:6336/action/private_file/delete_private_file \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  --data-binary "{\"attributes\":{\"private_file_id\":\"$FILE_ID\"}}"
```

`contents` is required base64, without a data-URL prefix, with an encoded limit
of 87,384 characters (about 64 KiB decoded). Every upload uses the backend-selected
name `attachment.txt` and the authorized record's reference ID as its path.
Two owners can therefore upload the same filename without sharing an object.
Uploading again replaces that record's attachment; deleting the record removes
its attachment through the resource deletion lifecycle. Cloud transfers can be
asynchronous: an action response acknowledges dispatch, so verify the asset is
readable before treating the transfer as complete. SQL rollback cannot undo an
already dispatched storage operation.

Keep `private-uploads` reserved for this workflow. Do not grant these users
direct writes to another column pointing at that prefix, unrestricted
`cloud_store`/site actions, or provider/filesystem access that can reach it.
Direct `/asset/.../upload` routes are denied by the withheld Update permission,
including streaming and presigned upload initialization. A path prefix alone
does not enforce this policy; the constrained writes and absence of alternative
writers do. Changing the example to accept arbitrary attachment arrays, paths,
or metadata-only references would remove that guarantee. The fixed `.txt` name
also avoids the automatic `.zip` extraction behavior described above.

`TestPrivateCloudUploadActionsRealE2E` loads this schema directly from this page.
It checks two ordinary owners, injected storage metadata, same-name replacement,
denied direct writes, cross-owner action denial, revocation, ownership, and
deletion without changing the other owner's object. Run it with:

```bash
DAPTIN_REAL_E2E=1 go test ./cmd/daptin -count=1 \
  -run '^TestPrivateCloudUploadActionsRealE2E$'
```

### Image Processing & Transformations

For images accessed via the asset endpoint, Daptin provides on-the-fly image transformations using query parameters. Enable processing by adding `processImage=true` to the URL.

Image processing is limited to **4096 pixels per side** for the source image and
each transformation’s output. Requested resize dimensions must also be at
most 4096; one dimension may be zero to preserve aspect ratio, provided the
computed dimensions fit the limit. Invalid resize dimensions or images exceeding
these limits return **HTTP 400** before pixel decoding or filtering. This limit
applies only when processing is enabled; original assets remain downloadable.

Radius/sigma values for `boxblur`, `gaussianblur`, `gaussianBlur`, `edgedetection`,
`dilate`, `erode`, and `median` must be finite numbers from **0 through 32**.
Zero is accepted. Padding required by these filters must also fit the 4096-pixel
limit. Morphology filters (`dilate`, `erode`, `median`) reject fractional radii
whose rounded kernel would exceed their padding; integer radii are supported
throughout the range.

These filters share a **67,108,864-unit work budget** per request. Work is estimated
from pixel count and kernel size, including worst-case morphology sorting and
both Gaussian passes, and conservatively charged at the largest transformation
size. Combining filters, increasing image dimensions, or increasing radius can
exceed this budget.
Invalid parameters, excessive padding, or excessive work return **HTTP 400**
before decoding or filtering. Reduce the image size, radius, or number of filters
to stay within the limits.

**Format:**
```
GET /asset/{table}/{record_id}/{column}?processImage=true&{filter}={value}
```

#### Available Filters

**Resize & Crop**

| Filter | Parameters | Description | Example |
|--------|------------|-------------|---------|
| `resize` | `height,width,method` | Resize image | `resize=400,300,Linear` |
| `crop` | `minX,minY,maxX,maxY` | Crop to rectangle | `crop=0,0,200,200` |
| `cropToSize` | `height,width,anchor` | Crop to size with anchor | `cropToSize=200,200,Center` |

**Resize methods:** `NearestNeighbor`, `Box`, `Linear`, `Cubic`, `Lanczos`

**Crop anchors:** `Center`, `TopLeft`, `Top`, `TopRight`, `Left`, `Right`, `BottomLeft`, `Bottom`, `BottomRight`

**Color Adjustments**

| Filter | Parameters | Description | Example |
|--------|------------|-------------|---------|
| `brightness` | `value` | Adjust brightness (-100 to 100) | `brightness=30` |
| `contrast` | `value` | Adjust contrast (-100 to 100) | `contrast=20` |
| `saturation` | `value` | Adjust saturation (-100 to 500) | `saturation=150` |
| `hue` | `value` | Adjust hue (-180 to 180) | `hue=45` |
| `gamma` | `value` | Gamma correction (0.1 to 10) | `gamma=1.5` |
| `colorBalance` | `red,green,blue` | Adjust RGB balance | `colorBalance=10,-5,0` |
| `colorize` | `hue,sat,percent` | Colorize image | `colorize=120,50,80` |

**Effects**

| Filter | Parameters | Description | Example |
|--------|------------|-------------|---------|
| `grayscale` | `true` or `1` | Convert to grayscale | `grayscale=true` |
| `sepia` | `value` | Apply sepia tone (0-100) | `sepia=80` |
| `invert` | `true` or `1` | Invert colors | `invert=true` |
| `emboss` | (no params) | Emboss effect | `emboss=true` |
| `sobel` | `true` or `1` | Sobel edge detection | `sobel=true` |
| `edgedetection` | `radius` | Edge detection filter | `edgedetection=1.5` |

**Blur & Sharpen**

| Filter | Parameters | Description | Example |
|--------|------------|-------------|---------|
| `gaussianBlur` | `radius` | Gaussian blur | `gaussianBlur=2.5` |
| `boxblur` | `radius` | Box blur | `boxblur=3.0` |
| `median` | `radius` | Median filter (noise reduction) | `median=2.0` |
| `sharpen` | (no params) | Sharpen image | `sharpen=true` |

**Rotate & Flip**

| Filter | Parameters | Description | Example |
|--------|------------|-------------|---------|
| `rotate` | `angle,bgColor,method` | Rotate by angle | `rotate=45,ffffff,Linear` |
| `rotate90` | `true` or `1` | Rotate 90° clockwise | `rotate90=true` |
| `rotate180` | `true` or `1` | Rotate 180° | `rotate180=true` |
| `rotate270` | `true` or `1` | Rotate 270° clockwise | `rotate270=true` |
| `flipHorizontal` | `true` or `1` | Flip horizontally | `flipHorizontal=true` |
| `flipVertical` | `true` or `1` | Flip vertically | `flipVertical=true` |
| `transpose` | `true` or `1` | Transpose image | `transpose=true` |
| `transverse` | `true` or `1` | Transverse image | `transverse=true` |

**Rotate interpolation methods:** `NearestNeighbor`, `Linear`, `Cubic`

**Morphological Operations**

| Filter | Parameters | Description | Example |
|--------|------------|-------------|---------|
| `dilate` | `radius` | Morphological dilation | `dilate=2.0` |
| `erode` | `radius` | Morphological erosion | `erode=2.0` |
| `threshold` | `value` | Binary threshold (0-100) | `threshold=50` |

**Color Space**

| Filter | Parameters | Description | Example |
|--------|------------|-------------|---------|
| `colorspaceLinearToSRGB` | `true` or `1` | Convert Linear to sRGB | `colorspaceLinearToSRGB=true` |
| `colorspaceSRGBToLinear` | `true` or `1` | Convert sRGB to Linear | `colorspaceSRGBToLinear=true` |

#### Usage Examples

**Basic transformations:**
```bash
TOKEN=$(cat /tmp/daptin-token.txt)

# Grayscale thumbnail
curl -H "Authorization: Bearer $TOKEN" \
  "http://localhost:6336/asset/product/ID/photo?processImage=true&resize=200,200,Linear&grayscale=true" \
  -o thumbnail.png

# Sepia with increased brightness
curl -H "Authorization: Bearer $TOKEN" \
  "http://localhost:6336/asset/product/ID/photo?processImage=true&sepia=80&brightness=20" \
  -o sepia-photo.png

# Crop and rotate
curl -H "Authorization: Bearer $TOKEN" \
  "http://localhost:6336/asset/product/ID/photo?processImage=true&cropToSize=300,300,Center&rotate90=true" \
  -o cropped-rotated.png
```

**Multiple filters (applied in order):**
```bash
# Resize, blur, and adjust brightness
curl -H "Authorization: Bearer $TOKEN" \
  "http://localhost:6336/asset/product/ID/photo?processImage=true&resize=800,600,Lanczos&gaussianBlur=1.5&brightness=15&contrast=10" \
  -o processed-photo.png
```

**Edge detection for analysis:**
```bash
# Extract edges from image
curl -H "Authorization: Bearer $TOKEN" \
  "http://localhost:6336/asset/product/ID/photo?processImage=true&edgedetection=2.0&grayscale=true" \
  -o edges.png
```

#### Use Cases

1. **Thumbnails**: `resize=150,150,Linear&cropToSize=150,150,Center`
2. **Profile Pictures**: `cropToSize=200,200,Center&grayscale=true`
3. **Watermarked Preview**: `brightness=-30&contrast=20`
4. **Mobile Optimization**: `resize=800,600,Cubic&gaussianBlur=0.5`
5. **Artistic Effects**: `sepia=90&contrast=15&saturation=80`
6. **Image Analysis**: `sobel=true` or `edgedetection=1.5`

#### Performance Notes

- Transformations are applied **on-the-fly** (not cached)
- For frequently accessed transformed images, consider pre-generating versions
- Complex filter chains may increase response time
- Filters are applied in the order they appear in the URL

---

## Update Files

Replace file with new content (same array format):

```bash
IMG_BASE64=$(base64 < /path/to/new-image.png | tr -d '\n')

curl -X PATCH http://localhost:6336/api/product/ID \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/vnd.api+json" \
  -d '{
    "data": {
      "type": "product",
      "id": "ID",
      "attributes": {
        "photo": [
          {
            "name": "new-photo.png",
            "file": "data:image/png;base64,'"$IMG_BASE64"'",
            "type": "image/png"
          }
        ]
      }
    }
  }'
```

## Delete Files

Clear file field by setting to null:

```bash
curl -X PATCH http://localhost:6336/api/product/ID \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/vnd.api+json" \
  -d '{
    "data": {
      "type": "product",
      "id": "ID",
      "attributes": {
        "photo": null
      }
    }
  }'
```

## Multiple Files

For multiple files, use relation to file table:

```yaml
Tables:
  - TableName: product
    Columns:
      - Name: name
        DataType: varchar(255)

  - TableName: product_image
    Columns:
      - Name: image
        DataType: text
        ColumnType: image

    Relations:
      - Subject: product_image
        Object: product
        Relation: belongs_to
```

## Inline vs Cloud Storage Comparison

| Feature | Inline | Cloud Storage |
|---------|--------|---------------|
| Storage location | Database column | External storage (S3, GCS, local) |
| Response content | Full base64 data | Metadata only (md5, size, name) |
| Asset endpoint | Not available | Available |
| File size limit | Limited by DB column size | Unlimited |
| Use case | Small files (<100KB) | Large files, CDN integration |

## Content Delivery

For production, use cloud storage with CDN:

1. Configure cloud storage (S3, GCS)
2. Set up CloudFront/Cloud CDN
3. Update asset URLs to use CDN

---

## Limitations

| Limitation | Details |
|------------|---------|
| **Inline storage size** | Base64 increases size by ~33%. Use cloud storage for files > 100KB |
| **No thumbnails** | Inline storage doesn't generate thumbnails |
| **Asset endpoint** | Only works with cloud storage, not inline base64 |

---

## Troubleshooting

### Files Upload But Column Returns Null

**Symptom**: File upload appears successful but column returns `null` instead of metadata.

**Cause**: The cloud_store referenced in `Namespace` doesn't exist.

**Example**:
```yaml
# Schema references "product-images"
ForeignKeyData:
  Namespace: product-images  # ← Must match cloud_store name
```

**Solution**:
1. Check if cloud_store exists:
   ```bash
   curl -s -H "Authorization: Bearer $TOKEN" \
     "http://localhost:6336/api/cloud_store" | \
     jq '.data[] | .attributes.name'
   ```

2. Create the cloud_store with matching name:
   ```bash
   curl -X POST http://localhost:6336/api/cloud_store \
     -H "Authorization: Bearer $TOKEN" \
     -H "Content-Type: application/vnd.api+json" \
     -d '{
       "data": {
         "type": "cloud_store",
         "attributes": {
           "name": "product-images",
           "store_type": "local",
           "store_provider": "local",
           "root_path": "./storage",
           "store_parameters": "{}"
         }
       }
     }'
   ```

3. **Restart server** (CRITICAL):
   ```bash
   ./scripts/testing/test-runner.sh stop
   ./scripts/testing/test-runner.sh start
   ```

4. Retry file upload

**Key Point**: The `Namespace` field in schema MUST exactly match the `name` field of an existing cloud_store record.

### Asset Endpoint Returns 404

**Symptom**: `/asset/{table}/{id}/{column}` returns 404 or empty response.

**Possible Causes**:

1. **Using inline storage instead of cloud storage**
   - Asset endpoint only works with cloud storage
   - Check if column has `IsForeignKey: true` and `ForeignKeyData` in schema

2. **File not uploaded yet**
   - Verify file metadata exists:
     ```bash
     curl -s -H "Authorization: Bearer $TOKEN" \
       "http://localhost:6336/api/{table}/{id}" | \
       jq '.data.attributes.{column}'
     ```
   - Should return metadata array (md5, size, name), not null

3. **File missing from storage**
   - Check file exists on disk:
     ```bash
     ls -la {root_path}/{KeyName}/
     ```

4. **Authorization required**
   - Asset endpoint requires Bearer token:
     ```bash
     curl -H "Authorization: Bearer $TOKEN" \
       "http://localhost:6336/asset/{table}/{id}/{column}"
     ```

### Server Restart Required

**When to restart**:
1. After creating new cloud_store records
2. After linking cloud_store to tables (via relationship PATCH)
3. After changing schema with new ForeignKeyData
4. When cloud storage not being recognized

**How to restart**:
```bash
./scripts/testing/test-runner.sh stop
./scripts/testing/test-runner.sh start
# Wait ~5 seconds for initialization
```

**Why**: Daptin loads cloud storage configuration and table-to-storage mappings at startup.

### Files Go to Wrong Directory

**Symptom**: Files stored at unexpected path.

**Path construction**:
```
{cloud_store.root_path}/{ForeignKeyData.KeyName}/{file.path}/{file.name}
```

**Example**:
- `root_path`: `./storage`
- `KeyName`: `photos`
- `file.path`: `thumbnails` (from upload)
- `file.name`: `image.png`
- **Result**: `./storage/photos/thumbnails/image.png`

**Common mistakes**:
- Expecting files in `{root_path}` directly → They go in `{root_path}/{KeyName}/`
- Forgetting `KeyName` adds a subfolder
- Not accounting for optional `file.path` parameter

### Wrong File Format Error

**Symptom**: File doesn't upload, or error about format.

**Requirements**:
1. **Must be array**: `[{name, file, type}]` not `{name, file, type}`
2. **Data URI format**: `data:mimetype;base64,CONTENT`
3. **All required fields**: `name` and `file` are mandatory

**Correct**:
```json
{
  "photo": [{
    "name": "image.png",
    "file": "data:image/png;base64,iVBORw0KG...",
    "type": "image/png"
  }]
}
```

**Wrong**:
```json
// ❌ Not an array
{"photo": {"name": "image.png", "file": "..."}}

// ❌ Missing data URI prefix
{"photo": [{"name": "image.png", "file": "iVBORw0KG..."}]}

// ❌ Plain string
{"photo": "data:image/png;base64,..."}
```

---

## See Also

- [[Cloud-Storage|Cloud Storage]] - For large file storage
- [[Schema-Definition|Schema Definition]] - Table and column setup
