package resource

import (
	"math"

	"github.com/artpar/api2go/v2"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/permission"
)

type originalUpdateAccessKey struct{}

// The stored baseline used by the update middleware's field checks.
type originalUpdateAccess struct {
	resource           *DbResource
	fields             rowAccessFields
	tablePermission    permission.PermissionInstance
	versioned          bool
	hasTablePermission bool
}

type rowAccessFields struct {
	permission     interface{}
	owner          interface{}
	setsPermission bool
	setsOwner      bool
}

func getRowAccessFields(attrs, fallback map[string]interface{}) rowAccessFields {
	var fields rowAccessFields
	fields.permission, fields.setsPermission = attrs["permission"]
	if !fields.setsPermission {
		fields.permission, fields.setsPermission = fallback["permission"]
	}
	fields.owner, fields.setsOwner = attrs[USER_ACCOUNT_ID_COLUMN]
	if !fields.setsOwner {
		fields.owner, fields.setsOwner = fallback[USER_ACCOUNT_ID_COLUMN]
	}
	return fields
}

func (dbResource *DbResource) hasRowOwner() bool {
	// On the membership resource, user_account_id is the membership endpoint.
	return dbResource.model.GetName() != "user_account_user_account_id_has_usergroup_usergroup_id" &&
		dbResource.model.HasColumn(USER_ACCOUNT_ID_COLUMN)
}

func (fields rowAccessFields) permissionDiffers(other rowAccessFields) bool {
	return fields.setsPermission != other.setsPermission ||
		(!api2go.AreValuesEqual(fields.permission, other.permission) &&
			!api2go.AreValuesEqual(normalizeRowPermission(fields.permission), normalizeRowPermission(other.permission)))
}

func (fields rowAccessFields) ownerDiffers(other rowAccessFields) bool {
	return fields.setsOwner != other.setsOwner ||
		(!api2go.AreValuesEqual(fields.owner, other.owner) &&
			!api2go.AreValuesEqual(normalizeRowOwner(fields.owner), normalizeRowOwner(other.owner)))
}

func (dbResource *DbResource) middlewareChangedRowAccess(before, after rowAccessFields) bool {
	return (before.permissionDiffers(after) && dbResource.model.HasColumn("permission")) ||
		(before.ownerDiffers(after) && dbResource.hasRowOwner())
}

func normalizeRowPermission(value interface{}) interface{} {
	if value == nil {
		return nil
	}
	if number, ok := value.(float64); ok && number >= math.MinInt64 && number < float64(math.MaxInt64) && number == math.Trunc(number) {
		return int64(number)
	}
	if mask, err := ResourceRowInt64(value); err == nil {
		return mask
	}
	return value
}

func normalizeRowOwner(value interface{}) interface{} {
	if ref := daptinid.InterfaceToDIR(value); ref != daptinid.NullReferenceId {
		return ref
	}
	return value
}
