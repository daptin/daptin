package resource

import (
	"database/sql"
	"net/http"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/permission"
	"github.com/doug-martin/goqu/v9"
	"github.com/jmoiron/sqlx"
)

// checkRowAccessChange returns false for ordinary updates so they use the
// standard row permission check.
func (*ObjectAccessPermissionChecker) checkRowAccessChange(dr *DbResource, user *auth.SessionUser,
	attributes map[string]interface{}, original *originalUpdateAccess, tx *sqlx.Tx) (bool, error) {
	requested := getRowAccessFields(attributes, nil)
	permissionChanged := requested.setsPermission && (!original.versioned || requested.permissionDiffers(original.fields)) &&
		dr.model.HasColumn("permission")
	ownerChanged := requested.setsOwner && (!original.versioned || requested.ownerDiffers(original.fields)) && dr.hasRowOwner()
	if !permissionChanged && !ownerChanged {
		return false, nil
	}

	ref := daptinid.InterfaceToDIR(attributes["reference_id"])
	if ref == daptinid.NullReferenceId {
		return false, api2go.NewHTTPError(nil, "invalid resource reference ID", http.StatusBadRequest)
	}
	table := dr.model.GetName()
	columns := []string{"id", "permission"}
	if dr.model.HasColumn(USER_ACCOUNT_ID_COLUMN) {
		columns = append(columns, USER_ACCOUNT_ID_COLUMN)
	}
	rows, err := GetLimitedOrderedRowsWithTransaction(table, columns, "id", tx, 1, goqu.Ex{"reference_id": ref[:]})
	if err != nil {
		return false, err
	}
	if len(rows) == 0 {
		return false, sql.ErrNoRows
	}
	stored := rows[0]
	current := getRowAccessFields(stored, nil)
	ownerID, ownerErr := ResourceRowInt64(current.owner)
	if ownerChanged && ownerErr == nil {
		// Convert to the public reference only when comparing an ownership edit.
		if ownerRef, err := GetIdToReferenceIdWithTransaction(USER_ACCOUNT_TABLE_NAME, ownerID, tx); err == nil {
			current.owner = ownerRef
		}
	}
	if !(permissionChanged && requested.permissionDiffers(current)) && !(ownerChanged && requested.ownerDiffers(current)) {
		return false, nil
	}

	denied := api2go.NewHTTPError(nil, "changing row permissions or ownership requires the owner or an administrator", http.StatusForbidden)
	if user.UserReferenceId == daptinid.NullReferenceId {
		return false, denied
	}
	// A generic action outcome can carry temporary administrator privileges.
	// Access changes require membership held by the active account itself.
	active, err := auth.LoadPersistedUser(tx, user.UserReferenceId)
	if err != nil {
		return false, denied
	}
	admin := dr.AdministratorGroupId
	for _, group := range active.Groups {
		if admin != daptinid.NullReferenceId && group.GroupReferenceId == admin {
			return true, nil
		}
	}
	mask, maskErr := ResourceRowInt64(current.permission)
	if ownerErr != nil || ownerID != active.UserId || maskErr != nil {
		return false, denied
	}
	row := permission.PermissionInstance{UserId: user.UserReferenceId, Permission: auth.AuthPermission(mask)}
	if !row.CanUpdate(user.UserReferenceId, nil, admin) {
		if len(active.Groups) == 0 {
			return false, denied
		}
		rowID, err := ResourceRowInt64(stored["id"])
		if err != nil {
			return false, err
		}
		row.UserGroupId = loadObjectGroups(table, rowID, ref, tx, nil)
		if !row.CanUpdate(user.UserReferenceId, active.Groups, admin) {
			return false, denied
		}
	}
	tablePermission := original.tablePermission
	if !original.hasTablePermission {
		// Action elevation can cause table middleware to skip its normal lookup.
		tablePermission = dr.GetTablePermission(table, tx)
	}
	if !tablePermission.CanUpdate(user.UserReferenceId, active.Groups, admin) {
		return false, denied
	}
	return true, nil
}
