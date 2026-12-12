// Package jobs runs queued mixing jobs the way the coursework architecture
// demands: an independent worker process takes jobs out of SQLite and gives
// every job its own child process, so a crashing or leaking mix cannot take
// the worker down and a hard timeout can stop it.
//
// Crash recovery is lease based: while a child runs, the worker keeps
// renewing the job's lease; a job whose lease expired has no live owner any
// more (only the runner renews it) and ExpireInterrupted marks it failed
// with code interrupted. Nothing in this package touches job state at
// process start beyond that lease test, so restarting the API — or opening
// any read-only connection — never interrupts a running mix.
package jobs

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"filelab/internal/audio"
	"filelab/internal/storage"
)

// Kind is the only job kind this service produces today.
const Kind = "audio_mix"

// Names of the result files inside the per-job data directory.
const (
	ResultWAVName    = "mix.wav"
	ResultReportName = "report.json"

	// ChildReportName is how a child process hands its failure message to
	// the parent worker; it lives in the same private job directory and is
	// never offered to users as a result.
	ChildReportName = "child-report.txt"
)

// IsResultName reports whether name is one of the two files a user may
// download for a succeeded job. The HTTP layer accepts only these names,
// so a user string never becomes a path; the served path itself always
// comes from the database, written by the worker.
func IsResultName(name string) bool {
	return name == ResultWAVName || name == ResultReportName
}

// RunMix performs the topic-11 processing for a claimed job and
// materialises the results in dataDir atomically: every file is written to
// a temporary name, synced, and only then renamed into place. A reader (or
// a crash) therefore only ever sees complete files, and the caller promotes
// the job to succeeded only after both renames returned.
//
// dataDir must be private to this job; the caller guarantees it by using a
// directory named after the job id.
func RunMix(job *storage.Job, dataDir string) (*audio.MixReport, storage.Result, error) {
	if job == nil {
		return nil, storage.Result{}, fmt.Errorf("jobs: nil job")
	}
	offsetsPath := job.Offsets()
	if offsetsPath == "" {
		return nil, storage.Result{}, fmt.Errorf("jobs: job %s has no offsets input", job.ID)
	}

	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, storage.Result{}, fmt.Errorf("jobs: create %s: %w", dataDir, err)
	}

	offsetsFile, err := os.Open(offsetsPath)
	if err != nil {
		return nil, storage.Result{}, fmt.Errorf("jobs: open offsets: %w", err)
	}

	wav, report, err := audio.ProcessFiles(job.WAVs(), offsetsFile)

	closeErr := offsetsFile.Close()
	if err != nil {
		return nil, storage.Result{}, err
	}
	if closeErr != nil {
		return nil, storage.Result{}, fmt.Errorf("jobs: close offsets: %w", closeErr)
	}

	wavPath := filepath.Join(dataDir, ResultWAVName)
	size, err := writeSynced(wavPath, func(w *os.File) error {
		buffered := bufio.NewWriter(w)
		if err := audio.WriteWAV(buffered, wav); err != nil {
			return err
		}
		return buffered.Flush()
	})
	if err != nil {
		return nil, storage.Result{}, fmt.Errorf("jobs: write %s: %w", ResultWAVName, err)
	}

	reportPayload, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return nil, storage.Result{}, fmt.Errorf("jobs: encode report: %w", err)
	}
	reportPayload = append(reportPayload, '\n')

	reportPath := filepath.Join(dataDir, ResultReportName)
	_, err = writeSynced(reportPath, func(w *os.File) error {
		_, err := w.Write(reportPayload)
		return err
	})
	if err != nil {
		return nil, storage.Result{}, fmt.Errorf("jobs: write %s: %w", ResultReportName, err)
	}

	return report, storage.Result{
		WAVPath:    wavPath,
		ReportPath: reportPath,
		SizeBytes:  size,
	}, nil
}

// writeSynced writes to a temporary file in the final directory, flushes
// and fsyncs it, then renames over name. The rename is atomic within one
// filesystem, which is exactly why the job directory stays on the same
// volume as its temporary files.
func writeSynced(name string, write func(*os.File) error) (int64, error) {
	dir := filepath.Dir(name)
	tmp, err := os.CreateTemp(dir, filepath.Base(name)+".tmp-")
	if err != nil {
		return 0, err
	}

	err = write(tmp)
	if err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(tmp.Name())
		return 0, err
	}

	if err := os.Rename(tmp.Name(), name); err != nil {
		os.Remove(tmp.Name())
		return 0, err
	}

	info, err := os.Stat(name)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}
