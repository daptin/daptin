package server

import (
	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/resource"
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
