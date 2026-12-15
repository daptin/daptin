package actions

import (
	"context"
	"net/http"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/assetcachepojo"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/resource"
	"github.com/jmoiron/sqlx"
)

const cloudStoreReadCheckTimeout = 5 * time.Second

type cloudStoreReadCheckActionPerformer struct {
	cruds map[string]*resource.DbResource
}

func NewCloudStoreReadCheckActionPerformer(cruds map[string]*resource.DbResource) actionresponse.ActionPerformerInterface {
	return &cloudStoreReadCheckActionPerformer{cruds: cruds}
}

func (p *cloudStoreReadCheckActionPerformer) Name() string { return "cloudstore.read.check" }

func (p *cloudStoreReadCheckActionPerformer) DoAction(_ actionresponse.Outcome, fields map[string]interface{}, tx *sqlx.Tx) (api2go.Responder, []actionresponse.ActionResponse, []error) {
	ref := daptinid.InterfaceToDIR(fields["cloud_store_id"])
	if ref == daptinid.NullReferenceId {
		return nil, nil, []error{api2go.NewHTTPError(nil, "cloud_store_id is required", http.StatusBadRequest)}
	}
	store, err := p.cruds["cloud_store"].GetCloudStoreByReferenceId(ref, tx)
	if err != nil || store.ReferenceId != ref {
		return nil, nil, []error{api2go.NewHTTPError(nil, "saved cloud store is unavailable", http.StatusServiceUnavailable)}
	}

	folder := assetcachepojo.AssetFolderCache{CloudStore: store}
	if store.StoreType != "local" && store.CredentialName != "" {
		credential, err := p.cruds["credential"].GetCredentialByName(store.CredentialName, tx)
		if err != nil || credential == nil || credential.DataMap == nil {
			return p.result(ref, assetcachepojo.CloudStoreConfigurationInvalid)
		}
		folder.Credentials = credential.DataMap
	}

	ctx := context.Background()
	if request, ok := fields["httpRequest"].(*http.Request); ok && request != nil {
		ctx = request.Context()
	}
	ctx, cancel := context.WithTimeout(ctx, cloudStoreReadCheckTimeout)
	defer cancel()

	return p.result(ref, folder.CheckStoredRoot(ctx))
}

func (p *cloudStoreReadCheckActionPerformer) result(ref daptinid.DaptinReferenceId, status assetcachepojo.CloudStoreReadStatus) (api2go.Responder, []actionresponse.ActionResponse, []error) {
	return nil, []actionresponse.ActionResponse{resource.NewActionResponse(p.Name(), map[string]interface{}{
		"reference_id": ref.String(),
		"status":       string(status),
	})}, nil
}
