package server

import (
	"fmt"
	"sort"

	"github.com/daptin/daptin/server/resource"
	"github.com/daptin/daptin/server/table_info"
	"github.com/jmoiron/sqlx"
)

// schemaInstaller persists definitions through the existing schema synchronizers.
// Physical schema changes and runtime construction remain startup responsibilities.
func schemaInstaller(cruds map[string]*resource.DbResource, configStore *resource.ConfigStore) func(string, []byte, *sqlx.Tx) error {
	return func(name string, body []byte, tx *sqlx.Tx) error {
		config, decodedWorlds, err := validateSchemaUpload(name, body, tx)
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
