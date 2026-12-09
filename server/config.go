package server

import (
	json1 "encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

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
	explicitActions := make(map[[2]string]struct{})

	var err error

	errs := make([]error, 0)
	globalInitConfig := baseCmsConfig()
	actions := actionSet{}
	actions.add(globalInitConfig.Actions)

	schemaPath, specifiedSchemaPath := os.LookupEnv("DAPTIN_SCHEMA_FOLDER")

	var files1 []string
	if specifiedSchemaPath {

		if len(schemaPath) == 0 {
			schemaPath = "."
		}

		if schemaPath[len(schemaPath)-1] != os.PathSeparator {
			schemaPath = schemaPath + string(os.PathSeparator)
		}
		files1, _ = filepath.Glob(schemaPath + "schema_*.*")
	}

	files, err := filepath.Glob("schema_*.*")
	files = append(files, files1...)
	log.Printf("Found files to load: %v", files)

	if err != nil {
		errs = append(errs, err)
		return globalInitConfig, explicitActions, errs
	}

	for _, fileName := range files {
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

		//globalInitConfig.Relations = append(globalInitConfig.Relations, initConfig.Relations...)
		globalInitConfig.AddRelations(initConfig.Relations...)

		for i, importPath := range initConfig.Imports {
			if importPath.FilePath[0] != '/' {
				importPath.FilePath = schemaPath + importPath.FilePath
				initConfig.Imports[i] = importPath
			}
		}

		globalInitConfig.Imports = append(globalInitConfig.Imports, initConfig.Imports...)
		globalInitConfig.Streams = append(globalInitConfig.Streams, initConfig.Streams...)
		//globalInitConfig.Marketplaces = append(globalInitConfig.Marketplaces, initConfig.Marketplaces...)
		globalInitConfig.Tasks = append(globalInitConfig.Tasks, initConfig.Tasks...)
		for _, action := range initConfig.Actions {
			explicitActions[[2]string{action.OnType, action.Name}] = struct{}{}
		}
		actions.add(initConfig.Actions)
		globalInitConfig.Actions = actions.actions
		globalInitConfig.StateMachineDescriptions = append(globalInitConfig.StateMachineDescriptions, initConfig.StateMachineDescriptions...)
		globalInitConfig.ExchangeContracts = append(globalInitConfig.ExchangeContracts, initConfig.ExchangeContracts...)

		for _, action := range initConfig.Actions {
			log.Infof("Action [%v][%v]", fileName, action.Name)
		}

		//for _, marketplace := range initConfig.Marketplaces {
		//	log.Printf("Marketplace [%v][%v]", fileName, marketplace.Endpoint)
		//}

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

type eventHandlerSchemaError struct{ error }

func fatalSchemaEventError(errs []error) error {
	for _, err := range errs {
		var handlerErr eventHandlerSchemaError
		if errors.As(err, &handlerErr) {
			return err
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

// parseSchemaDocument loads a startup schema document.
func parseSchemaDocument(fileName string, body []byte) (resource.CmsConfig, error) {
	body, raw, err := readSchemaDocument(fileName, body)
	if err != nil {
		return resource.CmsConfig{}, err
	}
	return decodeSchemaDocument(fileName, body, raw)
}

func readSchemaDocument(fileName string, body []byte) ([]byte, map[string]interface{}, error) {
	switch strings.ToLower(filepath.Ext(fileName)) {
	case ".yaml", ".yml":
		var err error
		body, err = yaml2.YAMLToJSON(body)
		if err != nil {
			return nil, nil, err
		}
	case ".json":
	default:
		return nil, nil, fmt.Errorf("unsupported schema format: %s", filepath.Ext(fileName))
	}
	if strings.TrimSpace(string(body)) == "null" {
		return nil, nil, fmt.Errorf("schema must be an object")
	}
	var initConfigRaw map[string]interface{}
	if err := json1.Unmarshal(body, &initConfigRaw); err != nil {
		return nil, nil, err
	}
	return body, initConfigRaw, nil
}

func decodeSchemaDocument(fileName string, body []byte, initConfigRaw map[string]interface{}) (resource.CmsConfig, error) {
	var initConfig resource.CmsConfig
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
			return initConfig, eventHandlerSchemaError{fmt.Errorf("schema file %s: %w", fileName, err)}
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
