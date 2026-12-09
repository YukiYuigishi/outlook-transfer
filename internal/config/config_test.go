package config

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func env(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestDefaults(t *testing.T) {
	c, err := parse(env(map[string]string{
		"CLIENT_ID":          "test-client",
		"FORWARD_FROM_EMAIL": "source@example.test",
		"FORWARD_TO_EMAIL":   "destination@example.test",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ValidateServe(); err != nil {
		t.Fatal(err)
	}
	if !c.OnlyNew || c.Mailbox != "INBOX" || c.BatchSize != 200 || c.JobTimeout != 3*time.Minute || c.LogLevel != slog.LevelInfo {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}

func TestConfigurationValidation(t *testing.T) {
	for _, test := range []struct {
		key, value string
		wantError  string
	}{
		{"FORWARD_TO_EMAIL", "SOURCE@EXAMPLE.TEST", "must differ"},
		{"FORWARD_TO_EMAIL", "Name <other@example.test>", "plain email address"},
		{"IMAP_ADDR", "other.example.test:993", "Microsoft IMAP"},
		{"SMTP_ADDR", "smtp.office365.com:25", "Microsoft SMTP"},
		{"TOKEN_FILE", "data/transfer.sqlite3", "different files"},
		{"INITIAL_SYNC", "unknown", "all or new"},
		{"IMAP_SCAN_BATCH", "0", "IMAP_SCAN_BATCH"},
		{"IO_TIMEOUT", "invalid", "IO_TIMEOUT"},
		{"JOB_TIMEOUT", "1s", "JOB_TIMEOUT"},
		{"LOG_LEVEL", "verbose", "LOG_LEVEL"},
	} {
		t.Run(test.key+"/"+test.value, func(t *testing.T) {
			values := map[string]string{
				"CLIENT_ID":          "test-client",
				"FORWARD_FROM_EMAIL": "source@example.test",
				"FORWARD_TO_EMAIL":   "destination@example.test",
				test.key:             test.value,
			}
			c, err := parse(env(values))
			if err == nil {
				err = c.ValidateServe()
			}
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("error = %v, want %q", err, test.wantError)
			}
		})
	}
}

func TestInitialSync(t *testing.T) {
	for _, test := range []struct {
		value   string
		onlyNew bool
	}{
		{"", true},
		{"new", true},
		{"all", false},
	} {
		t.Run(test.value, func(t *testing.T) {
			c, err := parse(env(map[string]string{"INITIAL_SYNC": test.value}))
			if err != nil || c.OnlyNew != test.onlyNew {
				t.Fatalf("OnlyNew=%v, want %v, err=%v", c.OnlyNew, test.onlyNew, err)
			}
		})
	}
}

func TestLogLevel(t *testing.T) {
	for input, expected := range map[string]slog.Level{
		"": slog.LevelInfo, "DEBUG": slog.LevelDebug, "info": slog.LevelInfo,
		"warn": slog.LevelWarn, "error": slog.LevelError,
	} {
		t.Run(input, func(t *testing.T) {
			cfg, err := parse(env(map[string]string{"LOG_LEVEL": input}))
			require.NoError(t, err)
			require.Equal(t, expected, cfg.LogLevel)
		})
	}
}

func TestReadEnv(t *testing.T) {
	values, err := readEnv(strings.NewReader("# local configuration\nCLIENT_ID=example\nFORWARD_FROM_EMAIL='user@example.test'\nFORWARD_TO_EMAIL=\"to@example.test\"\nLITERAL=$(not-executed)\n"))
	if err != nil {
		t.Fatal(err)
	}
	if values["CLIENT_ID"] != "example" || values["FORWARD_FROM_EMAIL"] != "user@example.test" || values["FORWARD_TO_EMAIL"] != "to@example.test" || values["LITERAL"] != "$(not-executed)" {
		t.Fatalf("incorrect env parsing: %+v", values)
	}
	_, err = readEnv(strings.NewReader("12=secret-value\n"))
	if err == nil || strings.Contains(err.Error(), "secret-value") {
		t.Fatalf("expected sanitized configuration error, got %v", err)
	}
}
