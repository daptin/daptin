package server

import (
	json1 "encoding/json"
	"fmt"
	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/fsm"
	"github.com/daptin/daptin/server/resource"
	"github.com/daptin/daptin/server/rootpojo"
	"github.com/daptin/daptin/server/table_info"
	"github.com/daptin/daptin/server/task"
	yaml2 "github.com/ghodss/yaml"
	"github.com/gobuffalo/flect"
	log "github.com/sirupsen/logrus"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// actionIdentity keys an action by the table it runs on and its name.
type actionIdentity struct{ onType, name string }

// actionSet appends actions while letting a later definition with the same
// identity replace an earlier one without broadening its execute grant.
type actionSet struct {
	actions []actionresponse.Action
	indexes map[actionIdentity]int
}

func (set *actionSet) add(actions []actionresponse.Action) {
	if set.indexes == nil {
		set.indexes = make(map[actionIdentity]int)
	}
	for _, action := range actions {
		key := actionIdentity{action.OnType, action.Name}
		index, exists := set.indexes[key]
		if !exists {
			set.indexes[key] = len(set.actions)
			set.actions = append(set.actions, action)
			continue
		}

		previous := set.actions[index]
		// Replacing the definition must not broaden an omitted execute grant.
		if action.Permission == nil {
			action.Permission = previous.Permission
		}
		groups := slices.Clone(previous.AccessGroups)
		for _, group := range action.AccessGroups {
			match := slices.IndexFunc(groups, func(existing table_info.DefaultGroupBinding) bool {
				return existing.Name == group.Name
			})
			if match == -1 {
				groups = append(groups, group)
			} else {
				groups[match] = group
			}
		}
		action.AccessGroups = groups
		set.actions[index] = action
	}
}

func baseCmsConfig() resource.CmsConfig {
	systemActions := &actionSet{}
	systemActions.add(resource.SystemActions)
	return resource.CmsConfig{
		Tables:                   append([]table_info.TableInfo(nil), resource.StandardTables...),
		Relations:                make([]api2go.TableRelation, 0),
		Imports:                  make([]rootpojo.DataFileImport, 0),
		EnableGraphQL:            false,
		Tasks:                    append([]task.Task(nil), resource.StandardTasks...),
		Actions:                  append([]actionresponse.Action(nil), systemActions.actions...),
		StateMachineDescriptions: append([]fsm.LoopbookFsmDescription(nil), resource.SystemSmds...),
		Streams:                  append([]resource.StreamContract(nil), resource.StandardStreams...),
		ExchangeContracts:        append([]resource.ExchangeContract(nil), resource.SystemExchanges...),
	}
}

// Load local schema files through the same parser as transactional uploads.
func LoadConfigFiles() (resource.CmsConfig, []error) {
	config, _, errs := loadStartupConfigFiles()
	return config, errs
}

func loadStartupConfigFiles() (resource.CmsConfig, map[[2]string]struct{}, []error) {
	dirs := []string{"."}
	if schemaPath, specifiedSchemaPath := os.LookupEnv("DAPTIN_SCHEMA_FOLDER"); specifiedSchemaPath {
		if len(schemaPath) == 0 {
			schemaPath = "."
		}
		dirs = append(dirs, schemaPath)
	}
	return loadConfigFilesAndActionsFromDirs(dirs...)
}

func loadConfigFilesFromDirs(dirs ...string) (resource.CmsConfig, []error) {
	config, _, errs := loadConfigFilesAndActionsFromDirs(dirs...)
	return config, errs
}

// loadConfigFilesAndActionsFromDirs also reports which actions the schema
// files define explicitly, so startup recovery leaves those untouched.
func loadConfigFilesAndActionsFromDirs(dirs ...string) (resource.CmsConfig, map[[2]string]struct{}, []error) {
	explicitActions := make(map[[2]string]struct{})
	errs := make([]error, 0)
	globalInitConfig := baseCmsConfig()
	actions := &actionSet{}
	actions.add(globalInitConfig.Actions)
	addActions := func(defined []actionresponse.Action) {
		actions.add(defined)
		globalInitConfig.Actions = actions.actions
	}

	type discoveredFile struct {
		dir  string
		path string
	}

	discovered := make([]discoveredFile, 0)
	seenPaths := make(map[string]bool)
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		pattern := "schema_*.*"
		cleanDir := filepath.Clean(dir)
		if cleanDir != "." {
			pattern = filepath.Join(dir, "schema_*.*")
		}
		matches, err := filepath.Glob(pattern)
		if err != nil {
			errs = append(errs, fmt.Errorf("glob schema files in %q: %w", dir, err))
			return globalInitConfig, explicitActions, errs
		}
		for _, fileName := range matches {
			key := canonicalSchemaFilePath(fileName)
			if seenPaths[key] {
				continue
			}
			seenPaths[key] = true
			discovered = append(discovered, discoveredFile{dir: dir, path: fileName})
		}
	}

	fileList := make([]string, 0, len(discovered))
	for _, item := range discovered {
		fileList = append(fileList, item.path)
	}
	log.Printf("Found files to load: %v", fileList)

	for _, item := range discovered {
		fileName := item.path
		switch strings.ToLower(filepath.Ext(fileName)) {
		case ".json", ".yaml", ".yml":
		default:
			log.Infof("Skipping unsupported schema file: %v", fileName)
			continue
		}
		log.Printf("Process file: %v", fileName)

		fileBytes, err := os.ReadFile(fileName)
		if err != nil {
			errs = append(errs, err)
			continue
		}

		initConfig, err := parseSchemaDocument(fileName, fileBytes)
		if err != nil {
			errs = append(errs, err)
			continue
		}

		globalInitConfig.Tables = append(globalInitConfig.Tables, initConfig.Tables...)
		globalInitConfig.AddRelations(initConfig.Relations...)

		cleanDir := filepath.Clean(item.dir)
		for i, importPath := range initConfig.Imports {
			if importPath.FilePath != "" && !filepath.IsAbs(importPath.FilePath) && cleanDir != "." {
				importPath.FilePath = filepath.Join(item.dir, importPath.FilePath)
				initConfig.Imports[i] = importPath
			}
		}

		globalInitConfig.Imports = append(globalInitConfig.Imports, initConfig.Imports...)
		globalInitConfig.Streams = append(globalInitConfig.Streams, initConfig.Streams...)
		globalInitConfig.Tasks = append(globalInitConfig.Tasks, initConfig.Tasks...)
		for _, action := range initConfig.Actions {
			explicitActions[[2]string{action.OnType, action.Name}] = struct{}{}
		}
		addActions(initConfig.Actions)
		globalInitConfig.StateMachineDescriptions = append(globalInitConfig.StateMachineDescriptions, initConfig.StateMachineDescriptions...)
		globalInitConfig.ExchangeContracts = append(globalInitConfig.ExchangeContracts, initConfig.ExchangeContracts...)

		for _, action := range initConfig.Actions {
			log.Infof("Action [%v][%v]", fileName, action.Name)
		}

		for _, smd := range initConfig.StateMachineDescriptions {
			log.Infof("StateMachineDescriptions  [%v][%v][%v]", fileName, smd.Name, smd.InitialState)
		}

		if initConfig.EnableGraphQL {
			log.Infof("EnableGraphQL = true")
			globalInitConfig.EnableGraphQL = true
		}

		log.Tracef("File added to config %v", fileName)
	}

	return globalInitConfig, explicitActions, errs
}

func canonicalSchemaFilePath(path string) string {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(absPath)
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

func schemaEventExchanges(table table_info.TableInfo) []resource.ExchangeContract {
	exchanges := make([]resource.ExchangeContract, 0)
	for index, handler := range table.EventHandlers {
		stage, operation, _ := strings.Cut(handler.Event, ":")
		if stage != "after" {
			continue
		}
		name := "__daptin_event_" + resource.GetMD5HashString(fmt.Sprintf("%s/%d", table.TableName, index))
		exchange := resource.ExchangeContract{
			Name:             name,
			SourceType:       "self",
			SourceAttributes: map[string]interface{}{"name": table.TableName},
			Attributes: map[string]interface{}{
				"name": table.TableName, "hook": "after", "methods": []interface{}{map[string]string{"create": "post", "update": "patch", "delete": "delete"}[operation]},
				"condition": handler.Condition, "event_handler": true, "event_order": index,
				"wait_for_delivery": handler.Handler == "http.post",
			},
		}
		switch handler.Handler {
		case "action.execute":
			exchange.TargetType = "action"
			exchange.TargetAttributes = map[string]interface{}{
				"type": handler.Attributes["EntityName"], "action": handler.Attributes["ActionName"], "attributes": map[string]interface{}{},
			}
		default:
			exchange.TargetType = "rest"
			exchange.TargetAttributes = map[string]interface{}{"url": handler.Attributes["Url"], "method": "POST"}
			if headers := handler.Attributes["Headers"]; headers != nil {
				exchange.TargetAttributes["headers"] = headers
			}
			if body := handler.Attributes["Body"]; body != nil {
				exchange.TargetAttributes["body"] = body
			} else {
				exchange.TargetAttributes["body"] = map[string]interface{}{
					"event": handler.Event, "table": table.TableName, "record": "{{.}}",
					"user": "{{.user}}", "timestamp": "{{now}}",
				}
			}
		}
		exchanges = append(exchanges, exchange)
	}
	return exchanges
}

// parseSchemaDocument is shared by startup files and transactional uploads.
func parseSchemaDocument(fileName string, body []byte) (resource.CmsConfig, error) {
	var initConfig resource.CmsConfig
	switch strings.ToLower(filepath.Ext(fileName)) {
	case ".yaml", ".yml":
		var err error
		body, err = yaml2.YAMLToJSON(body)
		if err != nil {
			return initConfig, err
		}
	case ".json":
	default:
		return initConfig, fmt.Errorf("unsupported schema format: %s", filepath.Ext(fileName))
	}
	if strings.TrimSpace(string(body)) == "null" {
		return initConfig, fmt.Errorf("schema must be an object")
	}
	var initConfigRaw map[string]interface{}
	if err := json1.Unmarshal(body, &initConfigRaw); err != nil {
		return initConfig, err
	}
	if err := validateRawSchemaOptions(fileName, initConfigRaw); err != nil {
		return initConfig, err
	}
	if err := json1.Unmarshal(body, &initConfig); err != nil {
		return initConfig, err
	}
	for _, item := range initConfig.Imports {
		if item.FilePath == "" {
			return initConfig, fmt.Errorf("import file path is required for %s", item.Entity)
		}
	}
	tables := make([]table_info.TableInfo, 0)
	for i, table := range initConfig.Tables {
		table.TableName = flect.Underscore(table.TableName)
		if len(table.TableName) < 1 {
			return initConfig, fmt.Errorf("schema file %s contains a table without a name", fileName)
		}

		if err := normalizeSchemaTableColumns(&table); err != nil {
			return initConfig, fmt.Errorf("schema file %s: %w", fileName, err)
		}
		if err := validateSchemaEventHandlers(table); err != nil {
			return initConfig, fmt.Errorf("schema file %s: %w", fileName, err)
		}
		rawTablesValue := initConfigRaw["Tables"]
		if rawTablesValue == nil {
			rawTablesValue = initConfigRaw["tables"]
		}
		if rawTables, ok := rawTablesValue.([]interface{}); ok && len(rawTables) > i {
			if rawTable, ok := rawTables[i].(map[string]interface{}); ok {
				table.ExplicitFields = make(map[string]bool)
				for key := range rawTable {
					table.ExplicitFields[key] = true
					table.ExplicitFields[flect.Underscore(key)] = true
				}
			}
		}
		tables = append(tables, table)
	}
	initConfig.Tables = tables

	return initConfig, nil
}
