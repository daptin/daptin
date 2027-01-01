package resource

import (
	"github.com/buraksezer/olric"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/permission"
	"github.com/daptin/daptin/server/statementbuilder"
	"github.com/jmoiron/sqlx"
)

// LoadWorldReferences binds resources to their world rows during runtime construction.
func LoadWorldReferences(db sqlx.Queryer, cruds map[string]*DbResource) error {
	query, args, err := statementbuilder.Squirrel.Select("table_name", "reference_id").
		From("world").Prepared(true).ToSQL()
	if err != nil {
		return err
	}
	rows, err := db.Queryx(query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var tableName string
		var referenceID daptinid.DaptinReferenceId
		if err := rows.Scan(&tableName, &referenceID); err != nil {
			return err
		}
		if crud := cruds[tableName]; crud != nil {
			crud.worldReferenceID = referenceID
		}
	}
	return rows.Err()
}

// GetTablePermission loads the permission of the table's startup-bound world row.
func (dbResource *DbResource) GetTablePermission(tableName string, tx *sqlx.Tx) permission.PermissionInstance {
	return dbResource.tablePermission(tableName, tx, OlricCache)
}

func (dbResource *DbResource) tablePermission(tableName string, tx *sqlx.Tx, cache olric.DMap) permission.PermissionInstance {
	table := dbResource.Cruds[tableName]
	if table == nil || table.worldReferenceID == daptinid.NullReferenceId {
		return permission.PermissionInstance{}
	}
	return loadObjectPermission("world", table.worldReferenceID, tx, cache)
}
