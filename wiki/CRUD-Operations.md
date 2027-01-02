# CRUD Operations

Create, Read, Update, and Delete records via the REST API.

Daptin uses [JSON:API](https://jsonapi.org/) format for all requests and responses.

---

## Create (POST)

```bash
curl -X POST http://localhost:6336/api/todo \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/vnd.api+json" \
  -d '{
    "data": {
      "type": "todo",
      "attributes": {
        "title": "Buy groceries",
        "completed": false
      }
    }
  }'
```

**Response (201 Created):** This example assumes the deployed `todo` schema uses
`DefaultPermission: 16256`. The server assigns initial row permissions from the
loaded schema; there is no universal all-access default. See
[[Permissions#deploy-permissions-with-schema|Deploy Permissions with Schema]].
```json
{
  "data": {
    "type": "todo",
    "id": "abc123-def456-...",
    "attributes": {
      "title": "Buy groceries",
      "completed": false,
      "reference_id": "abc123-def456-...",
      "created_at": "2026-01-24T10:30:00Z",
      "updated_at": "2026-01-24T10:30:00Z",
      "permission": 16256
    }
  }
}
```

### Create with Relationship

Link to an existing record:

```bash
curl -X POST http://localhost:6336/api/todo \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/vnd.api+json" \
  -d '{
    "data": {
      "type": "todo",
      "attributes": {
        "title": "Team task"
      },
      "relationships": {
        "project_id": {
          "data": {"type": "project", "id": "PROJECT_REFERENCE_ID"}
        }
      }
    }
  }'
```

---

## Read (GET)

### List All Records

```bash
curl http://localhost:6336/api/todo \
  -H "Authorization: Bearer $TOKEN"
```

**Response:**
```json
{
  "links": {
    "current_page": 1,
    "from": 0,
    "per_page": 10,
    "total": 25
  },
  "data": [
    {"type": "todo", "id": "...", "attributes": {...}},
    {"type": "todo", "id": "...", "attributes": {...}}
  ]
}
```

### Get Single Record

```bash
curl http://localhost:6336/api/todo/REFERENCE_ID \
  -H "Authorization: Bearer $TOKEN"
```

### Include Related Records

```bash
curl "http://localhost:6336/api/todo/REFERENCE_ID?include=project_id" \
  -H "Authorization: Bearer $TOKEN"
```

**Response with included:**
```json
{
  "data": {
    "type": "todo",
    "id": "...",
    "attributes": {...},
    "relationships": {
      "project_id": {"data": {"type": "project", "id": "proj123"}}
    }
  },
  "included": [
    {
      "type": "project",
      "id": "proj123",
      "attributes": {"name": "My Project"}
    }
  ]
}
```

### Filter Records

```bash
curl --get \
  --data-urlencode 'query=[{"column":"completed","operator":"is","value":0}]' \
  -H "Authorization: Bearer $TOKEN" \
  "http://localhost:6336/api/todo"
```

See [[Filtering-and-Pagination|Filtering and Pagination]] for all filter options.

### Sort Records

```bash
# Ascending
curl "http://localhost:6336/api/todo?sort=created_at" \
  -H "Authorization: Bearer $TOKEN"

# Descending (prefix with -)
curl "http://localhost:6336/api/todo?sort=-created_at" \
  -H "Authorization: Bearer $TOKEN"
```

### Paginate

```bash
curl "http://localhost:6336/api/todo?page[number]=2&page[size]=20" \
  -H "Authorization: Bearer $TOKEN"
```

---

## Update (PATCH)

Update only the fields you want to change. Changing a record's permission mask
or ownership also requires owner or administrator authority. See
[Change a Record's Access](Permissions.md#change-a-records-access).

```bash
curl -X PATCH http://localhost:6336/api/todo/REFERENCE_ID \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/vnd.api+json" \
  -d '{
    "data": {
      "type": "todo",
      "id": "REFERENCE_ID",
      "attributes": {
        "completed": true
      }
    }
  }'
```

### Prevent stale updates

Read the record's `attributes.version` and include that positive integer in
PATCH attributes alongside the changed fields. Daptin rejects a stale revision
with HTTP 409 and leaves the stored record unchanged. Its existing conditional
SQL update also detects a competing change during the request. Invalid revision
values return HTTP 422.

Schema action `PATCH` outcomes use the same version precondition through the
outcome's `Attributes.version`. Declare an action input and explicitly map it
to that attribute. `expected_version` below is an example input name defined by
the action schema; Daptin does not provide or automatically check a parameter
with that name.

For example, an instance action on a `todo` table with a `completed` column can
include these fields:

```yaml
InFields:
  - Name: expected_version
    ColumnName: expected_version
    ColumnType: measurement
    IsNullable: false
OutFields:
  - Type: todo
    Method: PATCH
    Attributes:
      reference_id: "~todo_id"
      version: "~expected_version"
      completed: true
```

The caller supplies `todo_id` and `expected_version` in the action request's
`attributes`. The mapping `version: "~expected_version"` passes that input to
the resource version check. You can instead name the input `revision` and map
it with `version: "~revision"`; the resource attribute remains `version`.

A conflict stops later outcomes and rolls back earlier resource writes in the
action transaction. This also applies to `ForEach` PATCH outcomes: a conflict
in any item rolls back the action's writes.

After a successful update, GET the record for its new revision before the next
edit. The PATCH response may echo the submitted revision. A PATCH omitting
`version` does not protect the caller's earlier read from a later overwrite.

### Update Relationship

```bash
curl -X PATCH http://localhost:6336/api/todo/REFERENCE_ID \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/vnd.api+json" \
  -d '{
    "data": {
      "type": "todo",
      "id": "REFERENCE_ID",
      "relationships": {
        "project_id": {
          "data": {"type": "project", "id": "NEW_PROJECT_ID"}
        }
      }
    }
  }'
```

---

## Delete (DELETE)

```bash
curl -X DELETE http://localhost:6336/api/todo/REFERENCE_ID \
  -H "Authorization: Bearer $TOKEN"
```

**Response:** 200 OK with empty data, or 204 No Content

---

## Standard Fields

Every record automatically has these fields:

| Field | Description |
|-------|-------------|
| `reference_id` | Unique UUID (used as `id` in API) |
| `created_at` | When the record was created |
| `updated_at` | When the record was last modified |
| `permission` | Access control value |

---

## Common Errors

| Status | Meaning |
|--------|---------|
| 400 | Invalid JSON or missing required field |
| 401 | Not authenticated (missing or invalid token) |
| 403 | No permission for this operation |
| 404 | Record or table not found |
| 409 | A unique constraint would be violated |
| 422 | Validation or a non-null constraint failed |

### Example Error Response

```json
{
  "errors": [
    {
      "status": "403",
      "title": "Forbidden",
      "detail": "Permission denied"
    }
  ]
}
```

---

## Tips

1. **Always include the `type`** in your request body - it must match the table name
2. **Use `reference_id`** (the UUID) as the `id` in URLs and request bodies
3. **Set Content-Type header** to `application/vnd.api+json` for POST/PATCH
4. **Include Authorization header** for any non-public data

---

## See Also

- [[Filtering-and-Pagination|Filtering and Pagination]] - Query options
- [[Relationships|Relationships]] - Linking tables
- [[Permissions|Permissions]] - Access control
