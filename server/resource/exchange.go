package resource

import (
	"context"
	"fmt"

	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/jmoiron/sqlx"
	"github.com/pkg/errors"
	//"bytes"
	"bytes"
)

type ExchangeInterface interface {
	Update(target string, data []map[string]interface{}) error
}

type ExternalExchange interface {
	ExecuteTarget(row map[string]interface{}, transaction *sqlx.Tx) (map[string]interface{}, error)
}

type ColumnMap struct {
	SourceColumn     string
	SourceColumnType string
	TargetColumn     string
	TargetColumnType string
}

type ColumnMapping []ColumnMap

type ExchangeContract struct {
	Name             string
	SourceAttributes map[string]interface{} `db:"source_attributes"`
	Attributes       map[string]interface{} `db:"attributes"`
	SourceType       string                 `db:"source_type"`
	TargetAttributes map[string]interface{} `db:"target_attributes"`
	TargetType       string                 `db:"target_type"`
	User             auth.SessionUser
	Options          map[string]interface{}
	ReferenceId      string `db:"reference_id"`
	AsUserId         int64
}

var objectSuffix = []byte("{")
var arraySuffix = []byte("[")
var stringSuffix = []byte(`"`)

func (c *ColumnMapping) UnmarshalJSON(payload []byte) error {
	if bytes.HasPrefix(payload, objectSuffix) {
		return json.Unmarshal(payload, &c)
	}

	if bytes.HasPrefix(payload, arraySuffix) {
		return json.Unmarshal(payload, &c)
	}

	return errors.New("expected a JSON encoded object or array")
}

type ExchangeExecution struct {
	ExchangeContract ExchangeContract
	cruds            *map[string]*DbResource
}

func (exchangeExecution *ExchangeExecution) Execute(data []map[string]interface{}, transaction *sqlx.Tx) (map[string]interface{}, error) {
	return exchangeExecution.execute(context.Background(), data, transaction)
}

func (exchangeExecution *ExchangeExecution) execute(ctx context.Context, data []map[string]interface{}, transaction *sqlx.Tx) (result map[string]interface{}, err error) {

	var handler ExternalExchange

	switch exchangeExecution.ExchangeContract.TargetType {
	case "action":
		handler = newActionExchangeHandler(ctx, exchangeExecution.ExchangeContract, *exchangeExecution.cruds)
	default:
		contract := exchangeExecution.ExchangeContract
		if contract.Attributes["event_handler"] == true && len(data) == 1 {
			resource := (*exchangeExecution.cruds)[StringOrEmpty(data[0]["__type"])]
			if resource == nil {
				return nil, fmt.Errorf("event source resource is unavailable")
			}
			context := schemaEventRenderContext(data[0], resource.envMap, contract.User.UserReferenceId.String())
			context["user"].(map[string]interface{})["email"] = StringOrEmpty(data[0]["__event_user_email"])
			resolved, resolveErr := schemaEventValue(contract.TargetAttributes, context)
			if resolveErr != nil {
				return nil, resolveErr
			}
			contract.TargetAttributes = resolved.(map[string]interface{})
		}
		handler, err = NewRestExchangeHandler(contract)
		if err != nil {
			return nil, fmt.Errorf("unknown data exchange target [%s]: %w", exchangeExecution.ExchangeContract.TargetType, err)
		}
	}

	//targetAttrs := exchangeExecution.ExchangeContract.TargetAttributes
	//
	//for k, v := range targetAttrs {
	//	inFields[k] = v
	//}

	for _, row := range data {
		result, err = handler.ExecuteTarget(row, transaction)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to execute target for [%v]", row["__type"])
		}
	}

	return result, err
}

func NewExchangeExecution(exchange ExchangeContract, cruds *map[string]*DbResource) *ExchangeExecution {

	return &ExchangeExecution{
		ExchangeContract: exchange,
		cruds:            cruds,
	}
}

func exchangeSessionUser(cruds map[string]*DbResource, userID int64, transaction *sqlx.Tx) (*auth.SessionUser, error) {
	userResource := cruds[USER_ACCOUNT_TABLE_NAME]
	if userResource == nil {
		return nil, fmt.Errorf("user_account resource is unavailable")
	}
	user, _, err := userResource.GetSingleRowById(USER_ACCOUNT_TABLE_NAME, userID, nil, transaction)
	if err != nil {
		return nil, fmt.Errorf("load user_account [%d]: %w", userID, err)
	}
	userReferenceID := daptinid.InterfaceToDIR(user["reference_id"])
	if userReferenceID == daptinid.NullReferenceId {
		return nil, fmt.Errorf("user_account [%d] has no reference_id", userID)
	}
	groups, err := auth.LoadUserGroups(transaction, userID, userReferenceID)
	if err != nil {
		return nil, fmt.Errorf("load groups for user_account [%d]: %w", userID, err)
	}
	authVersion := int64(1)
	if user[auth.AuthVersionColumn] != nil {
		authVersion, err = ResourceRowInt64(user[auth.AuthVersionColumn])
		if err != nil {
			return nil, fmt.Errorf("invalid auth_version for user_account [%d]: %w", userID, err)
		}
	}
	return &auth.SessionUser{
		UserId:          userID,
		UserReferenceId: userReferenceID,
		Groups:          groups,
		AuthVersion:     auth.AuthVersionOrDefault(authVersion),
	}, nil
}
