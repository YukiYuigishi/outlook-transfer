// Package config loads the explicit account and forwarding settings.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/mail"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	ClientID         string
	SourceEmail      string
	DestinationEmail string
	Tenant           string
	RedirectURI      string
	TokenFile        string
	DBPath           string
	Mailbox          string
	IMAPAddr         string
	SMTPAddr         string
	PollInterval     time.Duration
	IOTimeout        time.Duration
	JobTimeout       time.Duration
	BatchSize        uint32
	MaxMessageBytes  int64
	OnlyNew          bool
	LogLevel         slog.Level
}

// Load accepts an optional .env file. Explicit process environment settings take precedence.
func Load() (Config, error) {
	values := map[string]string{}
	f, err := os.Open(".env")
	if err == nil {
		defer f.Close()
		values, err = readEnv(f)
		if err != nil {
			return Config{}, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return Config{}, errors.New("could not open .env")
	}
	return parse(func(key string) string {
		if v, ok := os.LookupEnv(key); ok {
			return v
		}
		return values[key]
	})
}

// readEnv handles simple KEY=VALUE files without executing or expanding shell code.
func readEnv(r io.Reader) (map[string]string, error) {
	values := map[string]string{}
	scanner := bufio.NewScanner(r)
	for lineNumber := 1; scanner.Scan(); lineNumber++ {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if !ok || !validEnvKey(key) {
			return nil, fmt.Errorf("invalid .env assignment at line %d", lineNumber)
		}
		if strings.HasPrefix(val, `"`) {
			decoded, err := strconv.Unquote(val)
			if err != nil {
				return nil, fmt.Errorf("invalid .env value at line %d", lineNumber)
			}
			val = decoded
		} else if strings.HasPrefix(val, "'") {
			if len(val) < 2 || !strings.HasSuffix(val, "'") {
				return nil, fmt.Errorf("invalid .env value at line %d", lineNumber)
			}
			val = val[1 : len(val)-1]
		}
		values[key] = val
	}
	if scanner.Err() != nil {
		return nil, errors.New("could not read .env")
	}
	return values, nil
}

func validEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i, r := range key {
		if !(r == '_' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || i > 0 && r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

func parse(getenv func(string) string) (Config, error) {
	value := func(key, fallback string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return fallback
	}
	config := Config{
		ClientID:         value("CLIENT_ID", ""),
		SourceEmail:      value("FORWARD_FROM_EMAIL", ""),
		DestinationEmail: value("FORWARD_TO_EMAIL", ""),
		Tenant:           value("MS_TENANT", "common"),
		RedirectURI:      value("OAUTH_REDIRECT_URI", "http://127.0.0.1:51234"),
		TokenFile:        value("TOKEN_FILE", "data/token.json"),
		DBPath:           value("DB_PATH", "data/transfer.sqlite3"),
		Mailbox:          value("IMAP_MAILBOX", "INBOX"),
		IMAPAddr:         value("IMAP_ADDR", "outlook.office365.com:993"),
		SMTPAddr:         value("SMTP_ADDR", "smtp.office365.com:587"),
	}
	var err error
	config.PollInterval, err = duration(value("POLL_INTERVAL", "1m"), "POLL_INTERVAL", time.Second, 24*time.Hour)
	if err != nil {
		return Config{}, err
	}
	config.IOTimeout, err = duration(value("IO_TIMEOUT", "1m"), "IO_TIMEOUT", time.Second, 15*time.Minute)
	if err != nil {
		return Config{}, err
	}
	// A forwarding job can perform both an IMAP fetch and SMTP submission.
	config.JobTimeout, err = duration(value("JOB_TIMEOUT", (3*config.IOTimeout).String()), "JOB_TIMEOUT", 2*config.IOTimeout, time.Hour)
	if err != nil {
		return Config{}, err
	}
	batch, err := integer(value("IMAP_SCAN_BATCH", "200"), "IMAP_SCAN_BATCH", 1, 10000)
	if err != nil {
		return Config{}, err
	}
	config.BatchSize = uint32(batch)
	config.MaxMessageBytes, err = integer(value("MAX_MESSAGE_BYTES", "20971520"), "MAX_MESSAGE_BYTES", 1, 100*1024*1024)
	if err != nil {
		return Config{}, err
	}
	switch value("INITIAL_SYNC", "new") {
	case "new":
		config.OnlyNew = true
	case "all":
	default:
		return Config{}, errors.New("INITIAL_SYNC must be all or new")
	}
	switch strings.ToLower(value("LOG_LEVEL", "info")) {
	case "debug":
		config.LogLevel = slog.LevelDebug
	case "info":
		config.LogLevel = slog.LevelInfo
	case "warn":
		config.LogLevel = slog.LevelWarn
	case "error":
		config.LogLevel = slog.LevelError
	default:
		return Config{}, errors.New("LOG_LEVEL must be debug, info, warn, or error")
	}
	return config, nil
}

func duration(input, key string, min, max time.Duration) (time.Duration, error) {
	d, err := time.ParseDuration(input)
	if err != nil || d < min || d > max {
		return 0, fmt.Errorf("%s must be a duration between %s and %s", key, min, max)
	}
	return d, nil
}

func integer(input, key string, min, max int64) (int64, error) {
	n, err := strconv.ParseInt(input, 10, 64)
	if err != nil || n < min || n > max {
		return 0, fmt.Errorf("%s must be an integer between %d and %d", key, min, max)
	}
	return n, nil
}

func validAddress(value string) bool {
	if value == "" || strings.ContainsAny(value, "\r\n\x00") {
		return false
	}
	addr, err := mail.ParseAddress(value)
	return err == nil && addr.Address == value && strings.Contains(value, "@")
}

func (c Config) ValidateLogin() error {
	if c.ClientID == "" {
		return errors.New("CLIENT_ID is required (use an authorized Microsoft application registration)")
	}
	if !validAddress(c.SourceEmail) {
		return errors.New("FORWARD_FROM_EMAIL must be a plain email address")
	}
	return c.validatePaths()
}

func (c Config) ValidateServe() error {
	if err := c.ValidateLogin(); err != nil {
		return err
	}
	if !validAddress(c.DestinationEmail) {
		return errors.New("FORWARD_TO_EMAIL must be a plain email address")
	}
	if strings.EqualFold(c.SourceEmail, c.DestinationEmail) {
		return errors.New("FORWARD_TO_EMAIL must differ from FORWARD_FROM_EMAIL")
	}
	if strings.ContainsAny(c.Mailbox, "\r\n\x00") {
		return errors.New("invalid IMAP_MAILBOX")
	}
	// Access tokens are for Microsoft Exchange Online, not arbitrary mail servers.
	switch strings.ToLower(c.IMAPAddr) {
	case "outlook.office365.com:993", "imap-mail.outlook.com:993":
	default:
		return errors.New("IMAP_ADDR must be a supported Microsoft IMAP TLS endpoint")
	}
	switch strings.ToLower(c.SMTPAddr) {
	case "smtp.office365.com:587", "smtp-mail.outlook.com:587":
	default:
		return errors.New("SMTP_ADDR must be a supported Microsoft SMTP submission endpoint")
	}
	return nil
}

func (c Config) validatePaths() error {
	token, err := filepath.Abs(c.TokenFile)
	if err != nil {
		return errors.New("invalid TOKEN_FILE")
	}
	database, err := filepath.Abs(c.DBPath)
	if err != nil {
		return errors.New("invalid DB_PATH")
	}
	if token == database {
		return errors.New("TOKEN_FILE and DB_PATH must be different files")
	}
	return nil
}
