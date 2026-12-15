package resource

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	encodingjson "encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/doug-martin/goqu/v9"
	"github.com/emersion/go-ical"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/mattn/go-sqlite3"
)

const calendarSplitReceiptTable = "calendar_split"

type calendarSplitAction struct {
	cruds map[string]*DbResource
}

func NewCalendarSplitAction(cruds map[string]*DbResource) actionresponse.ActionPerformerInterface {
	return &calendarSplitAction{cruds: cruds}
}

func (*calendarSplitAction) Name() string { return "calendar.split_series" }

type calendarSplitRequest struct {
	Collection, Event           daptinid.DaptinReferenceId
	Operation                   string
	ETag, Slot, Name, Successor string
}

type calendarSplitObject struct {
	ReferenceID string `json:"reference_id"`
	Href        string `json:"href"`
	ETag        string `json:"etag"`
}

type calendarSplitResult struct {
	OperationID string              `json:"operation_id"`
	Source      calendarSplitObject `json:"source"`
	Successor   calendarSplitObject `json:"successor"`
}

func (a *calendarSplitAction) DoAction(_ actionresponse.Outcome, fields map[string]interface{}, tx *sqlx.Tx) (api2go.Responder, []actionresponse.ActionResponse, []error) {
	caller := *fields["sessionUser"].(*auth.SessionUser)
	input, err := parseCalendarSplitRequest(fields)
	if err != nil {
		return nil, nil, []error{err}
	}
	ctx := context.Background()
	if request, ok := fields["httpRequest"].(*http.Request); ok && request != nil {
		ctx = request.Context()
	}
	result, err := a.cruds[calendarCollectionTable].splitRecurringCalendarSeries(ctx, caller, input, tx)
	if err != nil {
		var busy sqlite3.Error
		if errors.As(err, &busy) && (busy.Code == sqlite3.ErrBusy || busy.Code == sqlite3.ErrLocked) {
			err = api2go.NewHTTPError(nil, "calendar write is busy; retry with the same operation_id", http.StatusServiceUnavailable)
		}
		var schedulingErr *schedulingHTTPError
		if errors.As(err, &schedulingErr) {
			err = api2go.NewHTTPError(nil, schedulingErr.Error(), schedulingErr.Status())
		}
		return nil, nil, []error{err}
	}
	return nil, []actionresponse.ActionResponse{NewActionResponse(a.Name(), result)}, nil
}

func parseCalendarSplitRequest(fields map[string]interface{}) (calendarSplitRequest, error) {
	input := calendarSplitRequest{
		Collection: daptinid.InterfaceToDIR(fields["calendar_reference_id"]),
		Event:      daptinid.InterfaceToDIR(fields["event_reference_id"]),
		ETag:       StringOrEmpty(fields["source_etag"]),
		Slot:       StringOrEmpty(fields["recurrence_id"]),
		Name:       StringOrEmpty(fields["successor_name"]),
		Successor:  StringOrEmpty(fields["successor_ical"]),
	}
	if input.Collection == daptinid.NullReferenceId || input.Event == daptinid.NullReferenceId {
		return input, api2go.NewHTTPError(nil, "calendar_reference_id and event_reference_id are required", http.StatusBadRequest)
	}
	operationID, err := uuid.Parse(StringOrEmpty(fields["operation_id"]))
	if err != nil || operationID == uuid.Nil {
		return input, api2go.NewHTTPError(nil, "operation_id must be a UUID", http.StatusBadRequest)
	}
	input.Operation = operationID.String()
	etag, err := strconv.Unquote(input.ETag)
	if _, decodeErr := hex.DecodeString(etag); err != nil || decodeErr != nil || len(etag) != 32 || input.ETag != strconv.Quote(etag) {
		return input, api2go.NewHTTPError(nil, "source_etag must be the strong ETag returned by CalDAV", http.StatusBadRequest)
	}
	if input.Name == "" || input.Name == "." || input.Name == ".." ||
		strings.ContainsAny(input.Name, "/\\") || strings.IndexFunc(input.Name, unicode.IsControl) >= 0 || len(input.Name) > 255 {
		return input, api2go.NewHTTPError(nil, "successor_name must be one calendar object filename", http.StatusBadRequest)
	}
	if len(input.Slot) != 8 && len(input.Slot) != 15 && len(input.Slot) != 16 {
		return input, api2go.NewHTTPError(nil, "recurrence_id must use the original iCalendar date or date-time value", http.StatusBadRequest)
	}
	if len(input.Successor) == 0 || len(input.Successor) > maxSeriesCalendarBytes {
		return input, api2go.NewHTTPError(nil, "successor_ical must be between 1 byte and 1 MiB", http.StatusBadRequest)
	}
	return input, nil
}

func (collectionCRUD *DbResource) splitRecurringCalendarSeries(ctx context.Context, caller auth.SessionUser, input calendarSplitRequest, tx *sqlx.Tx) (calendarSplitResult, error) {
	var result calendarSplitResult
	if tx == nil {
		return result, errors.New("series split requires a resource transaction")
	}
	// Action outcomes temporarily carry administrator privileges. The calendar
	// resource boundary uses the same persisted identity as ordinary DAV writes.
	active := &auth.SessionUser{
		UserId: caller.UserId, UserReferenceId: caller.UserReferenceId,
		Groups: GetObjectGroupsByObjectIdWithTransaction(USER_ACCOUNT_TABLE_NAME, caller.UserId, tx),
	}
	backend := NewCalDAVBackend(collectionCRUD.Cruds, active, nil)
	backend.requestContext = ctx
	eventCRUD := collectionCRUD.Cruds[calendarObjectTable]
	collectionPermission := GetObjectPermissionByReferenceIdWithTransaction(calendarCollectionTable, input.Collection, tx)
	collectionTable := collectionCRUD.GetTablePermission(calendarCollectionTable, tx)
	if !collectionTable.CanPeek(active.UserReferenceId, active.Groups, collectionCRUD.AdministratorGroupId) ||
		!collectionPermission.CanRead(active.UserReferenceId, active.Groups, collectionCRUD.AdministratorGroupId) {
		return result, api2go.NewHTTPError(nil, "calendar access denied", http.StatusForbidden)
	}

	// Serialize with PUT, DELETE, MOVE and other collection mutations before
	// checking the receipt, ETag or destination.
	if err := backend.lockCalendarCollection(map[string]interface{}{"reference_id": input.Collection}, tx); err != nil {
		return result, err
	}
	collection, _, err := collectionCRUD.GetSingleRowByReferenceIdWithTransaction(calendarCollectionTable, input.Collection, nil, tx)
	if err != nil {
		return result, err
	}
	scope := fmt.Sprintf("%s/%s/%s", active.UserReferenceId, input.Collection, input.Operation)
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(scope)))
	canonical, err := encodingjson.Marshal(input)
	if err != nil {
		return result, err
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(canonical))
	previousHash, receipt, err := readCalendarSplitReceipt(key, tx)
	if err != nil {
		return result, err
	}
	if previousHash != "" {
		if previousHash != fingerprint {
			return result, api2go.NewHTTPError(nil, "operation_id was used for another split", http.StatusConflict)
		}
		if err := encodingjson.Unmarshal([]byte(receipt), &result); err != nil {
			return result, err
		}
		return result, nil
	}

	eventTable := eventCRUD.GetTablePermission(calendarObjectTable, tx)
	if !backend.calendarEditAllowed(collection, tx, false) || !backend.calendarEditAllowed(collection, tx, true) ||
		!eventTable.CanPeek(active.UserReferenceId, active.Groups, eventCRUD.AdministratorGroupId) ||
		!eventTable.CanCreate(active.UserReferenceId, active.Groups, eventCRUD.AdministratorGroupId) ||
		!backend.calendarEventAllowed(input.Event, tx, http.MethodPatch) {
		return result, api2go.NewHTTPError(nil, "calendar split requires event update and create access", http.StatusForbidden)
	}
	if column, ok := eventCRUD.TableInfo().GetColumnByName("content"); ok && column.IsForeignKey && column.ForeignKeyData.DataSource == "cloud_store" {
		return result, api2go.NewHTTPError(nil, "atomic series splits require database-backed calendar content", http.StatusConflict)
	}
	owner := daptinid.InterfaceToDIR(collection["user_account_id"])
	collectionPath := path.Join("/caldav", owner.String(), "calendars", StringOrEmpty(collection["name"]))
	rows, err := backend.calendarRowsWithTransaction(calendarObjectTable, collectionPath, tx,
		Query{ColumnName: "collection_id", Operator: "=", Value: input.Collection.String()},
		Query{ColumnName: "reference_id", Operator: "=", Value: input.Event.String()})
	if err != nil {
		return result, err
	}
	if len(rows) != 1 {
		return result, api2go.NewHTTPError(nil, "source event is not in the calendar", http.StatusNotFound)
	}
	source := rows[0]
	sourcePath := StringOrEmpty(source["rpath"])
	if path.Dir(sourcePath) != collectionPath {
		return result, api2go.NewHTTPError(nil, "source event has no canonical path in the calendar", http.StatusConflict)
	}
	destPath := path.Join(collectionPath, input.Name)
	if len(destPath) > 500 {
		return result, api2go.NewHTTPError(nil, "successor path is too long", http.StatusBadRequest)
	}
	protected, err := backend.bookingEventProtected(input.Event, tx)
	if err != nil {
		return result, err
	}
	if protected {
		return result, api2go.NewHTTPError(nil, "booking events are managed through booking actions", http.StatusConflict)
	}
	previous, err := backend.contentBytes(calendarObjectTable, source)
	if err != nil {
		return result, err
	}
	if input.ETag != strconv.Quote(GetMD5Hash(previous)) {
		return result, api2go.NewHTTPError(nil, "source ETag precondition failed", http.StatusPreconditionFailed)
	}
	atPath, err := GetReferenceIdByWhereClauseWithTransaction(calendarObjectTable, tx, goqu.Ex{"rpath": destPath})
	if err != nil {
		return result, err
	}
	if len(atPath) != 0 {
		return result, api2go.NewHTTPError(nil, "successor path already exists", http.StatusPreconditionFailed)
	}

	predecessor, successor, err := prepareCalendarSplit(ctx, previous, input)
	if err != nil {
		return result, api2go.NewHTTPError(err, "invalid series split", http.StatusUnprocessableEntity)
	}
	nextUID, _ := itipCalendarIdentity(successor)
	collectionID, err := GetReferenceIdToIdWithTransaction(calendarCollectionTable, input.Collection, tx)
	if err != nil {
		return result, err
	}
	sameUID, err := GetReferenceIdByWhereClauseWithTransaction(calendarObjectTable, tx, goqu.Ex{"collection_id": collectionID, "uid": nextUID})
	if err != nil {
		return result, err
	}
	if len(sameUID) != 0 {
		return result, api2go.NewHTTPError(nil, "successor UID already exists in the calendar", http.StatusConflict)
	}

	var oldData, newData bytes.Buffer
	if err := ical.NewEncoder(&oldData).Encode(predecessor); err != nil {
		return result, err
	}
	if err := ical.NewEncoder(&newData).Encode(successor); err != nil {
		return result, err
	}
	first, firstRef, _, err := backend.writeCalendarObject(collection, source, sourcePath, predecessor, previous, oldData.Bytes(), tx)
	if errors.Is(err, ErrVersionConflict) {
		return result, api2go.NewHTTPError(nil, "source ETag precondition failed", http.StatusPreconditionFailed)
	}
	if err != nil {
		return result, err
	}
	second, secondRef, _, err := backend.writeCalendarObject(collection, nil, destPath, successor, nil, newData.Bytes(), tx)
	if _, field, ok := ConstraintField(err); ok && field == "rpath" {
		return result, api2go.NewHTTPError(nil, "successor path already exists", http.StatusPreconditionFailed)
	}
	if err != nil {
		return result, err
	}
	result = calendarSplitResult{
		OperationID: input.Operation,
		Source:      calendarSplitObject{firstRef.String(), (&url.URL{Path: first.Path}).EscapedPath(), strconv.Quote(first.ETag)},
		Successor:   calendarSplitObject{secondRef.String(), (&url.URL{Path: second.Path}).EscapedPath(), strconv.Quote(second.ETag)},
	}
	encoded, err := encodingjson.Marshal(result)
	if err != nil {
		return result, err
	}
	receiptModel := api2go.NewApi2GoModelWithData(calendarSplitReceiptTable, nil, 0, nil, map[string]interface{}{
		"operation_key": key, "request_hash": fingerprint, "receipt": string(encoded),
	})
	_, err = collectionCRUD.Cruds[calendarSplitReceiptTable].createAfterAuthorizationWithTransaction(receiptModel, backend.request(http.MethodPost, collectionPath), tx)
	return result, err
}

func prepareCalendarSplit(ctx context.Context, previous []byte, input calendarSplitRequest) (*ical.Calendar, *ical.Calendar, error) {
	predecessor, err := decodeSeriesCalendar(previous)
	if err != nil {
		return nil, nil, err
	}
	successor, err := decodeSeriesCalendar([]byte(input.Successor))
	if err != nil {
		return nil, nil, err
	}
	if len(managedAttachmentIDs(predecessor)) != 0 || len(managedAttachmentIDs(successor)) != 0 {
		return nil, nil, errors.New("recurring splits do not support managed attachments")
	}
	before, oldUID, err := seriesMaster(predecessor)
	if err != nil {
		return nil, nil, err
	}
	after, newUID, err := seriesMaster(successor)
	if err != nil {
		return nil, nil, err
	}
	if oldUID == newUID {
		return nil, nil, errors.New("successor requires a new UID")
	}
	if itipAddress(before.Props.Get("ORGANIZER")) != itipAddress(after.Props.Get("ORGANIZER")) {
		return nil, nil, errors.New("successor must retain the series organizer")
	}
	if err := retainSeriesTimezones(predecessor, successor); err != nil {
		return nil, nil, err
	}
	if err := retainSeriesTimezones(successor, predecessor); err != nil {
		return nil, nil, err
	}
	cut, err := truncateCalendarSeries(ctx, predecessor, before, input.Slot, time.Now())
	if err != nil {
		return nil, nil, err
	}
	start, err := after.Props.DateTime(ical.PropDateTimeStart, cut.Location())
	if err != nil || start.Before(cut) {
		return nil, nil, errors.New("successor DTSTART must be at or after the split point")
	}
	if err := validateSuccessorRule(after, start); err != nil {
		return nil, nil, err
	}
	for _, name := range []string{ical.PropRecurrenceDates, ical.PropExceptionDates} {
		probe := ical.Props{name: after.Props[name]}
		if _, err := trimSeriesDates(probe, name, start.Location(), cut); err != nil || len(probe[name]) != 0 {
			return nil, nil, errors.New("successor recurrence dates must be valid and at or after the split point")
		}
	}
	for _, component := range successor.Children {
		if component.Name != ical.CompEvent || component == after {
			continue
		}
		original, err := component.Props.DateTime(ical.PropRecurrenceID, start.Location())
		if err != nil || original.Before(cut) {
			return nil, nil, errors.New("successor overrides must be at or after the split point")
		}
	}
	if _, err := itipEvents([]byte(input.Successor)); err != nil {
		return nil, nil, err
	}
	return predecessor, successor, nil
}
