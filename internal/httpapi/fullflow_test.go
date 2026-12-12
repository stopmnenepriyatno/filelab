// Package-level end-to-end test over the real binaries: upload through
// the HTTP API, process with a worker subprocess sharing the same SQLite
// file, download the results back through the HTTP API, and verify the
// coursework's control facts (samples 100,-50,150) come out of the whole
// pipeline — not just out of one package.
package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"filelab/internal/audio"
	"filelab/internal/storage"
)

// buildWorkerBinary compiles cmd/worker once per test process; the test
// runs "go test", which is itself running Go, so the nested build reuses
// the warm build cache and costs little.
func buildWorkerBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "worker-test-bin")
	cmd := exec.Command("go", "build", "-o", bin, "filelab/cmd/worker")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build worker binary: %v\n%s", err, out)
	}
	return bin
}

// runWorkerToIdle starts the worker for one queue drain. exit-when-idle
// plus a short poll interval means the process exits by itself once the
// queue is empty and all leases have been settled — the test never has to
// guess when processing is done.
func runWorkerToIdle(t *testing.T, bin, dbPath, dataDir string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin,
		"-db", dbPath,
		"-data-dir", dataDir,
		"-exit-when-idle",
		"-poll-interval", "100ms",
		"-lease", "10s",
		// Runner validation: JobTimeout <= 3*Lease, so a short lease
		// needs a short timeout to match.
		"-job-timeout", "25s",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("worker run failed: %v\nworker output:\n%s", err, out)
	}
}

// controlFacts mirrors the semantic facts of tests/cases/11/expected.json
// (the same document mix_test.go consumes on the storage side).
type controlFacts struct {
	Samples       []int16 `json:"samples"`
	Frames        int     `json:"frames"`
	ClippedSample int     `json:"clippedSamples"`
}

func loadControlFacts(t *testing.T) controlFacts {
	t.Helper()
	path := filepath.Join("..", "..", "tests", "cases", "11", "expected.json")
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read expected.json: %v", err)
	}
	var doc struct {
		Topic string       `json:"topic"`
		Facts controlFacts `json:"facts"`
	}
	if err := json.Unmarshal(payload, &doc); err != nil {
		t.Fatalf("parse expected.json: %v", err)
	}
	if len(doc.Facts.Samples) == 0 {
		t.Fatal("expected.json carries no samples")
	}
	return doc.Facts
}

func fixturePath(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join("..", "..", "tests", "fixtures", "11", name)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("fixture %s: %v", path, err)
	}
	return path
}

func TestFullFlowUploadProcessDownload(t *testing.T) {
	bin := buildWorkerBinary(t)
	env := newTestEnv(t)
	dataDir := filepath.Join(t.TempDir(), "data")

	aWAV, err := os.ReadFile(fixturePath(t, "a.wav"))
	if err != nil {
		t.Fatal(err)
	}
	bWAV, err := os.ReadFile(fixturePath(t, "b.wav"))
	if err != nil {
		t.Fatal(err)
	}
	offsets, err := os.ReadFile(fixturePath(t, "offsets.json"))
	if err != nil {
		t.Fatal(err)
	}

	// Upload the coursework fixtures through the HTTP API.
	rec := env.upload(t,
		wavUpload("a.wav", aWAV),
		wavUpload("b.wav", bWAV),
		uploadFile{field: "offsets", filename: "offsets.json", content: offsets},
	)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("upload = %d, want 202: %s", rec.Code, rec.Body)
	}
	var created createdView
	decodeView(t, rec, &created)

	// The worker subprocess works on the same database and directories.
	runWorkerToIdle(t, bin, env.dbPath, dataDir)

	// The API must now report success and serve both results.
	rec = env.get(t, "/api/jobs/"+created.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail = %d: %s", rec.Code, rec.Body)
	}
	var detail jobView
	decodeView(t, rec, &detail)
	if detail.State != string(storage.StateSucceeded) || detail.Result == nil {
		t.Fatalf("job state = %s result=%+v (worker log may explain)",
			detail.State, detail.Result)
	}

	// mix.wav must decode to the coursework's control samples.
	rec = env.get(t, "/api/jobs/"+created.ID+"/results/mix.wav")
	if rec.Code != http.StatusOK {
		t.Fatalf("mix download = %d: %s", rec.Code, rec.Body)
	}
	wav, err := audio.ReadWAV(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("served mix.wav is not readable WAV: %v", err)
	}

	facts := loadControlFacts(t)
	if len(wav.Samples) != facts.Frames {
		t.Fatalf("frames = %d, want %d", len(wav.Samples), facts.Frames)
	}
	for i, want := range facts.Samples {
		if wav.Samples[i] != want {
			t.Fatalf("sample %d = %d, want %d", i, wav.Samples[i], want)
		}
	}

	// report.json must agree with the same facts.
	rec = env.get(t, "/api/jobs/"+created.ID+"/results/report.json")
	if rec.Code != http.StatusOK {
		t.Fatalf("report download = %d: %s", rec.Code, rec.Body)
	}
	var report audio.MixReport
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatalf("report is not valid JSON: %v\n%s", err, rec.Body)
	}
	if report.Length != facts.Frames ||
		report.Clipped != facts.ClippedSample ||
		report.SampleRate != wav.SampleRate {
		t.Fatalf("report %+v disagrees with facts %+v", report, facts)
	}

	// The list endpoint shows the finished job with its links.
	rec = env.get(t, "/api/jobs")
	var list struct {
		Jobs []jobView `json:"jobs"`
	}
	decodeView(t, rec, &list)
	if len(list.Jobs) != 1 || list.Jobs[0].ID != created.ID ||
		list.Jobs[0].State != string(storage.StateSucceeded) ||
		list.Jobs[0].Result == nil {
		t.Fatalf("list after processing = %+v", list.Jobs)
	}
}

func TestFullFlowWorkerFailureSurfacesViaAPI(t *testing.T) {
	bin := buildWorkerBinary(t)
	env := newTestEnv(t)
	dataDir := filepath.Join(t.TempDir(), "data")

	// A canonical header promising 1 MiB of PCM while the file holds 16
	// bytes: cheap enough for the upload sniff (which validates fmt only),
	// and audio.ReadWAV in the worker rejects the size mismatch.
	broken := buildWAV(44100, 1, 16, 1, 8, 1<<20)

	rec := env.upload(t,
		wavUpload("broken.wav", broken),
		wavUpload("fine.wav", okWAV(44100, 8)),
		offsetsOf(0, 0),
	)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("upload = %d, want 202: %s", rec.Code, rec.Body)
	}
	var created createdView
	decodeView(t, rec, &created)

	runWorkerToIdle(t, bin, env.dbPath, dataDir)

	rec = env.get(t, "/api/jobs/"+created.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail = %d", rec.Code)
	}
	var detail jobView
	decodeView(t, rec, &detail)
	if detail.State != string(storage.StateFailed) {
		t.Fatalf("state = %s, want failed", detail.State)
	}
	if detail.ErrorCode != storage.CodeWorkerFailed || detail.ErrorMessage == "" {
		t.Fatalf("failure not surfaced: code=%q message=%q",
			detail.ErrorCode, detail.ErrorMessage)
	}
	if detail.Result != nil {
		t.Fatalf("failed job advertises a result: %+v", detail.Result)
	}

	// Results of a failed job answer 409 with a human explanation.
	rec = env.get(t, "/api/jobs/"+created.ID+"/results/mix.wav")
	if rec.Code != http.StatusConflict {
		t.Fatalf("failed-job download = %d, want 409", rec.Code)
	}

	// The job's data directory got cleaned by the failure path. The
	// worker names per-job directories by job id (runner.go).
	if _, err := os.Stat(filepath.Join(dataDir, created.ID)); !os.IsNotExist(err) {
		t.Fatalf("failed job left %v behind (err=%v)",
			filepath.Join(dataDir, created.ID), err)
	}
}
