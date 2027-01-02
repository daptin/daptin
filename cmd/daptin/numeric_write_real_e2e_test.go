package main

import (
	"maps"
	"net/http"
	"testing"
)

func TestNumericWriteRealE2E(t *testing.T) {
	const entity = "numeric_probe"
	fixture := startDaptinE2E(t, transportE2EDaptinOptions{schema: `
Tables:
  - TableName: numeric_probe
    IsTopLevel: true
    Permission: 2097151
    DefaultPermission: 2097151
    Columns:
      - Name: price_per_kg
        DataType: double
        ColumnType: decimal
      - Name: stock_kg
        DataType: int(11)
        ColumnType: measurement
      - Name: rating
        DataType: int(4)
        ColumnType: rating
      - Name: temperature
        DataType: float(7,4)
        ColumnType: float
      - Name: month
        DataType: int(4)
        ColumnType: month
      - Name: year
        DataType: int(4)
        ColumnType: year
      - Name: minute
        DataType: int(4)
        ColumnType: minute
      - Name: hour
        DataType: int(4)
        ColumnType: hour
      - Name: latitude
        DataType: float(7,4)
        ColumnType: location.latitude
      - Name: longitude
        DataType: float(7,4)
        ColumnType: location.longitude
      - Name: altitude
        DataType: float(7,4)
        ColumnType: location.altitude
`})
	token := fixture.SignupAdmin(t)
	url := fixture.URL + "/api/" + entity
	request := func(method, path string, payload interface{}, status int) interface{} {
		t.Helper()
		return accessGroupsE2ERequestJSON(t, fixture.Client, method, path, token, payload, status)
	}
	initial := map[string]interface{}{
		"price_per_kg": 4.25, "stock_kg": float64(12), "rating": float64(0), "temperature": 2.125,
		"month": float64(1), "year": float64(100), "minute": float64(0), "hour": float64(0),
		"latitude": -90.0, "longitude": -180.0, "altitude": 250.5,
	}
	update := map[string]interface{}{
		"price_per_kg": "8.75", "stock_kg": "99", "rating": "10", "temperature": "16.75",
		"month": "12", "year": "2100", "minute": "59", "hour": "23",
		"latitude": "90", "longitude": "180", "altitude": "251.5",
	}
	invalid := []struct {
		field string
		value interface{}
	}{
		{"price_per_kg", "not-a-number"},
		{"price_per_kg", "NaN"},
		{"price_per_kg", true},
		{"stock_kg", "ten"},
		{"stock_kg", "12 kg"},
		{"stock_kg", "NA"},
		{"stock_kg", 1.5},
		{"stock_kg", "2147483648"},
		{"rating", "excellent"},
		{"rating", 4.5},
		{"rating", -1},
		{"rating", 11},
		{"temperature", "warm"},
		{"temperature", "Inf"},
		{"month", "invalid"},
		{"month", 0},
		{"month", 13},
		{"year", "invalid"},
		{"year", 99},
		{"year", 2101},
		{"minute", "invalid"},
		{"minute", -1},
		{"minute", 60},
		{"hour", "invalid"},
		{"hour", -1},
		{"hour", 24},
		{"latitude", "invalid"},
		{"latitude", -90.1},
		{"latitude", "90.1"},
		{"longitude", "invalid"},
		{"longitude", -180.1},
		{"longitude", "180.1"},
		{"altitude", "invalid"},
	}
	for _, test := range invalid {
		attrs := maps.Clone(initial)
		attrs[test.field] = test.value
		failure := request(http.MethodPost, url, accessGroupsE2ERecordPayload(entity, "", attrs), http.StatusUnprocessableEntity)
		assertConstraintE2EReference(t, failure, "invalid_numeric_value", "/data/attributes/"+test.field)
	}
	list := request(http.MethodGet, url, nil, http.StatusOK).(map[string]interface{})
	if rows, ok := list["data"].([]interface{}); !ok || len(rows) != 0 {
		t.Fatalf("rejected creates left data: %#v", list["data"])
	}

	created := request(http.MethodPost, url, accessGroupsE2ERecordPayload(entity, "", initial), http.StatusCreated)
	id := accessGroupsE2EResourceID(t, created)
	recordURL := url + "/" + id
	record := request(http.MethodGet, recordURL, nil, http.StatusOK).(map[string]interface{})
	version := record["data"].(map[string]interface{})["attributes"].(map[string]interface{})["version"]
	expected := maps.Clone(initial)
	expected["version"] = version
	update["version"] = version
	for _, test := range invalid {
		attrs := maps.Clone(update)
		attrs[test.field] = test.value
		failure := request(http.MethodPatch, recordURL, accessGroupsE2ERecordPayload(entity, id, attrs), http.StatusUnprocessableEntity)
		assertConstraintE2EReference(t, failure, "invalid_numeric_value", "/data/attributes/"+test.field)
		assertConformationE2EAttributes(t, request(http.MethodGet, recordURL, nil, http.StatusOK), expected)
	}
	request(http.MethodPatch, recordURL, accessGroupsE2ERecordPayload(entity, id, update), http.StatusOK)
	assertConformationE2EAttributes(t, request(http.MethodGet, recordURL, nil, http.StatusOK), map[string]interface{}{
		"price_per_kg": 8.75, "stock_kg": float64(99), "rating": float64(10), "temperature": 16.75,
		"month": float64(12), "year": float64(2100), "minute": float64(59), "hour": float64(23),
		"latitude": 90.0, "longitude": 180.0, "altitude": 251.5,
	})
}
