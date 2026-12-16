package actions

import (
	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/resource"
	"github.com/jmoiron/sqlx"
	"github.com/pkg/errors"
)

// becomeAdminActionPerformer daptin action implementation
type becomeAdminActionPerformer struct {
	cruds   map[string]*resource.DbResource
	restart *resource.RuntimeRestart
}

// Name of the action
func (d *becomeAdminActionPerformer) Name() string {
	return "__become_admin"
}

// becomeAdminActionPerformer Perform action and try to make the current user the admin of the system
// Checks CanBecomeAdmin and then invokes BecomeAdmin if true
func (d *becomeAdminActionPerformer) DoAction(request actionresponse.Outcome, inFieldMap map[string]interface{}, transaction *sqlx.Tx) (api2go.Responder, []actionresponse.ActionResponse, []error) {

	if !d.cruds["world"].CanBecomeAdmin(transaction) {
		return nil, nil, []error{errors.New("Unauthorized")}
	}
	u := inFieldMap["user"]
	if u == nil {
		return nil, nil, []error{errors.New("Unauthorized")}
	}
	user := u.(map[string]interface{})

	responseAttrs := make(map[string]interface{})

	var actionResponse actionresponse.ActionResponse
	if d.cruds["world"].BecomeAdmin(user["id"].(int64), transaction) {
		if err := d.restart.Request(transaction); err != nil {
			return nil, nil, []error{err}
		}
		commitError := transaction.Commit()
		if commitError != nil {
			return nil, nil, []error{commitError}
		}
		resource.NotifyRuntimeRestart(d.cruds["world"].PubSub)
		responseAttrs["location"] = "/"
		responseAttrs["window"] = "self"
		responseAttrs["delay"] = 7000
		actionResponse = resource.NewActionResponse("client.redirect", responseAttrs)
		userRefId := daptinid.InterfaceToDIR(user["reference_id"])
		resource.InvalidateAdminCacheForUser(userRefId)
	} else {
		rollbackError := transaction.Rollback()
		resource.CheckErr(rollbackError, "failed to rollback")
	}

	return nil, []actionresponse.ActionResponse{actionResponse, {
		ResponseType: "Restart",
		Attributes:   nil,
	}}, nil
}

// Create a new action performer for becoming administrator action
func NewBecomeAdminPerformer(cruds map[string]*resource.DbResource, restart *resource.RuntimeRestart) (actionresponse.ActionPerformerInterface, error) {
	if restart == nil {
		return nil, errors.New("runtime restart service is required")
	}
	return &becomeAdminActionPerformer{cruds: cruds, restart: restart}, nil
}
