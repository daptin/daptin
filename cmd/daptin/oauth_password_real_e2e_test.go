package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

func TestOAuthRandomPasswordRealE2E(t *testing.T) {
	f := startDaptinE2E(t, transportE2EDaptinOptions{})
	admin := accessGroupsE2ESignupSigninAdmin(t, f.Client, f.URL)
	accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "oauth-existing")
	for i, profile := range []map[string]interface{}{
		{"id": "109876543210987654321", "email": "oauth-id@test.local"},
		{"sub": "public-oidc-subject", "email": "oauth-sub@test.local"},
		{"id": 12345, "email": "oauth-numeric@test.local"},
		{"emailAddress": "oauth-email@test.local"},
		{"id": "existing-subject", "email": "oauth-existing@test.local"},
	} {
		profile["email_verified"] = true
		t.Run(fmt.Sprintf("profile-%d", i), func(t *testing.T) {
			email, _ := profile["email"].(string)
			if email == "" {
				email = profile["emailAddress"].(string)
			}
			var calls atomic.Int64
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				switch r.URL.Path {
				case "/authorize":
					redirect, err := url.Parse(r.URL.Query().Get("redirect_uri"))
					if err != nil {
						http.Error(w, "invalid redirect", http.StatusBadRequest)
						return
					}
					query := redirect.Query()
					query.Set("code", "test-authorization-code")
					query.Set("state", r.URL.Query().Get("state"))
					redirect.RawQuery = query.Encode()
					http.Redirect(w, r, redirect.String(), http.StatusFound)
				case "/token":
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, `{"access_token":"mock-access-token","token_type":"Bearer","expires_in":3600}`)
				case "/userinfo":
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(profile)
				default:
					http.NotFound(w, r)
				}
			}))
			defer provider.Close()
			name := fmt.Sprintf("random-password-%d", i)
			accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "oauth_connect", map[string]interface{}{
				"name": name, "client_id": "mock-client", "client_secret": "mock-secret",
				"scope": "email,profile", "response_type": "code", "allow_login": true,
				"redirect_uri": f.URL + "/oauth/response",
				"auth_url":     provider.URL + "/authorize", "token_url": provider.URL + "/token",
				"profile_url": provider.URL + "/userinfo",
			})
			var firstID string
			for login := 0; login < 2; login++ {
				jar, err := cookiejar.New(nil)
				if err != nil {
					t.Fatal(err)
				}
				browser := &http.Client{Jar: jar, Timeout: 20 * time.Second}
				response, err := browser.Get(f.URL + "/oauth/login/" + name)
				if err != nil {
					t.Fatal(err)
				}
				body, _ := io.ReadAll(response.Body)
				response.Body.Close()
				base, _ := url.Parse(f.URL)
				var token string
				for _, cookie := range jar.Cookies(base) {
					if cookie.Name == "token" {
						token = cookie.Value
					}
				}
				if token == "" || token == "mock-access-token" {
					t.Fatalf("OAuth did not issue a Daptin session: HTTP %d: %s", response.StatusCode, body)
				}
				accessGroupsE2EAssertStatus(t, f.Client, http.MethodGet, f.URL+"/api/user_account/mine", token, nil, http.StatusOK)
				id := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", email)
				if login == 0 {
					firstID = id
				} else if id != firstID {
					t.Fatal("repeat OAuth login changed account identity")
				}
			}
			before := calls.Load()
			for _, password := range []string{fmt.Sprint(profile["id"]), fmt.Sprint(profile["sub"]), email, "", "wrong-password"} {
				response := accessGroupsE2ERequestJSON(t, f.Client, http.MethodPost, f.URL+"/action/user_account/signin", "",
					map[string]interface{}{"attributes": map[string]interface{}{"email": email, "password": password}}, http.StatusUnauthorized)
				if token, ok := transportE2EFindString(response, "value"); ok && token != "" {
					t.Fatal("profile identifier produced a password session")
				}
			}
			if calls.Load() != before {
				t.Fatal("password attempts unexpectedly contacted provider")
			}
			if email == "oauth-existing@test.local" {
				response := accessGroupsE2ERequestJSON(t, f.Client, http.MethodPost, f.URL+"/action/user_account/signin", "",
					map[string]interface{}{"attributes": map[string]interface{}{"email": email, "password": "testpass123"}}, http.StatusOK)
				if token, ok := transportE2EFindString(response, "value"); !ok || token == "" {
					t.Fatal("OAuth replaced existing local password")
				}
			}
		})
	}
}
