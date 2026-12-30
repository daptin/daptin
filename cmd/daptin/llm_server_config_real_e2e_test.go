package main

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

func TestLLMServerConfigurationRealE2E(t *testing.T) {
	requireRealE2E(t)
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			if backend == "postgres" && os.Getenv("DAPTIN_E2E_MAIL_POSTGRES_BIN") == "" {
				t.Skip("set DAPTIN_E2E_MAIL_POSTGRES_BIN for the disposable PostgreSQL fixture")
			}
			if backend == "sqlite" {
				t.Setenv("DAPTIN_E2E_MAIL_POSTGRES_BIN", "")
			}
			options := mailProtocolDatabase(t)
			options.schema = llmE2EActionsSchema
			var calls atomic.Int64
			upstream := startLLME2EUpstream(t, "server-config-key", "server-config-upstream", "ok", func() bool { calls.Add(1); return true })
			defer upstream.Close()
			f := startDaptinE2E(t, options)
			admin := f.SignupAdmin(t)
			caller := accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "config-caller")
			adminID := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "name", "E2E Admin")
			for key, want := range map[string]string{"llm.http.max_body_bytes": "16777216", "llm.health_probe_workers": "8"} {
				raw := requestAssetE2E(t, f.Client, http.MethodGet, f.URL+"/_config/backend/"+key, admin, nil, "", 200)
				if string(raw) != want {
					t.Fatalf("default %s=%q, want %s", key, raw, want)
				}
			}
			requestAssetE2E(t, f.Client, http.MethodPost, f.URL+"/_config/backend/llm.http.max_body_bytes", caller, strings.NewReader("1"), "text/plain", 403)
			requestAssetE2E(t, f.Client, http.MethodGet, f.URL+"/_config/backend/llm.health_probe_workers", caller, nil, "", 403)
			for _, key := range []string{"llm.gateway", "llm.http.total_request_timeout_ms", "llm.http.stream_keepalive_ms", "llm.finalization_timeout_ms"} {
				requestAssetE2E(t, f.Client, http.MethodGet, f.URL+"/_config/backend/"+key, admin, nil, "", 404)
			}
			createLLME2ECatalog(t, f.Client, f.URL, admin, llmE2ECatalog{name: "server-config-model", upstreamURL: upstream.URL, apiKey: "server-config-key", upstreamModel: "server-config-upstream", operations: []string{"chat", "embeddings"}, maxConcurrency: 2})
			waitForLLME2EModel(t, f.Client, f.URL, admin, "server-config-model")
			ftpE2ESetConfig(t, f.Client, f.URL, admin, "llm.http.max_body_bytes", "1024")
			ftpE2ESetConfig(t, f.Client, f.URL, admin, "llm.health_probe_workers", "2")
			large := map[string]interface{}{"model": "server-config-model", "messages": []interface{}{map[string]interface{}{"role": "user", "content": strings.Repeat("x", 2048)}}, "max_tokens": 8}
			// Config writes leave the active runtime unchanged until its normal restart.
			status, body := postLLMActionForStatus(t, f.Client, f.URL+"/v1/chat/completions", admin, large)
			if status != 200 || calls.Load() != 1 {
				t.Fatalf("startup-scoped setting applied early: %d %s calls=%d", status, body, calls.Load())
			}
			f.Process.stopProcess()
			f = startDaptinE2E(t, options)
			for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/embeddings"} {
				status, body := postLLMActionForStatus(t, f.Client, f.URL+path, admin, large)
				if status != http.StatusRequestEntityTooLarge {
					t.Fatalf("%s oversized body: %d %s", path, status, body)
				}
			}
			var upload bytes.Buffer
			form := multipart.NewWriter(&upload)
			if err := form.WriteField("purpose", "assistants"); err != nil {
				t.Fatal(err)
			}
			part, err := form.CreateFormFile("file", "oversized.txt")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := part.Write([]byte(strings.Repeat("x", 2048))); err != nil {
				t.Fatal(err)
			}
			if err := form.Close(); err != nil {
				t.Fatal(err)
			}
			requestAssetE2E(t, f.Client, http.MethodPost, f.URL+"/v1/files", admin, &upload, form.FormDataContentType(), http.StatusRequestEntityTooLarge)
			if calls.Load() != 1 {
				t.Fatalf("rejected body reached provider: calls=%d", calls.Load())
			}
			small := map[string]interface{}{"model": "server-config-model", "messages": []interface{}{map[string]interface{}{"role": "user", "content": "hello"}}, "max_tokens": 8}
			status, body = postLLMActionForStatus(t, f.Client, f.URL+"/v1/chat/completions", admin, small)
			if status != 200 || calls.Load() != 2 {
				t.Fatalf("small request after rejection: %d %s calls=%d", status, body, calls.Load())
			}
			// Rejections make no reservations and retain no database transaction.
			assertLLMUsageOwnedBy(t, f.Client, f.URL, admin, adminID, 2)
		})
	}
}
