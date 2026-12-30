package resource

import (
	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/columns"
	"github.com/daptin/daptin/server/fsm"
	"github.com/daptin/daptin/server/table_info"
	"github.com/daptin/daptin/server/task"
)

var publicBookingActionPermission = auth.GuestExecute
var adminOnlyActionPermission = auth.None
var adminGroupExecutePermission = auth.GroupExecute
var adminQueuePermission = auth.GroupCRUD | auth.GroupExecute
var userAccountMembershipPermission = auth.None

const defaultCalendarColor = "#3B82F6"

var adminOnlyActionAccessGroups = table_info.DefaultGroupList{
	{Name: "administrators", Permission: &adminGroupExecutePermission},
}

func IsStandardColumn(colName string) bool {

	for _, col := range StandardColumns {
		if col.ColumnName == colName {
			return true
		}
	}

	return false
}

var StandardColumns = []api2go.ColumnInfo{
	{
		Name:            "id",
		ColumnName:      "id",
		DataType:        "INTEGER",
		IsPrimaryKey:    true,
		IsAutoIncrement: true,
		ExcludeFromApi:  true,
		ColumnDescription: "The primary internal identifier for each database record. This auto-incrementing " +
			"integer serves as the unique primary key but is excluded from API responses to maintain data abstraction.",
		ColumnType: "id",
	},
	{
		Name:       "version",
		ColumnName: "version",
		DataType:   "INTEGER",
		ColumnType: "measurement",
		ColumnDescription: "A counter that tracks the number of modifications made to a record. Starting at 1 for " +
			"new records, this integer increments with each update to support optimistic " +
			"concurrency control and change tracking. Exposed through the API.",
		DefaultValue:   "1",
		ExcludeFromApi: false,
	},
	{
		Name:       "created_at",
		ColumnName: "created_at",
		DataType:   "timestamp",
		ColumnDescription: "Timestamp recording when the record was initially created in the database. " +
			"Automatically set to the current time upon record creation and indexed for efficient temporal queries.",
		DefaultValue: "current_timestamp",
		ColumnType:   "datetime",
		IsIndexed:    true,
	},
	{
		Name:       "updated_at",
		ColumnName: "updated_at",
		DataType:   "timestamp",
		ColumnDescription: "Timestamp indicating when the record was last modified. This " +
			"non-nullable field is indexed to enable efficient filtering and sorting of records by modification time.",
		IsIndexed:  true,
		IsNullable: true,
		ColumnType: "datetime",
	},
	{
		Name:       "reference_id",
		ColumnName: "reference_id",
		DataType:   "blob",
		IsIndexed:  true,
		ColumnDescription: "A unique external identifier stored as a blob that allows referencing the record from " +
			"outside systems. This non-nullable field serves as a public-facing alias for the " +
			"internal ID and is indexed for quick lookups.",
		IsUnique:   true,
		IsNullable: false,
		ColumnType: "alias",
	},
	{
		Name:       "permission",
		ColumnName: "permission",
		DataType:   "int(11)",
		ColumnDescription: "An integer BITMASK value representing access control settings for the record. This field " +
			"determines what operations can be performed on the record based on user roles and privileges.",
		IsIndexed:  false,
		ColumnType: "value",
	},
}

var StandardRelations = []api2go.TableRelation{
	api2go.NewTableRelation("action", "belongs_to", "world"),
	api2go.NewTableRelation("feed", "belongs_to", "stream"),
	api2go.NewTableRelation("world", "has_many", "smd"),
	api2go.NewTableRelation("oauth_token", "has_one", "oauth_connect"),
	api2go.NewTableRelation("oauth_state", "has_one", "oauth_connect"),
	api2go.NewTableRelation("oauth_code", "belongs_to", "oauth_app"),
	api2go.NewTableRelation("oauth_access", "belongs_to", "oauth_app"),
	api2go.NewTableRelation("oauth_refresh", "belongs_to", "oauth_app"),
	api2go.NewTableRelation("oauth_grant", "belongs_to", "oauth_app"),
	api2go.NewTableRelation("data_exchange", "has_one", "oauth_token"),
	api2go.NewTableRelationWithNames("data_exchange", "user_data_exchange", "has_one", "user_account", "as_user_id"),
	api2go.NewTableRelationWithNames(EXCHANGE_RUN_TABLE_NAME, "execution_exchange", "has_one", "data_exchange", "data_exchange_id"),
	api2go.NewTableRelationWithNames(EXCHANGE_RUN_TABLE_NAME, "execution_user", "has_one", "user_account", "as_user_id"),
	api2go.NewTableRelation("timeline", "belongs_to", "world"),
	api2go.NewTableRelation("llm_provider", "has_one", "credential"),
	api2go.NewTableRelation("llm_deployment", "belongs_to", "llm_model"),
	api2go.NewTableRelation("llm_deployment", "belongs_to", "llm_provider"),
	api2go.NewTableRelation("llm_file", "belongs_to", "document"),
	api2go.NewTableRelationWithNames("api_usage", "child_usage_id", "has_one", "api_usage", "parent_usage_id"),
	api2go.NewTableRelationWithNames("llm_batch", "input_batch_id", "belongs_to", "llm_file", "input_file_id"),
	api2go.NewTableRelationWithNames("llm_batch", "output_batch_id", "has_one", "llm_file", "output_file_id"),
	api2go.NewTableRelation("llm_batch_item", "belongs_to", "llm_batch"),
	api2go.NewTableRelation("api_member", "has_one", "api_plan"),
	api2go.NewTableRelation("api_usage", "has_one", "api_plan"),
	api2go.NewTableRelation("api_usage", "has_one", "api_member"),
	api2go.NewTableRelation("api_quota", "has_one", "api_plan"),
	api2go.NewTableRelation("api_quota", "has_one", "api_member"),
	api2go.NewTableRelation("site", "has_one", "cloud_store"),
	api2go.NewTableRelationWithNames("collection", "scheduling_mail_account", "has_one", "mail_account", "scheduling_mail_account_id"),
	api2go.NewTableRelation("outbox", "belongs_to", "mail_server"),
	api2go.NewTableRelationWithNames("outbox", "queued_mail", "has_one", "mail", "sent_mail_id"),
	api2go.NewTableRelation("mail_account", "belongs_to", "mail_server"),
	api2go.NewTableRelation("mail_box", "belongs_to", "mail_account"),
	api2go.NewTableRelation("mail", "belongs_to", "mail_box"),
	api2go.NewTableRelationWithNames("task", "task_executed", "has_one", USER_ACCOUNT_TABLE_NAME, "as_user_id"),
	api2go.NewTableRelation("calendar", "has_one", "collection"),
	api2go.NewTableRelationWithNames("bookable", "destination_calendar", "belongs_to", "collection", "destination_collection_id"),
	api2go.NewTableRelation("bookable", "has_many", "collection"),
	api2go.NewTableRelation("booking", "belongs_to", "bookable"),
	api2go.NewTableRelation("booking", "belongs_to", "calendar"),
	api2go.NewTableRelation("cal_mail", "has_one", "collection"),
	api2go.NewTableRelation("cal_mail", "has_one", "outbox"),
	api2go.NewTableRelation("cal_mail", "has_one", "mail"),
	api2go.NewTableRelation("contact", "has_one", "address_book"),
	api2go.NewTableRelationWithNames("user_otp_account", "primary_user_otp", "belongs_to", "user_account", "otp_of_account"),
}

var SystemSmds []fsm.LoopbookFsmDescription
var SystemExchanges []ExchangeContract

var bookingAttemptFields = []api2go.ColumnInfo{
	{Name: "bookable_ref", ColumnName: "bookable_ref", ColumnType: "alias"},
	{Name: "start", ColumnName: "start", ColumnType: "label"},
	{Name: "guest_name", ColumnName: "guest_name", ColumnType: "label"},
	{Name: "guest_email", ColumnName: "guest_email", ColumnType: "label"},
	{Name: "attempt_key", ColumnName: "attempt_key", ColumnType: "label"},
	{Name: "answers", ColumnName: "answers", ColumnType: "json", IsNullable: true},
}

var bookingAttemptAttributes = map[string]interface{}{
	"bookable_ref": "~bookable_ref", "start": "~start", "guest_name": "~guest_name",
	"guest_email": "~guest_email", "attempt_key": "~attempt_key", "answers": "~answers",
}

var SystemActions = []actionresponse.Action{
	{
		Name: "set_calendar", Label: "Set required booking calendar", OnType: "bookable", InstanceOptional: true,
		InFields:  []api2go.ColumnInfo{{Name: "bookable_ref", ColumnName: "bookable_ref", ColumnType: "alias"}, {Name: "calendar_ref", ColumnName: "calendar_ref", ColumnType: "alias"}, {Name: "enabled", ColumnName: "enabled", ColumnType: "value"}},
		OutFields: []actionresponse.Outcome{{Type: "bookable.set_calendar", Method: "EXECUTE", Attributes: map[string]interface{}{"bookable_ref": "~bookable_ref", "calendar_ref": "~calendar_ref", "enabled": "~enabled"}}},
	},
	{
		Name: "slots", Label: "Available appointment slots", OnType: "bookable", InstanceOptional: true,
		Permission: &publicBookingActionPermission,
		InFields:   []api2go.ColumnInfo{{Name: "bookable_ref", ColumnName: "bookable_ref", ColumnType: "alias"}, {Name: "date", ColumnName: "date", ColumnType: "label"}},
		OutFields:  []actionresponse.Outcome{{Type: "bookable.slots", Method: "EXECUTE", Attributes: map[string]interface{}{"bookable_ref": "~bookable_ref", "date": "~date"}}},
	},
	{
		Name: "reserve", Label: "Reserve appointment", OnType: "bookable", InstanceOptional: true,
		Permission: &publicBookingActionPermission,
		InFields:   bookingAttemptFields,
		OutFields:  []actionresponse.Outcome{{Type: "bookable.reserve", Method: "EXECUTE", Attributes: bookingAttemptAttributes}},
	},
	{
		Name: "lookup_attempt", Label: "Look up reservation attempt", OnType: "bookable", InstanceOptional: true,
		Permission: &publicBookingActionPermission,
		InFields:   bookingAttemptFields,
		OutFields:  []actionresponse.Outcome{{Type: "bookable.lookup_attempt", Method: "EXECUTE", Attributes: bookingAttemptAttributes}},
	},
	{
		Name: "fence_attempt", Label: "Close reservation attempt", OnType: "bookable", InstanceOptional: true,
		Permission: &publicBookingActionPermission,
		InFields:   bookingAttemptFields,
		OutFields:  []actionresponse.Outcome{{Type: "bookable.fence_attempt", Method: "EXECUTE", Attributes: bookingAttemptAttributes}},
	},
	{
		Name: "status", Label: "Appointment status", OnType: "bookable", InstanceOptional: true,
		Permission: &publicBookingActionPermission,
		InFields:   []api2go.ColumnInfo{{Name: "booking_ref", ColumnName: "booking_ref", ColumnType: "alias"}, {Name: "token", ColumnName: "token", ColumnType: "label"}},
		OutFields:  []actionresponse.Outcome{{Type: "bookable.status", Method: "EXECUTE", Attributes: map[string]interface{}{"booking_ref": "~booking_ref", "token": "~token"}}},
	},
	{
		Name: "cancel", Label: "Cancel appointment", OnType: "bookable", InstanceOptional: true,
		Permission: &publicBookingActionPermission,
		InFields: []api2go.ColumnInfo{
			{Name: "booking_ref", ColumnName: "booking_ref", ColumnType: "alias"},
			{Name: "token", ColumnName: "token", ColumnType: "label"},
			{Name: "attempt_key", ColumnName: "attempt_key", ColumnType: "label", IsNullable: true},
		},
		OutFields: []actionresponse.Outcome{{Type: "bookable.cancel", Method: "EXECUTE", Attributes: map[string]interface{}{
			"booking_ref": "~booking_ref", "token": "~token", "attempt_key": "~attempt_key",
		}}},
	},
	{
		Name: "reschedule", Label: "Reschedule appointment", OnType: "bookable", InstanceOptional: true,
		Permission: &publicBookingActionPermission,
		InFields: []api2go.ColumnInfo{
			{Name: "booking_ref", ColumnName: "booking_ref", ColumnType: "alias"},
			{Name: "token", ColumnName: "token", ColumnType: "label"},
			{Name: "start", ColumnName: "start", ColumnType: "label"},
			{Name: "attempt_key", ColumnName: "attempt_key", ColumnType: "label", IsNullable: true},
		},
		OutFields: []actionresponse.Outcome{{Type: "bookable.reschedule", Method: "EXECUTE", Attributes: map[string]interface{}{
			"booking_ref": "~booking_ref", "token": "~token", "start": "~start", "attempt_key": "~attempt_key",
		}}},
	},
	{
		Name:             "share",
		Label:            "Set address book group access",
		OnType:           "address_book",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{Name: "address_book_reference_id", ColumnName: "address_book_reference_id", ColumnType: "alias"},
			{Name: "usergroup_id", ColumnName: "usergroup_id", ColumnType: "alias"},
			{Name: "permission", ColumnName: "permission", ColumnType: "value"},
		},
		OutFields: []actionresponse.Outcome{{
			Type: "address_book.share", Method: "EXECUTE",
			Attributes: map[string]interface{}{
				"address_book_id": "~address_book_reference_id", "usergroup_id": "~usergroup_id", "permission": "~permission",
			},
		}},
	},
	{
		Name:             "share_user",
		Label:            "Set address book access for an account",
		OnType:           "address_book",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{Name: "address_book_reference_id", ColumnName: "address_book_reference_id", ColumnType: "alias"},
			{Name: "user_account_id", ColumnName: "user_account_id", ColumnType: "alias"},
			{Name: "permission", ColumnName: "permission", ColumnType: "value"},
		},
		OutFields: []actionresponse.Outcome{{
			Type: "address_book.share", Method: "EXECUTE",
			Attributes: map[string]interface{}{
				"address_book_id": "~address_book_reference_id", "target_user_id": "~user_account_id", "permission": "~permission",
			},
		}},
	},
	{
		Name:             "share",
		Label:            "Set calendar group access",
		OnType:           "collection",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{Name: "calendar_reference_id", ColumnName: "calendar_reference_id", ColumnType: "alias"},
			{Name: "usergroup_id", ColumnName: "usergroup_id", ColumnType: "alias"},
			{Name: "permission", ColumnName: "permission", ColumnType: "value"},
		},
		OutFields: []actionresponse.Outcome{{
			Type:   "calendar.share",
			Method: "EXECUTE",
			Attributes: map[string]interface{}{
				"collection_id": "~calendar_reference_id",
				"usergroup_id":  "~usergroup_id",
				"permission":    "~permission",
			},
		}},
	},
	{
		Name:             "share_user",
		Label:            "Set calendar access for an account",
		OnType:           "collection",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{Name: "calendar_reference_id", ColumnName: "calendar_reference_id", ColumnType: "alias"},
			{Name: "user_account_id", ColumnName: "user_account_id", ColumnType: "alias"},
			{Name: "recipient_email", ColumnName: "recipient_email", ColumnType: "email"},
			{Name: "permission", ColumnName: "permission", ColumnType: "value"},
		},
		OutFields: []actionresponse.Outcome{{
			Type:   "calendar.share",
			Method: "EXECUTE",
			Attributes: map[string]interface{}{
				"collection_id":  "~calendar_reference_id",
				"target_user_id": "~user_account_id",
				"target_email":   "~recipient_email",
				"permission":     "~permission",
			},
		}},
	},
	{
		Name:             "share_capabilities",
		Label:            "Get calendar sharing capabilities",
		OnType:           "collection",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{Name: "calendar_reference_id", ColumnName: "calendar_reference_id", ColumnType: "alias"},
		},
		OutFields: []actionresponse.Outcome{{
			Type:   "calendar.share_capabilities",
			Method: "EXECUTE",
			Attributes: map[string]interface{}{
				"collection_id": "~calendar_reference_id",
			},
		}},
	},
	{
		Name:             "prepare_sharing",
		Label:            "Prepare revocable calendar sharing",
		OnType:           "collection",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{Name: "calendar_reference_id", ColumnName: "calendar_reference_id", ColumnType: "alias"},
		},
		OutFields: []actionresponse.Outcome{{
			Type: "calendar.prepare_sharing", Method: "EXECUTE",
			Attributes: map[string]interface{}{"collection_id": "~calendar_reference_id"},
		}},
	},
	{
		Name:             "list_shares",
		Label:            "List calendar account shares",
		OnType:           "collection",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{Name: "calendar_reference_id", ColumnName: "calendar_reference_id", ColumnType: "alias"},
			{Name: "cursor", ColumnName: "cursor", ColumnType: "alias", IsNullable: true},
		},
		OutFields: []actionresponse.Outcome{{
			Type: "calendar.list_shares", Method: "EXECUTE",
			Attributes: map[string]interface{}{
				"collection_id": "~calendar_reference_id", "cursor": "~cursor",
			},
		}},
	},
	{
		Name:             "discover",
		Label:            "Discover accessible calendars",
		OnType:           "collection",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{Name: "cursor", ColumnName: "cursor", ColumnType: "alias", IsNullable: true},
		},
		OutFields: []actionresponse.Outcome{{
			Type: "calendar.discover", Method: "EXECUTE",
			Attributes: map[string]interface{}{"cursor": "~cursor"},
		}},
	},
	{
		Name:             "event_capabilities",
		Label:            "Get calendar event capabilities",
		OnType:           "collection",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{Name: "calendar_reference_id", ColumnName: "calendar_reference_id", ColumnType: "alias"},
			{Name: "event_reference_id", ColumnName: "event_reference_id", ColumnType: "alias"},
		},
		OutFields: []actionresponse.Outcome{{
			Type:   "calendar.event_capabilities",
			Method: "EXECUTE",
			Attributes: map[string]interface{}{
				"collection_id": "~calendar_reference_id",
				"event_id":      "~event_reference_id",
			},
		}},
	},
	{
		Name:             "split_series",
		Label:            "Split a recurring calendar event",
		OnType:           "collection",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{Name: "calendar_reference_id", ColumnName: "calendar_reference_id", ColumnType: "alias"},
			{Name: "event_reference_id", ColumnName: "event_reference_id", ColumnType: "alias"},
			{Name: "source_etag", ColumnName: "source_etag", ColumnType: "label"},
			{Name: "recurrence_id", ColumnName: "recurrence_id", ColumnType: "label"},
			{Name: "successor_name", ColumnName: "successor_name", ColumnType: "label"},
			{Name: "successor_ical", ColumnName: "successor_ical", ColumnType: "content"},
			{Name: "operation_id", ColumnName: "operation_id", ColumnType: "alias"},
		},
		OutFields: []actionresponse.Outcome{{
			Type: "calendar.split_series", Method: "EXECUTE",
			Attributes: map[string]interface{}{
				"calendar_reference_id": "~calendar_reference_id", "event_reference_id": "~event_reference_id",
				"source_etag": "~source_etag", "recurrence_id": "~recurrence_id",
				"successor_name": "~successor_name", "successor_ical": "~successor_ical", "operation_id": "~operation_id",
			},
		}},
	},
	{
		Name: "import_files_from_store",
		Description: `Imports file metadata from cloud storage into a specified database table. This action scans the configured cloud storage path and creates database records for each file found, storing the file path and metadata.

**Side Effects:**
- Creates new records in the target table
- Each record contains file metadata in a JSON field
- Does not copy actual file content, only references

**Required Permissions:** Execute permission on world table

**Common Errors:**
- "invalid table" - Target table doesn't exist
- Cloud storage not configured properly
- Insufficient permissions on target table`,
		Category:         "Data Operations",
		Label:            "Import files data to a table",
		OnType:           "world",
		InstanceOptional: false,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "table_name",
				ColumnType: "label",
				ColumnName: "table_name",
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "cloud_store.files.import",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"table_name": "$.table_name",
				},
			},
		},
	},
	{
		Name:             "install_integration",
		Description:      "Installs and configures a third-party integration. This action sets up external service integrations, enabling Daptin to connect with various APIs, webhooks, and external systems.",
		Category:         "System Actions",
		Label:            "Install integration",
		OnType:           "integration",
		InstanceOptional: false,
		OutFields: []actionresponse.Outcome{
			{
				Type:   "integration.install",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"reference_id": "$.reference_id",
				},
			},
		},
	},
	{
		Name: "download_certificate",
		Description: `Downloads the SSL/TLS certificate in PEM format for a specific hostname. Returns the certificate file as a base64-encoded download.

**Response Type:** client.file.download

**File Format:** PEM certificate (.crt)

**Common Use Cases:**
- Backup SSL certificates
- Certificate inspection and validation
- Deployment to other systems`,
		Category:         "Certificate Management",
		Label:            "Download certificate",
		OnType:           "certificate",
		InstanceOptional: false,
		OutFields: []actionresponse.Outcome{
			{
				Type:   "client.file.download",
				Method: "ACTIONRESPONSE",
				Attributes: map[string]interface{}{
					"content":     "!btoa(subject.certificate_pem)",
					"name":        "!subject.hostname + '.pem.crt'",
					"contentType": "application/x-x509-ca-cert",
					"message":     "!'Certificate for ' + subject.hostname",
				},
			},
		},
	},
	{
		Name:             "get_action_schema",
		Label:            "Get Action Schema",
		OnType:           "action",
		InstanceOptional: false,
		OutFields: []actionresponse.Outcome{
			{
				Type:   "client.file.download",
				Method: "ACTIONRESPONSE",
				Attributes: map[string]interface{}{
					"content":     "!btoa(subject.action_schema)",
					"name":        "!subject.action_name + '.action.json'",
					"contentType": "application/json",
					"message":     "!'Action Schema for ' + subject.action_name",
				},
			},
		},
	},
	{
		Name:             "download_public_key",
		Description:      "Downloads the public key associated with a certificate. This action provides access to the public key component of SSL/TLS certificates for cryptographic operations or verification purposes.",
		Category:         "Certificate Management",
		Label:            "Download public key",
		OnType:           "certificate",
		InstanceOptional: false,
		OutFields: []actionresponse.Outcome{
			{
				Type:   "client.file.download",
				Method: "ACTIONRESPONSE",
				Attributes: map[string]interface{}{
					"content":     "!btoa(subject.public_key_pem)",
					"name":        "!subject.hostname + '.pem.key.pub'",
					"contentType": "application/x-x509-ca-cert",
					"message":     "!'Public Key for ' + subject.hostname",
				},
			},
		},
	},
	{
		Name: "generate_acme_certificate",
		Description: `Generates a Let's Encrypt SSL/TLS certificate using the ACME protocol. Automatically handles domain validation and certificate issuance.

**Prerequisites:**
- Domain must be publicly accessible
- Port 80 must be available for HTTP challenge
- Valid email for notifications

**Side Effects:**
- Creates/updates certificate record
- Configures HTTPS for the hostname
- Stores certificate and private key

**Rate Limits:** Let's Encrypt rate limits apply (5 certificates per domain per week)`,
		Category:         "Certificate Management",
		Label:            "Generate ACME certificate",
		OnType:           "certificate",
		InstanceOptional: false,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "email",
				ColumnType: "label",
				ColumnName: "email",
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "acme.tls.generate",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"email":       "~email",
					"certificate": "~subject",
				},
			},
		},
	},
	{
		Name:             "generate_self_certificate",
		Description:      "Generates a self-signed SSL/TLS certificate. Useful for development environments or internal services where a trusted certificate authority is not required.",
		Category:         "Certificate Management",
		Label:            "Generate Self certificate",
		OnType:           "certificate",
		InstanceOptional: false,
		InFields:         []api2go.ColumnInfo{},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "self.tls.generate",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"certificate": "~subject",
				},
			},
		},
	},
	{
		Name: "register_otp",
		Description: `Registers a mobile number for OTP-based authentication. Associates a phone number with the current user account for two-factor authentication.

**SMS Provider Required:** Configured SMS gateway (Twilio, AWS SNS, etc.)

**Validation:**
- Mobile number format validation
- Duplicate number check
- User authentication required`,
		Category:         "User Management",
		Label:            "Register Mobile Number",
		OnType:           USER_ACCOUNT_TABLE_NAME,
		InstanceOptional: false,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "mobile_number",
				ColumnName: "mobile_number",
				ColumnType: "label",
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:      "otp.generate",
				Method:    "EXECUTE",
				Reference: "otp",
				Attributes: map[string]interface{}{
					"email":   "$.email",
					"mobile":  "~mobile_number",
					"purpose": "enrollment",
				},
			},
			//{
			//	Type:      "2factor.in",
			//	Method:    "GET_api_key-SMS-phone_number-otp",
			//	Condition: "!mobile_number != null && mobile_number != undefined && mobile_number != ''",
			//	Attributes: map[string]interface{}{
			//		"phone_number": "~mobile_number",
			//		"otp":          "$otp.otp",
			//	},
			//},
		},
	},
	{
		Name:             "verify_mobile_number",
		Label:            "Verify Mobile Number",
		OnType:           "user_otp_account",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "mobile_number",
				ColumnName: "mobile_number",
				ColumnType: "label",
			},
			{
				Name:       "email",
				ColumnName: "email",
				ColumnType: "label",
			},
			{
				Name:       "otp",
				ColumnName: "otp",
				ColumnType: "label",
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "otp.login.verify",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"otp":     "~otp",
					"mobile":  "~mobile_number",
					"email":   "~email",
					"purpose": "enrollment",
				},
			},
		},
	},
	{
		Name:             "send_otp",
		Description:      "Generates a one-time password for the authenticated account owner's existing verified OTP profile. It does not enroll arbitrary accounts.",
		Category:         "User Management",
		Label:            "Send OTP to mobile",
		OnType:           "user_otp_account",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "mobile_number",
				ColumnName: "mobile_number",
				ColumnType: "label",
			},
			{
				Name:       "email",
				ColumnName: "email",
				ColumnType: "label",
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:      "otp.generate",
				Method:    "EXECUTE",
				Reference: "otp",
				Attributes: map[string]interface{}{
					"email":   "~email",
					"mobile":  "~mobile_number",
					"purpose": "send",
				},
			},
			//{
			//	Type:      "2factor.in",
			//	Method:    "GET_api_key-SMS-phone_number-otp",
			//	Condition: "!mobile_number != null && mobile_number != undefined && mobile_number != ''",
			//	Attributes: map[string]interface{}{
			//		"phone_number": "~mobile_number",
			//		"otp":          "$otp.otp",
			//	},
			//},
		},
	},
	{
		Name: "verify_otp",
		Description: `Verifies a six-digit OTP for the authenticated account owner. Requires a previously enrolled and verified OTP profile and returns authentication tokens.

**Response Types:**
- client.token.set - JWT token for authentication
- client.cookie.set - HTTP cookie with token
- client.notify - Success/failure notification
- client.redirect - Redirect after successful login

**OTP protection:** Codes use a 120-second period with no adjacent-window skew. Atomic Olric counters allow five attempts per account and 50 per source per 15 minutes, and successful codes cannot be replayed.`,
		Category:         "User Management",
		Label:            "Login with OTP",
		OnType:           "user_account",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "otp",
				ColumnName: "otp",
				ColumnType: "label",
			},
			{
				Name:       "mobile_number",
				ColumnName: "mobile_number",
				ColumnType: "label",
			},
			{
				Name:       "email",
				ColumnName: "email",
				ColumnType: "label",
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "otp.login.verify",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"otp":     "~otp",
					"mobile":  "~mobile_number",
					"email":   "~email",
					"purpose": "login",
				},
			},
		},
	},
	{
		Name: "remove_column",
		Description: `Permanently removes a column from a database table. This is a destructive DDL operation that cannot be undone.

**⚠️ WARNING:** All data in the column will be permanently deleted!

**Side Effects:**
- Executes ALTER TABLE DROP COLUMN
- Updates world schema metadata
- Triggers system reload (if configured)

**Validation:**
- Column must exist
- Cannot remove system columns
- Checks for dependent relationships`,
		Category:         "Schema Management",
		Label:            "Delete column",
		OnType:           "world",
		InstanceOptional: false,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "column_name",
				ColumnName: "column_name",
				ColumnType: "label",
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "world.column.delete",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"world_id":    "$.reference_id",
					"column_name": "~column_name",
				},
			},
		},
	},
	{
		Name: "remove_table",
		Description: `Permanently deletes an entire database table and all its data. This is an irreversible destructive operation.

**⚠️ CRITICAL WARNING:**
- All table data will be permanently lost
- All relationships will be broken
- All associated actions will be deleted
- Cannot be undone!

**Required:** Administrator privileges`,
		Category:         "Schema Management",
		Label:            "Delete table",
		OnType:           "world",
		InstanceOptional: false,
		InFields:         []api2go.ColumnInfo{},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "world.delete",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"world_id": "$.reference_id",
				},
			},
		},
	},
	{
		Name: "rename_column",
		Description: `Renames a column in a database table while preserving all data.

**Side Effects:**
- Executes ALTER TABLE RENAME COLUMN
- Updates world schema metadata
- Updates all references in the system

**Validation:**
- New name cannot be a reserved word
- Column must exist
- New name must be unique in table
- Spaces converted to underscores`,
		Category:         "Schema Management",
		Label:            "Rename column",
		OnType:           "world",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "table_name",
				ColumnName: "table_name",
				ColumnType: "label",
			},
			{
				Name:       "column_name",
				ColumnName: "column_name",
				ColumnType: "label",
			},
			{
				Name:       "new_column_name",
				ColumnName: "new_column_name",
				ColumnType: "label",
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "world.column.rename",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"world_name":      "~table_name",
					"column_name":     "~column_name",
					"new_column_name": "~new_column_name",
				},
			},
		},
	},
	{
		Name: "sync_site_storage",
		Description: `Synchronizes files between a site and its configured cloud storage using rclone. Performs bidirectional sync to ensure consistency.

**Sync Direction:** Bidirectional (local ↔ cloud)

**Performance:** May take time for large sites

**Side Effects:**
- Creates/updates/deletes files in cloud storage
- Updates local file cache
- Logs sync operations`,
		Category:         "Storage Management",
		Label:            "Sync site storage",
		OnType:           "site",
		InstanceOptional: false,
		InFields:         []api2go.ColumnInfo{},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "site.storage.sync",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"cloud_store_id": "$.cloud_store_id",
					"site_id":        "$.reference_id",
				},
			},
		},
	},
	{
		Name:             "sync_column_storage",
		Description:      "Synchronizes file-type column data with external cloud storage. Ensures that files referenced in database columns are properly stored in the configured cloud storage backend.",
		Category:         "Storage Management",
		Label:            "Sync column storage",
		OnType:           "world",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "Table name",
				ColumnName: "table_name",
				ColumnType: "label",
			},
			{
				Name:       "Column name",
				ColumnName: "column_name",
				ColumnType: "label",
			},
			{
				Name:       "Credential name",
				ColumnName: "credential_name",
				ColumnType: "label",
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "column.storage.sync",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"column_name":     "~column_name",
					"credential_name": "~credential_name",
					"table_name":      "~table_name",
				},
			},
		},
	},
	{
		Name: "sync_mail_servers",
		Description: `Synchronizes email configurations with IMAP/SMTP servers. Fetches emails and updates mailbox state.

**Supported Protocols:**
- IMAP for receiving
- SMTP for sending
- OAuth2 authentication

**Side Effects:**
- Creates mail_box records for new emails
- Updates sync timestamps
- May trigger email processing workflows`,
		Category:         "System Actions",
		Label:            "Sync Mail Servers",
		OnType:           "mail_server",
		InstanceOptional: true,
		InFields:         []api2go.ColumnInfo{},
		OutFields: []actionresponse.Outcome{
			{
				Type:       "mail.servers.sync",
				Method:     "EXECUTE",
				Attributes: map[string]interface{}{},
			},
		},
	},
	{
		Name:             "status",
		Label:            "Mailbox Status",
		OnType:           "mail_box",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "mail_account_id",
				ColumnName: "mail_account_id",
				ColumnType: "label",
				IsNullable: true,
			},
			{
				Name:       "mail_box_id",
				ColumnName: "mail_box_id",
				ColumnType: "label",
				IsNullable: true,
			},
			{
				Name:         "page_size",
				ColumnName:   "page_size",
				ColumnType:   "value",
				DefaultValue: "50",
				IsNullable:   true,
			},
			{
				Name:         "page_number",
				ColumnName:   "page_number",
				ColumnType:   "value",
				DefaultValue: "1",
				IsNullable:   true,
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "mail_box.status",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"mail_account_id": "~mail_account_id",
					"mail_box_id":     "~mail_box_id",
					"page_size":       "~page_size",
					"page_number":     "~page_number",
				},
			},
		},
	},
	{
		Name:             "unpack",
		Label:            "Read message",
		OnType:           "mail",
		InstanceOptional: true,
		InFields:         []api2go.ColumnInfo{{Name: "message_ref", ColumnName: "message_ref", ColumnType: "alias", IsNullable: false}},
		OutFields: []actionresponse.Outcome{{
			Type: "mail.read", Method: "EXECUTE",
			Attributes: map[string]interface{}{"mail_id": "~message_ref"},
		}},
	},
	{
		Name:             "source",
		Label:            "Original message source",
		OnType:           "mail",
		InstanceOptional: true,
		InFields:         []api2go.ColumnInfo{{Name: "message_ref", ColumnName: "message_ref", ColumnType: "alias", IsNullable: false}},
		OutFields: []actionresponse.Outcome{{Type: "mail.read", Method: "EXECUTE",
			Attributes: map[string]interface{}{"mail_id": "~message_ref", "format": "source"},
		}},
	},
	{
		Name:             "draft_save",
		Label:            "Save mail draft",
		OnType:           "mail_account",
		InstanceOptional: true,
		InFields:         []api2go.ColumnInfo{{Name: "draft", ColumnName: "draft", ColumnType: "json", IsNullable: false}},
		OutFields:        []actionresponse.Outcome{{Type: "mail.draft.save", Method: "EXECUTE", Attributes: map[string]interface{}{"draft": "~draft"}}},
	},
	{
		Name: "draft_status", Label: "Reconcile mail draft", OnType: "mail_account", InstanceOptional: true,
		InFields:  []api2go.ColumnInfo{{Name: "draft", ColumnName: "draft", ColumnType: "json", IsNullable: false}},
		OutFields: []actionresponse.Outcome{{Type: "mail.draft.status", Method: "EXECUTE", Attributes: map[string]interface{}{"draft": "~draft"}}},
	},
	{
		Name: "draft_delete", Label: "Discard mail draft", OnType: "mail_account", InstanceOptional: true,
		InFields:  []api2go.ColumnInfo{{Name: "draft", ColumnName: "draft", ColumnType: "json", IsNullable: false}},
		OutFields: []actionresponse.Outcome{{Type: "mail.draft.delete", Method: "EXECUTE", Attributes: map[string]interface{}{"draft": "~draft"}}},
	},
	{
		Name: "submit", Label: "Submit saved mail draft", OnType: "mail_account", InstanceOptional: true,
		InFields:  []api2go.ColumnInfo{{Name: "submission", ColumnName: "submission", ColumnType: "json", IsNullable: false}},
		OutFields: []actionresponse.Outcome{{Type: "mail.submit", Method: "EXECUTE", Attributes: map[string]interface{}{"submission": "~submission"}}},
	},
	{
		Name: "submission_status", Label: "Reconcile mail submission", OnType: "mail_account", InstanceOptional: true,
		InFields:  []api2go.ColumnInfo{{Name: "submission", ColumnName: "submission", ColumnType: "json", IsNullable: false}},
		OutFields: []actionresponse.Outcome{{Type: "mail.submission.status", Method: "EXECUTE", Attributes: map[string]interface{}{"submission": "~submission"}}},
	},
	{
		Name: "message_state", Label: "State mail message", OnType: "mail_account", InstanceOptional: true,
		InFields:  []api2go.ColumnInfo{{Name: "message", ColumnName: "message", ColumnType: "json", IsNullable: false}},
		OutFields: []actionresponse.Outcome{{Type: "mail.message.state", Method: "EXECUTE", Attributes: map[string]interface{}{"message": "~message"}}},
	},
	{
		Name: "message_flags", Label: "Flags mail message", OnType: "mail_account", InstanceOptional: true,
		InFields:  []api2go.ColumnInfo{{Name: "message", ColumnName: "message", ColumnType: "json", IsNullable: false}},
		OutFields: []actionresponse.Outcome{{Type: "mail.message.flags", Method: "EXECUTE", Attributes: map[string]interface{}{"message": "~message"}}},
	},
	{
		Name: "message_move", Label: "Move mail message", OnType: "mail_account", InstanceOptional: true,
		InFields:  []api2go.ColumnInfo{{Name: "message", ColumnName: "message", ColumnType: "json", IsNullable: false}},
		OutFields: []actionresponse.Outcome{{Type: "mail.message.move", Method: "EXECUTE", Attributes: map[string]interface{}{"message": "~message"}}},
	},
	{
		Name: "message_archive", Label: "Archive mail message", OnType: "mail_account", InstanceOptional: true,
		InFields:  []api2go.ColumnInfo{{Name: "message", ColumnName: "message", ColumnType: "json", IsNullable: false}},
		OutFields: []actionresponse.Outcome{{Type: "mail.message.archive", Method: "EXECUTE", Attributes: map[string]interface{}{"message": "~message"}}},
	},
	{
		Name: "message_trash", Label: "Trash mail message", OnType: "mail_account", InstanceOptional: true,
		InFields:  []api2go.ColumnInfo{{Name: "message", ColumnName: "message", ColumnType: "json", IsNullable: false}},
		OutFields: []actionresponse.Outcome{{Type: "mail.message.trash", Method: "EXECUTE", Attributes: map[string]interface{}{"message": "~message"}}},
	},
	{
		Name: "message_delete", Label: "Delete mail message", OnType: "mail_account", InstanceOptional: true,
		InFields:  []api2go.ColumnInfo{{Name: "message", ColumnName: "message", ColumnType: "json", IsNullable: false}},
		OutFields: []actionresponse.Outcome{{Type: "mail.message.delete", Method: "EXECUTE", Attributes: map[string]interface{}{"message": "~message"}}},
	},
	{
		Name: "folder_create", Label: "Create mail folder", OnType: "mail_account", InstanceOptional: true,
		InFields:  []api2go.ColumnInfo{{Name: "folder", ColumnName: "folder", ColumnType: "json", IsNullable: false}},
		OutFields: []actionresponse.Outcome{{Type: "mail.folder.create", Method: "EXECUTE", Attributes: map[string]interface{}{"folder": "~folder"}}},
	},
	{
		Name: "folder_rename", Label: "Rename mail folder", OnType: "mail_account", InstanceOptional: true,
		InFields:  []api2go.ColumnInfo{{Name: "folder", ColumnName: "folder", ColumnType: "json", IsNullable: false}},
		OutFields: []actionresponse.Outcome{{Type: "mail.folder.rename", Method: "EXECUTE", Attributes: map[string]interface{}{"folder": "~folder"}}},
	},
	{
		Name: "folder_delete", Label: "Delete mail folder", OnType: "mail_account", InstanceOptional: true,
		InFields:  []api2go.ColumnInfo{{Name: "folder", ColumnName: "folder", ColumnType: "json", IsNullable: false}},
		OutFields: []actionresponse.Outcome{{Type: "mail.folder.delete", Method: "EXECUTE", Attributes: map[string]interface{}{"folder": "~folder"}}},
	},
	{
		Name:             "process_outbox",
		Label:            "Process Outbox Queue",
		OnType:           "outbox",
		InstanceOptional: true,
		InFields:         []api2go.ColumnInfo{},
		OutFields: []actionresponse.Outcome{
			{
				Type:       "outbox.process",
				Method:     "EXECUTE",
				Attributes: map[string]interface{}{},
			},
		},
	},
	{
		Name:             "process_itip",
		Label:            "Process calendar mail",
		OnType:           "mail",
		InstanceOptional: false,
		Permission:       &adminOnlyActionPermission,
		AccessGroups:     adminOnlyActionAccessGroups,
		InFields: []api2go.ColumnInfo{
			{Name: "mail_id", ColumnName: "mail_id", ColumnType: "alias"},
			{Name: "collection_id", ColumnName: "collection_id", ColumnType: "alias", IsNullable: true},
		},
		OutFields: []actionresponse.Outcome{{
			Type: "itip.process_mail", Method: "EXECUTE",
			Attributes: map[string]interface{}{"mail_id": "~mail_id", "collection_id": "~collection_id"},
		}},
	},
	{
		Name: "acknowledge", Label: "Acknowledge calendar message", OnType: "cal_mail",
		InFields: []api2go.ColumnInfo{{Name: "cal_mail_id", ColumnName: "cal_mail_id", ColumnType: "alias"}},
		OutFields: []actionresponse.Outcome{{Type: "itip.acknowledge", Method: "EXECUTE",
			Attributes: map[string]interface{}{"message_id": "~cal_mail_id"}}},
	},
	{
		Name: "scheduling_status", Label: "Calendar mail delivery status", OnType: "collection",
		InFields: []api2go.ColumnInfo{
			{Name: "collection_id", ColumnName: "collection_id", ColumnType: "alias"},
			{Name: "message_id", ColumnName: "message_id", ColumnType: "alias"},
		},
		OutFields: []actionresponse.Outcome{{Type: "itip.delivery_status", Method: "EXECUTE",
			Attributes: map[string]interface{}{"collection_id": "~collection_id", "message_id": "~message_id"}}},
	},
	{
		Name: "reconcile_delivery", Label: "Reconcile calendar delivery", OnType: "cal_mail",
		InstanceOptional: true, Permission: &adminOnlyActionPermission, AccessGroups: adminOnlyActionAccessGroups,
		OutFields: []actionresponse.Outcome{{Type: "itip.reconcile_delivery", Method: "EXECUTE", Attributes: map[string]interface{}{}}},
	},
	{
		Name:             "process_data_exchange_executions",
		Label:            "Process Data Exchange Executions",
		OnType:           EXCHANGE_RUN_TABLE_NAME,
		InstanceOptional: true,
		Permission:       &adminOnlyActionPermission,
		AccessGroups:     adminOnlyActionAccessGroups,
		InFields:         []api2go.ColumnInfo{},
		OutFields: []actionresponse.Outcome{
			{
				Type:       "data_exchange.execution.process",
				Method:     "EXECUTE",
				Attributes: map[string]interface{}{},
			},
		},
	},
	{
		Name:             "retry_data_exchange_execution",
		Label:            "Retry Data Exchange Execution",
		OnType:           EXCHANGE_RUN_TABLE_NAME,
		InstanceOptional: false,
		Permission:       &adminOnlyActionPermission,
		AccessGroups:     adminOnlyActionAccessGroups,
		InFields:         []api2go.ColumnInfo{},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "data_exchange.execution.retry",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"subject": "~subject",
				},
			},
		},
	},
	{
		Name: "generate_random_data",
		Description: `Generates realistic test data for a specified table based on column types.

**Data Generation:**
- Names: Realistic person names
- Emails: Valid format test emails
- Dates: Random dates within reasonable ranges
- Numbers: Random within column constraints
- Text: Lorem ipsum style content

**Batch Size:** Processes in batches of 100 records`,
		Category:         "Data Operations",
		Label:            "Generate random data",
		OnType:           "world",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "Number of records",
				ColumnName: "count",
				ColumnType: "measurement",
			},
			{
				Name:       "Table name",
				ColumnName: "table_name",
				ColumnType: "label",
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "generate.random.data",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"count":             "~count",
					"table_name":        "~table_name",
					"user_reference_id": "$user.reference_id",
					"user_account_id":   "$user.id",
				},
			},
		},
		Validations: []columns.ColumnTag{
			{
				ColumnName: "count",
				Tags:       "gt=0",
			},
		},
	},
	{
		Name: "export_data",
		Description: `Exports table data with advanced options for filtering and formatting.

**Supported Formats:**
- JSON (default) - Complete data with relationships
- CSV - Flat tabular format
- XLSX - Excel with formatting
- XML - Structured XML
- PDF - Formatted reports
- HTML - Web-viewable tables

**Options:**
- Column selection
- Include/exclude headers
- Custom page size
- Filter expressions

**Response:** Base64-encoded file download`,
		Category:         "Data Operations",
		Label:            "Export data for backup",
		OnType:           "world",
		InstanceOptional: true,
		Permission:       &adminOnlyActionPermission,
		AccessGroups:     adminOnlyActionAccessGroups,
		InFields: []api2go.ColumnInfo{
			{
				ColumnName: "table_name",
				Name:       "table_name",
				ColumnType: "label",
			},
			{
				ColumnName:   "format",
				Name:         "format",
				ColumnType:   "label",
				DefaultValue: "json",
			},
			{
				ColumnName: "columns",
				Name:       "columns",
				ColumnType: "label",
			},
			{
				ColumnName: "include_headers",
				Name:       "include_headers",
				ColumnType: "truefalse",
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "__data_export",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"table_name":      "~table_name",
					"format":          "~format",
					"include_headers": "~include_headers",
					"columns":         "~columns",
				},
			},
		},
	},
	{
		Name:             "export_csv_data",
		Description:      "Exports table data specifically in CSV format. Optimized for spreadsheet applications and data analysis tools. Simpler alternative to export_data when only CSV is needed.",
		Category:         "Data Operations",
		Label:            "Export CSV data",
		OnType:           "world",
		InstanceOptional: true,
		Permission:       &adminOnlyActionPermission,
		AccessGroups:     adminOnlyActionAccessGroups,
		InFields: []api2go.ColumnInfo{
			{
				ColumnName: "table_name",
				Name:       "table_name",
				ColumnType: "label",
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "__csv_data_export",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"table_name": "~table_name",
				},
			},
		},
	},
	{
		Name: "import_data",
		Description: `Imports data from uploaded files with automatic format detection and validation.

**Supported Formats:**
- JSON (including JSON arrays)
- CSV (with header detection)
- Excel (.xlsx, .xls)
- YAML
- TOML
- HCL

**Options:**
- truncate_before_insert: Clear existing data
- batch_size: Processing chunk size

**Validation:**
- Column type checking
- Constraint validation
- Foreign key verification`,
		Category:         "Data Operations",
		Label:            "Import data from dump",
		OnType:           "world",
		InstanceOptional: false,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "Import file",
				ColumnName: "dump_file",
				ColumnType: "file.json|csv|xlsx",
				IsNullable: false,
			},
			{
				Name:       "truncate_before_insert",
				ColumnName: "truncate_before_insert",
				ColumnType: "truefalse",
			},
			{
				Name:       "batch_size",
				ColumnName: "batch_size",
				ColumnType: "measurement",
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "__data_import",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"world_reference_id":     "$.reference_id",
					"truncate_before_insert": "~truncate_before_insert",
					"dump_file":              "~dump_file",
					"table_name":             "$.table_name",
					"batch_size":             "~batch_size",
				},
			},
		},
	},
	{
		Name:             "check_read_access",
		Description:      "Checks whether the saved cloud store root can be listed.",
		Category:         "Storage Management",
		Label:            "Check read access",
		OnType:           "cloud_store",
		InstanceOptional: false,
		OutFields: []actionresponse.Outcome{{
			Type:       "cloudstore.read.check",
			Method:     "EXECUTE",
			Attributes: map[string]interface{}{"cloud_store_id": "$.reference_id"},
		}},
	},
	{
		Name: "upload_file",
		Description: `Uploads a file to configured cloud storage with automatic path resolution.

**File Handling:**
- Automatic MIME type detection
- Path sanitization
- Overwrite protection (configurable)
- Progress tracking for large files

**Storage Providers:** AWS S3, Google Cloud Storage, Azure Blob, Local filesystem`,
		Category:         "Storage Management",
		Label:            "Upload file to external store",
		OnType:           "cloud_store",
		InstanceOptional: false,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "File",
				ColumnName: "file",
				ColumnType: "file.*",
				IsNullable: false,
			},
			{
				Name:         "Path",
				ColumnName:   "path",
				ColumnType:   "label",
				IsNullable:   true,
				DefaultValue: "",
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "cloudstore.file.upload",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"file":            "~file",
					"credential_name": "$.credential_name",
					"store_type":      "$.store_type",
					"store_provider":  "$.store_provider",
					"path":            "~path",
					"root_path":       "$.root_path",
				},
			},
		},
	},
	{
		Name: "create_site",
		Description: `Creates a new website/application site with hosting configuration.

**Site Types:**
- static - Plain HTML/CSS/JS
- hugo - Hugo static site generator
- jekyll - Jekyll static site generator

**Auto-Configuration:**
- Creates storage directories
- Sets up routing rules
- Configures SSL (if enabled)
- Initializes site templates`,
		Category:         "Storage Management",
		Label:            "Create new site on this store",
		OnType:           "cloud_store",
		InstanceOptional: false,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "Site type",
				ColumnName: "site_type",
				ColumnType: "label",
				IsNullable: false,
			},
			{
				Name:         "Path",
				ColumnName:   "path",
				ColumnType:   "label",
				IsNullable:   false,
				DefaultValue: "",
			},
			{
				Name:       "Hostname",
				ColumnName: "hostname",
				ColumnType: "label",
				IsNullable: false,
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "cloudstore.site.create",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"credential_name": "$.credential_name",
					"store_type":      "$.store_type",
					"store_provider":  "$.store_provider",
					"cloud_store_id":  "$.reference_id",
					"path":            "~path",
					"user_account_id": "$user.reference_id",
					"hostname":        "~hostname",
					"site_type":       "~site_type",
					"root_path":       "$.root_path",
				},
			},
		},
	},

	{
		Name:             "delete_path",
		Description:      "Deletes a file or directory from cloud storage. Removes specified paths from the configured storage backend. Supports recursive deletion for directories.",
		Category:         "Storage Management",
		Label:            "Delete path on a site",
		OnType:           "cloud_store",
		InstanceOptional: false,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "Path",
				ColumnName: "path",
				ColumnType: "label",
				IsNullable: false,
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "site.file.delete",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"credential_name": "$.credential_name",
					"store_type":      "$.store_type",
					"store_provider":  "$.store_provider",
					"path":            "~path",
					"root_path":       "$.root_path",
				},
			},
		},
	},

	{
		Name:             "create_folder",
		Description:      "Creates a new directory in cloud storage. Establishes folder structures for organizing files in external storage systems. Creates parent directories if needed.",
		Category:         "Storage Management",
		Label:            "Create folder on a cloud store",
		OnType:           "cloud_store",
		InstanceOptional: false,
		InFields: []api2go.ColumnInfo{
			{
				Name:         "Path",
				ColumnName:   "path",
				ColumnType:   "label",
				IsNullable:   true,
				DefaultValue: "",
			},
			{
				Name:       "Name",
				ColumnName: "name",
				ColumnType: "label",
				IsNullable: false,
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "cloudstore.folder.create",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"credential_name": "$.credential_name",
					"store_type":      "$.store_type",
					"store_provider":  "$.store_provider",
					"path":            "~path",
					"name":            "~name",
					"root_path":       "$.root_path",
				},
			},
		},
	},

	{
		Name:             "move_path",
		Description:      "Moves or renames files/folders in cloud storage. Relocates content within the storage system while preserving file integrity and metadata.",
		Category:         "Storage Management",
		Label:            "Create folder on a cloud store",
		OnType:           "cloud_store",
		InstanceOptional: false,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "Source path",
				ColumnName: "source",
				ColumnType: "label",
			},
			{
				Name:       "Destination path",
				ColumnName: "destination",
				ColumnType: "label",
				IsNullable: false,
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "cloudstore.path.move",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"credential_name": "$.credential_name",
					"store_type":      "$.store_type",
					"store_provider":  "$.store_provider",
					"source":          "~source",
					"destination":     "~destination",
					"root_path":       "$.root_path",
				},
			},
		},
	},
	{
		Name: "list_files",
		Description: `Lists files and directories at a specified path with detailed metadata.

**Response Format:**
- File/directory names
- Size in bytes
- Last modified timestamp
- MIME types
- Directory indicators

**Supports:** Pagination, sorting, filtering`,
		Category:         "Storage Management",
		Label:            "List files in the site path",
		OnType:           "site",
		InstanceOptional: false,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "path",
				ColumnName: "path",
				ColumnType: "label",
				IsNullable: false,
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "site.file.list",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"site_id": "$.reference_id",
					"path":    "~path",
				},
			},
		},
	},

	{
		Name:             "get_file",
		Description:      "Retrieves a specific file from site storage. Downloads file content for viewing or processing. Returns base64-encoded content for binary files.",
		Category:         "Storage Management",
		Label:            "Get file at the path in site",
		OnType:           "site",
		InstanceOptional: false,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "path",
				ColumnName: "path",
				ColumnType: "label",
				IsNullable: false,
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "site.file.get",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"site_id": "$.reference_id",
					"path":    "~path",
				},
			},
		},
	},
	{
		Name:             "delete_file",
		Description:      "Removes a specific file from site storage. Permanently deletes the specified file from the site's storage location. Cannot be undone.",
		Category:         "Storage Management",
		Label:            "Delete file in the site",
		OnType:           "site",
		InstanceOptional: false,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "path",
				ColumnName: "path",
				ColumnType: "label",
				IsNullable: false,
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "site.file.delete",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"site_id": "$.reference_id",
					"path":    "~path",
				},
			},
		},
	},
	{
		Name: "upload_system_schema",
		Description: `Uploads and applies a new system configuration schema. Supports incremental updates and full replacements.

**Supported Formats:**
- JSON schema files
- YAML configurations
- SQL schema dumps

**Validation:**
- Schema syntax checking
- Compatibility verification
- Relationship validation

**⚠️ Caution:** Can significantly modify system behavior`,
		Category:         "Schema Management",
		Permission:       &adminOnlyActionPermission,
		AccessGroups:     adminOnlyActionAccessGroups,
		Label:            "Upload features",
		OnType:           "world",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "Schema file",
				ColumnName: "schema_file",
				ColumnType: "file.json|yaml|yml",
				IsNullable: false,
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "system_json_schema_update",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"json_schema": "~schema_file",
				},
			},
		},
	},
	{
		Name:             "validate_system_schema",
		Description:      "Administrators can submit a JSON or YAML schema_file to check it against installed definitions. The schema.validation response contains valid and an errors list. Validation leaves metadata and the restart marker unchanged.",
		Category:         "Schema Management",
		Permission:       &adminOnlyActionPermission,
		AccessGroups:     adminOnlyActionAccessGroups,
		Label:            "Validate schema",
		OnType:           "world",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "Schema file",
				ColumnName: "schema_file",
				ColumnType: "file.json|yaml|yml",
				IsNullable: false,
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "system_json_schema_validate",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"json_schema": "~schema_file",
				},
			},
		},
	},
	{
		Name: "upload_xls_to_system_schema",
		Description: `Imports Excel data with automatic schema detection and table creation.

**Smart Detection:**
- Column types from data
- Header row identification
- Sheet selection
- Data type inference

**Options:**
- Create new table
- Update existing table
- Merge with existing data`,
		Category:         "Data Operations",
		Label:            "Upload xls to entity",
		OnType:           "world",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "XLSX file",
				ColumnName: "data_xls_file",
				ColumnType: "file.xls|xlsx",
				IsNullable: false,
			},
			{
				Name:       "Entity name",
				ColumnName: "entity_name",
				ColumnType: "label",
				IsNullable: false,
			},
			{
				Name:       "Create entity if not exists",
				ColumnName: "create_if_not_exists",
				ColumnType: "truefalse",
				IsNullable: false,
			},
			{
				Name:       "Add missing columns",
				ColumnName: "add_missing_columns",
				ColumnType: "truefalse",
				IsNullable: false,
			},
		},
		Validations: []columns.ColumnTag{
			{
				ColumnName: "entity_name",
				Tags:       "required",
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "__upload_xlsx_file_to_entity",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"data_xls_file":        "~data_xls_file",
					"entity_name":          "~entity_name",
					"add_missing_columns":  "~add_missing_columns",
					"create_if_not_exists": "~create_if_not_exists",
				},
			},
		},
	},
	{
		Name: "upload_csv_to_system_schema",
		Description: `Imports CSV data with intelligent parsing and schema creation.

**CSV Parsing:**
- Auto-detect delimiter
- Header detection
- Quote handling
- Encoding detection

**Data Types:** Automatically inferred from content analysis`,
		Category:         "Data Operations",
		Label:            "Upload CSV to entity",
		OnType:           "world",
		InstanceOptional: true,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "CSV file",
				ColumnName: "data_csv_file",
				ColumnType: "file.csv",
				IsNullable: false,
			},
			{
				Name:       "Entity name",
				ColumnName: "entity_name",
				ColumnType: "label",
				IsNullable: false,
			},
			{
				Name:         "Create entity if not exists",
				ColumnName:   "create_if_not_exists",
				ColumnType:   "truefalse",
				DefaultValue: "false",
				IsNullable:   true,
			},
			{
				Name:         "Add missing columns",
				ColumnName:   "add_missing_columns",
				ColumnType:   "truefalse",
				DefaultValue: "false",
				IsNullable:   true,
			},
		},
		Validations: []columns.ColumnTag{
			{
				ColumnName: "entity_name",
				Tags:       "required",
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "__upload_csv_file_to_entity",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"data_csv_file":        "~data_csv_file",
					"entity_name":          "~entity_name",
					"add_missing_columns":  "~add_missing_columns",
					"create_if_not_exists": "~create_if_not_exists",
				},
			},
		},
	},
	{
		Name: "download_system_schema",
		Description: `Downloads the complete system configuration including all tables, columns, actions, and relationships.

**Export Contains:**
- Table definitions
- Column specifications
- Relationships and foreign keys
- Actions and workflows
- Permission settings
- State machines

**Format:** JSON schema compatible with upload_system_schema`,
		Category:         "Schema Management",
		Label:            "Download system schema",
		OnType:           "world",
		InstanceOptional: true,
		InFields:         []api2go.ColumnInfo{},
		OutFields: []actionresponse.Outcome{
			{
				Type:       "__download_cms_config",
				Method:     "EXECUTE",
				Attributes: map[string]interface{}{},
			},
		},
	},
	{
		Name:             "publish_to_topic",
		Label:            "Publish message to topic",
		InstanceOptional: true,
		OnType:           "world",
		InFields: []api2go.ColumnInfo{
			{
				Name:       "topicName",
				ColumnName: "topicName",
				ColumnType: "label",
				IsNullable: false,
			},
			{
				Name:       "message",
				ColumnName: "message",
				ColumnType: "content",
				IsNullable: false,
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "__publish_to_topic",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"topicName": "~topicName",
					"message":   "~message",
				},
			},
		},
	},
	{
		Name:             "mail_service_status",
		Category:         "System Actions",
		Label:            "Mail Service Status",
		OnType:           "world",
		InstanceOptional: true,
		Permission:       &adminOnlyActionPermission,
		AccessGroups:     adminOnlyActionAccessGroups,
		InFields:         []api2go.ColumnInfo{},
		OutFields:        []actionresponse.Outcome{{Type: "mail.service.status", Method: "EXECUTE", Attributes: map[string]interface{}{}}},
	},
	{
		Name:             "restart_daptin",
		Label:            "Restart Daptin",
		InstanceOptional: true,
		OnType:           "world",
		Permission:       &adminOnlyActionPermission,
		AccessGroups:     adminOnlyActionAccessGroups,
		InFields:         []api2go.ColumnInfo{{Name: "attempt_id", ColumnName: "attempt_id", ColumnType: "label", IsNullable: true}},
		OutFields: []actionresponse.Outcome{
			{Type: "__restart", Method: "EXECUTE", Attributes: map[string]interface{}{"attempt_id": "~attempt_id"}},
		},
	},
	{
		Name:             "restart_attempt_status",
		Label:            "Restart Attempt Status",
		InstanceOptional: true,
		OnType:           "world",
		Permission:       &adminOnlyActionPermission,
		AccessGroups:     adminOnlyActionAccessGroups,
		InFields:         []api2go.ColumnInfo{{Name: "attempt_id", ColumnName: "attempt_id", ColumnType: "label"}},
		OutFields:        []actionresponse.Outcome{{Type: "restart.attempt.status", Method: "EXECUTE", Attributes: map[string]interface{}{"attempt_id": "~attempt_id"}}},
	},
	{
		Name: "become_an_administrator",
		Description: `Elevates the current user to become the sole system administrator.

**🚨 CRITICAL BOOTSTRAPPING INFORMATION:**
- **Before first admin is set**: ALL users have full admin privileges by default
- **After this action**: Only the user who invoked this becomes admin, all other users lose admin rights
- **This can only be done ONCE**: After an admin exists, no other user can become admin
- **No going back**: Once set, the admin role cannot be transferred or revoked

**⚠️ SECURITY IMPLICATIONS:**
- First user to invoke this action becomes permanent admin
- All other existing users immediately lose admin privileges
- New users created after this will have standard permissions
- System requires restart after admin is set

**Prerequisites:**
- Must be authenticated (have valid JWT token)
- No administrator must exist in the system yet
- Will fail if an admin already exists

**Use Cases:**
- Initial system setup after first user creation
- Securing a fresh Daptin installation
- Converting from development to production mode

**Side Effects:**
- System will restart automatically
- All caches will be cleared
- Other logged-in users will need to re-authenticate

**Response:** Redirect to home page after 7 seconds`,
		Category:         "System Actions",
		Label:            "Become Daptin Administrator",
		InstanceOptional: true,
		OnType:           "world",
		InFields:         []api2go.ColumnInfo{},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "__become_admin",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"user_account_id": "$user.id",
					"user":            "~user",
				},
			},
		},
	},
	{
		Name: "signup",
		Description: `Creates a new user account with email/password authentication.

**🎯 IMPORTANT FOR NEW INSTALLATIONS:**
- If NO admin exists yet: New user will have FULL ADMIN privileges
- If admin exists: New user will have standard permissions
- First user should immediately invoke 'become_an_administrator' to secure the system

**Validation Requirements:**
- **Email**: Valid format, must be unique in system
- **Password**: MINIMUM 8 CHARACTERS (required)
- **Password Confirm**: Must exactly match password field
- **Name**: Required field, will be trimmed of whitespace
- **Mobile**: OPTIONAL - Leave empty if you don't have SMS/OTP configured

**⚠️ COMMON ISSUES:**
- "min and 0 more errors" = Password less than 8 characters
- "Decoding of secret as base32 failed" = OTP not configured, don't include mobile
- "required and 0 more errors" = Name field is missing

**Response:**
- Success notification
- Redirect to /auth/signin after 2 seconds
- User account created but needs to sign in

**Next Steps:**
1. Sign in with the created credentials
2. If first user, invoke 'become_an_administrator'
3. Configure system settings as needed`,
		Category:         "User Management",
		Label:            "Sign up",
		InstanceOptional: true,
		OnType:           USER_ACCOUNT_TABLE_NAME,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "name",
				ColumnName: "name",
				ColumnType: "label",
				IsNullable: false,
			},
			{
				Name:       "email",
				ColumnName: "email",
				ColumnType: "email",
				IsNullable: false,
			},
			{
				Name:       "mobile",
				ColumnName: "mobile",
				ColumnType: "label",
				IsNullable: true,
			},
			{
				Name:       "password",
				ColumnName: "password",
				ColumnType: "password",
				IsNullable: false,
			},
			{
				Name:       "Password Confirm",
				ColumnName: "passwordConfirm",
				ColumnType: "password",
				IsNullable: false,
			},
		},
		Validations: []columns.ColumnTag{
			{
				ColumnName: "email",
				Tags:       "email",
			},
			{
				ColumnName: "name",
				Tags:       "required",
			},
			{
				ColumnName: "password",
				Tags:       "eqfield=InnerStructField[passwordConfirm],min=8",
			},
		},
		Conformations: []columns.ColumnTag{
			{
				ColumnName: "email",
				Tags:       "email",
			},
			{
				ColumnName: "name",
				Tags:       "trim",
			},
			{
				ColumnName: "mobile",
				Tags:       "trim",
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:           USER_ACCOUNT_TABLE_NAME,
				Method:         "POST",
				Reference:      "user",
				SkipInResponse: true,
				Attributes: map[string]interface{}{
					"name":      "~name",
					"email":     "~email",
					"password":  "~password",
					"confirmed": "0",
				},
			},
			{
				Type:   "client.notify",
				Method: "ACTIONRESPONSE",
				Attributes: map[string]interface{}{
					"type":    "success",
					"title":   "Success",
					"message": "Sign-up successful. Redirecting to sign in",
				},
			},
			{
				Type:   "client.redirect",
				Method: "ACTIONRESPONSE",
				Attributes: map[string]interface{}{
					"location": "/auth/signin",
					"window":   "self",
					"delay":    2000,
				},
			},
		},
	},
	{
		Name:             "reset-password",
		Description:      "Initiates the password reset process. Sends a verification code to the user's registered email for password recovery. Codes expire after 15 minutes.",
		Category:         "User Management",
		Label:            "Reset password",
		InstanceOptional: true,
		OnType:           USER_ACCOUNT_TABLE_NAME,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "email",
				ColumnName: "email",
				ColumnType: "email",
				IsNullable: false,
			},
		},
		Validations: []columns.ColumnTag{
			{
				ColumnName: "email",
				Tags:       "email",
			},
		},
		Conformations: []columns.ColumnTag{
			{
				ColumnName: "email",
				Tags:       "email",
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:           USER_ACCOUNT_TABLE_NAME,
				Method:         "GET",
				Reference:      "user",
				SkipInResponse: true,
				Attributes: map[string]interface{}{
					"query": "[{\"column\": \"email\", \"operator\": \"is\", \"value\": \"$email\"}]",
				},
			},
			{
				Type:           "otp.generate",
				Method:         "EXECUTE",
				Reference:      "otp",
				SkipInResponse: true,
				Attributes: map[string]interface{}{
					"email":   "$email",
					"purpose": "password_reset",
				},
			},
			{
				Type:           "mail.send",
				Method:         "EXECUTE",
				SkipInResponse: true,
				Attributes: map[string]interface{}{
					"to":               "~email",
					"subject":          "Request for password reset",
					"body":             "Your verification code is: $otp.otp",
					"from":             "no-reply@localhost",
					"send_immediately": true,
				},
			},
		},
	},
	{
		Name:             "reset-password-verify",
		Description:      "Completes password reset with verification code. Validates the reset code and sets a new password for the user account. Invalidates all existing sessions.",
		Category:         "User Management",
		Label:            "Reset password verify code",
		InstanceOptional: true,
		OnType:           USER_ACCOUNT_TABLE_NAME,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "email",
				ColumnName: "email",
				ColumnType: "email",
				IsNullable: false,
			}, {
				Name:       "otp",
				ColumnName: "otp",
				ColumnType: "value",
				IsNullable: false,
			},
		},
		Validations: []columns.ColumnTag{
			{
				ColumnName: "email",
				Tags:       "email",
			},
		},
		Conformations: []columns.ColumnTag{
			{
				ColumnName: "email",
				Tags:       "email",
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:           USER_ACCOUNT_TABLE_NAME,
				Method:         "GET",
				Reference:      "user",
				SkipInResponse: true,
				Attributes: map[string]interface{}{
					"query": "[{\"column\": \"email\", \"operator\": \"is\", \"value\": \"$email\"}]",
				},
			},
			{
				Type:   "otp.login.verify",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"otp":     "~otp",
					"email":   "~email",
					"purpose": "password_reset",
				},
			},
			{
				Type:           "random.generate",
				Method:         "EXECUTE",
				Reference:      "newPassword",
				SkipInResponse: true,
				Attributes: map[string]interface{}{
					"type": "password",
				},
			},
			{
				Type:           USER_ACCOUNT_TABLE_NAME,
				SkipInResponse: true,
				Method:         "PATCH",
				Attributes: map[string]interface{}{
					"reference_id": "$user[0].reference_id",
					"password":     "!newPassword.value",
				},
			},
			{
				Type:           "mail.send",
				Method:         "EXECUTE",
				SkipInResponse: true,
				Attributes: map[string]interface{}{
					"to":               "~email",
					"subject":          "Request for password reset",
					"body":             "Your new password is: $newPassword.value",
					"from":             "no-reply@localhost",
					"send_immediately": true,
				},
			},
		},
	},
	{
		Name: "signin",
		Description: `Authenticates a user and returns JWT tokens for API access.

**Prerequisites:**
- User must exist (created via signup)
- Account must not be locked
- Email/password combination must be correct

**Request Format:**
- **email**: The email used during signup (case-insensitive)
- **password**: The exact password (case-sensitive)

**Response includes:**
- **JWT Token**: Bearer token for API authentication
- **Cookie**: Same token set as HTTP-only cookie
- **Expiry**: Token valid for 3 days by default
- **User Info**: Embedded in JWT claims (name, email, user ID)

**How to use the token:**
- Header: "Authorization: Bearer YOUR_JWT_TOKEN"
- All subsequent API calls should include this header
- Token contains user identity and permissions

**Response Actions:**
1. client.store.set - Stores token in browser localStorage
2. client.cookie.set - Sets HTTP-only cookie
3. client.notify - Shows success message
4. client.redirect - Redirects to home after 2 seconds

**Security Features:**
- Passwords stored using bcrypt
- Rate limiting on failed attempts
- Account lockout after 5 failures
- JWT includes issuer validation`,
		Category:         "User Management",
		Label:            "Sign in",
		InstanceOptional: true,
		OnType:           USER_ACCOUNT_TABLE_NAME,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "email",
				ColumnName: "email",
				ColumnType: "email",
				IsNullable: false,
			},
			{
				Name:       "password",
				ColumnName: "password",
				ColumnType: "password",
				IsNullable: false,
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "jwt.token",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"email":    "~email",
					"password": "~password",
				},
			},
		},
	},
	{
		Name: "oauth_login_begin",
		Description: `Initiates OAuth authentication flow with supported providers.

**Supported Providers:**
- Google
- Facebook
- GitHub
- Microsoft
- Custom OAuth2

**Flow:** Redirects to provider → User authorizes → Callback to oauth.login.response`,
		Category: "User Management",
		Label:    "Authenticate via OAuth",
		OnType:   "oauth_connect",
		InFields: []api2go.ColumnInfo{},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "oauth.client.redirect",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"authenticator": "$.name",
					"scope":         "$.scope",
				},
			},
		},
	},
	{
		Name:             "oauth.login.response",
		Description:      "Handles OAuth provider callback. Requires a provider-verified email for login, then signs in the matching account or creates a new account.",
		Category:         "User Management",
		Label:            "Handle OAuth login response code and state",
		InstanceOptional: true,
		OnType:           "oauth_token",
		InFields: []api2go.ColumnInfo{
			{
				Name:       "code",
				ColumnName: "code",
				ColumnType: "hidden",
				IsNullable: false,
			},
			{
				Name:       "state",
				ColumnName: "state",
				ColumnType: "hidden",
				IsNullable: false,
			},
			{
				Name:       "authenticator",
				ColumnName: "authenticator",
				ColumnType: "hidden",
				IsNullable: false,
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:           "oauth_connect",
				Method:         "GET",
				SkipInResponse: true,
				Reference:      "connection",
				Attributes: map[string]interface{}{
					"filter":       "~authenticator",
					"page[number]": "1",
					"page[size]":   "1",
				},
			},
			{
				Type:           "oauth.login.response",
				Method:         "EXECUTE",
				SkipInResponse: false,
				Reference:      "auth",
				Attributes: map[string]interface{}{
					"authenticator":     "~authenticator",
					"user_account_id":   "~user.id",
					"user_reference_id": "~user.reference_id",
					"state":             "~state",
					"code":              "~code",
				},
			},
			{
				Type:           "oauth.profile.exchange",
				Method:         "EXECUTE",
				Reference:      "profile",
				SkipInResponse: true,
				Condition:      "$connection[0].allow_login",
				Attributes: map[string]interface{}{
					"authenticator": "~authenticator",
					"token":         "$auth.access_token",
					"tokenInfoUrl":  "$connection[0].token_url",
					"profileUrl":    "$connection[0].profile_url",
				},
			},
			{
				Type:           USER_ACCOUNT_TABLE_NAME,
				Method:         "GET",
				Reference:      "user",
				SkipInResponse: true,
				Condition:      "$connection[0].allow_login",
				Attributes: map[string]interface{}{
					"filter": "!profile.email || profile.emailAddress",
				},
			},
			{
				Type:           USER_ACCOUNT_TABLE_NAME,
				Method:         "POST",
				Reference:      "user",
				SkipInResponse: true,
				Condition:      "!!user || (!user.length && !user.reference_id)",
				Attributes: map[string]interface{}{
					"email":    "!profile.email || profile.emailAddress",
					"name":     "!profile.displayName || profile.name || profile.email || profile.emailAddress || profile.sub || profile.id",
					"password": "!OAuthRandomToken()",
				},
			},
			{
				Type:           "usergroup",
				Method:         "POST",
				Reference:      "usergroup",
				SkipInResponse: true,
				Condition:      "!!user || (!user.length && !user.reference_id)",
				Attributes: map[string]interface{}{
					"name": "!'Home group for ' + ((profile.emails && profile.emails[0] && profile.emails[0].value) || profile.email || profile.emailAddress || profile.sub || profile.id)",
				},
			},
			{
				Type:           "user_account_user_account_id_has_usergroup_usergroup_id",
				Method:         "POST",
				SkipInResponse: true,
				Condition:      "!!user || (!user.length && !user.reference_id)",
				Attributes: map[string]interface{}{
					"user_account_id": "$user.reference_id",
					"usergroup_id":    "$usergroup.reference_id",
				},
			},
			{
				Type:      "jwt.token",
				Method:    "EXECUTE",
				Condition: "$connection[0].allow_login",
				Attributes: map[string]interface{}{
					"email":             "!profile.email || profile.emailAddress",
					"skipPasswordCheck": true,
				},
			},
			{
				Type:      "client.redirect",
				Method:    "ACTIONRESPONSE",
				Condition: "$connection[0].allow_login",
				Attributes: map[string]interface{}{
					"location": "/",
					"window":   "self",
					"delay":    2000,
				},
			},
		},
	},
	{
		Name:             "get_token",
		Label:            "Get decrypted OAuth token",
		OnType:           "oauth_token",
		InstanceOptional: false,
		InFields:         []api2go.ColumnInfo{},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "oauth.token",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"reference_id": "$.reference_id",
				},
			},
		},
	},
	{
		Name:             "register_client",
		Label:            "Register OAuth client",
		InstanceOptional: true,
		OnType:           "oauth_app",
		InFields: []api2go.ColumnInfo{
			{Name: "name", ColumnName: "name", ColumnType: "label", IsNullable: false},
			{Name: "redirect_uris", ColumnName: "redirect_uris", ColumnType: "content", IsNullable: false},
			{Name: "scopes", ColumnName: "scopes", ColumnType: "content", IsNullable: true},
			{Name: "grants", ColumnName: "grants", ColumnType: "label", IsNullable: true},
			{Name: "is_confidential", ColumnName: "is_confidential", ColumnType: "truefalse", IsNullable: true},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "oauth.client.register",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"request_attributes": "~attributes",
					"user":               "~user",
				},
			},
		},
	},
	{
		Name:             "update_client",
		Label:            "Update OAuth client",
		InstanceOptional: false,
		OnType:           "oauth_app",
		InFields: []api2go.ColumnInfo{
			{Name: "name", ColumnName: "name", ColumnType: "label", IsNullable: true},
			{Name: "redirect_uris", ColumnName: "redirect_uris", ColumnType: "content", IsNullable: true},
			{Name: "scopes", ColumnName: "scopes", ColumnType: "content", IsNullable: true},
			{Name: "grants", ColumnName: "grants", ColumnType: "label", IsNullable: true},
			{Name: "is_confidential", ColumnName: "is_confidential", ColumnType: "truefalse", IsNullable: true},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "oauth.client.update",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"request_attributes": "~attributes",
					"subject":            "~subject",
					"user":               "~user",
				},
			},
		},
	},
	{
		Name:             "rotate_client_secret",
		Label:            "Rotate OAuth client secret",
		InstanceOptional: false,
		OnType:           "oauth_app",
		InFields:         []api2go.ColumnInfo{},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "oauth.client.rotate_secret",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"subject": "~subject",
					"user":    "~user",
				},
			},
		},
	},
	{
		Name:             "disable_client",
		Label:            "Disable OAuth client",
		InstanceOptional: false,
		OnType:           "oauth_app",
		InFields:         []api2go.ColumnInfo{},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "oauth.client.disable",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"subject": "~subject",
					"user":    "~user",
				},
			},
		},
	},
	{
		Name:             "enable_client",
		Label:            "Enable OAuth client",
		InstanceOptional: false,
		OnType:           "oauth_app",
		InFields:         []api2go.ColumnInfo{},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "oauth.client.enable",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"subject": "~subject",
					"user":    "~user",
				},
			},
		},
	},
	{
		Name:             "revoke_client_tokens",
		Label:            "Revoke OAuth client tokens",
		InstanceOptional: false,
		OnType:           "oauth_app",
		InFields:         []api2go.ColumnInfo{},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "oauth.client.revoke_tokens",
				Method: "EXECUTE",
				Attributes: map[string]interface{}{
					"subject": "~subject",
					"user":    "~user",
				},
			},
		},
	},
	{
		Name: "add_exchange",
		Description: `Configures automated data synchronization with external services.

**Exchange Types:**
- Google Sheets sync
- REST API webhooks
- Database replication
- File system sync

**Sync Options:**
- One-way or bidirectional
- Scheduled or real-time
- Conflict resolution rules`,
		Category:         "Data Operations",
		Label:            "Add new data exchange",
		OnType:           "world",
		InstanceOptional: false,
		InFields: []api2go.ColumnInfo{
			{
				Name:       "name",
				ColumnName: "name",
				ColumnType: "label",
				IsNullable: false,
			},
			{
				Name:       "sheet_id",
				ColumnName: "sheet_id",
				ColumnType: "alias",
				IsNullable: false,
			},
			{
				Name:       "app_key Key",
				ColumnName: "app_key",
				ColumnType: "alias",
				IsNullable: false,
			},
		},
		OutFields: []actionresponse.Outcome{
			{
				Type:   "data_exchange",
				Method: "POST",
				Attributes: map[string]interface{}{
					"name":              "!'Export ' + subject.table_name + ' to excel sheet'",
					"source_attributes": "!JSON.stringify({name: subject.table_name})",
					"source_type":       "self",
					"target_type":       "gsheet-append",
					"options":           "!JSON.stringify({hasHeader: true})",
					"attributes":        "!JSON.stringify([{SourceColumn: '$self.description', TargetColumn: 'Task description'}])",
					"target_attributes": "!JSON.stringify({sheetUrl: 'https://content-sheets.googleapis.com/v4/spreadsheets/' + sheet_id + '/values/A1:append', appKey: app_key})",
				},
			},
		},
	},
}

var adminsGroup = table_info.DefaultGroups("administrators")
var adminQueueGroup = table_info.DefaultGroupList{
	{Name: "administrators", Permission: &adminQueuePermission},
}

var StandardTasks []task.Task

var StandardTables = []table_info.TableInfo{
	{
		TableName: "bookable", Icon: "fa-calendar-check", DefaultGroups: adminsGroup,
		DefaultPermission: auth.GuestExecute | auth.UserCRUD | auth.UserExecute,
		Columns: []api2go.ColumnInfo{
			{Name: "title", ColumnName: "title", ColumnType: "label", DataType: "varchar(200)", IsNullable: false},
			{Name: "published", ColumnName: "published", ColumnType: "value", DataType: "bool", IsNullable: false, DefaultValue: "false"},
			{Name: "event_class", ColumnName: "event_class", ColumnType: "label", DataType: "varchar(20)", IsNullable: false, DefaultValue: "'PRIVATE'"},
			{Name: "time_zone", ColumnName: "time_zone", ColumnType: "label", DataType: "varchar(100)", IsNullable: false},
			{Name: "weekly_hours", ColumnName: "weekly_hours", ColumnType: "json", DataType: "text", IsNullable: false},
			{Name: "date_overrides", ColumnName: "date_overrides", ColumnType: "json", DataType: "text", IsNullable: false, DefaultValue: "'{}'"},
			{Name: "duration_minutes", ColumnName: "duration_minutes", ColumnType: "value", DataType: "int(11)", IsNullable: false},
			{Name: "increment_minutes", ColumnName: "increment_minutes", ColumnType: "value", DataType: "int(11)", IsNullable: false},
			{Name: "buffer_before_minutes", ColumnName: "buffer_before_minutes", ColumnType: "value", DataType: "int(11)", IsNullable: false, DefaultValue: "0"},
			{Name: "buffer_after_minutes", ColumnName: "buffer_after_minutes", ColumnType: "value", DataType: "int(11)", IsNullable: false, DefaultValue: "0"},
			{Name: "minimum_notice_minutes", ColumnName: "minimum_notice_minutes", ColumnType: "value", DataType: "int(11)", IsNullable: false, DefaultValue: "0"},
			{Name: "horizon_days", ColumnName: "horizon_days", ColumnType: "value", DataType: "int(11)", IsNullable: false},
			{Name: "capacity", ColumnName: "capacity", ColumnType: "value", DataType: "int(11)", IsNullable: false, DefaultValue: "1"},
			{Name: "daily_limit", ColumnName: "daily_limit", ColumnType: "value", DataType: "int(11)", IsNullable: false, DefaultValue: "0"},
			{Name: "weekly_limit", ColumnName: "weekly_limit", ColumnType: "value", DataType: "int(11)", IsNullable: false, DefaultValue: "0"},
			{Name: "questions", ColumnName: "questions", ColumnType: "json", DataType: "text", IsNullable: true},
		},
		Validations: []columns.ColumnTag{{ColumnName: "date_overrides", Tags: "booking_date_overrides"}},
	},
	{
		TableName: "booking", Icon: "fa-calendar-check", DefaultGroups: adminsGroup,
		DefaultPermission: auth.UserCRUD,
		CompositeIndexes:  [][]string{{"bookable_id", "starts_at"}},
		Columns: []api2go.ColumnInfo{
			{Name: "starts_at", ColumnName: "starts_at", ColumnType: "datetime", DataType: "timestamp", IsNullable: false, IsIndexed: true},
			{Name: "ends_at", ColumnName: "ends_at", ColumnType: "datetime", DataType: "timestamp", IsNullable: false},
			{Name: "state", ColumnName: "state", ColumnType: "label", DataType: "varchar(20)", IsNullable: false},
			{Name: "guest_name", ColumnName: "guest_name", ColumnType: "label", DataType: "varchar(200)", IsNullable: false},
			{Name: "guest_email", ColumnName: "guest_email", ColumnType: "label", DataType: "varchar(200)", IsNullable: false},
			{Name: "attempt_hash", ColumnName: "attempt_hash", ColumnType: "label", DataType: "varchar(64)", IsUnique: true, IsNullable: false},
			{Name: "request_hash", ColumnName: "request_hash", ColumnType: "label", DataType: "varchar(64)", IsNullable: false},
			{Name: "answers", ColumnName: "answers", ColumnType: "json", DataType: "text", IsNullable: true},
		},
	},
	{
		TableName: bookingAttemptTable, IsHidden: true, DefaultGroups: adminsGroup,
		Permission: auth.UserPeek, DefaultPermission: auth.UserPeek,
		Columns: []api2go.ColumnInfo{
			// Keep the original scope even if the bookable is retired.
			{Name: "bookable_ref", ColumnName: "bookable_ref", ColumnType: "label", DataType: "varchar(36)", IsIndexed: true, IsNullable: false},
			{Name: "attempt_hash", ColumnName: "attempt_hash", ColumnType: "label", DataType: "varchar(64)", IsUnique: true, IsNullable: false, ExcludeFromApi: true},
			{Name: "request_hash", ColumnName: "request_hash", ColumnType: "label", DataType: "varchar(64)", IsNullable: false, ExcludeFromApi: true},
			// A receipt records a committed booking change. Reservation rejections leave it null.
			{Name: "receipt", ColumnName: "receipt", ColumnType: "content", DataType: "text", IsNullable: true, ExcludeFromApi: true},
		},
	},
	{
		TableName:     "document",
		IsHidden:      false,
		DefaultGroups: adminsGroup,
		Icon:          "fa-file",
		Columns: []api2go.ColumnInfo{
			{
				ColumnName:        "document_name",
				Name:              "document_name",
				ColumnType:        "label",
				DataType:          "varchar(768)",
				IsNullable:        false,
				IsIndexed:         true,
				ColumnDescription: "The name of the document file, used for identification and display purposes. This field is indexed for quick searching and retrieval.",
			},
			{
				ColumnName:        "document_path",
				Name:              "document_path",
				ColumnType:        "label",
				DataType:          "varchar(2048)",
				IsNullable:        false,
				IsIndexed:         false,
				ColumnDescription: "The file system path or URL where the document is stored. Supports paths up to 2048 characters.",
			},
			{
				ColumnName:        "document_extension",
				Name:              "document_extension",
				ColumnType:        "label",
				DataType:          "varchar(100)",
				IsNullable:        false,
				IsIndexed:         true,
				ColumnDescription: "The file extension of the document (e.g., pdf, docx, txt), used for file type identification and filtering. Indexed for quick file type searches.",
			},
			{
				ColumnName:        "mime_type",
				Name:              "mime_type",
				ColumnType:        "label",
				DataType:          "varchar(255)",
				IsNullable:        false,
				IsIndexed:         true,
				ColumnDescription: "The MIME type of the document (e.g., application/pdf, text/plain), which identifies the file format. Indexed to support content type filtering.",
			},
			{
				ColumnName:        "document_content",
				Name:              "document_content",
				IsForeignKey:      true,
				IsNullable:        false,
				ColumnType:        "file.*",
				DataType:          "longblob",
				ColumnDescription: "The actual binary content of the document, stored as a reference to cloud storage. Supports files of any type through the generic file.* handler.",
			},
		},
	},
	{
		TableName:        "calendar",
		IsHidden:         false,
		DefaultGroups:    adminsGroup,
		Icon:             "fa-calendar-alt",
		CompositeIndexes: [][]string{{"collection_id", "rpath"}},
		Columns: []api2go.ColumnInfo{
			{
				ColumnName:        "rpath",
				Name:              "rpath",
				ColumnType:        "label",
				IsUnique:          true,
				DataType:          "varchar(500)",
				IsNullable:        false,
				ColumnDescription: "The canonical CalDAV resource path for this calendar item.",
			},
			{Name: "uid", ColumnName: "uid", ColumnType: "label", DataType: "varchar(500)", IsIndexed: true, IsNullable: true},
			{Name: "organizer_address", ColumnName: "organizer_address", ColumnType: "label", DataType: "varchar(200)", IsIndexed: true, IsNullable: true},
			{Name: "schedule_tag", ColumnName: "schedule_tag", ColumnType: "label", DataType: "varchar(100)", IsNullable: true},
			{
				ColumnName:        "content",
				Name:              "content",
				ColumnType:        "file.ical",
				DataType:          "longblob",
				IsNullable:        false,
				IsForeignKey:      false,
				ColumnDescription: "The iCalendar (RFC 5545) format content of the calendar entry, stored as a binary blob. This contains all event details including dates, recurrence rules, and attendees.",
			},
			{Name: "attachments", ColumnName: "attachments", ColumnType: "file.*", DataType: "longblob", IsNullable: true,
				ColumnDescription: "Files attached to this calendar event. Configure this asset column with a cloud_store to enable CalDAV managed attachments."},
		},
	},
	{
		TableName: calendarReceiptTable, IsHidden: true, DefaultGroups: adminsGroup,
		Permission: auth.UserPeek, DefaultPermission: auth.UserPeek,
		Columns: []api2go.ColumnInfo{
			{Name: "operation_key", ColumnName: "operation_key", ColumnType: "label", DataType: "varchar(64)", IsUnique: true, IsNullable: false, ExcludeFromApi: true},
			{Name: "request_hash", ColumnName: "request_hash", ColumnType: "label", DataType: "varchar(64)", IsNullable: false, ExcludeFromApi: true},
			{Name: "receipt", ColumnName: "receipt", ColumnType: "content", DataType: "text", IsNullable: false, ExcludeFromApi: true},
		},
	},
	{
		TableName: RestartAttemptTable, IsHidden: true, DefaultGroups: adminsGroup,
		Permission: auth.UserPeek, DefaultPermission: auth.UserPeek,
		Columns: []api2go.ColumnInfo{
			{Name: "attempt_id", ColumnName: "attempt_id", ColumnType: "label", DataType: "varchar(36)", IsUnique: true, IsNullable: false, ExcludeFromApi: true},
		},
	},
	{
		TableName:     "dav_sync",
		IsHidden:      true,
		DefaultGroups: adminsGroup,
		Columns: []api2go.ColumnInfo{
			{Name: "collection_reference", ColumnName: "collection_reference", ColumnType: "label", DataType: "varchar(36)", IsIndexed: true, IsNullable: false},
			{Name: "token", ColumnName: "token", ColumnType: "label", DataType: "varchar(100)", IsIndexed: true, IsNullable: false},
			{Name: "segment", ColumnName: "segment", ColumnType: "value", DataType: "int(11)", IsIndexed: true, IsNullable: false},
			{Name: "state", ColumnName: "state", ColumnType: "content", DataType: "longtext", IsNullable: false},
			{Name: "expires_at", ColumnName: "expires_at", ColumnType: "value", DataType: "bigint", IsIndexed: true, IsNullable: false},
		},
	},
	{
		TableName:     "dav_clock",
		IsHidden:      true,
		DefaultGroups: adminsGroup,
		Columns: []api2go.ColumnInfo{
			{Name: "collection_reference", ColumnName: "collection_reference", ColumnType: "label", DataType: "varchar(36)", IsUnique: true, IsNullable: false},
			{Name: "revision", ColumnName: "revision", ColumnType: "value", DataType: "bigint", IsNullable: false},
		},
	},
	{
		TableName:        "dav_log",
		IsHidden:         true,
		DefaultGroups:    adminsGroup,
		CompositeIndexes: [][]string{{"collection_reference", "revision"}},
		Columns: []api2go.ColumnInfo{
			{Name: "collection_reference", ColumnName: "collection_reference", ColumnType: "label", DataType: "varchar(36)", IsIndexed: true, IsNullable: false},
			{Name: "revision", ColumnName: "revision", ColumnType: "value", DataType: "bigint", IsIndexed: true, IsNullable: false},
			{Name: "rpath", ColumnName: "rpath", ColumnType: "label", DataType: "varchar(500)", IsIndexed: true, IsNullable: false},
			{Name: "removed", ColumnName: "removed", ColumnType: "value", DataType: "int(11)", IsNullable: false},
			{Name: "read_grant", ColumnName: "read_grant", ColumnType: "content", DataType: "longtext", IsNullable: true},
			{Name: "expires_at", ColumnName: "expires_at", ColumnType: "value", DataType: "bigint", IsIndexed: true, IsNullable: false},
		},
	},
	{
		TableName:     "cal_mail",
		IsHidden:      false,
		DefaultGroups: adminsGroup,
		Icon:          "fa-envelope-open",
		Columns: []api2go.ColumnInfo{
			{Name: "message_key", ColumnName: "message_key", ColumnType: "label", DataType: "varchar(64)", IsUnique: true, IsIndexed: true, IsNullable: false},
			{Name: "event_reference", ColumnName: "event_reference", ColumnType: "label", DataType: "varchar(36)", IsNullable: true},
			{Name: "direction", ColumnName: "direction", ColumnType: "label", DataType: "varchar(10)", IsNullable: false},
			{Name: "method", ColumnName: "method", ColumnType: "label", DataType: "varchar(12)", IsNullable: false},
			{Name: "uid", ColumnName: "uid", ColumnType: "label", DataType: "varchar(500)", IsIndexed: true, IsNullable: false},
			{Name: "recurrence_id", ColumnName: "recurrence_id", ColumnType: "label", DataType: "varchar(100)", IsNullable: true},
			{Name: "sequence", ColumnName: "sequence", ColumnType: "value", DataType: "int(11)", IsNullable: false, DefaultValue: "0"},
			{Name: "sender_address", ColumnName: "sender_address", ColumnType: "label", DataType: "varchar(200)", IsNullable: false},
			{Name: "recipient_address", ColumnName: "recipient_address", ColumnType: "label", DataType: "varchar(200)", IsNullable: false},
			{Name: "icalendar", ColumnName: "icalendar", ColumnType: "content", DataType: "longtext", IsNullable: false},
			{Name: "inbound_cancel_proof", ColumnName: "inbound_cancel_proof", ColumnType: "label", DataType: "varchar(64)", IsNullable: true},
			{Name: "state", ColumnName: "state", ColumnType: "label", DataType: "varchar(20)", IsNullable: false},
			{Name: "acknowledged_at", ColumnName: "acknowledged_at", ColumnType: "datetime", DataType: "timestamp", IsNullable: true},
		},
	},
	{
		TableName:        "contact",
		IsHidden:         false,
		DefaultGroups:    adminsGroup,
		Icon:             "fa-address-card",
		CompositeIndexes: [][]string{{"address_book_id", "rpath"}},
		Columns: []api2go.ColumnInfo{
			{
				ColumnName:        "rpath",
				Name:              "rpath",
				ColumnType:        "label",
				IsUnique:          true,
				DataType:          "varchar(500)",
				IsNullable:        false,
				ColumnDescription: "The canonical CardDAV resource path for this contact.",
			},
			{
				ColumnName:        "content",
				Name:              "content",
				ColumnType:        "file.vcf",
				DataType:          "longblob",
				IsNullable:        false,
				ColumnDescription: "The vCard content for this contact.",
			},
		},
	},
	{
		TableName:     "address_book",
		IsHidden:      false,
		DefaultGroups: adminsGroup,
		Icon:          "fa-address-book",
		Columns: []api2go.ColumnInfo{
			{
				ColumnName:        "display_name",
				Name:              "display_name",
				ColumnType:        "label",
				DataType:          "varchar(500)",
				IsNullable:        true,
				ColumnDescription: "The address book display name, independent of its URL name.",
			},
			{
				ColumnName:        "name",
				Name:              "name",
				ColumnType:        "label",
				DataType:          "varchar(500)",
				IsNullable:        false,
				IsIndexed:         true,
				ColumnDescription: "The address-book collection name.",
			},
			{
				ColumnName:        "description",
				Name:              "description",
				ColumnType:        "label",
				DataType:          "text",
				IsNullable:        false,
				ColumnDescription: "A human-readable description of the address book.",
			},
		},
	},
	{
		TableName:     "collection",
		IsHidden:      false,
		DefaultGroups: adminsGroup,
		Icon:          "fa-folder-open",
		Validations: []columns.ColumnTag{
			{ColumnName: "color", Tags: "hexcolor,len=7"},
		},
		Conformations: []columns.ColumnTag{
			{ColumnName: "color", Tags: "upper"},
		},
		Columns: []api2go.ColumnInfo{
			{
				ColumnName:        "color",
				Name:              "color",
				ColumnType:        "color",
				DataType:          "varchar(7)",
				IsNullable:        false,
				DefaultValue:      "'" + defaultCalendarColor + "'",
				ColumnDescription: "Calendar display color as #RRGGBB; defaults to #3B82F6.",
			},
			{
				ColumnName:        "display_name",
				Name:              "display_name",
				ColumnType:        "label",
				DataType:          "varchar(500)",
				IsNullable:        true,
				ColumnDescription: "The display name of the calendar, independent of its URL name.",
			},
			{
				ColumnName:        "name",
				Name:              "name",
				ColumnType:        "label",
				DataType:          "varchar(500)",
				IsNullable:        false,
				IsIndexed:         true,
				ColumnDescription: "The name of the collection, which serves as the primary identifier for users. This field is indexed to enable quick lookups and filtering by collection name.",
			},
			{
				ColumnName:        "description",
				Name:              "description",
				ColumnType:        "label",
				DataType:          "text",
				IsNullable:        false,
				IsIndexed:         true,
				ColumnDescription: "A detailed description of the collection's purpose, contents, and other relevant information. Indexed to support searching collections by their descriptions.",
			},
		},
	},
	{
		TableName:     "credential",
		IsHidden:      false,
		DefaultGroups: adminsGroup,
		Icon:          "fa-key",
		Columns: []api2go.ColumnInfo{
			{
				ColumnName:        "name",
				Name:              "name",
				ColumnType:        "label",
				DataType:          "varchar(500)",
				IsNullable:        false,
				IsIndexed:         true,
				ColumnDescription: "A human-readable identifier for the credential entry, allowing users to recognize the purpose or system associated with these credentials. Indexed for quick search and reference.",
			},
			{
				ColumnName:        "content",
				Name:              "content",
				ColumnType:        "encrypted",
				DataType:          "text",
				IsNullable:        false,
				IsIndexed:         false,
				ColumnDescription: "The sensitive credential information stored in encrypted format. May contain passwords, API keys, tokens, or other authentication data that requires security protection.",
			},
		},
	},
	{
		TableName:     "certificate",
		IsHidden:      false,
		DefaultGroups: adminsGroup,
		Icon:          "fa-certificate",
		Columns: []api2go.ColumnInfo{
			{
				Name:              "hostname",
				ColumnName:        "hostname",
				IsUnique:          true,
				IsIndexed:         true,
				ColumnType:        "label",
				DataType:          "varchar(100)",
				IsNullable:        false,
				ColumnDescription: "The fully qualified domain name (FQDN) for which this certificate is valid. This field is unique and indexed as it serves as the primary identifier for certificate lookup.",
			},
			{
				Name:              "issuer",
				ColumnName:        "issuer",
				ColumnType:        "label",
				DataType:          "varchar(100)",
				IsNullable:        false,
				DefaultValue:      "'self'",
				ColumnDescription: "The authority that issued the certificate, such as a Certificate Authority (CA) name or 'self' for self-signed certificates. Defaults to 'self' when not specified.",
			},
			{
				Name:              "generated_at",
				ColumnName:        "generated_at",
				ColumnType:        "datetime",
				DataType:          "timestamp",
				IsNullable:        true,
				ColumnDescription: "The timestamp when the certificate was generated. This helps track certificate age and can be used to determine when renewal is necessary.",
			},
			{
				Name:              "certificate_pem",
				ColumnName:        "certificate_pem",
				ColumnType:        "content",
				DataType:          "text",
				IsNullable:        true,
				ColumnDescription: "The X.509 certificate in PEM format, containing the public key and certificate information. This is the primary certificate data used by services.",
			},
			{
				Name:              "root_certificate",
				ColumnName:        "root_certificate",
				ColumnType:        "content",
				DataType:          "text",
				IsNullable:        true,
				ColumnDescription: "The root certificate in PEM format, used to establish the chain of trust for this certificate. May be null for self-signed certificates or when not available.",
			},
			{
				Name:              "private_key_pem",
				ColumnName:        "private_key_pem",
				ColumnType:        "encrypted",
				DataType:          "text",
				IsNullable:        true,
				ColumnDescription: "The private key corresponding to the certificate in PEM format, stored with encryption for security. This is used for certificate authentication and signing operations.",
			},
			{
				Name:              "public_key_pem",
				ColumnName:        "public_key_pem",
				ColumnType:        "content",
				DataType:          "text",
				IsNullable:        true,
				ColumnDescription: "The public key extracted from the certificate in PEM format. This is used for encryption and verification operations.",
			},
		},
	},
	{
		TableName:     "feed",
		IsHidden:      false,
		DefaultGroups: adminsGroup,
		Icon:          "fa-rss",
		Columns: []api2go.ColumnInfo{
			{
				Name:              "feed_name",
				ColumnName:        "feed_name",
				IsUnique:          true,
				IsIndexed:         true,
				ColumnType:        "label",
				DataType:          "varchar(100)",
				IsNullable:        false,
				ColumnDescription: "A unique identifier for the feed that serves as the primary reference key. This name is used in URLs and API calls to identify the specific feed resource.",
			},
			{
				Name:              "title",
				ColumnName:        "title",
				ColumnType:        "label",
				DataType:          "varchar(500)",
				IsNullable:        false,
				DefaultValue:      "''",
				ColumnDescription: "The display title of the feed shown to users and subscribers. This is the primary human-readable identifier in feed readers and syndication services.",
			},
			{
				Name:              "description",
				ColumnName:        "description",
				ColumnType:        "label",
				DataType:          "text",
				IsNullable:        false,
				ColumnDescription: "A detailed description of the feed's content and purpose. This text appears in feed readers to help users understand what the feed contains.",
			},
			{
				Name:              "link",
				ColumnName:        "link",
				ColumnType:        "label",
				DataType:          "varchar(1000)",
				IsNullable:        false,
				DefaultValue:      "''",
				ColumnDescription: "The URL to the website or resource associated with this feed. This allows users to visit the original source of the content.",
			},
			{
				Name:              "author_name",
				ColumnName:        "author_name",
				ColumnType:        "label",
				DataType:          "varchar(500)",
				IsNullable:        false,
				DefaultValue:      "''",
				ColumnDescription: "The name of the feed author or publisher, displayed in feed readers to identify the content creator or provider.",
			},
			{
				Name:              "author_email",
				ColumnName:        "author_email",
				ColumnType:        "label",
				DataType:          "varchar(500)",
				IsNullable:        false,
				DefaultValue:      "''",
				ColumnDescription: "The contact email address of the feed author or administrator, used for communication regarding the feed content.",
			},
			{
				Name:              "enable",
				ColumnName:        "enable",
				ColumnType:        "truefalse",
				DataType:          "bool",
				IsNullable:        false,
				DefaultValue:      "false",
				ColumnDescription: "Controls whether the feed is active and publicly accessible. When set to false, the feed is disabled and cannot be accessed by subscribers.",
			},
			{
				Name:              "enable_atom",
				ColumnName:        "enable_atom",
				ColumnType:        "truefalse",
				DataType:          "bool",
				IsNullable:        false,
				DefaultValue:      "true",
				ColumnDescription: "Determines whether the feed is available in Atom format. When enabled, the system generates and serves an Atom version of this feed.",
			},
			{
				Name:              "enable_json",
				ColumnName:        "enable_json",
				ColumnType:        "truefalse",
				DataType:          "bool",
				IsNullable:        false,
				DefaultValue:      "true",
				ColumnDescription: "Controls whether the feed is available in JSON Feed format. When enabled, the system generates and serves a JSON version of this feed.",
			},
			{
				Name:              "enable_rss",
				ColumnName:        "enable_rss",
				ColumnType:        "truefalse",
				DataType:          "bool",
				IsNullable:        false,
				DefaultValue:      "true",
				ColumnDescription: "Specifies whether the feed is available in RSS format. When enabled, the system generates and serves an RSS version of this feed.",
			},
			{
				Name:              "page_size",
				ColumnName:        "page_size",
				ColumnType:        "measurement",
				DataType:          "int(11)",
				IsNullable:        false,
				DefaultValue:      "1000",
				ColumnDescription: "The maximum number of items to include in a single feed response. This controls pagination and feed size to optimize loading times and bandwidth usage.",
			},
		},
	},
	{
		TableName:     "integration",
		IsHidden:      false,
		DefaultGroups: adminsGroup,
		Icon:          "fa-exchange-alt",
		Columns: []api2go.ColumnInfo{
			{
				Name:              "name",
				ColumnName:        "name",
				IsUnique:          true,
				IsIndexed:         true,
				ColumnType:        "label",
				DataType:          "varchar(100)",
				IsNullable:        false,
				ColumnDescription: "A unique identifier for the integration that serves as the primary reference key. Used in logs, API calls, and internal references to identify this specific integration.",
			},
			{
				Name:              "specification_language",
				ColumnName:        "specification_language",
				ColumnType:        "label",
				DataType:          "varchar(20)",
				IsNullable:        false,
				ColumnDescription: "The language or format used to define the integration specification, such as 'OpenAPI', 'GraphQL', 'WSDL', or custom formats. This determines how the specification is interpreted.",
			},
			{
				Name:              "specification_format",
				ColumnName:        "specification_format",
				ColumnType:        "label",
				DataType:          "varchar(10)",
				DefaultValue:      "'json'",
				ColumnDescription: "The file format of the specification document, typically 'json', 'yaml', or 'xml'. Defaults to 'json' when not explicitly specified.",
			},
			{
				Name:              "specification",
				ColumnName:        "specification",
				ColumnType:        "content",
				DataType:          "mediumtext",
				IsNullable:        false,
				ColumnDescription: "The actual integration specification document that defines the API endpoints, operations, parameters, and other technical details of the integration.",
			},
			{
				Name:              "authentication_type",
				ColumnName:        "authentication_type",
				ColumnType:        "label",
				ColumnDescription: "The authentication method used for this integration. Supported values are 'oauth2' and 'custom_credentials'. This determines which per-user credential reference is required at execution time.",
			},
			{
				Name:              "authentication_specification",
				ColumnName:        "authentication_specification",
				ColumnType:        "encrypted",
				DataType:          "text",
				IsNullable:        false,
				ColumnDescription: "Encrypted authentication metadata for the integration. For OAuth2 this stores oauth_connect_id; for custom_credentials this stores how to use credential.content. User secrets are stored in oauth_token or credential rows and selected at execution time.",
			},
			{
				Name:              "enable",
				ColumnName:        "enable",
				ColumnType:        "truefalse",
				DataType:          "bool",
				DefaultValue:      "true",
				IsNullable:        false,
				ColumnDescription: "Controls whether the integration is active and available for use. When set to false, the integration is disabled and will not be executed regardless of triggers.",
			},
		},
	},
	{
		TableName:     "task",
		IsHidden:      false,
		DefaultGroups: adminsGroup,
		Icon:          "fa-tasks",
		Columns: []api2go.ColumnInfo{
			{
				Name:              "name",
				ColumnName:        "name",
				DataType:          "varchar(100)",
				ColumnType:        "label",
				IsIndexed:         true,
				ColumnDescription: "A descriptive name for the task that serves as the primary user-facing identifier. This field is indexed to support efficient searching and sorting of tasks.",
				IsUnique:          true,
			},
			{
				Name:              "action_name",
				ColumnName:        "action_name",
				DataType:          "varchar(100)",
				ColumnType:        "label",
				ColumnDescription: "The name of the action to be executed when this task runs. References an action defined in the system that contains the implementation logic.",
			},
			{
				Name:              "entity_name",
				ColumnName:        "entity_name",
				DataType:          "varchar(100)",
				ColumnType:        "label",
				ColumnDescription: "The name of the data entity or resource type that this task operates on. This determines the context and scope of the task's execution.",
			},
			{
				Name:              "schedule",
				ColumnName:        "schedule",
				DataType:          "varchar(100)",
				ColumnType:        "label",
				ColumnDescription: "The execution schedule for the task, typically defined as a cron expression or time interval pattern. Controls when and how frequently the task runs.",
			},
			{
				Name:              "active",
				ColumnName:        "active",
				DataType:          "bool",
				ColumnType:        "truefalse",
				ColumnDescription: "Indicates whether the task is currently active and should be executed according to its schedule. Inactive tasks are not run regardless of their schedule.",
			},
			{Name: "next_due_at", ColumnName: "next_due_at", ColumnType: "datetime", DataType: "timestamp", IsNullable: true, ExcludeFromApi: true},
			{
				Name:              "attributes",
				ColumnName:        "attributes",
				DataType:          "text",
				ColumnType:        "json",
				ColumnDescription: "A JSON object containing additional parameters, settings, and configuration options specific to this task. These attributes are passed to the action when executed.",
			},
			{
				Name:              "job_type",
				ColumnName:        "job_type",
				DataType:          "varchar(100)",
				ColumnType:        "label",
				ColumnDescription: "Categorizes the task by type of job (e.g., 'backup', 'sync', 'report', 'maintenance'), allowing for filtering and grouping related tasks.",
			},
		},
	},
	{
		TableName:     "template",
		IsHidden:      false,
		DefaultGroups: adminsGroup,
		Icon:          "fa-file-alt",
		Columns: []api2go.ColumnInfo{
			{
				ColumnName:        "name",
				Name:              "name",
				ColumnType:        "label",
				DataType:          "varchar(500)",
				IsNullable:        false,
				IsUnique:          true,
				IsIndexed:         true,
				ColumnDescription: "A unique identifier for the template that serves as the primary reference key. Used in code, URLs, and API calls to identify specific templates.",
			},
			{
				ColumnName:        "content",
				Name:              "content",
				ColumnType:        "content",
				DataType:          "text",
				IsNullable:        false,
				IsIndexed:         false,
				ColumnDescription: "The actual template content, which may include HTML, text with placeholders, or template language syntax that will be processed when the template is rendered.",
			},
			{
				ColumnName:        "action_config",
				Name:              "action_config",
				ColumnType:        "json",
				DataType:          "text",
				IsNullable:        true,
				DefaultValue:      "'{}'",
				IsIndexed:         false,
				ColumnDescription: "JSON configuration for actions that can be performed on or with this template, such as pre-processing, post-processing, or conditional rendering logic.",
			},
			{
				ColumnName:        "cache_config",
				Name:              "cache_config",
				ColumnType:        "json",
				DataType:          "text",
				IsNullable:        true,
				DefaultValue:      "'{}'",
				IsIndexed:         false,
				ColumnDescription: "JSON configuration for caching behavior, including cache duration, invalidation rules, and cache storage options to optimize performance.",
			},
			{
				ColumnName:        "mime_type",
				Name:              "mime_type",
				ColumnType:        "label",
				DataType:          "varchar(500)",
				IsNullable:        false,
				IsIndexed:         false,
				ColumnDescription: "The MIME type of the content this template generates, such as 'text/html', 'application/json', or 'text/plain'. Used for HTTP response headers.",
			},
			{
				ColumnName:        "headers",
				Name:              "headers",
				ColumnType:        "json",
				DataType:          "text",
				IsNullable:        true,
				IsIndexed:         false,
				ColumnDescription: "JSON object containing additional HTTP headers to be included when serving content generated from this template. Used for custom headers beyond content type.",
			},
			{
				ColumnName:        "url_pattern",
				Name:              "url_pattern",
				ColumnType:        "json",
				DataType:          "text",
				IsNullable:        false,
				IsIndexed:         false,
				ColumnDescription: "JSON definition of URL patterns that map to this template, enabling dynamic routing and parameter extraction from request URLs.",
			},
		},
	},
	//{
	//	TableName:     "marketplace",
	//	IsHidden: false,
	//	DefaultGroups: adminsGroup,
	//	Icon:          "fa-shopping-cart",
	//	Columns: []api2go.ColumnInfo{
	//		{
	//			Name:       "name",
	//			ColumnName: "name",
	//			DataType:   "varchar(100)",
	//			ColumnType: "label",
	//			IsIndexed:  true,
	//		},
	//		{
	//			Name:       "endpoint",
	//			ColumnName: "endpoint",
	//			DataType:   "varchar(200)",
	//			ColumnType: "url",
	//		},
	//		{
	//			Name:         "root_path",
	//			ColumnName:   "root_path",
	//			DataType:     "varchar(100)",
	//			ColumnType:   "label",
	//			DefaultValue: "''",
	//		},
	//	},
	//},
	{
		TableName:     "json_schema",
		Icon:          "fa-code",
		DefaultGroups: adminsGroup,
		IsHidden:      false,
		Columns: []api2go.ColumnInfo{
			{
				Name:              "schema_name",
				ColumnName:        "schema_name",
				ColumnType:        "label",
				DataType:          "varchar(100)",
				IsNullable:        false,
				ColumnDescription: "A unique identifier for the JSON schema stored in the system. This name is used to reference and retrieve specific schemas for validation and documentation purposes.",
			},
			{
				Name:              "json_schema",
				ColumnType:        "json",
				DataType:          "text",
				ColumnName:        "json_schema",
				ColumnDescription: "The actual JSON Schema document stored as a JSON text field. Contains schema definitions including data types, validation rules, property constraints, and other schema specifications.",
			},
		},
	},
	{
		TableName:     "timeline",
		Icon:          "fa-history",
		DefaultGroups: adminsGroup,
		IsHidden:      false,
		Columns: []api2go.ColumnInfo{
			{
				Name:              "event_type",
				ColumnName:        "event_type",
				ColumnType:        "label",
				DataType:          "varchar(50)",
				IsNullable:        false,
				ColumnDescription: "Categorizes the timeline event by type (e.g., 'create', 'update', 'delete', 'login'), allowing for filtering and grouping related events in chronological sequences.",
			},
			{
				Name:              "title",
				ColumnName:        "title",
				ColumnType:        "label",
				IsIndexed:         true,
				DataType:          "varchar(50)",
				IsNullable:        false,
				ColumnDescription: "A concise summary of the event displayed to users when viewing the timeline. This field is indexed to enable efficient timeline searches and filtering by event title.",
			},
			{
				Name:              "payload",
				ColumnName:        "payload",
				ColumnType:        "content",
				DataType:          "text",
				IsNullable:        true,
				ColumnDescription: "Additional data or context related to the event, stored as text content. May contain JSON, XML, or plaintext details that provide comprehensive information about what occurred.",
			},
		},
	},
	{
		TableName:     "world",
		IsHidden:      false,
		DefaultGroups: adminsGroup,
		DefaultOrder:  "+table_name",
		Icon:          "fa-globe",
		Columns: []api2go.ColumnInfo{
			{
				Name:              "table_name",
				ColumnName:        "table_name",
				IsNullable:        false,
				IsUnique:          true,
				IsIndexed:         true,
				DataType:          "varchar(200)",
				ColumnType:        "name",
				ColumnDescription: "The name of the database table this world entity represents. This is a unique, indexed identifier used throughout the system to reference specific data models.",
			},
			{
				Name:              "world_schema_json",
				ColumnName:        "world_schema_json",
				DataType:          "text",
				IsNullable:        false,
				ColumnType:        "json",
				ColumnDescription: "A JSON representation of the complete schema for this world entity, including all columns, relationships, validations, and other metadata needed to define the data model.",
			},
			{
				Name:              "is_top_level",
				ColumnName:        "is_top_level",
				DataType:          "bool",
				IsNullable:        false,
				DefaultValue:      "true",
				ColumnType:        "truefalse",
				ColumnDescription: "Indicates whether this entity appears at the top level of the data hierarchy in the system. Top-level entities are directly accessible via API endpoints and user interfaces.",
			},
			{
				Name:              "is_hidden",
				ColumnName:        "is_hidden",
				DataType:          "bool",
				IsNullable:        false,
				DefaultValue:      "false",
				ColumnType:        "truefalse",
				ColumnDescription: "Controls the visibility of this entity in user interfaces and API documentation. When set to true, the entity exists but is not displayed in standard listings.",
			},
			{
				Name:              "is_join_table",
				ColumnName:        "is_join_table",
				DataType:          "bool",
				IsNullable:        false,
				DefaultValue:      "false",
				ColumnType:        "truefalse",
				ColumnDescription: "Specifies whether this table serves as a many-to-many join table between other entities. Join tables typically contain primarily foreign key references to related entities.",
			},
			{
				Name:              "is_state_tracking_enabled",
				ColumnName:        "is_state_tracking_enabled",
				DataType:          "bool",
				IsNullable:        false,
				DefaultValue:      "false",
				ColumnType:        "truefalse",
				ColumnDescription: "Determines whether state transitions for records in this table are tracked and logged. When enabled, the system maintains a history of status changes over time.",
			},
			{
				Name:              "default_order",
				ColumnName:        "default_order",
				DataType:          "varchar(100)",
				IsNullable:        true,
				DefaultValue:      "'+id'",
				ColumnType:        "value",
				ColumnDescription: "A string defining the default sorting order for records in this table. Uses a format like '+column' for ascending or '-column' for descending sort, defaulting to '+id'.",
			},
			{
				Name:              "icon",
				ColumnName:        "icon",
				DataType:          "varchar(20)",
				IsNullable:        true,
				DefaultValue:      "'fa-star'",
				ColumnType:        "label",
				ColumnDescription: "The Font Awesome icon identifier used to represent this entity in the user interface. Provides visual identification of entity types in lists and navigation elements.",
			},
		},
	},
	{
		TableName:     "stream",
		Icon:          "fa-stream",
		DefaultGroups: adminsGroup,
		IsHidden:      false,
		Columns: []api2go.ColumnInfo{
			{
				Name:       "stream_name",
				ColumnName: "stream_name",
				DataType:   "varchar(100)",
				IsNullable: false,
				ColumnType: "label",
				IsIndexed:  true,
			},
			{
				Name:         "enable",
				ColumnName:   "enable",
				DataType:     "bool",
				IsNullable:   false,
				ColumnType:   "truefalse",
				DefaultValue: "true",
			},
			{
				Name:       "stream_contract",
				ColumnName: "stream_contract",
				DataType:   "text",
				IsNullable: false,
				ColumnType: "json",
			},
		},
	},
	{
		TableName:     "user_otp_account",
		Icon:          "fa-sms",
		IsHidden:      false,
		DefaultGroups: table_info.DefaultGroups(),
		Columns: []api2go.ColumnInfo{
			{
				ColumnName:        "mobile_number",
				IsIndexed:         true,
				IsNullable:        true,
				DataType:          "varchar(20)",
				ColumnType:        "label",
				ColumnDescription: "The user's mobile phone number used for receiving OTP (One-Time Password) messages. This field is indexed to enable quick lookups for verification and authentication processes.",
			},
			{
				ColumnName:        "otp_secret",
				IsIndexed:         true,
				ExcludeFromApi:    true,
				DataType:          "varchar(100)",
				ColumnType:        "encrypted",
				ColumnDescription: "The encrypted secret key used to generate OTP (One-Time Password) codes for this account. This sensitive field is indexed for authentication lookups but excluded from API responses.",
			},
			{
				ColumnName:        "verified",
				DataType:          "bool",
				DefaultValue:      "false",
				ColumnType:        "truefalse",
				Name:              "verified",
				ColumnDescription: "Indicates whether the user's OTP account has been successfully verified through a validation process. Defaults to false until verification is completed.",
			},
		},
	},
	{
		TableName: USER_ACCOUNT_TABLE_NAME,
		Icon:      "fa-user",
		DefaultGroups: table_info.DefaultGroupList{
			{Name: "users", Permission: &userAccountMembershipPermission},
		},
		Columns: []api2go.ColumnInfo{
			{
				Name:              "name",
				ColumnName:        "name",
				IsIndexed:         true,
				DataType:          "varchar(80)",
				ColumnType:        "label",
				ColumnDescription: "The display name of the user, used for identification in the UI and communications. This field is indexed to support quick user lookups and searching by name.",
			},
			{
				Name:              "email",
				ColumnName:        "email",
				DataType:          "varchar(80)",
				IsIndexed:         true,
				IsUnique:          true,
				ColumnType:        "email",
				ColumnDescription: "The primary email address of the user, serving as a unique identifier for authentication and communication. This field is indexed and must be unique across all users.",
			},
			{
				Name:              "password",
				ColumnName:        "password",
				DataType:          "varchar(100)",
				ColumnType:        "password",
				IsNullable:        true,
				ColumnDescription: "The user's password stored in a secure hashed format. This field is nullable to support alternative authentication methods like OAuth or OTP.",
			},
			{
				Name:              "confirmed",
				ColumnName:        "confirmed",
				DataType:          "bool",
				ColumnType:        "truefalse",
				IsNullable:        false,
				DefaultValue:      "false",
				ColumnDescription: "Indicates whether the user has confirmed their account, typically through email verification. Defaults to false until the confirmation process is completed.",
			},
			{
				Name:              "auth_version",
				ColumnName:        "auth_version",
				DataType:          "INTEGER",
				ColumnType:        "measurement",
				IsNullable:        false,
				DefaultValue:      "1",
				ExcludeFromApi:    true,
				ColumnDescription: "Server-owned authentication lifecycle counter. Incremented when credentials change so older JWT sessions can be rejected.",
			},
		},
		Validations: []columns.ColumnTag{
			{
				ColumnName: "email",
				Tags:       "email",
			},
			{
				ColumnName: "password",
				Tags:       "required",
			},
			{
				ColumnName: "name",
				Tags:       "required",
			},
		},
		Conformations: []columns.ColumnTag{
			{
				ColumnName: "email",
				Tags:       "email",
			},
		},
	},
	{
		TableName: "usergroup",
		Icon:      "fa-users",
		IsHidden:  true,
		Columns: []api2go.ColumnInfo{
			{
				Name:              "name",
				ColumnName:        "name",
				IsIndexed:         true,
				IsUnique:          true,
				ColumnDescription: "A unique identifier for the user group that serves as the primary reference key. This indexed field ensures groups have distinct names for clear identification in permission assignments and user management.", DataType: "varchar(80)",
				ColumnType: "label",
			},
		},
	},
	{
		TableName:     "action",
		DefaultGroups: adminsGroup,
		IsHidden:      false,
		Icon:          "fa-bolt",
		CompositeKeys: [][]string{
			{"action_name", "world_id"},
		},
		Columns: []api2go.ColumnInfo{
			{
				Name:              "action_name",
				IsIndexed:         true,
				ColumnName:        "action_name",
				DataType:          "varchar(100)",
				ColumnType:        "label",
				ColumnDescription: "The internal identifier for the action that forms part of the composite primary key along with world_id. This indexed field enables quick lookups of actions by name.",
			},
			{
				Name:              "label",
				ColumnName:        "label",
				IsIndexed:         true,
				DataType:          "varchar(100)",
				ColumnType:        "label",
				ColumnDescription: "A human-readable display name for the action shown in user interfaces. This field is indexed to facilitate filtering and searching actions by their display names.",
			},
			{
				Name:              "instance_optional",
				ColumnName:        "instance_optional",
				IsIndexed:         false,
				DataType:          "bool",
				ColumnType:        "truefalse",
				DefaultValue:      "true",
				ColumnDescription: "Determines whether this action requires a specific instance to operate on. When true, the action can be executed at the entity level without selecting a particular record.",
			},
			{
				Name:              "action_schema",
				ColumnName:        "action_schema",
				DataType:          "text",
				ExcludeFromApi:    true,
				ColumnType:        "json",
				ColumnDescription: "The JSON schema defining the structure, input fields, validations, and outcome configurations for this action. Excluded from API responses due to its internal technical nature.",
			},
		},
	},
	{
		TableName:     "smd",
		IsHidden:      false,
		Icon:          "fa-project-diagram",
		DefaultGroups: adminsGroup,
		Columns: []api2go.ColumnInfo{
			{
				Name:       "name",
				ColumnName: "name",
				IsIndexed:  true,
				DataType:   "varchar(100)",
				ColumnType: "label",
				IsNullable: false,
			},
			{
				Name:       "label",
				ColumnName: "label",
				DataType:   "varchar(100)",
				ColumnType: "label",
				IsNullable: false,
			},
			{
				Name:       "initial_state",
				ColumnName: "initial_state",
				DataType:   "varchar(100)",
				ColumnType: "label",
				IsNullable: false,
			},
			{
				Name:       "events",
				ColumnName: "events",
				DataType:   "text",
				ColumnType: "json",
				IsNullable: false,
			},
		},
	},
	{
		TableName:     "oauth_connect",
		Icon:          "fa-plug",
		IsHidden:      false,
		DefaultGroups: adminsGroup,
		Columns: []api2go.ColumnInfo{
			{
				Name:              "name",
				ColumnName:        "name",
				IsUnique:          true,
				IsIndexed:         true,
				DataType:          "varchar(80)",
				ColumnType:        "label",
				ColumnDescription: "A unique identifier for the OAuth connection that serves as the primary reference key. This indexed field allows for quick lookup of specific OAuth provider configurations.",
			},
			{
				Name:              "client_id",
				ColumnName:        "client_id",
				DataType:          "varchar(150)",
				ColumnType:        "label",
				ColumnDescription: "The OAuth client identifier issued by the authentication provider when registering the application. This is used to identify the application to the OAuth service.",
			},
			{
				Name:              "client_secret",
				ColumnName:        "client_secret",
				DataType:          "varchar(500)",
				ColumnType:        "encrypted",
				ColumnDescription: "The confidential OAuth client secret issued by the authentication provider, stored with encryption for security. Used with the client_id to authenticate the application.",
			},
			{
				Name:              "scope",
				ColumnName:        "scope",
				DataType:          "varchar(1000)",
				ColumnType:        "content",
				DefaultValue:      "'https://www.googleapis.com/auth/spreadsheets'",
				ColumnDescription: "The OAuth permission scopes requested for this connection, defining what resources and operations the application can access. Defaults to Google Sheets access scope.",
			},
			{
				Name:              "response_type",
				ColumnName:        "response_type",
				DataType:          "varchar(80)",
				ColumnType:        "label",
				DefaultValue:      "'code'",
				ColumnDescription: "The OAuth response type expected from the authorization server, typically 'code' for authorization code flow or 'token' for implicit flow. Defaults to 'code'.",
			},
			{
				Name:              "redirect_uri",
				ColumnName:        "redirect_uri",
				DataType:          "varchar(80)",
				ColumnType:        "url",
				DefaultValue:      "'/oauth/response'",
				ColumnDescription: "The URL to which the OAuth provider will redirect users after authentication, sending authorization codes or tokens. Defaults to '/oauth/response'.",
			},
			{
				Name:              "auth_url",
				ColumnName:        "auth_url",
				DataType:          "varchar(200)",
				DefaultValue:      "'https://accounts.google.com/o/oauth2/auth'",
				ColumnType:        "url",
				ColumnDescription: "The OAuth provider's authorization endpoint URL where users are redirected to authenticate. Defaults to Google's OAuth authorization endpoint.",
			},
			{
				Name:              "token_url",
				ColumnName:        "token_url",
				DataType:          "varchar(200)",
				DefaultValue:      "'https://accounts.google.com/o/oauth2/token'",
				ColumnType:        "url",
				ColumnDescription: "The OAuth provider's token endpoint URL used to exchange authorization codes for access tokens. Defaults to Google's OAuth token endpoint.",
			},
			{
				Name:              "profile_url",
				ColumnName:        "profile_url",
				DataType:          "varchar(200)",
				DefaultValue:      "'https://www.googleapis.com/oauth2/v1/userinfo?alt=json'",
				ColumnType:        "url",
				ColumnDescription: "The URL to fetch user profile information after authentication, used for user creation or profile updates. Defaults to Google's user info endpoint.",
			},
			{
				Name:              "profile_email_path",
				ColumnName:        "profile_email_path",
				DataType:          "varchar(200)",
				DefaultValue:      "'email'",
				ColumnType:        "label",
				ColumnDescription: "The JSON path to extract the user's email from the profile response. Specifies where to find the email address in the provider's user profile data structure.",
			},
			{
				Name:              "allow_login",
				ColumnName:        "allow_login",
				DataType:          "bool",
				DefaultValue:      "false",
				ColumnType:        "truefalse",
				ColumnDescription: "Controls whether this OAuth connection can be used for user authentication and login. When enabled, users can sign in using this OAuth provider.",
			},
			{
				Name:              "access_type_offline",
				ColumnName:        "access_type_offline",
				DataType:          "bool",
				DefaultValue:      "false",
				ColumnType:        "truefalse",
				ColumnDescription: "Determines whether to request refresh tokens for offline access to resources. When enabled, the application can access resources even when the user is not present.",
			},
			{
				Name:              "pkce_enabled",
				ColumnName:        "pkce_enabled",
				DataType:          "bool",
				DefaultValue:      "false",
				ColumnType:        "truefalse",
				ColumnDescription: "Enables Proof Key for Code Exchange (PKCE) for OAuth providers that require a per-request code challenge and verifier.",
			},
			{
				Name:              "pkce_challenge_method",
				ColumnName:        "pkce_challenge_method",
				DataType:          "varchar(20)",
				DefaultValue:      "'S256'",
				ColumnType:        "label",
				ColumnDescription: "The PKCE challenge method to use when pkce_enabled is true. S256 is the supported and recommended method.",
			},
		},
	},
	{
		TableName:     "oauth_state",
		IsHidden:      true,
		Icon:          "fa-ticket-alt",
		DefaultGroups: adminsGroup,
		Columns: []api2go.ColumnInfo{
			{Name: "state_hash", ColumnName: "state_hash", ColumnType: "label", DataType: "varchar(128)", IsUnique: true, IsIndexed: true, IsNullable: false},
			{Name: "code_verifier", ColumnName: "code_verifier", ColumnType: "encrypted", DataType: "varchar(500)", IsNullable: true},
			{Name: "expires_at", ColumnName: "expires_at", ColumnType: "measurement", DataType: "bigint", IsIndexed: true, IsNullable: false},
			{Name: "used_at", ColumnName: "used_at", ColumnType: "measurement", DataType: "bigint", IsNullable: true},
		},
	},
	{
		TableName:     "data_exchange",
		IsHidden:      false,
		Icon:          "fa-sync",
		DefaultGroups: adminsGroup,
		Columns: []api2go.ColumnInfo{
			{
				Name:              "name",
				ColumnName:        "name",
				ColumnType:        "label",
				IsUnique:          true,
				DataType:          "varchar(200)",
				IsIndexed:         true,
				ColumnDescription: "A unique identifier for the data exchange configuration that serves as the primary reference key. This indexed field enables quick lookups of specific data exchange processes.",
			},
			{
				Name:              "source_attributes",
				ColumnName:        "source_attributes",
				ColumnType:        "json",
				DataType:          "text",
				ColumnDescription: "Reserved JSON configuration for the exchange source.",
			},
			{
				Name:              "source_type",
				ColumnName:        "source_type",
				ColumnType:        "label",
				DataType:          "varchar(100)",
				ColumnDescription: "The exchange source type. Use 'self' to attach the exchange to a Daptin resource lifecycle.",
			},
			{
				Name:              "target_attributes",
				ColumnName:        "target_attributes",
				ColumnType:        "json",
				DataType:          "text",
				ColumnDescription: "JSON configuration for the selected action, rest, or gsheet-append target.",
			},
			{
				Name:              "attributes",
				ColumnName:        "attributes",
				ColumnType:        "json",
				DataType:          "text",
				ColumnDescription: "JSON lifecycle configuration containing the source resource name, before or after hook, mutation methods, and optional result mapping.",
			},
			{
				Name:              "target_type",
				ColumnName:        "target_type",
				ColumnType:        "label",
				DataType:          "varchar(100)",
				ColumnDescription: "The supported destination type: action, rest, or gsheet-append.",
			},
			{
				Name:              "options",
				ColumnName:        "options",
				ColumnType:        "json",
				DataType:          "text",
				ColumnDescription: "Reserved JSON configuration for the exchange target.",
			},
		},
	},
	{
		TableName:         EXCHANGE_RUN_TABLE_NAME,
		IsHidden:          true,
		Icon:              "fa-sync-alt",
		DefaultGroups:     adminQueueGroup,
		DefaultPermission: auth.None,
		Columns: []api2go.ColumnInfo{
			{Name: "source_type", ColumnName: "source_type", ColumnType: "label", DataType: "varchar(200)", IsNullable: false, IsIndexed: true},
			{Name: "source_reference_id", ColumnName: "source_reference_id", ColumnType: "alias", DataType: "blob", IsNullable: false, IsIndexed: true},
			{Name: "source_method", ColumnName: "source_method", ColumnType: "label", DataType: "varchar(20)", IsNullable: false},
			{Name: "source_version", ColumnName: "source_version", ColumnType: "measurement", DataType: "int(11)", IsNullable: false, DefaultValue: "0"},
			{Name: "source_snapshot", ColumnName: "source_snapshot", ColumnType: "json", DataType: "longtext", IsNullable: true, ExcludeFromApi: true},
			{Name: "state", ColumnName: "state", ColumnType: "label", DataType: "varchar(20)", IsNullable: false, IsIndexed: true, DefaultValue: "'pending'"},
			{Name: "attempt_count", ColumnName: "attempt_count", ColumnType: "measurement", DataType: "int(11)", IsNullable: false, DefaultValue: "0"},
			{Name: "max_attempts", ColumnName: "max_attempts", ColumnType: "measurement", DataType: "int(11)", IsNullable: false, DefaultValue: "5"},
			{Name: "next_attempt_at", ColumnName: "next_attempt_at", ColumnType: "datetime", DataType: "timestamp", IsNullable: true, IsIndexed: true},
			{Name: "lease_token", ColumnName: "lease_token", ColumnType: "label", DataType: "varchar(64)", IsNullable: true, IsIndexed: true},
			{Name: "lease_expires_at", ColumnName: "lease_expires_at", ColumnType: "datetime", DataType: "timestamp", IsNullable: true, IsIndexed: true},
			{Name: "last_error_code", ColumnName: "last_error_code", ColumnType: "label", DataType: "varchar(100)", IsNullable: true},
			{Name: "last_error_summary", ColumnName: "last_error_summary", ColumnType: "content", DataType: "varchar(255)", IsNullable: true},
			{Name: "completed_at", ColumnName: "completed_at", ColumnType: "datetime", DataType: "timestamp", IsNullable: true},
		},
	},
	{
		TableName:     "oauth_token",
		IsHidden:      false,
		Icon:          "fa-shield-alt",
		DefaultGroups: adminsGroup,
		Columns: []api2go.ColumnInfo{
			{
				Name:              "access_token",
				ColumnName:        "access_token",
				ColumnType:        "encrypted",
				DataType:          "varchar(1000)",
				ColumnDescription: "The encrypted OAuth access token used to authenticate API requests to the provider. This token is stored securely and used for authorized access to protected resources.",
			},
			{
				Name:              "expires_in",
				ColumnName:        "expires_in",
				ColumnType:        "measurement",
				DataType:          "int(11)",
				ColumnDescription: "The lifetime of the access token in seconds, indicating when the token will expire and require renewal. Used to determine when refresh operations should be triggered.",
			},
			{
				Name:              "refresh_token",
				ColumnName:        "refresh_token",
				ColumnType:        "encrypted",
				DataType:          "varchar(1000)",
				ColumnDescription: "The encrypted OAuth refresh token used to obtain new access tokens when they expire. This long-lived token enables continuous access without user re-authentication.",
			},
			{
				Name:              "token_type",
				ColumnName:        "token_type",
				ColumnType:        "label",
				DataType:          "varchar(20)",
				ColumnDescription: "The type of access token issued by the OAuth provider, typically 'Bearer'. This determines how the token should be included in subsequent API authorization headers.",
			},
		},
	},
	{
		TableName:     "oauth_app",
		IsHidden:      true,
		Icon:          "fa-id-card",
		DefaultGroups: adminsGroup,
		Columns: []api2go.ColumnInfo{
			{Name: "name", ColumnName: "name", ColumnType: "label", DataType: "varchar(150)", IsUnique: true, IsIndexed: true},
			{Name: "client_id", ColumnName: "client_id", ColumnType: "label", DataType: "varchar(200)", IsUnique: true, IsIndexed: true},
			{Name: "client_secret", ColumnName: "client_secret", ColumnType: "password", DataType: "varchar(500)", IsNullable: true},
			{Name: "redirect_uris", ColumnName: "redirect_uris", ColumnType: "content", DataType: "text"},
			{Name: "scopes", ColumnName: "scopes", ColumnType: "content", DataType: "text", DefaultValue: "'openid profile email'"},
			{Name: "grants", ColumnName: "grants", ColumnType: "label", DataType: "varchar(300)", DefaultValue: "'authorization_code,refresh_token'"},
			{Name: "is_confidential", ColumnName: "is_confidential", ColumnType: "truefalse", DataType: "bool", DefaultValue: "true"},
			{Name: "is_enabled", ColumnName: "is_enabled", ColumnType: "truefalse", DataType: "bool", DefaultValue: "true"},
		},
	},
	{
		TableName:     "oauth_code",
		IsHidden:      true,
		Icon:          "fa-ticket-alt",
		DefaultGroups: adminsGroup,
		Columns: []api2go.ColumnInfo{
			{Name: "code_hash", ColumnName: "code_hash", ColumnType: "label", DataType: "varchar(128)", IsUnique: true, IsIndexed: true, IsNullable: false},
			{Name: "redirect_uri", ColumnName: "redirect_uri", ColumnType: "url", DataType: "text"},
			{Name: "scope", ColumnName: "scope", ColumnType: "content", DataType: "text"},
			{Name: "expires_at", ColumnName: "expires_at", ColumnType: "measurement", DataType: "bigint"},
			{Name: "used_at", ColumnName: "used_at", ColumnType: "measurement", DataType: "bigint", IsNullable: true},
			{Name: "code_challenge", ColumnName: "code_challenge", ColumnType: "label", DataType: "varchar(200)", IsNullable: true},
			{Name: "code_challenge_method", ColumnName: "code_challenge_method", ColumnType: "label", DataType: "varchar(20)", IsNullable: true},
			{Name: "nonce", ColumnName: "nonce", ColumnType: "label", DataType: "varchar(200)", IsNullable: true},
		},
	},
	{
		TableName:     "oauth_access",
		IsHidden:      true,
		Icon:          "fa-key",
		DefaultGroups: adminsGroup,
		Columns: []api2go.ColumnInfo{
			{Name: "token_hash", ColumnName: "token_hash", ColumnType: "label", DataType: "varchar(128)", IsUnique: true, IsIndexed: true},
			{Name: "token_type", ColumnName: "token_type", ColumnType: "label", DataType: "varchar(40)", DefaultValue: "'Bearer'"},
			{Name: "scope", ColumnName: "scope", ColumnType: "content", DataType: "text"},
			{Name: "expires_at", ColumnName: "expires_at", ColumnType: "measurement", DataType: "bigint"},
			{Name: "revoked_at", ColumnName: "revoked_at", ColumnType: "measurement", DataType: "bigint", IsNullable: true},
		},
	},
	{
		TableName:     "oauth_refresh",
		IsHidden:      true,
		Icon:          "fa-redo",
		DefaultGroups: adminsGroup,
		Columns: []api2go.ColumnInfo{
			{Name: "token_hash", ColumnName: "token_hash", ColumnType: "label", DataType: "varchar(128)", IsUnique: true, IsIndexed: true},
			{Name: "scope", ColumnName: "scope", ColumnType: "content", DataType: "text"},
			{Name: "expires_at", ColumnName: "expires_at", ColumnType: "measurement", DataType: "bigint"},
			{Name: "revoked_at", ColumnName: "revoked_at", ColumnType: "measurement", DataType: "bigint", IsNullable: true},
		},
	},
	{
		TableName:     "oauth_grant",
		IsHidden:      false,
		Icon:          "fa-user-check",
		DefaultGroups: adminsGroup,
		Columns: []api2go.ColumnInfo{
			{Name: "scope", ColumnName: "scope", ColumnType: "content", DataType: "text"},
			{Name: "granted_at", ColumnName: "granted_at", ColumnType: "measurement", DataType: "bigint"},
			{Name: "revoked_at", ColumnName: "revoked_at", ColumnType: "measurement", DataType: "bigint", IsNullable: true},
		},
	},
	{
		TableName:     "oauth_key",
		IsHidden:      false,
		Icon:          "fa-fingerprint",
		DefaultGroups: adminsGroup,
		Columns: []api2go.ColumnInfo{
			{Name: "key_id", ColumnName: "key_id", ColumnType: "label", DataType: "varchar(120)", IsUnique: true, IsIndexed: true},
			{Name: "algorithm", ColumnName: "algorithm", ColumnType: "label", DataType: "varchar(40)", DefaultValue: "'RS256'"},
			{Name: "public_key", ColumnName: "public_key", ColumnType: "content", DataType: "text", IsNullable: true},
			{Name: "private_key", ColumnName: "private_key", ColumnType: "encrypted", DataType: "text", IsNullable: true},
			{Name: "is_active", ColumnName: "is_active", ColumnType: "truefalse", DataType: "bool", DefaultValue: "true"},
		},
	},
	{
		TableName:     "cloud_store",
		Icon:          "fa-cloud",
		DefaultGroups: adminsGroup,
		IsHidden:      false,
		Columns: []api2go.ColumnInfo{
			{
				Name:              "Name",
				ColumnName:        "name",
				ColumnType:        "label",
				DataType:          "varchar(100)",
				IsUnique:          true,
				ColumnDescription: "A unique identifier for the cloud storage connection that serves as the primary reference key. Used in file operations, site configurations, and throughout the system.",
			},
			{
				Name:              "store_type",
				ColumnName:        "store_type",
				ColumnType:        "label",
				DataType:          "varchar(100)",
				ColumnDescription: "Categorizes the storage service by type (e.g., 'local', 'cloud'), defining the general classification of storage architecture used by this connection.",
			},
			{
				Name:              "store_provider",
				ColumnName:        "store_provider",
				ColumnType:        "label",
				DataType:          "varchar(100)",
				ColumnDescription: "Identifies the specific cloud provider or service (e.g., 'aws', 'gcs', 'Azure Blob Storage', 'local') used for this storage connection.",
			},
			{
				Name:              "root_path",
				ColumnName:        "root_path",
				ColumnType:        "label",
				DataType:          "varchar(1000)",
				ColumnDescription: "The base directory path within the storage service where operations will be performed. Acts as the starting point for all relative paths used with this connection.",
			},
			{
				Name:              "credential_name",
				ColumnName:        "credential_name",
				ColumnType:        "label",
				IsNullable:        true,
				DataType:          "varchar(1000)",
				ColumnDescription: "References the name of a credential record containing authentication details for this storage service. Can be null for services that don't require authentication.",
			},
			{
				Name:              "store_parameters",
				ColumnName:        "store_parameters",
				ColumnType:        "json",
				DataType:          "text",
				ColumnDescription: "JSON configuration containing additional connection parameters specific to the storage provider, such as region, endpoint URLs, timeout settings, and retry policies.",
			},
		},
	},
	{
		TableName:     "llm_provider",
		Icon:          "fa-brain",
		DefaultGroups: adminsGroup,
		IsHidden:      false,
		Columns: []api2go.ColumnInfo{
			{Name: "name", ColumnName: "name", ColumnType: "label", DataType: "varchar(100)", IsUnique: true, IsIndexed: true,
				ColumnDescription: "Unique provider-account name."},
			{Name: "provider_type", ColumnName: "provider_type", ColumnType: "label", DataType: "varchar(100)", IsNullable: false, IsIndexed: true,
				ColumnDescription: "Registered llmgateway adapter type."},
			{Name: "base_url", ColumnName: "base_url", ColumnType: "url", DataType: "varchar(500)", IsNullable: true,
				ColumnDescription: "Provider API base URL; adapter defaults apply when empty."},
			{
				Name:              "provider_parameters",
				ColumnName:        "provider_parameters",
				ColumnType:        "json",
				DataType:          "text",
				ColumnDescription: "Adapter-specific JSON configuration. The OpenAI-compatible adapter accepts organization, project, and image_generation_path.",
			},
			{Name: "allow_insecure", ColumnName: "allow_insecure", ColumnType: "truefalse", DataType: "bool", DefaultValue: "false", IsNullable: false,
				ColumnDescription: "Explicitly allow HTTP instead of HTTPS for this provider."},
			{Name: "allow_private_network", ColumnName: "allow_private_network", ColumnType: "truefalse", DataType: "bool", DefaultValue: "false", IsNullable: false,
				ColumnDescription: "Explicitly allow loopback, link-local, or private-network provider addresses."},
			{Name: "enable", ColumnName: "enable", ColumnType: "truefalse", DataType: "bool", DefaultValue: "true", IsNullable: false, IsIndexed: true,
				ColumnDescription: "Controls whether this provider account is active."},
		},
	},
	{
		TableName:     "llm_model",
		Icon:          "fa-cube",
		DefaultGroups: adminsGroup,
		IsHidden:      false,
		Metering: &table_info.MeteringConfig{OnActions: map[string]table_info.MeteringConfig{
			"invoke": {Enabled: true, CostExpr: "1", MeterType: "requests", Capture: &table_info.PayloadCaptureConfig{Enabled: true, MaxBytes: 16 << 20}},
		}},
		Columns: []api2go.ColumnInfo{
			{Name: "name", ColumnName: "name", ColumnType: "label", DataType: "varchar(200)", IsUnique: true, IsIndexed: true,
				ColumnDescription: "Public model name exposed to accounts with execute permission on this model row."},
			{Name: "operations", ColumnName: "operations", ColumnType: "json", DataType: "text", IsNullable: false,
				ColumnDescription: "Supported canonical operations."},
			{Name: "capabilities", ColumnName: "capabilities", ColumnType: "json", DataType: "text", DefaultValue: "'{}'",
				ColumnDescription: "Explicit tools, media, structured-output, and sampling capabilities."},
			{Name: "routing_strategy", ColumnName: "routing_strategy", ColumnType: "label", DataType: "varchar(40)", DefaultValue: "'priority_weighted'"},
			{Name: "fallback_models", ColumnName: "fallback_models", ColumnType: "json", DataType: "text", DefaultValue: "'[]'",
				ColumnDescription: "Ordered public-model fallback names."},
			{Name: "default_parameters", ColumnName: "default_parameters", ColumnType: "json", DataType: "text", DefaultValue: "'{}'",
				ColumnDescription: "Operation-scoped default request parameters."},
			{Name: "invocation_policy", ColumnName: "invocation_policy", ColumnType: "json", DataType: "text", DefaultValue: "'{}'",
				ColumnDescription: "Model-owned retry, request/stream deadlines, and response-cache settings. Durations are milliseconds; zero fields retain bundled defaults."},
			{Name: "guardrails", ColumnName: "guardrails", ColumnType: "json", DataType: "text", DefaultValue: "'[]'",
				ColumnDescription: "Model-owned guardrail definitions enforced by the shared gateway."},
			{Name: "unsupported_parameter_policy", ColumnName: "unsupported_parameter_policy", ColumnType: "label", DataType: "varchar(20)", DefaultValue: "'reject'"},
			{Name: "enable", ColumnName: "enable", ColumnType: "truefalse", DataType: "bool", DefaultValue: "true", IsNullable: false, IsIndexed: true},
		},
	},
	{
		TableName:     "llm_deployment",
		Icon:          "fa-server",
		DefaultGroups: adminsGroup,
		IsHidden:      false,
		Columns: []api2go.ColumnInfo{
			{Name: "name", ColumnName: "name", ColumnType: "label", DataType: "varchar(200)", IsUnique: true, IsIndexed: true},
			{Name: "upstream_model", ColumnName: "upstream_model", ColumnType: "label", DataType: "varchar(300)", IsNullable: false},
			{Name: "operations", ColumnName: "operations", ColumnType: "json", DataType: "text", IsNullable: false},
			{Name: "priority", ColumnName: "priority", ColumnType: "measurement", DataType: "int(11)", DefaultValue: "0", IsIndexed: true},
			{Name: "weight", ColumnName: "weight", ColumnType: "measurement", DataType: "int(11)", DefaultValue: "1"},
			{Name: "request_timeout_ms", ColumnName: "request_timeout_ms", ColumnType: "measurement", DataType: "int(11)", DefaultValue: "90000"},
			{Name: "connect_timeout_ms", ColumnName: "connect_timeout_ms", ColumnType: "measurement", DataType: "int(11)", DefaultValue: "10000"},
			{Name: "max_concurrency", ColumnName: "max_concurrency", ColumnType: "measurement", DataType: "bigint", DefaultValue: "-1"},
			{Name: "rpm", ColumnName: "rpm", ColumnType: "measurement", DataType: "bigint", DefaultValue: "-1"},
			{Name: "tpm", ColumnName: "tpm", ColumnType: "measurement", DataType: "bigint", DefaultValue: "-1"},
			{Name: "pricing", ColumnName: "pricing", ColumnType: "json", DataType: "text", DefaultValue: "'{}'",
				ColumnDescription: "Fixed-point micros-per-million rates keyed by canonical or supplemental usage measure name."},
			{Name: "parameters", ColumnName: "parameters", ColumnType: "json", DataType: "text", DefaultValue: "'{}'",
				ColumnDescription: "Operation-scoped upstream extension fields and optional decision_token_limits provider-contract bounds; canonical request fields cannot be overridden."},
			{Name: "circuit", ColumnName: "circuit", ColumnType: "json", DataType: "text", DefaultValue: "'{}'",
				ColumnDescription: "Deployment-owned circuit failure threshold, window, and cooldown. Durations are milliseconds; zero fields retain bundled defaults."},
			{Name: "health_check", ColumnName: "health_check", ColumnType: "json", DataType: "text", DefaultValue: "'{}'"},
			{Name: "enable", ColumnName: "enable", ColumnType: "truefalse", DataType: "bool", DefaultValue: "true", IsNullable: false, IsIndexed: true},
		},
	},
	{
		TableName:     "api_plan",
		Icon:          "fa-layer-group",
		DefaultGroups: adminsGroup,
		IsHidden:      false,
		Columns: []api2go.ColumnInfo{
			{
				Name:              "name",
				ColumnName:        "name",
				ColumnType:        "label",
				DataType:          "varchar(100)",
				IsUnique:          true,
				IsIndexed:         true,
				ColumnDescription: "Unique metering plan name.",
			},
			{Name: "price_monthly_cents", ColumnName: "price_monthly_cents", ColumnType: "measurement", DataType: "int(11)", IsNullable: true},
			{Name: "archived_at", ColumnName: "archived_at", ColumnType: "datetime", DataType: "timestamp", IsNullable: true, IsIndexed: true,
				ColumnDescription: "Time this plan was retired from new purchases. Existing memberships continue to use the plan."},
			{Name: "limits", ColumnName: "limits", ColumnType: "json", DataType: "text", DefaultValue: "'[]'", IsNullable: false,
				ColumnDescription: "Generic named metric limits. Each entry declares metric, window, maximum, and enforcement mode."},
			{Name: "metadata", ColumnName: "metadata", ColumnType: "json", DataType: "text", IsNullable: true},
		},
	},
	{
		TableName:     "llm_file",
		Icon:          "fa-file-code",
		DefaultGroups: adminsGroup,
		IsHidden:      false,
		Columns: []api2go.ColumnInfo{
			{Name: "purpose", ColumnName: "purpose", ColumnType: "label", DataType: "varchar(40)", IsNullable: false, IsIndexed: true,
				ColumnDescription: "OpenAI-compatible purpose; binary content and file metadata remain owned by the related document resource."},
			{Name: "status", ColumnName: "status", ColumnType: "label", DataType: "varchar(30)", DefaultValue: "'processed'", IsNullable: false, IsIndexed: true},
			{Name: "status_details", ColumnName: "status_details", ColumnType: "content", DataType: "text", IsNullable: true},
			{Name: "expires_at", ColumnName: "expires_at", ColumnType: "datetime", DataType: "timestamp", IsNullable: true, IsIndexed: true},
		},
	},
	{
		TableName:     "llm_batch",
		Icon:          "fa-layer-group",
		DefaultGroups: adminsGroup,
		IsHidden:      false,
		Columns: []api2go.ColumnInfo{
			{Name: "endpoint", ColumnName: "endpoint", ColumnType: "label", DataType: "varchar(100)", IsNullable: false, IsIndexed: true},
			{Name: "completion_window", ColumnName: "completion_window", ColumnType: "label", DataType: "varchar(20)", DefaultValue: "'24h'", IsNullable: false},
			{Name: "status", ColumnName: "status", ColumnType: "label", DataType: "varchar(30)", DefaultValue: "'validating'", IsNullable: false, IsIndexed: true},
			{Name: "metadata", ColumnName: "metadata", ColumnType: "json", DataType: "text", DefaultValue: "'{}'", IsNullable: false},
			{Name: "errors", ColumnName: "errors", ColumnType: "json", DataType: "text", IsNullable: true},
			{Name: "request_counts", ColumnName: "request_counts", ColumnType: "json", DataType: "text", DefaultValue: "'{\"total\":0,\"completed\":0,\"failed\":0}'", IsNullable: false},
			{Name: "output_expiration_seconds", ColumnName: "output_expiration_seconds", ColumnType: "measurement", DataType: "bigint", IsNullable: true},
			{Name: "in_progress_at", ColumnName: "in_progress_at", ColumnType: "datetime", DataType: "timestamp", IsNullable: true},
			{Name: "finalizing_at", ColumnName: "finalizing_at", ColumnType: "datetime", DataType: "timestamp", IsNullable: true},
			{Name: "completed_at", ColumnName: "completed_at", ColumnType: "datetime", DataType: "timestamp", IsNullable: true},
			{Name: "failed_at", ColumnName: "failed_at", ColumnType: "datetime", DataType: "timestamp", IsNullable: true},
			{Name: "expires_at", ColumnName: "expires_at", ColumnType: "datetime", DataType: "timestamp", IsNullable: true, IsIndexed: true},
			{Name: "expired_at", ColumnName: "expired_at", ColumnType: "datetime", DataType: "timestamp", IsNullable: true},
			{Name: "cancelling_at", ColumnName: "cancelling_at", ColumnType: "datetime", DataType: "timestamp", IsNullable: true},
			{Name: "cancelled_at", ColumnName: "cancelled_at", ColumnType: "datetime", DataType: "timestamp", IsNullable: true},
			{Name: "claim_expires_at", ColumnName: "claim_expires_at", ColumnType: "datetime", DataType: "timestamp", IsNullable: true, IsIndexed: true},
		},
	},
	{
		TableName:     "llm_batch_item",
		Icon:          "fa-list-check",
		DefaultGroups: adminsGroup,
		IsHidden:      true,
		CompositeKeys: [][]string{{"llm_batch_id", "line_number"}, {"llm_batch_id", "custom_id"}},
		Columns: []api2go.ColumnInfo{
			{Name: "line_number", ColumnName: "line_number", ColumnType: "measurement", DataType: "bigint", IsNullable: false, IsIndexed: true},
			{Name: "custom_id", ColumnName: "custom_id", ColumnType: "label", DataType: "varchar(200)", IsNullable: false, IsIndexed: true},
			{Name: "body", ColumnName: "body", ColumnType: "json", DataType: "longtext", IsNullable: false},
			{Name: "status", ColumnName: "status", ColumnType: "label", DataType: "varchar(20)", DefaultValue: "'pending'", IsNullable: false, IsIndexed: true},
			{Name: "response_status", ColumnName: "response_status", ColumnType: "measurement", DataType: "int(11)", IsNullable: true},
			{Name: "response_request_id", ColumnName: "response_request_id", ColumnType: "label", DataType: "varchar(128)", IsNullable: true},
			{Name: "response_body", ColumnName: "response_body", ColumnType: "json", DataType: "longtext", IsNullable: true},
		},
	},
	{
		TableName:     "api_member",
		Icon:          "fa-id-card",
		DefaultGroups: adminsGroup,
		IsHidden:      false,
		Columns: []api2go.ColumnInfo{
			{Name: "status", ColumnName: "status", ColumnType: "label", DataType: "varchar(30)", DefaultValue: "'active'", IsIndexed: true},
			{Name: "period_start", ColumnName: "period_start", ColumnType: "datetime", DataType: "timestamp", DefaultValue: "current_timestamp", IsIndexed: true},
			{Name: "period_end", ColumnName: "period_end", ColumnType: "datetime", DataType: "timestamp", IsNullable: true},
			{Name: "metadata", ColumnName: "metadata", ColumnType: "json", DataType: "text", IsNullable: true},
		},
	},
	{
		TableName:  "api_usage",
		Permission: auth.GuestPeek | auth.GuestRead, DefaultPermission: auth.UserCRUD,
		Icon:          "fa-chart-line",
		DefaultGroups: adminsGroup,
		IsHidden:      false,
		Columns: []api2go.ColumnInfo{
			{Name: "request_id", ColumnName: "request_id", ColumnType: "label", DataType: "varchar(128)", IsUnique: true, IsIndexed: true},
			{Name: "reservation_token", ColumnName: "reservation_token", ColumnType: "label", DataType: "varchar(100)", IsUnique: true, IsIndexed: true},
			{Name: "api_key_id", ColumnName: "api_key_id", ColumnType: "label", DataType: "varchar(100)", IsNullable: true, IsIndexed: true},
			{Name: "endpoint", ColumnName: "endpoint", ColumnType: "label", DataType: "varchar(500)", IsIndexed: true},
			{Name: "method", ColumnName: "method", ColumnType: "label", DataType: "varchar(20)"},
			{Name: "entity_type", ColumnName: "entity_type", ColumnType: "label", DataType: "varchar(200)", IsNullable: true, IsIndexed: true},
			{Name: "action_name", ColumnName: "action_name", ColumnType: "label", DataType: "varchar(200)", IsNullable: true, IsIndexed: true},
			{Name: "request_type", ColumnName: "request_type", ColumnType: "label", DataType: "varchar(50)", IsNullable: true, IsIndexed: true},
			{Name: "status_code", ColumnName: "status_code", ColumnType: "measurement", DataType: "int(11)"},
			{Name: "latency_ms", ColumnName: "latency_ms", ColumnType: "measurement", DataType: "int(11)"},
			{Name: "request_bytes", ColumnName: "request_bytes", ColumnType: "measurement", DataType: "int(11)"},
			{Name: "response_bytes", ColumnName: "response_bytes", ColumnType: "measurement", DataType: "int(11)"},
			{Name: "request_body", ColumnName: "request_body", ColumnType: "content", DataType: "longtext", IsNullable: true},
			{Name: "response_body", ColumnName: "response_body", ColumnType: "content", DataType: "longtext", IsNullable: true},
			{Name: "request_body_encoding", ColumnName: "request_body_encoding", ColumnType: "label", DataType: "varchar(10)", IsNullable: true},
			{Name: "response_body_encoding", ColumnName: "response_body_encoding", ColumnType: "label", DataType: "varchar(10)", IsNullable: true},
			{Name: "state", ColumnName: "state", ColumnType: "label", DataType: "varchar(20)", DefaultValue: "'held'", IsIndexed: true},
			{Name: "reservation_expires_at", ColumnName: "reservation_expires_at", ColumnType: "datetime", DataType: "timestamp", IsNullable: true, IsIndexed: true},
			{Name: "terminal_at", ColumnName: "terminal_at", ColumnType: "datetime", DataType: "timestamp", IsNullable: true},
			{Name: "reserved_measures", ColumnName: "reserved_measures", ColumnType: "json", DataType: "text", DefaultValue: "'{}'", IsNullable: false},
			{Name: "reservation_buckets", ColumnName: "reservation_buckets", ColumnType: "json", DataType: "text", DefaultValue: "'{}'", IsNullable: false},
			{Name: "measures", ColumnName: "measures", ColumnType: "json", DataType: "text", DefaultValue: "'{}'", IsNullable: false},
			{Name: "metadata", ColumnName: "metadata", ColumnType: "json", DataType: "text", IsNullable: true},
			{Name: "error_message", ColumnName: "error_message", ColumnType: "content", DataType: "text", IsNullable: true},
		},
	},
	{
		TableName:     "api_quota",
		Icon:          "fa-gauge-high",
		DefaultGroups: adminsGroup,
		IsHidden:      false,
		Columns: []api2go.ColumnInfo{
			{Name: "bucket_key", ColumnName: "bucket_key", ColumnType: "label", DataType: "varchar(255)", IsUnique: true, IsIndexed: true},
			{Name: "metric", ColumnName: "metric", ColumnType: "label", DataType: "varchar(100)", IsIndexed: true},
			{Name: "window_start", ColumnName: "window_start", ColumnType: "datetime", DataType: "timestamp", IsIndexed: true},
			{Name: "window_end", ColumnName: "window_end", ColumnType: "datetime", DataType: "timestamp", IsIndexed: true},
			{Name: "maximum", ColumnName: "maximum", ColumnType: "measurement", DataType: "bigint", DefaultValue: "-1"},
			{Name: "reserved", ColumnName: "reserved", ColumnType: "measurement", DataType: "bigint", DefaultValue: "0"},
			{Name: "consumed", ColumnName: "consumed", ColumnType: "measurement", DataType: "bigint", DefaultValue: "0"},
		},
	},
	{
		TableName:     "site",
		DefaultGroups: adminsGroup,
		Icon:          "fa-sitemap",
		IsHidden:      false,
		Validations:   []columns.ColumnTag{{ColumnName: "headers", Tags: "omitempty,site_headers"}},
		Columns: []api2go.ColumnInfo{
			{
				Name: "headers", ColumnName: "headers", ColumnType: "json", DataType: "text", IsNullable: true,
				ColumnDescription: "Per-Site response headers as a JSON object of strings. Changes require restart; HSTS is emitted only over native TLS.",
			},
			{
				Name:       "name",
				ColumnName: "name",
				ColumnType: "label",
				DataType:   "varchar(100)",
			},
			{
				Name:       "hostname",
				ColumnName: "hostname",
				ColumnType: "label",
				DataType:   "varchar(100)",
			},
			{
				Name:              "path",
				ColumnName:        "path",
				ColumnType:        "label",
				DataType:          "varchar(100)",
				ColumnDescription: "path on the cloud store to host as base directory",
			},
			{
				Name:         "enable",
				ColumnName:   "enable",
				ColumnType:   "truefalse",
				DataType:     "bool",
				DefaultValue: "true",
			},
			{
				Name:         "ftp_enabled",
				ColumnName:   "ftp_enabled",
				ColumnType:   "truefalse",
				DataType:     "bool",
				DefaultValue: "false",
			},
			{
				Name:         "site_type",
				ColumnName:   "site_type",
				ColumnType:   "label",
				DataType:     "varchar(20)",
				DefaultValue: "'static'",
			},
		},
	},
	{
		TableName:     "mail_server",
		IsHidden:      false,
		Icon:          "fa-envelope",
		DefaultGroups: adminsGroup,
		Columns: []api2go.ColumnInfo{
			{
				Name:       "hostname",
				ColumnName: "hostname",
				DataType:   "varchar(100)",
				IsUnique:   true,
				ColumnType: "label",
			},
			{
				Name:         "is_enabled",
				ColumnName:   "is_enabled",
				DataType:     "bool",
				ColumnType:   "truefalse",
				DefaultValue: "false",
			},
			{
				Name:         "listen_interface",
				ColumnName:   "listen_interface",
				DataType:     "varchar(100)",
				ColumnType:   "label",
				DefaultValue: "'0.0.0.0:465'",
			},
			{
				Name:         "max_size",
				ColumnName:   "max_size",
				DataType:     "int(11)",
				ColumnType:   "measurement",
				DefaultValue: "10000",
			},
			{
				Name:         "max_clients",
				ColumnName:   "max_clients",
				DataType:     "int(11)",
				ColumnType:   "measurement",
				DefaultValue: "20",
			},
			{
				Name:         "xclient_on",
				ColumnName:   "xclient_on",
				DataType:     "bool",
				ColumnType:   "truefalse",
				DefaultValue: "false",
			},
			{
				Name:         "always_on_tls",
				ColumnName:   "always_on_tls",
				DataType:     "bool",
				ColumnType:   "truefalse",
				DefaultValue: "true",
			},
			{
				Name:         "authentication_required",
				ColumnName:   "authentication_required",
				DataType:     "bool",
				ColumnType:   "truefalse",
				DefaultValue: "true",
			},
		},
	},
	{
		TableName:     "mail_account",
		IsHidden:      false,
		DefaultGroups: adminsGroup,
		Icon:          "fa-at",
		Columns: []api2go.ColumnInfo{
			{Name: "next_uidvalidity", ColumnName: "next_uidvalidity", ColumnType: "value", DataType: "bigint", DefaultValue: "1"},
			{
				Name:       "username",
				ColumnName: "username",
				DataType:   "varchar(100)",
				ColumnType: "label",
				IsUnique:   true,
			},
			{
				Name:       "password",
				ColumnName: "password",
				ColumnType: "password",
			},
			{
				Name:       "password_md5",
				ColumnName: "password_md5",
				ColumnType: "md5-bcrypt",
			},
		},
	},
	{
		TableName:         "mail_box",
		DefaultPermission: auth.UserCRUD | auth.UserExecute,
		IsHidden:          false,
		Icon:              "fa-inbox",
		DefaultGroups:     adminsGroup,
		Columns: []api2go.ColumnInfo{
			{
				Name:       "name",
				ColumnName: "name",
				DataType:   "varchar(100)",
				ColumnType: "label",
			},
			{
				Name:         "subscribed",
				ColumnName:   "subscribed",
				DataType:     "bool",
				ColumnType:   "truefalse",
				DefaultValue: "true",
			},
			{
				Name:         "uidvalidity",
				ColumnName:   "uidvalidity",
				DataType:     "int(11)",
				ColumnType:   "value",
				DefaultValue: "1",
			},
			{
				Name:         "nextuid",
				ColumnName:   "nextuid",
				DataType:     "int(11)",
				ColumnType:   "value",
				DefaultValue: "1",
			},
			{
				Name:       "attributes",
				ColumnName: "attributes",
				DataType:   "varchar(100)",
				ColumnType: "label",
			},
			{
				Name:       "flags",
				ColumnName: "flags",
				DataType:   "varchar(100)",
				ColumnType: "label",
			},
			{
				Name:       "permanent_flags",
				ColumnName: "permanent_flags",
				DataType:   "varchar(100)",
				ColumnType: "label",
			},
		},
	},
	{
		TableName:         "mail",
		DefaultPermission: auth.UserCRUD | auth.UserExecute,
		IsHidden:          false,
		Icon:              "fa-envelope",
		DefaultGroups:     adminsGroup,
		CompositeIndexes:  [][]string{{"mail_box_id", "uid", "id"}},
		Columns: []api2go.ColumnInfo{
			{Name: "compose_key", ColumnName: "compose_key", ColumnType: "alias", DataType: "varchar(64)", IsNullable: true, IsUnique: true},
			{Name: "draft_write_key", ColumnName: "draft_write_key", ColumnType: "alias", DataType: "varchar(64)", IsNullable: true},
			{Name: "submission_key", ColumnName: "submission_key", ColumnType: "alias", DataType: "varchar(64)", IsNullable: true},
			{Name: "submission_revision", ColumnName: "submission_revision", ColumnType: "label", DataType: "varchar(64)", IsNullable: true},
			{Name: "draft_write_revision", ColumnName: "draft_write_revision", ColumnType: "label", DataType: "varchar(64)", IsNullable: true},
			{Name: "draft_write_hash", ColumnName: "draft_write_hash", ColumnType: "label", DataType: "varchar(64)", IsNullable: true},
			{Name: "calendar_smtp_proof", ColumnName: "calendar_smtp_proof", ColumnType: "label", DataType: "varchar(64)", IsNullable: true},
			{
				Name:       "message_id",
				ColumnName: "message_id",
				DataType:   "varchar(500)",
				ColumnType: "label",
				IsIndexed:  true,
			},
			{
				Name:       "mail_id",
				ColumnName: "mail_id",
				DataType:   "varchar(100)",
				ColumnType: "label",
			},
			{
				Name:       "from_address",
				ColumnName: "from_address",
				DataType:   "varchar(200)",
				ColumnType: "label",
			},
			{
				Name:       "internal_date",
				ColumnName: "internal_date",
				DataType:   "timestamp",
				ColumnType: "datetime",
				IsIndexed:  true,
			},
			{
				Name:       "to_address",
				ColumnName: "to_address",
				DataType:   "varchar(200)",
				ColumnType: "label",
			},
			{
				Name:       "cc_address",
				ColumnName: "cc_address",
				DataType:   "text",
				ColumnType: "label",
				IsNullable: true,
			},
			{
				Name:       "bcc_address",
				ColumnName: "bcc_address",
				DataType:   "text",
				ColumnType: "label",
				IsNullable: true,
			},
			{
				Name:       "reply_to_address",
				ColumnName: "reply_to_address",
				DataType:   "varchar(200)",
				ColumnType: "label",
			},
			{
				Name:       "sender_address",
				ColumnName: "sender_address",
				DataType:   "varchar(200)",
				ColumnType: "label",
			},
			{
				Name:       "sent_date",
				ColumnName: "sent_date",
				DataType:   "timestamp",
				ColumnType: "datetime",
				IsNullable: true,
			},
			{
				Name:       "subject",
				ColumnName: "subject",
				DataType:   "varchar(500)",
				ColumnType: "label",
			},
			{
				Name:       "body",
				ColumnName: "body",
				DataType:   "text",
				ColumnType: "label",
			},
			{
				Name:       "mail",
				ColumnName: "mail",
				ColumnType: "gzip",
				DataType:   "blob",
			},
			{
				Name:       "spam_score",
				ColumnName: "spam_score",
				ColumnType: "measurement",
				DataType:   "float",
			},
			{
				Name:       "hash",
				ColumnName: "hash",
				DataType:   "varchar(100)",
				ColumnType: "label",
			},
			{
				Name:       "content_type",
				ColumnName: "content_type",
				DataType:   "text",
				ColumnType: "content",
			},
			{
				Name:       "recipient",
				ColumnName: "recipient",
				DataType:   "varchar(200)",
				ColumnType: "label",
			},
			{
				Name:         "has_attachment",
				ColumnName:   "has_attachment",
				DataType:     "bool",
				ColumnType:   "truefalse",
				DefaultValue: "false",
			},
			{
				Name:       "ip_addr",
				ColumnName: "ip_addr",
				DataType:   "varchar(30)",
				ColumnType: "label",
			},
			{
				Name:       "return_path",
				ColumnName: "return_path",
				DataType:   "VARCHAR(255)",
				ColumnType: "content",
			},
			{
				Name:         "is_tls",
				ColumnName:   "is_tls",
				DataType:     "bool",
				ColumnType:   "truefalse",
				DefaultValue: "false",
			},
			{
				Name:         "seen",
				ColumnName:   "seen",
				DataType:     "bool",
				ColumnType:   "truefalse",
				DefaultValue: "false",
				IsIndexed:    true,
			},
			{
				Name:         "recent",
				ColumnName:   "recent",
				DataType:     "bool",
				ColumnType:   "truefalse",
				DefaultValue: "true",
				IsIndexed:    true,
			},
			{
				Name:         "deleted",
				ColumnName:   "deleted",
				DataType:     "bool",
				ColumnType:   "truefalse",
				DefaultValue: "false",
				IsIndexed:    true,
			},
			{
				Name:         "uid",
				ColumnName:   "uid",
				DataType:     "int(11)",
				ColumnType:   "value",
				DefaultValue: "0",
				IsIndexed:    true,
			},
			{
				Name:         "spam",
				ColumnName:   "spam",
				DataType:     "bool",
				ColumnType:   "truefalse",
				DefaultValue: "false",
			},
			{
				Name:       "size",
				ColumnName: "size",
				DataType:   "int(11)",
				ColumnType: "value",
			},
			{
				Name:         "flags",
				ColumnName:   "flags",
				DataType:     "varchar(500)",
				ColumnType:   "label",
				DefaultValue: "",
			},
		},
	},
	{
		TableName:         "outbox",
		DefaultPermission: auth.UserPeek | auth.UserRead | auth.UserRefer,
		IsHidden:          false,
		Icon:              "fa-paper-plane",
		DefaultGroups:     adminsGroup,
		Columns: []api2go.ColumnInfo{
			{
				Name:       "from_address",
				ColumnName: "from_address",
				DataType:   "varchar(200)",
				ColumnType: "label",
			},
			{
				Name:       "to_address",
				ColumnName: "to_address",
				DataType:   "varchar(200)",
				ColumnType: "label",
			},
			{
				Name:       "to_host",
				ColumnName: "to_host",
				DataType:   "varchar(200)",
				ColumnType: "label",
			},
			{
				Name:       "mail",
				ColumnName: "mail",
				ColumnType: "gzip",
				DataType:   "blob",
			},
			{
				Name:         "sent",
				ColumnName:   "sent",
				ColumnType:   "truefalse",
				DataType:     "bool",
				DefaultValue: "false",
				IsIndexed:    true,
			},
			{
				Name:         "retry_count",
				ColumnName:   "retry_count",
				DataType:     "int(11)",
				ColumnType:   "value",
				DefaultValue: "0",
			},
			{
				Name:       "last_error",
				ColumnName: "last_error",
				DataType:   "text",
				ColumnType: "label",
				IsNullable: true,
			},
			{
				Name:       "next_retry_at",
				ColumnName: "next_retry_at",
				DataType:   "timestamp",
				ColumnType: "datetime",
				IsNullable: true,
				IsIndexed:  true,
			},
		},
	},
}

//var StandardMarketplaces = []Marketplace{
//	{
//		RootPath: "",
//		Endpoint: "https://github.com/daptin/market.git",
//		Name:     "daptin",
//	},
//}

var StandardStreams = []StreamContract{
	{
		StreamName:     "table",
		RootEntityName: "world",
		Columns: []api2go.ColumnInfo{
			{
				Name:       "table_name",
				ColumnType: "label",
			},
			{
				Name:       "reference_id",
				ColumnType: "label",
			},
		},
	},
	{
		StreamName:     "transformed_user",
		RootEntityName: USER_ACCOUNT_TABLE_NAME,
		Columns: []api2go.ColumnInfo{
			{
				Name:       "transformed_user_name",
				ColumnType: "label",
			},
			{
				Name:       "primary_email",
				ColumnType: "label",
			},
		},
		Transformations: []Transformation{
			{
				Operation: "select",
				Attributes: map[string]interface{}{
					"Columns": []string{"name", "email"},
				},
			},
			{
				Operation: "rename",
				Attributes: map[string]interface{}{
					"OldName": "name",
					"NewName": "transformed_user_name",
				},
			},
			{
				Operation: "rename",
				Attributes: map[string]interface{}{
					"OldName": "email",
					"NewName": "primary_email",
				},
			},
			{
				Operation:  "filter",
				Attributes: map[string]interface{}{},
			},
		},
	},
}
