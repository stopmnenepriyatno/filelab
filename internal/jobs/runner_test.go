package jobs

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filelab/internal/storage"
)

// The runner tests drive real child processes: /bin/sh scripts play the
// role of the handler, so start, wait, kill and exit-code paths are the
// production ones, not stubs.

// scriptBody resolves the -data-dir argument the runner passes.
const scriptGetDataDir = `dir=""
prev=""
for a in "$@"; do
  if [ "$prev" = "-data-dir" ]; then dir="$a"; fi
  prev="$a"
done
`

func writeHandler(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "handler.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+scriptGetDataDir+body), 0o755); err != nil {
		t.Fatalf("write handler: %v", err)
	}
	return path
}

// successHandler mimics the real child: results go to the job directory
// under the two final names.
func successHandler(t *testing.T) string {
	return writeHandler(t, `
mkdir -p "$dir"
printf 'fake wav bytes' > "$dir/mix.wav"
printf '{}' > "$dir/report.json"
exit 0
`)
}

type runnerHarness struct {
	store   *storage.Store
	dataDir string
	runner  *Runner
}

func newHarness(t *testing.T, handler string, tune func(*Config)) *runnerHarness {
	t.Helper()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "queue.db")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	dataDir := filepath.Join(dir, "data")
	cfg := Config{
		Store:        store,
		DBPath:       dbPath,
		DataDir:      dataDir,
		HandlerPath:  handler,
		PollInterval: 50 * time.Millisecond,
		Lease:        5 * time.Second,
		JobTimeout:   6 * time.Second,
		ExitWhenIdle: true,
		Log:          log.New(os.Stderr, "test-worker ", log.Ltime|log.Lmsgprefix),
	}
	if tune != nil {
		tune(&cfg)
	}
	runner, err := NewRunner(cfg)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	return &runnerHarness{store: store, dataDir: dataDir, runner: runner}
}

func (h *runnerHarness) createJob(t *testing.T) *storage.Job {
	t.Helper()
	job, err := h.store.CreateJob(context.Background(), Kind, `{}`,
		[]storage.Input{
			{Role: storage.RoleWAV, Path: "/nonexistent/a.wav"},
			{Role: storage.RoleWAV, Path: "/nonexistent/b.wav"},
			{Role: storage.RoleOffsets, Path: "/nonexistent/offsets.json"},
		})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	return job
}

// waitForJob polls until the job reaches a terminal state or the deadline.
func (h *runnerHarness) waitForTerminal(t *testing.T, id string) *storage.Job {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		job, err := h.store.GetJob(context.Background(), id)
		if err != nil {
			t.Fatalf("GetJob %s: %v", id, err)
		}
		if job.State == storage.StateSucceeded || job.State == storage.StateFailed {
			return job
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s still %s after 10s", id, job.State)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (h *runnerHarness) waitForRunning(t *testing.T, id string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		job, err := h.store.GetJob(context.Background(), id)
		if err != nil {
			t.Fatalf("GetJob %s: %v", id, err)
		}
		if job.State == storage.StateRunning {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s never reached running (state %s)", id, job.State)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func runToIdle(t *testing.T, h *runnerHarness) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := h.runner.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestRunnerCompletesJobAndRecordsResult(t *testing.T) {
	h := newHarness(t, successHandler(t), nil)
	job := h.createJob(t)

	runToIdle(t, h)

	got := h.waitForTerminal(t, job.ID)
	if got.State != storage.StateSucceeded {
		t.Fatalf("state = %s (%s %s), want succeeded", got.State, got.ErrorCode, got.ErrorMessage)
	}
	wantWAV := filepath.Join(h.dataDir, job.ID, ResultWAVName)
	wantReport := filepath.Join(h.dataDir, job.ID, ResultReportName)
	if got.Result == nil || got.Result.WAVPath != wantWAV || got.Result.ReportPath != wantReport {
		t.Fatalf("recorded result = %+v, want paths under %s", got.Result, h.dataDir)
	}
	if got.Result.SizeBytes != fileSize(t, wantWAV) {
		t.Fatalf("recorded size %d, file has %d", got.Result.SizeBytes, fileSize(t, wantWAV))
	}
	if got.StartedAt == "" || got.FinishedAt == "" {
		t.Fatalf("timestamps: started=%q finished=%q", got.StartedAt, got.FinishedAt)
	}
	if got.WorkerID == "" {
		t.Fatal("worker id of the run was not kept on the row")
	}
}

func TestRunnerRecordsChildFailureWithReport(t *testing.T) {
	handler := writeHandler(t, `
mkdir -p "$dir"
printf 'bad offsets JSON: decode failed' > "$dir/child-report.txt"
exit 1
`)
	h := newHarness(t, handler, nil)
	job := h.createJob(t)

	runToIdle(t, h)

	got := h.waitForTerminal(t, job.ID)
	if got.State != storage.StateFailed || got.ErrorCode != CodeChildFailed {
		t.Fatalf("job = %s/%s, want failed/%s", got.State, got.ErrorCode, CodeChildFailed)
	}
	if !strings.Contains(got.ErrorMessage, "decode failed") {
		t.Fatalf("error message %q must carry the child report text", got.ErrorMessage)
	}
}

func TestRunnerFallsBackToStderrWhenNoReport(t *testing.T) {
	handler := writeHandler(t, `
echo "handler exploded here" >&2
exit 3
`)
	h := newHarness(t, handler, nil)
	job := h.createJob(t)

	runToIdle(t, h)

	got := h.waitForTerminal(t, job.ID)
	if got.State != storage.StateFailed {
		t.Fatalf("state = %s, want failed", got.State)
	}
	if !strings.Contains(got.ErrorMessage, "handler exploded here") {
		t.Fatalf("message %q must fall back to captured stderr", got.ErrorMessage)
	}
}

func TestRunnerMarksKilledChildCrashed(t *testing.T) {
	handler := writeHandler(t, `
kill -9 $$
`)
	h := newHarness(t, handler, nil)
	job := h.createJob(t)

	runToIdle(t, h)

	got := h.waitForTerminal(t, job.ID)
	if got.State != storage.StateFailed || got.ErrorCode != CodeCrashed {
		t.Fatalf("job = %s/%s, want failed/%s", got.State, got.ErrorCode, CodeCrashed)
	}
	if !strings.Contains(strings.ToLower(got.ErrorMessage), "kill") {
		t.Fatalf("crash message %q should name the signal", got.ErrorMessage)
	}
}

func TestRunnerEnforcesJobTimeout(t *testing.T) {
	handler := writeHandler(t, `
sleep 30
`)
	h := newHarness(t, handler, func(c *Config) {
		c.JobTimeout = 300 * time.Millisecond
	})
	job := h.createJob(t)

	started := time.Now()
	runToIdle(t, h)

	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("timeout not enforced promptly: %s", elapsed)
	}
	got := h.waitForTerminal(t, job.ID)
	if got.State != storage.StateFailed || got.ErrorCode != CodeTimeout {
		t.Fatalf("job = %s/%s, want failed/%s", got.State, got.ErrorCode, CodeTimeout)
	}
}

// TestRunnerNeverExceedsMaxParallel checks the queue limit where a plain
// "it ran" test cannot see: the children report their own start and end,
// and the merged event log says how many ran at once.
func TestRunnerNeverExceedsMaxParallel(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "events.log")
	t.Setenv("FILELAB_EVENT_LOG", logPath)

	handler := writeHandler(t, `
mkdir -p "$dir"
echo "start $$" >> "$FILELAB_EVENT_LOG"
sleep 0.4
echo "end $$" >> "$FILELAB_EVENT_LOG"
printf 'x' > "$dir/mix.wav"
printf '{}' > "$dir/report.json"
exit 0
`)

	const jobs = 4
	const maxParallel = 2

	h := newHarness(t, handler, func(c *Config) { c.MaxParallel = maxParallel })
	ids := make([]string, 0, jobs)
	for i := 0; i < jobs; i++ {
		ids = append(ids, h.createJob(t).ID)
	}

	runToIdle(t, h)

	for _, id := range ids {
		if got := h.waitForTerminal(t, id); got.State != storage.StateSucceeded {
			t.Fatalf("job %s = %s/%s %s", id, got.State, got.ErrorCode, got.ErrorMessage)
		}
	}

	payload, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read event log: %v", err)
	}
	var active, peak = 0, 0
	lines := strings.Split(strings.TrimSpace(string(payload)), "\n")
	if len(lines) != 2*jobs {
		t.Fatalf("event log has %d lines, want %d", len(lines), 2*jobs)
	}
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("bad event line %q", line)
		}
		kind := fields[0]
		switch kind {
		case "start":
			active++
			if active > peak {
				peak = active
			}
		case "end":
			active--
		default:
			t.Fatalf("bad event line %q", line)
		}
		if active > maxParallel {
			t.Fatalf("%d children ran at once, limit is %d (%s)", active, maxParallel, line)
		}
	}
	if active != 0 {
		t.Fatalf("unbalanced event log, %d children never reported end", active)
	}
	if peak != maxParallel {
		t.Fatalf("peak parallelism was %d; with %d short jobs the limit %d should have been used",
			peak, jobs, maxParallel)
	}
}

// TestRunnerRecoveryInterruptsExpiredJob exercises the crash-recovery path
// end to end: the lease of a live child is pushed into the past (what a
// dead worker's lease looks like to the recovery pass), the runner's own
// recovery must fail the job as interrupted, and neither the late renewal
// nor the late success of the child may resurrect it.
func TestRunnerRecoveryInterruptsExpiredJob(t *testing.T) {
	handler := writeHandler(t, `
sleep 2
mkdir -p "$dir"
printf 'x' > "$dir/mix.wav"
printf '{}' > "$dir/report.json"
exit 0
`)
	h := newHarness(t, handler, nil)
	job := h.createJob(t)

	// Start the worker first; the claim and lease then look exactly like a
	// worker that died after taking this job.
	done := make(chan error, 1)
	go func() { done <- h.runner.Run(context.Background()) }()

	h.waitForRunning(t, job.ID)

	// Simulate the dead worker: its lease is already behind us.
	if _, err := h.store.DB().ExecContext(context.Background(),
		`UPDATE jobs SET lease_expires_at = ? WHERE id = ?`,
		time.Now().UTC().Add(-time.Hour).Format(storage.TimeLayout), job.ID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := h.store.GetJob(context.Background(), job.ID)
		if err != nil {
			t.Fatalf("GetJob: %v", err)
		}
		if got.State == storage.StateFailed && got.ErrorCode == storage.CodeInterrupted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job stayed %s/%s, want failed/interrupted", got.State, got.ErrorCode)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// The child was still sleeping when recovery fired: whatever it decides
	// to do afterwards, the row stays failed/interrupted.
	time.Sleep(2500 * time.Millisecond)
	got, err := h.store.GetJob(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("GetJob after child finished: %v", err)
	}
	if got.State != storage.StateFailed || got.ErrorCode != storage.CodeInterrupted {
		t.Fatalf("recovered job drifted to %s/%s", got.State, got.ErrorCode)
	}

	// With the queue empty and no children left, Run must now return on
	// its own (ExitWhenIdle).
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not exit after the job was recovered")
	}
}

// TestRunnerShutdownInterruptsRunningJob checks the graceful path: the
// process gets a cancellation, kills its child, and records interrupted
// immediately instead of leaving the row for the lease.
func TestRunnerShutdownInterruptsRunningJob(t *testing.T) {
	handler := writeHandler(t, `
sleep 30
`)
	h := newHarness(t, handler, func(c *Config) { c.ExitWhenIdle = false })
	job := h.createJob(t)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.runner.Run(ctx) }()

	h.waitForRunning(t, job.ID)
	time.Sleep(200 * time.Millisecond) // let the lease renewal settle
	cancel()

	select {
	case err := <-done:
		if err != nil && ctx.Err() == nil {
			t.Fatalf("Run returned %v without cancellation", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}

	got, err := h.store.GetJob(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if got.State != storage.StateFailed || got.ErrorCode != storage.CodeInterrupted {
		t.Fatalf("job after shutdown = %s/%s, want failed/interrupted", got.State, got.ErrorCode)
	}
}

func TestNewRunnerValidatesConfig(t *testing.T) {
	dir := t.TempDir()
	store, err := storage.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	base := func() Config {
		return Config{
			Store:   store,
			DBPath:  filepath.Join(dir, "db.sqlite"),
			DataDir: filepath.Join(dir, "data"),
		}
	}

	if _, err := NewRunner(base()); err != nil {
		t.Fatalf("defaults must validate: %v", err)
	}

	bad := []struct {
		name  string
		tweak func(*Config)
	}{
		{"no store", func(c *Config) { c.Store = nil }},
		{"no db path", func(c *Config) { c.DBPath = "" }},
		{"no data dir", func(c *Config) { c.DataDir = "" }},
		{"zero parallel", func(c *Config) { c.MaxParallel = -1 }},
		{"timeout above lease", func(c *Config) {
			c.Lease = 3 * time.Second
			c.JobTimeout = 30 * time.Second
		}},
		{"tiny lease", func(c *Config) { c.Lease = time.Second }},
		{"poll too fast", func(c *Config) { c.PollInterval = time.Millisecond }},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			cfg.Lease = 3 * time.Second // the "defaults" are lease 3m/timeout 5m
			cfg.JobTimeout = 3 * time.Second
			tc.tweak(&cfg)
			if _, err := NewRunner(cfg); err == nil {
				t.Errorf("%s: NewRunner accepted %+v", tc.name, cfg)
			}
		})
	}

	// The child handler must exist as an executable path; NewRunner does
	// not stat it (that is exec's job at spawn time), but it must fall back
	// to the running binary when no explicit path is given.
	cfg := base()
	cfg.Lease = 3 * time.Second
	cfg.JobTimeout = 3 * time.Second
	runner, err := NewRunner(cfg)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	if runner.cfg.HandlerPath == "" {
		t.Fatal("HandlerPath defaulted to nothing")
	}
	if runner.cfg.WorkerID == "" {
		t.Fatal("WorkerID defaulted to nothing")
	}
}

// TestChildRunRefusesUnclaimedJob pins the child contract: only a job in
// state running may be mixed by a child.
func TestChildRunRefusesUnclaimedJob(t *testing.T) {
	dir := t.TempDir()
	store, err := storage.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	job, err := store.CreateJob(context.Background(), Kind, `{}`, []storage.Input{
		{Role: storage.RoleWAV, Path: "/a.wav"},
		{Role: storage.RoleWAV, Path: "/b.wav"},
		{Role: storage.RoleOffsets, Path: "/offsets.json"},
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	dataDir := filepath.Join(dir, "out")
	if err := ChildRun(context.Background(), store, job.ID, dataDir); err == nil {
		t.Fatal("ChildRun mixed a job that was still queued")
	}

	// And an unknown id must fail, not panic.
	if err := ChildRun(context.Background(), store, "ffffffff", dataDir); err == nil {
		t.Fatal("ChildRun accepted a nonexistent job")
	}
}
