package server

import (
	"fmt"

	"github.com/daptin/daptin/server/database"
	"github.com/daptin/daptin/server/resource"
	log "github.com/sirupsen/logrus"
)

func InitialiseServerResources(initConfig *resource.CmsConfig, db database.DatabaseConnection) error {
	resource.CheckRelations(initConfig)
	resource.CheckAuditTables(initConfig)
	resource.CheckTranslationTables(initConfig)

	if err := resource.CheckAllTableStatus(initConfig, db); err != nil {
		return fmt.Errorf("check table status: %w", err)
	}

	resource.CreateRelations(initConfig, db)

	transaction, err := db.Beginx()
	if err != nil {
		resource.CheckErr(err, "Failed to begin transaction [1017]")
		return fmt.Errorf("begin unique constraints transaction: %w", err)
	}

	if transaction != nil {
		resource.CreateUniqueConstraints(initConfig, transaction)
		if err := transaction.Commit(); err != nil {
			resource.CheckErr(err, "Failed to commit transaction after creating unique constrains")
			return fmt.Errorf("commit unique constraints transaction: %w", err)
		}
	}

	resource.CreateIndexes(initConfig, db)

	transaction, err = db.Beginx()
	if err != nil {
		resource.CheckErr(err, "Failed to begin transaction [1031]")
		return fmt.Errorf("begin world table transaction: %w", err)
	}

	if transaction != nil {
		if err := resource.UpdateWorldTable(initConfig, transaction); err != nil {
			resource.CheckErr(err, "Failed to update world tables")
			_ = transaction.Rollback()
			return fmt.Errorf("update world tables: %w", err)
		}
		if err := transaction.Commit(); err != nil {
			resource.CheckErr(err, "Failed to commit transaction after updating world tables")
			return fmt.Errorf("commit world tables transaction: %w", err)
		}
	}

	transaction, err = db.Beginx()
	if err != nil {
		resource.CheckErr(err, "Failed to begin transaction [1042]")
		return fmt.Errorf("begin metadata transaction: %w", err)
	}
	defer transaction.Rollback()

	resource.UpdateExchanges(initConfig, transaction)
	resource.UpdateStateMachineDescriptions(initConfig, transaction)
	resource.UpdateStreams(initConfig, transaction)
	if err := resource.UpdateTasksData(initConfig, transaction); err != nil {
		resource.CheckErr(err, "[870] Failed to update cron jobs")
		_ = transaction.Rollback()
		return fmt.Errorf("update tasks data: %w", err)
	}
	if err := resource.UpdateActionTable(initConfig, transaction); err != nil {
		resource.CheckErr(err, "Failed to update action table")
		_ = transaction.Rollback()
		return fmt.Errorf("update action table: %w", err)
	}
	if err := transaction.Commit(); err != nil {
		resource.CheckErr(err, "Failed to commit metadata transaction")
		return fmt.Errorf("commit metadata transaction: %w", err)
	}

	return nil
}

func restoreStartupActions(initConfig *resource.CmsConfig, explicitActions map[[2]string]struct{}, db database.DatabaseConnection) {
	initConfig.Actions = nil
	tx, err := db.Beginx()
	if err != nil {
		log.Errorf("Begin startup action recovery: %v", err)
		return
	}
	defer tx.Rollback()

	committed, recovered, err := resource.RecoverStartupActions(explicitActions, tx)
	initConfig.Actions = committed
	if err != nil {
		log.Errorf("Recover startup actions: %v", err)
		return
	}
	if err := tx.Commit(); err != nil {
		log.Errorf("Commit startup action recovery: %v", err)
		return
	}
	initConfig.Actions = recovered
}
