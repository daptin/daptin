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

func columnNames(columns []api2go.ColumnInfo) []string {
	names := make([]string, 0, len(columns))
	for _, column := range columns {
		if column.Name != "" {
			names = append(names, column.Name)
		}
	}
	return names
}

// normalizeDatabaseConstraintError logs database diagnostics and returns a stable
// client-facing status, code, and field when it can be identified.
func normalizeDatabaseConstraintError(err error, table string, columns []api2go.ColumnInfo) error {
	if err == nil {
		return nil
	}
	names := columnNames(columns)

	var sqliteErr sqlite3.Error
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.ExtendedCode {
		case sqlite3.ErrConstraintUnique, sqlite3.ErrConstraintPrimaryKey:
			return newDatabaseConstraintHTTPError(err, uniqueConstraintMessage, uniqueConstraintCode, http.StatusConflict, sqliteColumn(sqliteErr, names))
		case sqlite3.ErrConstraintNotNull:
			return newDatabaseConstraintHTTPError(err, requiredValueMessage, requiredValueCode, http.StatusUnprocessableEntity, sqliteColumn(sqliteErr, names))
		}
	}

	var postgresErr *pq.Error
	if errors.As(err, &postgresErr) {
		switch postgresErr.Code {
		case postgresUniqueViolation:
			return newDatabaseConstraintHTTPError(err, uniqueConstraintMessage, uniqueConstraintCode, http.StatusConflict, postgresErr.Column)
		case postgresNotNullViolation:
			return newDatabaseConstraintHTTPError(err, requiredValueMessage, requiredValueCode, http.StatusUnprocessableEntity, postgresErr.Column)
		}
	}

	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		switch mysqlErr.Number {
		case mysqlDuplicateEntry:
			return newDatabaseConstraintHTTPError(err, uniqueConstraintMessage, uniqueConstraintCode, http.StatusConflict, mysqlKeyColumn(mysqlErr, table, columns))
		case mysqlColumnCannotBeNull, mysqlNoDefaultForField:
			return newDatabaseConstraintHTTPError(err, requiredValueMessage, requiredValueCode, http.StatusUnprocessableEntity, mysqlFieldColumn(mysqlErr, names))
		}
	}

	return err
}

func newDatabaseConstraintHTTPError(err error, message string, code string, status int, column string) api2go.HTTPError {
	log.Errorf("Database constraint violation: %v", err)
	httpErr := api2go.NewHTTPError(nil, message, status)
	public := api2go.Error{
		Status: strconv.Itoa(status),
		Code:   code,
		Title:  message,
	}
	switch {
	case code == requiredValueCode:
		// The resource object exists even if the client omitted attributes.
		public.Source = &api2go.ErrorSource{Pointer: "/data"}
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

// mysqlKeyColumn resolves MySQL's reported index against the names created for
// single-column unique indexes on the resource being written.
func mysqlKeyColumn(err *mysql.MySQLError, table string, columns []api2go.ColumnInfo) string {
	const marker = "' for key '"
	start := strings.LastIndex(err.Message, marker)
	if start < 0 || table == "" {
		return ""
	}
	key, _, ok := strings.Cut(err.Message[start+len(marker):], "'")
	if !ok {
		return ""
	}
	if qualifier, name, qualified := strings.Cut(key, "."); qualified {
		if qualifier != table {
			return ""
		}
		key = name
	}

	for _, column := range columns {
		if column.IsUnique && !column.ExcludeFromApi && column.Name != "" &&
			uniqueColumnIndexName(table, column.ColumnName) == key {
			return column.Name
		}
	}
	return ""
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
