package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOAuthVerifiedEmailRealE2E(t *testing.T) {
	f := startDaptinE2E(t, transportE2EDaptinOptions{schema: `
Actions:
  - Name: profile_probe
    Label: Test integration profile retrieval
    OnType: oauth_connect
    OutFields:
      - Type: oauth.profile.exchange
        Method: EXECUTE
        Reference: profile
        SkipInResponse: true
        Attributes:
          authenticator: $.name
          profileUrl: $.profile_url
          token: provider-token
      - Type: client.notify
        Method: ACTIONRESPONSE
        Attributes:
          email: $profile.email
`})
	admin := accessGroupsE2ESignupSigninAdmin(t, f.Client, f.URL)
	accessGroupsE2ESignupSigninUser(t, f.Client, f.URL, admin, "alice")
	tests := []struct {
		name   string
		email  string
		claims map[string]interface{}
		valid  bool
		status int
	}{
		{"unverified-admin", "admin@test.local", map[string]interface{}{"email_verified": false}, false, 200},
		{"unverified-user", "alice@test.local", map[string]interface{}{"verified_email": false}, false, 200},
		{"unverified-new", "new@test.local", map[string]interface{}{"email_verified": false}, false, 200},
		{"missing-admin", "admin@test.local", nil, false, 200},
		{"missing-new", "new@test.local", nil, false, 200},
		{"string-claim", "admin@test.local", map[string]interface{}{"email_verified": "true"}, false, 200},
		{"conflicting-claims", "admin@test.local", map[string]interface{}{"email_verified": false, "verified_email": true}, false, 200},
		{"failed-provider", "admin@test.local", map[string]interface{}{"email_verified": true}, false, 500},
		{"verified-existing", "alice@test.local", map[string]interface{}{"email_verified": true}, true, 200},
		{"verified-new", "verified@test.local", map[string]interface{}{"verified_email": true}, true, 200},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			profile := map[string]interface{}{"email": tt.email, "sub": fmt.Sprintf("subject-%d", i), "name": "OAuth user"}
			for key, value := range tt.claims {
				profile[key] = value
			}
			var revoked atomic.Bool
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/authorize":
					redirect, _ := url.Parse(r.URL.Query().Get("redirect_uri"))
					query := redirect.Query()
					query.Set("code", "test-code")
					query.Set("state", r.URL.Query().Get("state"))
					redirect.RawQuery = query.Encode()
					http.Redirect(w, r, redirect.String(), http.StatusFound)
				case "/token":
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, `{"access_token":"provider-token","token_type":"Bearer","expires_in":3600}`)
				case "/userinfo":
					if r.Header.Get("Authorization") != "Bearer provider-token" {
						t.Error("profile request lacks provider token")
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tt.status)
					current := make(map[string]interface{}, len(profile))
					for key, value := range profile {
						current[key] = value
					}
					if revoked.Load() {
						current["email_verified"] = false
					}
					json.NewEncoder(w).Encode(current)
				default:
					http.NotFound(w, r)
				}
			}))
			defer provider.Close()
			name := fmt.Sprintf("verified-email-%d", i)
			accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "oauth_connect", map[string]interface{}{
				"name": name, "client_id": "client", "client_secret": "secret", "scope": "openid,email,profile", "response_type": "code", "allow_login": true,
				"redirect_uri": f.URL + "/oauth/response", "auth_url": provider.URL + "/authorize", "token_url": provider.URL + "/token", "profile_url": provider.URL + "/userinfo",
			})
			before := oauthEmailAccountSnapshot(t, f, admin)
			var firstID string
			surfaces := []string{"browser", "action"}
			if tt.valid {
				surfaces = append(surfaces, "browser-revoked", "action-revoked")
			}
			for _, phase := range surfaces {
				t.Run(phase, func(t *testing.T) {
					surface := strings.TrimSuffix(phase, "-revoked")
					valid := tt.valid && phase == surface
					if tt.valid && !valid {
						revoked.Store(true)
						before = oauthEmailAccountSnapshot(t, f, admin)
					}
					jar, _ := cookiejar.New(nil)
					browser := &http.Client{Jar: jar, Timeout: 20 * time.Second}
					if surface == "action" {
						browser.CheckRedirect = func(r *http.Request, via []*http.Request) error {
							if r.URL.Path == "/oauth/response" {
								return http.ErrUseLastResponse
							}
							return nil
						}
					}
					resp, err := browser.Get(f.URL + "/oauth/login/" + name)
					if err != nil {
						t.Fatal(err)
					}
					body, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					var token string
					if surface == "browser" {
						if !valid && resp.StatusCode != http.StatusBadRequest {
							t.Fatalf("denied callback HTTP %d: %s", resp.StatusCode, body)
						}
						base, _ := url.Parse(f.URL)
						for _, cookie := range jar.Cookies(base) {
							if cookie.Name == "token" {
								token = cookie.Value
							}
						}
					} else {
						callback, err := resp.Location()
						if err != nil {
							t.Fatalf("missing provider callback: %v", err)
						}
						want := http.StatusUnauthorized
						if valid {
							want = http.StatusOK
						} else if tt.status != 200 {
							want = http.StatusInternalServerError
						}
						// Extra request attributes must not override provider claims or connector policy.
						response := accessGroupsE2ERequestJSON(t, f.Client, http.MethodPost, f.URL+"/action/oauth_token/oauth.login.response", admin, map[string]interface{}{"attributes": map[string]interface{}{
							"authenticator": name, "code": callback.Query().Get("code"), "state": callback.Query().Get("state"), "email_verified": true, "verified_email": true, "allow_login": false,
							"profile": map[string]interface{}{"email": tt.email, "email_verified": true},
						}}, want)
						for _, item := range response.([]interface{}) {
							outcome := item.(map[string]interface{})
							if outcome["ResponseType"] == "client.cookie.set" {
								token = strings.SplitN(outcome["Attributes"].(map[string]interface{})["value"].(string), ";", 2)[0]
							}
						}
					}
					if !valid {
						if token != "" {
							t.Fatal("denied login returned a session")
						}
						if after := oauthEmailAccountSnapshot(t, f, admin); after != before {
							t.Fatal("denied login changed accounts, groups, or memberships")
						}
						return
					}
					if token == "" || token == "provider-token" {
						t.Fatal("verified login did not issue a Daptin session")
					}
					id := accessGroupsE2EFindResourceID(t, f.Client, f.URL, admin, "user_account", "email", tt.email)
					if firstID == "" {
						firstID = id
					} else if id != firstID {
						t.Fatal("repeat login changed account identity")
					}
					// The session must represent the selected account and retain ordinary permissions.
					response := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/user_account/"+id, token, nil, http.StatusOK)
					data := response.(map[string]interface{})["data"].(map[string]interface{})
					if data["id"] != id {
						t.Fatal("session cannot read its own account")
					}
					accessGroupsE2EAssertListCount(t, f.Client, f.URL, token, "oauth_connect", 0)
				})
			}
		})
	}

	t.Run("non-login integration profile", func(t *testing.T) {
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"email":"integration@test.local","email_verified":false}`)
		}))
		defer provider.Close()
		id := accessGroupsE2ECreateRecord(t, f.Client, f.URL, admin, "oauth_connect", map[string]interface{}{
			"name": "integration-profile", "client_id": "client", "client_secret": "secret", "scope": "profile", "response_type": "code", "allow_login": false,
			"redirect_uri": f.URL + "/oauth/response", "auth_url": provider.URL, "token_url": provider.URL, "profile_url": provider.URL,
		})
		before := oauthEmailAccountSnapshot(t, f, admin)
		response := accessGroupsE2ERequestJSON(t, f.Client, http.MethodPost, f.URL+"/action/oauth_connect/profile_probe", admin, map[string]interface{}{"attributes": map[string]interface{}{"oauth_connect_id": id}}, http.StatusOK)
		if email, ok := transportE2EFindString(response, "email"); !ok || email != "integration@test.local" {
			t.Fatal("non-login integration could not retrieve unverified profile")
		}
		if after := oauthEmailAccountSnapshot(t, f, admin); after != before {
			t.Fatal("integration profile retrieval changed local accounts or memberships")
		}
	})
}

func oauthEmailAccountSnapshot(t *testing.T, f *daptinE2EFixture, admin string) string {
	t.Helper()
	snapshot := map[string]interface{}{}
	for _, entity := range []string{"user_account", "usergroup"} {
		response := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/"+entity+"?page[size]=100", admin, nil, http.StatusOK)
		snapshot[entity] = response.(map[string]interface{})["data"]
		if entity == "user_account" {
			for _, row := range accessGroupsE2EDataArray(t, response) {
				id := row.(map[string]interface{})["id"].(string)
				links := accessGroupsE2ERequestJSON(t, f.Client, http.MethodGet, f.URL+"/api/user_account/"+id+"/relationships/usergroup_id", admin, nil, http.StatusOK)
				snapshot["membership-"+id] = links.(map[string]interface{})["data"]
			}
		}
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}
