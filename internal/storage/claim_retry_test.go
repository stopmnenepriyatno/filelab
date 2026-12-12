package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// TestClaimJobRetryAfterBusyCommit models the transaction retry that
// inTx performs: a plain SQLITE_BUSY can surface as late as COMMIT, so
// the first attempt may pick job A, mark it running and still be rolled
// back. The retry must publish only what the committing attempt actually
// claimed — a stale id from the rolled-back attempt would hand the runner
// a job it never claimed (here: the other worker "thief" owns it).
//
// The busy condition is produced deterministically: the database runs in
// rollback-journal mode with busy_timeout=0 for the claimant, and a
// separate reader connection holds a read transaction open across the
// claimant's first two COMMITs (COMMIT needs EXCLUSIVE and fails at once
// against the reader's SHARED lock). A second worker drains the queue in
// the backoff window, so the third and final attempt claims nothing;
// after the fix it returns (nil, nil), before the fix it returned the
// first attempt's job id.
func TestClaimJobRetryAfterBusyCommit(t *testing.T) {
	const claimant = "retry-worker"
	const thief = "thief-worker"

	path := filepath.Join(t.TempDir(), "busy-retry.db")

	// Schema (and seed data) through the regular store, then close it:
	// the claimant handle converts the file to rollback-journal mode on
	// its first connect, where a COMMIT can genuinely answer SQLITE_BUSY
	// against a reader.
	base, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	ids := make([]string, 3)
	for i := range ids {
		job, err := base.CreateJob(context.Background(), KindForTest, `{}`, sampleInputs(t))
		if err != nil {
			base.Close()
			t.Fatalf("seed job %d: %v", i, err)
		}
		ids[i] = job.ID
	}
	base.Close()

	// The claimant: IMMEDIATE transactions, busy_timeout=0 so a locked
	// COMMIT fails immediately and inTx retries instead of waiting.
	claimantDB := openRaw(t, path, "_journal_mode=DELETE&_busy_timeout=0&_txlock=immediate")
	defer claimantDB.Close()
	claimantStore := &Store{db: claimantDB}

	// The reader: BEGIN + SELECT parks a SHARED read lock on the file;
	// every COMMIT attempted while it is open fails with SQLITE_BUSY.
	reader := openRaw(t, path, "_busy_timeout=0")
	ctx := context.Background()
	rtx, err := reader.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("reader begin: %v", err)
	}
	var n int
	if err := rtx.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs`).Scan(&n); err != nil {
		rtx.Rollback()
		reader.Close()
		t.Fatalf("reader select: %v", err)
	}

	// Release the read lock after 80 ms: the claimant's attempt schedule
	// is backoff-bound (~t+2ms, ~t+42ms, ~t+122ms), so the release lands
	// between attempt 2 (must still fail) and attempt 3 (must succeed).
	// The sleep is a floor, never an early release, which keeps the test
	// failure-tolerant under scheduler load.
	release := make(chan struct{})
	go func() {
		time.Sleep(80 * time.Millisecond)
		_ = rtx.Commit()
		_ = reader.Close()
		close(release)
	}()

	type claimResult struct {
		job *Job
		err error
	}
	claims := make(chan claimResult, 1)
	go func() {
		job, err := claimantStore.ClaimJob(ctx, claimant, time.Minute)
		claims <- claimResult{job, err}
	}()

	// Let attempts 1 and 2 burn out against the reader, then a second
	// worker takes the whole queue: by attempt 3 nothing is queued.
	time.Sleep(50 * time.Millisecond)
	<-release
	thiefDB := openRaw(t, path, "_busy_timeout=10000&_txlock=immediate")
	defer thiefDB.Close()
	thiefStore := &Store{db: thiefDB}
	for i := 0; i < 3; i++ {
		if _, err := thiefStore.ClaimJob(ctx, thief, time.Minute); err != nil {
			t.Fatalf("thief claim %d: %v", i, err)
		}
	}

	res := <-claims
	if res.err != nil {
		// Tolerated degradation under heavy scheduler load: if the last
		// attempt itself lost the lock, ClaimJob returns no job at all
		// and no stale id can escape. Anything else than a busy failure
		// is still a bug.
		if !isBusy(res.err) {
			t.Fatalf("claim: unexpected error %v", res.err)
		}
		if res.job != nil {
			t.Fatalf("claim returned job %s together with error %v", res.job.ID, res.err)
		}
		t.Logf("claimant lost all three attempts to lock contention: schedule drifted, still safe")
		return
	}
	if res.job == nil {
		// The scheduled shape: the final attempt claimed nothing.
		return
	}
	// A returned job must have been claimed by THIS call. Getting the
	// (rolled-back) first attempt's id — now owned by the thief — is the
	// bug this test pins down.
	if res.job.WorkerID != claimant || res.job.State != StateRunning {
		t.Fatalf("claim returned job %s as %s/%s, but this call never committed a claim"+
			" (stale id from a rolled-back attempt)", res.job.ID, res.job.State, res.job.WorkerID)
	}
}

// openRaw opens a handle with an explicit driver configuration; tests use
// it to step outside the production pragmas (WAL, long busy_timeout) and
// provoke lock conditions deterministically.
func openRaw(t *testing.T, path, options string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+path+"?"+options)
	if err != nil {
		t.Fatalf("open raw %q: %v", options, err)
	}
	// One connection so "this connection holds the lock" is a fact about
	// the whole handle, not about one connection out of a pool.
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		t.Fatalf("ping raw %q: %v", options, err)
	}
	return db
}
