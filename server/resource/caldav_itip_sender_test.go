package resource

import (
	"strings"
	"testing"
)

func TestCalendarSMTPProof(t *testing.T) {
	crud := &DbResource{EncryptionSecret: []byte("calendar-mail-verification-fixture")}
	const sender = "sender@example.test"
	const recipient = "recipient@example.test"
	const account = "mail-account"
	raw := []byte("From: Sender <" + sender + ">\r\nSubject: Calendar mail\r\n\r\nbody")
	prove := crud.CalendarSMTPProof(raw, sender)
	if prove == nil {
		t.Fatal("matching authenticated SMTP delivery received no proof")
	}
	proof := prove(recipient, account)
	if !crud.verifiesITIPSenderProof(proof, itipAuthenticatedSMTP, sender, recipient, account, raw) {
		t.Fatal("matching authenticated SMTP delivery failed verification")
	}
	if crud.verifiesITIPSenderProof(proof, itipAuthenticatedSMTP, sender, recipient, "another-account", raw) ||
		crud.verifiesITIPSenderProof(proof, itipAuthenticatedSMTP, sender, recipient, account, []byte(strings.ReplaceAll(string(raw), "body", "edited"))) ||
		crud.verifiesITIPSenderProof(proof, itipReceivedSMTP, sender, recipient, account, raw) {
		t.Fatal("proof was accepted for different content, account, or purpose")
	}
	for _, login := range []string{"", "other@example.test"} {
		if crud.CalendarSMTPProof(raw, login) != nil {
			t.Fatal("SMTP delivery received a proof without matching authentication")
		}
	}
	duplicateFrom := append([]byte("From: "+sender+"\r\n"), raw...)
	if crud.CalendarSMTPProof(duplicateFrom, sender) != nil {
		t.Fatal("ambiguous From header received a proof")
	}
}

func TestCalendarOutboxProof(t *testing.T) {
	crud := &DbResource{EncryptionSecret: []byte("calendar-mail-verification-fixture")}
	const sender = "sender@example.test"
	const recipient = "recipient@example.test"
	const account = "mail-account"
	content := []byte("calendar part")
	outboxProof := crud.itipSenderProof(itipOutbox, sender, recipient, account, content)
	raw := []byte("From: " + sender + "\r\n" + itipOutboxProofHeader + ": " + outboxProof + "\r\n\r\nbody")
	prove := crud.CalendarSMTPProof(raw, "")
	if prove == nil {
		t.Fatal("outbox message received no SMTP receipt")
	}
	receipt := prove(recipient, account)
	if !crud.verifiesITIPSenderProof(receipt, itipReceivedSMTP, sender, recipient, account, raw) ||
		!crud.verifiesITIPSenderProof(outboxProof, itipOutbox, sender, recipient, account, content) {
		t.Fatal("outbox delivery failed verification")
	}
	if crud.verifiesITIPSenderProof(receipt, itipAuthenticatedSMTP, sender, recipient, account, raw) ||
		crud.verifiesITIPSenderProof(outboxProof, itipOutbox, sender, "other@example.test", account, content) ||
		crud.verifiesITIPSenderProof(outboxProof, itipOutbox, sender, recipient, account, []byte("another part")) {
		t.Fatal("outbox proof was accepted for a different delivery or calendar part")
	}
}
