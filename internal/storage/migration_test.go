package storage

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
)

// TestConcurrentMigrationOnFreshDatabase покрывает гонку первого запуска:
// API и worker стартуют в один момент против ещё не существующего файла
// базы. Чтение набора применённых миграций происходит до взятия
// писательского лока, поэтому наивный код даёт обоим процессам выполнить
// 0001_init.sql, и проигравший умирает на "table already exists".
// Транзакция применения перепроверяет версию под IMMEDIATE писательским
// лока, поэтому создать схему может ровно один процесс.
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

	// Файл обязан существовать и хранить ровно одну записанную миграцию, а
	// не по одной на каждого участника.
	var applied int
	if err := stores[0].db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if applied != 1 {
		t.Fatalf("schema_migrations holds %d rows, want exactly 1 for %d concurrent openers",
			applied, openers)
	}

	// Каждое соединение должно видеть рабочую схему: запись через одно,
	// чтение через другое.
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
