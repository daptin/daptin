package resource

import (
	stdjson "encoding/json"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/artpar/api2go/v2"
)

var decimalWritePattern = regexp.MustCompile(`^[+-]?(\d+(\.\d*)?|\.\d+)([eE][+-]?\d+)?$`)

func validateNumericWrite(column api2go.ColumnInfo, columnType string, value interface{}, rules []string) error {
	if value == nil || column.IsForeignKey {
		return nil
	}

	var parsed interface{}
	var valid bool
	bits := integerWriteBits(column.DataType)
	if columnType == "rating" {
		bits = 32
	}
	if bits != 0 {
		parsed, valid = integerWriteValue(value, bits)
	} else {
		number := numericWriteText(value)
		if decimalWritePattern.MatchString(number) {
			var err error
			parsed, err = strconv.ParseFloat(number, 64)
			valid = err == nil
		}
	}
	if valid && len(rules) != 0 {
		valid = ValidatorInstance.Var(parsed, strings.Join(rules, ",")) == nil
	}

	if valid {
		return nil
	}

	message := "invalid numeric value for " + column.ColumnName
	httpErr := api2go.NewHTTPError(nil, message, http.StatusUnprocessableEntity)
	field := strings.NewReplacer("~", "~0", "/", "~1").Replace(column.ColumnName)
	httpErr.Errors = []api2go.Error{{
		Status: "422",
		Code:   "invalid_numeric_value",
		Title:  message,
		Source: &api2go.ErrorSource{Pointer: "/data/attributes/" + field},
	}}
	return httpErr
}

func numericWriteText(value interface{}) string {
	switch number := value.(type) {
	case string:
		return strings.TrimSpace(number)
	case stdjson.Number, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return fmt.Sprint(number)
	default:
		return ""
	}
}

func integerWriteBits(dataType string) int {
	base, _, _ := strings.Cut(strings.ToLower(dataType), "(")
	switch strings.TrimSpace(base) {
	case "tinyint":
		return 8
	case "smallint", "int2", "smallserial":
		return 16
	case "mediumint":
		return 24
	case "int", "integer", "int4", "serial":
		return 32
	case "bigint", "int8", "bigserial":
		return 64
	default:
		return 0
	}
}

func integerWriteValue(value interface{}, bits int) (int64, bool) {
	switch number := value.(type) {
	case float32:
		return integerWriteValue(float64(number), bits)
	case float64:
		limit := math.Ldexp(1, bits-1)
		if number >= -limit && number < limit && math.Trunc(number) == number {
			return int64(number), true
		}
		return 0, false
	default:
		integer, err := strconv.ParseInt(numericWriteText(value), 10, bits)
		return integer, err == nil
	}
}
