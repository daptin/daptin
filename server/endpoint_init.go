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
	//lock := new(sync.Mutex)
	//AddStateMachines(&initConfig, db)

	var errc error

	resource.CheckAllTableStatus(initConfig, db)
	resource.CheckErr(errc, "Failed to commit transaction after creating tables")

	resource.CreateRelations(initConfig, db)
	resource.CheckErr(errc, "Failed to commit transaction after creating relations")

	transaction, err := db.Beginx()
	if err != nil {
		return fmt.Errorf("begin schema constraint transaction: %w", err)
	}

	if transaction != nil {
		resource.CreateUniqueConstraints(initConfig, transaction)
		errc = transaction.Commit()
		resource.CheckErr(errc, "Failed to commit transaction after creating unique constrains")
	}

	resource.CreateIndexes(initConfig, db)

	var errb error
	transaction, err = db.Beginx()
	resource.CheckErr(errb, "Failed to begin transaction [1031]")

	if transaction != nil {
		errb = resource.UpdateWorldTable(initConfig, transaction)
		resource.CheckErr(errb, "Failed to update world tables")
		errc := transaction.Commit()
		resource.CheckErr(errc, "Failed to commit transaction after updating world tables")
	}

	transaction, err = db.Beginx()
	if err != nil {
		return fmt.Errorf("begin action initialization transaction: %w", err)
	}
	defer transaction.Rollback()

	resource.UpdateExchanges(initConfig, transaction)
	//go func() {
	resource.UpdateStateMachineDescriptions(initConfig, transaction)
	resource.UpdateStreams(initConfig, transaction)
	//resource.UpdateMarketplaces(initConfig, db)
	err = resource.UpdateTasksData(initConfig, transaction)
	resource.CheckErr(err, "[870] Failed to update cron jobs")
	if err := resource.UpdateActionTable(initConfig, transaction); err != nil {
		return fmt.Errorf("initialize action table: %w", err)
	}
	if err := transaction.Commit(); err != nil {
		return fmt.Errorf("commit action initialization: %w", err)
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
