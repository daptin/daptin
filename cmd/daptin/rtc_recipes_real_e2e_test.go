package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestRTCMeetingAndWebinarRecipesRealE2E(t *testing.T) {
	requireRealE2E(t)
	module := os.Getenv("DAPTIN_E2E_PLAYWRIGHT_MODULE")
	if module == "" {
		t.Skip("set DAPTIN_E2E_PLAYWRIGHT_MODULE for browser recipes")
	}
	f, admin, app := rtcLocalBrowserFixture(t)
	users := map[string]map[string]string{}
	for name, profile := range map[string]string{"host": "participant", "peer": "participant", "speaker": "presenter", "audience": "viewer"} {
		account, group := rtcProvisionAccount(t, f, admin, profile, "recipe-"+name)
		users[name] = map[string]string{"email": account.Email, "password": account.Password, "group": group, "id": account.Reference}
	}
	output := rtcRunBrowserRecipe(t, map[string]interface{}{"appURL": app, "baseURL": f.URL, "admin": admin, "users": users, "playwrightModule": module})
	var result struct {
		Sessions map[string][]string `json:"sessions"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	expected := map[string]int{}
	seen := map[string]bool{}
	for name, count := range map[string]int{"host": 1, "peer": 2, "speaker": 1, "audience": 1} {
		owner := users[name]["id"]
		if len(result.Sessions[name]) != count {
			t.Fatalf("unexpected admissions for %s", name)
		}
		expected[owner] = count
		for _, ref := range result.Sessions[name] {
			if seen[ref] || ref == "" {
				t.Fatal("missing or reused admission")
			}
			seen[ref] = true
			for {
				row := rtcQualificationRow(t, f, admin, "rtc_session", ref)
				if row["user_account_id"] != owner {
					t.Fatal("wrong session owner")
				}
				if row["state"] == "closed" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("unsettled session for %s", name)
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
	}
	records := func(table string) []interface{} {
		return accessGroupsE2EDataArray(t, accessGroupsE2ERequestJSON(t, f.Client, "GET", f.URL+"/api/"+table+"?page[size]=200", admin, nil, 200))
	}
	if len(records("rtc_session")) != len(seen) {
		t.Fatal("unexpected session after denied admission")
	}
	for _, item := range records("api_usage") {
		row := item.(map[string]interface{})["attributes"].(map[string]interface{})
		if row["request_type"] != "rtc_session" {
			continue
		}
		owner := row["user_account_id"].(string)
		if expected[owner] < 1 || row["state"] != "completed" {
			t.Fatal("unexpected RTC usage or unfinished settlement")
		}
		expected[owner]--
	}
	for _, count := range expected {
		if count != 0 {
			t.Fatal("missing usage for an admitted account")
		}
	}
	t.Logf("browser recipes %s", output)
}

func rtcRunBrowserRecipe(t *testing.T, values map[string]interface{}) []byte {
	t.Helper()
	input, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "scripts/testing/webrtc-recipes.cjs")
	cmd.Stdin = bytes.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("browser recipes: %v %s", err, stderr.String())
	}
	return output
}
