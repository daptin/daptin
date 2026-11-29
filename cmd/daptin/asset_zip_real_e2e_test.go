package main

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func assetZipE2EArchive(t *testing.T, entries int, prefix string) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for i := 0; i < entries; i++ {
		part, err := writer.Create(fmt.Sprintf("%s/member-%d.txt", prefix, i))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte("zip content")); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestAssetZipExtractionRealE2E(t *testing.T) {
	requireRealE2E(t)
	usedPorts := map[int]bool{}
	port, httpsPort, olricPort := freeTransportE2EPort(t, usedPorts), freeTransportE2EPort(t, usedPorts), freeTransportE2EPortPair(t, usedPorts)
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	options := transportE2EDaptinOptions{databaseType: "sqlite3", connectionString: filepath.Join(t.TempDir(), "zip.db"), olricPort: olricPort, schema: assetUploadLocalE2ESchema}
	process := startTransportE2EDaptin(t, port, httpsPort, baseURL, options)
	client := &http.Client{Timeout: 30 * time.Second}
	token := accessGroupsE2ESignupSigninAdmin(t, client, baseURL)
	root := t.TempDir()
	storeID := accessGroupsE2ECreateRecord(t, client, baseURL, token, "cloud_store", map[string]interface{}{
		"name": "asset-upload-local-e2e-store", "store_type": "local", "store_provider": "local",
		"root_path": root, "store_parameters": "{}",
	})
	process.stopProcess()
	process = startTransportE2EDaptin(t, port, httpsPort, baseURL, options)
	defer process.stopProcess()
	fileValue := func(name string, raw []byte) []map[string]interface{} {
		return []map[string]interface{}{{"name": name, "type": "application/zip", "file": "data:application/zip;base64," + base64.StdEncoding.EncodeToString(raw)}}
	}
	assertFile := func(name string, want []byte) {
		t.Helper()
		waitAssetE2E(t, func() bool {
			got, err := os.ReadFile(filepath.Join(root, name))
			return err == nil && bytes.Equal(got, want)
		})
	}
	raw := assetZipE2EArchive(t, 2, "created")
	id := accessGroupsE2ECreateRecord(t, client, baseURL, token, "asset_upload_probe", map[string]interface{}{
		"title": "ZIP upload", "attachment": fileValue("created.zip", raw),
	})
	assertFile("uploaded/created/member-0.txt", []byte("zip content"))
	assertFile("uploaded/created.zip", raw)
	updated := assetZipE2EArchive(t, 2, "updated")
	accessGroupsE2ERequestJSON(t, client, http.MethodPatch, baseURL+"/api/asset_upload_probe/"+id, token,
		accessGroupsE2ERecordPayload("asset_upload_probe", id, map[string]interface{}{"attachment": fileValue("updated.zip", updated)}), http.StatusOK)
	assertFile("uploaded/updated/member-1.txt", []byte("zip content"))
	actionZip := assetZipE2EArchive(t, 2, "action")
	accessGroupsE2ERequestJSON(t, client, http.MethodPost, baseURL+"/action/cloud_store/upload_file", token,
		map[string]interface{}{"attributes": map[string]interface{}{"cloud_store_id": storeID, "path": "action-files", "file": fileValue("action.zip", actionZip)}}, http.StatusOK)
	assertFile("action-files/action/member-0.txt", []byte("zip content"))

	// Streaming remains a byte upload, with no automatic extraction.
	streamZip := assetZipE2EArchive(t, 1, "stream-only")
	requestAssetE2E(t, client, http.MethodPost, baseURL+"/asset/asset_upload_probe/"+id+"/attachment/upload?operation=stream&filename=stream.zip", token,
		bytes.NewReader(streamZip), "application/zip", http.StatusOK)
	assertFile("uploaded/stream.zip", streamZip)
	if _, err := os.Stat(filepath.Join(root, "uploaded", "stream-only")); !os.IsNotExist(err) {
		t.Fatalf("stream extracted: %v", err)
	}

	reader := accessGroupsE2ESignupSigninUser(t, client, baseURL, token, "zip-reader")
	deniedZip := assetZipE2EArchive(t, 1, "denied")
	accessGroupsE2ERequestJSON(t, client, http.MethodPatch, baseURL+"/api/asset_upload_probe/"+id, reader,
		accessGroupsE2ERecordPayload("asset_upload_probe", id, map[string]interface{}{"attachment": fileValue("denied.zip", deniedZip)}), http.StatusForbidden)
	requestAssetE2E(t, client, http.MethodPost, baseURL+"/asset/asset_upload_probe/"+id+"/attachment/upload?operation=stream&filename=denied.zip", reader,
		bytes.NewReader(deniedZip), "application/zip", http.StatusForbidden)
	if _, err := os.Stat(filepath.Join(root, "uploaded", "denied.zip")); !os.IsNotExist(err) {
		t.Fatalf("denied upload reached storage: %v", err)
	}

	// A compact empty-entry archive exercises the real limit without large disk use.
	overLimit := assetZipE2EArchive(t, 10001, "rejected")
	for _, method := range []string{http.MethodPost, http.MethodPatch} {
		url, rowID := baseURL+"/api/asset_upload_probe", ""
		if method == http.MethodPatch {
			url += "/" + id
			rowID = id
		}
		accessGroupsE2ERequestJSON(t, client, method, url, token,
			accessGroupsE2ERecordPayload("asset_upload_probe", rowID, map[string]interface{}{"title": "rejected ZIP", "attachment": fileValue("rejected.zip", overLimit)}), http.StatusRequestEntityTooLarge)
	}
	accessGroupsE2ERequestJSON(t, client, http.MethodPost, baseURL+"/action/cloud_store/upload_file", token,
		map[string]interface{}{"attributes": map[string]interface{}{"cloud_store_id": storeID, "path": "rejected-action", "file": fileValue("rejected.zip", overLimit)}}, http.StatusRequestEntityTooLarge)
	for _, name := range []string{"uploaded/rejected.zip", "uploaded/rejected", "rejected-action"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("rejected upload reached storage: %s %v", name, err)
		}
	}
	row := accessGroupsE2ERequestJSON(t, client, http.MethodGet, baseURL+"/api/asset_upload_probe/"+id, token, nil, http.StatusOK)
	if strings.Contains(fmt.Sprint(row), "rejected.zip") || strings.Contains(fmt.Sprint(row), "rejected ZIP") {
		t.Fatalf("rejected PATCH changed row: %v", row)
	}
}
