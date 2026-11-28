package server

import (
	"bytes"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/daptin/daptin/server/cache"
	"github.com/gin-gonic/gin"
)

func assertAssetSecurityHeaders(t *testing.T, h http.Header) {
	t.Helper()
	if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Security-Policy") != "sandbox; default-src 'none'" {
		t.Fatalf("missing asset protections: %v", h)
	}
}

func TestAssetDeliveryIgnoresUploadedMetadata(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, payload := range []string{
		`<svg xmlns="http://www.w3.org/2000/svg" onload="fetch('/_config')"/>`,
		`<html><script>fetch('/_config')</script></html>`,
		`<?xml version="1.0"?><x/>`, `alert(document.cookie)`, `%PDF-1.7`,
	} {
		for _, representation := range []string{"identity", "gzip", "range", "conditional"} {
			t.Run(payload[:5]+"/"+representation, func(t *testing.T) {
				data := []byte(payload)
				compressed, err := cache.CompressData(data)
				if err != nil {
					t.Fatal(err)
				}
				entry := &cache.CachedFile{Data: data, GzipData: compressed, MimeType: "image/png", IsDownload: false, Path: "evil\"; x=y.png", ETag: `"unsafe"`, Modtime: time.Unix(1700000000, 0), ExpiresAt: time.Now().Add(time.Hour)}
				req := httptest.NewRequest("GET", "/asset/t/id/file", nil)
				want := http.StatusOK
				switch representation {
				case "gzip":
					req.Header.Set("Accept-Encoding", "gzip")
				case "range":
					req.Header.Set("Range", "bytes=0-3")
					want = http.StatusPartialContent
				case "conditional":
					req.Header.Set("If-None-Match", entry.ETag)
					want = http.StatusNotModified
				}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = req
				serveCachedAsset(c, entry)
				if rec.Code != want {
					t.Fatalf("status %d, want %d", rec.Code, want)
				}
				assertAssetSecurityHeaders(t, rec.Header())
				if want != http.StatusNotModified && rec.Header().Get("Content-Type") != "application/octet-stream" {
					t.Fatal(rec.Header())
				}
				disposition, params, err := mime.ParseMediaType(rec.Header().Get("Content-Disposition"))
				if err != nil || disposition != "attachment" || params["filename"] != entry.Path {
					t.Fatalf("unsafe disposition: %v %v", rec.Header(), err)
				}
			})
		}
	}
}

func TestAssetDeliveryPassiveSignatures(t *testing.T) {
	for _, tc := range []struct{ data, mediaType string }{
		{"\x89PNG\r\n\x1a\n", "image/png"}, {"\xff\xd8\xff", "image/jpeg"}, {"GIF89a", "image/gif"},
		{"RIFF1234WEBPVP8 ", "image/webp"}, {"RIFF1234WAVE", "audio/wav"}, {"ID3", "audio/mpeg"},
		{"OggS\x00", "application/ogg"}, {"\x1a\x45\xdf\xa3", "video/webm"},
	} {
		t.Run(tc.mediaType, func(t *testing.T) {
			typ, download := assetDeliveryType([]byte(tc.data))
			if typ != tc.mediaType || download {
				t.Fatalf("got %s download=%v", typ, download)
			}
		})
	}
}

func TestAssetFileInspectionPreservesOffsetAndLargeFilePolicy(t *testing.T) {
	root := t.TempDir()
	name := filepath.Join(root, "fake.png")
	data := []byte("<html><script>alert(1)</script>" + strings.Repeat("x", cache.MaxFileCacheSize))
	if err := os.WriteFile(name, data, 0600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	typ, download, compressible := assetFileDeliveryType(file)
	if typ != "application/octet-stream" || !download || !compressible {
		t.Fatal(typ, download, compressible)
	}
	pos, err := file.Seek(0, io.SeekCurrent)
	if err != nil || pos != 0 {
		t.Fatalf("offset %d: %v", pos, err)
	}
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	for _, conditional := range []bool{false, true} {
		req := httptest.NewRequest("GET", "/asset/t/id/file", nil)
		req.Header.Set("Range", "bytes=0-3")
		want := http.StatusPartialContent
		if conditional {
			req.Header.Set("If-None-Match", generateETagFromStat(info))
			want = http.StatusNotModified
		}
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = req
		setAssetDeliveryHeaders(c, typ, name, download)
		serveResolvedAssetWithCompression(c, name, file, info, root, false)
		assertAssetSecurityHeaders(t, rec.Header())
		if rec.Code != want {
			t.Fatalf("status %d", rec.Code)
		}
		if !conditional && !bytes.Equal(rec.Body.Bytes(), data[:4]) {
			t.Fatal("range changed")
		}
	}
}

func TestAssetNotFoundHasSecurityHeaders(t *testing.T) {
	router := gin.New()
	router.GET("/asset/:typename/:resource_id/:columnname", AssetRouteHandler(nil))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("GET", "/asset/missing/id/file", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatal(rec.Code)
	}
	assertAssetSecurityHeaders(t, rec.Header())
}
