package resource

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/table_info"
	"github.com/doug-martin/goqu/v9"
	"github.com/jmoiron/sqlx"
)

// MediaStore adapts bounded media operations to the existing resource lifecycle.
// It never constructs permissions: all checks use PermissionInstance methods.
type MediaStore struct{ Cruds map[string]*DbResource }

func NewMediaStore(cruds map[string]*DbResource) *MediaStore { return &MediaStore{cruds} }
func (s *MediaStore) Begin(ctx context.Context) (*sqlx.Tx, error) {
	return s.Cruds["media_job"].BeginTransaction(ctx)
}

// MediaSessionUser reloads the selected server-created account's memberships.
// RTC and file media share this boundary; transient action elevation is not a
// grant to source bytes, destination records, or inference models.
func (dr *DbResource) MediaSessionUser(active *auth.SessionUser, tx *sqlx.Tx) (*auth.SessionUser, error) {
	if active == nil || active.UserReferenceId == daptinid.NullReferenceId {
		return nil, rtcError(401, "media requires authentication")
	}
	rows, err := GetLimitedOrderedRowsWithTransaction(USER_ACCOUNT_TABLE_NAME, []string{"id", "auth_version"}, "id", tx, 1, goqu.Ex{"reference_id": active.UserReferenceId[:]})
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, rtcError(401, "media account unavailable")
	}
	id, err := ResourceRowInt64(rows[0]["id"])
	if err != nil {
		return nil, err
	}
	version := auth.AuthVersionOrDefault(rows[0][auth.AuthVersionColumn])
	if active.AuthVersion != 0 && active.AuthVersion != version {
		return nil, rtcError(401, "media authentication revoked")
	}
	groups, err := auth.LoadUserGroups(tx, id, active.UserReferenceId)
	if err != nil {
		return nil, err
	}
	return &auth.SessionUser{UserId: id, UserReferenceId: active.UserReferenceId, AuthVersion: version, Groups: groups}, nil
}
func (s *MediaStore) User(active *auth.SessionUser, tx *sqlx.Tx) (*auth.SessionUser, error) {
	return s.Cruds["user_account"].MediaSessionUser(active, tx)
}
func (s *MediaStore) Read(table string, ref daptinid.DaptinReferenceId, user *auth.SessionUser, tx *sqlx.Tx) (map[string]interface{}, error) {
	crud := s.Cruds[table]
	if crud == nil || ref == daptinid.NullReferenceId {
		return nil, rtcError(404, "media resource unavailable")
	}
	tablePermission := crud.GetTablePermission(table, tx)
	rowPermission := crud.GetObjectPermissionByReferenceId(table, ref, tx)
	if !tablePermission.CanPeek(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !rowPermission.CanRead(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
		return nil, rtcError(403, "media source access denied")
	}
	row, _, err := crud.GetSingleRowByReferenceIdWithTransaction(table, ref, nil, tx)
	return row, err
}

// Source keeps source operation access separate from action-wrapper permission.
func (s *MediaStore) Source(table string, ref daptinid.DaptinReferenceId, user *auth.SessionUser, tx *sqlx.Tx) (map[string]interface{}, error) {
	row, err := s.Read(table, ref, user, tx)
	if err != nil {
		return nil, err
	}
	if table == "rtc_session" && row["topology"] == "p2p" {
		return nil, rtcError(400, "direct peer payloads are unavailable to media jobs")
	}
	crud := s.Cruds[table]
	grant := crud.GetObjectPermissionByReferenceId(table, ref, tx)
	tableGrant := crud.GetTablePermission(table, tx)
	if !tableGrant.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !grant.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !grant.CanRefer(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
		return nil, rtcError(403, "media source operation denied")
	}
	return row, nil
}
func (s *MediaStore) Model(name string, user *auth.SessionUser, tx *sqlx.Tx) error {
	refs, err := GetLimitedReferenceIdByWhereClauseWithTransaction("llm_model", tx, 1, goqu.Ex{"name": name})
	if err != nil {
		return err
	}
	if len(refs) != 1 {
		return rtcError(403, "media model unavailable")
	}
	crud := s.Cruds["llm_model"]
	grant := crud.GetObjectPermissionByReferenceId("llm_model", refs[0], tx)
	if !grant.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
		return rtcError(403, "media model access denied")
	}
	return nil
}
func (s *MediaStore) Create(ctx context.Context, user *auth.SessionUser, sourceTable string, source daptinid.DaptinReferenceId, version int64, operation, requestID string, settings map[string]interface{}, tx *sqlx.Tx) (map[string]interface{}, error) {
	if requestID == "" || len(requestID) > 80 {
		return nil, rtcError(400, "request_id must contain 1 to 80 bytes")
	}
	crud := s.Cruds["media_job"]
	grant := crud.GetTablePermission("media_job", tx)
	if !grant.CanCreate(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
		return nil, rtcError(403, "media job create denied")
	}
	sourcePermission := s.Cruds[sourceTable].GetObjectPermissionByReferenceId(sourceTable, source, tx)
	if !sourcePermission.CanRefer(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
		return nil, rtcError(403, "media source refer denied")
	}
	key := sha256.Sum256([]byte(user.UserReferenceId.String() + "/" + sourceTable + "/" + source.String() + "/" + operation + "/" + requestID))
	requestKey := hex.EncodeToString(key[:])
	refs, err := GetLimitedReferenceIdByWhereClauseWithTransaction("media_job", tx, 1, goqu.Ex{"request_key": requestKey})
	if err != nil {
		return nil, err
	}
	if len(refs) != 0 {
		existing, err := s.Read("media_job", refs[0], user, tx)
		if err != nil {
			return nil, err
		}
		previous, err := ResourceRowInt64(existing["source_version"])
		if err != nil || previous != version {
			return nil, rtcError(409, "media request_id was used with a different source version")
		}
		return existing, nil
	}
	meter := NewMeteringService(&s.Cruds)
	metering := MeteringContext{User: user, RequestID: "media/" + requestKey, RequestType: "media_job", EntityType: "media_job", Method: "POST", Metering: &table_info.MeteringConfig{Enabled: true, MeterType: "media_jobs", CostExpr: "1"}}
	decision, err := meter.Admit(metering, tx)
	if err != nil {
		return nil, err
	}
	attrs := map[string]interface{}{"request_key": requestKey, "operation": operation, "state": "pending", "source_version": version, "auth_version": user.AuthVersion, "config": settings, "deadline_at": time.Now().Add(10 * time.Minute), sourceTable + "_id": source.String()}
	req := api2go.Request{PlainRequest: (&http.Request{Method: "POST", URL: &url.URL{Path: "/api/media_job"}}).WithContext(mediaWriteContext(ctx, user))}
	response, err := crud.createAfterAuthorizationWithTransaction(api2go.NewApi2GoModelWithData("media_job", crud.tableInfo.Columns, int64(crud.tableInfo.DefaultPermission), crud.tableInfo.Relations, attrs), req, tx)
	if err != nil {
		return nil, err
	}
	if err = meter.Complete(metering, decision, tx); err != nil {
		return nil, err
	}
	return response.Result().(api2go.Api2GoModel).GetAllAsAttributes(), nil
}
func (s *MediaStore) Update(ctx context.Context, user *auth.SessionUser, row, attrs map[string]interface{}, tx *sqlx.Tx) (map[string]interface{}, error) {
	if err := s.settleRecording(user, row, attrs, tx); err != nil {
		return nil, err
	}
	crud := s.Cruds["media_job"]
	model := api2go.NewApi2GoModelWithData("media_job", crud.tableInfo.Columns, int64(crud.tableInfo.DefaultPermission), crud.tableInfo.Relations, row)
	model.SetAttributes(attrs)
	req := api2go.Request{PlainRequest: (&http.Request{Method: "PATCH", URL: &url.URL{Path: "/api/media_job/" + daptinid.InterfaceToDIR(row["reference_id"]).String()}}).WithContext(mediaWriteContext(ctx, user))}
	response, err := crud.updateAfterAuthorizationWithTransaction(model, req, tx)
	if err != nil {
		return nil, err
	}
	return response.Result().(api2go.Api2GoModel).GetAllAsAttributes(), nil
}
func (s *MediaStore) DocumentBytes(ctx context.Context, ref daptinid.DaptinReferenceId, user *auth.SessionUser, version int64, max int64) ([]byte, error) {
	tx, err := s.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	row, err := s.Source("document", ref, user, tx)
	if err != nil {
		return nil, err
	}
	current, err := ResourceRowInt64(row["version"])
	if err != nil {
		return nil, err
	}
	if current != version {
		return nil, rtcError(409, "media source version changed")
	}
	files, err := assetColumnFiles(row["document_content"])
	if err != nil || len(files) != 1 {
		return nil, errors.New("media requires exactly one document attachment")
	}
	size, err := ResourceRowInt64(files[0]["size"])
	// JSON attachment metadata decodes numbers as float64. Keep the bounded
	// conversion local rather than broadening the resource integer contract.
	if number, ok := files[0]["size"].(float64); ok && number > 0 && number <= float64(max) && number == float64(int64(number)) {
		size, err = int64(number), nil
	}
	if err != nil || size <= 0 || size > max {
		return nil, rtcError(413, "media source exceeds byte limit")
	}
	// Resolve through the existing asset cache with a bounded read, after row
	// authorization. Names and paths come only from persisted attachment metadata.
	folder := s.Cruds["document"].AssetFolderCache["document"]["document_content"]
	if folder == nil {
		return nil, rtcError(503, "document asset storage is not configured")
	}
	name, ok := files[0]["src"].(string)
	if !ok || name == "" {
		return nil, errors.New("media attachment has no stored source")
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	file, err := folder.GetFileByNameContext(ctx, name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return readMediaBytes(file, max)
}
func readMediaBytes(reader io.Reader, max int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, rtcError(413, "media source exceeds byte limit")
	}
	return data, nil
}
