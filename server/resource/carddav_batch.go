package resource

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	encodingjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"unicode"

	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/go-webdav"
	"github.com/doug-martin/goqu/v9"
	"github.com/emersion/go-vcard"
	"github.com/google/uuid"
)

const (
	maxContactBatchItems = 100
	maxContactBatchBytes = 4 << 20
)

type contactBatchUpdate struct {
	Name  string `json:"name"`
	ETag  string `json:"etag"`
	VCard string `json:"vcard"`
	data  []byte
}

type contactBatchResult struct {
	Name string `json:"name"`
	ETag string `json:"etag"`
}

type contactBatchReceipt struct {
	OperationID string               `json:"operation_id"`
	Updates     []contactBatchResult `json:"updates"`
}

func (b *DaptinDAVBackend) ServeAddressBookBatch(w http.ResponseWriter, r *http.Request) bool {
	action := r.URL.Query().Get("action")
	write := r.Method == http.MethodPost && action == "contact-batch"
	lookup := r.Method == http.MethodGet && action == "contact-batch-lookup"
	if !write && !lookup {
		return false
	}
	w.Header().Set("Cache-Control", "private, no-store")
	operation, err := uuid.Parse(r.URL.Query().Get("operation-id"))
	if err != nil || operation == uuid.Nil {
		http.Error(w, "operation-id must be a UUID", http.StatusBadRequest)
		return true
	}
	if _, _, err := b.addressBookPath(r.URL.Path, false); err != nil {
		http.NotFound(w, r)
		return true
	}
	b.requestContext = r.Context()
	if write {
		b.writeContactBatch(w, r, operation)
	} else {
		b.lookupContactBatch(w, r, operation)
	}
	return true
}

func parseContactBatch(body []byte) ([]contactBatchUpdate, error) {
	var input struct {
		Updates []contactBatchUpdate `json:"updates"`
	}
	if err := encodingjson.Unmarshal(body, &input); err != nil {
		return nil, errors.New("invalid contact batch JSON")
	}
	if len(input.Updates) == 0 || len(input.Updates) > maxContactBatchItems {
		return nil, fmt.Errorf("a contact batch requires 1 to %d updates", maxContactBatchItems)
	}
	names := make(map[string]bool, len(input.Updates))
	for i := range input.Updates {
		item := &input.Updates[i]
		if item.Name == "" || item.Name == "." || item.Name == ".." || strings.ContainsAny(item.Name, "/\\") ||
			strings.IndexFunc(item.Name, unicode.IsControl) >= 0 || names[item.Name] {
			return nil, fmt.Errorf("update %d must name a distinct contact filename in this address book", i+1)
		}
		names[item.Name] = true
		etag, err := strconv.Unquote(item.ETag)
		if _, decodeErr := hex.DecodeString(etag); err != nil || decodeErr != nil || len(etag) != 32 || item.ETag != strconv.Quote(etag) {
			return nil, fmt.Errorf("update %d requires the strong ETag returned by CardDAV", i+1)
		}
		decoder := vcard.NewDecoder(normalizeCardDAVCategories(strings.NewReader(item.VCard)))
		card, err := decoder.Decode()
		if err != nil {
			return nil, fmt.Errorf("update %d has an invalid vCard", i+1)
		}
		if _, err := decoder.Decode(); err != io.EOF {
			return nil, fmt.Errorf("update %d must contain one vCard", i+1)
		}
		var encoded bytes.Buffer
		if err := vcard.NewEncoder(&encoded).Encode(card); err != nil {
			return nil, fmt.Errorf("update %d has an invalid vCard", i+1)
		}
		item.data = encoded.Bytes()
	}
	return input.Updates, nil
}

func (b *DaptinDAVBackend) writeContactBatch(w http.ResponseWriter, r *http.Request, operation uuid.UUID) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxContactBatchBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "contact batch is too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "contact batch is unreadable", http.StatusBadRequest)
		}
		return
	}
	updates, err := parseContactBatch(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	crud := b.cruds[addressObjectTable]
	if column, ok := crud.TableInfo().GetColumnByName("content"); ok && column.IsForeignKey && column.ForeignKeyData.DataSource == "cloud_store" {
		http.Error(w, "atomic contact batches require database-backed vCards", http.StatusConflict)
		return
	}
	paths := make([]string, len(updates))
	for i, item := range updates {
		paths[i] = path.Join(r.URL.Path, item.Name)
		if len(paths[i]) > 500 {
			http.Error(w, "contact path is too long", http.StatusBadRequest)
			return
		}
	}

	// Resolve the book before starting the mutation. The write transaction can
	// lock it before its first ordinary read, including on MySQL.
	preflight, err := crud.BeginTransaction(r.Context())
	if err != nil {
		http.Error(w, "address book unavailable", http.StatusInternalServerError)
		return
	}
	book, err := b.addressBookWithTransaction(r.URL.Path, false, preflight)
	if err != nil {
		_ = preflight.Rollback()
		http.NotFound(w, r)
		return
	}
	bookRef := daptinid.InterfaceToDIR(book["reference_id"])
	bookID, err := GetReferenceIdToIdWithTransaction(addressBookTable, bookRef, preflight)
	_ = preflight.Rollback()
	if err != nil {
		http.Error(w, "address book unavailable", http.StatusInternalServerError)
		return
	}
	req := b.request(http.MethodPost, r.URL.Path)
	tx, err := crud.BeginResourceMutation(&req)
	if err != nil {
		http.Error(w, "address book unavailable", http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()
	b.requestContext = req.PlainRequest.Context()
	if err := b.lockAddressBook(book, tx); err != nil {
		http.Error(w, "address book unavailable", http.StatusInternalServerError)
		return
	}
	filter := goqu.Ex{"address_book_id": bookID, "rpath": paths}
	// The book lock serializes DAV writes. Contact locks also cover direct
	// resource writes, including when a requested replacement is a no-op.
	if !isSQLiteDriver(tx.DriverName()) {
		if err := crud.lockRowByWhereWithTransaction(tx, filter); err != nil {
			http.Error(w, "contacts unavailable", http.StatusInternalServerError)
			return
		}
	}
	book, err = b.addressBookWithTransaction(r.URL.Path, false, tx)
	if err != nil || daptinid.InterfaceToDIR(book["reference_id"]) != bookRef {
		http.NotFound(w, r)
		return
	}
	if !b.addressBookEditAllowed(book, tx, false) {
		http.Error(w, "address book write denied", http.StatusForbidden)
		return
	}
	key := b.contactBatchKey(bookRef, operation)
	_, previous, err := readCalendarReceipt(key, true, tx)
	if err != nil {
		http.Error(w, "contact batch receipt unavailable", http.StatusInternalServerError)
		return
	}
	if previous != "" {
		http.Error(w, "contact batch operation-id already used", http.StatusConflict)
		return
	}
	rows, err := b.rowsWithTransaction(addressObjectTable, tx, filter)
	if err != nil {
		http.Error(w, "contacts unavailable", http.StatusInternalServerError)
		return
	}
	byPath := make(map[string]map[string]interface{}, len(rows))
	for _, row := range rows {
		byPath[StringOrEmpty(row["rpath"])] = row
	}
	var stale []string
	for i, item := range updates {
		row := byPath[paths[i]]
		if row == nil {
			stale = append(stale, item.Name)
			continue
		}
		etag, err := b.addressObjectUpdateETag(row, tx)
		if errors.Is(err, errContactUpdateDenied) {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		if err != nil {
			http.Error(w, "contact unavailable", http.StatusInternalServerError)
			return
		}
		if err := checkDAVConditions(true, etag, webdav.ConditionalMatch(item.ETag), ""); err != nil {
			stale = append(stale, item.Name)
		}
	}
	if len(stale) != 0 {
		writeContactBatchConflict(w, stale)
		return
	}
	receipt := contactBatchReceipt{OperationID: operation.String(), Updates: make([]contactBatchResult, 0, len(updates))}
	for i, item := range updates {
		requestPath := paths[i]
		if err := b.updateAddressObject(requestPath, byPath[requestPath], item.data, tx); err != nil {
			if errors.Is(err, ErrVersionConflict) {
				writeContactBatchConflict(w, []string{item.Name})
			} else {
				http.Error(w, "contact update failed", http.StatusInternalServerError)
			}
			return
		}
		if err := b.appendDAVChange(addressBookTable, bookRef, requestPath, nil, tx); err != nil {
			http.Error(w, "contact change could not be recorded", http.StatusInternalServerError)
			return
		}
		receipt.Updates = append(receipt.Updates, contactBatchResult{Name: item.Name, ETag: strconv.Quote(GetMD5Hash(item.data))})
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(body))
	if err := b.storeCalendarReceipt(key, fingerprint, r.URL.Path, receipt, tx); err != nil {
		http.Error(w, "contact batch receipt could not be recorded", http.StatusInternalServerError)
		return
	}
	if err := tx.Commit(); err != nil {
		http.Error(w, "contact batch commit failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = encodingjson.NewEncoder(w).Encode(receipt)
}

func writeContactBatchConflict(w http.ResponseWriter, names []string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusPreconditionFailed)
	_ = encodingjson.NewEncoder(w).Encode(map[string][]string{"conflicts": names})
}

func (b *DaptinDAVBackend) contactBatchKey(bookRef daptinid.DaptinReferenceId, operation uuid.UUID) string {
	scope := fmt.Sprintf("contact-batch/%s/%s/%s", b.sessionUser.UserReferenceId, bookRef, operation)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(scope)))
}

func (b *DaptinDAVBackend) lookupContactBatch(w http.ResponseWriter, r *http.Request, operation uuid.UUID) {
	tx, err := b.cruds[addressObjectTable].BeginTransaction(r.Context())
	if err != nil {
		http.Error(w, "address book unavailable", http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()
	book, err := b.addressBookWithTransaction(r.URL.Path, false, tx)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	bookRef := daptinid.InterfaceToDIR(book["reference_id"])
	_, encoded, err := readCalendarReceipt(b.contactBatchKey(bookRef, operation), false, tx)
	if err != nil {
		http.Error(w, "contact batch receipt unavailable", http.StatusInternalServerError)
		return
	}
	if encoded == "" {
		http.NotFound(w, r)
		return
	}
	var receipt contactBatchReceipt
	if err := encodingjson.Unmarshal([]byte(encoded), &receipt); err != nil {
		http.Error(w, "contact batch receipt unavailable", http.StatusInternalServerError)
		return
	}
	paths := make([]string, 0, len(receipt.Updates))
	for _, item := range receipt.Updates {
		paths = append(paths, path.Join(r.URL.Path, item.Name))
	}
	visible, err := b.davSyncVisibleRows(addressObjectTable, r.URL.Path, "address_book_id", bookRef,
		Query{ColumnName: "rpath", Operator: "in", Value: paths}, len(paths), tx)
	if err != nil || len(visible) != len(paths) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = encodingjson.NewEncoder(w).Encode(receipt)
}
