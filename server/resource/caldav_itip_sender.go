package resource

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/mail"
	"strings"
)

const itipOutboxProofHeader = "X-Daptin-Calendar-Proof"

const (
	itipAuthenticatedSMTP = "smtp-auth"
	itipReceivedSMTP      = "smtp-received"
	itipOutbox            = "outbox"
	itipPendingCancel     = "pending-cancel"
)

func (r *DbResource) itipSenderProof(purpose, sender, recipient, account string, content []byte) string {
	return r.itipDigestProof(purpose, sender, recipient, account, sha256.Sum256(content))
}

func (r *DbResource) itipDigestProof(purpose, sender, recipient, account string, digest [sha256.Size]byte) string {
	if len(r.EncryptionSecret) == 0 {
		return ""
	}
	data := strings.Join([]string{"daptin/itip/v1", purpose, sender, recipient, account, hex.EncodeToString(digest[:])}, "\x00")
	return hex.EncodeToString(HMACSHA256(r.EncryptionSecret, []byte(data)))
}

func (r *DbResource) verifiesITIPSenderProof(proof, purpose, sender, recipient, account string, content []byte) bool {
	return proof != "" && hmac.Equal([]byte(proof), []byte(r.itipSenderProof(purpose, sender, recipient, account, content)))
}

func itipMailAuthor(raw []byte) (string, string) {
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil || len(message.Header["From"]) != 1 {
		return "", ""
	}
	from, err := mail.ParseAddress(message.Header.Get("From"))
	if err != nil {
		return "", ""
	}
	var outboxProof string
	if len(message.Header[itipOutboxProofHeader]) == 1 {
		outboxProof = message.Header.Get(itipOutboxProofHeader)
	}
	return from.Address, outboxProof
}

// CalendarSMTPProof prepares a proof for each account receiving a message from
// the SMTP adapter. The From header and message digest are resolved once.
func (r *DbResource) CalendarSMTPProof(raw []byte, login string) func(recipient, account string) string {
	from, outboxProof := itipMailAuthor(raw)
	if from == "" {
		return nil
	}
	purpose := itipAuthenticatedSMTP
	if !strings.EqualFold(from, login) {
		if outboxProof == "" {
			return nil
		}
		purpose = itipReceivedSMTP
	}
	sender := strings.ToLower(from)
	digest := sha256.Sum256(raw)
	return func(recipient, account string) string {
		return r.itipDigestProof(purpose, sender, strings.ToLower(recipient), account, digest)
	}
}
