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

// probeColumns is the schema the unit tests write against. `sku` and `region`
// carry a single-column unique index, as they do in the E2E fixture.
func probeColumns(names ...string) []api2go.ColumnInfo {
	columns := make([]api2go.ColumnInfo, 0, len(names))
	for _, name := range names {
		columns = append(columns, api2go.ColumnInfo{
			Name:     name,
			IsUnique: name == "sku" || name == "region",
		})
	}
	return columns
}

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
		{name: "sqlite not null", err: sqlite3.Error{Code: sqlite3.ErrConstraint, ExtendedCode: sqlite3.ErrConstraintNotNull}, status: http.StatusUnprocessableEntity, title: requiredValueMessage, code: requiredValueCode, pointer: "/data"},
		{name: "postgres unique", err: &pq.Error{Code: postgresUniqueViolation, Column: "sku", Message: "private postgres detail"}, status: http.StatusConflict, title: uniqueConstraintMessage, code: uniqueConstraintCode, pointer: "/data/attributes/sku", private: "private postgres detail"},
		{name: "postgres not null", err: &pq.Error{Code: postgresNotNullViolation, Column: "unguarded", Message: "private postgres detail"}, status: http.StatusUnprocessableEntity, title: requiredValueMessage, code: requiredValueCode, pointer: "/data", private: "private postgres detail"},
		// A key named after a column proves nothing: it may cover other columns.
		{name: "mysql unique named after a column", err: &mysql.MySQLError{Number: mysqlDuplicateEntry, Message: "private mysql detail: Duplicate entry 'SKU1' for key 'constraint_probe.sku'"}, status: http.StatusConflict, title: uniqueConstraintMessage, code: uniqueConstraintCode, private: "private mysql detail"},
		{name: "mysql null", err: &mysql.MySQLError{Number: mysqlColumnCannotBeNull, Message: "private mysql detail: Column 'unguarded' cannot be null"}, status: http.StatusUnprocessableEntity, title: requiredValueMessage, code: requiredValueCode, pointer: "/data", private: "private mysql detail"},
		{name: "mysql generated index name", err: &mysql.MySQLError{Number: mysqlDuplicateEntry, Message: "private mysql detail: Duplicate entry 'SKU1' for key 'constraint_probe.u1a2b3c4'"}, status: http.StatusConflict, title: uniqueConstraintMessage, code: uniqueConstraintCode, private: "private mysql detail"},
		{name: "mysql missing default", err: &mysql.MySQLError{Number: mysqlNoDefaultForField, Message: "private mysql detail: Field 'unguarded' doesn't have a default value"}, status: http.StatusUnprocessableEntity, title: requiredValueMessage, code: requiredValueCode, pointer: "/data", private: "private mysql detail"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mapped := normalizeDatabaseConstraintError(fmt.Errorf("execute write: %w", test.err), probeColumns("sku", "unguarded", "name"), map[string]interface{}{"sku": "SKU1", "name": "First", "unguarded": "value"})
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
	mapped := normalizeDatabaseConstraintError(&pq.Error{Code: postgresNotNullViolation, Column: "unguarded"}, probeColumns("sku", "unguarded"))
	code, field, ok := ConstraintField(mapped)
	if !ok || code != requiredValueCode || field != "unguarded" {
		t.Fatalf("ConstraintField = %q, %q, %v; want %q, %q, true", code, field, ok, requiredValueCode, "unguarded")
	}
}

func TestCompositeConstraintHasNoPointer(t *testing.T) {
	// Probe.region was not in the PATCH; a pointer to it would name the wrong field.
	mapped := normalizeDatabaseConstraintError(
		fmt.Errorf("execute write: %w", sqlite3.Error{Code: sqlite3.ErrConstraint, ExtendedCode: sqlite3.ErrConstraintUnique}),
		probeColumns("region", "sku"))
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

func TestRequiredValuePointerNeedsAttributes(t *testing.T) {
	// A request without `attributes` has no /data/attributes member, so a pointer
	// to it does not resolve. /data is always in the document.
	noDocument := normalizeDatabaseConstraintError(&pq.Error{Code: postgresNotNullViolation, Column: "unguarded"}, probeColumns("sku", "unguarded"))
	var httpErr api2go.HTTPError
	if !errors.As(noDocument, &httpErr) {
		t.Fatalf("mapped error = %T, want api2go.HTTPError", noDocument)
	}
	if httpErr.Errors[0].Source == nil || httpErr.Errors[0].Source.Pointer != "/data" {
		t.Fatalf("pointer without a document = %#v, want /data", httpErr.Errors[0].Source)
	}

	// A submitted model cannot say whether the client sent `attributes`: its
	// attribute list always holds __type. So the pointer stays on /data, which
	// is in the document either way.
	withDocument := normalizeDatabaseConstraintError(&pq.Error{Code: postgresNotNullViolation, Column: "unguarded"}, probeColumns("sku", "unguarded"), map[string]interface{}{"name": "First", "__type": "constraint_probe"})
	if !errors.As(withDocument, &httpErr) {
		t.Fatalf("mapped error = %T, want api2go.HTTPError", withDocument)
	}
	if httpErr.Errors[0].Source == nil || httpErr.Errors[0].Source.Pointer != "/data" {
		t.Fatalf("pointer with a document = %#v, want /data", httpErr.Errors[0].Source)
	}
}

func TestMysqlKeyNamedAfterPlainColumnHasNoPointer(t *testing.T) {
	// MySQL names the index, not the column. `nickname` is a column of the table
	// but carries no index, so a key called `nickname` need not cover it.
	mapped := normalizeDatabaseConstraintError(
		&mysql.MySQLError{Number: mysqlDuplicateEntry, Message: "Duplicate entry 'x' for key 'constraint_probe.nickname'"},
		probeColumns("sku", "nickname"))
	var httpErr api2go.HTTPError
	if !errors.As(mapped, &httpErr) {
		t.Fatalf("mapped error = %T, want api2go.HTTPError", mapped)
	}
	if httpErr.Errors[0].Source != nil {
		t.Fatalf("pointer = %q, want none for a key that is only a column name", httpErr.Errors[0].Source.Pointer)
	}
	if _, field, _ := ConstraintField(mapped); field != "" {
		t.Fatalf("field = %q, want none", field)
	}
}

func TestMysqlKeyNamedAfterIndexedColumnKeepsPointer(t *testing.T) {
	// The review of #355 is right: a key named after an indexed column proves
	// nothing, because the index can cover other columns too. The status and the
	// code stay; the field does not.
	mapped := normalizeDatabaseConstraintError(
		&mysql.MySQLError{Number: mysqlDuplicateEntry, Message: "Duplicate entry 'SKU1' for key 'constraint_probe.sku'"},
		probeColumns("sku", "unguarded"))
	var httpErr api2go.HTTPError
	if !errors.As(mapped, &httpErr) {
		t.Fatalf("mapped error = %T, want api2go.HTTPError", mapped)
	}
	if got := httpErr.Status(); got != http.StatusConflict {
		t.Fatalf("status = %d, want 409", got)
	}
	if code := httpErr.Errors[0].Code; code != uniqueConstraintCode {
		t.Fatalf("code = %q, want %q", code, uniqueConstraintCode)
	}
	if httpErr.Errors[0].Source != nil {
		t.Fatalf("pointer = %q, want none: the key name does not prove the column", httpErr.Errors[0].Source.Pointer)
	}
	if _, field, ok := ConstraintField(mapped); !ok || field != "" {
		t.Fatalf("ConstraintField field = %q, want none", field)
	}
}

func TestMysqlGeneratedKeyResolvesToOneColumn(t *testing.T) {
	generated := compositeIndexName("probe", []string{"sku"})
	mapped := normalizeDatabaseConstraintError(
		&mysql.MySQLError{Number: mysqlDuplicateEntry, Message: "Duplicate entry 'SKU1' for key 'probe." + generated + "'"},
		probeColumns("sku", "unguarded", "name"))
	var httpErr api2go.HTTPError
	if !errors.As(mapped, &httpErr) {
		t.Fatalf("mapped error = %T, want api2go.HTTPError", mapped)
	}
	if httpErr.Errors[0].Source == nil || httpErr.Errors[0].Source.Pointer != "/data/attributes/sku" {
		t.Fatalf("pointer = %#v, want /data/attributes/sku", httpErr.Errors[0].Source)
	}
}

func TestMysqlCompositeKeyNamesNoField(t *testing.T) {
	composite := compositeIndexName("probe", []string{"sku", "region"})
	mapped := normalizeDatabaseConstraintError(
		&mysql.MySQLError{Number: mysqlDuplicateEntry, Message: "Duplicate entry 'SKU1-EU' for key 'probe." + composite + "'"},
		probeColumns("sku", "region", "name"))
	var httpErr api2go.HTTPError
	if !errors.As(mapped, &httpErr) {
		t.Fatalf("mapped error = %T, want api2go.HTTPError", mapped)
	}
	if httpErr.Errors[0].Source != nil {
		t.Fatalf("pointer = %q, want none for a composite key", httpErr.Errors[0].Source.Pointer)
	}
	if code, field, ok := ConstraintField(mapped); !ok || code != uniqueConstraintCode || field != "" {
		t.Fatalf("ConstraintField = %q, %q, %v; want the code and no field", code, field, ok)
	}
}

func TestMysqlKeyIsResolvedAgainstTheUniqueColumnsOnly(t *testing.T) {
	// `region` carries an ordinary index, which cannot raise a duplicate-key
	// error, so a generated name for it is not a unique finding.
	onlyIndexed := []api2go.ColumnInfo{{Name: "sku", IsUnique: true}, {Name: "region", IsIndexed: true}}
	if got := mysqlKeyColumn(&mysql.MySQLError{Number: mysqlDuplicateEntry, Message: "Duplicate entry 'x' for key 'probe." + compositeIndexName("probe", []string{"region"}) + "'"}, onlyIndexed); got != "" {
		t.Fatalf("mysqlKeyColumn = %q, want none for a column with only an ordinary index", got)
	}
	if got := mysqlKeyColumn(&mysql.MySQLError{Number: mysqlDuplicateEntry, Message: "Duplicate entry 'x' for key 'probe." + compositeIndexName("probe", []string{"sku"}) + "'"}, onlyIndexed); got != "sku" {
		t.Fatalf("mysqlKeyColumn = %q, want sku", got)
	}
}
