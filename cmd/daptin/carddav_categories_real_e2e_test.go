package main

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func testCardDAVCategoryLists(t *testing.T, writer *http.Client, baseURL, bookURL, token string) {
	t.Helper()
	reader := &http.Client{Timeout: 20 * time.Second}
	categoryCases := []struct {
		name, lines string
		want        []string
	}{
		{"mixed", "CATEGORIES:Design\\, Research,Partners", []string{"Design\\, Research", "Partners"}},
		{"simple", "CATEGORIES:Design,Partners", []string{"Design", "Partners"}},
		{"repeated", "CATEGORIES:Design\\, Research\r\nCATEGORIES:Partners", []string{"Design\\, Research", "Partners"}},
	}
	for _, version := range []string{"3.0", "4.0"} {
		for _, method := range []string{"put", "batch"} {
			for _, tc := range categoryCases {
				t.Run(version+"/"+method+"/"+tc.name, func(t *testing.T) {
					filename := fmt.Sprintf("categories-%s-%s-%s.vcf", version, method, tc.name)
					target := bookURL + filename
					card := func(categories string) string {
						return fmt.Sprintf("BEGIN:VCARD\r\nVERSION:%s\r\nUID:%s\r\nFN:Example\r\nN:Example;;;;\r\n%s\r\nEND:VCARD\r\n",
							version, filename, categories)
					}
					davE2EExpect(t, davE2ERequest(writer, http.MethodPut, target, token, "text/vcard",
						card("CATEGORIES:Original"), http.Header{"If-None-Match": {"*"}}), http.StatusCreated)
					before := davE2EExpect(t, davE2ERequest(reader, http.MethodGet, target, token, "", "", nil), http.StatusOK)
					etag := before.header.Get("ETag")
					if etag == "" {
						t.Fatal("the original card returned no ETag")
					}
					if method == "put" {
						davE2EExpect(t, davE2ERequest(writer, http.MethodPut, target, token, "text/vcard",
							card(tc.lines), http.Header{"If-Match": {etag}}), http.StatusCreated)
					} else {
						request, err := json.Marshal(map[string][]map[string]string{"updates": {{
							"name": filename, "etag": etag, "vcard": card(tc.lines),
						}}})
						if err != nil {
							t.Fatal(err)
						}
						davE2EExpect(t, davE2ERequest(writer, http.MethodPost, bookURL+"?action=contact-batch&operation-id="+uuid.NewString(),
							token, "application/json", string(request), nil), http.StatusOK)
					}
					read := davE2EExpect(t, davE2ERequest(reader, http.MethodGet, target, token, "", "", nil), http.StatusOK)
					assertDAVCategoryLines(t, read.body, version, tc.want)
					reportRequest := fmt.Sprintf(`<C:addressbook-multiget xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav"><D:prop><D:getetag/><C:address-data/></D:prop><D:href>%s</D:href></C:addressbook-multiget>`,
						strings.TrimPrefix(target, baseURL))
					report := davE2EExpect(t, davE2ERequest(reader, "REPORT", bookURL, token, "application/xml", reportRequest, nil), http.StatusMultiStatus)
					var multistatus struct {
						Responses []struct {
							Properties []struct {
								Prop struct {
									ETag string `xml:"DAV: getetag"`
									Card string `xml:"urn:ietf:params:xml:ns:carddav address-data"`
								} `xml:"prop"`
							} `xml:"propstat"`
						} `xml:"response"`
					}
					if err := xml.Unmarshal([]byte(report.body), &multistatus); err != nil ||
						len(multistatus.Responses) != 1 || len(multistatus.Responses[0].Properties) != 1 {
						t.Fatalf("invalid multiget response: %v %s", err, report.body)
					}
					properties := multistatus.Responses[0].Properties[0].Prop
					if properties.ETag != read.header.Get("ETag") {
						t.Fatal("GET and REPORT disagree on the new ETag")
					}
					assertDAVCategoryLines(t, properties.Card, version, tc.want)
				})
			}
		}
	}
}

func assertDAVCategoryLines(t *testing.T, card, version string, want []string) {
	t.Helper()
	var got []string
	for _, line := range strings.Split(strings.ReplaceAll(card, "\r\n", "\n"), "\n") {
		if value, ok := strings.CutPrefix(line, "CATEGORIES:"); ok {
			got = append(got, value)
		}
	}
	if !strings.Contains(card, "VERSION:"+version) || !slices.Equal(got, want) {
		t.Fatalf("vCard %s categories = %q, want %q; card: %s", version, got, want, card)
	}
}
