package mailio

import (
	"context"
	"net/smtp"
	"strings"
	"time"
)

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
