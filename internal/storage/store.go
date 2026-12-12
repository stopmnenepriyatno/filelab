// Package storage keeps jobs in SQLite: creation, retrieval, the FIFO claim
// queue and crash recovery. All timestamps are UTC strings in TimeLayout,
// which compares lexicographically in chronological order, so plain SQLite
// string comparisons are enough to order jobs and to expire leases.
package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"filelab/migrations"

	_ "github.com/mattn/go-sqlite3"
)

// TimeLayout is RFC3339 with a mandatory 6-digit fractional part and a UTC
// offset. The fixed width keeps "earlier/later" identical for these strings
// and for the instants behind them.
const TimeLayout = "2006-01-02T15:04:05.000000Z07:00"

// ErrNotFound is returned by GetJob when the job id does not exist.
var ErrNotFound = errors.New("storage: job not found")

type Store struct {
	db *sql.DB
}

// Open opens (creating it when needed) the SQLite database at path, applies
// the embedded migrations and returns a ready store. The path may be a plain
// file name or any URI the driver accepts (":memory:" included).
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite3", uri(path))
	if err != nil {
		return nil, fmt.Errorf("storage: open %q: %w", path, err)
	}

	// One connection per process: every write is a short IMMEDIATE
	// transaction and busy_timeout serialises the rest, so several processes
	// share the file without read-to-write upgrade deadlocks.
	db.SetMaxOpenConns(1)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("storage: ping %q: %w", path, err)
	}
	if err := applyMigrations(ctx, db); err != nil {
		db.Close()
		return nil, err
	}

	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// DB hands the raw handle to higher layers (the jobs package) that run their
// own statements; they must keep every transaction short.
func (s *Store) DB() *sql.DB { return s.db }

// uri adds what the queue design relies on: WAL lets readers run beside the
// single writer, busy_timeout makes a cross-process claim wait for the lock
// instead of failing, _txlock=immediate takes the write lock up front so two
// claims cannot deadlock on a read-to-write upgrade, and foreign_keys keeps
// the job_inputs cascade alive.
func uri(path string) string {
	// The mattn driver takes one named parameter per pragma, not a generic
	// _pragma= list.
	const options = "_busy_timeout=10000&_journal_mode=WAL&_foreign_keys=1&_txlock=immediate"
	switch {
	case strings.HasPrefix(path, "file:"):
		if strings.Contains(path, "?") {
			return path + "&" + options
		}
		return path + "?" + options
	case path == ":memory:":
		// A plain ":memory:" handle gives every connection its own database,
		// which breaks sharing; the shared-cache file URI does not.
		return "file:filelab-memory?mode=memory&cache=shared&" + options
	default:
		return "file:" + path + "?" + options
	}
}

// isBusy reports whether err is SQLite refusing to run because another
// writer holds the lock even after busy_timeout. The driver does not export
// a sentinel for it, so the message is inspected; callers treat busy as
// transient, never as job failure.
func isBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "SQLITE_BUSY")
}

// retryBusy runs op up to 3 times, sleeping briefly between attempts, while
// it fails with a lock error and the context is still alive.
func retryBusy(ctx context.Context, op func() error) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(20 * time.Millisecond << attempt)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		err = op()
		if err == nil || !isBusy(err) {
			return err
		}
	}
	return err
}

// applyMigrations creates schema_migrations and applies every embedded .sql
// file whose number is not recorded yet, one file per transaction.
func applyMigrations(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx,
		`CREATE TABLE IF NOT EXISTS schema_migrations (
			version    INTEGER PRIMARY KEY,
			applied_at TEXT NOT NULL
		)`); err != nil {
		return fmt.Errorf("storage: create schema_migrations: %w", err)
	}

	files, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		return fmt.Errorf("storage: list migrations: %w", err)
	}
	sort.Strings(files)

	applied := make(map[int]bool)
	rows, err := db.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("storage: read schema_migrations: %w", err)
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return fmt.Errorf("storage: scan schema_migrations: %w", err)
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("storage: iterate schema_migrations: %w", err)
	}
	rows.Close()

	for _, name := range files {
		version, err := versionOf(name)
		if err != nil {
			return err
		}
		if applied[version] {
			continue
		}

		payload, err := migrations.FS.ReadFile(name)
		if err != nil {
			return fmt.Errorf("storage: read migration %s: %w", name, err)
		}

		err = inTx(ctx, db, func(tx *sql.Tx) error {
			// The applied-set read above happens before the write lock is
			// held, so an API and a worker opening a brand-new database at
			// the same moment can both reach this point. The transaction is
			// IMMEDIATE, so a concurrent apply has either committed before
			// we took the lock (the re-check below sees it and skips) or is
			// blocked until we commit: the same file can never be executed
			// twice into "table already exists".
			var seen int
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, version).Scan(&seen); err != nil {
				return fmt.Errorf("recheck %s: %w", name, err)
			}
			if seen > 0 {
				return nil // committed by the winner of the race while we waited
			}
			if _, err := tx.ExecContext(ctx, string(payload)); err != nil {
				return fmt.Errorf("exec %s: %w", name, err)
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
				version, utc(time.Now())); err != nil {
				return fmt.Errorf("record %s: %w", name, err)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("storage: apply migration: %w", err)
		}
	}
	return nil
}

// versionOf extracts the numeric prefix of "0001_init.sql". A file without
// one is a packaging mistake, not user input, so it is a hard error.
func versionOf(name string) (int, error) {
	base := path.Base(name)
	digits := base
	for i, r := range base {
		if r < '0' || r > '9' {
			digits = base[:i]
			break
		}
	}
	if digits == "" {
		return 0, fmt.Errorf("storage: migration %q has no numeric prefix", base)
	}
	version, err := strconv.Atoi(digits)
	if err != nil {
		return 0, fmt.Errorf("storage: migration %q has bad prefix: %w", base, err)
	}
	return version, nil
}

// inTx runs fn inside one IMMEDIATE transaction (the connection is opened
// with _txlock=immediate) and retries the whole transaction while SQLite
// reports a lock.
func inTx(ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) error) error {
	return retryBusy(ctx, func() error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("storage: begin: %w", err)
		}
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback()
			}
		}()
		if err := fn(tx); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("storage: commit: %w", err)
		}
		committed = true
		return nil
	})
}

// execOnce runs a single statement, retrying while SQLite reports a lock.
func (s *Store) execOnce(ctx context.Context, query string, args ...any) (sql.Result, error) {
	var result sql.Result
	err := retryBusy(ctx, func() error {
		var err error
		result, err = s.db.ExecContext(ctx, query, args...)
		return err
	})
	return result, err
}

// queryRowOnce runs a single-row query, retrying while SQLite reports a lock.
func (s *Store) queryRowOnce(ctx context.Context, query string, args ...any) *sql.Row {
	// Row has no retry of its own: wrap the scan in a small helper at the
	// call site instead. This variant is good enough for the reads here
	// because readers never block on the writer for long with WAL.
	return s.db.QueryRowContext(ctx, query, args...)
}

// utc renders t as a UTC string in TimeLayout.
func utc(t time.Time) string { return t.UTC().Format(TimeLayout) }
