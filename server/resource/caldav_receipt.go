package resource

import (
	encodingjson "encoding/json"
	"net/http"

	"github.com/artpar/api2go/v2"
	"github.com/jmoiron/sqlx"
)

// Keep the physical name for existing series-split receipts.
const calendarReceiptTable = "calendar_split"

func (b *DaptinDAVBackend) storeCalendarReceipt(key, fingerprint, requestPath string, result interface{}, tx *sqlx.Tx) error {
	encoded, err := encodingjson.Marshal(result)
	if err != nil {
		return err
	}
	model := api2go.NewApi2GoModelWithData(calendarReceiptTable, nil, 0, nil, map[string]interface{}{
		"operation_key": key, "request_hash": fingerprint, "receipt": string(encoded),
	})
	_, err = b.cruds[calendarReceiptTable].createAfterAuthorizationWithTransaction(model, b.request(http.MethodPost, requestPath), tx)
	return err
}
