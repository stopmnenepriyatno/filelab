// Сквозной тест пакетного уровня на настоящих бинарниках: загрузка через
// HTTP API, обработка процессом worker'а, разделяющим тот же файл SQLite,
// и скачивание результатов обратно через HTTP API — с проверкой, что
// контрольные факты курсовой (отсчёты 100,-50,150) получаются на выходе
// всего конвейера, а не только одного пакета.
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

// buildWorkerBinary собирает cmd/worker один раз на тест-процесс; тесты
// идут через «go test», который сам является Go, поэтому вложенная сборка
// использует тёплый кэш сборки и стоит дёшево.
func buildWorkerBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "worker-test-bin")
	cmd := exec.Command("go", "build", "-o", bin, "filelab/cmd/worker")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build worker binary: %v\n%s", err, out)
	}
	return bin
}

// runWorkerToIdle запускает worker ради одного опустошения очереди.
// exit-when-idle плюс короткий интервал опроса означают, что процесс
// завершится сам, когда очередь пуста и все аренды улажены, — тесту не
// нужно угадывать, когда обработка закончена.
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
		// Валидация runner'а: JobTimeout <= 3*Lease, поэтому короткой
		// аренде нужен короткий тайм-аут в пару.
		"-job-timeout", "25s",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("worker run failed: %v\nworker output:\n%s", err, out)
	}
}

// controlFacts повторяет смысловые факты tests/cases/11/expected.json
// (тот же документ, что mix_test.go использует на стороне хранилища).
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

	// Загружаем фикстуры курсовой через HTTP API строго в формате
	// методички: поле 'files' (a.wav, b.wav, offsets.json) и params='{}'.
	rec := env.upload(t,
		wavUpload("a.wav", aWAV),
		wavUpload("b.wav", bWAV),
		uploadFile{field: FormFieldFiles, filename: "offsets.json", content: offsets},
	)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("upload = %d, want 202: %s", rec.Code, rec.Body)
	}
	var created jobView
	decodeView(t, rec, &created)

	// Процесс worker'а работает с той же базой данных и каталогами.
	runWorkerToIdle(t, bin, env.dbPath, dataDir)

	// API обязан теперь показать успех и отдать оба результата.
	rec = env.get(t, "/api/jobs/"+created.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail = %d: %s", rec.Code, rec.Body)
	}
	var detail jobView
	decodeView(t, rec, &detail)
	if detail.State != string(storage.StateSucceeded) || len(detail.Results) != 2 {
		t.Fatalf("job state = %s results=%+v (worker log may explain)",
			detail.State, detail.Results)
	}
	if detail.Error != nil || detail.StartedAt == nil || detail.FinishedAt == nil {
		t.Fatalf("succeeded job schema = %+v", detail)
	}

	// mix.wav обязан декодироваться в контрольные отсчёты курсовой.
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

	// report.json обязан совпадать с теми же фактами.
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

	// Список показывает завершённую задачу со ссылками.
	rec = env.get(t, "/api/jobs")
	var list struct {
		Jobs []jobView `json:"jobs"`
	}
	decodeView(t, rec, &list)
	if len(list.Jobs) != 1 || list.Jobs[0].ID != created.ID ||
		list.Jobs[0].State != string(storage.StateSucceeded) ||
		len(list.Jobs[0].Results) != 2 {
		t.Fatalf("list after processing = %+v", list.Jobs)
	}
}

func TestFullFlowWorkerFailureSurfacesViaAPI(t *testing.T) {
	bin := buildWorkerBinary(t)
	env := newTestEnv(t)
	dataDir := filepath.Join(t.TempDir(), "data")

	// Канонический заголовок, обещающий 1 МиБ PCM, хотя в файле 16 байт:
	// дёшево для проверки заголовка при загрузке (она валидирует только
	// fmt), а audio.ReadWAV worker'а отвергнет несовпадение размера.
	broken := buildWAV(44100, 1, 16, 1, 8, 1<<20)

	rec := env.upload(t,
		wavUpload("broken.wav", broken),
		wavUpload("fine.wav", okWAV(44100, 8)),
		offsetsOf(0, 0),
	)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("upload = %d, want 202: %s", rec.Code, rec.Body)
	}
	var created jobView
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
	if detail.Error == nil ||
		detail.Error.Code != storage.CodeWorkerFailed || detail.Error.Message == "" {
		t.Fatalf("failure not surfaced: %+v", detail.Error)
	}
	if len(detail.Results) != 0 {
		t.Fatalf("failed job advertises results: %+v", detail.Results)
	}

	// Результаты неудачной задачи отвечают 409 с человеческим
	// объяснением.
	rec = env.get(t, "/api/jobs/"+created.ID+"/results/mix.wav")
	if rec.Code != http.StatusConflict {
		t.Fatalf("failed-job download = %d, want 409", rec.Code)
	}

	// Каталог данных задачи почищен путём отказа. Worker называет каталоги
	// задач по id задачи (runner.go).
	if _, err := os.Stat(filepath.Join(dataDir, created.ID)); !os.IsNotExist(err) {
		t.Fatalf("failed job left %v behind (err=%v)",
			filepath.Join(dataDir, created.ID), err)
	}
}
