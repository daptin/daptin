package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daptin/daptin/server/auth"
)

func TestCloudStoreReadCheckRealE2E(t *testing.T) {
	fixture := startDaptinE2E(t, transportE2EDaptinOptions{})
	admin := fixture.SignupAdmin(t)
	client, base := fixture.Client, fixture.URL
	actionURL := base + "/action/cloud_store/check_read_access"
	createStore := func(name, storeType, root, credential string) string {
		t.Helper()
		return accessGroupsE2ECreateRecord(t, client, base, admin, "cloud_store", map[string]interface{}{
			"name": name, "store_type": storeType, "store_provider": storeType,
			"root_path": root, "credential_name": credential, "store_parameters": "{}",
		})
	}
	payload := func(ref string) map[string]interface{} {
		return map[string]interface{}{"attributes": map[string]interface{}{"cloud_store_id": ref}}
	}
	check := func(t *testing.T, token, ref, want string) {
		t.Helper()
		assertCloudStoreReadCheck(t, fixture, token, ref, want)
	}
	getStore := func(ref string) interface{} {
		t.Helper()
		return accessGroupsE2ERequestJSON(t, client, http.MethodGet, base+"/api/cloud_store/"+ref, admin, nil, http.StatusOK)
	}

	t.Run("local directory and missing root", func(t *testing.T) {
		root := t.TempDir()
		store := createStore("read-check-local", "local", root, "")
		before := getStore(store)
		check(t, admin, store, "listable")
		file := filepath.Join(root, "private-file.txt")
		if err := os.WriteFile(file, []byte("private contents"), 0600); err != nil {
			t.Fatal(err)
		}
		check(t, admin, store, "listable")
		if got, err := os.ReadFile(file); err != nil || string(got) != "private contents" {
			t.Fatalf("local file changed: %q, %v", got, err)
		}
		if after := getStore(store); !reflect.DeepEqual(before, after) {
			t.Fatal("read check changed the saved store record")
		}

		missing := filepath.Join(root, "missing")
		check(t, admin, createStore("read-check-local-missing", "local", missing, ""), "root_missing")
		if _, err := os.Stat(missing); !os.IsNotExist(err) {
			t.Fatalf("read check created the missing directory: %v", err)
		}
		check(t, admin, createStore("read-check-local-file", "local", file, ""), "root_missing")
	})

	var providerCalls atomic.Int64
	createS3Store := func(t *testing.T, name, prefix string, status int, body string) string {
		t.Helper()
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			providerCalls.Add(1)
			if req.Method != http.MethodGet || req.URL.Path != "/read-check-bucket" ||
				req.URL.Query().Get("prefix") != prefix+"/" ||
				req.URL.Query().Get("continuation-token") != "" ||
				!strings.Contains(req.Header.Get("Authorization"), "Credential="+name+"/") {
				t.Errorf("unexpected S3 request: %s %s", req.Method, req.URL)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if status == 0 {
				select {
				case <-req.Context().Done():
				case <-time.After(8 * time.Second):
					t.Error("timed-out S3 request did not cancel")
				}
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(status)
			_, _ = fmt.Fprint(w, body)
		}))
		t.Cleanup(provider.Close)
		credential, err := json.Marshal(map[string]string{
			"type": "s3", "provider": "Minio", "endpoint": provider.URL, "region": "us-east-1",
			"env_auth": "false", "access_key_id": name, "secret_access_key": "fixture-secret",
		})
		if err != nil {
			t.Fatal(err)
		}
		accessGroupsE2ECreateRecord(t, client, base, admin, "credential", map[string]interface{}{"name": name, "content": string(credential)})
		return createStore(name, "s3", "shared-alias:read-check-bucket/"+prefix, name)
	}

	t.Run("S3 saved roots and provider responses", func(t *testing.T) {
		const emptyListing = "<ListBucketResult><IsTruncated>false</IsTruncated><KeyCount>0</KeyCount></ListBucketResult>"
		first := createS3Store(t, "read-check-first", "first", http.StatusOK, emptyListing)
		var page strings.Builder
		page.WriteString("<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>next</NextContinuationToken>")
		for i := 0; i < 100; i++ {
			fmt.Fprintf(&page, "<Contents><Key>populated/private-%d.txt</Key><LastModified>2026-01-01T00:00:00Z</LastModified><Size>1</Size></Contents>", i)
		}
		page.WriteString("</ListBucketResult>")
		populated := createS3Store(t, "read-check-populated", "populated", http.StatusOK, page.String())
		denied := createS3Store(t, "read-check-denied", "denied", http.StatusForbidden,
			"<Error><Code>AccessDenied</Code><Message>private-provider-message</Message></Error>")
		missing := createS3Store(t, "read-check-missing", "missing", http.StatusNotFound, "<Error><Code>NoSuchBucket</Code></Error>")
		slow := createS3Store(t, "read-check-timeout", "slow", 0, "")
		invalid := createStore("read-check-invalid", "s3", "shared-alias:read-check-bucket/invalid", "absent-credential")

		check(t, admin, first, "listable")
		before := providerCalls.Load()
		check(t, admin, populated, "listable")
		if providerCalls.Load() != before+1 {
			t.Fatal("read check continued listing after establishing access")
		}
		check(t, admin, denied, "access_denied")
		check(t, admin, first, "listable")
		check(t, admin, missing, "root_missing")
		check(t, admin, slow, "provider_unavailable")
		before = providerCalls.Load()
		check(t, admin, invalid, "configuration_invalid")
		if providerCalls.Load() != before {
			t.Fatal("invalid configuration reached a provider")
		}

		operator := accessGroupsE2ESignupSigninUser(t, client, base, admin, "cloud-check-operator")
		nonmember := accessGroupsE2ESignupSigninUser(t, client, base, admin, "cloud-check-nonmember")
		operatorRef := accessGroupsE2EFindResourceID(t, client, base, admin, "user_account", "email", "cloud-check-operator@test.local")
		world := accessGroupsE2EFindResourceID(t, client, base, admin, "world", "table_name", "cloud_store")
		action := accessGroupsE2EFindResourceID(t, client, base, admin, "action", "action_name", "check_read_access")
		group := accessGroupsE2ECreateUsergroup(t, client, base, admin, "cloud-store-operators")
		accessGroupsE2EAssertStatus(t, client, http.MethodPost, base+"/api/user_account/"+operatorRef+"/relationships/usergroup_id",
			admin, map[string]interface{}{"data": []map[string]string{{"type": "usergroup", "id": group}}}, http.StatusNoContent)

		// Leave the action row at the permissions set by the administrator claim.
		// Open the other gates for the test so the action grant is decisive.
		accessGroupsE2EAssertStatus(t, client, http.MethodPatch, base+"/api/world/"+world, admin,
			accessGroupsE2ERecordPayload("world", world, map[string]interface{}{"permission": int64(auth.GuestPeek | auth.GuestExecute)}), http.StatusOK)
		setStorePermission := func(permission auth.AuthPermission) {
			t.Helper()
			accessGroupsE2EAssertStatus(t, client, http.MethodPatch, base+"/api/cloud_store/"+first, admin,
				accessGroupsE2ERecordPayload("cloud_store", first, map[string]interface{}{"permission": int64(permission)}), http.StatusOK)
		}
		const storeRead = auth.GuestPeek | auth.GuestRead
		setStorePermission(storeRead | auth.GuestExecute)
		assertDenied := func(token string) {
			t.Helper()
			before := providerCalls.Load()
			accessGroupsE2EAssertStatus(t, client, http.MethodPost, actionURL, token, payload(first), http.StatusForbidden)
			if providerCalls.Load() != before {
				t.Fatal("denied request reached the provider")
			}
		}
		assertDenied(operator)
		accessGroupsE2ESetGrantPermission(t, client, base, admin, "action", action, group, auth.GroupExecute)
		assertDenied("")
		assertDenied(nonmember)
		check(t, operator, first, "listable")

		setStorePermission(storeRead)
		assertDenied(operator)
		setStorePermission(storeRead | auth.GuestExecute)
		accessGroupsE2ESetGrantPermission(t, client, base, admin, "action", action, group, auth.None)
		assertDenied(operator)
	})
}

func assertCloudStoreReadCheck(t *testing.T, fixture *daptinE2EFixture, token, ref, want string) {
	t.Helper()
	payload := map[string]interface{}{"attributes": map[string]interface{}{"cloud_store_id": ref}}
	got := accessGroupsE2ERequestJSON(t, fixture.Client, http.MethodPost, fixture.URL+"/action/cloud_store/check_read_access", token, payload, http.StatusOK)
	expected := []interface{}{map[string]interface{}{
		"ResponseType": "cloudstore.read.check",
		"Attributes":   map[string]interface{}{"reference_id": ref, "status": want},
	}}
	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("read check for %s = %#v, want only reference and status %q", ref, got, want)
	}
}
