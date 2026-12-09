# Relationships

Define connections between tables to create linked data structures.

**Related**: [[Core-Concepts|Core Concepts]] | [[Schema-Definition|Schema Definition]] | [[CRUD-Operations|CRUD Operations]]

**Relationship writes** — [Add, edit, or remove links](#write-a-link),
[update custom link fields](#update-custom-link-fields), or
[set one group's grant on a resource](#set-a-resources-group-grant).

---

## Relationship Types

| Type | Description | Creates | Example |
|------|-------------|---------|---------|
| `belongs_to` | Many-to-one | FK column on Subject | Order belongs_to Customer |
| `has_one` | Optional to-one reference | FK column on Subject (nullable) | Ticket has an optional reviewer |
| `has_many` | To-many in both directions | Join table | Products and categories |
| `has_many_and_belongs_to_many` | To-many in both directions | Join table | Articles and tags |

## Choose a model for your workflow

| Business requirement | Daptin model |
|---|---|
| Every invoice has a customer or every ticket has a project | Put `belongs_to` on the invoice or ticket. Create or reassign the child with the target's public ID. Query the opposite direction from the parent. |
| An employee can be unassigned, or a ticket has an optional reviewer | Put a nullable `has_one` on the record being assigned. Use a separate FK for each role that needs its own relationship name. |
| Articles have tags, or products appear in several categories | Use a join-backed relationship. Read the link set through its parent route. |
| Order lines have quantity and price, or project assignments have role, status, dates, and approvals | Make the line or assignment a regular resource with its own two references. Give it its own CRUD, ownership, permissions, and actions. |
| An employee has a manager, or a folder has a parent | Use a self-reference. Put rules such as cycle prevention in an application action if your workflow requires them. |
| Members of a team can read or act on selected records | Use account-to-group membership and a separate resource-to-group grant. See [Group relationships and permissions](#group-relationships-and-permissions). |

Use a first-class resource when the relationship itself has a business
lifecycle. For example, an `order_line` can belong to `order` via `order_id`
and to `product` via `product_id`, with `quantity` and `unit_price` on the line.
Create it with `POST /api/order_line`. Edit or delete it using its own public
ID. Keep both relationship identifiers and the line's resource ID in your
client where the workflow needs all three.

---

## How Relationships Work

### belongs_to / has_one

Creates a foreign key column on the **Subject** table pointing to the **Object** table.

For `belongs_to`, set only `ObjectName` when you need a custom foreign-key
column and omit `SubjectName`. Supplying names for both sides can be interpreted
as a second required column. For example, the definition below
creates exactly `post.author_id`; it must not create a `reviews` or other
reverse-name column.

```
Subject Table                Object Table
┌─────────────────┐         ┌─────────────────┐
│ post            │         │ user_account    │
├─────────────────┤         ├─────────────────┤
│ id              │         │ id              │
│ title           │         │ name            │
│ user_account_id │────────>│ email           │
└─────────────────┘         └─────────────────┘
```

**Column naming**:
- Default: `{object}_id` (e.g., `user_account_id`)
- Custom: Use `ObjectName` to override (e.g., `author_id`)

**Nullability**:
- `belongs_to` → NOT NULL (required)
- `has_one` → NULL allowed (optional)
- Exception: `belongs_to user_account` or `usergroup` is always nullable

### has_many / has_many_and_belongs_to_many

Creates a **join table** to link both entities.

```
Subject Table         Join Table                    Object Table
┌──────────────┐     ┌──────────────────────┐     ┌──────────────┐
│ product      │     │ product_product_id   │     │ category     │
├──────────────┤     │ _has_category        │     ├──────────────┤
│ id           │<────│ _category_id         │     │ id           │
│ name         │     ├──────────────────────┤────>│ name         │
└──────────────┘     │ product_id           │     └──────────────┘
                     │ category_id          │
                     └──────────────────────┘
```

**Join table naming**: `{subject}_{subjectName}_has_{object}_{objectName}`

Example: `product_product_id_has_category_category_id`

---

## Defining Relationships

### Schema Definition

```yaml
Relations:
  # Basic belongs_to (creates order.customer_id)
  - Subject: order
    Object: customer
    Relation: belongs_to

  # belongs_to with custom column name (creates post.author_id instead of post.user_account_id)
  - Subject: post
    Object: user_account
    Relation: belongs_to
    ObjectName: author_id

  # Join-backed categorization
  - Subject: product
    Object: category
    Relation: has_many
```

### Relation Properties

| Property | Description | Default |
|----------|-------------|---------|
| `Subject` | Table that defines the forward relationship | Required |
| `Object` | Target table | Required |
| `Relation` | Relationship type | Required |
| `SubjectName` | Name used in join table for subject FK | `{subject}_id` |
| `ObjectName` | Name for the FK column (belongs_to/has_one) or join table object FK | `{object}_id` |

`SubjectName` and `ObjectName` both participate in join-table naming for
`has_many` and many-to-many relations. They are not symmetric aliases for a
`belongs_to` foreign key.

---

## Built-in Relationships (StandardRelations)

Daptin creates these relationships automatically between system tables:

| Subject | Relation | Object | Column Created |
|---------|----------|--------|----------------|
| `action` | belongs_to | `world` | `action.world_id` |
| `feed` | belongs_to | `stream` | `feed.stream_id` |
| `world` | has_many | `smd` | Join table |
| `oauth_token` | has_one | `oauth_connect` | `oauth_token.oauth_connect_id` |
| `data_exchange` | has_one | `oauth_token` | `data_exchange.oauth_token_id` |
| `data_exchange` | has_one | `user_account` | `data_exchange.as_user_id` |
| `timeline` | belongs_to | `world` | `timeline.world_id` |
| `site` | has_one | `cloud_store` | `site.cloud_store_id` |
| `mail_account` | belongs_to | `mail_server` | `mail_account.mail_server_id` |
| `mail_box` | belongs_to | `mail_account` | `mail_box.mail_account_id` |
| `mail` | belongs_to | `mail_box` | `mail.mail_box_id` |
| `task` | has_one | `user_account` | `task.as_user_id` |
| `calendar` | has_one | `collection` | `calendar.collection_id` |
| `user_otp_account` | belongs_to | `user_account` | `user_otp_account.otp_of_account` |

See: [[SMTP-Server|SMTP Server]] (mail relationships), [[Cloud-Storage|Cloud Storage]], [[Two-Factor-Auth|Two-Factor Auth]]

---

## belongs_to

Foreign key on the subject table. Required unless pointing to `user_account` or `usergroup`.

```yaml
Relations:
  - Subject: post
    Object: user_account
    Relation: belongs_to
    ObjectName: author_id  # Creates post.author_id (not user_account_id)
```

Creates column `author_id` on `post` table referencing `user_account.id`.

### API Usage

```bash
# Create with relationship (use FK column name as key)
curl -X POST http://localhost:6336/api/post \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/vnd.api+json" \
  -d '{
    "data": {
      "type": "post",
      "attributes": {"title": "My Post"},
      "relationships": {
        "author_id": {"data": {"type": "user_account", "id": "USER_UUID"}}
      }
    }
  }'

# Read the author's identifier
curl "http://localhost:6336/api/post/POST_ID/relationships/author_id"

# Get author via relationship endpoint
curl "http://localhost:6336/api/post/POST_ID/author_id"
```

Create or reassign a `belongs_to` link on the subject resource using its
foreign-key relationship, such as `post.author_id`. Use the reverse linkage
URL for collection edits. Daptin checks Update on each child whose foreign
key must change, as well as Refer on the target.

---

## has_one

To-one reference from the subject. Its FK column is nullable.

```yaml
Relations:
  - Subject: user_account
    Object: profile
    Relation: has_one
```

Creates column `profile_id` on `user_account` table.

### API Usage

```bash
# Get user with profile included (use FK column name)
curl "http://localhost:6336/api/user_account/USER_ID?included_relations=profile_id"

# Get user's profile via relationship endpoint
curl "http://localhost:6336/api/user_account/USER_ID/profile_id"
```

---

## has_many

Use a join-backed relationship for collections such as products and categories.
A product can have several categories and a category can have several products.
If a child should have exactly one parent, put a `belongs_to` on the child.

```yaml
Relations:
  - Subject: product
    Object: category
    Relation: has_many
    SubjectName: products
    ObjectName: categories
```

Read and maintain links through `/api/product/PRODUCT_ID/relationships/categories`
or read back from `/api/category/CATEGORY_ID/relationships/products`.
For two independent relationships between the same tables, give each
relationship distinct names on both sides, such as `featured_products` and
`featured_categories` for a second product–category relationship.

### GraphQL mutations

When GraphQL is enabled, generated mutations use the same configured
relationship names and public `reference_id` values. To-one relationships are
`ID` arguments; to-many relationships are shallow reference inputs and may
include declared join-table columns. See [[GraphQL-API#Create-and-update-relationships|GraphQL API: Create and update relationships]] for the canonical syntax and update semantics.

---

## Loading Relationships

### Include Parameter

Use `included_relations` with the local relationship name to request
expanded linkage on a resource response. Repeat the parameter for each
relationship. Use a relationship endpoint when you need a paginated link set
or the related records' attributes.

```bash
curl "http://localhost:6336/api/mail_account?included_relations=mail_server_id"
curl "http://localhost:6336/api/mail_account?included_relations=mail_server_id&included_relations=user_account_id"
```

### Response Structure (JSON:API)

```json
{
  "data": {
    "type": "mail_account",
    "id": "019bec3e-0bcc-751c-80dd-74bddc39a218",
    "attributes": {
      "username": "test@example.com",
      "__type": "mail_account"
    },
    "relationships": {
      "mail_server_id": {
        "data": {"type": "mail_server", "id": "019bec3d-980c-7b13-886a-2d9f0dc73bc4"}
      },
      "user_account_id": {
        "data": {"type": "user_account", "id": "019bec91-c7ed-77fa-96b9-43562bcbad5c"}
      },
      "usergroup_id": {
        "data": []
      }
    }
  }
}
```

Use public reference IDs and the relationship name from the schema.
An empty to-many relationship uses `"data": []`. An empty to-one relationship
uses `"data": null`. See [[Core-Concepts|Core Concepts]] for reference IDs.

---

## Group relationships and permissions

Membership (account → group), sharing (resource → group), and the resource's
own row permission are separate data. Use the parent relationship endpoints
below for linking, reading, and removing relationships. See
[[Permissions#share-with-a-group]] for the distinction between membership and
resource grants.

Generated join tables are internal storage and have no public JSON:API routes.
Collection, record, and nested requests under `/api/{generated-join-table}`
return 404, including for administrators. Their `world` records remain schema
metadata; they do not advertise a supported CRUD collection. Internal actions
and relationship operations retain their normal resource lifecycle.

The related record's permission and the relationship's grant are distinct.
Read the grant using the parent’s related-resource route.

## Relationship Endpoints

### Read a link

Use the relationship name on the record you start from. The subject uses
`ObjectName` and the reverse side uses `SubjectName`. By default these are
`{object}_id` and `{subject}_id`. For example, an invoice with a
`customer_id` relationship can read that customer through
`/api/invoice/INVOICE_ID/relationships/customer_id`. The reverse path on the
customer uses `invoice_id`.

| Read | Response |
|---|---|
| `GET /api/{table}/{id}/relationships/{name}` | Related resource identifiers in `data`. A to-one link yields a `{type, id}` object or `null`. A to-many link yields an array, which may be empty. |
| `GET /api/{table}/{id}/{name}` | Related records and their attributes. For link-only UI state or a list of IDs to send back in a mutation, use the linkage route above. |

Pass public reference IDs. You can paginate to-many linkage using
`page[number]` with `page[size]` or `page[offset]` with `page[limit]`.
Use one style per request. Daptin evaluates the caller's resource permissions
when returning related data. A private to-one target yields `data: null` on
the linkage route. To verify a write independently of response filtering,
read it using a backend identity that can see both records.

### Understanding IDs in relationship responses

For ordinary related records use `data.id`. Group-related resource reads such
as `GET /api/user_account/USER_ID/usergroup_id` have an additional purpose.
They expose the persisted sharing or membership link. Use
`data[].attributes.relation_reference_id` as the group ID in that response.
`data[].id` and `attributes.reference_id` identify the link row there.
`attributes.permission` is the link's stored permission. Read
`/api/user_account/USER_ID/relationships/usergroup_id` when you only need
the actual group IDs.

### Write a link

Use `Content-Type: application/vnd.api+json` and the caller's bearer token.

Send a JSON:API document with top-level `data` to
`/api/{table}/{id}/relationships/{name}`.

| Request | To-one linkage | To-many linkage |
|---|---|---|
| PATCH | Set the identifier object, or send `null` to clear a nullable link. | Add or update the supplied links and retain other links. An empty list leaves the set as it was. |
| POST | | Add the supplied identifiers and retain all existing links. |
| DELETE | | Remove the supplied identifiers and retain every other link. |

Successful mutations return `204 No Content`. Adding a link that is already
present or deleting a link that is already absent leaves the link set unchanged.
Deleting a link never deletes either resource. A required foreign key prevents a
clear or unlink that would leave a child without its parent.

To replace a whole to-many set, PATCH the parent resource with the complete
list under `data.attributes.{relationship_name}`. Use `DELETE` on the relationship
URL to remove selected links.

```http
POST /api/product/PRODUCT_ID/relationships/categories
Content-Type: application/vnd.api+json

{"data":[{"type":"category","id":"CATEGORY_ID"}]}
```

To move a single invoice to another customer, PATCH
`/api/invoice/INVOICE_ID/relationships/customer_id` with
`{"data":{"type":"customer","id":"NEW_CUSTOMER_ID"}}`. For a reverse
`belongs_to` collection, POST on the new parent's linkage URL reassigns the
specified children, subject to their own Update permissions.

### Update custom link fields

For a join-backed relationship that declares custom `Columns` in the schema,
include the fields to set in each linked identifier's `attributes`. This works
from either endpoint. Declare the stored field name as `ColumnName` in the
schema. Omitted links and fields keep their current values. The request
accepts non-null values for declared custom fields and rejects unknown or
read-only fields. For the link's permission mask, use
[the group grant operation](#set-a-resources-group-grant).

```http
PATCH /api/article/ARTICLE_ID/relationships/tag_id
Content-Type: application/vnd.api+json

{"data":[{"type":"tag","id":"TAG_ID","attributes":{"label":"Featured"}}]}
```

### Authorize a link

For a regular resource PATCH, grant Update on the record and table being
edited. A dedicated relationship mutation uses Peek and Refer at its parent
table gate and checks visibility of the parent record. Creation of a new
resource uses its normal Create permissions. These gates are independent of
`CanRefer` on a target record. A grant to see a target and a grant to use it as
a reference are separate. Daptin also checks Refer on the target when
processing a join-backed unlink. Creating a generated join row runs its
resource checks as well. A caller who can change a to-one reference may
still be denied when adding a join-backed link. Give an application-managed
association its own resource when you need to delegate its Create or Delete
policy independently.

Adding or removing a join-backed link runs the generated association resource's
create or delete lifecycle. Subscribe to that association resource if your
application needs WebSocket notifications, or use it as the source of an
after-create or after-delete data exchange. WebSocket subscribers need Read on
the association row as well as Peek on its table. Delete notifications use the
row's permissions at deletion time.

Use a non-administrator token when checking your grants. A link that requires
Refer returns `403` when the target doesn't grant it. For replacement, Refer
also applies to the links being removed. Run permission checks with a caller
that can make the edit and one that cannot, then read the persisted linkage
with an identity that can see both records.

To choose explicit permission bits for schema-managed grants, use
`DefaultGroups` or `AccessGroups`. See [[Permissions#share-with-a-group|Share with a Group]].

### Set a resource's group grant

Send one resource identifier with `attributes.permission` to set the permission
on its sharing link. PATCH edits an existing link and returns `404` if it is
absent. POST creates the link with the supplied mask or updates its existing
mask. Both return `204` on success and preserve every other link and mask.
This applies to the resource's `usergroup_id` relationship and its inverse on
`usergroup`. Account membership continues to use identifier-only requests.

```http
PATCH /api/document/DOCUMENT_ID/relationships/usergroup_id
Content-Type: application/vnd.api+json

{"data":[{"type":"usergroup","id":"GROUP_ID","attributes":{"permission":49152}}]}
```

The mask accepts Group permission bits only. An administrator can manage the
grant. A resource owner can manage it with Update access to the resource and
its table and Refer access to the group and its table. Member access still
depends on the resource's table permissions and any other grants.

Read the stored mask from `GET /api/document/DOCUMENT_ID/usergroup_id` by
matching `attributes.relation_reference_id` to the group ID. To apply a change
only while the stored mask matches that read, send it as
`attributes.expected_permission` alongside the new mask. An absent link or a
different mask returns `409` with this precondition. Without it, the operation
sets the supplied mask. Readback requires permission to see the relationship.

Set the mask to `0` to clear this link's grant, or send an identifier-only
DELETE to remove the link under the regular unlink permissions.

---

## Self-Referential Relationships

A nullable self-reference lets folders or categories form a hierarchy. Set
distinct names for the two directions.

```yaml
Relations:
  - Subject: category
    Object: category
    Relation: has_one
    SubjectName: child_categories
    ObjectName: parent_id
```

Set the parent with `PATCH /api/category/CATEGORY_ID/relationships/parent_id`
and send its identifier. Read the parent via GET on that URL. To find children,
filter the category collection by the `parent_id` foreign key.

```bash
curl --get \
  -H "Authorization: Bearer $TOKEN" \
  --data-urlencode 'query=[{"column":"parent_id","operator":"is","value":"PARENT_ID"}]' \
  "http://localhost:6336/api/category"
```

To move a category to the root, clear `attributes.parent_id` on its record.
If parents can be reassigned, validate acyclicity in the application action
that performs the move.

---

## Polymorphic Relationships

For a comment that can belong to a post or a photo, give it two named nullable
references and validate that exactly one is present in the action that creates
or moves it. This keeps each target subject to Daptin's foreign-key and Refer
checks.

```yaml
Relations:
  - Subject: comment
    Object: post
    Relation: has_one
    ObjectName: post_id
  - Subject: comment
    Object: photo
    Relation: has_one
    ObjectName: photo_id
```

If many record types need to share the same relationships, consider giving
them a common resource that represents the linkable item. A free-form type
and ID field would need validation and authorization from your application.

---

## Deleting Related Records

Daptin does not currently apply an `OnDelete` rule from a relation definition.
Do not rely on `cascade`, `restrict`, `set_null`, or `set_default` in a schema
file to change delete behavior. Update or delete related records explicitly
through Daptin's resource API before deleting the record they reference.

## Complete Example

```yaml
Tables:
  - TableName: blog_post
    Columns:
      - Name: title
        ColumnType: label
      - Name: content
        ColumnType: content

  - TableName: comment
    Columns:
      - Name: body
        ColumnType: content

  - TableName: tag
    Columns:
      - Name: name
        ColumnType: label
        IsUnique: true

Relations:
  # Each post belongs to an author
  - Subject: blog_post
    Object: user_account
    Relation: belongs_to
    ObjectName: author_id

  # Each comment belongs to a post
  - Subject: comment
    Object: blog_post
    Relation: belongs_to

  # Posts can have many tags
  - Subject: blog_post
    Object: tag
    Relation: has_many
```

This creates:
- `blog_post.author_id` → `user_account.id`
- `comment.blog_post_id` → `blog_post.id`
- `blog_post_blog_post_id_has_tag_tag_id` join table

---

## See Also

- [[Core-Concepts|Core Concepts]] - Standard columns and entity model
- [[Schema-Definition|Schema Definition]] - Full schema syntax
- [[CRUD-Operations|CRUD Operations]] - API usage
- [[Filtering-and-Pagination|Filtering and Pagination]] - Query related data
