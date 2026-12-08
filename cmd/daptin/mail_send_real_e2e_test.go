package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

const guestMailSendE2ESchema = `
Actions:
  - Name: send_guest_mail
    Label: Send guest mail
    OnType: user_account
    InstanceOptional: true
    Permission: 32
    OutFields:
      - Type: mail.send
        Method: EXECUTE
        Attributes:
          from: no-reply@localhost
          to: recipient@example.test
          subject: Guest mail
          body: Sent by a guest action
`

func TestGuestMailSendUsesConfiguredSenderRealE2E(t *testing.T) {
	requireRealE2E(t)
	fixture := startDaptinE2E(t, transportE2EDaptinOptions{schema: guestMailSendE2ESchema})
	baseURL, client := fixture.URL, fixture.Client
	adminToken := fixture.SignupAdmin(t)

	mailAccountID := configureActionMailSender(t, client, baseURL, adminToken)

	accessGroupsE2ERequestJSON(t, client, http.MethodPost, baseURL+"/action/user_account/send_guest_mail", "",
		map[string]interface{}{"attributes": map[string]interface{}{}}, http.StatusOK)
	accountResponse := accessGroupsE2ERequestJSON(t, client, http.MethodGet, baseURL+"/api/mail_account/"+mailAccountID, adminToken, nil, http.StatusOK).(map[string]interface{})
	accountData := accountResponse["data"].(map[string]interface{})
	accountAttributes := accountData["attributes"].(map[string]interface{})
	mailOwner := accountAttributes["user_account_id"]
	if mailOwner == nil {
		t.Fatalf("sender mail account has no owner: %#v", accountResponse)
	}

	mailResponse := accessGroupsE2ERequestJSON(t, client, http.MethodGet, baseURL+"/api/mail?page%5Bsize%5D=100", adminToken, nil, http.StatusOK)
	var foundSent bool
	for _, item := range accessGroupsE2EDataArray(t, mailResponse) {
		row, _ := item.(map[string]interface{})
		attributes, _ := row["attributes"].(map[string]interface{})
		if attributes["subject"] == "Guest mail" && attributes["user_account_id"] == mailOwner {
			foundSent = true
		}
	}
	if !foundSent {
		t.Fatalf("guest mail action did not create sender Sent copy: %#v", mailResponse)
	}
	outboxResponse := accessGroupsE2ERequestJSON(t, client, http.MethodGet, baseURL+"/api/outbox?page%5Bsize%5D=100", adminToken, nil, http.StatusOK)
	outboxRows := accessGroupsE2EDataArray(t, outboxResponse)
	if len(outboxRows) != 1 {
		t.Fatalf("guest mail action enqueued %d outbox rows, want one: %#v", len(outboxRows), outboxResponse)
	}
	outboxRow := outboxRows[0].(map[string]interface{})
	outboxAttributes := outboxRow["attributes"].(map[string]interface{})
	if outboxAttributes["from_address"] != "no-reply@localhost" || outboxAttributes["to_address"] != "recipient@example.test" {
		t.Fatalf("guest mail action queued wrong sender or recipient: %#v", outboxAttributes)
	}
}

func configureActionMailSender(t *testing.T, client *http.Client, baseURL, adminToken string) string {
	t.Helper()

	mailServerID := accessGroupsE2ECreateRecord(t, client, baseURL, adminToken, "mail_server", map[string]interface{}{
		"hostname":                "localhost",
		"is_enabled":              false,
		"listen_interface":        "127.0.0.1:0",
		"max_size":                10000,
		"max_clients":             1,
		"xclient_on":              false,
		"always_on_tls":           false,
		"authentication_required": true,
	})
	mailAccountID := accessGroupsE2ECreateRecord(t, client, baseURL, adminToken, "mail_account", map[string]interface{}{
		"username":       "no-reply@localhost",
		"password":       "testpass123",
		"password_md5":   "testpass123",
		"mail_server_id": mailServerID,
	})
	certificateID := accessGroupsE2ECreateRecord(t, client, baseURL, adminToken, "certificate", map[string]interface{}{
		"hostname": "localhost",
		"issuer":   "self",
	})
	accessGroupsE2ERequestJSON(t, client, http.MethodPost,
		baseURL+"/action/certificate/generate_self_certificate", adminToken,
		map[string]interface{}{"attributes": map[string]interface{}{"certificate_id": certificateID}}, http.StatusOK)

	return mailAccountID
}

func TestPasswordResetUsesSecurePasswordRealE2E(t *testing.T) {
	fixture := startDaptinE2E(t, transportE2EDaptinOptions{})
	client, base := fixture.Client, fixture.URL
	admin := fixture.SignupAdmin(t)
	configureActionMailSender(t, client, base, admin)
	// Read the local Sent copy and keep the disposable fixture from dialing SMTP.
	ftpE2ESetConfig(t, client, base, admin, "outbox.smtp_port", "0")

	const email = "reset-reader@test.local"
	user := accessGroupsE2ESignupSigninUser(t, client, base, admin, "reset-reader")
	ref := accessGroupsE2EFindResourceID(t, client, base, admin, "user_account", "email", email)
	accessGroupsE2ECreateRecord(t, client, base, admin, "user_otp_account", map[string]interface{}{
		"otp_of_account": ref,
		"otp_secret":     "JBSWY3DPEHPK3PXP",
		"verified":       true,
	})

	sentValue := func(prefix string) string {
		t.Helper()
		response := accessGroupsE2ERequestJSON(t, client, http.MethodGet, base+"/api/mail?page%5Bsize%5D=100", admin, nil, http.StatusOK)
		for _, item := range accessGroupsE2EDataArray(t, response) {
			attributes := item.(map[string]interface{})["attributes"].(map[string]interface{})
			body, _ := attributes["body"].(string)
			value, ok := strings.CutPrefix(strings.TrimSpace(body), prefix)
			if ok {
				return strings.TrimSpace(value)
			}
		}
		t.Fatal("expected recovery mail in the local Sent mailbox")
		return ""
	}

	// Keep generation and verification in the same two-minute OTP period.
	now := time.Now()
	if untilNext := now.Truncate(2 * time.Minute).Add(2 * time.Minute).Sub(now); untilNext < 5*time.Second {
		time.Sleep(untilNext)
	}
	start := accessGroupsE2ERequestJSON(t, client, http.MethodPost, base+"/action/user_account/reset-password", admin,
		map[string]interface{}{"attributes": map[string]interface{}{"email": email}}, http.StatusOK)
	code := sentValue("Your verification code is:")
	if len(code) != 6 {
		t.Fatal("expected a six-digit recovery code")
	}
	complete := accessGroupsE2ERequestJSON(t, client, http.MethodPost, base+"/action/user_account/reset-password-verify", admin,
		map[string]interface{}{"attributes": map[string]interface{}{"email": email, "otp": code}}, http.StatusOK)
	password := sentValue("Your new password is:")
	decoded, err := base64.RawURLEncoding.DecodeString(password)
	if err != nil || len(decoded) != 32 {
		t.Fatal("recovery mail did not contain a password backed by 32 random bytes")
	}

	for _, response := range []interface{}{start, complete} {
		body, err := json.Marshal(response)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), password) {
			t.Fatal("action response included the replacement password")
		}
	}
	accessGroupsE2EAssertStatus(t, client, http.MethodGet, base+"/api/user_account/"+ref, user, nil, http.StatusUnauthorized)
	signedIn := accessGroupsE2ERequestJSON(t, client, http.MethodPost, base+"/action/user_account/signin", "",
		map[string]interface{}{"attributes": map[string]interface{}{"email": email, "password": password}}, http.StatusOK)
	token, ok := accessGroupsE2EFindString(signedIn, "value")
	if !ok || token == "" {
		t.Fatal("replacement password did not issue a session token")
	}
	accessGroupsE2EAssertStatus(t, client, http.MethodGet, base+"/api/user_account/"+ref, token, nil, http.StatusOK)
}
