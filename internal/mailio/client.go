// Package mailio reads an authorized mailbox and submits forwarded messages.
// Message content is held in memory only.
package mailio

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/textproto"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

var (
	ErrMessageGone        = errors.New("message no longer exists")
	ErrUIDValidityChanged = errors.New("mailbox UIDVALIDITY changed")
	ErrMessageTooLarge    = errors.New("message exceeds configured size limit")
)

type TokenProvider interface {
	AccessToken(context.Context) (string, error)
}

type Config struct {
	Email, Destination string
	IMAPAddr, SMTPAddr string
	MaxMessageBytes    int64
	Timeout            time.Duration
}

// Client is safe for use by multiple workers. Each operation uses a new
// connection and an independent deadline.
type Client struct {
	cfg      Config
	tokens   TokenProvider
	imapHost string
	smtpHost string
}

func New(cfg Config, tokens TokenProvider) (*Client, error) {
	if !validAddress(cfg.Email) {
		return nil, errors.New("invalid source email address")
	}
	if !validAddress(cfg.Destination) {
		return nil, errors.New("invalid destination email address")
	}
	if strings.EqualFold(cfg.Email, cfg.Destination) {
		return nil, errors.New("source and destination email addresses must differ")
	}
	if tokens == nil {
		return nil, errors.New("token provider is required")
	}
	imapHost, err := addressHost(cfg.IMAPAddr)
	if err != nil {
		return nil, errors.New("IMAP address must be a host and port")
	}
	smtpHost, err := addressHost(cfg.SMTPAddr)
	if err != nil {
		return nil, errors.New("SMTP address must be a host and port")
	}
	if cfg.MaxMessageBytes == 0 {
		cfg.MaxMessageBytes = 25 * 1024 * 1024
	}
	// The body buffer's length must be representable even on 32-bit systems.
	if cfg.MaxMessageBytes < 0 || cfg.MaxMessageBytes > 1<<31-2 {
		return nil, errors.New("invalid message size limit")
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 60 * time.Second
	}
	if cfg.Timeout < 0 {
		return nil, errors.New("invalid operation timeout")
	}
	return &Client{cfg: cfg, tokens: tokens, imapHost: imapHost, smtpHost: smtpHost}, nil
}

func validAddress(value string) bool {
	if len(value) == 0 || len(value) > 254 || strings.ContainsAny(value, "<>") {
		return false
	}
	// Use a plain, ASCII mailbox address in both SMTP envelope commands and
	// generated RFC 5322 headers, not a display name or an address list.
	for i := 0; i < len(value); i++ {
		if value[i] <= ' ' || value[i] >= 127 {
			return false
		}
	}
	addr, err := mail.ParseAddress(value)
	return err == nil && addr.Address == value && addr.Name == "" && strings.Contains(value, "@")
}

func addressHost(addr string) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" || strings.ContainsAny(host, "/\\@") {
		return "", errors.New("invalid address")
	}
	for i := 0; i < len(host); i++ {
		if host[i] <= ' ' || host[i] >= 127 {
			return "", errors.New("invalid host")
		}
	}
	p, err := strconv.ParseUint(port, 10, 16)
	if err != nil || p == 0 {
		return "", errors.New("invalid port")
	}
	return host, nil
}

func validMailbox(mailbox string) bool {
	if mailbox == "" || len(mailbox) > 4096 || !utf8.ValidString(mailbox) {
		return false
	}
	for _, r := range mailbox {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func tlsConfig(host string) *tls.Config {
	return &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
}

func (c *Client) token(ctx context.Context) (string, error) {
	token, err := c.tokens.AccessToken(ctx)
	if err != nil {
		// Provider or server errors may include OAuth credentials.
		return "", safeError(ctx, "obtain OAuth access token", nil)
	}
	if token == "" {
		return "", errors.New("empty OAuth access token")
	}
	for i := 0; i < len(token); i++ {
		if token[i] <= ' ' || token[i] >= 127 {
			return "", errors.New("invalid OAuth access token")
		}
	}
	return token, nil
}

// dial arranges to tear down the transport on cancellation even if an IMAP
// library command changes its individual read or write deadline.
func dial(ctx context.Context, addr string) (net.Conn, func(), error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	cleanup := func() {
		stop()
		_ = conn.Close()
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			cleanup()
			return nil, nil, err
		}
	}
	return conn, cleanup, nil
}

// Only locally defined operation names and safe status codes are returned. Do
// not retain remote response text, which may contain message data or secrets.
func safeError(ctx context.Context, operation string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var protocolError *textproto.Error
	if errors.As(err, &protocolError) && protocolError.Code >= 100 && protocolError.Code <= 599 {
		return fmt.Errorf("%s failed (SMTP %d)", operation, protocolError.Code)
	}
	var netError net.Error
	if errors.As(err, &netError) && netError.Timeout() {
		return fmt.Errorf("%s timed out", operation)
	}
	return fmt.Errorf("%s failed", operation)
}
