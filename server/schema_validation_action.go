package server

import (
	jsonstd "encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/artpar/api2go/v2"
	"github.com/artpar/api2go/v2/jsonapi"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/columns"
	"github.com/daptin/daptin/server/fsm"
	"github.com/daptin/daptin/server/resource"
	"github.com/daptin/daptin/server/rootpojo"
	"github.com/daptin/daptin/server/table_info"
	"github.com/daptin/daptin/server/task"
	"github.com/gin-gonic/gin"
	"github.com/gobuffalo/flect"
	"github.com/jmoiron/sqlx"
)

type schemaValidationAction struct{}

func (schemaValidationAction) Name() string { return "system_json_schema_validate" }

func (schemaValidationAction) DoAction(_ actionresponse.Outcome, input map[string]interface{}, tx *sqlx.Tx) (api2go.Responder, []actionresponse.ActionResponse, []error) {
	files, err := resource.DecodeSchemaUploadFiles(input)
	if err == nil {
		for _, file := range files {
			if _, _, err = validateSchemaUpload(file.Name, file.Body, tx); err != nil {
				break
			}
		}
	}
	messages := []string{}
	if err != nil {
		messages = append(messages, err.Error())
	}
	return nil, []actionresponse.ActionResponse{resource.NewActionResponse("schema.validation", map[string]interface{}{
		"valid":  err == nil,
		"errors": messages,
	})}, nil
}

func parseSchemaUpload(fileName string, body []byte) (resource.CmsConfig, error) {
	body, raw, err := readSchemaDocument(fileName, body)
	if err != nil {
		return resource.CmsConfig{}, err
	}
	if err := validateRawSchemaOptions(fileName, raw); err != nil {
		return resource.CmsConfig{}, err
	}
	return decodeSchemaDocument(fileName, body, raw)
}

func decodeWorldTableRow(name string, row map[string]interface{}) (table_info.TableInfo, error) {
	var table table_info.TableInfo
	if err := jsonstd.Unmarshal([]byte(resource.StringOrEmpty(row["world_schema_json"])), &table); err != nil {
		return table, err
	}
	for i, col := range table.Columns {
		if col.Name == "" && col.ColumnName != "" {
			col.Name = col.ColumnName
		} else if col.Name != "" && col.ColumnName == "" {
			col.ColumnName = col.Name
		}
		table.Columns[i] = col
	}
	permission, err := resource.ResourceRowInt64(row["permission"])
	if err != nil {
		return table, err
	}
	table.Permission = auth.AuthPermission(permission)
	table.TableName = resource.StringOrEmpty(row["table_name"])
	table.Icon = resource.StringOrEmpty(row["icon"])
	table.DefaultOrder = resource.StringOrEmpty(row["default_order"])
	for column, target := range map[string]*bool{"is_top_level": &table.IsTopLevel, "is_hidden": &table.IsHidden, "is_join_table": &table.IsJoinTable, "is_state_tracking_enabled": &table.IsStateTrackingEnabled} {
		value, err := strconv.ParseBool(fmt.Sprint(row[column]))
		if err != nil {
			return table, fmt.Errorf("read world.%s for %s: %w", column, name, err)
		}
		*target = value
	}
	return table, nil
}

func validateSchemaUpload(name string, body []byte, tx *sqlx.Tx) (resource.CmsConfig, map[string]table_info.TableInfo, error) {
	config, err := parseSchemaUpload(name, body)
	if err != nil {
		return config, nil, err
	}
	worlds, err := resource.GetWorldTableMapBy("table_name", tx)
	if err != nil {
		return config, nil, err
	}
	worldNames := make([]string, 0, len(worlds))
	for tableName := range worlds {
		worldNames = append(worldNames, tableName)
	}
	sort.Strings(worldNames)

	decodedWorlds := make(map[string]table_info.TableInfo, len(worlds))
	candidateTables := make([]table_info.TableInfo, 0, len(worlds)+len(config.Tables))
	candidateIndex := make(map[string]int, len(worlds)+len(config.Tables))
	for _, tableName := range worldNames {
		row := worlds[tableName]
		if row == nil {
			continue
		}
		table, err := decodeWorldTableRow(tableName, row)
		if err != nil {
			return config, nil, err
		}
		decodedWorlds[tableName] = table
		if table.IsJoinTable || strings.Contains(table.TableName, "_has_") || resource.EndsWithCheck(table.TableName, "_audit") {
			continue
		}
		candidateIndex[table.TableName] = len(candidateTables)
		candidateTables = append(candidateTables, cloneTableInfo(table))
	}
	for _, stdTable := range resource.StandardTables {
		if _, exists := candidateIndex[stdTable.TableName]; exists {
			continue
		}
		candidateIndex[stdTable.TableName] = len(candidateTables)
		candidateTables = append(candidateTables, cloneTableInfo(stdTable))
	}
	for _, uploaded := range config.Tables {
		if idx, exists := candidateIndex[uploaded.TableName]; exists {
			candidateTables[idx] = mergeTableConfigIntoExisting(candidateTables[idx], cloneTableInfo(uploaded), true)
			continue
		}
		candidateIndex[uploaded.TableName] = len(candidateTables)
		candidateTables = append(candidateTables, cloneTableInfo(uploaded))
	}

	candidateStreams := append([]resource.StreamContract(nil), config.Streams...)
	streamNames := make(map[string]bool, len(config.Streams))
	for _, stream := range config.Streams {
		streamNames[stream.StreamName] = true
	}
	rows, err := resource.GetObjectByWhereClauseWithTransaction("stream", tx)
	if err != nil {
		return config, nil, err
	}
	for _, row := range rows {
		name := resource.StringOrEmpty(row["stream_name"])
		if streamNames[name] {
			continue
		}
		var stream resource.StreamContract
		if err := jsonstd.Unmarshal([]byte(resource.StringOrEmpty(row["stream_contract"])), &stream); err != nil {
			return config, nil, fmt.Errorf("read stream %s: %w", name, err)
		}
		stream.StreamName = name
		candidateStreams = append(candidateStreams, stream)
		streamNames[name] = true
	}
	for _, stdStream := range resource.StandardStreams {
		if !streamNames[stdStream.StreamName] {
			candidateStreams = append(candidateStreams, stdStream)
		}
	}

	candidate := config
	candidate.Tables = candidateTables
	candidate.Streams = candidateStreams
	if err := CompileAndValidateSchema(&candidate); err != nil {
		return config, nil, err
	}

	return config, decodedWorlds, nil
}

func lookupRawField(raw map[string]interface{}, candidates ...string) (interface{}, bool) {
	for _, key := range candidates {
		if val, ok := raw[key]; ok {
			return val, true
		}
	}
	for k, val := range raw {
		for _, candidate := range candidates {
			if strings.EqualFold(k, candidate) {
				return val, true
			}
		}
	}
	return nil, false
}

func validateRawColumnOptions(fileName, scope string, rawColumns []interface{}) error {
	for j, rawColValue := range rawColumns {
		rawCol, ok := rawColValue.(map[string]interface{})
		if !ok {
			continue
		}
		colName := fmt.Sprintf("#%d", j)
		if v, ok := lookupRawField(rawCol, "ColumnName", "column_name"); ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				colName = flect.Underscore(strings.TrimSpace(s))
			}
		} else if v, ok := lookupRawField(rawCol, "Name", "name"); ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				colName = flect.Underscore(strings.TrimSpace(s))
			}
		}

		colType := ""
		if v, ok := lookupRawField(rawCol, "ColumnType", "column_type"); ok {
			if s, ok := v.(string); ok {
				colType = strings.TrimSpace(s)
			}
		}

		rawOptions, hasOptions := lookupRawField(rawCol, "Options", "options")
		if !hasOptions || rawOptions == nil {
			continue
		}
		optionsSlice, ok := rawOptions.([]interface{})
		if !ok {
			return fmt.Errorf("schema file %s: %s column %s: enum Options must be a list of objects with a non-empty string Value", fileName, scope, colName)
		}
		isEnum := strings.EqualFold(colType, "enum")
		for k, elem := range optionsSlice {
			optMap, ok := elem.(map[string]interface{})
			if !ok {
				return fmt.Errorf("schema file %s: %s column %s: enum Options[%d] must be an object with a non-empty string Value", fileName, scope, colName, k)
			}
			if isEnum {
				val, hasVal := lookupRawField(optMap, "Value", "value")
				valStr, ok := val.(string)
				if !hasVal || !ok || strings.TrimSpace(valStr) == "" {
					return fmt.Errorf("schema file %s: %s column %s: enum Options[%d] must be an object with a non-empty string Value", fileName, scope, colName, k)
				}
			}
		}
	}
	return nil
}

func validateRawSchemaOptions(fileName string, raw map[string]interface{}) error {
	if rawTablesVal, ok := lookupRawField(raw, "Tables", "tables"); ok {
		if rawTables, ok := rawTablesVal.([]interface{}); ok {
			for i, rawTableVal := range rawTables {
				rawTable, ok := rawTableVal.(map[string]interface{})
				if !ok {
					continue
				}
				tableName := fmt.Sprintf("#%d", i)
				if v, ok := lookupRawField(rawTable, "TableName", "table_name"); ok {
					if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
						tableName = flect.Underscore(strings.TrimSpace(s))
					}
				}
				if rawColsVal, ok := lookupRawField(rawTable, "Columns", "columns"); ok {
					if rawCols, ok := rawColsVal.([]interface{}); ok {
						if err := validateRawColumnOptions(fileName, "table "+tableName, rawCols); err != nil {
							return err
						}
					}
				}
			}
		}
	}

	if rawActionsVal, ok := lookupRawField(raw, "Actions", "actions"); ok {
		if rawActions, ok := rawActionsVal.([]interface{}); ok {
			for i, rawActionVal := range rawActions {
				rawAction, ok := rawActionVal.(map[string]interface{})
				if !ok {
					continue
				}
				actionName := fmt.Sprintf("#%d", i)
				if v, ok := lookupRawField(rawAction, "Name", "name"); ok {
					if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
						actionName = strings.TrimSpace(s)
					}
				}
				if rawFieldsVal, ok := lookupRawField(rawAction, "InFields", "in_fields"); ok {
					if rawFields, ok := rawFieldsVal.([]interface{}); ok {
						if err := validateRawColumnOptions(fileName, "action "+actionName, rawFields); err != nil {
							return err
						}
					}
				}
			}
		}
	}

	return nil
}

// normalizeSchemaTableColumns establishes the database/runtime identity of
// every schema column before the table is copied into the global config or
// merged with a built-in table. YAML schemas historically allowed either Name
// or ColumnName, so both forms remain supported.
func normalizeSchemaTableColumns(table *table_info.TableInfo) error {
	seen := make(map[string]struct{}, len(table.Columns))
	for i := range table.Columns {
		column := &table.Columns[i]
		column.Name = strings.TrimSpace(column.Name)
		column.ColumnName = strings.TrimSpace(column.ColumnName)
		if column.Name == "" && column.ColumnName == "" {
			return fmt.Errorf("table %s contains column %d without Name or ColumnName", table.TableName, i)
		}
		if column.ColumnName == "" {
			column.ColumnName = column.Name
		}
		column.ColumnName = flect.Underscore(column.ColumnName)
		if column.ColumnName == "" {
			return fmt.Errorf("table %s contains column %d with an invalid name", table.TableName, i)
		}
		if column.Name == "" {
			column.Name = column.ColumnName
		}
		if _, exists := seen[column.ColumnName]; exists {
			return fmt.Errorf("table %s contains duplicate column %s after normalization", table.TableName, column.ColumnName)
		}
		seen[column.ColumnName] = struct{}{}
	}
	return nil
}

func validateSchemaEventHandlers(table table_info.TableInfo) error {
	for index, handler := range table.EventHandlers {
		stage, operation, ok := strings.Cut(handler.Event, ":")
		if !ok || (stage != "before" && stage != "after") ||
			(operation != "create" && operation != "update" && operation != "delete") {
			return fmt.Errorf("table %s EventHandlers[%d] has invalid event %q", table.TableName, index, handler.Event)
		}
		if handler.Attributes == nil {
			return fmt.Errorf("table %s EventHandlers[%d] has no Attributes", table.TableName, index)
		}
		switch handler.Handler {
		case "validation":
			condition, ok := handler.Attributes["Condition"].(string)
			if stage != "before" || !ok || strings.TrimSpace(condition) == "" {
				return fmt.Errorf("table %s EventHandlers[%d] requires a before event and validation Condition", table.TableName, index)
			}
		case "conformation":
			if stage != "before" || len(handler.Attributes) == 0 {
				return fmt.Errorf("table %s EventHandlers[%d] requires a before event and conformation fields", table.TableName, index)
			}
		case "js":
			script, ok := handler.Attributes["Script"].(string)
			if stage != "before" || !ok || strings.TrimSpace(script) == "" {
				return fmt.Errorf("table %s EventHandlers[%d] requires a before event and Script", table.TableName, index)
			}
		case "action.execute":
			action, actionOK := handler.Attributes["ActionName"].(string)
			entity, entityOK := handler.Attributes["EntityName"].(string)
			if stage != "after" || !actionOK || !entityOK || strings.TrimSpace(action) == "" || strings.TrimSpace(entity) == "" {
				return fmt.Errorf("table %s EventHandlers[%d] requires an after event, ActionName and EntityName", table.TableName, index)
			}
		case "http.post", "async.http.post":
			url, ok := handler.Attributes["Url"].(string)
			if stage != "after" || !ok || strings.TrimSpace(url) == "" {
				return fmt.Errorf("table %s EventHandlers[%d] requires an after event and Url", table.TableName, index)
			}
			if headers := handler.Attributes["Headers"]; headers != nil {
				if _, ok := headers.(map[string]interface{}); !ok {
					return fmt.Errorf("table %s EventHandlers[%d] Headers must be an object", table.TableName, index)
				}
			}
			if body := handler.Attributes["Body"]; body != nil {
				if _, ok := body.(map[string]interface{}); !ok {
					return fmt.Errorf("table %s EventHandlers[%d] Body must be an object", table.TableName, index)
				}
			}
		default:
			return fmt.Errorf("table %s EventHandlers[%d] has unsupported Handler %q", table.TableName, index, handler.Handler)
		}
	}
	return nil
}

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
	actions := actionSet{}
	actions.add(config.Actions)
	for _, doc := range docs {
		parsed, err := parseSchemaUpload(doc.Name, doc.Body)
		if err != nil {
			return err
		}
		config.Tables = append(config.Tables, parsed.Tables...)
		config.AddRelations(parsed.Relations...)
		config.Imports = append(config.Imports, parsed.Imports...)
		config.Streams = append(config.Streams, parsed.Streams...)
		config.Tasks = append(config.Tasks, parsed.Tasks...)
		actions.add(parsed.Actions)
		config.Actions = actions.actions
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
	paths, err := filepath.Glob(filepath.Join(schemaFolder, "schema_*.*"))
	if err != nil {
		return err
	}
	var docs []SchemaDocument
	for _, path := range paths {
		switch strings.ToLower(filepath.Ext(path)) {
		case ".json", ".yaml", ".yml":
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			docs = append(docs, SchemaDocument{Name: path, Body: body})
		}
	}
	return ValidateSchemaDocuments(docs, nil)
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
		if err := validatePreExpansionRelation(compiled.Relations[i], knownTables, expectedTables, standardColSet); err != nil {
			return err
		}
	}
	for _, table := range compiled.Tables {
		for _, rel := range table.Relations {
			if err := validatePreExpansionRelation(rel, knownTables, expectedTables, standardColSet); err != nil {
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
	return len(name) > 0 && sqlIdentifierPattern.MatchString(name)
}

func validatePreExpansionRelation(
	rel api2go.TableRelation,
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
		if !isValidSQLIdentifier(joinTableName) {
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
