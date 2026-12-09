package mailio

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strings"
	"testing"
	"time"
)

func TestForwardFallbackMIME(t *testing.T) {
	cfg := Config{Email: "source@example.test", Destination: "destination@example.test"}
	// An encoded subject that contains an attempted header break must stay
	// a subject, and original MIME bytes (including binary data) must survive.
	originalSubject := "日本語\r\nBcc: unexpected@example.test"
	encodedSubject := "=?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte(originalSubject)) + "?="
	raw := []byte("From: sender@example.test\r\nTo: source@example.test\r\nSubject: " + encodedSubject + "\r\nContent-Type: application/octet-stream\r\n\r\n")
	raw = append(raw, bytes.Repeat([]byte{0, 1, '\r', '\n', 0xff, 0x80, '.'}, 100)...)
	now := time.Date(2026, 12, 10, 5, 6, 7, 0, time.UTC)
	var out bytes.Buffer
	if err := writeForward(&out, cfg, raw, "delivery-1", now); err != nil {
		t.Fatal(err)
	}
	wire := out.Bytes()
	for _, line := range bytes.Split(wire, []byte("\n")) {
		if len(line) > 999 {
			t.Fatalf("generated mail has a line longer than SMTP permits")
		}
	}
	msg, err := mail.ReadMessage(bytes.NewReader(wire))
	if err != nil {
		t.Fatal(err)
	}
	if msg.Header.Get("From") != "<source@example.test>" || msg.Header.Get("To") != "<destination@example.test>" {
		t.Fatalf("unexpected forwarded envelope fields")
	}
	if msg.Header.Get("Bcc") != "" {
		t.Fatal("subject escaped into a header")
	}
	subject, err := (&mime.WordDecoder{}).DecodeHeader(msg.Header.Get("Subject"))
	if err != nil || subject != "Fwd: 日本語 Bcc: unexpected@example.test" {
		t.Fatalf("unexpected subject: %q (%v)", subject, err)
	}
	if msg.Header.Get("Message-ID") != messageID("delivery-1") {
		t.Fatal("wrong deterministic Message-ID")
	}
	if messageID("delivery-1") == messageID("delivery-2") {
		t.Fatal("distinct delivery identifiers resulted in the same Message-ID")
	}
	mediaType, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/mixed" {
		t.Fatalf("expected multipart/mixed, got %q (%v)", mediaType, err)
	}
	parts := multipart.NewReader(msg.Body, params["boundary"])
	textPart, err := parts.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	text, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, textPart))
	if err != nil || !bytes.Contains(text, []byte("original.eml")) {
		t.Fatalf("expected EML attachment instruction, got %q", text)
	}
	attachment, err := parts.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	if attachment.FileName() != "original.eml" || attachment.Header.Get("Content-Transfer-Encoding") != "base64" {
		t.Fatal("expected a Base64 EML attachment")
	}
	encoded, err := io.ReadAll(attachment)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(encoded), "\r\n") {
		if len(line) > 76 {
			t.Fatal("Base64 line exceeds 76 columns")
		}
	}
	recovered, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, bytes.NewReader(encoded)))
	if err != nil || !bytes.Equal(raw, recovered) {
		t.Fatal("original message was not preserved byte-for-byte")
	}
	if _, err := parts.NextPart(); err != io.EOF {
		t.Fatalf("unexpected extra MIME part: %v", err)
	}
}

func TestForwardSubject(t *testing.T) {
	if subject := forwardSubject([]byte("malformed message")); subject != fallbackSubject {
		t.Fatalf("expected fallback: %q", subject)
	}
	raw := []byte("Subject: " + strings.Repeat("あ", 100) + "\r\n\r\n")
	encoded := forwardSubject(raw)
	got, err := (&mime.WordDecoder{}).DecodeHeader(encoded)
	if err != nil || got != "Fwd: "+strings.Repeat("あ", 80)+"…" {
		t.Fatalf("long subject was not safely truncated: %q (%v)", got, err)
	}
	if strings.ContainsAny(encoded, "\r\n") || len(encoded) >= 990 {
		t.Fatal("encoded subject is not header-safe")
	}
}

func TestValidAddress(t *testing.T) {
	for _, addr := range []string{"source@example.test", "source+tag@example.test", "a.b@example.test"} {
		if !validAddress(addr) {
			t.Fatalf("expected valid address %q", addr)
		}
	}
	for _, addr := range []string{
		"",
		"From: victim@example.test",
		"victim@example.test\r\nBcc: injected@example.test",
		"Name <victim@example.test>",
		"victim@example.test, other@example.test",
		"victim@example.test (comment)",
		"username",
	} {
		if validAddress(addr) {
			t.Fatalf("accepted unsafe or non-address value %q", addr)
		}
	}
}

type testTokenProvider struct {
	token string
	err   error
}

func (p testTokenProvider) AccessToken(context.Context) (string, error) {
	return p.token, p.err
}

func TestTokenAndErrorSanitization(t *testing.T) {
	cfg := Config{Email: "source@example.test", Destination: "target@example.test",
		IMAPAddr: "imap.example.test:993", SMTPAddr: "smtp.example.test:587"}
	const privateResponse = "private test payload"
	c, err := New(cfg, testTokenProvider{err: errors.New(privateResponse)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.token(t.Context())
	if err == nil || strings.Contains(err.Error(), privateResponse) {
		t.Fatal("token provider error was not sanitized")
	}
	err = safeError(t.Context(), "SMTP authentication", &textproto.Error{Code: 535, Msg: privateResponse})
	if err == nil || !strings.Contains(err.Error(), "535") || strings.Contains(err.Error(), privateResponse) {
		t.Fatal("remote response was not sanitized")
	}
	c, _ = New(cfg, testTokenProvider{token: "fake-token\x01invalid-field"}, nil)
	if _, err := c.token(t.Context()); err == nil {
		t.Fatal("accepted a token containing control delimiters")
	}
}

func TestSMTPAuthRequiresTLS(t *testing.T) {
	auth := &smtpXOAUTH2{xoauth2: xoauth2{user: "source@example.test", token: "fake-token"}, host: "smtp.example.test"}
	for _, info := range []smtp.ServerInfo{
		{Name: "smtp.example.test", Auth: []string{"XOAUTH2"}},
		{Name: "other.example.test", TLS: true, Auth: []string{"XOAUTH2"}},
		{Name: "smtp.example.test", TLS: true, Auth: []string{"PLAIN"}},
	} {
		if _, response, err := auth.Start(&info); response != nil || err == nil {
			t.Fatal("auth must not send credentials without the configured TLS peer and mechanism")
		}
	}
	mechanism, response, err := auth.Start(&smtp.ServerInfo{Name: "smtp.example.test", TLS: true, Auth: []string{"XOAUTH2"}})
	if err != nil || mechanism != "XOAUTH2" || string(response) != "user=source@example.test\x01auth=Bearer fake-token\x01\x01" {
		t.Fatal("incorrect XOAUTH2 exchange")
	}
	challengeResponse, err := auth.Next([]byte("private remote challenge"), true)
	if err != nil || challengeResponse == nil || len(challengeResponse) != 0 {
		t.Fatal("SASL error challenge should get an empty response")
	}
	if _, err := auth.Next([]byte("unexpected second challenge"), true); err == nil {
		t.Fatal("accepted repeated unexpected challenges")
	}
	if response, err := auth.Next(nil, false); response != nil || err == nil {
		t.Fatal("unexpected acceptance after a rejection challenge")
	}
	fresh := new(smtpXOAUTH2)
	if response, err := fresh.Next(nil, false); response != nil || err != nil {
		t.Fatal("final SMTP authentication result should not get another response")
	}
}
