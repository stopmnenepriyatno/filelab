package jobs

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"filelab/internal/storage"
)

// ChildRun is the whole body of the child process: it reloads the job from
// the database, performs the mix and leaves the results in dataDir. On
// failure it stores the message in the job directory's ChildReportName so
// the parent worker can record it in the database; the message is written
// to stderr as well for the system log.
//
// The child never changes the job state itself. The parent, which owns the
// claim and the lease, is the only writer of job transitions; that keeps a
// killed or corrupted child from marking its own job in any way.
func ChildRun(ctx context.Context, store *storage.Store, jobID, dataDir string) error {
	err := run(ctx, store, jobID, dataDir)
	if err != nil {
		writeChildReport(dataDir, err)
	}
	return err
}

func run(ctx context.Context, store *storage.Store, jobID, dataDir string) error {
	if jobID == "" {
		return fmt.Errorf("jobs: child: no job id")
	}

	job, err := store.GetJob(ctx, jobID)
	if err != nil {
		return fmt.Errorf("jobs: child: %w", err)
	}
	if job.Kind != Kind {
		return fmt.Errorf("jobs: child: unknown job kind %q", job.Kind)
	}
	// Only a claimed job may be mixed: the claim carries the worker and the
	// lease, and a child started for any other state would write results
	// nobody had committed to.
	if job.State != storage.StateRunning {
		return fmt.Errorf("jobs: child: job %s is %s, expected running", job.ID, job.State)
	}

	if _, _, err := RunMix(job, dataDir); err != nil {
		return fmt.Errorf("jobs: child: %w", err)
	}
	return nil
}

// writeChildReport stores at most maxChildReport bytes of the failure so a
// runaway message cannot grow without bound inside the job directory.
const maxChildReport = 4096

func writeChildReport(dataDir string, cause error) {
	if dataDir == "" {
		return
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return
	}
	message := cause.Error()
	if len(message) > maxChildReport {
		message = message[:maxChildReport]
	}
	// Best effort: the parent also falls back to the captured stderr.
	_ = os.WriteFile(filepath.Join(dataDir, ChildReportName), []byte(message), 0o644)
}
