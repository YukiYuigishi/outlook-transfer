package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/yukiyuigishi/outlook-transfer/internal/mailio"
	"github.com/yukiyuigishi/outlook-transfer/internal/service/db"
)

type scanArgs struct{}

func (scanArgs) Kind() string { return "scan_mailbox" }

func (scanArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       scanQueue,
		MaxAttempts: 5,
		UniqueOpts: river.UniqueOpts{
			// At most one scan can be running, waiting, or retrying. Completed
			// scans do not prevent the next periodic scan from being queued.
			ByArgs: true,
			ByState: []rivertype.JobState{
				rivertype.JobStateAvailable,
				rivertype.JobStatePending,
				rivertype.JobStateRunning,
				rivertype.JobStateRetryable,
				rivertype.JobStateScheduled,
			},
		},
	}
}

// The job arguments contain identifiers only, not message headers, bodies,
// recipients or access tokens. The receiver is bound to the database config.
type forwardArgs struct {
	UIDValidity uint32 `json:"uid_validity"`
	UID         uint32 `json:"uid"`
}

func (forwardArgs) Kind() string { return "forward_mail" }

func (forwardArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: forwardQueue, MaxAttempts: 10, UniqueOpts: river.UniqueOpts{ByArgs: true}}
}

type scanWorker struct {
	river.WorkerDefaults[scanArgs]
	service *Service
}

func (w *scanWorker) Work(ctx context.Context, _ *river.Job[scanArgs]) error {
	more, err := w.service.scanOnce(ctx)
	if err != nil {
		return err
	}
	if more {
		// Catch up in bounded windows without accumulating overlapping scans.
		return river.JobSnooze(time.Second)
	}
	return nil
}

func (s *Service) scanOnce(ctx context.Context) (bool, error) {
	state, err := s.queries.GetMailboxState(ctx)
	if err != nil {
		return false, fmt.Errorf("load mailbox cursor: %w", err)
	}
	cursor := mailio.Cursor{UIDValidity: uint32(state.UidValidity), LastUID: uint32(state.LastUid)}
	result, err := s.mail.Discover(ctx, s.cfg.Mailbox, cursor, s.cfg.BatchSize, s.cfg.OnlyNew)
	if err != nil {
		return false, safeMailError(ctx, "mailbox scan failed")
	}
	if err := validateScan(cursor, result, s.cfg.BatchSize, s.cfg.OnlyNew); err != nil {
		return false, err
	}

	// The cursor and River jobs must commit together. If job insertion or the
	// transaction fails, the next scan observes the original cursor.
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin scan transaction: %w", err)
	}
	defer tx.Rollback()
	queries := s.queries.WithTx(tx)
	n, err := queries.AdvanceCursor(ctx, db.AdvanceCursorParams{
		NewUidValidity: int64(result.UIDValidity), NewLastUid: int64(result.LastUID),
		OldUidValidity: state.UidValidity, OldLastUid: state.LastUid,
	})
	if err != nil {
		return false, fmt.Errorf("advance mailbox cursor: %w", err)
	}
	if n != 1 {
		return false, errors.New("mailbox cursor changed during scan")
	}
	for _, uid := range result.UIDs {
		n, err := queries.InsertDelivery(ctx, db.InsertDeliveryParams{UidValidity: int64(result.UIDValidity), Uid: int64(uid)})
		if err != nil {
			return false, fmt.Errorf("record delivery: %w", err)
		}
		if n == 0 {
			continue // durable deduplication even after River cleans completed jobs
		}
		insert, err := s.client.InsertTx(ctx, tx, forwardArgs{UIDValidity: result.UIDValidity, UID: uid}, nil)
		if err != nil {
			return false, fmt.Errorf("queue delivery: %w", err)
		}
		if insert.UniqueSkippedAsDuplicate {
			return false, errors.New("delivery job already exists without its metadata")
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit scan transaction: %w", err)
	}
	return result.More, nil
}

func validateScan(cursor mailio.Cursor, result mailio.ScanResult, limit uint32, onlyNew bool) error {
	if result.UIDValidity == 0 {
		return errors.New("invalid mailbox UIDVALIDITY")
	}
	if cursor.UIDValidity == 0 && onlyNew {
		if len(result.UIDs) != 0 || result.More {
			return errors.New("initial new-only scan returned messages")
		}
		return nil
	}
	var start uint32
	if cursor.UIDValidity == result.UIDValidity {
		start = cursor.LastUID
	}
	if result.LastUID < start || result.LastUID-start > limit || (result.More && result.LastUID == start) {
		return errors.New("invalid mailbox scan range")
	}
	if uint64(len(result.UIDs)) > uint64(limit) {
		return errors.New("mailbox scan returned too many identifiers")
	}
	for _, uid := range result.UIDs {
		if uid <= start || uid > result.LastUID {
			return errors.New("mailbox scan returned an identifier outside its range")
		}
	}
	return nil
}

type forwardWorker struct {
	river.WorkerDefaults[forwardArgs]
	service *Service
}

func (w *forwardWorker) Work(ctx context.Context, job *river.Job[forwardArgs]) error {
	s := w.service
	ref := mailio.Ref{UIDValidity: job.Args.UIDValidity, UID: job.Args.UID}
	if ref.UIDValidity == 0 || ref.UID == 0 {
		return river.JobCancel(errors.New("invalid delivery identifier"))
	}
	delivery, err := s.queries.GetDelivery(ctx, db.GetDeliveryParams{UidValidity: int64(ref.UIDValidity), Uid: int64(ref.UID)})
	if errors.Is(err, sql.ErrNoRows) {
		return river.JobCancel(errors.New("delivery metadata is missing"))
	}
	if err != nil {
		return fmt.Errorf("load delivery: %w", err)
	}
	if delivery.Status != "pending" {
		return nil // already finalized, including if a previous attempt committed
	}
	state, err := s.queries.GetMailboxState(ctx)
	if err != nil {
		return fmt.Errorf("load mailbox generation: %w", err)
	}
	if state.UidValidity != int64(ref.UIDValidity) {
		return s.finishDelivery(ctx, ref, "skipped", "uid_validity_changed")
	}

	raw, err := s.mail.Fetch(ctx, s.cfg.Mailbox, ref)
	// No message bytes enter SQLite, River job metadata, or error strings.
	defer clear(raw)
	if err != nil {
		switch {
		case errors.Is(err, mailio.ErrMessageGone):
			return s.finishDelivery(ctx, ref, "skipped", "message_gone")
		case errors.Is(err, mailio.ErrUIDValidityChanged):
			return s.finishDelivery(ctx, ref, "skipped", "uid_validity_changed")
		case errors.Is(err, mailio.ErrMessageTooLarge):
			return s.finishDelivery(ctx, ref, "skipped", "message_too_large")
		default:
			return w.failAttempt(ctx, job, ref, "fetch_failed", "message fetch failed")
		}
	}
	if err := s.mail.Forward(ctx, raw, s.deliveryID(ref)); err != nil {
		if errors.Is(err, mailio.ErrMessageTooLarge) {
			return s.finishDelivery(ctx, ref, "skipped", "message_too_large")
		}
		return w.failAttempt(ctx, job, ref, "smtp_failed", "SMTP submission failed")
	}

	// SMTP and SQLite cannot be committed atomically. Once SMTP accepts the
	// mail, finish even if shutdown has cancelled the network operation's
	// context. A crash before this update may still cause a repeat submission.
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return s.finishDelivery(commitCtx, ref, "forwarded", "")
}

func (w *forwardWorker) failAttempt(ctx context.Context, job *river.Job[forwardArgs], ref mailio.Ref, reason, message string) error {
	// A job deadline can be the very reason for its last failed attempt. Use
	// a short independent context to record exhaustion even in that case.
	// Do not finalize merely because a service shutdown interrupted the job.
	if !errors.Is(ctx.Err(), context.Canceled) && job.Attempt >= job.MaxAttempts {
		commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := w.service.finishDelivery(commitCtx, ref, "failed", reason); err != nil {
			return err
		}
	}
	return safeMailError(ctx, message)
}

func (s *Service) finishDelivery(ctx context.Context, ref mailio.Ref, status, reason string) error {
	n, err := s.queries.FinishDelivery(ctx, db.FinishDeliveryParams{
		Status: status, Reason: reason, UidValidity: int64(ref.UIDValidity), Uid: int64(ref.UID),
	})
	if err != nil {
		return fmt.Errorf("finalize delivery: %w", err)
	}
	if n == 1 {
		return nil
	}
	row, err := s.queries.GetDelivery(ctx, db.GetDeliveryParams{UidValidity: int64(ref.UIDValidity), Uid: int64(ref.UID)})
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("delivery metadata missing during finalization")
	}
	if err != nil {
		return fmt.Errorf("verify delivery finalization: %w", err)
	}
	if n == 0 && row.Status != "pending" {
		return nil // another attempt already finalized this delivery
	}
	return errors.New("unexpected delivery finalization row count")
}

func (s *Service) deliveryID(ref mailio.Ref) string {
	// Use a stable Message-ID seed for retries without exposing mailbox data in
	// the generated header. This cannot guarantee exactly-once SMTP delivery.
	sum := sha256.Sum256([]byte(fmt.Sprintf("%q\x00%q\x00%q\x00%d/%d", s.cfg.SourceEmail, s.cfg.DestinationEmail, s.cfg.Mailbox, ref.UIDValidity, ref.UID)))
	return hex.EncodeToString(sum[:])
}

// Protocol/server errors may contain message text or authentication details.
// Return only fixed error categories to River, which persists job failures.
func safeMailError(ctx context.Context, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New(message)
}
