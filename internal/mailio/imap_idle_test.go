package mailio

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func expectIdleDisconnect(r *bufio.Reader) error {
	if _, err := r.ReadByte(); err == nil {
		return errors.New("expected IDLE connection to close without additional commands")
	}
	return nil
}

func TestIdleWire(t *testing.T) {
	s := scriptedSession(t, func(r *bufio.Reader, w io.Writer) error {
		capTag, err := expectCommand(r, "CAPABILITY")
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "* CAPABILITY IMAP4rev1 iDlE\r\n%s OK capabilities\r\n", capTag); err != nil {
			return err
		}
		if err := expectExamine(r, w); err != nil {
			return err
		}
		tag, err := expectCommand(r, "IDLE")
		if err != nil {
			return err
		}
		// Untagged updates may precede the continuation.
		if _, err := io.WriteString(w, "* 2 EXPUNGE\r\n* 2 EXISTS\r\n+ idling\r\n"); err != nil {
			return err
		}
		if _, err := io.WriteString(w, "* 3 EXISTS\r\n* 0 RECENT\r\n* 1 FETCH (UID 12 FLAGS (\\Seen))\r\n* 1 EXPUNGE\r\n* OK [UIDNEXT 16] next\r\n* 2 EXI"); err != nil {
			return err
		}
		// Renewal sends DONE even while a response is being read.
		line, err := r.ReadString('\n')
		if err != nil || line != "DONE\r\n" {
			return fmt.Errorf("expected DONE, got %q (%v)", line, err)
		}
		// Drain the split response and any pending updates before the tag.
		_, err = fmt.Fprintf(w, "STS\r\n* 0 EXISTS\r\n%s OK completed\r\n", tag)
		return err
	})
	require.NoError(t, s.requireIdle())
	_, err := s.examine("INBOX")
	require.NoError(t, err)
	notifications := 0
	notify := func() { notifications++ }
	tag, err := s.startIdle(notify)
	require.NoError(t, err)
	require.Equal(t, 1, notifications) // EXISTS before the continuation
	// Verify that the previous operation deadline does not restrict IDLE.
	require.NoError(t, s.conn.SetDeadline(time.Now().Add(-time.Second)))
	require.NoError(t, s.waitIdle(tag, 10*time.Millisecond, time.Second, notify))
	// Only readiness and the four EXISTS responses notify, not the FLAG,
	// EXPUNGE, RECENT or OK responses (nor the initial EXAMINE count).
	require.Equal(t, 5, notifications)
}

func TestIdleCapability(t *testing.T) {
	for _, tt := range []struct {
		name, response, status, reason, detail string
		wantUnsupported                        bool
	}{
		{"not advertised", "* CAPABILITY IMAP4rev1\r\n", "OK", "idle_unsupported", "", true},
		{"missing response", "", "OK", "invalid_response", "missing_capability_response", false},
		{"empty response", "* CAPABILITY\r\n", "OK", "invalid_response", "empty_capability_response", false},
		{"command rejected", "", "BAD", "command_rejected", "tagged_bad", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := scriptedSession(t, func(r *bufio.Reader, w io.Writer) error {
				tag, err := expectCommand(r, "CAPABILITY")
				if err != nil {
					return err
				}
				_, err = fmt.Fprintf(w, "%s%s %s %s\r\n", tt.response, tag, tt.status, privateDiagnosticMarker)
				// If the response is empty, the client can reject before
				// reading the tag; both lines fit in the reader buffer.
				return err
			})
			err := imapError(t.Context(), "IMAP CAPABILITY", s.requireIdle())
			require.Equal(t, tt.wantUnsupported, errors.Is(err, ErrIdleUnsupported))
			fields := map[string]any{"operation": "IMAP CAPABILITY", "reason": tt.reason}
			if tt.detail != "" {
				fields["detail"] = tt.detail
			}
			requireSafeDiagnostic(t, err, fields)
		})
	}
}

func TestIdleResponses(t *testing.T) {
	for _, tt := range []struct {
		name, response, reason, detail string
		notifications                  int
	}{
		{"rejected before continuation", "$TAG NO " + privateDiagnosticMarker + "\r\n", "command_rejected", "tagged_no", 0},
		{"early OK", "$TAG OK " + privateDiagnosticMarker + "\r\n", "invalid_response", "missing_idle_continuation", 0},
		{"malformed continuation", "+" + privateDiagnosticMarker + "\r\n", "invalid_response", "malformed_idle_continuation", 0},
		{"disconnect before continuation", "* BYE " + privateDiagnosticMarker + "\r\n", "connection_closed", "server_bye", 0},
		{"disconnect while idle", "+ idling\r\n* BYE " + privateDiagnosticMarker + "\r\n", "connection_closed", "server_bye", 1},
		{"premature OK", "+ idling\r\n$TAG OK " + privateDiagnosticMarker + "\r\n", "invalid_response", "premature_idle_completion", 1},
		{"extra continuation", "+ idling\r\n+ " + privateDiagnosticMarker + "\r\n", "invalid_response", "unexpected_idle_continuation", 1},
		{"malformed EXISTS", "+ idling\r\n* 5 EXISTS " + privateDiagnosticMarker + "\r\n", "invalid_response", "malformed_mailbox_event", 1},
		{"overflowed count", "+ idling\r\n* 4294967296 EXISTS\r\n", "invalid_response", "unsupported_untagged_response", 1},
		{"unsolicited search", "+ idling\r\n* SEARCH 15\r\n", "invalid_response", "unexpected_mailbox_event", 1},
		{"unsolicited body", "+ idling\r\n* 1 FETCH (UID 1 BODY[] {1000}\r\n", "invalid_response", "unexpected_body_attribute", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := scriptedSession(t, func(r *bufio.Reader, w io.Writer) error {
				tag, err := expectCommand(r, "IDLE")
				if err != nil {
					return err
				}
				if _, err := io.WriteString(w, strings.ReplaceAll(tt.response, "$TAG", tag)); err != nil {
					return err
				}
				// Keep the transport open while the client handles the
				// response, including changing the setup deadline.
				return expectIdleDisconnect(r)
			})
			notifications := 0
			notify := func() { notifications++ }
			tag, err := s.startIdle(notify)
			if err == nil {
				err = s.waitIdle(tag, time.Hour, time.Second, notify)
			}
			require.Error(t, err)
			requireSafeDiagnostic(t, imapError(t.Context(), "IMAP IDLE", err), map[string]any{
				"operation": "IMAP IDLE", "reason": tt.reason, "detail": tt.detail,
			})
			require.Equal(t, tt.notifications, notifications)
		})
	}
}

func TestIdleValidityChange(t *testing.T) {
	s := scriptedSession(t, func(r *bufio.Reader, w io.Writer) error {
		if _, err := expectCommand(r, "IDLE"); err != nil {
			return err
		}
		if _, err := io.WriteString(w, "+ idling\r\n* OK [UIDVALIDITY 8] changed\r\n"); err != nil {
			return err
		}
		return expectIdleDisconnect(r)
	})
	s.selectedValidity = 7
	notify := func() {}
	tag, err := s.startIdle(notify)
	require.NoError(t, err)
	require.ErrorIs(t, s.waitIdle(tag, time.Hour, time.Second, notify), ErrUIDValidityChanged)
}

func TestIdleCancellation(t *testing.T) {
	s := scriptedSession(t, func(r *bufio.Reader, w io.Writer) error {
		if _, err := expectCommand(r, "IDLE"); err != nil {
			return err
		}
		if _, err := io.WriteString(w, "+ idling\r\n"); err != nil {
			return err
		}
		return expectIdleDisconnect(r)
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stop := context.AfterFunc(ctx, s.close)
	defer stop()
	ready := make(chan struct{})
	notify := func() { close(ready) }
	tag, err := s.startIdle(notify)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		done <- s.waitIdle(tag, time.Hour, time.Second, notify)
	}()
	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("IDLE did not reach readiness")
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, imapError(ctx, "IMAP IDLE", err), context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("IDLE did not terminate on cancellation")
	}
}

func TestIdleCompletionTimeout(t *testing.T) {
	s := scriptedSession(t, func(r *bufio.Reader, w io.Writer) error {
		if _, err := expectCommand(r, "IDLE"); err != nil {
			return err
		}
		if _, err := io.WriteString(w, "+ idling\r\n"); err != nil {
			return err
		}
		line, err := r.ReadString('\n')
		if err != nil || line != "DONE\r\n" {
			return fmt.Errorf("expected DONE, got %q (%v)", line, err)
		}
		// Deliberately withhold the tagged OK response.
		return expectIdleDisconnect(r)
	})
	notify := func() {}
	tag, err := s.startIdle(notify)
	require.NoError(t, err)
	err = s.waitIdle(tag, 10*time.Millisecond, 100*time.Millisecond, notify)
	require.Error(t, err)
	require.Equal(t, "timeout", diagnosticFields(err)["reason"])
}

func TestWatchRejectsInvalidInput(t *testing.T) {
	c := &Client{}
	for _, tt := range []struct {
		mailbox string
		notify  func()
	}{
		{"", func() {}},
		{"INBOX\r\n", func() {}},
		{"INBOX", nil},
	} {
		requireSafeDiagnostic(t, c.Watch(t.Context(), tt.mailbox, tt.notify), map[string]any{
			"operation": "IMAP IDLE", "reason": "invalid_input", "detail": "invalid_mailbox_or_callback",
		})
	}
}
