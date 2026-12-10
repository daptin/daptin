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

// normalizeDatabaseConstraintError keeps database-specific diagnostics in the
// wrapped server-side error while exposing a stable client-facing contract:
// status, a machine code and, when the driver names one, the column that the
// constraint rejected.
func normalizeDatabaseConstraintError(err error) error {
	if err == nil {
		return nil
	}

	var sqliteErr sqlite3.Error
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.ExtendedCode {
		case sqlite3.ErrConstraintUnique, sqlite3.ErrConstraintPrimaryKey:
			return newDatabaseConstraintHTTPError(err, uniqueConstraintMessage, uniqueConstraintCode, http.StatusConflict)
		case sqlite3.ErrConstraintNotNull:
			return newDatabaseConstraintHTTPError(err, requiredValueMessage, requiredValueCode, http.StatusUnprocessableEntity)
		}
	}

	var postgresErr *pq.Error
	if errors.As(err, &postgresErr) {
		switch postgresErr.Code {
		case postgresUniqueViolation:
			return newDatabaseConstraintHTTPError(err, uniqueConstraintMessage, uniqueConstraintCode, http.StatusConflict)
		case postgresNotNullViolation:
			return newDatabaseConstraintHTTPError(err, requiredValueMessage, requiredValueCode, http.StatusUnprocessableEntity)
		}
	}

	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		switch mysqlErr.Number {
		case mysqlDuplicateEntry:
			return newDatabaseConstraintHTTPError(err, uniqueConstraintMessage, uniqueConstraintCode, http.StatusConflict)
		case mysqlColumnCannotBeNull, mysqlNoDefaultForField:
			return newDatabaseConstraintHTTPError(err, requiredValueMessage, requiredValueCode, http.StatusUnprocessableEntity)
		}
	}

	return err
}

func newDatabaseConstraintHTTPError(err error, message string, code string, status int) api2go.HTTPError {
	log.Errorf("Database constraint violation: %v", err)
	httpErr := api2go.NewHTTPError(nil, message, status)
	public := api2go.Error{
		Status: strconv.Itoa(status),
		Code:   code,
		Title:  message,
	}
	if column := constraintColumn(err); column != "" {
		public.Source = &api2go.ErrorSource{Pointer: "/data/attributes/" + column}
	}
	httpErr.Errors = []api2go.Error{public}
	return httpErr
}

// constraintColumn reads the column that the database named in its own error.
// It never invents one: an unnamed constraint returns an empty string and the
// public error then carries no pointer.
func constraintColumn(err error) string {
	var postgresErr *pq.Error
	if errors.As(err, &postgresErr) {
		if postgresErr.Column != "" {
			return postgresErr.Column
		}
	}

	var sqliteErr sqlite3.Error
	if errors.As(err, &sqliteErr) {
		return qualifiedColumn(sqliteErr.Error())
	}

	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		switch mysqlErr.Number {
		case mysqlDuplicateEntry:
			return quotedColumn(mysqlErr.Message, "for key ")
		case mysqlColumnCannotBeNull:
			return quotedColumn(mysqlErr.Message, "Column ")
		case mysqlNoDefaultForField:
			return quotedColumn(mysqlErr.Message, "Field ")
		}
	}

	return ""
}

// qualifiedColumn takes the first "table.column" entry after the last
// "failed: " in a SQLite constraint message and returns its column.
func qualifiedColumn(message string) string {
	const marker = "failed: "
	index := strings.LastIndex(message, marker)
	if index < 0 {
		return ""
	}
	entry := strings.TrimSpace(strings.SplitN(message[index+len(marker):], ",", 2)[0])
	if dot := strings.LastIndex(entry, "."); dot >= 0 {
		entry = entry[dot+1:]
	}
	return strings.Trim(entry, "`\"'[]")
}

// quotedColumn reads the single-quoted name that follows marker in a MySQL
// message, for example "for key 'probe.sku'" or "Column 'sku' cannot be null".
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
	end := strings.Index(rest[start+1:], "'")
	if end < 0 {
		return ""
	}
	entry := rest[start+1 : start+1+end]
	if dot := strings.LastIndex(entry, "."); dot >= 0 {
		entry = entry[dot+1:]
	}
	return entry
}
