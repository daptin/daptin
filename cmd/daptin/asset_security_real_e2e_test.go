package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAssetPassiveDeliveryRealE2E(t *testing.T) {
	requireRealE2E(t)
	ports := map[int]bool{}
	port, httpsPort, olricPort := freeTransportE2EPort(t, ports), freeTransportE2EPort(t, ports), freeTransportE2EPortPair(t, ports)
	baseURL := "http://127.0.0.1:" + strconv.Itoa(port)
	schema := strings.ReplaceAll(assetUploadLocalE2ESchema, "DefaultPermission: 0", "DefaultPermission: 16256")
	// Exercise the shared upload validator on cloud-backed image columns too.
	schema = strings.Replace(schema, "      - Name: video", `        IsForeignKey: true
        ForeignKeyData:
          DataSource: cloud_store
          Namespace: asset-upload-local-e2e-store
          KeyName: photos
      - Name: video`, 1)
	options := transportE2EDaptinOptions{databaseType: "sqlite3", connectionString: filepath.Join(t.TempDir(), "asset-security.db"), olricPort: olricPort, schema: schema}
	process := startTransportE2EDaptin(t, port, httpsPort, baseURL, options)
	client := &http.Client{Timeout: 30 * time.Second}
	admin := accessGroupsE2ESignupSigninAdmin(t, client, baseURL)
	root := t.TempDir()
	accessGroupsE2ECreateRecord(t, client, baseURL, admin, "cloud_store", map[string]interface{}{"name": "asset-upload-local-e2e-store", "store_type": "local", "store_provider": "local", "root_path": root, "store_parameters": "{}"})
	process.stopProcess()
	process = startTransportE2EDaptin(t, port, httpsPort, baseURL, options)
	defer process.stopProcess()
	author := accessGroupsE2ESignupSigninUser(t, client, baseURL, admin, "asset-author")
	reader := accessGroupsE2ESignupSigninUser(t, client, baseURL, admin, "asset-reader")
	svg := `<svg xmlns="http://www.w3.org/2000/svg" onload="fetch('/_config'); document.body.dataset.executed='yes'"/>` + strings.Repeat("<!-- asset compression fixture -->", 300)
	fileValue := func(name, typ, content string) []map[string]interface{} {
		return []map[string]interface{}{{"name": name, "type": typ, "file": "data:" + typ + ";base64," + base64.StdEncoding.EncodeToString([]byte(content))}}
	}
	id := accessGroupsE2ECreateRecord(t, client, baseURL, author, "asset_upload_probe", map[string]interface{}{"title": "private SVG", "attachment": fileValue("attack.svg", "image/svg+xml", svg)})
	assetURL := baseURL + "/asset/asset_upload_probe/" + id + "/attachment"
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	pngID := accessGroupsE2ECreateRecord(t, client, baseURL, author, "asset_upload_probe", map[string]interface{}{"title": "passive PNG", "attachment": fileValue("photo.png", "image/png", pngData.String())})
	pngURL := baseURL + "/asset/asset_upload_probe/" + pngID + "/attachment"
	wav := make([]byte, 844)
	copy(wav, "RIFF")
	binary.LittleEndian.PutUint32(wav[4:], uint32(len(wav)-8))
	copy(wav[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(wav[16:], 16)
	binary.LittleEndian.PutUint16(wav[20:], 1)
	binary.LittleEndian.PutUint16(wav[22:], 1)
	binary.LittleEndian.PutUint32(wav[24:], 8000)
	binary.LittleEndian.PutUint32(wav[28:], 8000)
	binary.LittleEndian.PutUint16(wav[32:], 1)
	binary.LittleEndian.PutUint16(wav[34:], 8)
	copy(wav[36:], "data")
	binary.LittleEndian.PutUint32(wav[40:], 800)
	wavID := accessGroupsE2ECreateRecord(t, client, baseURL, author, "asset_upload_probe", map[string]interface{}{"title": "passive audio", "attachment": fileValue("audio.wav", "audio/wav", string(wav))})
	wavURL := baseURL + "/asset/asset_upload_probe/" + wavID + "/attachment"

	for _, method := range []string{http.MethodPost, http.MethodPatch} {
		path := baseURL + "/api/asset_upload_probe"
		rowID := ""
		if method == http.MethodPatch {
			path += "/" + id
			rowID = id
		}
		accessGroupsE2ERequestJSON(t, client, method, path, author, accessGroupsE2ERecordPayload("asset_upload_probe", rowID, map[string]interface{}{"title": "rejected SVG", "photo": fileValue("image.svg", "image/svg+xml", svg)}), http.StatusBadRequest)
	}
	for _, operation := range []string{"init", "stream"} {
		requestAssetE2E(t, client, "POST", baseURL+"/asset/asset_upload_probe/"+id+"/photo/upload?operation="+operation+"&filename=image.svg", author, strings.NewReader(svg), "image/svg+xml", http.StatusBadRequest)
	}
	if _, err := os.Stat(filepath.Join(root, "photos", "image.svg")); !os.IsNotExist(err) {
		t.Fatalf("rejected upload wrote SVG: %v", err)
	}
	get := func(url, token, cookie, encoding, etag string, want int) http.Header {
		t.Helper()
		req, err := http.NewRequest("GET", url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: "token", Value: cookie})
		}
		req.Header.Set("Accept-Encoding", encoding)
		req.Header.Set("If-None-Match", etag)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != want {
			t.Fatalf("asset status=%d want=%d body=%s", resp.StatusCode, want, body)
		}
		policy := "sandbox; default-src 'none'"
		contentType := resp.Header.Get("Content-Type")
		if strings.HasPrefix(contentType, "audio/") || strings.HasPrefix(contentType, "video/") || contentType == "application/ogg" {
			policy = "sandbox allow-same-origin; default-src 'none'; media-src 'self'"
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("Content-Security-Policy") != policy {
			t.Fatalf("missing asset protections: %v", resp.Header)
		}
		if want == http.StatusOK && url == assetURL {
			if resp.Header.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment;") {
				t.Fatal(resp.Header)
			}
			if encoding == "gzip" {
				if resp.Header.Get("Content-Encoding") != "gzip" {
					t.Fatal("asset compression lost")
				}
				decoded, err := gzip.NewReader(bytes.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				body, err = io.ReadAll(decoded)
				decoded.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			if string(body) != svg {
				t.Fatalf("asset changed: %q", body)
			}
		}
		return resp.Header
	}
	for _, url := range []string{pngURL, pngURL + "?processImage=true", wavURL} {
		h := get(url, author, "", "identity", "", http.StatusOK)
		if !strings.HasPrefix(h.Get("Content-Type"), "image/") && h.Get("Content-Type") != "audio/wav" {
			t.Fatal(h)
		}
	}
	// Matching image metadata must not make SVG bytes render as an image document.
	spoofID := accessGroupsE2ECreateRecord(t, client, baseURL, author, "asset_upload_probe", map[string]interface{}{"title": "spoofed PNG", "photo": fileValue("fake.png", "image/png", svg)})
	spoofURL := baseURL + "/asset/asset_upload_probe/" + spoofID + "/photo"
	for i := 0; i < 2; i++ {
		h := get(spoofURL, author, "", "identity", "", http.StatusOK)
		if h.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(h.Get("Content-Disposition"), "attachment;") {
			t.Fatal(h)
		}
	}
	first := get(assetURL, author, "", "identity", "", http.StatusOK)
	get(assetURL, author, "", "identity", "", http.StatusOK) // warm cache
	compressed := get(assetURL, author, "", "gzip", "", http.StatusOK)
	get(assetURL, author, "", "gzip", compressed.Get("ETag"), http.StatusNotModified)
	get(assetURL, author, "", "identity", first.Get("ETag"), http.StatusNotModified)
	get(assetURL, "", "", "identity", "", http.StatusForbidden)
	get(assetURL+"?token="+author, "", "", "identity", "", http.StatusOK)
	get(assetURL+"?token="+author, "", reader, "identity", "", http.StatusOK)
	get(assetURL+"?token="+reader, "", author, "identity", "", http.StatusForbidden)
	get(assetURL+"?token="+reader, author, reader, "identity", "", http.StatusOK)
	get(assetURL, reader, "", "identity", "", http.StatusForbidden)
	// An administrator following the author's token link must receive a download, never an SVG document.
	t.Run("Chromium", func(t *testing.T) {
		module := os.Getenv("DAPTIN_E2E_PLAYWRIGHT_MODULE")
		if module == "" {
			t.Skip("set DAPTIN_E2E_PLAYWRIGHT_MODULE to a Playwright module for browser acceptance")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "node", "scripts/testing/asset-browser-check.cjs")
		input, _ := json.Marshal(map[string]string{"baseURL": baseURL, "assetURL": assetURL + "?token=" + author, "token": admin, "playwrightModule": module, "pngURL": pngURL, "wavURL": wavURL})
		cmd.Stdin = bytes.NewReader(input)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("browser acceptance: %v\n%s", err, output)
		}
		t.Log(string(output))
	})
	// Revocation must still apply after the file has been cached.
	accessGroupsE2EAssertStatus(t, client, http.MethodPatch, baseURL+"/api/asset_upload_probe/"+id, admin, accessGroupsE2ERecordPayload("asset_upload_probe", id, map[string]interface{}{"permission": 0}), http.StatusOK)
	get(assetURL, author, "", "identity", "", http.StatusForbidden)
}
