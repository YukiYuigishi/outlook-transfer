package service

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/yukiyuigishi/outlook-transfer/internal/mailio"
)

func idleTestConfig(t *testing.T) Config {
	t.Helper()
	cfg := testConfig(t)
	cfg.OnlyNew = true
	cfg.PollInterval = time.Hour // no periodic scan after the initial one
	cfg.JobTimeout = 15 * time.Second
	return cfg
}

func runIdleTestService(t *testing.T, cfg Config, mail fakeMail, logger *slog.Logger) *Service {
	t.Helper()
	s, err := Open(t.Context(), cfg, mail, logger)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(15 * time.Second):
			t.Error("service did not stop")
		}
	})
	return s
}

func waitIdleStatus(t *testing.T, cfg Config, want Status) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		got, err := ReadStatus(t.Context(), cfg.DBPath)
		assert.NoError(c, err)
		assert.Equal(c, want, got)
	}, 10*time.Second, 50*time.Millisecond)
}

type idleFixture struct {
	high  atomic.Uint32
	loads atomic.Int32
	sends atomic.Int32
}

func (f *idleFixture) mail(watch func(context.Context, string, func()) error) fakeMail {
	return fakeMail{
		watch: watch,
		discover: func(cursor mailio.Cursor, limit uint32, onlyNew bool) (mailio.ScanResult, error) {
			f.loads.Add(1)
			high := f.high.Load()
			return discoverSnapshot(7, high, high)(cursor, limit, onlyNew)
		},
		fetch: func(ref mailio.Ref) ([]byte, error) {
			if ref.UIDValidity != 7 {
				return nil, errors.New("unexpected fixture UIDVALIDITY")
			}
			return []byte("synthetic fixture"), nil
		},
		forward: func([]byte, string) error {
			f.sends.Add(1)
			return nil
		},
	}
}

func receiveIdleCallback(t *testing.T, ready <-chan func()) func() {
	t.Helper()
	select {
	case notify := <-ready:
		return notify
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not start")
		return nil
	}
}

// Wait for a particular structured log message without racing a bytes.Buffer.
type idleLogSignal struct {
	message string
	seen    chan struct{}
}

func (w idleLogSignal) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.message) {
		select {
		case w.seen <- struct{}{}:
		default:
		}
	}
	return len(p), nil
}

func idleTestLogger(message string) (*slog.Logger, <-chan struct{}) {
	w := idleLogSignal{message: message, seen: make(chan struct{}, 1)}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug})), w.seen
}

func waitIdleSignal(t *testing.T, signal <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

func TestIdleWakeDuringRunningScan(t *testing.T) {
	cfg := idleTestConfig(t)
	var fixture idleFixture
	fixture.high.Store(10)
	ready := make(chan func(), 1)
	mail := fixture.mail(func(ctx context.Context, mailbox string, notify func()) error {
		if mailbox != cfg.Mailbox {
			return errors.New("wrong mailbox")
		}
		ready <- notify
		<-ctx.Done()
		return ctx.Err()
	})
	// The initial scan takes its UIDNEXT snapshot before the new message
	// arrives. Do not release it until the watcher's insert sees it running.
	snapshotTaken, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	mail.discover = func(cursor mailio.Cursor, limit uint32, onlyNew bool) (mailio.ScanResult, error) {
		high := fixture.high.Load()
		if fixture.loads.Add(1) == 1 {
			close(snapshotTaken)
			<-release
		}
		return discoverSnapshot(7, high, high)(cursor, limit, onlyNew)
	}
	logger, duplicate := idleTestLogger("IMAP IDLE scan already running; retaining notification")
	s := runIdleTestService(t, cfg, mail, logger)
	notify := receiveIdleCallback(t, ready)
	waitIdleSignal(t, snapshotTaken, "initial scan snapshot")
	fixture.high.Store(11)
	for range 32 {
		notify()
	}
	waitIdleSignal(t, duplicate, "duplicate running scan")
	unblock()

	// There is no periodic poll within this test. A later scan must have
	// been requested from the retained EXISTS notification, exactly once.
	waitIdleStatus(t, cfg, Status{UIDValidity: 7, LastUID: 11, Forwarded: 1})
	require.EqualValues(t, 2, fixture.loads.Load())
	require.EqualValues(t, 1, fixture.sends.Load())
	jobs := forwardJobs(t, s)
	require.Len(t, jobs, 1)
	require.JSONEq(t, `{"uid_validity":7,"uid":11}`, string(jobs[0].EncodedArgs))
}

func TestIdleWakeRetriesEnqueueFailure(t *testing.T) {
	cfg := idleTestConfig(t)
	var fixture idleFixture
	fixture.high.Store(1)
	ready := make(chan func(), 1)
	mail := fixture.mail(func(ctx context.Context, _ string, notify func()) error {
		ready <- notify
		<-ctx.Done()
		return ctx.Err()
	})
	logger, failure := idleTestLogger("IMAP IDLE scan enqueue failed; retrying")
	s := runIdleTestService(t, cfg, mail, logger)
	notify := receiveIdleCallback(t, ready)
	waitIdleStatus(t, cfg, Status{UIDValidity: 7, LastUID: 1})
	_, err := s.conn.ExecContext(t.Context(), `CREATE TRIGGER fail_idle_enqueue BEFORE INSERT ON river_job
		WHEN NEW.kind = 'scan_mailbox' BEGIN SELECT RAISE(ABORT, 'test enqueue failure'); END`)
	require.NoError(t, err)
	fixture.high.Store(2)
	notify()
	waitIdleSignal(t, failure, "scan insertion error")
	_, err = s.conn.ExecContext(t.Context(), `DROP TRIGGER fail_idle_enqueue`)
	require.NoError(t, err)

	// Retry the existing wake without any additional IDLE notifications.
	waitIdleStatus(t, cfg, Status{UIDValidity: 7, LastUID: 2, Forwarded: 1})
	require.EqualValues(t, 1, fixture.sends.Load())
	jobs := forwardJobs(t, s)
	require.Len(t, jobs, 1)
}

func TestIdleReconnectRescansAndStops(t *testing.T) {
	cfg := idleTestConfig(t)
	var fixture idleFixture
	fixture.high.Store(1)
	var sessions, stopped atomic.Int32
	disconnected := make(chan struct{})
	const privateMarker = "SYNTHETIC-PRIVATE-IDLE-FAILURE"
	var logs bytes.Buffer
	// Registered before running the service, so checks occur after it joins
	// both the watcher and the enqueue goroutine.
	t.Cleanup(func() {
		require.EqualValues(t, 2, sessions.Load())
		require.EqualValues(t, 2, stopped.Load())
		require.NotContains(t, logs.String(), privateMarker)
	})
	mail := fixture.mail(func(ctx context.Context, _ string, notify func()) error {
		defer stopped.Add(1)
		if sessions.Add(1) == 1 {
			select {
			case <-disconnected:
				return errors.New(privateMarker)
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		// No EXISTS arrives for mail received in the disconnected interval.
		// The readiness notification on the next session catches it up.
		notify()
		<-ctx.Done()
		return ctx.Err()
	})
	s := runIdleTestService(t, cfg, mail, slog.New(slog.NewTextHandler(&logs, nil)))
	waitIdleStatus(t, cfg, Status{UIDValidity: 7, LastUID: 1})
	fixture.high.Store(2)
	close(disconnected)
	waitIdleStatus(t, cfg, Status{UIDValidity: 7, LastUID: 2, Forwarded: 1})
	require.EqualValues(t, 1, fixture.sends.Load())
	require.Len(t, forwardJobs(t, s), 1)
}

func TestIdleUnsupportedKeepsPeriodicScanning(t *testing.T) {
	cfg := idleTestConfig(t)
	cfg.PollInterval = time.Second
	var fixture idleFixture
	fixture.high.Store(1)
	var sessions atomic.Int32
	mail := fixture.mail(func(context.Context, string, func()) error {
		sessions.Add(1)
		return mailio.ErrIdleUnsupported
	})
	s := runIdleTestService(t, cfg, mail, nil)
	waitIdleStatus(t, cfg, Status{UIDValidity: 7, LastUID: 1})
	fixture.high.Store(2)
	waitIdleStatus(t, cfg, Status{UIDValidity: 7, LastUID: 2, Forwarded: 1})
	require.EqualValues(t, 1, sessions.Load())
	require.EqualValues(t, 1, fixture.sends.Load())
	require.Len(t, forwardJobs(t, s), 1)
}
