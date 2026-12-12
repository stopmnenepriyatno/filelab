package storage

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
)

// TestConcurrentMigrationOnFreshDatabase covers the first-run race: the
// API and the worker start at the same instant against a database file
// that does not exist yet. Reading the applied-migration set happens
// before the write lock is taken, so naive code lets both processes run
// 0001_init.sql and the loser dies on "table already exists". The apply
// transaction re-checks the version under the IMMEDIATE write lock, so
// exactly one process may create the schema.
func TestConcurrentMigrationOnFreshDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "first-run.db")

	const openers = 6
	var wg sync.WaitGroup
	stores := make([]*Store, openers)
	errs := make([]error, openers)

	start := make(chan struct{})
	for i := 0; i < openers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			store, err := Open(path)
			stores[i], errs[i] = store, err
		}(i)
	}
	close(start)
	wg.Wait()

	for i := 0; i < openers; i++ {
		if errs[i] != nil {
			t.Fatalf("opener %d failed the migration race: %v", i, errs[i])
		}
		if stores[i] == nil {
			t.Fatalf("opener %d has no store", i)
		}
		defer stores[i].Close()
	}

	ctx := context.Background()

	// The file must exist and hold exactly one recorded migration, not
	// one per participant.
	var applied int
	if err := stores[0].db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if applied != 1 {
		t.Fatalf("schema_migrations holds %d rows, want exactly 1 for %d concurrent openers",
			applied, openers)
	}

	// Every handle must see a usable schema: write through one, read
	// through another.
	job, err := stores[3].CreateJob(ctx, KindForTest, `{}`, sampleInputs(t))
	if err != nil {
		t.Fatalf("CreateJob through opener 3: %v", err)
	}
	got, err := stores[1].GetJob(ctx, job.ID)
	if err != nil {
		t.Fatalf("GetJob through opener 1: %v", err)
	}
	if got.ID != job.ID {
		t.Fatalf("read %s, wrote %s", got.ID, job.ID)
	}
}
