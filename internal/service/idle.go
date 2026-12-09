package service

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/riverqueue/river/rivertype"
	"github.com/yukiyuigishi/outlook-transfer/internal/mailio"
)

const (
	idleRetryMin = time.Second
	idleRetryMax = time.Minute
)

func (s *Service) watchMailbox(ctx context.Context, notify func()) {
	logger := s.logger.With("component", "imap_idle")
	delay := idleRetryMin
	for ctx.Err() == nil {
		started := time.Now()
		err := s.mail.Watch(ctx, s.cfg.Mailbox, notify)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, mailio.ErrIdleUnsupported) {
			// The startup and periodic River jobs do not depend on IDLE.
			logger.WarnContext(ctx, "IMAP IDLE unsupported; using periodic scans")
			return
		}
		if err == nil {
			// Planned renewal; reconnect immediately to minimize the gap.
			delay = idleRetryMin
			continue
		}
		if time.Since(started) >= idleRetryMax {
			delay = idleRetryMin
		}
		attrs := append(mailio.DiagnosticAttrs(err), slog.Duration("retry_in", delay))
		logger.LogAttrs(ctx, slog.LevelWarn, "IMAP IDLE disconnected; reconnecting", attrs...)
		if !waitIdleRetry(ctx, delay) {
			return
		}
		delay = min(2*delay, idleRetryMax)
	}
}

// enqueueIdleScans preserves the scan worker's unique job and durable cursor
// semantics. It never reads mail itself and never queues a UID from EXISTS.
func (s *Service) enqueueIdleScans(ctx context.Context, wake <-chan struct{}) {
	logger := s.logger.With("component", "imap_idle", "job_kind", scanArgs{}.Kind())
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
		}
		delay := idleRetryMin
		for ctx.Err() == nil {
			// All notifications before insertion can be covered by the same
			// scan. Leave any notifications during/after insertion pending.
			select {
			case <-wake:
			default:
			}
			result, err := s.client.Insert(ctx, scanArgs{}, nil)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				logger.WarnContext(ctx, "IMAP IDLE scan enqueue failed; retrying", "reason", "database_error", "retry_in", delay)
			} else if result.UniqueSkippedAsDuplicate && result.Job.State == rivertype.JobStateRunning {
				// A running scan may already have taken its UIDNEXT snapshot.
				// Retain the wake until a future scan is queued, rather than
				// waiting for the next periodic poll to find that message.
				delay = idleRetryMin
				logger.DebugContext(ctx, "IMAP IDLE scan already running; retaining notification", "job_id", result.Job.ID)
			} else {
				// A new or already-waiting scan covers the notification.
				logger.DebugContext(ctx, "IMAP IDLE scan requested", "job_id", result.Job.ID, "duplicate", result.UniqueSkippedAsDuplicate)
				break
			}
			if !waitIdleRetry(ctx, delay) {
				return
			}
			delay = min(2*delay, idleRetryMax)
		}
	}
}

func waitIdleRetry(ctx context.Context, delay time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(delay):
		return true
	}
}
