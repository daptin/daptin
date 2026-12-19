# Email Actions

**Tested ✓** - All examples verified against running Daptin instance (2026-01-26)

Send emails programmatically using custom actions with email performers.

---

## Important: Performers, Not Direct Actions

`mail.send`, `mail.unpack`, and `aws.mail.send` are **performers**, not direct REST endpoints. You cannot call them directly like `/action/world/mail.send`. Instead, use them in custom actions' `OutFields`.

**See Also:** [[Custom-Actions|Custom Actions Guide]] for creating custom actions.

---

## Quick Start: Send Email

### 1. Create Custom Action

Create `schema_email.yaml`:

```yaml
Actions:
  - Name: send_notification
    Label: Send Notification Email
    OnType: world
    InstanceOptional: true
    InFields:
      - Name: recipient
        ColumnName: recipient
        ColumnType: email
        IsNullable: false
      - Name: subject
        ColumnName: subject
        ColumnType: label
        IsNullable: false
      - Name: message
        ColumnName: message
        ColumnType: content
        IsNullable: false
    OutFields:
      - Type: mail.send
        Method: EXECUTE
        Attributes:
          from: "noreply@yourdomain.com"
          to: "![recipient]"
          subject: "~subject"
          body: "~message"
```

**Note:** The `to` parameter uses JavaScript array syntax `![recipient]` to convert string to array.

Restart Daptin to load the schema.

### 2. Call Your Custom Action

```bash
curl -X POST http://localhost:6336/action/world/send_notification \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "attributes": {
      "recipient": "user@example.com",
      "subject": "Welcome",
      "message": "Thank you for signing up!"
    }
  }'
```

---

## mail.unpack Performer

Decode the RFC822 value from an authorized `mail` action subject for later
outcomes without creating application records or assets itself. Define this as
an instance action on `mail`; Daptin loads and authorizes the subject before the
performer runs. `RequestSubjectRelations` hydrates the existing file column for
both database-backed and cloud-store-backed mail.

```yaml
Name: unpack
OnType: mail
InstanceOptional: false
RequestSubjectRelations:
  - mail
OutFields:
  - Type: mail.unpack
    Method: EXECUTE
    Reference: unpacked
    Attributes:
      mail: "~subject.mail"
```

`unpacked` contains `envelope`, `preferred_text_body`, `optional_html_body`, and
`parts` in deterministic MIME order. `envelope.sent_date` is the parsed original
MIME `Date` header as a UTC RFC 3339 string. The field is omitted when the header
is missing or invalid. Mailbox `internal_date` records when the message entered
the mailbox.

Envelope address entries have a separate display `name` and `address`. The
`address` is a bare mailbox (addr-spec), with quotes and escapes where the
local part requires them. For example, `"last, first"@example.test` can be
used directly as a draft recipient address.

Each part has `index`, `kind`, `media_type`,
`filename`, `content_id`, `content_disposition`, `presentation`, `decoded_size`, `sha256`, and
`content`. `content` is a normal Daptin file value with Base64 `contents`, so a
later resource outcome can assign it to a file column.

Use `presentation` when presenting or quoting a message: `body` marks a selected
plain or HTML body, `html-resource` identifies a part available to that HTML's
CID lookups, `attachment` identifies an independent downloadable part, and
`unselected` preserves a MIME leaf that is not part of the chosen presentation.
Use the related entity's declared root and alternative order when choosing the
presentation. Duplicate IDs within the selected scope do not bind inline.
Leaves with unsupported charsets or transfer encodings remain at their
original indexes as `application/octet-stream`, with `presentation` set to
`unselected`. Their available opaque bytes are never used as text or inline
resources. Supported sibling bodies and attachments remain usable, and the
original message source retains the exact transport bytes.
When the Base64 decoder detects corrupted data, the part retains its index,
has `presentation: "damaged"`, and returns an empty payload rather than a
partly decoded file. The other parts and the original message source remain
available. MIME framing errors still fail the unpack action.

The optional integer limits are `max_raw_size`, `max_decoded_size`,
`max_part_size`, `max_header_size`, `max_parts`, and `max_nesting_depth`. They
may only reduce the server bounds. Omitted values use the defaults; zero,
negative, fractional, malformed, or above-bound values are rejected. Defaults are
25 MiB raw, 32 MiB decoded total, 16 MiB per part, 1 MiB of headers, 256 parts,
and 20 nesting levels.

---

## mail.send Performer

Queue DKIM-signed email for direct delivery to each recipient's MX server.

### Parameters

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `from` | string | Yes | Sender email address; must match a configured `mail_account.username` |
| `to` | array of strings | Yes | Recipient email addresses |
| `subject` | string | Yes | Email subject line |
| `body` | string | Yes | Email body (plain text) |
| `mail_server_hostname` | string | No | Assert the hostname of the sender account's related mail server |
| `send_immediately` | boolean | No | Start background outbox delivery without waiting for the scheduled task |
| `attempt_delivery` | boolean | No | Alias for `send_immediately` |

### Sending Mail

The `from` mail account's `mail_server_id` relationship selects the SMTP
identity. Delivery looks up the recipient domain's MX records.

```yaml
OutFields:
  - Type: mail.send
    Method: EXECUTE
    Attributes:
      from: "noreply@mydomain.com"
      to: "![recipient_email]"
      subject: "~email_subject"
      body: "~email_body"
      send_immediately: true
```

**Prerequisites:**
- The sender's mail account must be related to a Daptin mail server
- Sender address in `from` must exist as a Daptin `mail_account.username`; the action's permission controls who can invoke the workflow
- See [[SMTP-Server|SMTP Server Guide]] for setup
- For production DNS, DKIM, and retry behavior, see [[Production-Mail-Delivery]]

If `mail_server_hostname` is supplied, it must match the related mail server;
it does not select or override the relationship. Daptin signs with the domain
from the `from` address. For example, `from: "login@example.com"` signs with
`example.com` while the related server may be `mail.example.com`.

When the message is queued, Daptin also appends one copy to the sender's
`Sent` mailbox under the mail account owner's identity. Outbox retries do not
create additional `Sent` copies.

### Multiple Recipients

```yaml
OutFields:
  - Type: mail.send
    Method: EXECUTE
    Attributes:
      from: "noreply@mydomain.com"
      to: "![email1, email2, email3].split(',').map(e => e.trim())"
      subject: "~subject"
      body: "~body"
```

### Limitations

- Body is always plain text (no HTML support in basic mode)
- No attachments support
- No CC/BCC recipients
- For advanced features, use `aws.mail.send` or configure SMTP server

---

## aws.mail.send Performer

Send email via AWS Simple Email Service (SES).

### Parameters

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `from` | string | Yes | Sender email (must be verified in SES) |
| `to` | array of strings | Yes | Recipient emails |
| `subject` | string | Yes | Email subject |
| `text` | string | No* | Plain text body |
| `html` | string | No* | HTML body |
| `cc` | array of strings | No | CC recipients |
| `bcc` | array of strings | No | BCC recipients |
| `credential` | string | Yes | Name of stored AWS credential |

*Either `text` or `html` is required. If both are supplied, `text` is used; `body` is not supported.

### Step 1: Create AWS Credential

First, store your AWS credentials:

```bash
curl -X POST http://localhost:6336/api/credential \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/vnd.api+json" \
  -d '{
    "data": {
      "type": "credential",
      "attributes": {
        "name": "aws-ses-prod",
        "content": "{\"access_key\":\"AKIAXXXXXXXX\",\"secret_key\":\"your-secret-key\",\"region\":\"us-east-1\",\"token\":\"\"}"
      }
    }
  }'
```

**Credential Format:**
```json
{
  "access_key": "AKIAXXXXXXXX",
  "secret_key": "your-secret-key",
  "region": "us-east-1",
  "token": ""
}
```

### Step 2: Create Custom Action

```yaml
Actions:
  - Name: send_ses_email
    Label: Send AWS SES Email
    OnType: world
    InstanceOptional: true
    InFields:
      - Name: recipient
        ColumnName: recipient
        ColumnType: email
      - Name: subject
        ColumnName: subject
        ColumnType: label
      - Name: html_body
        ColumnName: html_body
        ColumnType: content
    OutFields:
      - Type: aws.mail.send
        Method: EXECUTE
        Attributes:
          from: "verified@yourdomain.com"
          to: "![recipient]"
          subject: "~subject"
          html: "~html_body"
          credential: "aws-ses-prod"
```

### Step 3: Call Your Action

```bash
curl -X POST http://localhost:6336/action/world/send_ses_email \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "attributes": {
      "recipient": "user@example.com",
      "subject": "HTML Email",
      "html_body": "<h1>Welcome!</h1><p>HTML email from AWS SES.</p>"
    }
  }'
```

### HTML Email with CC/BCC

```yaml
OutFields:
  - Type: aws.mail.send
    Method: EXECUTE
    Attributes:
      from: "noreply@mydomain.com"
      to: "![primary_recipient]"
      cc: "![cc_recipient]"
      bcc: "![bcc_recipient]"
      subject: "~subject"
      html: "<html><body>~html_content</body></html>"
      credential: "aws-ses-prod"
```

---

## sync_mail_servers Action

Reload SMTP server configuration from database.

### Endpoint

```
POST /action/mail_server/sync_mail_servers
```

### Usage

```bash
curl -X POST http://localhost:6336/action/mail_server/sync_mail_servers \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{}'
```

### When to Use

- After creating or modifying mail_server records
- After updating mail server TLS certificates
- To reload mail daemon configuration without restart

---

## Complete Example: User Registration with Email

Combine user creation with welcome email:

```yaml
Actions:
  - Name: register_user
    Label: Register New User
    OnType: user_account
    InstanceOptional: true
    InFields:
      - Name: email
        ColumnName: email
        ColumnType: email
        IsNullable: false
      - Name: name
        ColumnName: name
        ColumnType: label
        IsNullable: false
      - Name: password
        ColumnName: password
        ColumnType: password
        IsNullable: false
    Validations:
      - ColumnName: email
        Tags: required,email
      - ColumnName: password
        Tags: required,min=8
    OutFields:
      # 1. Create user account
      - Type: user_account
        Method: POST
        Reference: new_user
        SkipInResponse: true
        Attributes:
          email: "~email"
          name: "~name"
          password: "~password"
      # 2. Send welcome email
      - Type: mail.send
        Method: EXECUTE
        ContinueOnError: true
        Attributes:
          from: "welcome@mydomain.com"
          to: "![email]"
          subject: "Welcome to Our Service"
          body: "!`Hello ${name},\n\nThank you for registering!\n\nBest regards,\nThe Team`"
      # 3. Success notification
      - Type: client.notify
        Method: ACTIONRESPONSE
        Attributes:
          type: success
          title: Registration Complete
          message: "Account created for ~name. Check your email."
```

---

## Built-in Email Actions

Daptin includes these email-sending actions:

| Action | OnType | Purpose |
|--------|--------|---------|
| `reset-password` | user_account | Generate OTP and send password reset mail through `mail.send` with immediate delivery |
| `reset-password-verify` | user_account | Verify OTP and set the new password |
| `password.reset.begin` | performer | Legacy/internal reset-token performer that stores mail through the local mailbox path |

Check which flow your application invokes before debugging delivery. The
built-in `reset-password` action uses `mail.send`; the legacy/internal
`password.reset.begin` performer uses local mailbox storage via `TaskSaveMail`.

---

## SMTP Server Setup

For production email sending, configure an SMTP server:

**See:** [[SMTP-Server|SMTP Server Guide]] for complete setup instructions including:
- Mail server configuration
- Mail accounts and mailboxes
- TLS certificates
- DKIM signing
- DNS records (SPF, DKIM)

---

## Troubleshooting

### "dial tcp: lookup .: no such host"

**Cause:** No SMTP server configured, domain has no MX records

**Solutions:**
1. Configure a mail_server in Daptin
2. Use `mail_server_hostname` parameter
3. Use `aws.mail.send` instead

### "interface conversion: interface {} is []interface {}, not []string"

**Cause:** Bug in older Daptin versions (fixed 2026-01-26)

**Solution:** Use JavaScript array syntax in OutFields:
```yaml
to: "![recipient_email]"  # Converts string to array
```

### Action Returns 403 Forbidden

**Cause:** Permission restrictions on action

**Solution:** Check action permissions and user group membership

### AWS SES: "InvalidParameterValue"

**Cause:** Email address not verified in AWS SES

**Solution:** Verify sender email in AWS SES console

### Mail Not Received

**Checks:**
1. Check server logs: `tail -f /tmp/daptin.log | grep -i mail`
2. Verify SMTP server is running
3. Check DNS records (MX, SPF, DKIM)
4. Test with direct SMTP connection

---

## Email Templates

Use `template.render` for dynamic email bodies. `template.render` is an internal performer, so create a row in the `template` table first and reference it by name from your custom action.

Template row:

```json
{
  "name": "order_confirmation_email",
  "content": "Hello {{.customer_name}},\n\nYour order {{.order_id}} has been confirmed.\nTotal: {{.total}}\n",
  "mime_type": "text/plain",
  "url_pattern": "[]",
  "headers": "{}"
}
```

Action outcomes:

```yaml
OutFields:
  # 1. Render template
  - Type: template.render
    Method: EXECUTE
    Reference: rendered_email
    SkipInResponse: true
    Attributes:
      template: order_confirmation_email
      customer_name: "~customer_name"
      order_id: "~order_id"
      total: "~total_amount"

  # 2. Send rendered email
  - Type: mail.send
    Method: EXECUTE
    Attributes:
      from: "orders@mydomain.com"
      to: "~customer_email"
      subject: "Order Confirmation #~order_id"
      body: "!atob(rendered_email.content)"
      mail_server_hostname: "mail.mydomain.com"
      send_immediately: true
```

`template.render` returns base64 in `rendered_email.content`. Decode it with `!atob(rendered_email.content)` before passing it to `mail.send`, because `mail.send` expects a plain string body.

For HTML email, set the template `mime_type` to `text/html` and include the appropriate MIME headers/body structure required by your mail flow. The built-in `mail.send` performer accepts a raw body string and does not add multipart HTML formatting automatically.

---

## See Also

- [[Custom-Actions|Custom Actions]] - Creating and using custom actions
- [[SMTP-Server|SMTP Server]] - Complete SMTP server setup
- [[IMAP-Support|IMAP Support]] - Receiving emails
- [[Credentials|Credentials]] - Managing API credentials
