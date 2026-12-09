package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
	"github.com/yukiyuigishi/outlook-transfer/internal/mailio"
)

type rejectedTokenProvider struct{ err error }

func (p rejectedTokenProvider) AccessToken(context.Context) (string, error) { return "", p.err }

func TestStructuredWorkerLogs(t *testing.T) {
	const privateMarker = "SYNTHETIC-PRIVATE-LOG-MARKER"
	privateErr := errors.New(privateMarker)
	cfg := testConfig(t)
	// A classified diagnostic from mailio, without making a network connection.
	client, err := mailio.New(mailio.Config{Email: cfg.SourceEmail, Destination: cfg.DestinationEmail,
		IMAPAddr: "imap.example.invalid:993", SMTPAddr: "smtp.example.invalid:587"}, rejectedTokenProvider{err: privateErr}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	_, tokenErr := client.Fetch(t.Context(), cfg.Mailbox, mailio.Ref{UIDValidity: 4, UID: 1})
	require.Error(t, tokenErr)

	var logs bytes.Buffer
	scanErr := privateErr
	sends := 0
	s, err := Open(t.Context(), cfg, fakeMail{
		discover: func(cursor mailio.Cursor, limit uint32, onlyNew bool) (mailio.ScanResult, error) {
			if scanErr != nil {
				return mailio.ScanResult{}, scanErr
			}
			return discoverSnapshot(4, 3, 1, 2, 3)(cursor, limit, onlyNew)
		},
		fetch: func(ref mailio.Ref) ([]byte, error) {
			switch ref.UID {
			case 1:
				return nil, tokenErr
			case 2:
				return nil, mailio.ErrMessageGone
			default:
				return []byte(privateMarker), nil
			}
		},
		forward: func(raw []byte, _ string) error {
			sends++
			if sends == 1 {
				return fmt.Errorf("remote error echoed content: %s", raw)
			}
			return nil
		},
	}, slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	scan := &scanWorker{service: s}
	scanJob := &river.Job[scanArgs]{JobRow: &rivertype.JobRow{ID: 11, Attempt: 1, MaxAttempts: 5}}
	require.EqualError(t, scan.Work(t.Context(), scanJob), "mailbox scan failed")
	scanErr = nil
	scanJob.Attempt++
	require.NoError(t, scan.Work(t.Context(), scanJob))

	worker := &forwardWorker{service: s}
	job := func(id int64, uid uint32) *river.Job[forwardArgs] {
		return &river.Job[forwardArgs]{JobRow: &rivertype.JobRow{ID: id, Attempt: 1, MaxAttempts: 2}, Args: forwardArgs{UIDValidity: 4, UID: uid}}
	}
	failed := job(22, 1)
	require.EqualError(t, worker.Work(t.Context(), failed), "message fetch failed")
	failed.Attempt++
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, worker.failAttempt(cancelled, failed, mailio.Ref{UIDValidity: 4, UID: 1},
		"fetch", "fetch_failed", "message fetch failed", cancelled.Err()), context.Canceled)
	require.EqualError(t, worker.Work(t.Context(), failed), "message fetch failed")
	require.NoError(t, worker.Work(t.Context(), job(23, 2)))
	forwarded := job(24, 3)
	require.EqualError(t, worker.Work(t.Context(), forwarded), "SMTP submission failed")
	forwarded.Attempt++
	require.NoError(t, worker.Work(t.Context(), forwarded))
	checkStatus(t, cfg, Status{UIDValidity: 4, LastUID: 3, Failed: 1, Skipped: 1, Forwarded: 1})

	require.NotContains(t, logs.String(), privateMarker)
	require.NotContains(t, logs.String(), cfg.SourceEmail)
	require.NotContains(t, logs.String(), cfg.DestinationEmail)
	type entry struct {
		Message     string `json:"msg"`
		Level       string `json:"level"`
		JobKind     string `json:"job_kind"`
		JobID       int64  `json:"job_id"`
		Attempt     int    `json:"attempt"`
		MaxAttempts int    `json:"max_attempts"`
		UIDValidity uint32 `json:"uid_validity"`
		LastUID     uint32 `json:"last_uid"`
		UID         uint32 `json:"uid"`
		Queued      int    `json:"queued"`
		Phase       string `json:"phase"`
		Outcome     string `json:"outcome"`
		Operation   string `json:"operation"`
		Reason      string `json:"reason"`
		Detail      string `json:"detail"`
	}
	var got []entry
	dec := json.NewDecoder(&logs)
	for {
		var e entry
		err := dec.Decode(&e)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		switch e.Message {
		case "mailbox scan failed", "mailbox scan completed", "mail forwarding attempt failed", "message skipped", "message forwarded":
			got = append(got, e)
		}
	}
	require.Equal(t, []entry{
		{Message: "mailbox scan failed", Level: "WARN", JobKind: "scan_mailbox", JobID: 11, Attempt: 1, MaxAttempts: 5,
			Phase: "discover", Outcome: "retry", Reason: "unknown_error"},
		{Message: "mailbox scan completed", Level: "INFO", JobKind: "scan_mailbox", JobID: 11, Attempt: 2, MaxAttempts: 5,
			UIDValidity: 4, LastUID: 3, Queued: 3, Outcome: "completed"},
		{Message: "mail forwarding attempt failed", Level: "WARN", JobKind: "forward_mail", JobID: 22, Attempt: 1, MaxAttempts: 2,
			UIDValidity: 4, UID: 1, Phase: "fetch", Outcome: "retry", Operation: "obtain OAuth access token", Reason: "oauth_error", Detail: "token_provider_error"},
		{Message: "mail forwarding attempt failed", Level: "DEBUG", JobKind: "forward_mail", JobID: 22, Attempt: 2, MaxAttempts: 2,
			UIDValidity: 4, UID: 1, Phase: "fetch", Outcome: "interrupted", Reason: "canceled"},
		{Message: "mail forwarding attempt failed", Level: "ERROR", JobKind: "forward_mail", JobID: 22, Attempt: 2, MaxAttempts: 2,
			UIDValidity: 4, UID: 1, Phase: "fetch", Outcome: "failed", Operation: "obtain OAuth access token", Reason: "oauth_error", Detail: "token_provider_error"},
		{Message: "message skipped", Level: "INFO", JobKind: "forward_mail", JobID: 23, Attempt: 1, MaxAttempts: 2,
			UIDValidity: 4, UID: 2, Outcome: "skipped", Reason: "message_gone"},
		{Message: "mail forwarding attempt failed", Level: "WARN", JobKind: "forward_mail", JobID: 24, Attempt: 1, MaxAttempts: 2,
			UIDValidity: 4, UID: 3, Phase: "smtp", Outcome: "retry", Reason: "unknown_error"},
		{Message: "message forwarded", Level: "INFO", JobKind: "forward_mail", JobID: 24, Attempt: 2, MaxAttempts: 2,
			UIDValidity: 4, UID: 3, Outcome: "forwarded"},
	}, got)
}
