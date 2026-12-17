package resource

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"

	"github.com/daptin/go-webdav/carddav"
)

func (b *DaptinDAVBackend) ServeCardDAV(w http.ResponseWriter, r *http.Request) {
	handler := carddav.Handler{Backend: b, Prefix: b.prefix}
	if r.Method == "PROPPATCH" {
		metadata := &cardDAVMetadataHTTP{DaptinDAVBackend: b, ResponseWriter: w}
		handler.Backend = metadata
		w = metadata
	} else if r.Method == "PROPFIND" && r.Header.Get("Depth") == "0" {
		if _, _, err := b.addressBookPath(r.URL.Path, false); err == nil {
			b.serveAddressBookPropfind(w, r, handler)
			return
		}
	}
	handler.ServeHTTP(w, r)
}

// The library owns the DAV property response. This adapter adds the collection
// validator and returns failed HTTP preconditions at the request level.
type cardDAVMetadataHTTP struct {
	*DaptinDAVBackend
	http.ResponseWriter
	etag               string
	preconditionFailed bool
	propfindBody       *bytes.Buffer
	propfindStatus     int
}

func (a *cardDAVMetadataHTTP) GetAddressBook(ctx context.Context, path string) (*carddav.AddressBook, error) {
	book, etag, err := a.getAddressBook(ctx, path)
	a.etag = etag
	return book, err
}

func (a *cardDAVMetadataHTTP) PatchAddressBookProperties(ctx context.Context, path string, changes []carddav.AddressBookPropertyUpdate) error {
	err := a.DaptinDAVBackend.PatchAddressBookProperties(ctx, path, changes)
	a.preconditionFailed = errors.Is(err, errAddressBookPrecondition)
	return err
}

func (a *cardDAVMetadataHTTP) WriteHeader(status int) {
	if a.preconditionFailed {
		http.Error(a.ResponseWriter, errAddressBookPrecondition.Error(), http.StatusPreconditionFailed)
		return
	}
	if a.propfindBody != nil {
		a.propfindStatus = status
		return
	}
	a.ResponseWriter.WriteHeader(status)
}

func (a *cardDAVMetadataHTTP) Write(p []byte) (int, error) {
	if a.preconditionFailed {
		return len(p), nil
	}
	if a.propfindBody != nil {
		return a.propfindBody.Write(p)
	}
	return a.ResponseWriter.Write(p)
}

func (b *DaptinDAVBackend) serveAddressBookPropfind(w http.ResponseWriter, r *http.Request, handler carddav.Handler) {
	var requestBody, responseBody bytes.Buffer
	r = r.Clone(r.Context())
	if r.Body != nil {
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(r.Body, &requestBody), r.Body}
	}
	metadata := &cardDAVMetadataHTTP{DaptinDAVBackend: b, ResponseWriter: w, propfindBody: &responseBody}
	handler.Backend = metadata
	handler.ServeHTTP(metadata, r)

	body := responseBody.Bytes()
	if metadata.propfindStatus == http.StatusMultiStatus && metadata.etag != "" {
		w.Header().Set("ETag", metadata.etag)
		body = addAddressBookGetETag(body, requestBody.Bytes(), metadata.etag)
	}
	w.WriteHeader(metadata.propfindStatus)
	_, _ = w.Write(body)
}

// The CardDAV library has no extension point for collection properties. Edit
// its single-resource multistatus in place so sibling properties, statuses,
// and XML namespaces retain the library's encoding.
func addAddressBookGetETag(body, request []byte, etag string) []byte {
	var selection struct {
		Prop     *struct{} `xml:"DAV: prop"`
		PropName *struct{} `xml:"DAV: propname"`
		AllProp  *struct{} `xml:"DAV: allprop"`
	}
	if len(request) > 0 && xml.Unmarshal(request, &selection) != nil {
		return body
	}
	explicit := selection.Prop != nil && selection.PropName == nil && selection.AllProp == nil
	if selection.PropName != nil {
		etag = ""
	}
	tag, err := xml.Marshal(struct {
		XMLName xml.Name `xml:"DAV: getetag"`
		Value   string   `xml:",chardata"`
	}{Value: etag})
	if err != nil {
		return body
	}

	decoder := xml.NewDecoder(bytes.NewReader(body))
	var depth, propertyCount int
	var statStart, tagStart, tagEnd, removeStart, removeEnd int64
	for {
		start := decoder.InputOffset()
		token, err := decoder.Token()
		if err != nil {
			return body
		}
		switch element := token.(type) {
		case xml.StartElement:
			depth++
			if depth == 3 && element.Name == (xml.Name{Space: "DAV:", Local: "propstat"}) {
				statStart, tagStart, tagEnd, propertyCount = start, 0, 0, 0
			}
			if depth == 5 {
				propertyCount++
				if element.Name == (xml.Name{Space: "DAV:", Local: "getetag"}) {
					var value string
					if err := decoder.DecodeElement(&value, &element); err != nil || value != "" {
						return body
					}
					tagStart, tagEnd = start, decoder.InputOffset()
					depth--
				}
			}
		case xml.EndElement:
			if depth == 3 && element.Name == (xml.Name{Space: "DAV:", Local: "propstat"}) && tagEnd != 0 {
				removeStart, removeEnd = tagStart, tagEnd
				if propertyCount == 1 {
					removeStart, removeEnd = statStart, decoder.InputOffset()
				}
			}
			if depth == 2 && element.Name == (xml.Name{Space: "DAV:", Local: "response"}) {
				if removeEnd == 0 && explicit {
					return body
				}
				var updated bytes.Buffer
				updated.Write(body[:removeStart])
				updated.Write(body[removeEnd:start])
				updated.WriteString(`<propstat xmlns="DAV:"><prop>`)
				updated.Write(tag)
				updated.WriteString(`</prop><status>HTTP/1.1 200 OK</status></propstat>`)
				updated.Write(body[start:])
				return updated.Bytes()
			}
			depth--
		}
	}
}
