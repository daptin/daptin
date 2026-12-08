package actions

import (
	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/resource"
	"github.com/jmoiron/sqlx"
)

type randomValueGeneratePerformer struct {
	generatePassword func() (string, error)
}

func (d *randomValueGeneratePerformer) Name() string {
	return "random.generate"
}

func (d *randomValueGeneratePerformer) DoAction(_ actionresponse.Outcome, inFieldMap map[string]interface{}, _ *sqlx.Tx) (api2go.Responder, []actionresponse.ActionResponse, []error) {
	randomType := inFieldMap["type"].(string)
	var value interface{}
	if randomType == "password" {
		password, err := d.generatePassword()
		if err != nil {
			return nil, nil, []error{err}
		}
		value = password
	} else {
		value = resource.ColumnManager.ColumnMap[randomType].Fake()
	}

	return api2go.Response{
		Res: api2go.NewApi2GoModelWithData(randomType, nil, 0, nil, map[string]interface{}{"value": value}),
	}, []actionresponse.ActionResponse{}, nil
}

func NewRandomValueGeneratePerformer() (actionresponse.ActionPerformerInterface, error) {
	return &randomValueGeneratePerformer{generatePassword: resource.OAuthRandomToken}, nil
}
