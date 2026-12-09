// Package service schedules mailbox discovery and forwarding with a durable
// River/SQLite job queue. Message bodies exist only while a forward job runs.
package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riversqlite"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/yukiyuigishi/outlook-transfer/internal/mailio"
	"github.com/yukiyuigishi/outlook-transfer/internal/service/db"
)

type Config struct {
	DBPath           string
	SourceEmail      string
	DestinationEmail string
	Mailbox          string
	PollInterval     time.Duration
	BatchSize        uint32
	OnlyNew          bool
	JobTimeout       time.Duration
}

// MailClient separates network operations from the persistent queue so the
// service can be tested without an account or mail server.
type MailClient interface {
	// Watch monitors one IDLE session. It calls notify on readiness and
	// mailbox changes, and returns on disconnection, renewal or cancellation.
	Watch(context.Context, string, func()) error
	Discover(context.Context, string, mailio.Cursor, uint32, bool) (mailio.ScanResult, error)
	Fetch(context.Context, string, mailio.Ref) ([]byte, error)
	Forward(context.Context, []byte, string) error
}

type Service struct {
	cfg     Config
	mail    MailClient
	logger  *slog.Logger
	conn    *sql.DB
	queries *db.Queries
	client  *river.Client[*sql.Tx]
}

const (
	scanQueue    = "scan"
	forwardQueue = "forward"
)

// Open migrates the database and configures a queue. It does not start workers
// or perform any network I/O.
func Open(ctx context.Context, cfg Config, mail MailClient, logger *slog.Logger) (*Service, error) {
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	if mail == nil {
		return nil, errors.New("mail client is required")
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	conn, err := openDatabase(ctx, cfg.DBPath, false)
	if err != nil {
		return nil, err
	}
	ready := false
	defer func() {
		if !ready {
			_ = conn.Close()
		}
	}()
	if err := migrateApp(ctx, conn); err != nil {
		return nil, fmt.Errorf("migrate transfer database: %w", err)
	}
	if err := bindMailbox(ctx, conn, cfg); err != nil {
		return nil, fmt.Errorf("bind transfer database: %w", err)
	}
	driver := riversqlite.New(conn)
	migrator, err := rivermigrate.New(driver, &rivermigrate.Config{Logger: logger})
	if err != nil {
		return nil, fmt.Errorf("initialize River migrator: %w", err)
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		return nil, fmt.Errorf("migrate River database: %w", err)
	}

	svc := &Service{cfg: cfg, mail: mail, logger: logger, conn: conn, queries: db.New(conn)}
	workers := river.NewWorkers()
	river.AddWorker(workers, &scanWorker{service: svc})
	river.AddWorker(workers, &forwardWorker{service: svc})
	client, err := river.NewClient(driver, &river.Config{
		Logger:               logger,
		Workers:              workers,
		JobTimeout:           cfg.JobTimeout,
		RescueStuckJobsAfter: cfg.JobTimeout + time.Minute,
		SoftStopTimeout:      10 * time.Second,
		Queues: map[string]river.QueueConfig{
			scanQueue:    {MaxWorkers: 1},
			forwardQueue: {MaxWorkers: 1},
		},
		PeriodicJobs: []*river.PeriodicJob{
			river.NewPeriodicJob(river.PeriodicInterval(cfg.PollInterval), func() (river.JobArgs, *river.InsertOpts) {
				return scanArgs{}, nil
			}, &river.PeriodicJobOpts{ID: "scan_mailbox", RunOnStart: true}),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("initialize River client: %w", err)
	}
	svc.client = client
	ready = true
	return svc, nil
}

func validateConfig(cfg Config) error {
	if strings.TrimSpace(cfg.DBPath) == "" || strings.TrimSpace(cfg.SourceEmail) == "" || strings.TrimSpace(cfg.DestinationEmail) == "" || strings.TrimSpace(cfg.Mailbox) == "" {
		return errors.New("database path, source email, destination email and mailbox are required")
	}
	if strings.EqualFold(cfg.SourceEmail, cfg.DestinationEmail) {
		return errors.New("source and destination addresses must differ")
	}
	if cfg.PollInterval < time.Second {
		return errors.New("poll interval must be at least one second")
	}
	if cfg.BatchSize == 0 || cfg.BatchSize > 10000 {
		return errors.New("batch size must be between 1 and 10000")
	}
	if cfg.JobTimeout <= 0 || cfg.JobTimeout > 24*time.Hour {
		return errors.New("job timeout must be positive and no greater than 24 hours")
	}
	return nil
}

// Run blocks until the queue and mailbox watcher have stopped. When ctx is
// cancelled, River stops fetching, gives in-flight jobs time to finish and
// then cancels remaining work.
func (s *Service) Run(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return nil
	}
	if err := s.client.Start(ctx); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("start River client: %w", err)
	}

	// Keep IMAP reads independent of database writes. EXISTS is a scan hint,
	// not a message UID. A one-element channel coalesces notification bursts.
	watchCtx, cancelWatch := context.WithCancel(ctx)
	wake := make(chan struct{}, 1)
	var watchers sync.WaitGroup
	watchers.Go(func() {
		s.watchMailbox(watchCtx, func() {
			select {
			case wake <- struct{}{}:
			default:
			}
		})
	})
	watchers.Go(func() { s.enqueueIdleScans(watchCtx, wake) })
	<-s.client.Stopped()
	cancelWatch()
	watchers.Wait()
	if ctx.Err() == nil {
		return errors.New("river client stopped unexpectedly")
	}
	return nil
}

// Close releases the database. Call it after Run has returned.
func (s *Service) Close() error {
	return s.conn.Close()
}
