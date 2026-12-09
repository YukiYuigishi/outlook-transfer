package mailio

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/textproto"
	"testing"

	"github.com/stretchr/testify/require"
)

const privateDiagnosticMarker = "private-synthetic-marker"

func diagnosticFields(err error) map[string]any {
	fields := make(map[string]any)
	for _, attr := range DiagnosticAttrs(err) {
		fields[attr.Key] = attr.Value.Any()
	}
	return fields
}

func requireSafeDiagnostic(t *testing.T, err error, fields map[string]any) {
	t.Helper()
	require.Error(t, err)
	require.Equal(t, fields, diagnosticFields(err))
	require.NotContains(t, err.Error(), privateDiagnosticMarker)
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	logger.LogAttrs(t.Context(), slog.LevelWarn, "mail operation failed", DiagnosticAttrs(err)...)
	require.NotContains(t, logs.String(), privateDiagnosticMarker)
}

func TestDiagnosticAttrs(t *testing.T) {
	privateErr := errors.New(privateDiagnosticMarker)
	require.Equal(t, map[string]any{"reason": "unknown_error"}, diagnosticFields(privateErr))
	requireSafeDiagnostic(t, safeError(t.Context(), "SMTP authentication", &textproto.Error{
		Code: 535, Msg: privateDiagnosticMarker,
	}), map[string]any{"operation": "SMTP authentication", "reason": "smtp_rejected", "smtp_code": int64(535)})
	requireSafeDiagnostic(t, safeError(t.Context(), "IMAP TLS handshake", &tls.CertificateVerificationError{
		Err: privateErr,
	}), map[string]any{"operation": "IMAP TLS handshake", "reason": "tls_error", "detail": "certificate_verification"})
	requireSafeDiagnostic(t, safeError(t.Context(), "connect to IMAP", &net.OpError{
		Op: privateDiagnosticMarker, Err: privateErr,
	}), map[string]any{"operation": "connect to IMAP", "reason": "network_error"})
	requireSafeDiagnostic(t, safeError(t.Context(), "IMAP UID body fetch", context.DeadlineExceeded), map[string]any{
		"operation": "IMAP UID body fetch", "reason": "timeout",
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := safeError(ctx, "IMAP UID body fetch", privateErr)
	require.ErrorIs(t, err, context.Canceled)
	requireSafeDiagnostic(t, err, map[string]any{"operation": "IMAP UID body fetch", "reason": "canceled"})
	for _, sentinel := range []struct {
		err    error
		reason string
	}{
		{ErrMessageGone, "message_gone"},
		{ErrUIDValidityChanged, "uid_validity_changed"},
		{ErrMessageTooLarge, "message_too_large"},
	} {
		wrapped := fmt.Errorf("%s: %w", privateDiagnosticMarker, sentinel.err)
		require.Equal(t, map[string]any{"reason": sentinel.reason}, diagnosticFields(wrapped))
		require.ErrorIs(t, imapError(t.Context(), "fetch", wrapped), sentinel.err)
	}
	var nilSMTP *textproto.Error
	var nilTLS *tls.CertificateVerificationError
	for _, err := range []error{nilSMTP, nilTLS} {
		require.Equal(t, map[string]any{"reason": "unknown_error"}, diagnosticFields(err))
	}
	// Provider diagnostics must not expose the provider's original error.
	c := &Client{tokens: testTokenProvider{err: privateErr}}
	_, err = c.token(t.Context())
	requireSafeDiagnostic(t, err, map[string]any{
		"operation": "obtain OAuth access token", "reason": "oauth_error", "detail": "token_provider_error",
	})
}

func TestIMAPSizeDiagnostic(t *testing.T) {
	s := scriptedSession(t, func(r *bufio.Reader, w io.Writer) error {
		tag, err := expectCommand(r, "UID FETCH 12 (UID RFC822.SIZE)")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "* 1 FETCH (UID 12 FLAGS ())\r\n%s OK %s\r\n", tag, privateDiagnosticMarker)
		return err
	})
	_, err := s.fetchSize(12)
	err = imapError(t.Context(), "IMAP UID size fetch", err)
	requireSafeDiagnostic(t, err, map[string]any{
		"operation": "IMAP UID size fetch", "reason": "invalid_response", "detail": "missing_message_size",
	})
}

func TestIMAPBodyDiagnostics(t *testing.T) {
	for _, tt := range []struct {
		name, response, status, reason, detail string
		fields                                 map[string]any
	}{
		{
			name:     "unsupported attribute",
			response: "* 1 FETCH (UID 12 " + privateDiagnosticMarker + " 1)\r\n",
			status:   "OK",
			reason:   "invalid_response",
			detail:   "unsupported_fetch_attribute",
		},
		{
			name:     "body size mismatch",
			response: fmt.Sprintf("* 1 FETCH (UID 12 BODY[] {%d}\r\n%s)\r\n", len(privateDiagnosticMarker), privateDiagnosticMarker),
			status:   "OK",
			reason:   "invalid_response",
			detail:   "body_size_mismatch",
			fields:   map[string]any{"expected_bytes": int64(3), "actual_bytes": int64(len(privateDiagnosticMarker))},
		},
		{
			name:     "missing body",
			response: "* 1 FETCH (UID 12 FLAGS ())\r\n",
			status:   "OK",
			reason:   "invalid_response",
			detail:   "missing_body_response",
		},
		{
			name:   "tagged rejection",
			status: "NO",
			reason: "command_rejected",
			detail: "tagged_no",
		},
		{
			name:     "truncated literal",
			response: fmt.Sprintf("* 1 FETCH (UID 12 BODY[] {%d}\r\n%s", len(privateDiagnosticMarker)+1, privateDiagnosticMarker),
			reason:   "unexpected_eof",
			detail:   "literal_read_failed",
			fields:   map[string]any{"expected_bytes": int64(len(privateDiagnosticMarker) + 1), "actual_bytes": int64(len(privateDiagnosticMarker))},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := scriptedSession(t, func(r *bufio.Reader, w io.Writer) error {
				tag, err := expectCommand(r, "UID FETCH 12 (UID BODY.PEEK[])")
				if err != nil {
					return err
				}
				response := tt.response
				if tt.status != "" {
					response += tag + " " + tt.status + " " + privateDiagnosticMarker + "\r\n"
				}
				_, err = io.WriteString(w, response)
				return err
			})
			raw, err := s.fetchBody(12, 3, 1024)
			require.Nil(t, raw)
			fields := map[string]any{"operation": "IMAP UID body fetch", "reason": tt.reason, "detail": tt.detail}
			for key, value := range tt.fields {
				fields[key] = value
			}
			requireSafeDiagnostic(t, imapError(t.Context(), "IMAP UID body fetch", err), fields)
		})
	}
}
