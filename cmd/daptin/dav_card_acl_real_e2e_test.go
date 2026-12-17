package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
)

var davCardACLE2ESchema = davCardACLTestSchema(auth.GroupCRUD|auth.GroupExecute, auth.GroupCRUD)

func davCardACLTestSchema(bookTableGrant, contactTableGrant auth.AuthPermission) string {
	return fmt.Sprintf(`Tables:
  - TableName: address_book
    DefaultPermission: %d
    AccessGroups:
      - Name: users
        Permission: %d
  - TableName: contact
    DefaultPermission: %d
    AccessGroups:
      - Name: users
        Permission: %d
  - TableName: usergroup
    Permission: %d
    DefaultPermission: %d
  - TableName: user_account
    AccessGroups:
      - Name: users
        Permission: %d
    DefaultGroups:
      - Name: users
        Permission: %d
`, auth.UserCRUD|auth.UserExecute, bookTableGrant,
		auth.UserCRUD, contactTableGrant, auth.GuestRefer, auth.GuestRefer,
		auth.GroupRefer, auth.GroupRefer)
}

func TestDAVCardACLRealE2E(t *testing.T) {
	requireRealE2E(t)
	runDAVCardACLRealE2E(t, "sqlite3", filepath.Join(t.TempDir(), "dav-card-acl.db"))
}

func TestDAVCardACLPostgresRealE2E(t *testing.T) {
	requireRealE2E(t)
	dsn := os.Getenv("DAPTIN_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set DAPTIN_TEST_POSTGRES_DSN to a disposable PostgreSQL database")
	}
	runDAVCardACLRealE2E(t, "postgres", dsn)
}

func runDAVCardACLRealE2E(t *testing.T, databaseType, connectionString string) {
	t.Helper()
	usedPorts := make(map[int]bool)
	client := &http.Client{Timeout: 30 * time.Second}
	start := func() (string, *transportE2EDaptinProcess) {
		port := freeTransportE2EPort(t, usedPorts)
		httpsPort := freeTransportE2EPort(t, usedPorts)
		olricPort := freeTransportE2EPortPair(t, usedPorts)
		base := fmt.Sprintf("http://127.0.0.1:%d", port)
		process := startTransportE2EDaptin(t, port, httpsPort, base, transportE2EDaptinOptions{
			databaseType: databaseType, connectionString: connectionString, olricPort: olricPort, schema: davCardACLE2ESchema,
		})
		return base, process
	}
	firstURL, first := start()
	adminToken := transportE2ESignupSigninAdmin(t, client, firstURL)
	ftpE2ESetConfig(t, client, firstURL, adminToken, "caldav.enable", "true")
	first.stopProcess()
	base, process := start()
	defer process.stopProcess()
	accessGroupsE2EGrantActionsExecute(t, client, base, adminToken, "address_book", "share", "share_user")
	ownerToken := accessGroupsE2ESignupSigninUser(t, client, base, adminToken, "card-acl-owner")
	delegateToken := accessGroupsE2ESignupSigninUser(t, client, base, adminToken, "card-acl-delegate")
	outsiderToken := accessGroupsE2ESignupSigninUser(t, client, base, adminToken, "card-acl-outsider")
	principal := davE2EExpect(t, davE2ERequest(client, "PROPFIND", base+"/carddav/", ownerToken,
		"application/xml", `<D:propfind xmlns:D="DAV:"><D:prop><D:current-user-principal/></D:prop></D:propfind>`, nil), http.StatusMultiStatus)
	owner := regexp.MustCompile(`/carddav/([0-9a-f-]{36})/`).FindStringSubmatch(principal.body)
	if len(owner) != 2 {
		t.Fatalf("missing CardDAV principal: %s", principal.body)
	}
	bookURL := base + "/carddav/" + owner[1] + "/addressbooks/team/"
	contactURL := bookURL + "one.vcf"
	mkcol := `<D:mkcol xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav"><D:set><D:prop><D:resourcetype><D:collection/><C:addressbook/></D:resourcetype><D:displayname>Team contacts</D:displayname><C:addressbook-description>First description</C:addressbook-description></D:prop></D:set></D:mkcol>`
	davE2EExpect(t, davE2ERequest(client, "MKCOL", bookURL, ownerToken, "application/xml", mkcol, nil), http.StatusCreated)
	props := davE2EExpect(t, davE2ERequest(client, "PROPFIND", bookURL, ownerToken, "application/xml",
		`<D:propfind xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav"><D:prop><D:displayname/><C:addressbook-description/><D:current-user-privilege-set/></D:prop></D:propfind>`, nil), http.StatusMultiStatus)
	if !strings.Contains(props.body, "Team contacts") || !strings.Contains(props.body, "First description") {
		t.Fatalf("MKCOL properties were not stored: %s", props.body)
	}
	patch := `<D:propertyupdate xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav"><D:set><D:prop><D:displayname>Team directory</D:displayname><C:addressbook-description>Updated description</C:addressbook-description></D:prop></D:set></D:propertyupdate>`
	davE2EExpect(t, davE2ERequest(client, "PROPPATCH", bookURL, ownerToken, "application/xml", patch, nil), http.StatusMultiStatus)
	props = davE2EExpect(t, davE2ERequest(client, "PROPFIND", bookURL, ownerToken, "application/xml",
		`<D:propfind xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav"><D:prop><D:displayname/><C:addressbook-description/></D:prop></D:propfind>`, nil), http.StatusMultiStatus)
	if !strings.Contains(props.body, "Team directory") || !strings.Contains(props.body, "Updated description") {
		t.Fatalf("PROPPATCH properties were not stored: %s", props.body)
	}
	davE2EExpect(t, davE2ERequest(client, http.MethodPut, contactURL, ownerToken, "text/vcard", davE2ECardA, nil), http.StatusCreated)
	if response := davE2ERequest(client, http.MethodGet, contactURL, delegateToken, "", "", nil); response.err != nil || response.status == http.StatusOK {
		t.Fatalf("unshared delegate read contact: %+v", response)
	}
	groupID := accessGroupsE2ECreateUsergroup(t, client, base, adminToken, "card-acl-team")
	davE2EExpect(t, davE2ERequest(client, "PROPFIND", base+"/carddav/groups/"+groupID+"/", ownerToken,
		"application/xml", `<D:propfind xmlns:D="DAV:"><D:prop><D:principal-URL/></D:prop></D:propfind>`, nil), http.StatusMultiStatus)
	usersID := accessGroupsE2EFindResourceID(t, client, base, adminToken, "usergroup", "name", "users")
	delegateID := accessGroupsE2EFindResourceID(t, client, base, adminToken, "user_account", "email", "card-acl-delegate@test.local")
	davE2EExpect(t, davE2ERequest(client, "PROPFIND", base+"/carddav/"+delegateID+"/", ownerToken,
		"application/xml", `<D:propfind xmlns:D="DAV:"><D:prop><D:principal-URL/></D:prop></D:propfind>`, nil), http.StatusMultiStatus)
	calendarPrincipal := davE2EExpect(t, davE2ERequest(client, "PROPFIND", base+"/caldav/"+delegateID+"/", ownerToken,
		"application/xml", `<D:propfind xmlns:D="DAV:"><D:prop><D:principal-URL/></D:prop></D:propfind>`, nil), http.StatusMultiStatus)
	if !strings.Contains(calendarPrincipal.body, "/caldav/"+delegateID+"/") {
		t.Fatalf("shared calendar account principal was not discoverable: %s", calendarPrincipal.body)
	}
	davE2EExpect(t, davE2ERequest(client, http.MethodPost, base+"/api/user_account/"+delegateID+"/relationships/usergroup_id", adminToken,
		"application/vnd.api+json", fmt.Sprintf(`{"data":[{"type":"usergroup","id":%q},{"type":"usergroup","id":%q}]}`, usersID, groupID), nil), http.StatusNoContent)
	bookID := accessGroupsE2EFindResourceID(t, client, base, adminToken, "address_book", "name", "team")
	share := func(grant auth.AuthPermission) davE2EResponse {
		return davE2ERequest(client, http.MethodPost, base+"/action/address_book/share", ownerToken, "application/json",
			fmt.Sprintf(`{"attributes":{"address_book_reference_id":%q,"usergroup_id":%q,"permission":%d}}`, bookID, groupID, grant), nil)
	}
	// Collection deletion must not turn read or update access into delete access.
	contactURLs := []string{contactURL, bookURL + "two.vcf", bookURL + "three.vcf"}
	for i, target := range contactURLs[1:] {
		card := strings.Replace(davE2ECardA, "UID:dav-condition-test", fmt.Sprintf("UID:card-delete-%d", i), 1)
		davE2EExpect(t, davE2ERequest(client, http.MethodPut, target, ownerToken, "text/vcard", card, nil), http.StatusCreated)
	}
	assertIntact := func() {
		t.Helper()
		davE2EExpect(t, davE2ERequest(client, "PROPFIND", bookURL, ownerToken, "application/xml",
			`<D:propfind xmlns:D="DAV:"><D:prop><D:displayname/></D:prop></D:propfind>`, nil), http.StatusMultiStatus)
		for _, target := range contactURLs {
			davE2EExpect(t, davE2ERequest(client, http.MethodGet, target, ownerToken, "", "", nil), http.StatusOK)
		}
	}
	assertDeleteDenied := func(token string, status int) {
		t.Helper()
		before := davE2EExpect(t, davE2ERequest(client, "REPORT", bookURL, ownerToken, "application/xml",
			`<D:sync-collection xmlns:D="DAV:"><D:sync-token/><D:sync-level>1</D:sync-level><D:prop><D:getetag/></D:prop></D:sync-collection>`, nil), http.StatusMultiStatus)
		checkpoint := regexp.MustCompile(`<sync-token[^>]*>([^<]+)</sync-token>`).FindStringSubmatch(before.body)
		if len(checkpoint) != 2 {
			t.Fatalf("missing sync checkpoint before denied deletion: %s", before.body)
		}
		davE2EExpect(t, davE2ERequest(client, http.MethodDelete, contactURL, token, "", "", nil), status)
		davE2EExpect(t, davE2ERequest(client, http.MethodDelete, bookURL, token, "", "", nil), status)
		assertIntact()
		after := davE2EExpect(t, davE2ERequest(client, "REPORT", bookURL, ownerToken, "application/xml",
			fmt.Sprintf(`<D:sync-collection xmlns:D="DAV:"><D:sync-token>%s</D:sync-token><D:sync-level>1</D:sync-level><D:prop><D:getetag/></D:prop></D:sync-collection>`, checkpoint[1]), nil), http.StatusMultiStatus)
		if strings.Contains(after.body, ".vcf") {
			t.Fatalf("denied deletion changed contact sync history: %s", after.body)
		}
	}
	assertDAVCardPutDenied(t, client, bookURL, contactURL, adminToken, outsiderToken, http.StatusNotFound)
	assertDeleteDenied(outsiderToken, http.StatusNotFound)
	davE2EExpect(t, share(auth.GroupRead|auth.GroupPeek), http.StatusOK)
	assertDeleteDenied(delegateToken, http.StatusForbidden)
	davE2EExpect(t, davE2ERequest(client, http.MethodDelete, base+"/api/address_book/"+bookID, delegateToken, "", "", nil), http.StatusForbidden)
	delegateACL := davE2EExpect(t, davE2ERequest(client, "PROPFIND", bookURL, delegateToken,
		"application/xml", `<D:propfind xmlns:D="DAV:"><D:prop><D:acl/></D:prop></D:propfind>`, nil), http.StatusMultiStatus)
	if !strings.Contains(delegateACL.body, "/carddav/groups/"+groupID+"/") {
		t.Fatalf("readable address-book ACL omitted the active share: %s", delegateACL.body)
	}
	groupProperties := davE2EExpect(t, davE2ERequest(client, "PROPFIND", base+"/carddav/groups/"+groupID+"/", ownerToken,
		"application/xml", `<D:propfind xmlns:D="DAV:"><D:prop><D:displayname/><D:group-member-set/></D:prop></D:propfind>`, nil), http.StatusMultiStatus)
	if !strings.Contains(groupProperties.body, "card-acl-team") || !strings.Contains(groupProperties.body, "/carddav/"+delegateID+"/") {
		t.Fatalf("CardDAV group principal properties are incomplete: %s", groupProperties.body)
	}
	searchProperties := davE2EExpect(t, davE2ERequest(client, "REPORT", base+"/carddav/", ownerToken,
		"application/xml", `<D:principal-search-property-set xmlns:D="DAV:"/>`, nil), http.StatusOK)
	if !strings.Contains(searchProperties.body, "displayname") {
		t.Fatalf("CardDAV principal search properties are missing: %s", searchProperties.body)
	}
	search := davE2EExpect(t, davE2ERequest(client, "REPORT", base+"/carddav/", ownerToken,
		"application/xml", `<D:principal-property-search xmlns:D="DAV:"><D:property-search><D:prop><D:displayname/></D:prop><D:match>card-acl-delegate</D:match></D:property-search><D:prop><D:displayname/></D:prop></D:principal-property-search>`, nil), http.StatusMultiStatus)
	if !strings.Contains(search.body, "/carddav/"+delegateID+"/") {
		t.Fatalf("CardDAV principal search omitted delegate: %s", search.body)
	}
	matchPrincipal := davE2EExpect(t, davE2ERequest(client, "REPORT", base+"/carddav/", delegateToken,
		"application/xml", `<D:principal-match xmlns:D="DAV:"><D:self/><D:prop><D:displayname/></D:prop></D:principal-match>`, nil), http.StatusMultiStatus)
	if !strings.Contains(matchPrincipal.body, "/carddav/"+delegateID+"/") {
		t.Fatalf("CardDAV principal-match omitted the active account: %s", matchPrincipal.body)
	}
	aclPrincipals := davE2EExpect(t, davE2ERequest(client, "REPORT", bookURL, ownerToken,
		"application/xml", `<D:acl-principal-prop-set xmlns:D="DAV:"><D:prop><D:displayname/></D:prop></D:acl-principal-prop-set>`, nil), http.StatusMultiStatus)
	if !strings.Contains(aclPrincipals.body, "card-acl-team") {
		t.Fatalf("CardDAV ACL principal report omitted shared group: %s", aclPrincipals.body)
	}
	expanded := davE2EExpect(t, davE2ERequest(client, "REPORT", bookURL, ownerToken,
		"application/xml", `<D:expand-property xmlns:D="DAV:"><D:property name="owner"><D:property name="displayname"/></D:property></D:expand-property>`, nil), http.StatusMultiStatus)
	if strings.Count(expanded.body, "<response") < 2 || !strings.Contains(expanded.body, "card-acl-owner") {
		t.Fatalf("CardDAV expanded owner lacked principal properties: %s", expanded.body)
	}
	deniedACE := davE2EExpect(t, davE2ERequest(client, "ACL", bookURL, ownerToken,
		"application/xml", fmt.Sprintf(`<D:acl xmlns:D="DAV:"><D:ace><D:principal><D:href>/carddav/groups/%s/</D:href></D:principal><D:deny><D:privilege><D:read/></D:privilege></D:deny></D:ace></D:acl>`, groupID), nil), http.StatusForbidden)
	if !strings.Contains(deniedACE.body, "grant-only") {
		t.Fatalf("CardDAV ACL denial omitted its precondition: %s", deniedACE.body)
	}
	abstractACE := davE2EExpect(t, davE2ERequest(client, "ACL", bookURL, ownerToken,
		"application/xml", fmt.Sprintf(`<D:acl xmlns:D="DAV:"><D:ace><D:principal><D:href>/carddav/groups/%s/</D:href></D:principal><D:grant><D:privilege><D:all/></D:privilege></D:grant></D:ace></D:acl>`, groupID), nil), http.StatusForbidden)
	if !strings.Contains(abstractACE.body, "no-abstract") {
		t.Fatalf("CardDAV abstract ACL privilege omitted its precondition: %s", abstractACE.body)
	}
	davE2EExpect(t, davE2ERequest(client, http.MethodGet, contactURL, delegateToken, "", "", nil), http.StatusOK)
	query := `<C:addressbook-query xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav"><D:prop><D:getetag/><C:address-data/></D:prop><C:filter><C:prop-filter name="FN"/></C:filter></C:addressbook-query>`
	queryResult := davE2EExpect(t, davE2ERequest(client, "REPORT", bookURL, delegateToken, "application/xml", query, nil), http.StatusMultiStatus)
	if !strings.Contains(queryResult.body, "one.vcf") || !strings.Contains(queryResult.body, "BEGIN:VCARD") {
		t.Fatalf("shared address-book query omitted contact: %s", queryResult.body)
	}
	multiget := fmt.Sprintf(`<C:addressbook-multiget xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav"><D:prop><D:getetag/><C:address-data/></D:prop><D:href>/carddav/%s/addressbooks/team/one.vcf</D:href></C:addressbook-multiget>`, owner[1])
	multigetResult := davE2EExpect(t, davE2ERequest(client, "REPORT", bookURL, delegateToken, "application/xml", multiget, nil), http.StatusMultiStatus)
	if !strings.Contains(multigetResult.body, "one.vcf") || !strings.Contains(multigetResult.body, "BEGIN:VCARD") {
		t.Fatalf("shared address-book multiget omitted contact: %s", multigetResult.body)
	}
	syncResult := davE2EExpect(t, davE2ERequest(client, "REPORT", bookURL, delegateToken, "application/xml", `<D:sync-collection xmlns:D="DAV:"><D:sync-token/><D:sync-level>1</D:sync-level><D:prop><D:getetag/></D:prop></D:sync-collection>`, nil), http.StatusMultiStatus)
	if !strings.Contains(syncResult.body, "one.vcf") || !strings.Contains(syncResult.body, "sync-token") {
		t.Fatalf("shared address-book sync omitted contact: %s", syncResult.body)
	}
	syncToken := regexp.MustCompile(`<sync-token[^>]*>([^<]+)</sync-token>`).FindStringSubmatch(syncResult.body)
	if len(syncToken) != 2 {
		t.Fatalf("shared address-book sync returned no usable token: %s", syncResult.body)
	}
	contactID := accessGroupsE2EFindResourceID(t, client, base, adminToken, "contact", "rpath", "/carddav/"+owner[1]+"/addressbooks/team/one.vcf")
	davE2EExpect(t, davE2ERequest(client, http.MethodGet, base+"/api/contact/"+contactID, delegateToken, "", "", nil), http.StatusOK)
	// Revoke only this contact's shared group. Book access and sibling contacts
	// remain readable; neither a known href nor multiget may bypass revocation.
	davE2EExpect(t, davE2ERequest(client, http.MethodDelete, base+"/api/contact/"+contactID+"/relationships/usergroup_id", adminToken,
		"application/vnd.api+json", fmt.Sprintf(`{"data":[{"type":"usergroup","id":%q}]}`, groupID), nil), http.StatusNoContent)
	davE2EExpect(t, davE2ERequest(client, "PROPFIND", bookURL, delegateToken, "application/xml",
		`<D:propfind xmlns:D="DAV:"><D:prop><D:displayname/></D:prop></D:propfind>`, nil), http.StatusMultiStatus)
	davE2EExpect(t, davE2ERequest(client, http.MethodGet, contactURL, delegateToken, "", "", nil), http.StatusNotFound)
	davE2EExpect(t, davE2ERequest(client, http.MethodGet, bookURL+"two.vcf", delegateToken, "", "", nil), http.StatusOK)
	queryResult = davE2EExpect(t, davE2ERequest(client, "REPORT", bookURL, delegateToken, "application/xml", query, nil), http.StatusMultiStatus)
	if strings.Contains(queryResult.body, "one.vcf") || !strings.Contains(queryResult.body, "two.vcf") {
		t.Fatalf("contact query did not enforce individual revocation: %s", queryResult.body)
	}
	mixedMultiget := strings.Replace(multiget, "</C:addressbook-multiget>",
		fmt.Sprintf(`<D:href>/carddav/%s/addressbooks/team/two.vcf</D:href></C:addressbook-multiget>`, owner[1]), 1)
	multigetResult = davE2EExpect(t, davE2ERequest(client, "REPORT", bookURL, delegateToken, "application/xml", mixedMultiget, nil), http.StatusMultiStatus)
	if strings.Contains(multigetResult.body, "UID:dav-condition-test") || !strings.Contains(multigetResult.body, "UID:card-delete-0") || !strings.Contains(multigetResult.body, "404") {
		t.Fatalf("multiget leaked revoked contact or omitted readable sibling: %s", multigetResult.body)
	}
	davE2EExpect(t, davE2ERequest(client, http.MethodGet, contactURL, ownerToken, "", "", nil), http.StatusOK)
	davE2EExpect(t, davE2ERequest(client, http.MethodGet, contactURL, adminToken, "", "", nil), http.StatusOK)
	davE2EExpect(t, share(auth.GroupRead|auth.GroupPeek), http.StatusOK)
	davE2EExpect(t, davE2ERequest(client, http.MethodGet, contactURL, delegateToken, "", "", nil), http.StatusOK)
	if response := davE2ERequest(client, http.MethodGet, contactURL, outsiderToken, "", "", nil); response.err != nil || response.status == http.StatusOK {
		t.Fatalf("share exposed contact to outsider: %+v", response)
	}
	if response := davE2ERequest(client, "PROPPATCH", bookURL, delegateToken, "application/xml", patch, nil); response.err != nil || !strings.Contains(response.body, "403") {
		t.Fatalf("read-only delegate changed book properties: %+v", response)
	}
	if response := davE2ERequest(client, "ACL", bookURL, delegateToken, "application/xml", `<D:acl xmlns:D="DAV:"/>`, nil); response.err != nil || response.status != http.StatusForbidden {
		t.Fatalf("read-only delegate replaced address-book ACL: %+v", response)
	}
	davE2EExpect(t, share(auth.GroupRead|auth.GroupPeek|auth.GroupUpdate), http.StatusOK)
	// Book Update does not authorize a contact after its own group is revoked.
	davE2EExpect(t, davE2ERequest(client, http.MethodPut, contactURL, delegateToken, "text/vcard", davE2ECardB, nil), http.StatusCreated)
	davE2EExpect(t, davE2ERequest(client, http.MethodDelete, base+"/api/contact/"+contactID+"/relationships/usergroup_id", adminToken,
		"application/vnd.api+json", fmt.Sprintf(`{"data":[{"type":"usergroup","id":%q}]}`, groupID), nil), http.StatusNoContent)
	assertDAVCardPutDenied(t, client, bookURL, contactURL, adminToken, delegateToken, http.StatusForbidden)
	davE2EExpect(t, davE2ERequest(client, http.MethodPut, contactURL, ownerToken, "text/vcard", davE2ECardA, nil), http.StatusCreated)
	davE2EExpect(t, share(auth.GroupRead|auth.GroupPeek|auth.GroupUpdate), http.StatusOK)
	assertDeleteDenied(delegateToken, http.StatusForbidden)
	staleSync := fmt.Sprintf(`<D:sync-collection xmlns:D="DAV:"><D:sync-token>%s</D:sync-token><D:sync-level>1</D:sync-level><D:prop><D:getetag/></D:prop></D:sync-collection>`, syncToken[1])
	invalid := davE2EExpect(t, davE2ERequest(client, "REPORT", bookURL, delegateToken, "application/xml", staleSync, nil), http.StatusForbidden)
	if !strings.Contains(invalid.body, "valid-sync-token") {
		t.Fatalf("changed address-book access retained an old sync token: %s", invalid.body)
	}
	davE2EExpect(t, share(0), http.StatusOK)
	if response := davE2ERequest(client, http.MethodGet, base+"/api/contact/"+contactID, delegateToken, "", "", nil); response.err != nil || response.status == http.StatusOK {
		t.Fatalf("revoked delegate retained JSON:API contact access: %+v", response)
	}
	shareUser := func(grant auth.AuthPermission) davE2EResponse {
		return davE2ERequest(client, http.MethodPost, base+"/action/address_book/share_user", ownerToken, "application/json",
			fmt.Sprintf(`{"attributes":{"address_book_reference_id":%q,"user_account_id":%q,"permission":%d}}`, bookID, delegateID, grant), nil)
	}
	davE2EExpect(t, shareUser(auth.GroupRead|auth.GroupPeek), http.StatusOK)
	assertDeleteDenied(delegateToken, http.StatusForbidden)
	davE2EExpect(t, davE2ERequest(client, http.MethodGet, contactURL, delegateToken, "", "", nil), http.StatusOK)
	davE2EExpect(t, shareUser(0), http.StatusOK)
	assertDeleteDenied(delegateToken, http.StatusNotFound)
	readACL := fmt.Sprintf(`<D:acl xmlns:D="DAV:"><D:ace><D:principal><D:href>/carddav/groups/%s/</D:href></D:principal><D:grant><D:privilege><D:read/></D:privilege></D:grant></D:ace></D:acl>`, groupID)
	davE2EExpect(t, davE2ERequest(client, "ACL", bookURL, ownerToken, "application/xml", readACL, nil), http.StatusOK)
	assertDeleteDenied(delegateToken, http.StatusForbidden)
	acl := fmt.Sprintf(`<D:acl xmlns:D="DAV:"><D:ace><D:principal><D:href>/carddav/groups/%s/</D:href></D:principal><D:grant><D:privilege><D:read/></D:privilege><D:privilege><D:write-content/></D:privilege><D:privilege><D:write-properties/></D:privilege><D:privilege><D:bind/></D:privilege><D:privilege><D:unbind/></D:privilege></D:grant></D:ace></D:acl>`, groupID)
	davE2EExpect(t, davE2ERequest(client, "ACL", bookURL, ownerToken, "application/xml", acl, nil), http.StatusOK)
	// The same row boundary applies when book Update comes from a grant-only ACL.
	davE2EExpect(t, davE2ERequest(client, http.MethodDelete, base+"/api/contact/"+contactID+"/relationships/usergroup_id", adminToken,
		"application/vnd.api+json", fmt.Sprintf(`{"data":[{"type":"usergroup","id":%q}]}`, groupID), nil), http.StatusNoContent)
	assertDAVCardPutDenied(t, client, bookURL, contactURL, adminToken, delegateToken, http.StatusForbidden)
	createdURL := bookURL + "delegate.vcf"
	createdCard := strings.Replace(davE2ECardA, "UID:dav-condition-test", "UID:card-acl-delegate", 1)
	davE2EExpect(t, davE2ERequest(client, http.MethodPut, createdURL, delegateToken, "text/vcard", createdCard, nil), http.StatusCreated)
	// The book owner has no row grant on this delegate-owned contact.
	davE2EExpect(t, davE2ERequest(client, http.MethodGet, createdURL, ownerToken, "", "", nil), http.StatusNotFound)
	davE2EExpect(t, davE2ERequest(client, http.MethodGet, createdURL, adminToken, "", "", nil), http.StatusOK)
	// A grant-only ACL also cannot authorize updates to a row hidden from the book owner.
	assertDAVCardPutDenied(t, client, bookURL, createdURL, adminToken, ownerToken, http.StatusForbidden)
	// An explicit delete grant permits a contact delete through the same backend.
	davE2EExpect(t, davE2ERequest(client, http.MethodDelete, createdURL, delegateToken, "", "", nil), http.StatusNoContent)
	davE2EExpect(t, davE2ERequest(client, http.MethodPut, createdURL, delegateToken, "text/vcard", createdCard, nil), http.StatusCreated)
	davE2EExpect(t, davE2ERequest(client, "PROPPATCH", bookURL, delegateToken, "application/xml", patch, nil), http.StatusMultiStatus)
	aclProps := davE2EExpect(t, davE2ERequest(client, "PROPFIND", bookURL, ownerToken, "application/xml",
		`<D:propfind xmlns:D="DAV:"><D:prop><D:acl/><D:owner/><D:acl-restrictions/></D:prop></D:propfind>`, nil), http.StatusMultiStatus)
	if !strings.Contains(aclProps.body, "/carddav/groups/"+groupID+"/") || !strings.Contains(aclProps.body, "grant-only") {
		t.Fatalf("CardDAV ACL discovery incomplete: %s", aclProps.body)
	}
	davE2EExpect(t, davE2ERequest(client, "ACL", bookURL, ownerToken, "application/xml", `<D:acl xmlns:D="DAV:"/>`, nil), http.StatusOK)
	if response := davE2ERequest(client, http.MethodGet, createdURL, delegateToken, "", "", nil); response.err != nil || response.status == http.StatusOK {
		t.Fatalf("revoked delegate read its contact through CardDAV: %+v", response)
	}
	davE2EExpect(t, davE2ERequest(client, http.MethodGet, createdURL, ownerToken, "", "", nil), http.StatusNotFound)
	// A child without Delete blocks the whole operation, even when hidden from
	// the deleting account. No earlier child or sync history may disappear.
	patchPermission := func(table, ref string, grant auth.AuthPermission) {
		t.Helper()
		accessGroupsE2ERequestJSON(t, client, http.MethodPatch, base+"/api/"+table+"/"+ref, adminToken,
			accessGroupsE2ERecordPayload(table, ref, map[string]interface{}{"permission": int64(grant)}), http.StatusOK)
	}
	lastContactID := accessGroupsE2EFindResourceID(t, client, base, adminToken, "contact", "rpath", "/carddav/"+owner[1]+"/addressbooks/team/three.vcf")
	patchPermission("contact", lastContactID, 0)
	davE2EExpect(t, davE2ERequest(client, http.MethodGet, bookURL+"three.vcf", ownerToken, "", "", nil), http.StatusNotFound)
	davE2EExpect(t, davE2ERequest(client, http.MethodGet, bookURL+"three.vcf", adminToken, "", "", nil), http.StatusOK)
	davE2EExpect(t, davE2ERequest(client, http.MethodDelete, bookURL, ownerToken, "", "", nil), http.StatusForbidden)
	patchPermission("contact", lastContactID, auth.UserCRUD)
	assertIntact()
	patchPermission("contact", contactID, auth.UserRead|auth.UserPeek)
	assertDAVCardPutDenied(t, client, bookURL, contactURL, adminToken, ownerToken, http.StatusForbidden)
	patchPermission("contact", contactID, auth.UserRead|auth.UserPeek|auth.UserUpdate)
	assertDeleteDenied(ownerToken, http.StatusForbidden)
	patchPermission("contact", contactID, auth.UserCRUD)
	patchPermission("address_book", bookID, (auth.UserCRUD|auth.UserExecute)&^auth.UserDelete)
	davE2EExpect(t, davE2ERequest(client, http.MethodDelete, bookURL, ownerToken, "", "", nil), http.StatusForbidden)
	assertIntact()
	patchPermission("address_book", bookID, auth.UserCRUD|auth.UserExecute)
	// Revocation of Delete takes effect immediately after an allowed delete.
	davE2EExpect(t, share(auth.GroupRead|auth.GroupPeek|auth.GroupUpdate|auth.GroupDelete), http.StatusOK)
	davE2EExpect(t, davE2ERequest(client, http.MethodDelete, contactURL, delegateToken, "", "", nil), http.StatusNoContent)
	davE2EExpect(t, davE2ERequest(client, http.MethodPut, contactURL, ownerToken, "text/vcard", davE2ECardA, nil), http.StatusCreated)
	davE2EExpect(t, share(auth.GroupRead|auth.GroupPeek|auth.GroupUpdate), http.StatusOK)
	assertDeleteDenied(delegateToken, http.StatusForbidden)
	davE2EExpect(t, share(auth.GroupRead|auth.GroupPeek|auth.GroupUpdate|auth.GroupDelete), http.StatusOK)
	davE2EExpect(t, davE2ERequest(client, http.MethodDelete, bookURL, delegateToken, "", "", nil), http.StatusNoContent)
	for _, target := range append(contactURLs, createdURL) {
		davE2EExpect(t, davE2ERequest(client, http.MethodGet, target, ownerToken, "", "", nil), http.StatusNotFound)
	}
	davE2EExpect(t, davE2ERequest(client, "PROPFIND", bookURL, ownerToken, "application/xml",
		`<D:propfind xmlns:D="DAV:"><D:prop><D:displayname/></D:prop></D:propfind>`, nil), http.StatusNotFound)
}

func TestDAVCardDeleteTablePermissionRealE2E(t *testing.T) {
	requireRealE2E(t)
	for _, deniedTable := range []string{"address_book", "contact"} {
		t.Run(deniedTable, func(t *testing.T) {
			bookGrant, contactGrant := auth.GroupCRUD|auth.GroupExecute, auth.GroupCRUD
			if deniedTable == "address_book" {
				bookGrant &^= auth.GroupDelete
			} else {
				contactGrant &^= auth.GroupDelete
			}
			options := transportE2EDaptinOptions{
				connectionString: filepath.Join(t.TempDir(), "table-delete.db"),
				schema:           davCardACLTestSchema(bookGrant, contactGrant),
			}
			f := startDaptinE2E(t, options)
			admin := f.SignupAdmin(t)
			ftpE2ESetConfig(t, f.Client, f.URL, admin, "caldav.enable", "true")
			f.Process.stopProcess()
			f = startDaptinE2E(t, options)
			ownerToken := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "delete-table-owner")
			ownerID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", "delete-table-owner@test.local")
			bookURL := f.URL + "/carddav/" + ownerID + "/addressbooks/team/"
			contactURL := bookURL + "one.vcf"
			mkcol := `<D:mkcol xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav"><D:set><D:prop><D:resourcetype><D:collection/><C:addressbook/></D:resourcetype></D:prop></D:set></D:mkcol>`
			davE2EExpect(t, davE2ERequest(f.Client, "MKCOL", bookURL, ownerToken, "application/xml", mkcol, nil), http.StatusCreated)
			davE2EExpect(t, davE2ERequest(f.Client, http.MethodPut, contactURL, ownerToken, "text/vcard", davE2ECardA, nil), http.StatusCreated)
			davE2EExpect(t, davE2ERequest(f.Client, http.MethodDelete, bookURL, ownerToken, "", "", nil), http.StatusForbidden)
			if deniedTable == "contact" {
				davE2EExpect(t, davE2ERequest(f.Client, http.MethodDelete, contactURL, ownerToken, "", "", nil), http.StatusForbidden)
			}
			davE2EExpect(t, davE2ERequest(f.Client, http.MethodGet, contactURL, ownerToken, "", "", nil), http.StatusOK)
			// Administrator authority still permits removal of the same rows.
			davE2EExpect(t, davE2ERequest(f.Client, http.MethodDelete, bookURL, admin, "", "", nil), http.StatusNoContent)
			davE2EExpect(t, davE2ERequest(f.Client, http.MethodGet, contactURL, ownerToken, "", "", nil), http.StatusNotFound)
		})
	}
}

// Check both authorization ordering and the absence of content or sync side effects.
func assertDAVCardPutDenied(t *testing.T, client *http.Client, bookURL, contactURL, adminToken, token string, status int) {
	t.Helper()
	before := davE2EExpect(t, davE2ERequest(client, http.MethodGet, contactURL, adminToken, "", "", nil), http.StatusOK)
	sync := davE2EExpect(t, davE2ERequest(client, "REPORT", bookURL, adminToken, "application/xml",
		`<D:sync-collection xmlns:D="DAV:"><D:sync-token/><D:sync-level>1</D:sync-level><D:prop><D:getetag/></D:prop></D:sync-collection>`, nil), http.StatusMultiStatus)
	checkpoint := regexp.MustCompile(`<sync-token[^>]*>([^<]+)</sync-token>`).FindStringSubmatch(sync.body)
	if len(checkpoint) != 2 {
		t.Fatalf("missing sync checkpoint before denied PUT: %s", sync.body)
	}
	for _, headers := range []http.Header{
		nil,
		{"If-Match": {before.header.Get("ETag")}},
		{"If-Match": {`"wrong-etag"`}},
		{"If-None-Match": {"*"}},
	} {
		davE2EExpect(t, davE2ERequest(client, http.MethodPut, contactURL, token, "text/vcard", davE2ECardB, headers), status)
	}
	after := davE2EExpect(t, davE2ERequest(client, http.MethodGet, contactURL, adminToken, "", "", nil), http.StatusOK)
	if after.body != before.body || after.header.Get("ETag") != before.header.Get("ETag") {
		t.Fatalf("denied PUT changed contact content or ETag: before=%+v after=%+v", before, after)
	}
	sync = davE2EExpect(t, davE2ERequest(client, "REPORT", bookURL, adminToken, "application/xml",
		fmt.Sprintf(`<D:sync-collection xmlns:D="DAV:"><D:sync-token>%s</D:sync-token><D:sync-level>1</D:sync-level><D:prop><D:getetag/></D:prop></D:sync-collection>`, checkpoint[1]), nil), http.StatusMultiStatus)
	if strings.Contains(sync.body, ".vcf") {
		t.Fatalf("denied PUT changed contact sync history: %s", sync.body)
	}
}

func TestDAVCardUpdateTablePermissionRealE2E(t *testing.T) {
	requireRealE2E(t)
	options := transportE2EDaptinOptions{
		connectionString: filepath.Join(t.TempDir(), "table-update.db"),
		schema:           davCardACLTestSchema(auth.GroupCRUD|auth.GroupExecute, auth.GroupCRUD&^auth.GroupUpdate),
	}
	f := startDaptinE2E(t, options)
	admin := f.SignupAdmin(t)
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "caldav.enable", "true")
	f.Process.stopProcess()
	f = startDaptinE2E(t, options)
	ownerToken := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "update-table-owner")
	ownerID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", "update-table-owner@test.local")
	bookURL := f.URL + "/carddav/" + ownerID + "/addressbooks/team/"
	contactURL := bookURL + "one.vcf"
	mkcol := `<D:mkcol xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav"><D:set><D:prop><D:resourcetype><D:collection/><C:addressbook/></D:resourcetype></D:prop></D:set></D:mkcol>`
	davE2EExpect(t, davE2ERequest(f.Client, "MKCOL", bookURL, ownerToken, "application/xml", mkcol, nil), http.StatusCreated)
	davE2EExpect(t, davE2ERequest(f.Client, http.MethodPut, contactURL, ownerToken, "text/vcard", davE2ECardA, nil), http.StatusCreated)
	assertDAVCardPutDenied(t, f.Client, bookURL, contactURL, admin, ownerToken, http.StatusForbidden)
	// Administrator-group authority applies to both table and row checks.
	davE2EExpect(t, davE2ERequest(f.Client, http.MethodPut, contactURL, admin, "text/vcard", davE2ECardB, nil), http.StatusCreated)
	updated := davE2EExpect(t, davE2ERequest(f.Client, http.MethodGet, contactURL, ownerToken, "", "", nil), http.StatusOK)
	if !strings.Contains(updated.body, "FN:Second") {
		t.Fatalf("authorized administrator update was not persisted: %s", updated.body)
	}
}

func TestDAVCardCreateAndMetadataTablePermissionsRealE2E(t *testing.T) {
	requireRealE2E(t)
	runDAVCardCreateAndMetadataTablePermissionsRealE2E(t, "sqlite3", filepath.Join(t.TempDir(), "table-writes.db"))
}

func TestDAVCollectionNamesRespectTableCreateRealE2E(t *testing.T) {
	requireRealE2E(t)
	grant := auth.GroupPeek | auth.GroupRefer
	schema := davCardACLTestSchema(grant, auth.GroupCRUD) + fmt.Sprintf(`  - TableName: collection
    DefaultPermission: %d
    AccessGroups:
      - Name: users
        Permission: %d
`, auth.UserCRUD|auth.UserExecute, grant)
	options := transportE2EDaptinOptions{
		databaseType: "sqlite3", connectionString: filepath.Join(t.TempDir(), "collection-permissions.db"), schema: schema,
	}
	f := startDaptinE2E(t, options)
	admin := f.SignupAdmin(t)
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "caldav.enable", "true")
	f.Process.stopProcess()
	f = startDaptinE2E(t, options)
	owner := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "dav-collection-owner")
	ownerID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", "dav-collection-owner@test.local")

	for _, collection := range []struct {
		table  string
		method string
		home   string
	}{
		{"address_book", "MKCOL", "/carddav/" + ownerID + "/addressbooks/"},
		{"collection", "MKCALENDAR", "/caldav/" + ownerID + "/calendars/"},
	} {
		t.Run(collection.method, func(t *testing.T) {
			create := func(name string, want int) {
				t.Helper()
				davE2EExpect(t, davE2ERequest(f.Client, collection.method, f.URL+collection.home+name+"/", owner, "", "", nil), want)
			}
			create("team", http.StatusForbidden)
			create("relationships", http.StatusForbidden)
			accessGroupsE2EAssertListCount(t, f.Client, f.URL, admin, collection.table, 0)

			worldID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "world", "table_name", collection.table)
			accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/world/"+worldID, admin,
				accessGroupsE2ERecordPayload("world", worldID, map[string]interface{}{
					"permission": int64(auth.UserCRUD | auth.GuestCreate),
				}), http.StatusOK)
			create("relationships", http.StatusCreated)
			accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, collection.table, "name", "relationships")
		})
	}
}

func TestDAVCardCreateAndMetadataTablePermissionsPostgresRealE2E(t *testing.T) {
	requireRealE2E(t)
	dsn := os.Getenv("DAPTIN_TEST_POSTGRES_DSN")
	if dsn == "" {
		if os.Getenv("DAPTIN_E2E_MAIL_POSTGRES_BIN") == "" {
			t.Skip("set DAPTIN_TEST_POSTGRES_DSN or DAPTIN_E2E_MAIL_POSTGRES_BIN for disposable PostgreSQL")
		}
		dsn = mailProtocolDatabase(t).connectionString
	}
	runDAVCardCreateAndMetadataTablePermissionsRealE2E(t, "postgres", dsn)
}

func runDAVCardCreateAndMetadataTablePermissionsRealE2E(t *testing.T, databaseType, connectionString string) {
	t.Helper()
	options := transportE2EDaptinOptions{
		databaseType: databaseType, connectionString: connectionString,
		schema: davCardACLTestSchema(auth.GroupRead|auth.GroupPeek, auth.GroupRead|auth.GroupPeek),
	}
	f := startDaptinE2E(t, options)
	admin := f.SignupAdmin(t)
	ftpE2ESetConfig(t, f.Client, f.URL, admin, "caldav.enable", "true")
	f.Process.stopProcess()
	f = startDaptinE2E(t, options)
	shareUser := accessGroupsE2EFindActionID(t, f.Client, f.URL, admin, "address_book", "share_user")
	accessGroupsE2EGrantUsersExecute(t, f.Client, f.URL, admin, "action", shareUser)
	owner := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "table-writes-owner")
	ownerID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", "table-writes-owner@test.local")
	delegate := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "table-writes-delegate")
	delegateID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", "table-writes-delegate@test.local")
	worlds := map[string]string{}
	for _, table := range []string{"address_book", "contact"} {
		worlds[table] = accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "world", "table_name", table)
	}
	setGrant := func(t *testing.T, table string, grant auth.AuthPermission) {
		t.Helper()
		accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/world/"+worlds[table], admin,
			accessGroupsE2ERecordPayload("world", worlds[table], map[string]interface{}{
				"permission": int64(auth.UserCRUD | auth.GuestRead | auth.GuestPeek | grant),
			}), http.StatusOK)
	}
	bookID := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "address_book", map[string]interface{}{
		"name": "seed", "display_name": "Original", "description": "Original description",
	})
	accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/address_book/"+bookID, admin,
		accessGroupsE2ERecordPayload("address_book", bookID, map[string]interface{}{
			"user_account_id": ownerID, "permission": int64(auth.UserCRUD | auth.UserExecute),
		}), http.StatusOK)
	setBookPermission := func(t *testing.T, grant auth.AuthPermission) {
		t.Helper()
		accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/address_book/"+bookID, admin,
			accessGroupsE2ERecordPayload("address_book", bookID, map[string]interface{}{"permission": int64(grant)}), http.StatusOK)
	}
	davE2EExpect(t, davE2ERequest(f.Client, http.MethodPost, f.URL+"/action/address_book/share_user", owner, "application/json",
		fmt.Sprintf(`{"attributes":{"address_book_reference_id":%q,"user_account_id":%q,"permission":%d}}`, bookID, delegateID,
			auth.GroupRead|auth.GroupPeek|auth.GroupCreate|auth.GroupRefer|auth.GroupUpdate), nil), http.StatusOK)
	homeURL := f.URL + "/carddav/" + ownerID + "/addressbooks/"
	bookURL := homeURL + "seed/"
	mkcol := `<D:mkcol xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav"><D:set><D:prop><D:resourcetype><D:collection/><C:addressbook/></D:resourcetype><D:displayname>Created</D:displayname></D:prop></D:set></D:mkcol>`

	t.Run("MKCOL", func(t *testing.T) {
		deny := func(name string, count int) {
			t.Helper()
			accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, f.URL+"/api/address_book", owner,
				accessGroupsE2ERecordPayload("address_book", "", map[string]interface{}{"name": name}), http.StatusForbidden)
			davE2EExpect(t, davE2ERequest(f.Client, "MKCOL", homeURL+name+"/", owner, "application/xml", mkcol, nil), http.StatusForbidden)
			accessGroupsE2EAssertListCount(t, f.Client, f.URL, admin, "address_book", count)
		}
		deny("denied", 1)
		// Administrator authority remains valid while ordinary users are denied.
		davE2EExpect(t, davE2ERequest(f.Client, "MKCOL", f.URL+"/carddav/"+accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "name", "E2E Admin")+"/addressbooks/admin/", admin, "application/xml", mkcol, nil), http.StatusCreated)
		setGrant(t, "address_book", auth.GuestCreate)
		davE2EExpect(t, davE2ERequest(f.Client, "MKCOL", homeURL+"cross-principal/", delegate, "application/xml", mkcol, nil), http.StatusForbidden)
		davE2EExpect(t, davE2ERequest(f.Client, "MKCOL", homeURL+"anonymous/", "", "application/xml", mkcol, nil), http.StatusUnauthorized)
		accessGroupsE2EAssertListCount(t, f.Client, f.URL, admin, "address_book", 2)
		davE2EExpect(t, davE2ERequest(f.Client, "MKCOL", homeURL+"allowed/", owner, "application/xml", mkcol, nil), http.StatusCreated)
		createdID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "address_book", "name", "allowed")
		created := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/address_book/"+createdID, admin, nil, http.StatusOK).(map[string]interface{})
		if attrs := created["data"].(map[string]interface{})["attributes"].(map[string]interface{}); attrs["user_account_id"] != ownerID {
			t.Fatalf("MKCOL did not preserve active ownership: %#v", attrs)
		}
		setGrant(t, "address_book", 0)
		deny("revoked", 3)
	})

	t.Run("new contact PUT", func(t *testing.T) {
		checkpoint := func() string {
			t.Helper()
			response := davE2EExpect(t, davE2ERequest(f.Client, "REPORT", bookURL, admin, "application/xml",
				`<D:sync-collection xmlns:D="DAV:"><D:sync-token/><D:sync-level>1</D:sync-level><D:prop><D:getetag/></D:prop></D:sync-collection>`, nil), http.StatusMultiStatus)
			match := regexp.MustCompile(`<sync-token[^>]*>([^<]+)</sync-token>`).FindStringSubmatch(response.body)
			if len(match) != 2 {
				t.Fatalf("missing contact sync checkpoint: %s", response.body)
			}
			return match[1]
		}
		denyDAV := func(token, name string, count int) {
			t.Helper()
			before := checkpoint()
			for _, headers := range []http.Header{nil, {"If-None-Match": {"*"}}, {"If-Match": {`"missing"`}}} {
				davE2EExpect(t, davE2ERequest(f.Client, http.MethodPut, bookURL+name+".vcf", token, "text/vcard", davE2ECardA, headers), http.StatusForbidden)
			}
			accessGroupsE2EAssertListCount(t, f.Client, f.URL, admin, "contact", count)
			davE2EExpect(t, davE2ERequest(f.Client, http.MethodGet, bookURL+name+".vcf", admin, "", "", nil), http.StatusNotFound)
			if after := checkpoint(); after != before {
				t.Fatalf("denied contact creation changed sync token: %s -> %s", before, after)
			}
		}
		deny := func(token, name string, count int) {
			t.Helper()
			accessGroupsE2EAssertStatus(t, f.Client, http.MethodPost, f.URL+"/api/contact", token,
				accessGroupsE2ERecordPayload("contact", "", map[string]interface{}{"rpath": "/api-denied.vcf", "address_book_id": bookID}), http.StatusForbidden)
			denyDAV(token, name, count)
		}
		deny(owner, "denied", 0)
		deny(delegate, "delegate-denied", 0)
		davE2EExpect(t, davE2ERequest(f.Client, http.MethodPut, bookURL+"admin.vcf", admin, "text/vcard", davE2ECardA, nil), http.StatusCreated)
		setGrant(t, "contact", auth.GuestCreate)
		davE2EExpect(t, davE2ERequest(f.Client, http.MethodPut, bookURL+"allowed.vcf", owner, "text/vcard", davE2ECardA, nil), http.StatusCreated)
		contactID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "contact", "rpath", "/carddav/"+ownerID+"/addressbooks/seed/allowed.vcf")
		created := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/contact/"+contactID, admin, nil, http.StatusOK).(map[string]interface{})
		if attrs := created["data"].(map[string]interface{})["attributes"].(map[string]interface{}); attrs["user_account_id"] != ownerID {
			t.Fatalf("PUT did not preserve active ownership: %#v", attrs)
		}
		// Table Create must not replace either collection-row requirement.
		for _, grant := range []auth.AuthPermission{auth.UserRead | auth.UserPeek | auth.UserCreate, auth.UserRead | auth.UserPeek | auth.UserRefer} {
			setBookPermission(t, grant)
			denyDAV(owner, "row-denied", 2)
		}
		setBookPermission(t, auth.UserCRUD|auth.UserExecute)
		// A delegated creator owns its contact; earlier contacts inherit the share.
		davE2EExpect(t, davE2ERequest(f.Client, http.MethodGet, bookURL+"allowed.vcf", delegate, "", "", nil), http.StatusOK)
		davE2EExpect(t, davE2ERequest(f.Client, http.MethodPut, bookURL+"delegated.vcf", delegate, "text/vcard", davE2ECardA, nil), http.StatusCreated)
		delegatedID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "contact", "rpath", "/carddav/"+ownerID+"/addressbooks/seed/delegated.vcf")
		delegated := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/contact/"+delegatedID, admin, nil, http.StatusOK).(map[string]interface{})
		if attrs := delegated["data"].(map[string]interface{})["attributes"].(map[string]interface{}); attrs["user_account_id"] != delegateID {
			t.Fatalf("delegated PUT did not preserve active ownership: %#v", attrs)
		}
		setGrant(t, "contact", 0)
		deny(owner, "revoked", 3)
		deny(delegate, "delegate-revoked", 3)
	})

	t.Run("PROPPATCH", func(t *testing.T) {
		patch := `<D:propertyupdate xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav"><D:set><D:prop><D:displayname>Updated</D:displayname><C:addressbook-description>Updated description</C:addressbook-description></D:prop></D:set></D:propertyupdate>`
		properties := func() string {
			t.Helper()
			return davE2EExpect(t, davE2ERequest(f.Client, "PROPFIND", bookURL, admin, "application/xml",
				`<D:propfind xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav"><D:prop><D:displayname/><C:addressbook-description/></D:prop></D:propfind>`, nil), http.StatusMultiStatus).body
		}
		deny := func(token string) {
			t.Helper()
			before := properties()
			accessGroupsE2EAssertStatus(t, f.Client, http.MethodPatch, f.URL+"/api/address_book/"+bookID, token,
				accessGroupsE2ERecordPayload("address_book", bookID, map[string]interface{}{"display_name": "Denied"}), http.StatusForbidden)
			for _, value := range []string{strings.ReplaceAll(patch, "Updated", "Denied"), `<D:propertyupdate xmlns:D="DAV:"><D:remove><D:prop><D:displayname/></D:prop></D:remove></D:propertyupdate>`} {
				response := davE2EExpect(t, davE2ERequest(f.Client, "PROPPATCH", bookURL, token, "application/xml", value, nil), http.StatusMultiStatus)
				if !strings.Contains(response.body, "403 Forbidden") || strings.Contains(response.body, "200 OK") {
					t.Fatalf("denied PROPPATCH omitted property failures: %s", response.body)
				}
			}
			if after := properties(); after != before {
				t.Fatalf("denied PROPPATCH changed metadata: before=%s after=%s", before, after)
			}
		}
		deny(owner)
		deny(delegate)
		davE2EExpect(t, davE2ERequest(f.Client, "PROPPATCH", bookURL, admin, "application/xml", patch, nil), http.StatusMultiStatus)
		setGrant(t, "address_book", auth.GuestUpdate)
		setBookPermission(t, auth.UserRead|auth.UserPeek)
		deny(owner)
		setBookPermission(t, auth.UserCRUD|auth.UserExecute)
		patch = strings.ReplaceAll(patch, "Updated", "Owner updated")
		davE2EExpect(t, davE2ERequest(f.Client, "PROPPATCH", bookURL, owner, "application/xml", patch, nil), http.StatusMultiStatus)
		if got := properties(); !strings.Contains(got, "Owner updated description") || !strings.Contains(got, ">Owner updated<") {
			t.Fatalf("allowed PROPPATCH did not persist metadata: %s", got)
		}
		delegatedPatch := strings.ReplaceAll(patch, "Owner updated", "Delegate updated")
		response := davE2EExpect(t, davE2ERequest(f.Client, "PROPPATCH", bookURL, delegate, "application/xml", delegatedPatch, nil), http.StatusMultiStatus)
		if strings.Contains(response.body, "403 Forbidden") || !strings.Contains(properties(), "Delegate updated description") {
			t.Fatalf("delegated PROPPATCH did not persist metadata: %s", response.body)
		}
		// A protected property rejects the whole request, including valid siblings.
		before := properties()
		mixed := `<D:propertyupdate xmlns:D="DAV:"><D:set><D:prop><D:displayname>Must not persist</D:displayname><D:owner><D:href>/attacker/</D:href></D:owner></D:prop></D:set></D:propertyupdate>`
		response = davE2EExpect(t, davE2ERequest(f.Client, "PROPPATCH", bookURL, owner, "application/xml", mixed, nil), http.StatusMultiStatus)
		if !strings.Contains(response.body, "403 Forbidden") || strings.Contains(response.body, "200 OK") || properties() != before {
			t.Fatalf("mixed protected PROPPATCH was not atomic: %s", response.body)
		}
		setGrant(t, "address_book", 0)
		deny(owner)
		deny(delegate)
	})
}
