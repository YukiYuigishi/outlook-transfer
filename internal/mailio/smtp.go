package mailio

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strings"
	"time"
	"unicode"
)

const fallbackSubject = "Forwarded Outlook message"

// Parse only a bounded prefix for the optional subject. The original message
// is attached unchanged even when its headers cannot be parsed.
func forwardSubject(raw []byte) string {
	message, err := mail.ReadMessage(io.LimitReader(bytes.NewReader(raw), 64*1024))
	if err != nil {
		return fallbackSubject
	}
	subject, err := (&mime.WordDecoder{}).DecodeHeader(message.Header.Get("Subject"))
	if err != nil {
		return fallbackSubject
	}
	subject = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsControl(r) || !unicode.IsGraphic(r) {
			return ' '
		}
		return r
	}, subject)
	subject = strings.Join(strings.Fields(subject), " ")
	if subject == "" {
		return fallbackSubject
	}
	runes := []rune(subject)
	if len(runes) > 80 {
		subject = string(runes[:80]) + "…"
	}
	return mime.BEncoding.Encode("UTF-8", "Fwd: "+subject)
}

func messageID(deliveryID string) string {
	return fmt.Sprintf("<%x@outlook-transfer.invalid>", sha256.Sum256([]byte(deliveryID)))
}

// MIME requires lines of Base64 text no longer than 76 characters. Encoding
// 57-byte chunks avoids allocating a second, Base64-expanded message buffer.
func writeBase64Lines(w io.Writer, raw []byte) error {
	var encoded [76]byte
	for len(raw) > 0 {
		n := min(len(raw), 57)
		size := base64.StdEncoding.EncodedLen(n)
		base64.StdEncoding.Encode(encoded[:size], raw[:n])
		if written, err := w.Write(encoded[:size]); err != nil {
			return err
		} else if written != size {
			return io.ErrShortWrite
		}
		if _, err := io.WriteString(w, "\r\n"); err != nil {
			return err
		}
		raw = raw[n:]
	}
	return nil
}

// writeForward writes a new message addressed only to the configured
// recipient. The original is a byte-preserving EML attachment instead of
// re-sending its original, potentially unauthenticated sender headers.
func writeForward(w io.Writer, cfg Config, raw []byte, deliveryID string, now time.Time) error {
	if !validAddress(cfg.Email) || !validAddress(cfg.Destination) || strings.TrimSpace(deliveryID) == "" {
		return errors.New("invalid forwarding envelope or delivery identifier")
	}
	body := multipart.NewWriter(w)
	if _, err := fmt.Fprintf(w,
		"From: <%s>\r\nTo: <%s>\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: %s\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed;\r\n boundary=\"%s\"\r\n\r\n",
		cfg.Email, cfg.Destination, forwardSubject(raw), now.UTC().Format(time.RFC1123Z), messageID(deliveryID), body.Boundary()); err != nil {
		return err
	}

	part, err := body.CreatePart(textproto.MIMEHeader{
		"Content-Type":              {"text/plain; charset=us-ascii"},
		"Content-Transfer-Encoding": {"7bit"},
	})
	if err != nil {
		return err
	}
	if _, err := io.WriteString(part, "The original email is attached as original.eml.\r\n"); err != nil {
		return err
	}
	attachment, err := body.CreatePart(textproto.MIMEHeader{
		"Content-Type":              {"application/octet-stream; name=original.eml"},
		"Content-Disposition":       {"attachment; filename=original.eml"},
		"Content-Transfer-Encoding": {"base64"},
	})
	if err != nil {
		return err
	}
	if err := writeBase64Lines(attachment, raw); err != nil {
		return err
	}
	return body.Close()
}

// Forward authenticates via delegated OAuth after a verified STARTTLS
// connection. It streams the forwarding MIME message directly into SMTP DATA.
func (c *Client) Forward(ctx context.Context, raw []byte, deliveryID string) error {
	if int64(len(raw)) > c.cfg.MaxMessageBytes {
		return ErrMessageTooLarge
	}
	if strings.TrimSpace(deliveryID) == "" {
		return operationFailure("SMTP submission", "invalid_input", "missing_delivery_identifier")
	}
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	logger := c.logger.With("mail_operation", "forward", "source_bytes", len(raw))
	logger.DebugContext(ctx, "SMTP OAuth token request started")
	token, err := c.token(ctx)
	if err != nil {
		return err
	}
	logger.DebugContext(ctx, "SMTP OAuth token request completed")
	logger.DebugContext(ctx, "SMTP connection started")
	conn, cleanup, err := dial(ctx, c.cfg.SMTPAddr)
	if err != nil {
		return safeError(ctx, "connect to SMTP", err)
	}
	defer cleanup()
	logger.DebugContext(ctx, "SMTP connection established")

	logger.DebugContext(ctx, "SMTP greeting started")
	client, err := smtp.NewClient(conn, c.smtpHost)
	if err != nil {
		return safeError(ctx, "SMTP greeting", err)
	}
	defer client.Close()
	logger.DebugContext(ctx, "SMTP greeting completed")
	logger.DebugContext(ctx, "SMTP TLS handshake started")
	if ok, _ := client.Extension("STARTTLS"); !ok {
		return operationFailure("SMTP TLS handshake", "tls_error", "starttls_unavailable")
	}
	if err := client.StartTLS(tlsConfig(c.smtpHost)); err != nil {
		return safeError(ctx, "SMTP TLS handshake", err)
	}
	state, ok := client.TLSConnectionState()
	if !ok || !state.HandshakeComplete || len(state.VerifiedChains) == 0 {
		return operationFailure("SMTP TLS handshake", "tls_error", "peer_not_verified")
	}
	logger.DebugContext(ctx, "SMTP TLS handshake completed")
	auth := &smtpXOAUTH2{xoauth2: xoauth2{user: c.cfg.Email, token: token}, host: c.smtpHost}
	logger.DebugContext(ctx, "SMTP authentication started")
	if err := client.Auth(auth); err != nil {
		return safeError(ctx, "SMTP authentication", err)
	}
	logger.DebugContext(ctx, "SMTP authentication completed")
	logger.DebugContext(ctx, "SMTP MAIL FROM started")
	if err := client.Mail(c.cfg.Email); err != nil {
		return safeError(ctx, "SMTP MAIL FROM", err)
	}
	logger.DebugContext(ctx, "SMTP MAIL FROM accepted")
	logger.DebugContext(ctx, "SMTP RCPT TO started")
	if err := client.Rcpt(c.cfg.Destination); err != nil {
		return safeError(ctx, "SMTP RCPT TO", err)
	}
	logger.DebugContext(ctx, "SMTP RCPT TO accepted")
	logger.DebugContext(ctx, "SMTP DATA started")
	data, err := client.Data()
	if err != nil {
		return safeError(ctx, "SMTP DATA", err)
	}
	if err := writeForward(data, c.cfg, raw, deliveryID, time.Now()); err != nil {
		// Do not terminate SMTP DATA on write failure: closing data could
		// submit an incomplete message. Close the connection instead.
		return safeError(ctx, "write forwarded message", err)
	}
	if err := data.Close(); err != nil {
		return safeError(ctx, "submit forwarded message", err)
	}
	logger.DebugContext(ctx, "SMTP submission accepted")
	// A successful DATA response is the acceptance point. Errors during
	// subsequent QUIT must not cause the message to be submitted again.
	// Keep the optional polite shutdown brief so a stuck peer cannot delay
	// recording an already accepted delivery until the job's deadline.
	_ = conn.SetDeadline(time.Now().Add(250 * time.Millisecond))
	_ = client.Quit()
	return nil
}
