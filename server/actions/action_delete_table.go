package actions

import (
	"context"
	"fmt"
	"net/http"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/resource"
	"github.com/daptin/daptin/server/table_info"
	"github.com/doug-martin/goqu/v9"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
)

type deleteWorldPerformer struct {
	cmsConfig *resource.CmsConfig
	cruds     map[string]*resource.DbResource
}

func (d *deleteWorldPerformer) Name() string {
	return "world.delete"
}

func (d *deleteWorldPerformer) DoAction(request actionresponse.Outcome, inFields map[string]interface{}, transaction *sqlx.Tx) (api2go.Responder, []actionresponse.ActionResponse, []error) {

	worldIdAsDir := daptinid.InterfaceToDIR(inFields["world_id"])
	if worldIdAsDir == daptinid.NullReferenceId {
		return nil, nil, []error{fmt.Errorf("world id is a null reference")}
	}

	sessionUser := inFields["sessionUser"]
	sourceRequest, ok := inFields["httpRequest"].(*http.Request)
	if !ok || sourceRequest == nil {
		return nil, nil, []error{fmt.Errorf("action request is missing")}
	}

	httpReq := &http.Request{
		Method: "GET",
	}

	httpReq = httpReq.WithContext(context.WithValue(sourceRequest.Context(), "user", sessionUser))
	req := &api2go.Request{
		PlainRequest: httpReq,
	}

	table, err := d.cruds["world"].FindOneWithTransaction(worldIdAsDir, *req, transaction)
	if err != nil {
		return nil, nil, []error{err}
	}

	res := table.Result()
	tableData, ok := res.(api2go.Api2GoModel)
	if !ok {
		return nil, nil, []error{errors.New("failed to find the table")}
	}

	attributes := tableData.GetAttributes()
	tableName := resource.StringOrEmpty(attributes["table_name"])
	if !schemaActionIdentifier.MatchString(tableName) {
		return nil, nil, []error{api2go.NewHTTPError(nil, "invalid table identifier", http.StatusBadRequest)}
	}

	var tableSchema table_info.TableInfo
	if err := json.Unmarshal([]byte(resource.StringOrEmpty(attributes["world_schema_json"])), &tableSchema); err != nil {
		return nil, nil, []error{api2go.NewHTTPError(nil, "invalid table schema", http.StatusBadRequest)}
	}
	if tableSchema.TableName != tableName {
		return nil, nil, []error{api2go.NewHTTPError(nil, "table schema does not match world table name", http.StatusBadRequest)}
	}

	// Validate all DDL identifiers before applying any changes.
	for _, relation := range tableSchema.Relations {
		switch relation.Relation {
		case "belongs_to", "has_one":
			if relation.Subject != tableName && (!schemaActionIdentifier.MatchString(relation.Subject) || !schemaActionIdentifier.MatchString(relation.ObjectName)) {
				return nil, nil, []error{api2go.NewHTTPError(nil, "invalid relation table or column identifier", http.StatusBadRequest)}
			}
		case "has_many":
			if !schemaActionIdentifier.MatchString(relation.GetJoinTableName()) {
				return nil, nil, []error{api2go.NewHTTPError(nil, "invalid join table identifier", http.StatusBadRequest)}
			}
		}
	}

	var tablesToRemove []daptinid.DaptinReferenceId

	for _, relation := range tableSchema.Relations {
		switch relation.Relation {
		case "belongs_to", "has_one":
			if relation.Subject != tableName {
				_, err = transaction.ExecContext(sourceRequest.Context(), "alter table "+relation.Subject+" drop column "+relation.ObjectName)
				if err != nil {
					return nil, nil, []error{err}
				}
			}

		case "has_many":
			joinTableName := relation.GetJoinTableName()
			_, err = transaction.ExecContext(sourceRequest.Context(), "drop table "+joinTableName)
			if err != nil {
				return nil, nil, []error{err}
			}
			refId, err := resource.GetReferenceIdByWhereClauseWithTransaction("world", transaction, goqu.Ex{"table_name": joinTableName})
			if err != nil {
				return nil, nil, []error{err}
			}
			if len(refId) < 1 {
				return nil, nil, []error{fmt.Errorf("failed to find reference id of the join table '%s' when deleting table '%s'", joinTableName, tableName)}
			}
			tablesToRemove = append(tablesToRemove, refId[0])

		}

		otherTable := relation.Subject
		if relation.Subject == tableName {
			otherTable = relation.Object
		}

		otherTableData, err := d.cruds["world"].GetObjectByWhereClauseWithTransaction("world", "table_name", otherTable, transaction)
		if err != nil {
			return nil, nil, []error{err}
		}

		var otherTableSchema table_info.TableInfo
		err = json.Unmarshal([]byte(otherTableData["world_schema_json"].(string)), &otherTableSchema)
		if err != nil {
			return nil, nil, []error{err}
		}
		updatedRelations := make([]api2go.TableRelation, 0)

		for _, rel := range otherTableSchema.Relations {
			if rel.Hash() == relation.Hash() {
				log.Printf("Deleting relation %s from table %s", rel.Hash(), otherTableSchema.TableName)
				// this relation is going to be deleted
			} else {
				updatedRelations = append(updatedRelations, rel)
			}
		}
		otherTableSchema.Relations = updatedRelations
		updatedSchema, err := json.Marshal(otherTableSchema)
		if err != nil {
			return nil, nil, []error{err}
		}

		updatedObject := api2go.NewApi2GoModelWithData("world", nil, 0, nil, otherTableData)
		updatedObject.SetAttributes(map[string]interface{}{
			"world_schema_json": updatedSchema,
		})

		_, err = d.cruds["world"].UpdateWithoutFilters(updatedObject, *req, transaction)
		if err != nil {
			return nil, nil, []error{err}
		}

	}

	uuidVal := uuid.MustParse(tableData.GetID())
	tablesToRemove = append(tablesToRemove, daptinid.DaptinReferenceId(uuidVal))

	_, err = transaction.ExecContext(sourceRequest.Context(), "drop table "+tableName)
	if err != nil {
		return nil, nil, []error{err}
	}

	for _, table := range tablesToRemove {
		err = d.cruds["world"].DeleteWithoutFilters(table, *req, transaction)
		if err != nil {
			return nil, nil, []error{err}
		}
	}

	//Restart()

	return nil, []actionresponse.ActionResponse{resource.NewActionResponse("client.notify",
		resource.NewClientNotification("message", "Table deleted", "Success"))}, nil
}

func NewDeleteWorldPerformer(initConfig *resource.CmsConfig, cruds map[string]*resource.DbResource) (actionresponse.ActionPerformerInterface, error) {

	handler := deleteWorldPerformer{
		cruds:     cruds,
		cmsConfig: initConfig,
	}

	return &handler, nil

}
