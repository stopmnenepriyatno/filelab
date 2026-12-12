package jobs

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"filelab/internal/audio"
	"filelab/internal/storage"
)

// TestWorkerBinaryFullTopic11Run — сквозная проверка этого этапа: заново
// собранный бинарник cmd/worker, запущенный ровно так, как его запустит
// systemd, забирает queued-задачи из файла SQLite, записанного слоем
// storage, и производит mix.wav и report.json для контрольного случая
// темы 11 плюс одну сломанную задачу, которая обязана упасть, не сломав
// хорошую.
func TestWorkerBinaryFullTopic11Run(t *testing.T) {
	binary := buildWorker(t)

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "filelab.db")
	dataDir := filepath.Join(dir, "data")

	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	fixtures := fixturesDir(t)
	ctx := context.Background()

	good, err := store.CreateJob(ctx, Kind, `{"comment":"тема 11, контрольный пример"}`, []storage.Input{
		{Role: storage.RoleWAV, Path: filepath.Join(fixtures, "a.wav")},
		{Role: storage.RoleWAV, Path: filepath.Join(fixtures, "b.wav")},
		{Role: storage.RoleOffsets, Path: filepath.Join(fixtures, "offsets.json")},
	})
	if err != nil {
		t.Fatalf("CreateJob good: %v", err)
	}

	// Задача, у которой первый вход не существует: настоящий дочерний
	// процесс обязан сообщить об ошибке модуля audio, а worker — записать
	// её.
	bad, err := store.CreateJob(ctx, Kind, `{}`, []storage.Input{
		{Role: storage.RoleWAV, Path: filepath.Join(dir, "missing-one.wav")},
		{Role: storage.RoleWAV, Path: filepath.Join(dir, "missing-two.wav")},
		{Role: storage.RoleOffsets, Path: filepath.Join(fixtures, "offsets.json")},
	})
	if err != nil {
		t.Fatalf("CreateJob bad: %v", err)
	}

	cmd := exec.Command(binary,
		"-db", dbPath,
		"-data-dir", dataDir,
		"-max-parallel", "2",
		"-exit-when-idle",
	)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	runStart := time.Now()
	if err := cmd.Run(); err != nil {
		t.Fatalf("worker run failed: %v", err)
	}
	t.Logf("worker run finished in %s", time.Since(runStart))

	gotGood, err := store.GetJob(ctx, good.ID)
	if err != nil {
		t.Fatalf("GetJob good: %v", err)
	}
	if gotGood.State != storage.StateSucceeded {
		t.Fatalf("control job = %s/%s: %s, want succeeded",
			gotGood.State, gotGood.ErrorCode, gotGood.ErrorMessage)
	}

	// Проверяем созданные файлы так, как их будет отдавать веб-слой.
	file, err := os.Open(gotGood.Result.WAVPath)
	if err != nil {
		t.Fatalf("open mix.wav: %v", err)
	}
	defer file.Close()
	mixed, err := audio.ReadWAV(file)
	if err != nil {
		t.Fatalf("decode mix.wav: %v", err)
	}
	facts := loadExpectedFacts(t)
	if len(mixed.Samples) != facts.Frames {
		t.Fatalf("frames = %d, want %d", len(mixed.Samples), facts.Frames)
	}
	for i, want := range facts.Samples {
		if mixed.Samples[i] != want {
			t.Fatalf("sample %d = %d, want %d", i, mixed.Samples[i], want)
		}
	}

	reportPayload, err := os.ReadFile(gotGood.Result.ReportPath)
	if err != nil {
		t.Fatalf("read report.json: %v", err)
	}
	var report audio.MixReport
	if err := json.Unmarshal(reportPayload, &report); err != nil {
		t.Fatalf("report.json: %v", err)
	}
	if report.Length != facts.Frames || report.Clipped != facts.ClippedSample {
		t.Fatalf("report length/clipped = %d/%d, want %d/%d",
			report.Length, report.Clipped, facts.Frames, facts.ClippedSample)
	}
	if gotGood.Result.SizeBytes != fileSize(t, gotGood.Result.WAVPath) {
		t.Fatalf("stored size %d, file %d", gotGood.Result.SizeBytes, fileSize(t, gotGood.Result.WAVPath))
	}
	if gotGood.CreatedAt >= gotGood.StartedAt || gotGood.StartedAt >= gotGood.FinishedAt {
		t.Fatalf("timestamps out of order: created=%q started=%q finished=%q",
			gotGood.CreatedAt, gotGood.StartedAt, gotGood.FinishedAt)
	}

	gotBad, err := store.GetJob(ctx, bad.ID)
	if err != nil {
		t.Fatalf("GetJob bad: %v", err)
	}
	if gotBad.State != storage.StateFailed || gotBad.ErrorCode != CodeChildFailed {
		t.Fatalf("broken job = %s/%s, want failed/%s",
			gotBad.State, gotBad.ErrorCode, CodeChildFailed)
	}
	if gotBad.ErrorMessage == "" {
		t.Fatal("failed job stored no message")
	}
	// Неудачная задача не должна предлагать результаты, которых у неё нет.
	if gotBad.Result != nil {
		t.Fatalf("failed job carries a result: %+v", gotBad.Result)
	}

	counts, err := store.CountByState(ctx)
	if err != nil {
		t.Fatalf("CountByState: %v", err)
	}
	if counts[storage.StateQueued] != 0 || counts[storage.StateRunning] != 0 {
		t.Fatalf("worker left work behind: %v", counts)
	}
}

// TestWorkerBinarySurvivesRestart проверяет вторую половину обещания
// очереди: worker, запущенный поверх существующей очереди, вычерпывает её,
// а второй worker поверх пустой очереди просто подтверждает праздность и
// выходит.
func TestWorkerBinarySurvivesRestart(t *testing.T) {
	binary := buildWorker(t)

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "filelab.db")
	dataDir := filepath.Join(dir, "data")

	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()
	ctx := context.Background()

	// Выполнить одну задачу, затем перезапустить worker: ничего не должно
	// задержаться или выполниться повторно.
	fixtures := fixturesDir(t)
	job, err := store.CreateJob(ctx, Kind, `{}`, []storage.Input{
		{Role: storage.RoleWAV, Path: filepath.Join(fixtures, "a.wav")},
		{Role: storage.RoleWAV, Path: filepath.Join(fixtures, "b.wav")},
		{Role: storage.RoleOffsets, Path: filepath.Join(fixtures, "offsets.json")},
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	runWorker(t, binary, dbPath, dataDir)

	first, err := store.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if first.State != storage.StateSucceeded {
		t.Fatalf("job = %s/%s, want succeeded", first.State, first.ErrorCode)
	}

	runWorker(t, binary, dbPath, dataDir) // перезапуск поверх пустой очереди

	second, err := store.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatalf("GetJob after restart: %v", err)
	}
	if second.State != storage.StateSucceeded || second.ErrorCode != "" {
		t.Fatalf("restart changed a succeeded job: %s/%s", second.State, second.ErrorCode)
	}
}

// buildWorker собирает cmd/worker во временный каталог теста. Инструмент
// Go — часть прогона тестовой сюиты в принципе, поэтому отсутствие
// отмечается только когда его действительно нет (например, vendored
// офлайн-сборки).
func buildWorker(t *testing.T) string {
	t.Helper()

	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go tool not available for building the worker")
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}

	binary := filepath.Join(t.TempDir(), "worker")
	cmd := exec.Command(goBin, "build", "-o", binary, "./cmd/worker")
	cmd.Dir = repoRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build ./cmd/worker: %v\n%s", err, out)
	}
	return binary
}

func runWorker(t *testing.T, binary, dbPath, dataDir string) {
	t.Helper()
	cmd := exec.Command(binary,
		"-db", dbPath,
		"-data-dir", dataDir,
		"-exit-when-idle",
		"-poll-interval", "100ms",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("worker exited: %v\n%s", err, out)
	}
}
