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
		return api2go.ColumnInfo{Name: name, ColumnName: name, ColumnType: kind, DataType: datatype, IsNullable: nullable, IsIndexed: name == "state" || name == "node_id" || name == "deadline_at" || name == "setup_until"}
	}
	StandardTables = append(StandardTables,
		table_info.TableInfo{TableName: "rtc_room", DefaultGroups: adminsGroup,
			DefaultPermission: auth.UserCRUD | auth.UserExecute,
			Columns: []api2go.ColumnInfo{col("name", "label", "varchar(200)", false),
				{Name: "enable", ColumnName: "enable", ColumnType: "truefalse", DataType: "bool", DefaultValue: "false"}}},
		table_info.TableInfo{TableName: "rtc_session", DefaultGroups: adminQueueGroup,
			DefaultPermission: auth.UserRead | auth.UserPeek | auth.UserExecute | auth.UserRefer | auth.UserUpdate,
			Columns: []api2go.ColumnInfo{
				{Name: "operation_key", ColumnName: "operation_key", ColumnType: "label", DataType: "varchar(64)", IsUnique: true, ExcludeFromApi: true},
				{Name: "topology", ColumnName: "topology", ColumnType: "label", DataType: "varchar(8)", DefaultValue: "'sfu'"},
				col("source_key", "label", "varchar(36)", true),
				col("node_key", "label", "varchar(36)", true), col("generation", "label", "varchar(36)", true),
				col("state", "label", "varchar(30)", false), col("node_id", "label", "varchar(36)", false),
				col("deadline_at", "datetime", "timestamp", false), col("setup_until", "datetime", "timestamp", false),
				col("started_at", "datetime", "timestamp", true), col("reason", "label", "varchar(80)", true),
				col("max_bytes", "measurement", "bigint", false), col("used_bytes", "measurement", "bigint", false),
				col("used_seconds", "measurement", "bigint", false),
				{Name: "relay_bytes", ColumnName: "relay_bytes", ColumnType: "measurement", DataType: "bigint", DefaultValue: "0"},
				{Name: "auth_version", ColumnName: "auth_version", ColumnType: "measurement", DataType: "bigint", ExcludeFromApi: true},
				{Name: "reservation_token", ColumnName: "reservation_token", ColumnType: "label", DataType: "varchar(36)", IsNullable: true, ExcludeFromApi: true},
			}})
	StandardRelations = append(StandardRelations, api2go.NewTableRelation("rtc_session", "belongs_to", "rtc_room"))
	for _, control := range []struct{ table, name string }{{"rtc_room", "join"}, {"rtc_room", "close"}, {"rtc_session", "close"}} {
		fields := []api2go.ColumnInfo{col(control.table+"_id", "alias", "varchar(36)", false)}
		attrs := map[string]interface{}{"subject": "~subject"}
		if control.name == "join" {
			fields = append(fields, col("request_id", "alias", "varchar(80)", false))
			attrs["request_id"] = "~request_id"
		}
		SystemActions = append(SystemActions, actionresponse.Action{Name: control.name, OnType: control.table,
			Label: control.name + " RTC", InFields: fields,
			OutFields: []actionresponse.Outcome{{Method: "EXECUTE", Type: control.table + "." + control.name, Attributes: attrs}}})
	}
}

type rtcWriteKey struct{}

// RTCLifecycleMiddleware keeps execution state backend-owned even when a caller
// is an administrator or a trusted wrapper action has temporary CRUD privilege.
type RTCLifecycleMiddleware struct{}

func (*RTCLifecycleMiddleware) String() string { return "RTCLifecycleMiddleware" }
func (*RTCLifecycleMiddleware) InterceptBefore(dr *DbResource, req *api2go.Request, rows []map[string]interface{}, tx *sqlx.Tx) ([]map[string]interface{}, error) {
	name := dr.tableInfo.TableName
	if (name == "rtc_peer" || strings.HasPrefix(name, "rtc_peer_") || name == "rtc_owner" || strings.HasPrefix(name, "rtc_owner_") || name == "rtc_session" || strings.HasPrefix(name, "rtc_session_") || name == "rtc_sub" || strings.HasPrefix(name, "rtc_sub_") || name == "rtc_link" || strings.HasPrefix(name, "rtc_link_") || name == "rtc_file" || strings.HasPrefix(name, "rtc_file_")) && req.PlainRequest.Context().Value(rtcWriteKey{}) != true {
		return nil, api2go.NewHTTPError(nil, "RTC sessions are controlled through named actions", http.StatusForbidden)
	}
	if name == "rtc_stream" && req.PlainRequest.Context().Value(rtcWriteKey{}) != true {
		if req.PlainRequest.Method == "POST" {
			return nil, api2go.NewHTTPError(nil, "publish RTC streams through named actions", 403)
		}
		if req.PlainRequest.Method != "DELETE" {
			for _, row := range rows {
				ref := daptinid.InterfaceToDIR(row["reference_id"])
				old, _, err := dr.GetSingleRowByReferenceIdWithTransaction(name, ref, nil, tx)
				if err != nil {
					return nil, err
				}
				if value, exists := row["encodings"]; exists {
					next, e := rtcEncodings(value)
					if e != nil {
						return nil, e
					}
					previous, e := rtcEncodings(old["encodings"])
					if e != nil {
						return nil, e
					}
					if len(next) != len(previous) {
						return nil, rtcError(403, "RTC encoding bindings are immutable")
					}
					for i := range next {
						if next[i] != previous[i] {
							return nil, rtcError(403, "RTC encoding bindings are immutable")
						}
					}
				}
				for _, key := range []string{"track_id", "kind", "state"} {
					if value, exists := row[key]; exists && value != old[key] {
						return nil, api2go.NewHTTPError(nil, "RTC publication bindings use named actions", 403)
					}
				}
				for _, key := range []string{"rtc_session_id", "rtc_room_id", "user_account_id"} {
					if value, exists := row[key]; exists && (daptinid.InterfaceToDIR(value) == daptinid.NullReferenceId || daptinid.InterfaceToDIR(value) != daptinid.InterfaceToDIR(old[key])) {
						return nil, api2go.NewHTTPError(nil, "RTC publication identity is immutable", 403)
					}
				}
			}
		}
	}
	return rows, nil
}
func (*RTCLifecycleMiddleware) InterceptAfter(dr *DbResource, _ *api2go.Request, rows []map[string]interface{}, _ *sqlx.Tx) ([]map[string]interface{}, error) {
	if dr.tableInfo.TableName == "rtc_session" || dr.tableInfo.TableName == "rtc_file" {
		public := make([]map[string]interface{}, len(rows))
		for i, row := range rows {
			copy := make(map[string]interface{}, len(row))
			for key, value := range row {
				if key != "operation_key" && key != "auth_version" && key != "reservation_token" && key != "request_key" {
					copy[key] = value
				}
			}
			public[i] = copy
		}
		return public, nil
	}
	return rows, nil
}

func rtcWriteContext(ctx context.Context, user *auth.SessionUser) context.Context {
	return context.WithValue(context.WithValue(WithMeteringInternal(ctx), "user", user), rtcWriteKey{}, true)
}
