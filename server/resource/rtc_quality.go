package resource

import (
	"context"
	stdjson "encoding/json"
	"io"
	"strings"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/jmoiron/sqlx"
)

type RTCEncoding struct {
	RID     string `json:"rid"`
	Bitrate int64  `json:"max_bitrate"`
}

func rtcEncodings(value interface{}) ([]RTCEncoding, error) {
	if value == nil || value == "" {
		return nil, nil
	}
	var raw []byte
	switch v := value.(type) {
	case string:
		raw = []byte(v)
	case []byte:
		raw = v
	default:
		var err error
		raw, err = stdjson.Marshal(value)
		if err != nil {
			return nil, err
		}
	}
	var result []RTCEncoding
	decoder := stdjson.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil {
		return nil, rtcError(400, "invalid RTP encodings")
	}
	if decoder.Decode(new(interface{})) != io.EOF {
		return nil, rtcError(400, "invalid RTP encodings")
	}
	if len(result) > 3 {
		return nil, rtcError(400, "at most three VP8 encodings are supported")
	}
	seen := map[string]bool{}
	previous := int64(0)
	for _, encoding := range result {
		if encoding.RID == "" || len(encoding.RID) > 16 || seen[encoding.RID] || encoding.Bitrate < 32000 || encoding.Bitrate > 8000000 || encoding.Bitrate <= previous {
			return nil, rtcError(400, "encoding RIDs must be unique with ascending bounded bitrates")
		}
		for _, c := range encoding.RID {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
				return nil, rtcError(400, "invalid RTP encoding RID")
			}
		}
		seen[encoding.RID] = true
		previous = encoding.Bitrate
	}
	return result, nil
}
func initQuality() {
	col := func(name, kind, typ string, nullable bool) api2go.ColumnInfo {
		return api2go.ColumnInfo{Name: name, ColumnName: name, ColumnType: kind, DataType: typ, IsNullable: nullable}
	}
	for i := range StandardTables {
		switch StandardTables[i].TableName {
		case "rtc_stream":
			StandardTables[i].Columns = append(StandardTables[i].Columns, col("encodings", "json", "text", true))
		case "rtc_sub":
			StandardTables[i].Columns = append(StandardTables[i].Columns, api2go.ColumnInfo{Name: "max_bitrate", ColumnName: "max_bitrate", ColumnType: "measurement", DataType: "bigint", DefaultValue: "2000000"}, col("max_rid", "label", "varchar(16)", true))
		}
	}
	for i := range SystemActions {
		a := &SystemActions[i]
		if a.OnType == "rtc_session" && a.Name == "publish" {
			a.InFields = append(a.InFields, col("encodings", "json", "text", true))
			a.OutFields[0].Attributes["encodings"] = "~encodings"
		}
	}
	SystemActions = append(SystemActions, actionresponse.Action{Name: "quality", OnType: "rtc_sub", Label: "Set subscription bitrate and layer ceiling", InFields: []api2go.ColumnInfo{col("rtc_sub_id", "alias", "varchar(36)", false), col("max_bitrate", "measurement", "bigint", false), col("max_rid", "alias", "varchar(16)", true)}, OutFields: []actionresponse.Outcome{{Type: "rtc_sub.quality", Method: "EXECUTE", Attributes: map[string]interface{}{"subject": "~subject", "max_bitrate": "~max_bitrate", "max_rid": "~max_rid"}}}})
}
func (s *RTCService) qualityControl(ctx context.Context, active *auth.SessionUser, ref daptinid.DaptinReferenceId, fields map[string]interface{}, tx *sqlx.Tx) (map[string]interface{}, error) {
	user, err := s.user(active, tx)
	if err != nil {
		return nil, err
	}
	row, err := s.row("rtc_sub", ref, tx)
	if err != nil {
		return nil, err
	}
	crud := s.cruds["rtc_sub"]
	table := crud.GetTablePermission("rtc_sub", tx)
	grant := crud.GetObjectPermissionByReferenceId("rtc_sub", ref, tx)
	if !table.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) || !grant.CanExecute(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
		return nil, rtcError(403, "RTC subscription quality denied")
	}
	id, err := ResourceRowInt64(row["rtc_session_id"])
	if err != nil {
		return nil, err
	}
	session, err := GetIdToReferenceIdWithTransaction("rtc_session", id, tx)
	if err != nil {
		return nil, err
	}
	if _, _, err = s.authorized(session, user, tx); err != nil {
		return nil, err
	}
	bitrate, err := ResourceRowInt64(fields["max_bitrate"])
	if n, ok := fields["max_bitrate"].(float64); ok && n >= 32000 && n <= 8000000 && n == float64(int64(n)) {
		bitrate, err = int64(n), nil
	}
	if err != nil || bitrate < 32000 || bitrate > 8000000 {
		return nil, rtcError(400, "max_bitrate must be between 32000 and 8000000")
	}
	rid := StringOrEmpty(fields["max_rid"])
	id, err = ResourceRowInt64(row["rtc_stream_id"])
	if err != nil {
		return nil, err
	}
	streamRef, err := GetIdToReferenceIdWithTransaction("rtc_stream", id, tx)
	if err != nil {
		return nil, err
	}
	stream, err := s.stream(streamRef, user, tx)
	if err != nil {
		return nil, err
	}
	if rid != "" {
		found := false
		for _, encoding := range stream.Encodings {
			found = found || encoding.RID == rid
		}
		if !found {
			return nil, rtcError(400, "max_rid must identify a declared encoding")
		}
	}
	updated, err := s.streamWrite(ctx, user, "rtc_sub", row, map[string]interface{}{"max_bitrate": bitrate, "max_rid": rid}, tx)
	if err == nil {
		s.notify(ctx)
	}
	return updated, err
}
