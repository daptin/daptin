package resource

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/artpar/api2go/v2"
	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"
	"github.com/mattn/go-sqlite3"
)

func TestNormalizeDatabaseConstraintError(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		status  int
		title   string
		code    string
		pointer string
		private string
	}{
		// A sqlite3.Error built in a test carries no driver message (its err field is
		// private), so these cases assert the mapping without a pointer. The real
		// message path is covered by TestQualifiedColumn and by the E2E test in
		// cmd/daptin/constraint_errors_real_e2e_test.go.
		{name: "sqlite unique", err: sqlite3.Error{Code: sqlite3.ErrConstraint, ExtendedCode: sqlite3.ErrConstraintUnique}, status: http.StatusConflict, title: uniqueConstraintMessage, code: uniqueConstraintCode},
		{name: "sqlite primary key", err: sqlite3.Error{Code: sqlite3.ErrConstraint, ExtendedCode: sqlite3.ErrConstraintPrimaryKey}, status: http.StatusConflict, title: uniqueConstraintMessage, code: uniqueConstraintCode},
		{name: "sqlite not null", err: sqlite3.Error{Code: sqlite3.ErrConstraint, ExtendedCode: sqlite3.ErrConstraintNotNull}, status: http.StatusUnprocessableEntity, title: requiredValueMessage, code: requiredValueCode, pointer: "/data/attributes"},
		{name: "postgres unique", err: &pq.Error{Code: postgresUniqueViolation, Column: "sku", Message: "private postgres detail"}, status: http.StatusConflict, title: uniqueConstraintMessage, code: uniqueConstraintCode, pointer: "/data/attributes/sku", private: "private postgres detail"},
		{name: "postgres not null", err: &pq.Error{Code: postgresNotNullViolation, Column: "unguarded", Message: "private postgres detail"}, status: http.StatusUnprocessableEntity, title: requiredValueMessage, code: requiredValueCode, pointer: "/data/attributes", private: "private postgres detail"},
		{name: "mysql unique", err: &mysql.MySQLError{Number: mysqlDuplicateEntry, Message: "private mysql detail: Duplicate entry 'SKU1' for key 'constraint_probe.sku'"}, status: http.StatusConflict, title: uniqueConstraintMessage, code: uniqueConstraintCode, pointer: "/data/attributes/sku", private: "private mysql detail"},
		{name: "mysql null", err: &mysql.MySQLError{Number: mysqlColumnCannotBeNull, Message: "private mysql detail: Column 'unguarded' cannot be null"}, status: http.StatusUnprocessableEntity, title: requiredValueMessage, code: requiredValueCode, pointer: "/data/attributes", private: "private mysql detail"},
		{name: "mysql generated index name", err: &mysql.MySQLError{Number: mysqlDuplicateEntry, Message: "private mysql detail: Duplicate entry 'SKU1' for key 'constraint_probe.u1a2b3c4'"}, status: http.StatusConflict, title: uniqueConstraintMessage, code: uniqueConstraintCode, private: "private mysql detail"},
		{name: "mysql missing default", err: &mysql.MySQLError{Number: mysqlNoDefaultForField, Message: "private mysql detail: Field 'unguarded' doesn't have a default value"}, status: http.StatusUnprocessableEntity, title: requiredValueMessage, code: requiredValueCode, pointer: "/data/attributes", private: "private mysql detail"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mapped := normalizeDatabaseConstraintError(fmt.Errorf("execute write: %w", test.err), []string{"sku", "unguarded", "name"})
			var httpErr api2go.HTTPError
			if !errors.As(mapped, &httpErr) {
				t.Fatalf("mapped error = %T %v, want api2go.HTTPError", mapped, mapped)
			}
			if got := httpErr.Status(); got != test.status {
				t.Fatalf("status = %d, want %d", got, test.status)
			}
			if len(httpErr.Errors) != 1 || httpErr.Errors[0].Title != test.title {
				t.Fatalf("public errors = %#v, want title %q", httpErr.Errors, test.title)
			}
			public := httpErr.Errors[0]
			if public.Code != test.code {
				t.Fatalf("code = %q, want %q", public.Code, test.code)
			}
			gotPointer := ""
			if public.Source != nil {
				gotPointer = public.Source.Pointer
			}
			if gotPointer != test.pointer {
				t.Fatalf("source pointer = %q, want %q", gotPointer, test.pointer)
			}
			if test.private != "" && strings.Contains(mapped.Error(), test.private) {
				t.Fatalf("mapped error leaked database detail: %v", mapped)
			}
			if public.Detail != "" && test.private != "" && strings.Contains(public.Detail, test.private) {
				t.Fatalf("public detail leaked database detail: %v", public.Detail)
			}
		})
	}
}

func TestNormalizeDatabaseConstraintErrorPreservesUnknownError(t *testing.T) {
	original := errors.New("database unavailable")
	if got := normalizeDatabaseConstraintError(original, nil); got != original {
		t.Fatalf("unknown error changed from %v to %v", original, got)
	}
}

func TestNormalizeDatabaseConstraintErrorIgnoresOtherSqliteConstraints(t *testing.T) {
	original := sqlite3.Error{Code: sqlite3.ErrConstraint, ExtendedCode: sqlite3.ErrConstraintForeignKey}
	if got := normalizeDatabaseConstraintError(original, nil); got != error(original) {
		t.Fatalf("foreign key error = %v, want it unchanged", got)
	}
}

func TestQualifiedColumns(t *testing.T) {
	tests := map[string][]string{
		"UNIQUE constraint failed: constraint_probe.sku":          {"sku"},
		"NOT NULL constraint failed: constraint_probe.unguarded":  {"unguarded"},
		"UNIQUE constraint failed: probe.sku, probe.name":         {"sku", "name"},
		"UNIQUE constraint failed: main.constraint_probe.sku":     {"sku"},
		"NOT NULL constraint failed: constraint_probe.`odd name`": {"odd name"},
		"FOREIGN KEY constraint failed":                           nil,
		"database is locked":                                      nil,
	}
	for message, want := range tests {
		got := qualifiedColumns(message)
		if len(got) != len(want) {
			t.Fatalf("qualifiedColumns(%q) = %v, want %v", message, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("qualifiedColumns(%q) = %v, want %v", message, got, want)
			}
		}
	}
}

func TestRequiredValueNamesTheFieldInMeta(t *testing.T) {
	// The client may not have sent the member, so the pointer stays on the object.
	mapped := normalizeDatabaseConstraintError(&pq.Error{Code: postgresNotNullViolation, Column: "unguarded"}, []string{"sku", "unguarded"})
	code, field, ok := ConstraintField(mapped)
	if !ok || code != requiredValueCode || field != "unguarded" {
		t.Fatalf("ConstraintField = %q, %q, %v; want %q, %q, true", code, field, ok, requiredValueCode, "unguarded")
	}
}

func TestCompositeConstraintHasNoPointer(t *testing.T) {
	// Probe.region was not in the PATCH; a pointer to it would name the wrong field.
	mapped := normalizeDatabaseConstraintError(
		fmt.Errorf("execute write: %w", sqlite3.Error{Code: sqlite3.ErrConstraint, ExtendedCode: sqlite3.ErrConstraintUnique}),
		[]string{"region", "sku"})
	var httpErr api2go.HTTPError
	if !errors.As(mapped, &httpErr) {
		t.Fatalf("mapped error = %T, want api2go.HTTPError", mapped)
	}
	if httpErr.Errors[0].Source != nil {
		t.Fatalf("composite pointer = %q, want none", httpErr.Errors[0].Source.Pointer)
	}
}

func TestQuotedColumn(t *testing.T) {
	tests := []struct {
		message string
		marker  string
		want    string
	}{
		{"Duplicate entry 'SKU1' for key 'constraint_probe.sku'", "for key ", "sku"},
		{"Duplicate entry 'SKU1' for key 'sku'", "for key ", "sku"},
		{"Column 'unguarded' cannot be null", "Column ", "unguarded"},
		{"Field 'unguarded' doesn't have a default value", "Field ", "unguarded"},
		{"no quotes here", "for key ", ""},
	}
	for _, test := range tests {
		if got := quotedColumn(test.message, test.marker); got != test.want {
			t.Fatalf("quotedColumn(%q, %q) = %q, want %q", test.message, test.marker, got, test.want)
		}
	}
}
