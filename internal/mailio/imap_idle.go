package mailio

import (
	"context"
	"strings"
	"time"
)

// Renew before the 29-minute interval recommended by RFC 2177. A fresh
// connection also reauthenticates with a current access token.
const idleRenewInterval = 25 * time.Minute

// Watch listens for mailbox changes in one read-only IMAP IDLE session.
// It calls notify on readiness (to reconcile the gap between sessions) and
// for every validated EXISTS response. EXISTS is a message count, not a UID:
// the caller must discover new UIDs separately. notify must not block.
// On normal renewal Watch returns nil; it is the caller's responsibility to
// establish another session. On context cancellation the connection closes.
func (c *Client) Watch(ctx context.Context, mailbox string, notify func()) error {
	if !validMailbox(mailbox) || notify == nil {
		return operationFailure("IMAP IDLE", "invalid_input", "invalid_mailbox_or_callback")
	}
	// Authentication, mailbox selection and the IDLE continuation must
	// complete within the ordinary operation timeout. The quiet IDLE
	// period has its own lifetime, independent of that setup deadline.
	setupCtx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	logger := c.logger.With("mail_operation", "idle")
	s, err := c.openIMAPWithLifetime(setupCtx, ctx, logger)
	if err != nil {
		return err
	}
	defer s.close()

	logger.DebugContext(setupCtx, "IMAP CAPABILITY started")
	if err := s.requireIdle(); err != nil {
		return imapError(setupCtx, "IMAP CAPABILITY", err)
	}
	logger.DebugContext(setupCtx, "IMAP EXAMINE started")
	data, err := s.examine(mailbox)
	if err != nil {
		return imapError(setupCtx, "examine IMAP mailbox", err)
	}
	logger.DebugContext(setupCtx, "IMAP EXAMINE completed", "uid_validity", data.UIDValidity, "uid_next", data.UIDNext)
	logger.DebugContext(setupCtx, "IMAP IDLE started")
	tag, err := s.startIdle(notify)
	if err != nil {
		return imapError(setupCtx, "IMAP IDLE", err)
	}
	if err := setupCtx.Err(); err != nil {
		return imapError(setupCtx, "IMAP IDLE", err)
	}
	cancel() // Only ctx now governs connection cancellation.
	logger.DebugContext(ctx, "IMAP IDLE ready")
	if err := s.waitIdle(tag, idleRenewInterval, min(c.cfg.Timeout, time.Minute), notify); err != nil {
		return imapError(ctx, "IMAP IDLE", err)
	}
	logger.DebugContext(ctx, "IMAP IDLE completed")
	return nil
}

// Check capabilities after authentication, since they may have changed.
func (s *imapSession) requireIdle() error {
	var sawCapability, supported bool
	_, err := s.command("CAPABILITY", 0, -1, func(response imapResponse) error {
		if response.kind != "CAPABILITY" {
			return ignoreMailboxEvent(response)
		}
		capabilities := strings.Fields(response.text)
		if len(capabilities) == 0 {
			return invalidResponse("empty_capability_response")
		}
		sawCapability = true
		for _, capability := range capabilities {
			supported = supported || strings.EqualFold(capability, "IDLE")
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !sawCapability {
		return invalidResponse("missing_capability_response")
	}
	if !supported {
		return ErrIdleUnsupported
	}
	return nil
}

func (s *imapSession) idleEvent(untagged string, notify func()) error {
	response, err := s.parseUntagged(untagged, 0, -1)
	if err != nil {
		return err
	}
	if response.kind == "OK" {
		if err := s.checkSelectedValidity(response.text); err != nil {
			return err
		}
	}
	if err := ignoreMailboxEvent(response); err != nil {
		return err
	}
	if response.kind == "EXISTS" {
		notify()
	}
	return nil
}

func (s *imapSession) startIdle(notify func()) (string, error) {
	tag := s.nextTag()
	if err := s.writeLine(tag + " IDLE"); err != nil {
		return "", err
	}
	for {
		line, err := s.readLine()
		if err != nil {
			return "", err
		}
		if continuation, ok := strings.CutPrefix(line, "+"); ok {
			if continuation != "" && continuation[0] != ' ' {
				return "", invalidResponse("malformed_idle_continuation")
			}
			return tag, nil
		}
		if untagged, ok := strings.CutPrefix(line, "* "); ok {
			if err := s.idleEvent(untagged, notify); err != nil {
				return "", err
			}
			continue
		}
		if _, err := taggedCompletion(line, tag); err != nil {
			return "", err
		}
		return "", invalidResponse("missing_idle_continuation")
	}
}

func (s *imapSession) waitIdle(tag string, interval, timeout time.Duration, notify func()) (err error) {
	// Replace the setup deadline. A quiet mailbox may send nothing until
	// renewal. Cancellation still closes its underlying connection.
	if err := s.conn.SetDeadline(time.Time{}); err != nil {
		return err
	}
	doneStarted := make(chan struct{})
	doneResult := make(chan error, 1)
	// Write DONE concurrently with the reader. Expiring a read deadline
	// instead could discard a partially received untagged response.
	timer := time.AfterFunc(interval, func() {
		err := s.conn.SetDeadline(time.Now().Add(timeout))
		if err == nil {
			close(doneStarted)
			err = s.writeLine("DONE")
		}
		if err != nil {
			s.close()
		}
		doneResult <- err
	})
	defer func() {
		if timer.Stop() {
			return
		}
		// Unblock a concurrent DONE write if the session failed.
		if err != nil {
			s.close()
		}
		writeErr := <-doneResult
		if err == nil {
			err = writeErr
		}
	}()

	notify() // Recovery scan, including mail received during setup.
	for {
		line, err := s.readLine()
		if err != nil {
			return err
		}
		if untagged, ok := strings.CutPrefix(line, "* "); ok {
			if err := s.idleEvent(untagged, notify); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, "+") {
			return invalidResponse("unexpected_idle_continuation")
		}
		completion, err := taggedCompletion(line, tag)
		if err != nil {
			return err
		}
		if err := s.checkSelectedValidity(completion); err != nil {
			return err
		}
		select {
		case <-doneStarted:
			// The deferred cleanup awaits the result of the DONE write.
			return nil
		default:
			return invalidResponse("premature_idle_completion")
		}
	}
}
