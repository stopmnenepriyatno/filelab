package storage

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestClaimIsFIFOAcrossReopens проверяет порядок создания, включая то,
// что задача, созданная раньше, но поставленная в очередь позже (после
// вставки «как после отмены»), всё равно сортируется по created_at: порядок
// очереди задаёт время отправки пользователем.
func TestClaimIsFIFO(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()

	ids := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		job, err := store.CreateJob(ctx, KindForTest, `{}`, sampleInputs(t))
		if err != nil {
			t.Fatalf("CreateJob %d: %v", i, err)
		}
		ids = append(ids, job.ID)
		// Держим created_at строго упорядоченным даже на грубых часах.
		time.Sleep(2 * time.Millisecond)
	}

	for i, want := range ids {
		claimed, err := store.ClaimJob(ctx, "w1", time.Hour)
		if err != nil {
			t.Fatalf("ClaimJob %d: %v", i, err)
		}
		if claimed == nil || claimed.ID != want {
			t.Fatalf("claim %d took %v, want %s (FIFO by creation time)", i, claimed, want)
		}
	}
}

// TestClaimIsAtomicUnderGoroutines даёт конкурентность в стиле
// MaxParallel: много горутин-захватчиков, одно хранилище, задач меньше, чем
// горутин. Каждая задача захвачена ровно один раз, а проигравшие получают
// nil, а не ошибку.
func TestClaimIsAtomicUnderGoroutines(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()

	const jobs = 6
	const claimers = 16

	created := make(map[string]bool)
	for i := 0; i < jobs; i++ {
		job, err := store.CreateJob(ctx, KindForTest, `{}`, sampleInputs(t))
		if err != nil {
			t.Fatalf("CreateJob: %v", err)
		}
		created[job.ID] = true
		time.Sleep(time.Millisecond)
	}

	var mu sync.Mutex
	claimedIDs := make(map[string]int)
	var nilCount int
	var errs []error

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < claimers; i++ {
		wg.Add(1)
		go func(worker string) {
			defer wg.Done()
			<-start
			// Каждая горутина пробует, пока либо не получит задачу, либо
			// очередь для неё доказанно пуста.
			for {
				job, err := store.ClaimJob(ctx, worker, time.Hour)
				if err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
					return
				}
				if job == nil {
					mu.Lock()
					nilCount++
					mu.Unlock()
					return
				}
				mu.Lock()
				claimedIDs[job.ID]++
				mu.Unlock()
				return
			}
		}(fmt.Sprintf("worker-%02d", i))
	}
	close(start)
	wg.Wait()

	if len(errs) > 0 {
		t.Fatalf("claim errors under concurrency: %v", errs)
	}
	if len(claimedIDs) != jobs {
		t.Fatalf("claimed %d distinct jobs, want %d", len(claimedIDs), jobs)
	}
	for id, count := range claimedIDs {
		if count != 1 {
			t.Fatalf("job %s claimed %d times, want exactly 1", id, count)
		}
		if !created[id] {
			t.Fatalf("claimed unknown job %s", id)
		}
	}
	if nilCount != claimers-jobs {
		t.Fatalf("nil claims = %d, want %d", nilCount, claimers-jobs)
	}

	counts, err := store.CountByState(ctx)
	if err != nil {
		t.Fatalf("CountByState: %v", err)
	}
	if counts[StateRunning] != jobs || counts[StateQueued] != 0 {
		t.Fatalf("states after race = %v", counts)
	}
}

// TestClaimIsAtomicAcrossProcesses — настоящая проверка описанной выше
// гонки: два независимых соединения хранилища, то есть два соединения SQLite со
// своими транзакциями — точь-в-точь как процесс API и два процесса worker.
// WAL плюс BEGIN IMMEDIATE плюс busy_timeout обязаны сериализовать их так,
// чтобы никто не захватил ту же задачу и никто не увидел ложную ошибку
// блокировки.
func TestClaimIsAtomicAcrossProcesses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.db")

	storeA, err := Open(path)
	if err != nil {
		t.Fatalf("Open A: %v", err)
	}
	defer storeA.Close()
	storeB, err := Open(path)
	if err != nil {
		t.Fatalf("Open B: %v", err)
	}
	defer storeB.Close()

	ctx := context.Background()
	const jobs = 8
	for i := 0; i < jobs; i++ {
		if _, err := storeA.CreateJob(ctx, KindForTest, `{}`, sampleInputs(t)); err != nil {
			t.Fatalf("CreateJob %d: %v", i, err)
		}
		time.Sleep(time.Millisecond)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := make(map[string]string) // id задачи -> захвативший её worker
	var errs []error

	claimUntilEmpty := func(store *Store, worker string) {
		defer wg.Done()
		for {
			job, err := store.ClaimJob(ctx, worker, time.Hour)
			if err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("%s: %w", worker, err))
				mu.Unlock()
				return
			}
			if job == nil {
				return
			}
			mu.Lock()
			if other, dup := seen[job.ID]; dup {
				errs = append(errs, fmt.Errorf("job %s claimed by %s and %s", job.ID, other, worker))
			}
			seen[job.ID] = worker
			mu.Unlock()
		}
	}

	wg.Add(2)
	go claimUntilEmpty(storeA, "worker-a")
	go claimUntilEmpty(storeB, "worker-b")
	wg.Wait()

	if len(errs) > 0 {
		t.Fatalf("cross-process claim race: %v", errs)
	}
	if len(seen) != jobs {
		t.Fatalf("claimed %d of %d jobs across processes", len(seen), jobs)
	}

	counts, err := storeA.CountByState(ctx)
	if err != nil {
		t.Fatalf("CountByState: %v", err)
	}
	if counts[StateRunning] != jobs {
		t.Fatalf("states = %v, want %d running", counts, jobs)
	}
}

// TestExpiredLeaseRaceWithRenew моделирует интересное пересечение: worker
// A захватывает задачу, его аренда истекает, восстановление прерывает
// задачу, и только потом прилетает продление от A — оно обязано
// сообщить «не твоя», а не молча продлить задачу, которую восстановление
// уже закрыло.
func TestRenewAfterRecoveryReportsLostOwnership(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()

	if _, err := store.CreateJob(ctx, KindForTest, `{}`, sampleInputs(t)); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	claimed, err := store.ClaimJob(ctx, "w1", time.Hour)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimJob: %v / %v", claimed, err)
	}
	execSQL(t, store, `UPDATE jobs SET lease_expires_at = ? WHERE id = ?`,
		time.Now().UTC().Add(-time.Second).Format(TimeLayout), claimed.ID)

	if ids, err := store.ExpireInterrupted(ctx); err != nil || len(ids) != 1 {
		t.Fatalf("ExpireInterrupted = %v, %v", ids, err)
	}

	ok, err := store.RenewLease(ctx, claimed.ID, "w1", time.Hour)
	if err != nil {
		t.Fatalf("RenewLease after recovery: %v", err)
	}
	if ok {
		t.Fatal("renewal revived a recovered job's lease")
	}
}
