package server

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/artpar/api2go/v2"
	"github.com/artpar/api2go/v2/jsonapi"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/columns"
	"github.com/daptin/daptin/server/fsm"
	"github.com/daptin/daptin/server/resource"
	"github.com/daptin/daptin/server/rootpojo"
	"github.com/daptin/daptin/server/table_info"
	"github.com/daptin/daptin/server/task"
	"github.com/gin-gonic/gin"
	"github.com/gobuffalo/flect"
)

const maxSQLIdentifierBytes = 63

var (
	sqlIdentifierPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	sqlFloatPattern      = regexp.MustCompile(`^[+-]?(\d+(\.\d*)?|\.\d+)([eE][+-]?\d+)?$`)
)

// SchemaDocument is a named YAML or JSON schema payload validated by the shared
// Daptin schema compiler.
type SchemaDocument struct {
	Name string
	Body []byte
}

// ValidateSchemaDocuments parses, merges, expands, and validates one or more
// schema documents against Daptin's built-in system model and optional existing
// tables without touching any database or HTTP listener.
func ValidateSchemaDocuments(docs []SchemaDocument, existingTables []table_info.TableInfo) error {
	config := baseCmsConfig()
	for _, doc := range docs {
		parsed, err := parseSchemaDocument(doc.Name, doc.Body)
		if err != nil {
			return err
		}
		config.Tables = append(config.Tables, parsed.Tables...)
		config.AddRelations(parsed.Relations...)
		config.Imports = append(config.Imports, parsed.Imports...)
		config.Streams = append(config.Streams, parsed.Streams...)
		config.Tasks = append(config.Tasks, parsed.Tasks...)
		config.Actions = append(config.Actions, parsed.Actions...)
		config.StateMachineDescriptions = append(config.StateMachineDescriptions, parsed.StateMachineDescriptions...)
		config.ExchangeContracts = append(config.ExchangeContracts, parsed.ExchangeContracts...)
		if parsed.EnableGraphQL {
			config.EnableGraphQL = true
		}
	}
	config.Tables = MergeTables(existingTables, config.Tables)
	return CompileAndValidateSchema(&config)
}

// ValidateSchemaFolder loads every schema_*.* file in schemaFolder through the
// server loader and runs full schema compilation and route validation without
// opening a database or network listener.
func ValidateSchemaFolder(schemaFolder string) error {
	if strings.TrimSpace(schemaFolder) == "" {
		schemaFolder = "."
	}
	info, err := os.Stat(schemaFolder)
	if err != nil {
		return fmt.Errorf("schema folder %q: %w", schemaFolder, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("schema folder %q is not a directory", schemaFolder)
	}
	config, errs := loadConfigFilesFromDirs(schemaFolder)
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	config.Tables = MergeTables(nil, config.Tables)
	return CompileAndValidateSchema(&config)
}

// CompileAndValidateSchema deep-copies config, runs Daptin's in-memory graph
// expansion (relations, audit tables, translation tables), validates column
// defaults, enums, foreign keys, composite keys/indexes, actions, state
// machines, event handlers, streams, and compiles the full JSON:API route graph
// on a disposable Gin engine. It never mutates config.
func CompileAndValidateSchema(config *resource.CmsConfig) error {
	if config == nil {
		return fmt.Errorf("schema configuration is nil")
	}

	compiled := cloneCmsConfig(config)

	for i := range compiled.Tables {
		tableName := strings.TrimSpace(compiled.Tables[i].TableName)
		compiled.Tables[i].TableName = tableName
		if len(tableName) < 2 || !isValidSQLIdentifier(tableName) {
			return fmt.Errorf("table %q has an invalid SQL table name", tableName)
		}
	}

	compiled.Tables = MergeTables(nil, compiled.Tables)

	knownTables := make(map[string]table_info.TableInfo, len(compiled.Tables))
	expectedTables := make(map[string]bool, len(compiled.Tables)*2)
	for i := range compiled.Tables {
		table := &compiled.Tables[i]
		for j := range table.Columns {
			col := &table.Columns[j]
			normalizeCompiledColumn(col)
			if !isValidSQLIdentifier(col.ColumnName) {
				return fmt.Errorf("table %s column %q has an invalid SQL column name", table.TableName, col.ColumnName)
			}
		}
		knownTables[table.TableName] = *table
		expectedTables[table.TableName] = true
		if table.IsStateTrackingEnabled {
			expectedTables[table.TableName+"_state"] = true
			expectedTables[table.TableName+"_state_audit"] = true
		}
		if table.IsAuditEnabled {
			expectedTables[table.TableName+"_audit"] = true
		}
		if table.TranslationsEnabled {
			expectedTables[table.TableName+"_i18n"] = true
		}
	}

	standardColSet := make(map[string]bool, len(resource.StandardColumns))
	for _, col := range resource.StandardColumns {
		standardColSet[col.ColumnName] = true
	}

	for i := range compiled.Relations {
		if err := validatePreExpansionRelation(compiled.Relations[i], true, knownTables, expectedTables, standardColSet); err != nil {
			return err
		}
	}
	for _, table := range compiled.Tables {
		for _, rel := range table.Relations {
			if err := validatePreExpansionRelation(rel, false, knownTables, expectedTables, standardColSet); err != nil {
				return err
			}
		}
	}

	resource.CheckRelations(&compiled)
	resource.CheckAuditTables(&compiled)
	resource.CheckTranslationTables(&compiled)

	// Synchronize each table's effective Relations slice from compiled.Relations
	// to match resource.CreateRelations so route compilation sees the exact set
	// AddResourcesToApi2Go will mount.
	for i, table := range compiled.Tables {
		relations := make([]api2go.TableRelation, 0)
		for _, rel := range compiled.Relations {
			if rel.GetSubject() == table.TableName || rel.GetObject() == table.TableName {
				relations = append(relations, rel)
			}
		}
		compiled.Tables[i].Relations = relations
	}

	compiledTables := make(map[string]table_info.TableInfo, len(compiled.Tables))
	compiledTableColumns := make(map[string]map[string]api2go.ColumnInfo, len(compiled.Tables))
	for i := range compiled.Tables {
		table := &compiled.Tables[i]
		cols := make(map[string]api2go.ColumnInfo, len(resource.StandardColumns)+len(table.Columns))
		for _, stdCol := range resource.StandardColumns {
			cols[stdCol.ColumnName] = stdCol
		}
		for j := range table.Columns {
			normalizeCompiledColumn(&table.Columns[j])
			if table.Columns[j].ColumnName != "" {
				cols[table.Columns[j].ColumnName] = table.Columns[j]
			}
		}
		compiledTables[table.TableName] = *table
		compiledTableColumns[table.TableName] = cols
	}

	for _, table := range compiled.Tables {
		tableCols := compiledTableColumns[table.TableName]
		for _, col := range table.Columns {
			if !isValidSQLIdentifier(col.ColumnName) {
				return fmt.Errorf("table %s column %q has an invalid SQL column name", table.TableName, col.ColumnName)
			}
			if err := validateColumnDefaultValue(table.TableName, col); err != nil {
				return err
			}
			if strings.EqualFold(col.ColumnType, "enum") {
				if err := validateEnumColumn("table "+table.TableName, col, true); err != nil {
					return err
				}
			}
			if col.IsForeignKey && col.ForeignKeyData.DataSource == "self" {
				targetCols, ok := compiledTableColumns[col.ForeignKeyData.Namespace]
				if !ok {
					return fmt.Errorf("table %s column %s: foreign key references unknown table %q", table.TableName, col.ColumnName, col.ForeignKeyData.Namespace)
				}
				if col.ForeignKeyData.KeyName == "" {
					return fmt.Errorf("table %s column %s: foreign key KeyName is required", table.TableName, col.ColumnName)
				}
				if _, ok := targetCols[col.ForeignKeyData.KeyName]; !ok {
					return fmt.Errorf("table %s column %s: foreign key references unknown column %s.%s", table.TableName, col.ColumnName, col.ForeignKeyData.Namespace, col.ForeignKeyData.KeyName)
				}
			}
		}

		for idx, compositeKey := range table.CompositeKeys {
			if len(compositeKey) == 0 {
				return fmt.Errorf("table %s CompositeKeys[%d] must contain at least one column", table.TableName, idx)
			}
			for _, colName := range compositeKey {
				if _, ok := tableCols[colName]; !ok {
					return fmt.Errorf("table %s CompositeKeys[%d] references unknown column %q", table.TableName, idx, colName)
				}
			}
		}

		for idx, compositeIndex := range table.CompositeIndexes {
			if len(compositeIndex) < 2 {
				return fmt.Errorf("table %s CompositeIndexes[%d] requires at least 2 columns, got %d", table.TableName, idx, len(compositeIndex))
			}
			for _, colName := range compositeIndex {
				if _, ok := tableCols[colName]; !ok {
					return fmt.Errorf("table %s CompositeIndexes[%d] references unknown column %q", table.TableName, idx, colName)
				}
			}
		}

		if err := validateSchemaEventHandlers(table); err != nil {
			return err
		}
		for idx, handler := range table.EventHandlers {
			if handler.Handler == "action.execute" {
				entityName, _ := handler.Attributes["EntityName"].(string)
				entityName = strings.TrimSpace(entityName)
				if _, ok := compiledTables[entityName]; !ok {
					return fmt.Errorf("table %s EventHandlers[%d] action.execute references unknown EntityName %q", table.TableName, idx, entityName)
				}
			}
		}

		for _, smd := range table.StateMachines {
			if err := validateStateMachineDescription(smd); err != nil {
				return fmt.Errorf("table %s: %w", table.TableName, err)
			}
		}
	}

	for idx, action := range compiled.Actions {
		if err := validateSchemaAction(idx, action, compiledTables); err != nil {
			return err
		}
	}

	for _, smd := range compiled.StateMachineDescriptions {
		if err := validateStateMachineDescription(smd); err != nil {
			return err
		}
	}

	for idx, stream := range compiled.Streams {
		streamName := strings.TrimSpace(stream.StreamName)
		if streamName == "" || strings.ContainsAny(streamName, "/:* \t\r\n") {
			return fmt.Errorf("Streams[%d] has invalid StreamName %q", idx, stream.StreamName)
		}
		rootEntity := strings.TrimSpace(stream.RootEntityName)
		if rootEntity == "" {
			return fmt.Errorf("stream %s requires a non-empty RootEntityName", streamName)
		}
		if _, ok := compiledTables[rootEntity]; !ok {
			return fmt.Errorf("stream %s references unknown RootEntityName %q", streamName, rootEntity)
		}
	}

	if err := compileAndValidateRouteGraph(&compiled); err != nil {
		return err
	}

	return nil
}

func normalizeCompiledColumn(col *api2go.ColumnInfo) {
	col.Name = strings.TrimSpace(col.Name)
	col.ColumnName = strings.TrimSpace(col.ColumnName)
	if col.ColumnName == "" && col.Name != "" {
		col.ColumnName = flect.Underscore(col.Name)
	}
	if col.Name == "" && col.ColumnName != "" {
		col.Name = col.ColumnName
	}
}

func isValidSQLIdentifier(name string) bool {
	if len(name) == 0 || len(name) > maxSQLIdentifierBytes {
		return false
	}
	return sqlIdentifierPattern.MatchString(name)
}

func validatePreExpansionRelation(
	rel api2go.TableRelation,
	fromConfig bool,
	knownTables map[string]table_info.TableInfo,
	expectedTables map[string]bool,
	standardColSet map[string]bool,
) error {
	relType := strings.TrimSpace(rel.Relation)
	switch relType {
	case "belongs_to", "has_one", "has_many", "has_many_and_belongs_to_many":
	default:
		return fmt.Errorf("relation %s -> %s has unsupported Relation type %q", rel.Subject, rel.Object, rel.Relation)
	}

	if rel.Subject == "" || !expectedTables[rel.Subject] {
		return fmt.Errorf("relation %s %s %s references unknown Subject table %q", rel.Subject, relType, rel.Object, rel.Subject)
	}
	if rel.Object == "" || !expectedTables[rel.Object] {
		return fmt.Errorf("relation %s %s %s references unknown Object table %q", rel.Subject, relType, rel.Object, rel.Object)
	}

	subjectName := rel.SubjectName
	if subjectName == "" {
		subjectName = rel.Subject + "_id"
	}
	objectName := rel.ObjectName
	if objectName == "" {
		objectName = rel.Object + "_id"
	}

	if !isValidSQLIdentifier(subjectName) {
		return fmt.Errorf("relation %s %s %s has invalid SubjectName %q", rel.Subject, relType, rel.Object, subjectName)
	}
	if !isValidSQLIdentifier(objectName) {
		return fmt.Errorf("relation %s %s %s has invalid ObjectName %q", rel.Subject, relType, rel.Object, objectName)
	}

	if relType == "has_many" || relType == "has_many_and_belongs_to_many" {
		joinTableName := rel.Subject + "_" + subjectName + "_has_" + rel.Object + "_" + objectName
		isDefaultPersistedUsergroup := !fromConfig &&
			relType == "has_many" &&
			rel.Object == "usergroup" &&
			subjectName == rel.Subject+"_id" &&
			objectName == "usergroup_id"
		if !isDefaultPersistedUsergroup && len(joinTableName) > maxSQLIdentifierBytes {
			return fmt.Errorf("relation %s %s %s produces join table %q exceeding %d-byte SQL identifier limit (%d bytes)", rel.Subject, relType, rel.Object, joinTableName, maxSQLIdentifierBytes, len(joinTableName))
		}
		if !isDefaultPersistedUsergroup && !isValidSQLIdentifier(joinTableName) {
			return fmt.Errorf("relation %s %s %s produces invalid join table name %q", rel.Subject, relType, rel.Object, joinTableName)
		}
	}

	if relType == "belongs_to" || relType == "has_one" {
		if standardColSet[objectName] {
			return fmt.Errorf("relation %s %s %s ObjectName %q collides with standard column on table %s", rel.Subject, relType, rel.Object, objectName, rel.Subject)
		}
		if subjectTable, ok := knownTables[rel.Subject]; ok {
			for _, col := range subjectTable.Columns {
				colName := col.ColumnName
				if colName == "" {
					colName = flect.Underscore(strings.TrimSpace(col.Name))
				}
				if colName == objectName && !col.IsForeignKey {
					return fmt.Errorf("relation %s %s %s ObjectName %q collides with existing non-FK column on table %s", rel.Subject, relType, rel.Object, objectName, rel.Subject)
				}
			}
		}
	}

	return nil
}

func validateColumnDefaultValue(tableName string, col api2go.ColumnInfo) error {
	if col.DefaultValue == "" {
		return nil
	}
	if strings.ContainsAny(col.DefaultValue, ";\r\n") {
		return fmt.Errorf("table %s column %s: DefaultValue %q contains forbidden characters", tableName, col.ColumnName, col.DefaultValue)
	}
	trimmed := strings.TrimSpace(col.DefaultValue)
	if trimmed == "" {
		return fmt.Errorf("table %s column %s: DefaultValue cannot be blank whitespace", tableName, col.ColumnName)
	}
	if !hasBalancedSingleQuotes(trimmed) {
		return fmt.Errorf("table %s column %s: DefaultValue %q has unbalanced quotes", tableName, col.ColumnName, col.DefaultValue)
	}
	if strings.EqualFold(trimmed, "null") {
		if !col.IsNullable {
			return fmt.Errorf("table %s column %s: DefaultValue NULL is not valid on a non-nullable column", tableName, col.ColumnName)
		}
		return nil
	}

	effectiveDataType := strings.TrimSpace(col.DataType)
	if strings.EqualFold(col.ColumnType, "truefalse") {
		effectiveDataType = "bool"
	} else if effectiveDataType == "" {
		effectiveDataType = "varchar(100)"
	}

	if strings.EqualFold(col.ColumnType, "enum") {
		if _, ok := unquoteSQLStringLiteral(trimmed); !ok {
			return fmt.Errorf("table %s column %s: DefaultValue %q for enum column must be a single-quoted SQL string literal", tableName, col.ColumnName, col.DefaultValue)
		}
		return nil
	}

	switch classifySQLDataType(effectiveDataType) {
	case sqlTypeBool:
		switch strings.ToLower(trimmed) {
		case "true", "false", "0", "1":
			return nil
		default:
			return fmt.Errorf("table %s column %s: DefaultValue %q is not a valid boolean literal for %s (expected true, false, 0, or 1)", tableName, col.ColumnName, col.DefaultValue, effectiveDataType)
		}
	case sqlTypeInt:
		if _, err := strconv.ParseInt(trimmed, 10, 64); err != nil {
			return fmt.Errorf("table %s column %s: DefaultValue %q is not a valid integer literal for %s", tableName, col.ColumnName, col.DefaultValue, effectiveDataType)
		}
		return nil
	case sqlTypeFloat:
		if !sqlFloatPattern.MatchString(trimmed) {
			return fmt.Errorf("table %s column %s: DefaultValue %q is not a valid numeric literal for %s", tableName, col.ColumnName, col.DefaultValue, effectiveDataType)
		}
		return nil
	case sqlTypeDateTime:
		switch strings.ToLower(trimmed) {
		case "current_timestamp", "current_timestamp()", "current_date", "current_date()", "current_time", "current_time()", "now()":
			return nil
		}
		if _, ok := unquoteSQLStringLiteral(trimmed); ok {
			return nil
		}
		return fmt.Errorf("table %s column %s: DefaultValue %q is not a valid date/time default for %s", tableName, col.ColumnName, col.DefaultValue, effectiveDataType)
	case sqlTypeString:
		if _, ok := unquoteSQLStringLiteral(trimmed); !ok {
			return fmt.Errorf("table %s column %s: DefaultValue %q for %s must be a single-quoted SQL string literal", tableName, col.ColumnName, col.DefaultValue, effectiveDataType)
		}
		return nil
	default:
		return nil
	}
}

type sqlTypeKind int

const (
	sqlTypeOther sqlTypeKind = iota
	sqlTypeString
	sqlTypeInt
	sqlTypeFloat
	sqlTypeBool
	sqlTypeDateTime
)

func classifySQLDataType(dataType string) sqlTypeKind {
	lower := strings.ToLower(strings.TrimSpace(dataType))
	if lower == "tinyint(1)" {
		return sqlTypeBool
	}
	base := lower
	if idx := strings.IndexByte(base, '('); idx >= 0 {
		base = strings.TrimSpace(base[:idx])
	}
	switch base {
	case "bool", "boolean":
		return sqlTypeBool
	case "int", "integer", "int2", "int4", "int8", "bigint", "smallint", "tinyint", "mediumint", "serial", "bigserial", "smallserial":
		return sqlTypeInt
	case "float", "float4", "float8", "double", "double precision", "real", "numeric", "decimal":
		return sqlTypeFloat
	case "timestamp", "timestamptz", "timestamp with time zone", "timestamp without time zone",
		"datetime", "date", "time", "timetz", "time with time zone", "time without time zone":
		return sqlTypeDateTime
	case "varchar", "char", "character", "character varying", "nvarchar", "nchar",
		"text", "tinytext", "mediumtext", "longtext", "clob", "json", "jsonb", "uuid", "enum", "string":
		return sqlTypeString
	default:
		// Handle prefixed/suffixed variants such as "unsigned int" or "varchar varying".
		fields := strings.Fields(base)
		if len(fields) > 0 {
			switch fields[0] {
			case "varchar", "char", "character", "text", "json", "jsonb", "enum":
				return sqlTypeString
			case "timestamp", "datetime", "date", "time":
				return sqlTypeDateTime
			case "int", "integer", "bigint", "smallint", "tinyint", "mediumint":
				return sqlTypeInt
			case "float", "double", "real", "numeric", "decimal":
				return sqlTypeFloat
			case "bool", "boolean":
				return sqlTypeBool
			}
		}
		return sqlTypeOther
	}
}

func hasBalancedSingleQuotes(s string) bool {
	inQuote := false
	for i := 0; i < len(s); i++ {
		if s[i] == '\'' {
			if inQuote && i+1 < len(s) && s[i+1] == '\'' {
				i++
				continue
			}
			inQuote = !inQuote
		}
	}
	return !inQuote
}

func unquoteSQLStringLiteral(s string) (string, bool) {
	candidate := strings.TrimSpace(s)
	if strings.HasPrefix(candidate, "(") && strings.HasSuffix(candidate, ")") {
		inner := strings.TrimSpace(candidate[1 : len(candidate)-1])
		if strings.HasPrefix(inner, "'") && strings.HasSuffix(inner, "'") {
			candidate = inner
		}
	}
	if len(candidate) < 2 || candidate[0] != '\'' || candidate[len(candidate)-1] != '\'' {
		return "", false
	}
	var b strings.Builder
	for i := 1; i < len(candidate)-1; i++ {
		if candidate[i] == '\'' {
			if i+1 < len(candidate)-1 && candidate[i+1] == '\'' {
				b.WriteByte('\'')
				i++
				continue
			}
			// Unescaped single quote inside literal means multiple tokens (e.g. 'a' OR 'b').
			return "", false
		}
		b.WriteByte(candidate[i])
	}
	return b.String(), true
}

func validateEnumColumn(scope string, col api2go.ColumnInfo, requireSQLQuotedDefault bool) error {
	colName := col.ColumnName
	if colName == "" {
		colName = col.Name
	}
	if len(col.Options) == 0 {
		return fmt.Errorf("%s column %s: enum column must define non-empty Options", scope, colName)
	}
	seen := make(map[string]bool, len(col.Options))
	for i, opt := range col.Options {
		valStr, ok := opt.Value.(string)
		if !ok || strings.TrimSpace(valStr) == "" {
			return fmt.Errorf("%s column %s: enum Options[%d] must be an object with a non-empty string Value", scope, colName, i)
		}
		if valStr != strings.ToLower(valStr) {
			return fmt.Errorf("%s column %s: enum Options[%d] Value %q must be lowercase", scope, colName, i, valStr)
		}
		if seen[valStr] {
			return fmt.Errorf("%s column %s: duplicate enum option Value %q", scope, colName, valStr)
		}
		seen[valStr] = true
	}

	if col.DefaultValue != "" {
		trimmed := strings.TrimSpace(col.DefaultValue)
		if strings.EqualFold(trimmed, "null") && col.IsNullable {
			return nil
		}
		val := trimmed
		if unquoted, ok := unquoteSQLStringLiteral(trimmed); ok {
			val = unquoted
		} else if requireSQLQuotedDefault {
			return fmt.Errorf("%s column %s: DefaultValue %q for enum column must be a single-quoted SQL string literal", scope, colName, col.DefaultValue)
		}
		if !seen[val] {
			return fmt.Errorf("%s column %s: DefaultValue %q is not a declared enum option", scope, colName, col.DefaultValue)
		}
	}
	return nil
}

func validateSchemaAction(idx int, action actionresponse.Action, compiledTables map[string]table_info.TableInfo) error {
	name := strings.TrimSpace(action.Name)
	if name == "" {
		return fmt.Errorf("Actions[%d] has empty Name", idx)
	}
	onType := strings.TrimSpace(action.OnType)
	if onType == "" {
		return fmt.Errorf("action %s requires a non-empty OnType", name)
	}
	if _, ok := compiledTables[onType]; !ok {
		return fmt.Errorf("action %s references unknown OnType table %q", name, onType)
	}

	for _, field := range action.InFields {
		if strings.EqualFold(field.ColumnType, "enum") {
			if err := validateEnumColumn("action "+name, field, false); err != nil {
				return err
			}
		}
	}

	for outIdx, outcome := range action.OutFields {
		switch outcome.Method {
		case "POST", "GET", "GET_BY_ID", "PATCH", "DELETE":
			target := strings.TrimSpace(outcome.Type)
			if target == "" {
				return fmt.Errorf("action %s.%s OutFields[%d] (%s) requires a non-empty Type", onType, name, outIdx, outcome.Method)
			}
			if !isDynamicActionTarget(target) {
				if _, ok := compiledTables[target]; !ok {
					return fmt.Errorf("action %s.%s OutFields[%d] (%s) references unknown target table %q", onType, name, outIdx, outcome.Method, target)
				}
			}
		}
	}

	return nil
}

func isDynamicActionTarget(target string) bool {
	return strings.HasPrefix(target, "~") ||
		strings.HasPrefix(target, "$") ||
		strings.HasPrefix(target, "!") ||
		strings.Contains(target, "{{")
}

func validateStateMachineDescription(smd fsm.LoopbookFsmDescription) error {
	name := strings.TrimSpace(smd.Name)
	if name == "" {
		return fmt.Errorf("StateMachineDescription requires a non-empty Name")
	}
	initialState := strings.TrimSpace(smd.InitialState)
	if initialState == "" {
		return fmt.Errorf("StateMachineDescription %q requires a non-empty InitialState", name)
	}
	if len(smd.Events) == 0 {
		return fmt.Errorf("StateMachineDescription %q must define at least one event", name)
	}
	initialFound := false
	for idx, ev := range smd.Events {
		if strings.TrimSpace(ev.Name) == "" {
			return fmt.Errorf("StateMachineDescription %q Events[%d] requires a non-empty Name", name, idx)
		}
		if len(ev.Src) == 0 {
			return fmt.Errorf("StateMachineDescription %q Events[%d] (%s) requires at least one Src state", name, idx, ev.Name)
		}
		for srcIdx, src := range ev.Src {
			if strings.TrimSpace(src) == "" {
				return fmt.Errorf("StateMachineDescription %q Events[%d] (%s) Src[%d] cannot be empty", name, idx, ev.Name, srcIdx)
			}
			if src == initialState {
				initialFound = true
			}
		}
		if strings.TrimSpace(ev.Dst) == "" {
			return fmt.Errorf("StateMachineDescription %q Events[%d] (%s) requires a non-empty Dst state", name, idx, ev.Name)
		}
	}
	if !initialFound {
		return fmt.Errorf("StateMachineDescription %q InitialState %q is not present in any event Src", name, initialState)
	}
	return nil
}

type compiledRouteKey struct {
	method string
	path   string
}

type compiledRouteOwner struct {
	source       string
	relationship string
}

func (o compiledRouteOwner) describe() string {
	if o.relationship != "" {
		return fmt.Sprintf("%s (relationship %q)", o.source, o.relationship)
	}
	return o.source
}

func compileAndValidateRouteGraph(compiled *resource.CmsConfig) error {
	router := gin.New()
	registered := make(map[compiledRouteKey]compiledRouteOwner)

	for _, table := range compiled.Tables {
		if table.IsJoinTable || resource.EndsWithCheck(table.TableName, "_audit") {
			continue
		}
		baseURL := "/api/" + table.TableName
		source := "table " + table.TableName
		baseRoutes := []compiledRouteKey{
			{method: "OPTIONS", path: baseURL},
			{method: "GET", path: baseURL},
			{method: "POST", path: baseURL},
			{method: "OPTIONS", path: baseURL + "/:id"},
			{method: "GET", path: baseURL + "/:id"},
			{method: "PATCH", path: baseURL + "/:id"},
			{method: "DELETE", path: baseURL + "/:id"},
		}
		for _, r := range baseRoutes {
			if err := registerCompiledRoute(router, registered, r.method, r.path, source, ""); err != nil {
				return err
			}
		}

		model := api2go.NewApi2GoModel(table.TableName, table.Columns, int64(table.DefaultPermission), table.Relations)
		for _, ref := range model.GetReferences() {
			if strings.TrimSpace(ref.Name) == "" {
				return fmt.Errorf("table %s has a relationship with an empty name", table.TableName)
			}
			relPath := baseURL + "/:id/relationships/" + ref.Name
			linkedPath := baseURL + "/:id/" + ref.Name
			relRoutes := []compiledRouteKey{
				{method: "GET", path: relPath},
				{method: "GET", path: linkedPath},
				{method: "PATCH", path: relPath},
			}
			if ref.Name == jsonapi.Pluralize(ref.Name) {
				relRoutes = append(relRoutes,
					compiledRouteKey{method: "POST", path: relPath},
					compiledRouteKey{method: "DELETE", path: relPath},
				)
			}
			for _, r := range relRoutes {
				if err := registerCompiledRoute(router, registered, r.method, r.path, source, ref.Name); err != nil {
					return err
				}
			}
		}
	}

	for _, stream := range compiled.Streams {
		baseURL := "/api/" + stream.StreamName
		source := "stream " + stream.StreamName
		streamRoutes := []compiledRouteKey{
			{method: "OPTIONS", path: baseURL},
			{method: "GET", path: baseURL},
			{method: "POST", path: baseURL},
			{method: "OPTIONS", path: baseURL + "/:id"},
			{method: "GET", path: baseURL + "/:id"},
			{method: "PATCH", path: baseURL + "/:id"},
			{method: "DELETE", path: baseURL + "/:id"},
		}
		for _, r := range streamRoutes {
			if err := registerCompiledRoute(router, registered, r.method, r.path, source, ""); err != nil {
				return err
			}
		}
	}

	return nil
}

func registerCompiledRoute(
	router *gin.Engine,
	registered map[compiledRouteKey]compiledRouteOwner,
	method string,
	path string,
	source string,
	relationship string,
) error {
	key := compiledRouteKey{method: method, path: path}
	if prev, exists := registered[key]; exists {
		if relationship != "" {
			return fmt.Errorf("route conflict on %s for relationship %q: %s %s already registered by %s", source, relationship, method, path, prev.describe())
		}
		return fmt.Errorf("route conflict on %s: %s %s already registered by %s", source, method, path, prev.describe())
	}
	if err := checkGinRoute(router, method, path); err != nil {
		if relationship != "" {
			return fmt.Errorf("route conflict on %s for relationship %q at %s %s: %w", source, relationship, method, path, err)
		}
		return fmt.Errorf("route conflict on %s at %s %s: %w", source, method, path, err)
	}
	registered[key] = compiledRouteOwner{source: source, relationship: relationship}
	return nil
}

func checkGinRoute(router *gin.Engine, method, path string) (err error) {
	defer func() {
		if cause := recover(); cause != nil {
			err = fmt.Errorf("%v", cause)
		}
	}()
	router.Handle(method, path, func(*gin.Context) {})
	return nil
}

func cloneCmsConfig(src *resource.CmsConfig) resource.CmsConfig {
	dst := resource.CmsConfig{
		EnableGraphQL: src.EnableGraphQL,
		Hostname:      src.Hostname,
	}

	if src.Tables != nil {
		dst.Tables = make([]table_info.TableInfo, len(src.Tables))
		for i, t := range src.Tables {
			dst.Tables[i] = cloneTableInfo(t)
		}
	}
	if src.Relations != nil {
		dst.Relations = make([]api2go.TableRelation, len(src.Relations))
		for i, r := range src.Relations {
			dst.Relations[i] = cloneTableRelation(r)
		}
	}
	if src.Imports != nil {
		dst.Imports = append([]rootpojo.DataFileImport(nil), src.Imports...)
	}
	if src.StateMachineDescriptions != nil {
		dst.StateMachineDescriptions = make([]fsm.LoopbookFsmDescription, len(src.StateMachineDescriptions))
		for i, smd := range src.StateMachineDescriptions {
			dst.StateMachineDescriptions[i] = cloneSMD(smd)
		}
	}
	if src.Actions != nil {
		dst.Actions = make([]actionresponse.Action, len(src.Actions))
		for i, a := range src.Actions {
			dst.Actions[i] = cloneAction(a)
		}
	}
	if src.ExchangeContracts != nil {
		dst.ExchangeContracts = append([]resource.ExchangeContract(nil), src.ExchangeContracts...)
	}
	if src.Tasks != nil {
		dst.Tasks = append([]task.Task(nil), src.Tasks...)
	}
	if src.Streams != nil {
		dst.Streams = make([]resource.StreamContract, len(src.Streams))
		for i, s := range src.Streams {
			sCopy := s
			sCopy.Columns = cloneColumns(s.Columns)
			if s.Relations != nil {
				sCopy.Relations = make([]api2go.TableRelation, len(s.Relations))
				for j, r := range s.Relations {
					sCopy.Relations[j] = cloneTableRelation(r)
				}
			}
			dst.Streams[i] = sCopy
		}
	}
	return dst
}

func cloneTableInfo(src table_info.TableInfo) table_info.TableInfo {
	dst := src
	dst.Columns = cloneColumns(src.Columns)
	if src.StateMachines != nil {
		dst.StateMachines = make([]fsm.LoopbookFsmDescription, len(src.StateMachines))
		for i, smd := range src.StateMachines {
			dst.StateMachines[i] = cloneSMD(smd)
		}
	}
	if src.Relations != nil {
		dst.Relations = make([]api2go.TableRelation, len(src.Relations))
		for i, r := range src.Relations {
			dst.Relations[i] = cloneTableRelation(r)
		}
	}
	if src.DefaultGroups != nil {
		dst.DefaultGroups = append(table_info.DefaultGroupList(nil), src.DefaultGroups...)
	}
	if src.AccessGroups != nil {
		dst.AccessGroups = append(table_info.DefaultGroupList(nil), src.AccessGroups...)
	}
	if src.DefaultRelations != nil {
		dst.DefaultRelations = make(map[string][]string, len(src.DefaultRelations))
		for k, v := range src.DefaultRelations {
			dst.DefaultRelations[k] = append([]string(nil), v...)
		}
	}
	if src.Validations != nil {
		dst.Validations = append([]columns.ColumnTag(nil), src.Validations...)
	}
	if src.Conformations != nil {
		dst.Conformations = append([]columns.ColumnTag(nil), src.Conformations...)
	}
	if src.CompositeKeys != nil {
		dst.CompositeKeys = make([][]string, len(src.CompositeKeys))
		for i, ck := range src.CompositeKeys {
			dst.CompositeKeys[i] = append([]string(nil), ck...)
		}
	}
	if src.CompositeIndexes != nil {
		dst.CompositeIndexes = make([][]string, len(src.CompositeIndexes))
		for i, ci := range src.CompositeIndexes {
			dst.CompositeIndexes[i] = append([]string(nil), ci...)
		}
	}
	if src.EventHandlers != nil {
		dst.EventHandlers = make([]table_info.EventHandler, len(src.EventHandlers))
		for i, eh := range src.EventHandlers {
			ehCopy := eh
			if eh.Attributes != nil {
				ehCopy.Attributes = make(map[string]interface{}, len(eh.Attributes))
				for k, v := range eh.Attributes {
					ehCopy.Attributes[k] = v
				}
			}
			dst.EventHandlers[i] = ehCopy
		}
	}
	if src.ExplicitFields != nil {
		dst.ExplicitFields = make(map[string]bool, len(src.ExplicitFields))
		for k, v := range src.ExplicitFields {
			dst.ExplicitFields[k] = v
		}
	}
	return dst
}

func cloneColumns(src []api2go.ColumnInfo) []api2go.ColumnInfo {
	if src == nil {
		return nil
	}
	dst := make([]api2go.ColumnInfo, len(src))
	for i, c := range src {
		cCopy := c
		if c.Options != nil {
			cCopy.Options = append([]api2go.ValueOptions(nil), c.Options...)
		}
		dst[i] = cCopy
	}
	return dst
}

func cloneTableRelation(src api2go.TableRelation) api2go.TableRelation {
	dst := src
	dst.Columns = cloneColumns(src.Columns)
	return dst
}

func cloneSMD(src fsm.LoopbookFsmDescription) fsm.LoopbookFsmDescription {
	dst := src
	if src.Events != nil {
		dst.Events = make([]fsm.LoopbackEventDesc, len(src.Events))
		for i, ev := range src.Events {
			evCopy := ev
			if ev.Src != nil {
				evCopy.Src = append([]string(nil), ev.Src...)
			}
			dst.Events[i] = evCopy
		}
	}
	return dst
}

func cloneAction(src actionresponse.Action) actionresponse.Action {
	dst := src
	dst.InFields = cloneColumns(src.InFields)
	if src.OutFields != nil {
		dst.OutFields = append([]actionresponse.Outcome(nil), src.OutFields...)
	}
	if src.RequestSubjectRelations != nil {
		dst.RequestSubjectRelations = append([]string(nil), src.RequestSubjectRelations...)
	}
	if src.Validations != nil {
		dst.Validations = append([]columns.ColumnTag(nil), src.Validations...)
	}
	if src.Conformations != nil {
		dst.Conformations = append([]columns.ColumnTag(nil), src.Conformations...)
	}
	return dst
}
