package actions

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOAuthLoginProfileVerification(t *testing.T) {
	tests := []struct {
		name    string
		profile map[string]interface{}
		valid   bool
	}{
		{"oidc", map[string]interface{}{"email": "user@example.com", "email_verified": true}, true},
		{"google", map[string]interface{}{"email": "user@example.com", "verified_email": true}, true},
		{"emailAddress", map[string]interface{}{"emailAddress": "user@example.com", "email_verified": true}, true},
		{"both", map[string]interface{}{"email": "user@example.com", "email_verified": true, "verified_email": true}, true},
		{"missing", map[string]interface{}{"email": "user@example.com"}, false},
		{"false", map[string]interface{}{"email": "user@example.com", "email_verified": false}, false},
		{"string", map[string]interface{}{"email": "user@example.com", "email_verified": "true"}, false},
		{"number", map[string]interface{}{"email": "user@example.com", "email_verified": 1}, false},
		{"null", map[string]interface{}{"email": "user@example.com", "email_verified": nil}, false},
		{"object", map[string]interface{}{"email": "user@example.com", "email_verified": map[string]interface{}{}}, false},
		{"conflict", map[string]interface{}{"email": "user@example.com", "email_verified": false, "verified_email": true}, false},
		{"reverse conflict", map[string]interface{}{"email": "user@example.com", "email_verified": true, "verified_email": false}, false},
		{"no email", map[string]interface{}{"email_verified": true}, false},
		{"empty email", map[string]interface{}{"email": "", "email_verified": true}, false},
		{"invalid email", map[string]interface{}{"email": "invalid", "email_verified": true}, false},
		{"display name", map[string]interface{}{"email": "User <user@example.com>", "email_verified": true}, false},
		{"array email", map[string]interface{}{"email": []interface{}{"user@example.com"}, "email_verified": true}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateOAuthLoginProfile(tt.profile); (err == nil) != tt.valid {
				t.Fatalf("valid=%v, error=%v", tt.valid, err)
			}
		})
	}
}

func TestOAuthProfileExchangeRejectsFailedResponses(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError} {
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			io.WriteString(w, `{"email":"admin@example.com","email_verified":true}`)
		}))
		_, err := GetTokensScope(provider.URL, "email", "client", "secret", "token")
		provider.Close()
		if err == nil {
			t.Fatalf("accepted HTTP %d profile", status)
		}
	}
	for _, body := range []string{`null`, `[]`, `{"email":`, ``} {
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
		profile, err := GetTokensScope(provider.URL, "email", "client", "secret", "token")
		provider.Close()
		if err == nil && validateOAuthLoginProfile(profile) == nil {
			t.Fatalf("accepted malformed profile %q", body)
		}
	}
	if _, err := GetTokensScope("://invalid", "email", "client", "secret", "token"); err == nil {
		t.Fatal("accepted invalid profile URL")
	}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		io.WriteString(w, `{"email":"admin@example.com","email_verified":true}`)
	}))
	defer provider.Close()
	if _, err := GetTokensScope(provider.URL, "email", "client", "secret", "token"); err == nil {
		t.Fatal("accepted incomplete provider response")
	}
}
