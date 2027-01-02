package main

import (
	"fmt"
	"net/http"
	"slices"
	"testing"
)

func TestDatetimeFilterRealE2E(t *testing.T) {
	t.Setenv("TZ", "Asia/Kolkata")
	const entity = "datetime_probe"
	fixture := startDaptinE2E(t, transportE2EDaptinOptions{schema: `
Tables:
  - TableName: datetime_probe
    IsTopLevel: true
    Permission: 2097151
    DefaultPermission: 2097151
    Columns:
      - Name: name
        DataType: varchar(100)
        ColumnType: label
      - Name: ordered_at
        DataType: datetime
        ColumnType: datetime
        IsIndexed: true
`})
	token := fixture.SignupAdmin(t)
	resourceURL := fixture.URL + "/api/" + entity
	for _, row := range []struct {
		name string
		at   string
	}{
		{"early", "2026-12-31T18:00:00Z"},
		{"whole", "2026-12-31T20:00:00Z"},
		{"fraction-before", "2026-12-31T20:00:00.123456788Z"},
		{"fraction-exact", "2027-01-01T01:30:00.123456789+05:30"},
		{"fraction-after", "2026-12-31T20:00:00.123456790Z"},
		{"late", "2026-12-31T21:00:00Z"},
	} {
		accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodPost, resourceURL, token,
			accessGroupsE2ERecordPayload(entity, "", map[string]interface{}{
				"name": row.name, "ordered_at": row.at,
			}), http.StatusCreated)
	}

	for _, test := range []struct {
		name     string
		operator string
		bound    string
		want     []string
	}{
		{"UTC whole second", "after", "2026-12-31T20:00:00Z", []string{"fraction-before", "fraction-exact", "fraction-after", "late"}},
		{"server-local whole second", "before", "2027-01-01 01:30:00", []string{"early"}},
		{"positive offset crosses midnight", "after", "2027-01-01T01:30:00+05:30", []string{"fraction-before", "fraction-exact", "fraction-after", "late"}},
		{"negative offset", "before", "2026-12-31T16:00:00-04:00", []string{"early"}},
		{"strict fractional lower bound", "more than", "2026-12-31T20:00:00.123456789Z", []string{"fraction-after", "late"}},
		{"strict fractional upper bound", "less than", "2027-01-01T01:30:00.123456789+05:30", []string{"early", "whole", "fraction-before"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			filter := fmt.Sprintf(`[{"column":"ordered_at","operator":%q,"value":%q}]`, test.operator, test.bound)
			response := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodGet,
				queryFilterE2EURL(resourceURL, filter)+"&sort=ordered_at", token, nil, http.StatusOK)
			rows := response.(map[string]interface{})["data"].([]interface{})
			var names []string
			for _, row := range rows {
				attrs := row.(map[string]interface{})["attributes"].(map[string]interface{})
				names = append(names, attrs["name"].(string))
			}
			if !slices.Equal(names, test.want) {
				t.Fatalf("%s %s returned %v, want %v", test.operator, test.bound, names, test.want)
			}
		})
	}

	for _, invalid := range []string{`"not-a-datetime"`, `true`} {
		filter := fmt.Sprintf(`[{"column":"ordered_at","operator":"after","value":%s}]`, invalid)
		response := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodGet,
			queryFilterE2EURL(resourceURL, filter), token, nil, http.StatusBadRequest)
		assertConstraintE2EError(t, response, "invalid datetime filter value for ordered_at", "not-a-datetime")
	}
}
