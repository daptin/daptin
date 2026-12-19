package resource

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-message"
	"github.com/emersion/go-message/mail"
)

func TestComposeDraftChecksEncodedMessageSize(t *testing.T) {
	part := func(size int) MailComposePart {
		return MailComposePart{Filename: "fixture.bin", Base64: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'A'}, size<<20))}
	}
	_, err := ComposeDraftMail("owner@example.test", "draft@example.test", time.Now(), MailComposition{
		Parts: []MailComposePart{part(16), part(3)},
	})
	if !errors.Is(err, errEncodedMailTooLarge) {
		t.Fatalf("19 MiB of attachments should exceed the 25 MiB encoded limit, got %v", err)
	}
}

func TestComposeAttachedMessageWireEncodingAndBytes(t *testing.T) {
	header := "Subject: Original\r\n\r\n"
	for _, tc := range []struct{ name, raw, media, enc string }{
		{"wire message", header + ".body\r\n", "message/rfc822", "7bit"},
		{"maximum line", header + strings.Repeat("a", 998) + "\r\n", "message/rfc822", "7bit"},
		{"unterminated body", header + "body", "message/rfc822", "7bit"},
		{"long line", header + strings.Repeat("a", 999), "application/octet-stream", "base64"},
		{"local LF", "Subject: Original\n\nbody\n", "application/octet-stream", "base64"},
		{"high bytes", header + "café", "application/octet-stream", "base64"},
		{"NUL", header + "zero\x00", "application/octet-stream", "base64"},
		{"not a message header", "To: no-subject@example.test\r\n\r\nbody", "application/octet-stream", "base64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			composed, err := ComposeDraftMail("owner@example.test", "<test@example.test>", time.Now(), MailComposition{
				Text: "Outer body", Parts: []MailComposePart{{Filename: "original.eml", MediaType: "Message/RFC822", Base64: base64.StdEncoding.EncodeToString([]byte(tc.raw))}},
			})
			if err != nil {
				t.Fatal(err)
			}
			entity, err := message.Read(bytes.NewReader(composed))
			if err != nil {
				t.Fatal(err)
			}
			mixed := entity.MultipartReader()
			if _, err := mixed.NextPart(); err != nil {
				t.Fatal(err)
			}
			attached, err := mixed.NextPart()
			if err != nil {
				t.Fatal(err)
			}
			media, _, _ := attached.Header.ContentType()
			encoding := attached.Header.Get("Content-Transfer-Encoding")
			disposition, params, _ := attached.Header.ContentDisposition()
			body, err := io.ReadAll(attached.Body)
			if err != nil || string(body) != tc.raw || media != tc.media || encoding != tc.enc || disposition != "attachment" || params["filename"] != "original.eml" {
				t.Fatalf("media=%s encoding=%s disposition=%s params=%v bytes=%q err=%v", media, encoding, disposition, params, body, err)
			}
		})
	}
}

func TestComposeMailMIMEAndEnvelope(t *testing.T) {
	value := MailComposition{
		To: []MailRecipient{{Name: "Alice नमस्ते", Address: "alice@example.test"}}, Cc: []MailRecipient{{Address: "copy@example.test"}}, Bcc: []MailRecipient{{Address: "hidden@example.test"}},
		Subject: "नमस्ते — Invoice", Text: "Plain alternative", HTML: `<p>こんにちは</p><img src="cid:logo@test">`, InReplyTo: "<original@test>", References: []string{"<root@test>", "<original@test>"},
		Parts: []MailComposePart{{Filename: "logo.png", MediaType: "image/png", ContentID: "logo@test", Base64: base64.StdEncoding.EncodeToString([]byte("raster fixture"))}, {Filename: "résumé.txt", MediaType: "text/plain", Base64: base64.StdEncoding.EncodeToString([]byte("attachment bytes"))}},
	}
	raw, envelope, err := ComposeOutgoingMail("owner@example.test", "<test@example.test>", time.Now(), value)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "\r\nBcc:") || len(envelope) != 3 || envelope[2] != "hidden@example.test" {
		t.Fatalf("Bcc wire/envelope separation failed: %s %#v", raw, envelope)
	}
	entity, err := message.Read(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	mixed := entity.MultipartReader()
	alternatives, err := mixed.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	alternative := alternatives.MultipartReader()
	if _, err := alternative.NextPart(); err != nil {
		t.Fatal(err)
	}
	related, err := alternative.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	media, params, err := related.Header.ContentType()
	if err != nil || media != "multipart/related" || params["type"] != "text/html" {
		t.Fatalf("related MIME entity must declare its HTML root: %q %v %v", media, params, err)
	}
	root, err := related.MultipartReader().NextPart()
	if err != nil {
		t.Fatal(err)
	}
	if media, _, _ := root.Header.ContentType(); media != "text/html" {
		t.Fatalf("first related part = %q, want text/html", media)
	}
	reader, err := mail.CreateReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if subject, _ := reader.Header.Subject(); subject != value.Subject {
		t.Fatalf("subject = %q", subject)
	}
	if ids, _ := reader.Header.MsgIDList("References"); len(ids) != 2 || ids[1] != "original@test" {
		t.Fatalf("references = %#v", ids)
	}
	seen := map[string]string{}
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(part.Body)
		if err != nil {
			t.Fatal(err)
		}
		switch header := part.Header.(type) {
		case *mail.InlineHeader:
			media, _, _ := header.ContentType()
			seen[media] = string(data)
		case *mail.AttachmentHeader:
			filename, _ := header.Filename()
			seen[filename] = string(data)
		}
	}
	if seen["text/plain"] != "Plain alternative" || !strings.Contains(seen["text/html"], "こんにちは") || seen["résumé.txt"] != "attachment bytes" {
		t.Fatalf("MIME parts lost: %#v", seen)
	}
	draft, err := ComposeDraftMail("owner@example.test", "<test@example.test>", time.Now(), value)
	if err != nil {
		t.Fatal(err)
	}
	draftReader, err := mail.CreateReader(bytes.NewReader(draft))
	if err != nil {
		t.Fatal(err)
	}
	defer draftReader.Close()
	bcc, err := draftReader.Header.AddressList("Bcc")
	if err != nil || len(bcc) != 1 || bcc[0].Address != "hidden@example.test" {
		t.Fatal("durable draft lost Bcc")
	}
}

func TestComposeMailResolvesEncodedCIDAgainstExactMIMEID(t *testing.T) {
	for _, test := range []struct {
		url string
		ok  bool
	}{
		{"CID:Logo%2f2026%25+EU@corpus", true},
		{"cid:Logo%2F2026%25%2BEU@corpus", true},
		{"cid:logo%2F2026%25+EU@corpus", false},
		{"cid:Logo/2026%25+EU@corpus", false},
		{"cid:Logo%2F2026%2525+EU@corpus", false},
		{"cid:Logo%2F2026%ZZ+EU@corpus", false},
	} {
		t.Run(test.url, func(t *testing.T) {
			value := MailComposition{HTML: `<img src="` + test.url + `">`, Parts: []MailComposePart{{ContentID: "Logo/2026%+EU@corpus", MediaType: "image/png", Base64: "YWJj"}}}
			raw, err := ComposeDraftMail("sender@example.test", "draft@example.test", time.Now(), value)
			if (err == nil) != test.ok {
				t.Fatalf("want success %t, error = %v", test.ok, err)
			}
			if test.ok && !strings.Contains(string(raw), "Content-Id: <Logo/2026%+EU@corpus>") && !strings.Contains(string(raw), "Content-ID: <Logo/2026%+EU@corpus>") {
				t.Fatal("MIME header must retain the literal ID")
			}
		})
	}
}

func TestComposeMailRejectsInjectionUnresolvedImagesAndUnsupportedAddresses(t *testing.T) {
	for name, value := range map[string]MailComposition{
		"subject injection":    {Subject: "Hi\r\nBcc: other@example.test"},
		"address injection":    {To: []MailRecipient{{Address: "one@example.test\r\nBcc: other@example.test"}}},
		"SMTPUTF8":             {To: []MailRecipient{{Address: "用户@example.test"}}},
		"ephemeral image":      {HTML: `<img src="blob:unpersisted">`},
		"missing CID":          {HTML: `<img src="cid:missing@test">`},
		"SVG inline":           {Parts: []MailComposePart{{MediaType: "image/svg+xml", ContentID: "x@test", Base64: "YWJj"}}},
		"malformed attachment": {Parts: []MailComposePart{{MediaType: "multipart/mixed", Base64: "YWJj"}}},
		"invalid reply header": {InReplyTo: "<one@test>\r\nSubject: injected"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := ComposeOutgoingMail("owner@example.test", "id@test", time.Now(), value); err == nil {
				t.Fatal("unsafe composition accepted")
			}
		})
	}
}

func TestComposeMailPlainOnlyDoesNotAdvertiseAnEmptyHTMLAlternative(t *testing.T) {
	raw, _, err := ComposeOutgoingMail("owner@example.test", "plain@test", time.Now(), MailComposition{Text: "Visible plain message"})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := mail.CreateReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	parts := 0
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		parts++
		header := part.Header.(*mail.InlineHeader)
		mediaType, _, _ := header.ContentType()
		if mediaType != "text/plain" {
			t.Fatalf("plain-only composition advertises %s", mediaType)
		}
		body, err := io.ReadAll(part.Body)
		if err != nil || string(body) != "Visible plain message" {
			t.Fatalf("plain body lost: %q %v", body, err)
		}
	}
	if parts != 1 {
		t.Fatalf("plain-only message parts = %d", parts)
	}
}

func TestComposeMailPreservesOpaqueInlineCIDIdentifiers(t *testing.T) {
	value := MailComposition{Text: "Inline image", HTML: `<img src="CID:ii_inline_image">`, Parts: []MailComposePart{{Filename: "image.png", MediaType: "image/png", ContentID: "ii_inline_image", Base64: "YWJj"}}}
	raw, _, err := ComposeOutgoingMail("owner@example.test", "message@test", time.Now(), value)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "Content-Id: <ii_inline_image>") && !strings.Contains(string(raw), "Content-ID: <ii_inline_image>") {
		t.Fatalf("inline CID not preserved: %s", raw)
	}
}

func TestMailOutgoingSavedDraftPreservesMIME(t *testing.T) {
	value := MailComposition{
		To: []MailRecipient{{Name: "こんにちは", Address: "recipient@example.test"}}, Cc: []MailRecipient{{Address: "copy@example.test"}}, Bcc: []MailRecipient{{Address: "hidden@example.test"}, {Address: "recipient@example.test"}},
		Subject: "Signed reply नमस्ते", Text: "plain", HTML: `<p>HTML</p><img src="cid:ii_logo">`, InReplyTo: "<original@test>", References: []string{"<root@test>", "<original@test>"},
		Parts: []MailComposePart{{Filename: "logo.png", MediaType: "image/png", ContentID: "ii_logo", Base64: "cG5n"}, {Filename: "résumé.txt", MediaType: "text/plain", Base64: "cHJvb2Y="}},
	}
	raw, err := ComposeDraftMail("owner@example.test", "draft@example.test", time.Now(), value)
	if err != nil {
		t.Fatal(err)
	}
	outgoing, envelope, err := outgoingDraft("owner@example.test", raw, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(envelope) != 3 || envelope[2] != "hidden@example.test" {
		t.Fatalf("envelope = %#v", envelope)
	}
	split := func(raw []byte) []byte { return bytes.SplitN(raw, []byte("\r\n\r\n"), 2)[1] }
	if !bytes.Equal(split(raw), split(outgoing)) {
		t.Fatal("saved MIME bytes changed")
	}
	message, err := mail.CreateReader(bytes.NewReader(outgoing))
	if err != nil {
		t.Fatal(err)
	}
	defer message.Close()
	if message.Header.Get("Bcc") != "" || message.Header.Get("From") != "<owner@example.test>" {
		t.Fatalf("transport headers = %#v", message.Header)
	}
	if message.Header.Get("In-Reply-To") != "<original@test>" {
		t.Fatal("reply context lost")
	}
	if subject, _ := message.Header.Subject(); subject != value.Subject {
		t.Fatal("unicode subject lost")
	}
}

func TestMailOutgoingQuotedDraftRecipients(t *testing.T) {
	const quoted = `"last, first"@example.test`
	const escaped = `"quote\"and\\slash@local"@example.test`
	value := MailComposition{
		To:   []MailRecipient{{Address: quoted}, {Address: "plain@example.test"}},
		Cc:   []MailRecipient{{Address: `"last, first"@EXAMPLE.test`}, {Address: `"plain"@example.test`}},
		Bcc:  []MailRecipient{{Address: escaped}},
		Text: "Body",
	}
	now := time.Now()
	raw, err := ComposeDraftMail("owner@example.test", "draft@example.test", now, value)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte("To: <"+quoted+">, <plain@example.test>\r\n")) {
		t.Fatalf("draft lost the original mailboxes: %s", raw)
	}
	want := []string{quoted, "plain@example.test", escaped}
	for name, compose := range map[string]func() ([]byte, []string, error){
		"saved draft": func() ([]byte, []string, error) {
			return outgoingDraft("owner@example.test", raw, now)
		},
		"structured composition": func() ([]byte, []string, error) {
			return ComposeOutgoingMail("owner@example.test", "draft@example.test", now, value)
		},
	} {
		t.Run(name, func(t *testing.T) {
			outgoing, envelope, err := compose()
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(envelope, want) || bytes.Contains(outgoing, []byte("\r\nBcc:")) {
				t.Fatalf("envelope = %#v, want %#v, without a Bcc header", envelope, want)
			}
		})
	}
}

func TestMailOutgoingDraftRejectsMissingAndDuplicateRecipients(t *testing.T) {
	for _, header := range []string{
		"", "To: first@example.test\r\nTo: second@example.test\r\n", "To: user@\r\n", "To: नमस्ते@example.test\r\n",
		"To: \"unclosed@example.test\r\n", "To: \"local\tpart\"@example.test\r\n",
	} {
		if _, _, err := outgoingDraft("owner@example.test", []byte("From: spoof@example.test\r\n"+header+"\r\nbody"), time.Now()); err == nil {
			t.Fatalf("accepted recipients %q", header)
		}
	}
	raw := []byte("From: spoof@example.test\r\nTo: recipient@example.test\r\nBcc: hidden@example.test\r\nResent-Bcc: leaked@example.test\r\nSender: spoof@example.test\r\nReturn-Path: spoof@example.test\r\nDKIM-Signature: fake\r\n\r\nbody")
	outgoing, _, err := outgoingDraft("owner@example.test", raw, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"spoof@example.test", "Bcc:", "Sender:", "DKIM-Signature:", "Return-Path:"} {
		if strings.Contains(string(outgoing), forbidden) {
			t.Fatalf("retained transport header %q", forbidden)
		}
	}
}
