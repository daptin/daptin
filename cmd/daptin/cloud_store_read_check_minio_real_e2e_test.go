package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestCloudStoreReadCheckMinIORealE2E(t *testing.T) {
	requireRealE2E(t)
	image := os.Getenv("DAPTIN_E2E_MINIO_IMAGE")
	if image == "" {
		t.Skip("set DAPTIN_E2E_MINIO_IMAGE to a local MinIO image containing mc")
	}

	const (
		rootUser      = "daptin-root-test"
		rootPassword  = "daptin-root-fixture-password"
		listUser      = "daptin-list-test"
		listPassword  = "daptin-list-fixture-password"
		bucket        = "daptin-read-check"
		object        = "allowed/populated/private.txt"
		objectContent = "fixture object contents"
	)
	name := fmt.Sprintf("daptin-minio-read-check-%d", time.Now().UnixNano())
	docker := func(stdin string, args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, "docker", args...)
		command.Stdin = strings.NewReader(stdin)
		output, err := command.CombinedOutput()
		return strings.TrimSpace(string(output)), err
	}
	mustDocker := func(stdin string, args ...string) string {
		t.Helper()
		output, err := docker(stdin, args...)
		if err != nil {
			t.Fatalf("docker %s failed: %v\n%s", args[0], err, output)
		}
		return output
	}
	mustDocker("", "run", "--detach", "--rm", "--name", name, "--tmpfs", "/data",
		"--publish", "127.0.0.1::9000", "-e", "MINIO_ROOT_USER="+rootUser,
		"-e", "MINIO_ROOT_PASSWORD="+rootPassword, image, "server", "/data")
	t.Cleanup(func() {
		if output, err := docker("", "rm", "--force", name); err != nil {
			t.Errorf("remove disposable MinIO: %v (%s)", err, output)
		}
	})
	endpoint := "http://" + mustDocker("", "port", name, "9000/tcp")
	health := &http.Client{Timeout: time.Second}
	waitAssetE2E(t, func() bool {
		res, err := health.Get(endpoint + "/minio/health/ready")
		if err != nil {
			return false
		}
		res.Body.Close()
		return res.StatusCode == http.StatusOK
	})

	mc := func(stdin string, args ...string) string {
		t.Helper()
		return mustDocker(stdin, append([]string{"exec", "-i", name, "mc"}, args...)...)
	}
	mc("", "alias", "set", "root", "http://127.0.0.1:9000", rootUser, rootPassword)
	mc("", "mb", "root/"+bucket)
	mc(objectContent, "pipe", "root/"+bucket+"/"+object)
	mc("unrelated content", "pipe", "root/"+bucket+"/outside/private.txt")
	mc("", "admin", "user", "add", "root", listUser, listPassword)
	policy := fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{
		"Effect":"Allow","Action":"s3:ListBucket","Resource":"arn:aws:s3:::%s",
		"Condition":{"StringLike":{"s3:prefix":"allowed/*"}}
	}]}`, bucket)
	mustDocker(policy, "exec", "-i", name, "sh", "-c", "cat > /tmp/read-check-policy.json")
	mc("", "admin", "policy", "create", "root", "prefix-list", "/tmp/read-check-policy.json")
	mc("", "admin", "policy", "attach", "root", "prefix-list", "--user", listUser)
	mc("", "alias", "set", "list-user", "http://127.0.0.1:9000", listUser, listPassword)
	mc("", "ls", "list-user/"+bucket+"/allowed/populated/")
	output, err := docker("", "exec", name, "mc", "cat", "list-user/"+bucket+"/"+object)
	message := strings.ToLower(output)
	if err == nil || (!strings.Contains(message, "access denied") && !strings.Contains(message, "insufficient permissions")) {
		t.Fatalf("expected MinIO to deny object reads for the listing-only credential, got %v (%s)", err, output)
	}
	bucketsBefore := mc("", "ls", "--json", "root")
	before := mc("", "ls", "--json", "--recursive", "root/"+bucket)

	fixture := startDaptinE2E(t, transportE2EDaptinOptions{})
	admin := fixture.SignupAdmin(t)
	client, base := fixture.Client, fixture.URL
	saveCredential := func(name, key, secret string) {
		t.Helper()
		content, err := json.Marshal(map[string]string{
			"type": "s3", "provider": "Minio", "endpoint": endpoint, "region": "us-east-1",
			"env_auth": "false", "access_key_id": key, "secret_access_key": secret,
		})
		if err != nil {
			t.Fatal(err)
		}
		accessGroupsE2ECreateRecord(t, client, base, admin, "credential", map[string]interface{}{
			"name": name, "content": string(content),
		})
	}
	saveCredential("minio-root", rootUser, rootPassword)
	saveCredential("minio-list", listUser, listPassword)
	saveCredential("minio-invalid", listUser, "incorrect-fixture-password")
	for _, test := range []struct {
		name       string
		root       string
		credential string
		want       string
	}{
		{"bucket root", bucket, "minio-root", "listable"},
		{"list only populated prefix", bucket + "/allowed/populated", "minio-list", "listable"},
		{"list only empty prefix", bucket + "/allowed/empty", "minio-list", "listable"},
		{"outside allowed prefix", bucket + "/outside", "minio-list", "access_denied"},
		{"bucket root outside prefix policy", bucket, "minio-list", "access_denied"},
		{"invalid secret", bucket + "/allowed/populated", "minio-invalid", "access_denied"},
		{"missing bucket", bucket + "-missing", "minio-root", "root_missing"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ref := accessGroupsE2ECreateRecord(t, client, base, admin, "cloud_store", map[string]interface{}{
				"name": "minio " + test.name, "store_type": "s3", "store_provider": "s3",
				"root_path": "same-minio-alias:" + test.root, "credential_name": test.credential, "store_parameters": "{}",
			})
			storeURL := base + "/api/cloud_store/" + ref
			before := accessGroupsE2ERequestJSON(t, client, http.MethodGet, storeURL, admin, nil, http.StatusOK)
			assertCloudStoreReadCheck(t, fixture, admin, ref, test.want)
			if after := accessGroupsE2ERequestJSON(t, client, http.MethodGet, storeURL, admin, nil, http.StatusOK); !reflect.DeepEqual(before, after) {
				t.Fatal("read check changed the saved store record")
			}
		})
	}
	if after := mc("", "ls", "--json", "--recursive", "root/"+bucket); after != before {
		t.Fatalf("read checks changed the MinIO objects\nbefore: %s\nafter: %s", before, after)
	}
	if after := mc("", "ls", "--json", "root"); after != bucketsBefore {
		t.Fatalf("read checks changed the MinIO buckets\nbefore: %s\nafter: %s", bucketsBefore, after)
	}
	if got := mc("", "cat", "root/"+bucket+"/"+object); got != objectContent {
		t.Fatal("read checks changed the seeded object contents")
	}
}
