package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/yukiyuigishi/outlook-transfer/internal/mailio"
)

type fakeMail struct {
	watch    func(context.Context, string, func()) error
	discover func(mailio.Cursor, uint32, bool) (mailio.ScanResult, error)
	fetch    func(mailio.Ref) ([]byte, error)
	forward  func([]byte, string) error
}

func (f fakeMail) Watch(ctx context.Context, mailbox string, notify func()) error {
	if f.watch != nil {
		return f.watch(ctx, mailbox, notify)
	}
	<-ctx.Done()
	return ctx.Err()
}

func (f fakeMail) Discover(_ context.Context, _ string, cursor mailio.Cursor, limit uint32, onlyNew bool) (mailio.ScanResult, error) {
	return f.discover(cursor, limit, onlyNew)
}

func (f fakeMail) Fetch(_ context.Context, _ string, ref mailio.Ref) ([]byte, error) {
	return f.fetch(ref)
}

func (f fakeMail) Forward(_ context.Context, raw []byte, id string) error {
	return f.forward(raw, id)
}

func discoverSnapshot(validity, high uint32, uids ...uint32) func(mailio.Cursor, uint32, bool) (mailio.ScanResult, error) {
	return func(cursor mailio.Cursor, limit uint32, onlyNew bool) (mailio.ScanResult, error) {
		if cursor.UIDValidity == 0 && onlyNew {
			return mailio.ScanResult{UIDValidity: validity, LastUID: high}, nil
		}
		var start uint32
		if cursor.UIDValidity == validity {
			start = cursor.LastUID
		}
		end := uint32(min(uint64(high), uint64(start)+uint64(limit)))
		result := mailio.ScanResult{UIDValidity: validity, LastUID: end, More: end < high}
		for _, uid := range uids {
			if uid > start && uid <= end {
				result.UIDs = append(result.UIDs, uid)
			}
		}
		return result, nil
	}
}

func testConfig(t *testing.T) Config {
	t.Helper()
	return Config{
		DBPath: filepath.Join(t.TempDir(), "test ?#.sqlite3"), SourceEmail: "source@example.invalid",
		DestinationEmail: "target@example.invalid", Mailbox: "INBOX",
		PollInterval: time.Second, BatchSize: 3, JobTimeout: 5 * time.Second,
	}
}

func openTestService(t *testing.T, cfg Config, mail fakeMail) *Service {
	t.Helper()
	s, err := Open(t.Context(), cfg, mail, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func forwardJobs(t *testing.T, s *Service) []*rivertype.JobRow {
	t.Helper()
	result, err := s.client.JobList(t.Context(), river.NewJobListParams().Kinds(forwardArgs{}.Kind()))
	if err != nil {
		t.Fatal(err)
	}
	return result.Jobs
}

func checkStatus(t *testing.T, cfg Config, want Status) {
	t.Helper()
	got, err := ReadStatus(t.Context(), cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("status = %+v; want %+v", got, want)
	}
}

func TestScanRollbackAndRestart(t *testing.T) {
	cfg := testConfig(t)
	mail := fakeMail{discover: discoverSnapshot(7, 7, 1, 3, 4, 7)}
	s := openTestService(t, cfg, mail)
	// An insertion failure must roll back both the metadata and cursor, not
	// leave a message permanently past the high-water mark.
	if _, err := s.conn.ExecContext(t.Context(), `CREATE TRIGGER fail_test_enqueue BEFORE INSERT ON river_job
		WHEN NEW.kind = 'forward_mail' BEGIN SELECT RAISE(ABORT, 'test enqueue failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.scanOnce(t.Context(), nil); err == nil {
		t.Fatal("expected insertion failure")
	}
	checkStatus(t, cfg, Status{})
	if len(forwardJobs(t, s)) != 0 {
		t.Fatal("failed transaction persisted jobs")
	}
	if _, err := s.conn.ExecContext(t.Context(), `DROP TRIGGER fail_test_enqueue`); err != nil {
		t.Fatal(err)
	}
	for i, expected := range []Status{
		{UIDValidity: 7, LastUID: 3, Pending: 2},
		{UIDValidity: 7, LastUID: 6, Pending: 3},
		{UIDValidity: 7, LastUID: 7, Pending: 4},
	} {
		more, err := s.scanOnce(t.Context(), nil)
		if err != nil || more != (i != 2) {
			t.Fatalf("scan %d: more=%v, err=%v", i, more, err)
		}
		checkStatus(t, cfg, expected)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestService(t, cfg, mail)
	if more, err := s.scanOnce(t.Context(), nil); err != nil || more {
		t.Fatalf("scan after restart: more=%v, err=%v", more, err)
	}
	checkStatus(t, cfg, Status{UIDValidity: 7, LastUID: 7, Pending: 4})
	jobs := forwardJobs(t, s)
	if len(jobs) != 4 {
		t.Fatalf("got %d durable jobs; want 4", len(jobs))
	}
	for _, job := range jobs {
		var args map[string]json.RawMessage
		if err := json.Unmarshal(job.EncodedArgs, &args); err != nil || len(args) != 2 || args["uid"] == nil || args["uid_validity"] == nil {
			t.Fatalf("unexpected persisted job args: %s (%v)", job.EncodedArgs, err)
		}
	}
}

func TestDatabaseRejectsChangedRoute(t *testing.T) {
	cfg := testConfig(t)
	s := openTestService(t, cfg, fakeMail{})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*Config){
		func(c *Config) { c.SourceEmail = "other-source@example.invalid" },
		func(c *Config) { c.DestinationEmail = "other-target@example.invalid" },
		func(c *Config) { c.Mailbox = "Archive" },
	} {
		changed := cfg
		change(&changed)
		opened, err := Open(t.Context(), changed, fakeMail{}, nil)
		if err == nil {
			_ = opened.Close()
			t.Fatal("database accepted changed transfer route")
		}
	}
}

func TestDatabaseRequiresPrivateRegularFiles(t *testing.T) {
	t.Run("permissions", func(t *testing.T) {
		cfg := testConfig(t)
		if err := os.WriteFile(cfg.DBPath, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(cfg.DBPath, 0644); err != nil {
			t.Fatal(err)
		}
		if opened, err := Open(t.Context(), cfg, fakeMail{}, nil); err == nil {
			_ = opened.Close()
			t.Fatal("opened a non-private database")
		} else if !strings.Contains(err.Error(), "must be private") {
			t.Fatal(err)
		}
	})
	t.Run("symlink", func(t *testing.T) {
		cfg := testConfig(t)
		target := filepath.Join(filepath.Dir(cfg.DBPath), "target")
		if err := os.WriteFile(target, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, cfg.DBPath); err != nil {
			t.Fatal(err)
		}
		if opened, err := Open(t.Context(), cfg, fakeMail{}, nil); err == nil {
			_ = opened.Close()
			t.Fatal("opened a symlink database")
		} else if !strings.Contains(err.Error(), "regular files") {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(target); err != nil || string(data) != "fixture" {
			t.Fatalf("symlink target changed: %v", err)
		}
	})
	t.Run("sidecar", func(t *testing.T) {
		cfg := testConfig(t)
		if err := os.Mkdir(cfg.DBPath+"-wal", 0700); err != nil {
			t.Fatal(err)
		}
		if opened, err := Open(t.Context(), cfg, fakeMail{}, nil); err == nil {
			_ = opened.Close()
			t.Fatal("opened a database with non-regular sidecar")
		} else if !strings.Contains(err.Error(), "regular files") {
			t.Fatal(err)
		}
	})
}

func TestBatchSizeBound(t *testing.T) {
	cfg := testConfig(t)
	cfg.BatchSize = 10001
	if s, err := Open(t.Context(), cfg, fakeMail{}, nil); err == nil {
		_ = s.Close()
		t.Fatal("unbounded UID scan permitted")
	}
	if _, err := os.Stat(cfg.DBPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid config created the database: %v", err)
	}
}

func TestFinishDeliveryIdempotence(t *testing.T) {
	cfg := testConfig(t)
	s := openTestService(t, cfg, fakeMail{discover: discoverSnapshot(1, 1, 1)})
	if _, err := s.scanOnce(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	ref := mailio.Ref{UIDValidity: 1, UID: 1}
	if err := s.finishDelivery(t.Context(), ref, "forwarded", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.finishDelivery(t.Context(), ref, "skipped", "message_gone"); err != nil {
		t.Fatal(err)
	}
	checkStatus(t, cfg, Status{UIDValidity: 1, LastUID: 1, Forwarded: 1})
	if err := s.finishDelivery(t.Context(), mailio.Ref{UIDValidity: 1, UID: 2}, "forwarded", ""); err == nil {
		t.Fatal("marked unrecorded delivery finalized")
	}
}

func TestUIDValidityAndOnlyNew(t *testing.T) {
	cfg := testConfig(t)
	cfg.OnlyNew = true
	var validity uint32 = 1
	var high uint32 = 100
	uids := []uint32{1, 100}
	s := openTestService(t, cfg, fakeMail{
		discover: func(cursor mailio.Cursor, limit uint32, onlyNew bool) (mailio.ScanResult, error) {
			return discoverSnapshot(validity, high, uids...)(cursor, limit, onlyNew)
		},
		fetch: func(ref mailio.Ref) ([]byte, error) {
			if ref.UIDValidity != 2 {
				t.Fatal("stale job attempted to fetch from a changed mailbox")
			}
			if ref.UID == 1 {
				return nil, mailio.ErrMessageGone
			}
			return nil, mailio.ErrMessageTooLarge
		},
	})
	if more, err := s.scanOnce(t.Context(), nil); err != nil || more {
		t.Fatalf("initial scan: more=%v, err=%v", more, err)
	}
	checkStatus(t, cfg, Status{UIDValidity: 1, LastUID: 100})
	high, uids = 101, []uint32{1, 100, 101}
	if _, err := s.scanOnce(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	checkStatus(t, cfg, Status{UIDValidity: 1, LastUID: 101, Pending: 1})
	// The UID namespace changes. New-only mode never skips a new generation.
	validity, high, uids = 2, 2, []uint32{1, 2}
	if _, err := s.scanOnce(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	w := &forwardWorker{service: s}
	for _, args := range []forwardArgs{{UIDValidity: 1, UID: 101}, {UIDValidity: 2, UID: 1}, {UIDValidity: 2, UID: 2}} {
		job := &river.Job[forwardArgs]{JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: 10}, Args: args}
		if err := w.Work(t.Context(), job); err != nil {
			t.Fatal(err)
		}
	}
	checkStatus(t, cfg, Status{UIDValidity: 2, LastUID: 2, Skipped: 3})
}

func TestFailureExhaustionAndSanitizedErrors(t *testing.T) {
	cfg := testConfig(t)
	s := openTestService(t, cfg, fakeMail{
		discover: discoverSnapshot(1, 2, 1, 2),
		fetch: func(mailio.Ref) ([]byte, error) {
			return nil, errors.New("SYNTHETIC-SENSITIVE-ERROR")
		},
	})
	if _, err := s.scanOnce(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	w := &forwardWorker{service: s}
	job := &river.Job[forwardArgs]{JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: 2}, Args: forwardArgs{UIDValidity: 1, UID: 1}}
	if err := w.Work(t.Context(), job); err == nil || err.Error() != "message fetch failed" {
		t.Fatalf("unexpected first attempt error: %v", err)
	}
	checkStatus(t, cfg, Status{UIDValidity: 1, LastUID: 2, Pending: 2})
	job.Attempt = 2
	if err := w.Work(t.Context(), job); err == nil || err.Error() != "message fetch failed" {
		t.Fatalf("unexpected final attempt error: %v", err)
	}
	checkStatus(t, cfg, Status{UIDValidity: 1, LastUID: 2, Failed: 1, Pending: 1})
	other := mailio.Ref{UIDValidity: 1, UID: 2}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := w.failAttempt(cancelled, job, other, "fetch", "fetch_failed", "message fetch failed", cancelled.Err()); !errors.Is(err, context.Canceled) {
		t.Fatalf("shutdown error: %v", err)
	}
	checkStatus(t, cfg, Status{UIDValidity: 1, LastUID: 2, Failed: 1, Pending: 1})
	expired, cancelDeadline := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelDeadline()
	if err := w.failAttempt(expired, job, other, "fetch", "fetch_failed", "message fetch failed", expired.Err()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline error: %v", err)
	}
	checkStatus(t, cfg, Status{UIDValidity: 1, LastUID: 2, Failed: 2})
}

func TestRiverRetryAndNoBodyPersistence(t *testing.T) {
	cfg := testConfig(t)
	cfg.BatchSize = 2
	const body = "From: example@example.invalid\r\n\r\nSYNTHETIC-MAIL-PRIVATE-BODY"
	var scans, attempts atomic.Int32
	var firstID atomic.Value
	var logs bytes.Buffer
	mail := fakeMail{
		discover: func(cursor mailio.Cursor, limit uint32, onlyNew bool) (mailio.ScanResult, error) {
			scans.Add(1)
			// Discovery must cross an empty UID window and snooze before
			// enqueueing the one remaining message in the next window.
			return discoverSnapshot(3, 4, 4)(cursor, limit, onlyNew)
		},
		fetch: func(ref mailio.Ref) ([]byte, error) {
			if ref != (mailio.Ref{UIDValidity: 3, UID: 4}) {
				return nil, errors.New("unexpected fixture reference")
			}
			return []byte(body), nil
		},
		forward: func(raw []byte, id string) error {
			if string(raw) != body || len(id) != 64 {
				return errors.New("invalid fixture delivery")
			}
			if attempts.Add(1) == 1 {
				firstID.Store(id)
				// Deliberately imitate a remote server echoing message bytes.
				return fmt.Errorf("server rejected content: %s", raw)
			}
			if first, _ := firstID.Load().(string); id != first {
				return errors.New("delivery ID changed during retry")
			}
			return nil
		},
	}
	s, err := Open(t.Context(), cfg, mail, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	runCtx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Run(runCtx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("run: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Error("River did not stop")
			return
		}
		if strings.Contains(logs.String(), "SYNTHETIC-MAIL-PRIVATE-BODY") {
			t.Error("message bytes appeared in logs")
		}
	})

	deadline := time.Now().Add(20 * time.Second)
	for {
		status, err := ReadStatus(t.Context(), cfg.DBPath)
		if err != nil {
			t.Fatal(err)
		}
		jobs := forwardJobs(t, s)
		if status.Forwarded == 1 && scans.Load() >= 3 && len(jobs) == 1 && jobs[0].State == rivertype.JobStateCompleted {
			if attempts.Load() != 2 || jobs[0].Attempt != 2 || len(jobs[0].Errors) != 1 {
				t.Fatalf("unexpected retries: sends=%d, job attempts=%d, errors=%d", attempts.Load(), jobs[0].Attempt, len(jobs[0].Errors))
			}
			if jobs[0].Errors[0].Error != "SMTP submission failed" {
				t.Fatalf("unexpected stored error: %v", jobs[0].Errors[0].Error)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for durable retry; status=%+v, scans=%d, attempts=%d", status, scans.Load(), attempts.Load())
		}
		time.Sleep(50 * time.Millisecond)
	}
	// A retry of an already-finalized record cannot send a second time.
	if err := (&forwardWorker{service: s}).Work(t.Context(), &river.Job[forwardArgs]{
		JobRow: &rivertype.JobRow{Attempt: 3, MaxAttempts: 10}, Args: forwardArgs{UIDValidity: 3, UID: 4},
	}); err != nil || attempts.Load() != 2 {
		t.Fatalf("completed delivery replay: sends=%d, err=%v", attempts.Load(), err)
	}
	for _, path := range []string{cfg.DBPath, cfg.DBPath + "-wal", cfg.DBPath + "-shm"} {
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte("SYNTHETIC-MAIL-PRIVATE-BODY")) {
			t.Fatalf("message bytes persisted in %s", filepath.Base(path))
		}
	}
}

func TestReadStatusMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.sqlite3")
	if _, err := ReadStatus(t.Context(), path); err == nil {
		t.Fatal("status succeeded for missing database")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only status created a database: %v", err)
	}
}
