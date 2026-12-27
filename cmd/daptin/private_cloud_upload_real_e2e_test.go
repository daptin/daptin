package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the published recipe, rather than a second copy of its schema.
func TestPrivateCloudUploadActionsRealE2E(t *testing.T) {
	requireRealE2E(t)
	page, err := os.ReadFile(filepath.Join("wiki", "Asset-Columns.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(page), "##### Private cloud uploads through constrained actions")
	if !ok {
		t.Fatal("private upload guide is missing")
	}
	_, section, ok = strings.Cut(section, "```yaml\n")
	if !ok {
		t.Fatal("private upload schema is missing")
	}
	schema, _, ok := strings.Cut(section, "\n```")
	if !ok {
		t.Fatal("private upload schema fence is missing")
	}
	f := startDaptinE2E(t, transportE2EDaptinOptions{schema: schema})
	admin := f.SignupAdmin(t)
	alice := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "private-alice")
	bob := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "private-bob")
	aliceID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", "private-alice@test.local")
	bobID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", "private-bob@test.local")
	storeID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "cloud_store", "name", "localstore")
	store := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/cloud_store/"+storeID, admin, nil, http.StatusOK)
	root := store.(map[string]interface{})["data"].(map[string]interface{})["attributes"].(map[string]interface{})["root_path"].(string)
	invoke := func(token, action string, attrs map[string]interface{}, status int) interface{} {
		t.Helper()
		return accessGroupsE2ERequestJSON(t, f.Client, http.MethodPost, f.URL+"/action/private_file/"+action, token,
			map[string]interface{}{"attributes": attrs}, status)
	}
	create := func(token string) string {
		t.Helper()
		response := invoke(token, "create_private_file", map[string]interface{}{
			"title": "Private attachment", "permission": 2097151, "user_account_id": bobID,
			"attachment": []map[string]interface{}{{"name": "attachment.txt", "path": "forged"}},
		}, http.StatusOK)
		id, ok := accessGroupsE2EFindString(response, "reference_id")
		if !ok || id == "" {
			t.Fatalf("create action did not return reference_id: %#v", response)
		}
		return id
	}
	a, b := create(alice), create(bob)
	for _, owner := range []struct{ ref, user string }{{a, aliceID}, {b, bobID}} {
		assertActionForeachE2EAttribute(t, f.Client, f.URL, admin, "private_file", owner.ref, "user_account_id", owner.user)
		assertActionForeachE2EAttribute(t, f.Client, f.URL, admin, "private_file", owner.ref, "permission", float64(4480))
	}
	assetURL := func(ref string) string { return f.URL + "/asset/private_file/" + ref + "/attachment" }
	objectPath := func(ref string) string { return filepath.Join(root, "private-uploads", ref, "attachment.txt") }
	assertObject := func(ref, want string) {
		t.Helper()
		waitAssetE2E(t, func() bool {
			got, err := os.ReadFile(objectPath(ref))
			return err == nil && string(got) == want
		})
	}
	upload := func(token, ref, content string) {
		t.Helper()
		invoke(token, "upload_private_file", map[string]interface{}{
			"private_file_id": ref, "contents": base64.StdEncoding.EncodeToString([]byte(content)),
			// None of these extra attributes may select the key, identity, or ACL.
			"path": b, "name": "../../escape.zip", "reference_id": b,
			"subject": map[string]interface{}{"reference_id": b}, "permission": 2097151,
			"attachment": []map[string]interface{}{{"name": "attachment.txt", "path": b}},
		}, http.StatusOK)
		assertObject(ref, content)
	}
	upload(alice, a, "alice original")
	upload(bob, b, "bob original")
	upload(alice, a, "alice replaced")
	assertObject(b, "bob original")
	for _, item := range []struct{ token, ref, content string }{{alice, a, "alice replaced"}, {bob, b, "bob original"}} {
		got := requestAssetE2E(t, f.Client, http.MethodGet, assetURL(item.ref), item.token, nil, "", http.StatusOK)
		if string(got) != item.content {
			t.Fatalf("asset content = %q, want %q", got, item.content)
		}
	}

	// The ordinary user cannot name Bob's object through their own row, nor
	// bypass the action with direct CRUD or either direct upload transport.
	metadata := map[string]interface{}{"title": "forged", "attachment": []map[string]interface{}{{"name": "attachment.txt", "path": b, "type": "text/plain"}}}
	accessGroupsE2ERequestJSON(t, f.Client, http.MethodPost, f.URL+"/api/private_file", alice,
		accessGroupsE2ERecordPayload("private_file", "", metadata), http.StatusForbidden)
	accessGroupsE2ERequestJSON(t, f.Client, http.MethodPatch, f.URL+"/api/private_file/"+a, alice,
		accessGroupsE2ERecordPayload("private_file", a, metadata), http.StatusForbidden)
	requestAssetE2E(t, f.Client, http.MethodDelete, f.URL+"/api/private_file/"+a, alice, nil, "", http.StatusForbidden)
	requestAssetE2E(t, f.Client, http.MethodPost, assetURL(a)+"/upload?operation=stream&filename="+b+"/attachment.txt", alice,
		strings.NewReader("forged"), "text/plain", http.StatusForbidden)
	requestAssetE2E(t, f.Client, http.MethodPost, assetURL(a)+"/upload?operation=init&filename=attachment.txt", alice, nil, "", http.StatusForbidden)
	requestAssetE2E(t, f.Client, http.MethodDelete, assetURL(a)+"/upload?file=attachment.txt", alice, nil, "", http.StatusForbidden)
	requestAssetE2E(t, f.Client, http.MethodGet, assetURL(b), alice, nil, "", http.StatusForbidden)
	accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/private_file/"+b, alice, nil, http.StatusForbidden)
	listed := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/private_file", alice, nil, http.StatusOK)
	visible := listed.(map[string]interface{})["data"].([]interface{})
	if len(visible) != 1 || visible[0].(map[string]interface{})["id"] != a {
		t.Fatalf("Alice's list exposed another owner's row: %#v", listed)
	}
	accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/cloud_store/"+storeID, alice, nil, http.StatusForbidden)
	for _, action := range []string{"upload_file", "delete_path"} {
		accessGroupsE2ERequestJSON(t, f.Client, http.MethodPost, f.URL+"/action/cloud_store/"+action, alice,
			map[string]interface{}{"attributes": map[string]interface{}{
				"cloud_store_id": storeID, "path": "private-uploads/" + b + "/attachment.txt",
				"file": []map[string]interface{}{{"name": "attachment.txt", "contents": "Zm9yZ2Vk"}},
			}}, http.StatusBadRequest)
	}
	for _, action := range []string{"upload_private_file", "delete_private_file"} {
		invoke(alice, action, map[string]interface{}{"private_file_id": b, "contents": "Zm9yZ2Vk"}, http.StatusBadRequest)
	}
	for _, content := range []interface{}{"", "not base64", strings.Repeat("YQ==", 21847), map[string]interface{}{"name": "forged"}} {
		invoke(alice, "upload_private_file", map[string]interface{}{"private_file_id": a, "contents": content}, http.StatusBadRequest)
	}
	invoke("", "create_private_file", map[string]interface{}{"title": "guest"}, http.StatusForbidden)
	invoke("", "upload_private_file", map[string]interface{}{"private_file_id": a, "contents": "Zm9yZ2Vk"}, http.StatusBadRequest)
	assertObject(a, "alice replaced")
	assertObject(b, "bob original")
	assertActionForeachE2EAttribute(t, f.Client, f.URL, admin, "private_file", a, "user_account_id", aliceID)
	assertActionForeachE2EAttribute(t, f.Client, f.URL, admin, "private_file", a, "permission", float64(4480))

	// Revoking subject Execute takes effect before the next upload/delete.
	accessGroupsE2ERequestJSON(t, f.Client, http.MethodPatch, f.URL+"/api/private_file/"+a, admin,
		accessGroupsE2ERecordPayload("private_file", a, map[string]interface{}{"permission": 384}), http.StatusOK)
	for _, action := range []string{"upload_private_file", "delete_private_file"} {
		invoke(alice, action, map[string]interface{}{"private_file_id": a, "contents": "Zm9yZ2Vk"}, http.StatusForbidden)
	}
	assertObject(a, "alice replaced")
	accessGroupsE2ERequestJSON(t, f.Client, http.MethodPatch, f.URL+"/api/private_file/"+a, admin,
		accessGroupsE2ERecordPayload("private_file", a, map[string]interface{}{"permission": 4480}), http.StatusOK)
	invoke(alice, "delete_private_file", map[string]interface{}{"private_file_id": a, "reference_id": b}, http.StatusOK)
	waitAssetE2E(t, func() bool { _, err := os.Stat(objectPath(a)); return os.IsNotExist(err) })
	assertObject(b, "bob original")
	if got := requestAssetE2E(t, f.Client, http.MethodGet, assetURL(b), bob, nil, "", http.StatusOK); !bytes.Equal(got, []byte("bob original")) {
		t.Fatalf("deleting Alice's record changed Bob's object: %q", got)
	}
	// Only Bob's row remains, including no successful forged direct creation.
	rows := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/private_file", admin, nil, http.StatusOK)
	data := rows.(map[string]interface{})["data"].([]interface{})
	if len(data) != 1 || data[0].(map[string]interface{})["id"] != b {
		encoded, _ := json.Marshal(rows)
		t.Fatalf("unexpected remaining rows: %s", encoded)
	}
}
