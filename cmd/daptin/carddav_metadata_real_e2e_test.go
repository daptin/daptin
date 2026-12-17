package main

import (
	"encoding/xml"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestCardDAVMetadataIfMatchRealE2E(t *testing.T) {
	options := transportE2EDaptinOptions{
		databaseType: "sqlite3", connectionString: filepath.Join(t.TempDir(), "carddav.db"),
		schema: davE2EAccessSchema,
	}
	fixture := startDaptinE2E(t, options)
	admin := fixture.SignupAdmin(t)
	ftpE2ESetConfig(t, fixture.Client, fixture.URL, admin, "caldav.enable", "true")
	fixture.Process.stopProcess()
	fixture = startDaptinE2E(t, options)
	owner := accessGroupsE2ESignupSigninUser(t, fixture.Client, fixture.URL, admin, "carddav-metadata-owner")
	ownerID := accessGroupsE2EFindResourceID(t, fixture.Client, fixture.URL, admin, "user_account", "email", "carddav-metadata-owner@test.local")
	book := fixture.URL + "/carddav/" + ownerID + "/addressbooks/contacts/"
	davE2EExpect(t, davE2ERequest(fixture.Client, "MKCOL", book, owner, "", "", nil), http.StatusCreated)
	type propertyStatus struct {
		Status      string  `xml:"DAV: status"`
		ETag        *string `xml:"DAV: prop>getetag"`
		DisplayName string  `xml:"DAV: prop>displayname"`
		Missing     *string `xml:"DAV: prop>missing-fixture-property"`
	}
	propfind := func(t *testing.T, body string) (string, []propertyStatus) {
		t.Helper()
		res := davE2EExpect(t, davE2ERequest(fixture.Client, "PROPFIND", book, owner, "application/xml", body,
			http.Header{"Depth": {"0"}}), http.StatusMultiStatus)
		var multistatus struct {
			Properties []propertyStatus `xml:"DAV: response>propstat"`
		}
		if err := xml.Unmarshal([]byte(res.body), &multistatus); err != nil {
			t.Fatalf("decode PROPFIND multistatus: %v: %s", err, res.body)
		}
		etag := res.header.Get("ETag")
		if etag == "" {
			t.Fatal("PROPFIND did not include the collection ETag header")
		}
		return etag, multistatus.Properties
	}
	read := func(want string) string {
		t.Helper()
		etag, properties := propfind(t, `<D:propfind xmlns:D="DAV:"><D:prop><D:displayname/><D:getetag/><D:missing-fixture-property/></D:prop></D:propfind>`)
		var foundTag, foundName, foundMissing bool
		for _, property := range properties {
			if property.ETag != nil {
				if foundTag || property.Status != "HTTP/1.1 200 OK" || *property.ETag != etag {
					t.Fatalf("DAV:getetag = %q (%s), want one successful property matching HTTP ETag %q", *property.ETag, property.Status, etag)
				}
				foundTag = true
			}
			foundName = foundName || (property.Status == "HTTP/1.1 200 OK" && property.DisplayName == want)
			foundMissing = foundMissing || (property.Status == "HTTP/1.1 404 Not Found" && property.Missing != nil)
		}
		if !foundTag || !foundName || !foundMissing {
			t.Fatalf("PROPFIND did not return the ETag, display name %q, and the missing property status: %+v", want, properties)
		}
		return etag
	}
	patch := func(name, tag string) davE2EResponse {
		body := fmt.Sprintf(`<D:propertyupdate xmlns:D="DAV:"><D:set><D:prop><D:displayname>%s</D:displayname></D:prop></D:set></D:propertyupdate>`, name)
		return davE2ERequest(fixture.Client, "PROPPATCH", book, owner, "application/xml", body, http.Header{"If-Match": {tag}})
	}

	original := read("contacts")
	for _, selection := range []struct {
		name, body, want string
	}{
		{"getetag only", `<D:propfind xmlns:D="DAV:"><D:prop><D:getetag/></D:prop></D:propfind>`, original},
		{"allprop", `<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`, original},
		{"default allprop", "", original},
		{"propname", `<D:propfind xmlns:D="DAV:"><D:propname/></D:propfind>`, ""},
	} {
		t.Run(selection.name, func(t *testing.T) {
			header, properties := propfind(t, selection.body)
			for _, property := range properties {
				if property.ETag != nil && property.Status == "HTTP/1.1 200 OK" && *property.ETag == selection.want && header == original {
					return
				}
			}
			t.Fatalf("expected DAV:getetag %q and HTTP ETag %q for %s", selection.want, original, selection.name)
		})
	}
	t.Run("unrequested getetag", func(t *testing.T) {
		_, properties := propfind(t, `<D:propfind xmlns:D="DAV:"><D:prop><D:displayname/></D:prop></D:propfind>`)
		for _, property := range properties {
			if property.ETag != nil {
				t.Fatal("PROPFIND included DAV:getetag when it was not requested")
			}
		}
	})
	res := davE2EExpect(t, patch("First edit", original), http.StatusMultiStatus)
	if !strings.Contains(res.body, "200 OK") {
		t.Fatalf("current If-Match did not update the property: %s", res.body)
	}
	current := read("First edit")
	if current == original {
		t.Fatal("editing metadata did not advance the collection ETag")
	}
	davE2EExpect(t, patch("Stale edit", original), http.StatusPreconditionFailed)
	if after := read("First edit"); after != current {
		t.Fatalf("stale edit changed the ETag: before %q, after %q", current, after)
	}

	bookID := davE2ECollectionReferenceID(t, transportE2EGetJSON(t, fixture.Client, fixture.URL+"/api/address_book", admin), "contacts")
	accessGroupsE2EAssertStatus(t, fixture.Client, http.MethodPatch, fixture.URL+"/api/address_book/"+bookID, owner,
		accessGroupsE2ERecordPayload("address_book", bookID, map[string]interface{}{"display_name": "JSON API edit"}), http.StatusOK)
	davE2EExpect(t, patch("Stale after JSON API edit", current), http.StatusPreconditionFailed)
	current = read("JSON API edit")

	type result struct {
		name string
		davE2EResponse
	}
	results := make(chan result, 2)
	for _, name := range []string{"First concurrent edit", "Second concurrent edit"} {
		go func() { results <- result{name, patch(name, current)} }()
	}
	first, second := <-results, <-results
	if first.status == http.StatusPreconditionFailed {
		first, second = second, first
	}
	davE2EExpect(t, first.davE2EResponse, http.StatusMultiStatus)
	davE2EExpect(t, second.davE2EResponse, http.StatusPreconditionFailed)
	read(first.name)
}
