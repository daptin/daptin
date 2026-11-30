package actions

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	log "github.com/sirupsen/logrus"
)

func TestOAuthProfileExchangeDoesNotLogResponse(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer private-access-token" {
			t.Error("missing provider authorization")
		}
		io.WriteString(w, `{"id":"private-subject-id","email":"private-profile@test.local","access_token":"private-response-token"}`)
	}))
	defer provider.Close()
	var output bytes.Buffer
	logger := log.StandardLogger()
	originalOutput, originalLevel := logger.Out, logger.GetLevel()
	logger.SetOutput(&output)
	logger.SetLevel(log.TraceLevel)
	t.Cleanup(func() {
		logger.SetOutput(originalOutput)
		logger.SetLevel(originalLevel)
	})
	profile, err := GetTokensScope(provider.URL, "profile", "client", "secret", "private-access-token")
	if err != nil || profile["id"] != "private-subject-id" {
		t.Fatalf("profile exchange failed: %v", err)
	}
	for _, secret := range []string{"private-subject-id", "private-profile@test.local", "private-access-token", "private-response-token"} {
		if strings.Contains(output.String(), secret) {
			t.Fatal("OAuth profile or token leaked into logs")
		}
	}
}
