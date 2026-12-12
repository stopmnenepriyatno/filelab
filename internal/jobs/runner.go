package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"filelab/internal/storage"
)

// Job failure codes this runner produces; the text stored is English for
// the log, the user-facing wording is the web layer's job later.
const (
	CodeTimeout       = storage.CodeTimeout
	CodeCrashed       = storage.CodeCrashed
	CodeSpawnFailed   = storage.CodeSpawnFailed
	CodeLostLease     = storage.CodeLostLease
	CodeInterrupted   = storage.CodeInterrupted
	CodeMissingResult = storage.CodeMissingResult
	// CodeChildFailed labels a child that exited non-zero with its own
	// error (validation, bad WAV, offsets JSON): the message comes from the
	// child report or its captured stderr.
	CodeChildFailed = storage.CodeWorkerFailed
)

// Config configures a Runner. Zero durations and MaxParallel get defaults
// from DefaultConfig; NewRunner validates what is left.
type Config struct {
	Store    *storage.Store
	DBPath   string // the child opens the same database file
	DataDir  string // root of per-job output directories
	WorkerID string // unique per worker process; generated when empty

	MaxParallel  int           // concurrent children (default 1)
	PollInterval time.Duration // between claim attempts (default 1s)
	Lease        time.Duration // job lease, renewed while the child runs (default 3m)
	JobTimeout   time.Duration // hard per-job timeout, 0 keeps the default (5m)

	HandlerPath  string // executable for the child process (default: own binary)
	ExitWhenIdle bool   // return once the queue is empty and nothing runs
	Log          *log.Logger
}

// DefaultConfig is the shape a production worker runs with: one job at a
// time, a three-minute lease renewed every third of it, and a five-minute
// hard timeout. A crashed worker's jobs are recovered no later than one
// lease after the crash, and the API process never runs any of this.
func DefaultConfig() Config {
	return Config{
		MaxParallel:  1,
		PollInterval: time.Second,
		Lease:        3 * time.Minute,
		JobTimeout:   5 * time.Minute,
	}
}

// Runner claims queued jobs and gives each one a child process. Run returns
// when ctx is cancelled (after reaping the children) or, with ExitWhenIdle,
// once the queue drained and every child finished.
type Runner struct {
	cfg      Config
	workerID string
	active   int64 // children currently running, for the ExitWhenIdle test
}

func NewRunner(cfg Config) (*Runner, error) {
	if cfg.Store == nil {
		return nil, errors.New("jobs: runner needs a store")
	}
	if cfg.DBPath == "" {
		return nil, errors.New("jobs: runner needs the database path for children")
	}
	if cfg.DataDir == "" {
		return nil, errors.New("jobs: runner needs a data directory")
	}

	def := DefaultConfig()
	if cfg.MaxParallel == 0 {
		cfg.MaxParallel = def.MaxParallel
	}
	if cfg.PollInterval == 0 {
		cfg.PollInterval = def.PollInterval
	}
	if cfg.Lease == 0 {
		cfg.Lease = def.Lease
	}
	if cfg.JobTimeout == 0 {
		cfg.JobTimeout = def.JobTimeout
	}
	if cfg.WorkerID == "" {
		host, err := os.Hostname()
		if err != nil {
			host = "host"
		}
		cfg.WorkerID = fmt.Sprintf("%s-%d-%d", host, os.Getpid(), time.Now().UnixNano())
	}
	if cfg.HandlerPath == "" {
		self, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("jobs: cannot locate own binary for the child process: %w", err)
		}
		cfg.HandlerPath = self
	}
	if cfg.Log == nil {
		cfg.Log = log.New(os.Stderr, "worker ", log.LstdFlags|log.Lmsgprefix)
	}

	if cfg.MaxParallel < 1 {
		return nil, fmt.Errorf("jobs: MaxParallel must be >= 1, got %d", cfg.MaxParallel)
	}
	// A job longer than the lease is fine only because the runner renews
	// the lease every third of it; without room for renewals a long mix
	// would be declared interrupted while still running. The 3 s floor is
	// what lets component tests watch a renewal cycle in about a second;
	// production leases are minutes.
	if cfg.Lease < 3*time.Second || cfg.JobTimeout > 3*cfg.Lease {
		return nil, fmt.Errorf(
			"jobs: lease %s is too short for a job timeout of %s "+
				"(keep JobTimeout <= 3*Lease and Lease >= 3s)", cfg.Lease, cfg.JobTimeout)
	}
	if cfg.PollInterval < 10*time.Millisecond {
		return nil, fmt.Errorf("jobs: PollInterval %s would busy the database", cfg.PollInterval)
	}

	return &Runner{cfg: cfg, workerID: cfg.WorkerID}, nil
}

// Run is the worker loop: recover, then claim-while-free, then wait for the
// next tick. Every database problem is transient by construction: the store
// already retried locks, and anything left is logged and retried next tick
// rather than failing the worker.
func (r *Runner) Run(ctx context.Context) error {
	if ids, err := r.cfg.Store.ExpireInterrupted(ctx); err != nil {
		r.cfg.Log.Printf("startup recovery skipped: %v", err)
	} else if len(ids) > 0 {
		r.cfg.Log.Printf("startup recovery: %d interrupted job(s)", len(ids))
	}

	sem := make(chan struct{}, r.cfg.MaxParallel)
	ticker := time.NewTicker(r.cfg.PollInterval)
	defer ticker.Stop()

	for {
		if ids, err := r.cfg.Store.ExpireInterrupted(ctx); err != nil {
			r.cfg.Log.Printf("lease recovery: %v", err)
		} else if len(ids) > 0 {
			r.cfg.Log.Printf("lease recovery: %d job(s) interrupted", len(ids))
		}

	claimed:
		for {
			select {
			case sem <- struct{}{}:
			default:
				break claimed // all slots busy
			}

			job, err := r.cfg.Store.ClaimJob(ctx, r.workerID, r.cfg.Lease)
			if err != nil {
				<-sem
				if ctx.Err() != nil {
					break claimed
				}
				r.cfg.Log.Printf("claim failed: %v", err)
				break claimed // retry on the next tick
			}
			if job == nil {
				<-sem
				break claimed // queue empty for now
			}

			atomic.AddInt64(&r.active, 1)
			go func(job *storage.Job) {
				defer func() {
					atomic.AddInt64(&r.active, -1)
					<-sem
				}()
				r.runJob(ctx, job)
			}(job)
		}

		if ctx.Err() != nil {
			break
		}
		if r.cfg.ExitWhenIdle && atomic.LoadInt64(&r.active) == 0 {
			pending, err := r.cfg.Store.HasPending(ctx)
			if err != nil {
				r.cfg.Log.Printf("pending check failed: %v", err)
			} else if !pending {
				return nil
			}
		}

		select {
		case <-ctx.Done():
			// Children were started with this context, so cancelling it
			// already signalled them; wait for them to be reaped below.
		case <-ticker.C:
		}
		if ctx.Err() != nil {
			break
		}
	}

	// Graceful shutdown stop: every child is killed by the cancelled
	// context, runJob records the failure, and the lease of anything it
	// could not record expires on its own.
	done := make(chan struct{})
	go func() {
		// Wait reaps the children; Run must not return before their
		// finalizers wrote the database, otherwise a supervisor would see
		// 'running' rows that are actually finished.
		for {
			if atomic.LoadInt64(&r.active) == 0 {
				close(done)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		r.cfg.Log.Printf("shutdown: children still alive after 15s, leaving leases to expire")
	}
	return ctx.Err()
}

// runJob supervises one child: start, lease renewal, wait, then exactly one
// guarded database transition. The transition is the commit point of the
// job, which is why the results are fully renamed before it is attempted.
func (r *Runner) runJob(ctx context.Context, job *storage.Job) {
	dataDir := filepath.Join(r.cfg.DataDir, job.ID)

	// Child report from a previous lease attempt of this same runner cannot
	// exist (no retries yet), but clearing it keeps a stale file from being
	// mistaken for the current failure.
	_ = os.Remove(filepath.Join(dataDir, ChildReportName))

	// runCtx kills the child on shutdown or timeout; the finalize steps use
	// a detached context so a shutdown still records the outcome.
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	timedCtx := runCtx
	if r.cfg.JobTimeout > 0 {
		var cancelTimeout context.CancelFunc
		timedCtx, cancelTimeout = context.WithTimeout(runCtx, r.cfg.JobTimeout)
		defer cancelTimeout()
	}

	cmd := exec.CommandContext(timedCtx, r.cfg.HandlerPath,
		"-child",
		"-db", r.cfg.DBPath,
		"-data-dir", dataDir,
		"-job", job.ID,
	)
	// exec.CommandContext only ever kills the process it started. The
	// handler is a plain program today but a shell wrapper, a tool that
	// spawns helpers or a test script with `sleep &` all leave descendants
	// behind, so the child runs in its own process group and every kill
	// below addresses the whole group.
	setChildProcGroup(cmd)

	// stderr goes to a private temporary file, not a pipe: a pipe would
	// make cmd.Wait block until every grandchild (a mixed-in `sleep`, a
	// hung tool) closes its copy, so a killed child would linger in Wait
	// for the grandchild's full lifetime.
	stderrFile, fileErr := os.CreateTemp("", "filelab-child-stderr-")
	if fileErr != nil {
		r.fail(job, dataDir, CodeSpawnFailed, fmt.Sprintf("create stderr capture: %v", fileErr))
		return
	}
	defer func() {
		_ = stderrFile.Close()
		_ = os.Remove(stderrFile.Name())
	}()
	cmd.Stderr = stderrFile

	leaseLost := make(chan struct{})
	var lostOnce sync.Once
	stopRenew := make(chan struct{})
	go func() {
		ticker := time.NewTicker(r.cfg.Lease / 3)
		defer ticker.Stop()
		for {
			select {
			case <-stopRenew:
				return
			case <-ticker.C:
			}
			ok, err := r.cfg.Store.RenewLease(ctx, job.ID, r.workerID, r.cfg.Lease)
			if err != nil {
				r.cfg.Log.Printf("job %s: lease renew error: %v", job.ID, err)
				continue // transient: WAL readers cannot block us, locks already retried
			}
			if !ok {
				// The job is no longer ours (recovered or closed): stop the
				// child so two workers never run the same id at once.
				lostOnce.Do(func() {
					close(leaseLost)
					cancelRun()
				})
				return
			}
		}
	}()
	defer func() { close(stopRenew) }()

	if err := cmd.Start(); err != nil {
		r.fail(job, dataDir, CodeSpawnFailed, fmt.Sprintf("start handler: %v", err))
		return
	}

	// Group kill when the job timeout or a shutdown expires the context:
	// CommandContext itself only hits the group leader. Installed after
	// cmd.Start() so the pid read is ordered after exec filled it in.
	// Whatever the outcome, descendants must not outlive the supervision:
	// a normally exited child that leaked background work gets the same
	// group kill (usually a no-op that answers ESRCH).
	childPid := cmd.Process.Pid
	go func() {
		<-timedCtx.Done()
		killChildProcGroup(childPid)
	}()
	defer killChildProcGroup(childPid)

	waitErr := make(chan error, 1)
	go func() { waitErr <- cmd.Wait() }()

	var err error
	select {
	case err = <-waitErr:
	case <-leaseLost:
		<-waitErr
		r.fail(job, dataDir, CodeLostLease, "lease expired while the job ran; another worker may have taken the job over")
		return
	case <-ctx.Done():
		// Shutdown: the context cancels the child; collect it so no zombie
		// is left, then record the interruption.
		<-waitErr
		r.fail(job, dataDir, CodeInterrupted, "worker shut down while the job was running")
		return
	}

	if exit := exitCodeOf(err); exit == 0 {
		r.succeed(job, dataDir)
		return
	}

	message := readChildReport(dataDir)
	if message == "" {
		message = readTail(stderrFile, 4096)
	}
	if message == "" {
		message = fmt.Sprintf("handler exited with code %d", exitCodeOf(err))
	}
	code := CodeChildFailed
	if sig := signalOf(err); sig != "" {
		code = CodeCrashed
		message = fmt.Sprintf("handler killed by %s: %s", sig, message)
	}
	if errors.Is(err, context.DeadlineExceeded) || wasTimedOut(timedCtx, ctx, err) {
		code = CodeTimeout
		message = fmt.Sprintf("job exceeded the %s timeout: %s", r.cfg.JobTimeout, message)
	}
	r.fail(job, dataDir, code, message)
}

// succeed verifies the child's renamed results and commits the job. The
// files existing is not trusted blindly: the database must not point at
// paths that are not there when the HTTP layer later serves them.
func (r *Runner) succeed(job *storage.Job, dataDir string) {
	wavPath := filepath.Join(dataDir, ResultWAVName)
	reportPath := filepath.Join(dataDir, ResultReportName)

	info, err := os.Stat(wavPath)
	if err != nil {
		r.fail(job, dataDir, CodeMissingResult, fmt.Sprintf("handler exited cleanly but %s is missing: %v", ResultWAVName, err))
		return
	}
	if _, err := os.Stat(reportPath); err != nil {
		r.fail(job, dataDir, CodeMissingResult, fmt.Sprintf("handler exited cleanly but %s is missing: %v", ResultReportName, err))
		return
	}

	done, err := r.finalizeDetached(job, storage.StateSucceeded, &storage.Result{
		WAVPath:    wavPath,
		ReportPath: reportPath,
		SizeBytes:  info.Size(),
	}, nil)
	if err != nil {
		r.cfg.Log.Printf("job %s: results written but the database update failed: %v", job.ID, err)
		return
	}
	if !done {
		r.cfg.Log.Printf("job %s: results written but the job was already closed by recovery", job.ID)
		return
	}
	_ = os.Remove(filepath.Join(dataDir, ChildReportName))
	r.cfg.Log.Printf("job %s succeeded", job.ID)
}

// fail records a failed transition and logs when recovery beat us to it.
// A recorded failure is terminal, so the job's data directory (partial
// temp files, child report) is removed right after the transition; only
// after done, because otherwise recovery may have handed the job to a
// worker that is already writing into that same directory.
func (r *Runner) fail(job *storage.Job, dataDir, code, message string) {
	done, err := r.finalizeDetached(job, storage.StateFailed, nil, &storage.Failure{
		Code:    code,
		Message: message,
	})
	if err != nil {
		r.cfg.Log.Printf("job %s: failure %q could not be stored: %v", job.ID, code, err)
		return
	}
	if !done {
		r.cfg.Log.Printf("job %s: failure %q ignored, job already closed", job.ID, code)
		return
	}
	_ = os.RemoveAll(dataDir)
	r.cfg.Log.Printf("job %s failed (%s): %s", job.ID, code, message)
}

// finalizeDetached writes the transition even while the runner context is
// being cancelled, which is what lets a graceful shutdown record an
// interrupted job instead of leaving it to the lease.
func (r *Runner) finalizeDetached(job *storage.Job, state storage.State, result *storage.Result, failure *storage.Failure) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return r.cfg.Store.Finalize(ctx, job.ID, r.workerID, state, result, failure)
}

// wasTimedOut distinguishes "the job timeout killed the child" from "the
// runner shutdown killed it": with both contexts cancelled the wait error is
// the same *ExitError, so the deadline context decides.
func wasTimedOut(timedCtx, runCtx context.Context, err error) bool {
	return errors.Is(timedCtx.Err(), context.DeadlineExceeded) && runCtx.Err() == nil
}

// exitCodeOf maps a wait error to the child's exit code (0 for nil).
func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

// signalOf names the signal that killed the child, "" when it exited by
// itself. exec only sets Status to a syscall.WaitStatus for direct children.
func signalOf(err error) string {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return ""
	}
	status, ok := exitErr.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() {
		return ""
	}
	return status.Signal().String()
}

// readChildReport bounds what an unbounded child message can cost.
func readChildReport(dataDir string) string {
	file, err := os.Open(filepath.Join(dataDir, ChildReportName))
	if err != nil {
		return ""
	}
	defer file.Close()

	payload, err := io.ReadAll(io.LimitReader(file, 8192))
	if err != nil {
		return ""
	}
	return string(payload)
}

// readTail returns at most the last limit bytes of f, which is what a
// failure message should show: the last words before the crash, not the
// first words of an endless log. f is read concurrently with the child's
// writes via ReadAt, so no shared offset is involved.
func readTail(f *os.File, limit int) string {
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return ""
	}
	start := int64(0)
	if size > int64(limit) {
		start = size - int64(limit)
	}
	buf := make([]byte, size-start)
	if _, err := f.ReadAt(buf, start); err != nil && !errors.Is(err, io.EOF) {
		return ""
	}
	return strings.TrimSpace(string(buf))
}
