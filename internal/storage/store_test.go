package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func openStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestOpenCreatesSchemaIsIdempotentAndKeepsData(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.db")

	store, err := Open(path)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}

	for _, table := range []string{"jobs", "job_inputs", "schema_migrations"} {
		var name string
		err := store.db.QueryRowContext(context.Background(),
			`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&name)
		if err != nil {
			t.Fatalf("table %s missing after Open: %v", table, err)
		}
	}

	job, err := store.CreateJob(context.Background(), KindForTest, `{}`, sampleInputs(t))
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Повторное открытие не должно ни заново выполнить миграцию 0001
	// (иначе дублирование таблиц убило бы его), ни потерять строку, ни
	// изменить состояния задач.
	store, err = Open(path)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer store.Close()

	loaded, err := store.GetJob(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("job lost after reopen: %v", err)
	}
	if loaded.State != StateQueued {
		t.Fatalf("state after reopen = %q, want queued", loaded.State)
	}

	var applied int
	if err := store.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if applied != 1 {
		t.Fatalf("migrations applied = %d, want exactly 1 after two Opens", applied)
	}
}

func TestOpenUsesWALAndForeignKeys(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()

	var mode string
	if err := store.db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatalf("journal_mode: %v", err)
	}
	if mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}

	var foreignKeys int
	if err := store.db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil {
		t.Fatalf("foreign_keys: %v", err)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d, want 1", foreignKeys)
	}
}

func TestMemoryStoreWorks(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:): %v", err)
	}
	defer store.Close()

	if _, err := store.CreateJob(context.Background(), KindForTest, `{}`, sampleInputs(t)); err != nil {
		t.Fatalf("CreateJob in memory store: %v", err)
	}
}

func TestTimestampsAreUTCAndOrdered(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()

	first, err := store.CreateJob(ctx, KindForTest, `{}`, sampleInputs(t))
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	second, err := store.CreateJob(ctx, KindForTest, `{}`, sampleInputs(t))
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	for _, job := range []*Job{first, second} {
		parsed, err := time.Parse(TimeLayout, job.CreatedAt)
		if err != nil {
			t.Fatalf("created_at %q does not parse as %s: %v", job.CreatedAt, TimeLayout, err)
		}
		if parsed.Location() != time.UTC {
			t.Fatalf("created_at %q is not UTC", job.CreatedAt)
		}
	}
	if first.CreatedAt >= second.CreatedAt {
		t.Fatalf("created_at must increase between creations: %q then %q",
			first.CreatedAt, second.CreatedAt)
	}
}

// sampleInputs строит валидный набор входов задачи темы 11.
func sampleInputs(t *testing.T) []Input {
	t.Helper()
	return []Input{
		{Role: RoleWAV, Path: filepath.Join(t.TempDir(), "a.wav")},
		{Role: RoleWAV, Path: filepath.Join(t.TempDir(), "b.wav")},
		{Role: RoleOffsets, Path: filepath.Join(t.TempDir(), "offsets.json")},
	}
}

// KindForTest — род задач, который используют тесты storage (jobs.Kind
// отсюда не импортируется: пакет jobs импортирует этот).
const KindForTest = "audio_mix"

// execer выполняет прямые запросы к хранилищу для подготовки теста.
func execSQL(t *testing.T, store *Store, query string, args ...any) {
	t.Helper()
	if _, err := store.db.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func queryLease(t *testing.T, store *Store, jobID string) (lease string, ok bool) {
	t.Helper()
	var value sql.NullString
	err := store.db.QueryRowContext(context.Background(),
		`SELECT lease_expires_at FROM jobs WHERE id = ?`, jobID).Scan(&value)
	if err != nil {
		t.Fatalf("read lease of %s: %v", jobID, err)
	}
	return value.String, value.Valid
}
