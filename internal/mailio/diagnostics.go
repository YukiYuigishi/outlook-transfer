package mailio

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/textproto"
	"reflect"
)

// diagnosticError holds only locally defined diagnostic labels and numeric
// metadata. Never retain an arbitrary underlying error: protocol responses
// and token-provider errors can contain private message data or credentials.
type diagnosticError struct {
	operation string
	reason    string
	detail    string
	smtpCode  int
	sizes     *sizeComparison
	cause     error // only a locally defined sentinel or a context sentinel
}

type sizeComparison struct{ expected, actual int64 }

func (e *diagnosticError) Error() string {
	message := e.reason
	if e.operation != "" {
		message = e.operation + " failed"
	}
	if e.smtpCode != 0 {
		return fmt.Sprintf("%s (SMTP %d)", message, e.smtpCode)
	}
	if e.detail != "" {
		message += " (" + e.detail + ")"
	}
	return message
}

func (e *diagnosticError) Unwrap() error { return e.cause }

func failure(reason, detail string) *diagnosticError {
	return &diagnosticError{reason: reason, detail: detail}
}

func operationFailure(operation, reason, detail string) *diagnosticError {
	return &diagnosticError{operation: operation, reason: reason, detail: detail}
}

func invalidResponse(detail string) *diagnosticError {
	return &diagnosticError{reason: "invalid_response", detail: detail, cause: errIMAPResponse}
}

func sizeMismatch(detail string, expected, actual int64) *diagnosticError {
	err := invalidResponse(detail)
	err.sizes = &sizeComparison{expected, actual}
	return err
}

// A typed nil error may have an Unwrap or Timeout method that dereferences
// its receiver. Don't call such methods merely to construct a diagnostic.
func nilError(err error) bool {
	if err == nil {
		return true
	}
	value := reflect.ValueOf(err)
	return value.Kind() == reflect.Pointer && value.IsNil()
}

// classifyError extracts safe information without ever copying err.Error().
func classifyError(err error) *diagnosticError {
	if nilError(err) {
		return failure("unknown_error", "")
	}
	var diagnostic *diagnosticError
	if errors.As(err, &diagnostic) && diagnostic != nil {
		copy := *diagnostic
		return &copy
	}
	for _, known := range []struct {
		sentinel error
		reason   string
	}{
		{ErrMessageGone, "message_gone"},
		{ErrUIDValidityChanged, "uid_validity_changed"},
		{ErrMessageTooLarge, "message_too_large"},
		{context.Canceled, "canceled"},
		{context.DeadlineExceeded, "timeout"},
		{errIMAPResponse, "invalid_response"},
	} {
		if errors.Is(err, known.sentinel) {
			return &diagnosticError{reason: known.reason, cause: known.sentinel}
		}
	}
	var protocolError *textproto.Error
	if errors.As(err, &protocolError) && protocolError != nil && protocolError.Code >= 100 && protocolError.Code <= 599 {
		return &diagnosticError{reason: "smtp_rejected", smtpCode: protocolError.Code}
	}
	var certificateError *tls.CertificateVerificationError
	if errors.As(err, &certificateError) && certificateError != nil {
		return failure("tls_error", "certificate_verification")
	}
	var netError net.Error
	if errors.As(err, &netError) && netError.Timeout() {
		return failure("timeout", "")
	}
	switch {
	case errors.Is(err, io.ErrUnexpectedEOF):
		return failure("unexpected_eof", "")
	case errors.Is(err, io.EOF), errors.Is(err, net.ErrClosed):
		return failure("connection_closed", "")
	case errors.Is(err, io.ErrShortWrite):
		return failure("network_error", "short_write")
	case netError != nil:
		return failure("network_error", "")
	default:
		return failure("unknown_error", "")
	}
}

// Only locally defined operation names and safe status codes are returned.
// Do not retain remote text, which may contain message data or secrets.
func safeError(ctx context.Context, operation string, err error) error {
	if ctx.Err() != nil {
		diagnostic := classifyError(ctx.Err())
		diagnostic.operation = operation
		return diagnostic
	}
	diagnostic := classifyError(err)
	diagnostic.operation = operation
	if diagnostic.reason == "unknown_error" {
		switch operation {
		case "IMAP TLS handshake", "SMTP TLS handshake":
			diagnostic.reason = "tls_error"
		case "connect to IMAP", "connect to SMTP":
			diagnostic.reason = "network_error"
		default:
			diagnostic.reason = "operation_failed"
		}
	}
	return diagnostic
}

// DiagnosticAttrs provides a safe set of fields for an explicit slog.Logger.
// Unknown errors receive only a fixed reason, and no arbitrary error message
// is included. Callers should use this instead of passing raw errors to slog.
func DiagnosticAttrs(err error) []slog.Attr {
	diagnostic := classifyError(err)
	attrs := []slog.Attr{slog.String("reason", diagnostic.reason)}
	if diagnostic.operation != "" {
		attrs = append(attrs, slog.String("operation", diagnostic.operation))
	}
	if diagnostic.detail != "" {
		attrs = append(attrs, slog.String("detail", diagnostic.detail))
	}
	if diagnostic.smtpCode != 0 {
		attrs = append(attrs, slog.Int("smtp_code", diagnostic.smtpCode))
	}
	if diagnostic.sizes != nil {
		attrs = append(attrs, slog.Int64("expected_bytes", diagnostic.sizes.expected), slog.Int64("actual_bytes", diagnostic.sizes.actual))
	}
	return attrs
}
