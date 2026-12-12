package resource

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/artpar/api2go/v2"
	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"
	"github.com/mattn/go-sqlite3"
	log "github.com/sirupsen/logrus"
)

const (
	uniqueConstraintMessage  = "unique constraint violated"
	requiredValueMessage     = "required value missing"
	uniqueConstraintCode     = "unique_constraint"
	requiredValueCode        = "required_value"
	postgresUniqueViolation  = pq.ErrorCode("23505")
	postgresNotNullViolation = pq.ErrorCode("23502")
	mysqlDuplicateEntry      = uint16(1062)
	mysqlColumnCannotBeNull  = uint16(1048)
	mysqlNoDefaultForField   = uint16(1364)
)

// columnNames is the schema the request was written against. It lets the MySQL
// duplicate-key path tell a real column from a generated index name.
// submittedAttributes is the document the client sent, used to decide whether a
// JSON:API pointer resolves. A caller with no model has no document.
func submittedAttributes(obj interface{}) map[string]interface{} {
	if model, ok := obj.(api2go.Api2GoModel); ok {
		return model.GetAllAsAttributes()
	}
	return nil
}

func columnNames(columns []api2go.ColumnInfo) []string {
	names := make([]string, 0, len(columns))
	for _, column := range columns {
		if column.Name != "" {
			names = append(names, column.Name)
		}
	}
	return names
}

// normalizeDatabaseConstraintError keeps database-specific diagnostics in the
// wrapped server-side error while exposing a stable client-facing contract:
// status, a machine code and, when it resolves to one field of the request, the
// column that the constraint rejected.
func normalizeDatabaseConstraintError(err error, columns []api2go.ColumnInfo, present ...map[string]interface{}) error {
	if err == nil {
		return nil
	}
	names := columnNames(columns)
	submitted := map[string]interface{}(nil)
	if len(present) > 0 {
		submitted = present[0]
	}

	var sqliteErr sqlite3.Error
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.ExtendedCode {
		case sqlite3.ErrConstraintUnique, sqlite3.ErrConstraintPrimaryKey:
			return newDatabaseConstraintHTTPError(err, uniqueConstraintMessage, uniqueConstraintCode, http.StatusConflict, sqliteColumn(sqliteErr, names), submitted)
		case sqlite3.ErrConstraintNotNull:
			return newDatabaseConstraintHTTPError(err, requiredValueMessage, requiredValueCode, http.StatusUnprocessableEntity, sqliteColumn(sqliteErr, names), submitted)
		}
	}

	var postgresErr *pq.Error
	if errors.As(err, &postgresErr) {
		switch postgresErr.Code {
		case postgresUniqueViolation:
			return newDatabaseConstraintHTTPError(err, uniqueConstraintMessage, uniqueConstraintCode, http.StatusConflict, postgresErr.Column, submitted)
		case postgresNotNullViolation:
			return newDatabaseConstraintHTTPError(err, requiredValueMessage, requiredValueCode, http.StatusUnprocessableEntity, postgresErr.Column, submitted)
		}
	}

	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		switch mysqlErr.Number {
		case mysqlDuplicateEntry:
			return newDatabaseConstraintHTTPError(err, uniqueConstraintMessage, uniqueConstraintCode, http.StatusConflict, mysqlKeyColumn(mysqlErr, singleColumnIndexes(columns)), submitted)
		case mysqlColumnCannotBeNull, mysqlNoDefaultForField:
			return newDatabaseConstraintHTTPError(err, requiredValueMessage, requiredValueCode, http.StatusUnprocessableEntity, mysqlFieldColumn(mysqlErr, names), submitted)
		}
	}

	return err
}

// newDatabaseConstraintHTTPError builds the public error. A unique violation
// names the single column the client can fix. A missing required value points at
// the attributes object, which is always in the request, and names the field in
// the error metadata: the client may not have sent that member at all, so a
// pointer to it would not resolve.
func newDatabaseConstraintHTTPError(err error, message string, code string, status int, column string, submitted map[string]interface{}) api2go.HTTPError {
	log.Errorf("Database constraint violation: %v", err)
	httpErr := api2go.NewHTTPError(nil, message, status)
	public := api2go.Error{
		Status: strconv.Itoa(status),
		Code:   code,
		Title:  message,
	}
	switch {
	case code == requiredValueCode:
		// Point at the member only when the request document has one. A PATCH or
		// POST without `attributes` (or an empty body) has no /data/attributes
		// member, so a pointer to it would not resolve; /data always exists.
		pointer := "/data"
		if len(submitted) > 0 {
			pointer = "/data/attributes"
		}
		public.Source = &api2go.ErrorSource{Pointer: pointer}
		if column != "" {
			public.Meta = map[string]interface{}{"field": column}
		}
	case column != "":
		public.Source = &api2go.ErrorSource{Pointer: "/data/attributes/" + column}
	}
	httpErr.Errors = []api2go.Error{public}
	return httpErr
}

// ConstraintField returns the machine code and the field of a normalized
// constraint error, so a response format other than JSON:API can carry them.
func ConstraintField(err error) (code string, field string, ok bool) {
	var httpErr api2go.HTTPError
	if !errors.As(err, &httpErr) || len(httpErr.Errors) == 0 {
		return "", "", false
	}
	public := httpErr.Errors[0]
	if public.Code != uniqueConstraintCode && public.Code != requiredValueCode {
		return "", "", false
	}
	if meta, isMap := public.Meta.(map[string]interface{}); isMap {
		field, _ = meta["field"].(string)
	}
	if field == "" && public.Source != nil {
		if trimmed := strings.TrimPrefix(public.Source.Pointer, "/data/attributes/"); trimmed != public.Source.Pointer {
			field = trimmed
		}
	}
	return public.Code, field, true
}

func sqliteColumn(err sqlite3.Error, columns []string) string {
	entries := qualifiedColumns(err.Error())
	if len(entries) != 1 {
		// A composite constraint names several columns; the request may have
		// changed only one of them, so no single pointer is correct.
		return ""
	}
	return knownColumn(entries[0], columns)
}

func mysqlKeyColumn(err *mysql.MySQLError, singleIndexes []string) string {
	// MySQL names the index, not the column: "for key 'constraint_probe.sku'" for
	// a single-column index, and a generated name such as "u1a2b3c4" for one that
	// Daptin created. A key name that is only a column name proves nothing: an
	// index called `sku` can cover another column or several of them. Accept the
	// name only when the schema says that column carries a single-column index.
	return knownColumn(quotedColumn(err.Message, "for key "), singleIndexes)
}

// singleColumnIndexes lists the columns whose schema says they are unique or
// indexed. An index MySQL names after one of them is that column's own index,
// because index names are unique per table.
func singleColumnIndexes(columns []api2go.ColumnInfo) []string {
	names := make([]string, 0, len(columns))
	for _, column := range columns {
		if column.Name != "" && (column.IsUnique || column.IsIndexed) {
			names = append(names, column.Name)
		}
	}
	return names
}

func mysqlFieldColumn(err *mysql.MySQLError, columns []string) string {
	marker := "Column "
	if err.Number == mysqlNoDefaultForField {
		marker = "Field "
	}
	return knownColumn(quotedColumn(err.Message, marker), columns)
}

// knownColumn accepts a name that is a column of the table. An empty schema (a
// caller without one) keeps the name, because the driver already named a column.
func knownColumn(name string, columns []string) string {
	if name == "" {
		return ""
	}
	if len(columns) == 0 {
		return name
	}
	for _, column := range columns {
		if column == name {
			return name
		}
	}
	return ""
}

// qualifiedColumns returns every "table.column" entry after the last
// "failed: " in a SQLite constraint message.
func qualifiedColumns(message string) []string {
	const marker = "failed: "
	index := strings.LastIndex(message, marker)
	if index < 0 {
		return nil
	}
	var columns []string
	for _, entry := range strings.Split(message[index+len(marker):], ",") {
		entry = strings.TrimSpace(entry)
		if dot := strings.LastIndex(entry, "."); dot >= 0 {
			entry = entry[dot+1:]
		}
		entry = strings.Trim(entry, "`\"'[]")
		if entry != "" {
			columns = append(columns, entry)
		}
	}
	return columns
}

// quotedColumn reads the single-quoted name that follows marker in a MySQL
// message, for example "for key 'probe.sku'" or "Column 'sku' cannot be null",
// and drops the table prefix MySQL puts on an index name.
func quotedColumn(message string, marker string) string {
	index := strings.Index(message, marker)
	if index < 0 {
		return ""
	}
	rest := message[index+len(marker):]
	start := strings.Index(rest, "'")
	if start < 0 {
		return ""
	}
	rest = rest[start+1:]
	end := strings.Index(rest, "'")
	if end < 0 {
		return ""
	}
	name := rest[:end]
	if dot := strings.LastIndex(name, "."); dot >= 0 {
		name = name[dot+1:]
	}
	return name
}
