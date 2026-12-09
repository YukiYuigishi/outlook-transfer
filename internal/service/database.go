package service

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"github.com/yukiyuigishi/outlook-transfer/internal/service/db"
	_ "modernc.org/sqlite"
)

//go:embed migrations/001_initial.sql
var initialSchema string

// openDatabase uses a file URI so path characters cannot inadvertently be
// interpreted as SQLite connection parameters.
func openDatabase(ctx context.Context, path string, readOnly bool) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	if !readOnly {
		if err := os.MkdirAll(filepath.Dir(abs), 0700); err != nil {
			return nil, fmt.Errorf("create database directory: %w", err)
		}
		if err := ensurePrivateDatabase(abs); err != nil {
			return nil, err
		}
	}

	params := url.Values{}
	params.Add("_pragma", "busy_timeout(5000)")
	params.Add("_pragma", "foreign_keys(ON)")
	params.Add("_pragma", "temp_store(MEMORY)")
	if readOnly {
		params.Set("mode", "ro")
	} else {
		params.Add("_pragma", "journal_mode(WAL)")
		params.Add("_pragma", "synchronous(FULL)")
		params.Set("_txlock", "immediate")
	}
	dsn := (&url.URL{Scheme: "file", Path: abs, RawQuery: params.Encode()}).String()
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	// River's SQLite driver recommends a single connection to serialize writes.
	// Network calls must always run outside a database transaction.
	conn.SetMaxOpenConns(1)
	conn.SetMaxIdleConns(1)
	if err := conn.PingContext(ctx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	return conn, nil
}

func ensurePrivateDatabase(path string) error {
	// Create with restrictive permissions. O_EXCL ensures we don't open an
	// existing symlink, non-regular file or permissive database accidentally.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	switch {
	case err == nil:
		if err := file.Close(); err != nil {
			return fmt.Errorf("close database file: %w", err)
		}
	case !errors.Is(err, os.ErrExist):
		return fmt.Errorf("create database: %w", err)
	}

	// WAL/SHM/journal files may also contain database metadata. SQLite will
	// create private sidecars itself, but reject an unsafe pre-existing file.
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		info, err := os.Lstat(path + suffix)
		if suffix != "" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect database file: %w", err)
		}
		if !info.Mode().IsRegular() {
			return errors.New("database and sidecar files must be regular files, not symlinks")
		}
		if info.Mode().Perm()&0077 != 0 {
			return errors.New("database and sidecar files must be private (mode 0600)")
		}
	}
	return nil
}

func migrateApp(ctx context.Context, conn *sql.DB) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS transfer_schema_migrations (version INTEGER PRIMARY KEY)`); err != nil {
		return err
	}
	var current int
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(version), 0) FROM transfer_schema_migrations`).Scan(&current); err != nil {
		return err
	}
	// Keep these in version order; each SQL file also forms the sqlc schema.
	migrations := []string{initialSchema}
	if current > len(migrations) || current < 0 {
		return errors.New("unsupported transfer database schema version")
	}
	for i := current; i < len(migrations); i++ {
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO transfer_schema_migrations (version) VALUES (?)`, i+1); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// A database belongs to one source, destination and mailbox. Refuse a changed
// configuration rather than allowing old queued UIDs to be delivered elsewhere.
func bindMailbox(ctx context.Context, conn *sql.DB, cfg Config) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	queries := db.New(tx)
	if err := queries.EnsureMailboxState(ctx, db.EnsureMailboxStateParams{
		SourceEmail: cfg.SourceEmail, DestinationEmail: cfg.DestinationEmail, Mailbox: cfg.Mailbox,
	}); err != nil {
		return err
	}
	state, err := queries.GetMailboxState(ctx)
	if err != nil {
		return err
	}
	if state.SourceEmail != cfg.SourceEmail || state.DestinationEmail != cfg.DestinationEmail || state.Mailbox != cfg.Mailbox {
		return errors.New("database belongs to a different source, destination or mailbox; choose a separate database")
	}
	return tx.Commit()
}

// Status reports transfer metadata, never message contents or credentials.
type Status struct {
	UIDValidity uint32 `json:"uid_validity"`
	LastUID     uint32 `json:"last_uid"`
	Pending     int64  `json:"pending"`
	Forwarded   int64  `json:"forwarded"`
	Skipped     int64  `json:"skipped"`
	Failed      int64  `json:"failed"`
}

// ReadStatus opens an existing database read-only; it never creates a database
// or starts a queue worker. Counts include all UIDVALIDITY generations.
func ReadStatus(ctx context.Context, dbPath string) (Status, error) {
	if dbPath == "" {
		return Status{}, errors.New("database path is required")
	}
	conn, err := openDatabase(ctx, dbPath, true)
	if err != nil {
		return Status{}, err
	}
	defer conn.Close()
	// The cursor and delivery counts must describe the same snapshot.
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Status{}, err
	}
	defer tx.Rollback()
	queries := db.New(tx)
	state, err := queries.GetMailboxState(ctx)
	if err != nil {
		return Status{}, fmt.Errorf("read mailbox state: %w", err)
	}
	counts, err := queries.CountDeliveriesByStatus(ctx)
	if err != nil {
		return Status{}, fmt.Errorf("count deliveries: %w", err)
	}
	status := Status{UIDValidity: uint32(state.UidValidity), LastUID: uint32(state.LastUid)}
	for _, count := range counts {
		switch count.Status {
		case "pending":
			status.Pending = count.Count
		case "forwarded":
			status.Forwarded = count.Count
		case "skipped":
			status.Skipped = count.Count
		case "failed":
			status.Failed = count.Count
		}
	}
	return status, tx.Commit()
}
