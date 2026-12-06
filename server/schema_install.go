package server

import (
	jsonstd "encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/fsm"
	"github.com/daptin/daptin/server/resource"
	"github.com/daptin/daptin/server/rootpojo"
	"github.com/daptin/daptin/server/table_info"
	"github.com/daptin/daptin/server/task"
	"github.com/jmoiron/sqlx"
)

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

// schemaInstaller persists definitions through the existing schema synchronizers.
// Physical schema changes and runtime construction remain startup responsibilities.
func schemaInstaller(cruds map[string]*resource.DbResource, configStore *resource.ConfigStore) func(string, []byte, *sqlx.Tx) error {
	return func(name string, body []byte, tx *sqlx.Tx) error {
		config, err := parseSchemaDocument(name, body)
		if err != nil {
			return err
		}
		// Imports execute once on the receiving node. New entities become importable
		// after restart, through the normal data import action.
		for _, item := range config.Imports {
			if cruds[item.Entity] == nil {
				return fmt.Errorf("import entity %s is unavailable; restart after installing its schema, then use the data import action", item.Entity)
			}
		}
		worlds, err := resource.GetWorldTableMapBy("table_name", tx)
		if err != nil {
			return err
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
				return err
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
		uploadedStreamNames := make(map[string]bool, len(config.Streams))
		for _, stream := range config.Streams {
			uploadedStreamNames[stream.StreamName] = true
		}
		for _, stdStream := range resource.StandardStreams {
			if !uploadedStreamNames[stdStream.StreamName] {
				candidateStreams = append(candidateStreams, stdStream)
			}
		}

		candidate := resource.CmsConfig{
			Tables:                   candidateTables,
			Relations:                append([]api2go.TableRelation(nil), config.Relations...),
			Actions:                  append([]actionresponse.Action(nil), config.Actions...),
			StateMachineDescriptions: append([]fsm.LoopbookFsmDescription(nil), config.StateMachineDescriptions...),
			Streams:                  candidateStreams,
			Tasks:                    append([]task.Task(nil), config.Tasks...),
			ExchangeContracts:        append([]resource.ExchangeContract(nil), config.ExchangeContracts...),
			Imports:                  append([]rootpojo.DataFileImport(nil), config.Imports...),
			EnableGraphQL:            config.EnableGraphQL,
		}
		if err := CompileAndValidateSchema(&candidate); err != nil {
			return err
		}

		affected := make(map[string]bool)
		for _, table := range config.Tables {
			affected[table.TableName] = true
		}
		for _, relation := range config.Relations {
			affected[relation.Subject] = true
			affected[relation.Object] = true
		}
		names := make([]string, 0, len(affected))
		for affectedName := range affected {
			names = append(names, affectedName)
		}
		sort.Strings(names)
		existing := make([]table_info.TableInfo, 0, len(names))
		for _, affectedName := range names {
			table, ok := decodedWorlds[affectedName]
			if !ok {
				continue
			}
			existing = append(existing, table)
		}
		for _, base := range existing {
			matched := false
			for i := range config.Tables {
				if config.Tables[i].TableName == base.TableName {
					config.Tables[i] = mergeTableConfigIntoExisting(base, config.Tables[i], true)
					matched = true
					break
				}
			}
			if !matched {
				config.Tables = append(config.Tables, base)
			}
		}
		for i := range config.Tables {
			for _, relation := range config.Relations {
				if relation.Subject == config.Tables[i].TableName || relation.Object == config.Tables[i].TableName {
					config.Tables[i].AddRelation(relation)
				}
			}
		}
		if len(config.Tables) > 0 {
			if err := resource.UpdateWorldTable(&config, tx); err != nil {
				return err
			}
		}
		if err := resource.UpdateActionTable(&config, tx); err != nil {
			return err
		}
		resource.UpdateExchanges(&config, tx)
		resource.UpdateStateMachineDescriptions(&config, tx)
		resource.UpdateStreams(&config, tx)
		if err := resource.UpdateTasksData(&config, tx); err != nil {
			return err
		}
		if config.EnableGraphQL {
			if err := configStore.SetConfigValueFor("graphql.enable", "true", "backend", tx); err != nil {
				return err
			}
		}
		resource.ImportDataFiles(config.Imports, tx, cruds)
		return nil
	}
}
