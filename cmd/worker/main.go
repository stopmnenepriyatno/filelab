// Command worker is the long-running mixer of the FileLab architecture: it
// pulls queued jobs out of SQLite independently of the HTTP server and
// gives every job its own child process (its own binary restarted with
// -child, so a crashing mix can never take the worker down).
//
// The same executable is the child handler: -child runs one job and exits,
// which is why HandlerPath defaults to the worker's own path.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"filelab/internal/jobs"
	"filelab/internal/storage"
)

func main() {
	defaultDB := "filelab.db"
	defaultData := "data"

	var (
		childMode = flag.Bool("child", false,
			"run one job in this process and exit (used internally by the worker)")
		dbPath  = flag.String("db", defaultDB, "path to the SQLite database")
		dataDir = flag.String("data-dir", defaultData,
			"root directory for per-job result directories")
		maxParallel = flag.Int("max-parallel", 1,
			"number of jobs this worker runs at the same time")
		pollInterval = flag.Duration("poll-interval", time.Second,
			"pause between claim attempts")
		lease = flag.Duration("lease", 3*time.Minute,
			"job lease; renewed while a child runs, expired leases mean interrupted")
		jobTimeout = flag.Duration("job-timeout", 5*time.Minute,
			"hard timeout for a single job")
		handler = flag.String("handler", "",
			"executable used as the job child process (default: this binary)")
		exitWhenIdle = flag.Bool("exit-when-idle", false,
			"exit after the queue drained; mainly for tests and one-shot runs")
		jobID = flag.String("job", "", "job id (with -child)")
	)
	flag.Parse()

	logger := log.New(os.Stderr, "", log.LstdFlags|log.Lmsgprefix)

	if *childMode {
		os.Exit(runChild(*dbPath, *dataDir, *jobID, logger))
	}

	if err := runWorker(workerOptions{
		DBPath:       *dbPath,
		DataDir:      *dataDir,
		MaxParallel:  *maxParallel,
		PollInterval: *pollInterval,
		Lease:        *lease,
		JobTimeout:   *jobTimeout,
		Handler:      *handler,
		ExitWhenIdle: *exitWhenIdle,
		Logger:       logger,
	}); err != nil {
		logger.Printf("worker exited: %v", err)
		os.Exit(1)
	}
}

// runChild is the -child mode body: mix one already-claimed job, report the
// outcome through exit code and the child report file, and never touch the
// job state — the parent worker owns the claim.
func runChild(dbPath, dataDir, jobID string, logger *log.Logger) int {
	store, err := storage.Open(dbPath)
	if err != nil {
		logger.Printf("child: open database: %v", err)
		return 2 // distinct from a processing failure (1)
	}
	defer store.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Hour)
	defer cancel()

	// The timeout is generous on purpose: the parent already enforces the
	// real per-job deadline, this only guards against an orphan that
	// outlived its parent being stuck forever.
	if err := jobs.ChildRun(ctx, store, jobID, dataDir); err != nil {
		logger.Printf("child: %v", err)
		return 1
	}
	return 0
}

type workerOptions struct {
	DBPath       string
	DataDir      string
	MaxParallel  int
	PollInterval time.Duration
	Lease        time.Duration
	JobTimeout   time.Duration
	Handler      string
	ExitWhenIdle bool
	Logger       *log.Logger
}

func runWorker(opt workerOptions) error {
	store, err := storage.Open(opt.DBPath)
	if err != nil {
		return err
	}
	defer store.Close()

	if err := os.MkdirAll(opt.DataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}

	runner, err := jobs.NewRunner(jobs.Config{
		Store:        store,
		DBPath:       opt.DBPath,
		DataDir:      opt.DataDir,
		MaxParallel:  opt.MaxParallel,
		PollInterval: opt.PollInterval,
		Lease:        opt.Lease,
		JobTimeout:   opt.JobTimeout,
		HandlerPath:  opt.Handler,
		ExitWhenIdle: opt.ExitWhenIdle,
		Log:          opt.Logger,
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(),
		syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	opt.Logger.Printf("worker pid=%d: db=%s data=%s parallel=%d timeout=%s",
		os.Getpid(), opt.DBPath, opt.DataDir, opt.MaxParallel, opt.JobTimeout)

	err = runner.Run(ctx)
	if errors.Is(err, context.Canceled) {
		return nil // stopped by signal: normal shutdown
	}
	return err
}
