package resource

import (
	"context"
	"net/http"
	"strings"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/table_info"
	"github.com/jmoiron/sqlx"
)

func init() {
	col := func(name, kind, datatype string, nullable bool) api2go.ColumnInfo {
		return api2go.ColumnInfo{Name: name, ColumnName: name, ColumnType: kind, DataType: datatype, IsNullable: nullable}
	}
	StandardTables = append(StandardTables, table_info.TableInfo{TableName: "media_job", DefaultGroups: adminQueueGroup,
		DefaultPermission: auth.UserRead | auth.UserPeek | auth.UserExecute | auth.UserDelete,
		Columns: []api2go.ColumnInfo{
			{Name: "request_key", ColumnName: "request_key", ColumnType: "label", DataType: "varchar(64)", IsUnique: true, ExcludeFromApi: true},
			col("operation", "label", "varchar(24)", false), col("state", "label", "varchar(24)", false), col("source_version", "measurement", "bigint", false),
			col("config", "json", "text", false), col("result", "json", "longtext", true), col("error", "label", "varchar(200)", true), col("deadline_at", "datetime", "timestamp", false),
			col("auth_version", "measurement", "bigint", false),
			{Name: "caption_ready", ColumnName: "caption_ready", ColumnType: "truefalse", DataType: "bool", DefaultValue: "false"},
			{Name: "caption_sequence", ColumnName: "caption_sequence", ColumnType: "measurement", DataType: "bigint", DefaultValue: "0"},
		}})
	StandardRelations = append(StandardRelations, api2go.NewTableRelation("media_job", "has_one", "rtc_session"), api2go.NewTableRelation("media_job", "has_one", "document"), api2go.NewTableRelation("media_job", "has_one", "rtc_stream"))
	for _, spec := range []struct{ table, name string }{{"rtc_session", "snapshot"}, {"rtc_session", "observe"}, {"rtc_session", "transcribe"}, {"document", "transcribe"}, {"rtc_stream", "snapshot"}, {"rtc_stream", "observe"}, {"rtc_stream", "transcribe"}, {"rtc_stream", "captions"}} {
		SystemActions = append(SystemActions, actionresponse.Action{Name: spec.name, OnType: spec.table, Label: spec.name + " media", InFields: []api2go.ColumnInfo{col(spec.table+"_id", "alias", "varchar(36)", false), col("request_id", "alias", "varchar(80)", false)},
			OutFields: []actionresponse.Outcome{{Type: "media." + spec.table + "." + spec.name, Method: "EXECUTE", Attributes: map[string]interface{}{"subject": "~subject", "request_id": "~request_id"}}}})
	}
	initRecording()
	// Delivery runs as the admitted account. The shared dispatcher still checks
	// job-table and private job-row Execute before this backend-owned workflow.
	processPermission := auth.UserRead | auth.UserExecute | auth.GuestExecute
	SystemActions = append(SystemActions,
		actionresponse.Action{Permission: &processPermission, Name: "process", OnType: "media_job", Label: "Process admitted media job", InFields: []api2go.ColumnInfo{col("media_job_id", "alias", "varchar(36)", false)}, OutFields: []actionresponse.Outcome{
			{Type: "__media_owner", Method: "SWITCH_USER", Attributes: map[string]interface{}{"user_reference_id": "~subject.user_account_id"}},
			{Type: "media.process", Method: "EXECUTE", Attributes: map[string]interface{}{"subject": "~subject"}},
		}},
		actionresponse.Action{Name: "cancel", OnType: "media_job", Label: "Cancel media job", InFields: []api2go.ColumnInfo{col("media_job_id", "alias", "varchar(36)", false)}, OutFields: []actionresponse.Outcome{{Type: "media.cancel", Method: "EXECUTE", Attributes: map[string]interface{}{"subject": "~subject"}}}},
	)
	// The existing exchange executor owns delivery, retries and leases. This job
	// row is domain progress, not another worker queue. Processing explicitly
	// switches to its immutable admitted owner before any source/provider access.
	SystemExchanges = append(SystemExchanges, ExchangeContract{Name: "__media_job_process", SourceType: "self", SourceAttributes: map[string]interface{}{},
		Attributes: map[string]interface{}{"name": "media_job", "hook": "after", "methods": []string{"post"}, "event_handler": true},
		TargetType: "action", TargetAttributes: map[string]interface{}{"type": "media_job", "action": "process", "attributes": map[string]interface{}{}}, Options: map[string]interface{}{}})
	SystemExchanges = append(SystemExchanges, ExchangeContract{Name: "__media_caption_next", SourceType: "self", SourceAttributes: map[string]interface{}{},
		Attributes: map[string]interface{}{"name": "media_job", "hook": "after", "methods": []string{"patch"}, "event_handler": true, "condition": "{{.operation}} == 'captions' && {{.state}} == 'pending' && {{.caption_ready}}"},
		TargetType: "action", TargetAttributes: map[string]interface{}{"type": "media_job", "action": "process", "attributes": map[string]interface{}{}}, Options: map[string]interface{}{}})

}

type mediaWriteKey struct{}
type MediaJobMiddleware struct{}

func (*MediaJobMiddleware) String() string { return "MediaJobMiddleware" }
func (*MediaJobMiddleware) InterceptBefore(dr *DbResource, req *api2go.Request, rows []map[string]interface{}, tx *sqlx.Tx) ([]map[string]interface{}, error) {
	name := dr.tableInfo.TableName
	if name == "media_job" && req.PlainRequest.Method == "DELETE" {
		for _, row := range rows {
			current, _, err := dr.GetSingleRowByReferenceIdWithTransaction(name, daptinid.InterfaceToDIR(row["reference_id"]), nil, tx)
			if err != nil {
				return nil, err
			}
			if current["operation"] == "record" && current["state"] == "pending" {
				return nil, rtcError(409, "stop or cancel a recording before deleting it")
			}
		}
	}
	if name == "media_job" || strings.HasPrefix(name, "media_job_") {
		if (req.PlainRequest.Method != "DELETE" || name != "media_job" || dr.isRelationshipMutation(req.PlainRequest)) && req.PlainRequest.Context().Value(mediaWriteKey{}) != true {
			return nil, api2go.NewHTTPError(nil, "media jobs are controlled through named actions", http.StatusForbidden)
		}
	}
	return rows, nil
}
func (*MediaJobMiddleware) InterceptAfter(dr *DbResource, _ *api2go.Request, rows []map[string]interface{}, _ *sqlx.Tx) ([]map[string]interface{}, error) {
	if dr.tableInfo.TableName == "media_job" {
		for i, row := range rows {
			copy := make(map[string]interface{}, len(row))
			for k, v := range row {
				if k != "request_key" && k != "reservation_token" {
					copy[k] = v
				}
			}
			rows[i] = copy
		}
	}
	return rows, nil
}
func mediaWriteContext(ctx context.Context, user *auth.SessionUser) context.Context {
	return context.WithValue(context.WithValue(ctx, "user", user), mediaWriteKey{}, true)
}
