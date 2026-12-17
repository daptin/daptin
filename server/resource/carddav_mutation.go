package resource

import (
	"context"
	"errors"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/auth"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/go-webdav"
	"github.com/daptin/go-webdav/carddav"
	"github.com/emersion/go-vcard"
	"github.com/jmoiron/sqlx"
)

var errContactUpdateDenied = errors.New("contact update denied")
var errAddressBookPrecondition = errors.New("address book If-Match precondition failed")

func (b *DaptinDAVBackend) addressObjectUpdateETag(existing map[string]interface{}, tx *sqlx.Tx) (string, error) {
	crud := b.cruds[addressObjectTable]
	grant := GetObjectPermissionByReferenceIdWithTransaction(addressObjectTable, daptinid.InterfaceToDIR(existing["reference_id"]), tx)
	table := crud.GetTablePermission(addressObjectTable, tx)
	user, groups, admin := b.sessionUser.UserReferenceId, b.sessionUser.Groups, crud.AdministratorGroupId
	if !table.CanUpdate(user, groups, admin) || !grant.CanUpdate(user, groups, admin) {
		return "", errContactUpdateDenied
	}
	current, err := b.contentBytes(addressObjectTable, existing)
	if err != nil {
		return "", err
	}
	return GetMD5Hash(current), nil
}

func (b *DaptinDAVBackend) updateAddressObject(requestPath string, existing map[string]interface{}, data []byte, tx *sqlx.Tx) error {
	crud := b.cruds[addressObjectTable]
	model := api2go.NewApi2GoModelWithData(addressObjectTable, nil, 0, nil, existing)
	updated := make(map[string]interface{}, len(existing)+1)
	for key, old := range existing {
		updated[key] = old
	}
	updated["content"] = b.contentValue(addressObjectTable, requestPath, vcard.MIMEType, data)
	model.SetAttributes(updated)
	_, err := crud.updateAfterAuthorizationWithTransaction(model, b.request(http.MethodPatch, requestPath), tx)
	return err
}

func (b *DaptinDAVBackend) addressBookEditAllowed(book map[string]interface{}, tx *sqlx.Tx, create bool) bool {
	crud := b.cruds[addressBookTable]
	grant := GetObjectPermissionByReferenceIdWithTransaction(addressBookTable, daptinid.InterfaceToDIR(book["reference_id"]), tx)
	user, groups, admin := b.sessionUser.UserReferenceId, b.sessionUser.Groups, crud.AdministratorGroupId
	if create {
		return grant.CanCreate(user, groups, admin) && grant.CanRefer(user, groups, admin)
	}
	return grant.CanUpdate(user, groups, admin)
}

func (b *DaptinDAVBackend) addressBookGroupGrants(book map[string]interface{}, tx *sqlx.Tx) (map[daptinid.DaptinReferenceId]auth.AuthPermission, error) {
	return b.davCollectionGroupGrants(addressBookTable, book, tx)
}

func addressBookETag(book map[string]interface{}) string {
	version, ok := book["version"].(int64)
	ref := daptinid.InterfaceToDIR(book["reference_id"])
	if !ok || version < 1 || ref == daptinid.NullReferenceId {
		return ""
	}
	return strconv.Quote(ref.String() + "-" + strconv.FormatInt(version, 10))
}

func addressBookIfMatch(header, etag string) bool {
	if strings.TrimSpace(header) == "*" {
		return true
	}
	for header != "" {
		header = strings.TrimLeft(header, " \t,")
		value := strings.TrimPrefix(header, "W/")
		if !strings.HasPrefix(value, `"`) {
			return false
		}
		_, rest, closed := strings.Cut(value[1:], `"`)
		if !closed {
			return false
		}
		tag := header[:len(header)-len(rest)]
		rest = strings.TrimLeft(rest, " \t")
		if rest != "" && rest[0] != ',' {
			return false
		}
		if tag == etag {
			return true
		}
		header = rest
	}
	return false
}

// PatchAddressBookProperties updates collection metadata through the resource
// lifecycle while keeping the URL name stable.
func (b *DaptinDAVBackend) PatchAddressBookProperties(ctx context.Context, requestPath string, changes []carddav.AddressBookPropertyUpdate) error {
	crud := b.cruds[addressBookTable]
	lookup, err := crud.BeginTransaction(ctx)
	if err != nil {
		return err
	}
	book, err := b.addressBookWithTransaction(requestPath, false, lookup)
	_ = lookup.Rollback()
	if err != nil {
		return err
	}
	ref := daptinid.InterfaceToDIR(book["reference_id"])
	req := b.request(http.MethodPatch, path.Clean(requestPath))
	req.PlainRequest = req.PlainRequest.WithContext(context.WithValue(ctx, "user", b.sessionUser))
	tx, err := crud.BeginResourceMutation(&req)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Acquire the lock before the first read in the mutation transaction so
	// the precondition sees the latest committed version on every driver.
	if err := b.lockAddressBook(book, tx); err != nil {
		return err
	}
	book, err = b.addressBookWithTransaction(requestPath, false, tx)
	if err != nil {
		return err
	}
	if daptinid.InterfaceToDIR(book["reference_id"]) != ref {
		return webdav.NewHTTPError(http.StatusNotFound, errDAVNotFound)
	}
	user := b.sessionUser
	if !b.addressBookEditAllowed(book, tx, false) ||
		!crud.GetTablePermission(addressBookTable, tx).CanUpdate(user.UserReferenceId, user.Groups, crud.AdministratorGroupId) {
		return webdav.NewHTTPError(http.StatusForbidden, errors.New("address book metadata update denied"))
	}
	ifMatch := b.headers.Values("If-Match")
	if len(ifMatch) != 0 && !addressBookIfMatch(strings.Join(ifMatch, ","), addressBookETag(book)) {
		return webdav.NewHTTPError(http.StatusPreconditionFailed, errAddressBookPrecondition)
	}
	attrs := map[string]interface{}{}
	for _, change := range changes {
		value := change.Value
		if change.Remove {
			value = ""
		}
		switch {
		case change.Name.Space == "DAV:" && change.Name.Local == "displayname":
			attrs["display_name"] = value
		case change.Name.Space == "urn:ietf:params:xml:ns:carddav" && change.Name.Local == "addressbook-description":
			attrs["description"] = value
		default:
			return webdav.NewHTTPError(http.StatusForbidden, errors.New("protected address book property"))
		}
	}
	if len(attrs) == 0 {
		return webdav.NewHTTPError(http.StatusBadRequest, errors.New("no address book properties supplied"))
	}
	model := api2go.NewApi2GoModelWithData(addressBookTable, nil, 0, nil, book)
	attrs["reference_id"] = ref
	model.SetAttributes(attrs)
	if _, err := crud.UpdateWithTransaction(model, req, tx); err != nil {
		if len(ifMatch) != 0 && errors.Is(err, ErrVersionConflict) {
			return webdav.NewHTTPError(http.StatusPreconditionFailed, errAddressBookPrecondition)
		}
		return davResourceError(err)
	}
	return tx.Commit()
}
