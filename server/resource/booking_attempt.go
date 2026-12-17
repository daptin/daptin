package resource

import (
	"crypto/hmac"
	encodingjson "encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/statementbuilder"
	"github.com/doug-martin/goqu/v9"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

const (
	bookingAttemptTable         = "booking_fence"
	maxBookingAttemptRejections = 4096
)

type bookingAttempt struct {
	start                time.Time
	name, email, answers string
	hash, requestHash    string
}

func bookingAttemptHash(scope daptinid.DaptinReferenceId, value interface{}) (string, error) {
	key, err := uuid.Parse(StringOrEmpty(value))
	if err != nil || key.Version() != 4 {
		return "", bookingHTTP(http.StatusBadRequest, "attempt_key must be a UUIDv4")
	}
	return bookingHash(scope.String(), key.String()), nil
}

func (a *bookableAction) retryableChange(fields, row, page map[string]interface{}, owner *auth.SessionUser, tx *sqlx.Tx) (map[string]interface{}, error) {
	ref := bookingRef(row["reference_id"])
	key, err := bookingAttemptHash(ref, fields["attempt_key"])
	if err != nil {
		return nil, err
	}
	// A reservation fence and a booking change can use the same UUID.
	key = bookingHash("booking-change", key)
	requestHash := bookingHash(a.name)
	if a.name == "reschedule" {
		start, err := bookingTime(StringOrEmpty(fields["start"]))
		if err != nil {
			return nil, err
		}
		requestHash = bookingHash(a.name, start.Format(time.RFC3339Nano))
	}

	// The booking row stays locked until the caller commits both the change and its receipt.
	attempt, err := readBookingAttempt(tx, bookingAttemptTable, key, true)
	if err != nil {
		return nil, err
	}
	if attempt != nil {
		if StringOrEmpty(attempt["request_hash"]) != requestHash {
			return nil, bookingHTTP(http.StatusConflict, "attempt key was used for another request")
		}
		var result map[string]interface{}
		if err := encodingjson.Unmarshal([]byte(StringOrEmpty(attempt["receipt"])), &result); err != nil {
			return nil, err
		}
		if result == nil {
			return nil, errors.New("booking change receipt is missing")
		}
		result["token"] = a.token(ref)
		return result, nil
	}

	result, err := a.change(fields, row, page, owner, tx)
	if err != nil {
		return nil, err
	}
	receipt := maps.Clone(result)
	delete(receipt, "token")
	encoded, err := encodingjson.Marshal(receipt)
	if err != nil {
		return nil, err
	}
	crud := a.cruds[bookingAttemptTable]
	model := api2go.NewApi2GoModelWithData(bookingAttemptTable, nil, int64(crud.TableInfo().DefaultPermission), nil, map[string]interface{}{
		"bookable_ref": bookingRef(page["reference_id"]).String(),
		"attempt_hash": key, "request_hash": requestHash, "receipt": string(encoded),
	})
	req := bookingRequest(bookingContext(fields), http.MethodPost, "/api/"+bookingAttemptTable, owner)
	if _, err := crud.createAfterAuthorizationWithTransaction(model, req, tx); err != nil {
		return nil, err
	}
	return result, nil
}

func parseBookingAttempt(page daptinid.DaptinReferenceId, fields map[string]interface{}) (bookingAttempt, error) {
	hash, err := bookingAttemptHash(page, fields["attempt_key"])
	if err != nil {
		return bookingAttempt{}, err
	}
	start, err := bookingTime(StringOrEmpty(fields["start"]))
	if err != nil {
		return bookingAttempt{}, err
	}
	name := strings.TrimSpace(StringOrEmpty(fields["guest_name"]))
	email := strings.ToLower(strings.TrimSpace(StringOrEmpty(fields["guest_email"])))
	if len(name) == 0 || len(name) > 200 || len(email) > 200 {
		return bookingAttempt{}, bookingHTTP(http.StatusBadRequest, "invalid guest details")
	}
	address, err := mail.ParseAddress(email)
	if err != nil || address.Address != email {
		return bookingAttempt{}, bookingHTTP(http.StatusBadRequest, "invalid guest email")
	}
	answers, _, err := canonicalBookingAnswers(fields["answers"])
	if err != nil {
		return bookingAttempt{}, err
	}
	return bookingAttempt{
		start: start, name: name, email: email, answers: answers, hash: hash,
		requestHash: bookingHash(page.String(), start.Format(time.RFC3339Nano), name, email, answers),
	}, nil
}

func bookingAttemptRows(hash string, locked bool, tx *sqlx.Tx) (booking, rejection map[string]interface{}, err error) {
	booking, err = readBookingAttempt(tx, "booking", hash, locked)
	if err != nil || booking != nil {
		return booking, nil, err
	}
	rejection, err = readBookingAttempt(tx, bookingAttemptTable, hash, locked)
	return nil, rejection, err
}

func readBookingAttempt(tx *sqlx.Tx, table, hash string, locked bool) (map[string]interface{}, error) {
	rows, err := readBookingRows(tx, table, goqu.Ex{"attempt_hash": hash}, 2, locked)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, errors.New("booking attempt is not unique")
	}
	return rows[0], nil
}

func readBookingRows(tx *sqlx.Tx, table string, match goqu.Ex, limit uint, locked bool, columns ...interface{}) ([]map[string]interface{}, error) {
	query := statementbuilder.Squirrel.From(table).Select(columns...).Where(match).Limit(limit).Prepared(true)
	if locked && tx.DriverName() == "mysql" {
		// With InnoDB, locking reads see changes committed while waiting for the bookable lock.
		query = query.ForUpdate(goqu.Wait)
	}
	statement, args, err := query.ToSQL()
	if err != nil {
		return nil, err
	}
	rows, err := tx.Queryx(statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result, err := RowsToMap(rows, table)
	if err != nil {
		return nil, err
	}
	return result, rows.Err()
}

func bookingAttemptOutcome(page map[string]interface{}, attempt bookingAttempt, locked bool, tx *sqlx.Tx) (map[string]interface{}, bool, error) {
	booking, rejection, err := bookingAttemptRows(attempt.hash, locked, tx)
	if err != nil {
		return nil, false, err
	}
	row := booking
	if row == nil {
		row = rejection
	}
	if row != nil && hmac.Equal([]byte(StringOrEmpty(row["request_hash"])), []byte(attempt.requestHash)) {
		return booking, rejection != nil, nil
	}
	if !bookingBool(page["published"]) {
		return nil, false, bookingHTTP(http.StatusNotFound, "bookable not found")
	}
	if row != nil {
		return nil, false, bookingHTTP(http.StatusConflict, "attempt key was used for another request")
	}
	return nil, false, nil
}

func (a *bookableAction) resolveAttempt(fields map[string]interface{}, tx *sqlx.Tx) (map[string]interface{}, error) {
	fence := a.name == "fence_attempt"
	pageRef := bookingRef(fields["bookable_ref"])
	page, err := a.loadPage(pageRef, fence, false, tx)
	if err != nil {
		return nil, err
	}
	attempt, err := parseBookingAttempt(pageRef, fields)
	if err != nil {
		if !bookingBool(page["published"]) {
			return nil, bookingHTTP(http.StatusNotFound, "bookable not found")
		}
		return nil, err
	}
	booking, rejected, err := bookingAttemptOutcome(page, attempt, fence, tx)
	if err != nil {
		return nil, err
	}
	if booking != nil {
		result, err := a.bookingResult(booking, page)
		if err != nil {
			return nil, err
		}
		result["attempt_state"] = "committed"
		return result, nil
	}
	if !rejected && fence {
		owner, err := a.owner(page, tx)
		if err != nil {
			return nil, err
		}
		if err := a.rejectBookingAttempt(bookingRequest(bookingContext(fields), http.MethodPost, "/api/"+bookingAttemptTable, owner), pageRef, attempt, tx); err != nil {
			return nil, err
		}
		rejected = true
	}
	state := "unknown"
	if rejected {
		state = "rejected"
	}
	return map[string]interface{}{"attempt_state": state}, nil
}

func (a *bookableAction) rejectBookingAttempt(req api2go.Request, page daptinid.DaptinReferenceId, attempt bookingAttempt, tx *sqlx.Tx) error {
	records, err := readBookingRows(tx, bookingAttemptTable, goqu.Ex{"bookable_ref": page.String(), "receipt": nil}, maxBookingAttemptRejections, true, "id")
	if err != nil {
		return err
	}
	if len(records) >= maxBookingAttemptRejections {
		return bookingHTTP(http.StatusTooManyRequests, "reservation attempt rejection limit reached")
	}
	crud := a.cruds[bookingAttemptTable]
	model := api2go.NewApi2GoModelWithData(bookingAttemptTable, nil, int64(crud.TableInfo().DefaultPermission), nil, map[string]interface{}{
		"bookable_ref": page.String(), "attempt_hash": attempt.hash, "request_hash": attempt.requestHash,
	})
	_, err = crud.createAfterAuthorizationWithTransaction(model, req, tx)
	return err
}
