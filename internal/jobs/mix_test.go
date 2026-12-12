package jobs

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filelab/internal/audio"
	"filelab/internal/storage"
)

// fixturesDir разрешает tests/fixtures/11 относительно каталога этого
// пакета.
func fixturesDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", "..", "tests", "fixtures", "11"))
	if err != nil {
		t.Fatalf("resolve fixtures: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.wav")); err != nil {
		t.Fatalf("fixture a.wav missing under %s: %v", dir, err)
	}
	return dir
}

// expectedFacts повторяет смысловые факты tests/cases/11/expected.json.
type expectedFacts struct {
	Samples       []int16 `json:"samples"`
	Frames        int     `json:"frames"`
	ClippedSample int     `json:"clippedSamples"`
}

func loadExpectedFacts(t *testing.T) expectedFacts {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", "tests", "cases", "11", "expected.json"))
	if err != nil {
		t.Fatalf("resolve expected.json: %v", err)
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read expected.json: %v", err)
	}
	var doc struct {
		Topic string        `json:"topic"`
		Facts expectedFacts `json:"facts"`
	}
	if err := json.Unmarshal(payload, &doc); err != nil {
		t.Fatalf("parse expected.json: %v", err)
	}
	if len(doc.Facts.Samples) == 0 {
		t.Fatal("expected.json carries no samples")
	}
	return doc.Facts
}

// topic11Job — контрольная задача темы 11 на фикстурах репозитория.
func topic11Job(t *testing.T) *storage.Job {
	t.Helper()
	fixtures := fixturesDir(t)
	return &storage.Job{
		ID:   "topic11",
		Kind: Kind,
		Inputs: []storage.Input{
			{Role: storage.RoleWAV, Path: filepath.Join(fixtures, "a.wav")},
			{Role: storage.RoleWAV, Path: filepath.Join(fixtures, "b.wav")},
			{Role: storage.RoleOffsets, Path: filepath.Join(fixtures, "offsets.json")},
		},
	}
}

func TestRunMixTopic11ProducesWAVAndReport(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "job")

	report, result, err := RunMix(topic11Job(t), dataDir)
	if err != nil {
		t.Fatalf("RunMix: %v", err)
	}

	if result.WAVPath != filepath.Join(dataDir, ResultWAVName) ||
		result.ReportPath != filepath.Join(dataDir, ResultReportName) {
		t.Fatalf("unexpected result paths: %+v", result)
	}

	// Остаются ровно два результата: без временных файлов и без лишнего.
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatalf("read %s: %v", dataDir, err)
	}
	if len(entries) != 2 {
		t.Fatalf("data dir holds %d entries (%v), want exactly mix.wav and report.json",
			len(entries), entries)
	}

	// mix.wav обязан обратно декодироваться в контрольные факты 100, -50, 150.
	file, err := os.Open(result.WAVPath)
	if err != nil {
		t.Fatalf("open result wav: %v", err)
	}
	defer file.Close()
	mixed, err := audio.ReadWAV(file)
	if err != nil {
		t.Fatalf("decode result wav: %v", err)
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
	if result.SizeBytes != fileSize(t, result.WAVPath) {
		t.Fatalf("recorded size %d differs from file %d", result.SizeBytes, fileSize(t, result.WAVPath))
	}
	// 44 байта заголовка + 2 байта на отсчёт: прикрывает и арифметику
	// заголовка.
	if want := int64(44 + 2*facts.Frames); result.SizeBytes != want {
		t.Fatalf("result size = %d bytes, want %d (44-byte header + 16-bit frames)", result.SizeBytes, want)
	}

	// report.json на диске обязан нести те же факты, что и возвращённый
	// отчёт.
	payload, err := os.ReadFile(result.ReportPath)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	var onDisk audio.MixReport
	if err := json.Unmarshal(payload, &onDisk); err != nil {
		t.Fatalf("report.json is not valid JSON: %v", err)
	}
	if onDisk.Length != facts.Frames || onDisk.Clipped != facts.ClippedSample {
		t.Fatalf("report = length %d clipped %d, want length %d clipped %d",
			onDisk.Length, onDisk.Clipped, facts.Frames, facts.ClippedSample)
	}
	if len(onDisk.Tracks) != 2 || onDisk.Tracks[0].Offset != 0 || onDisk.Tracks[1].Offset != 1 {
		t.Fatalf("report tracks = %+v, want offsets 0 and 1", onDisk.Tracks)
	}
	if onDisk.SampleRate != mixed.SampleRate || onDisk.SampleRate == 0 {
		t.Fatalf("report sample rate %d does not match the written wav %d", onDisk.SampleRate, mixed.SampleRate)
	}

	// Контрольный случай обязан также проходить без ограничения на этапе
	// суммирования.
	if report == nil || report.Clipped != 0 || report.Length != facts.Frames {
		t.Fatalf("returned report = %+v", report)
	}
}

// TestRunMixRereadsFixturesEachTime сторожит скрытое кэширование: одна и та
// же задача, сведённая дважды в два каталога, даёт идентичные байты,
// поэтому результат никогда не зависит от остатков прошлого прогона.
func TestRunMixIsRepeatable(t *testing.T) {
	job := topic11Job(t)

	dirA := filepath.Join(t.TempDir(), "a")
	dirB := filepath.Join(t.TempDir(), "b")
	_, resA, err := RunMix(job, dirA)
	if err != nil {
		t.Fatalf("RunMix A: %v", err)
	}
	_, resB, err := RunMix(job, dirB)
	if err != nil {
		t.Fatalf("RunMix B: %v", err)
	}

	a, err := os.ReadFile(resA.WAVPath)
	if err != nil {
		t.Fatalf("read A: %v", err)
	}
	b, err := os.ReadFile(resB.WAVPath)
	if err != nil {
		t.Fatalf("read B: %v", err)
	}
	if string(a) != string(b) {
		t.Fatal("two runs of the same job produced different bytes")
	}
	// Проверка little-endian PCM16: первый отсчёт равен 100.
	if binary.LittleEndian.Uint16(a[44:46]) != 100 {
		t.Fatal("result wav is not little-endian PCM16")
	}
}

func TestRunMixFailureLeavesNoResults(t *testing.T) {
	t.Run("offsets file missing", func(t *testing.T) {
		dataDir := filepath.Join(t.TempDir(), "job")
		job := topic11Job(t)
		job.Inputs[2].Path = filepath.Join(t.TempDir(), "gone.json")

		if _, _, err := RunMix(job, dataDir); err == nil {
			t.Fatal("RunMix accepted a missing offsets file")
		}
		assertNoFinalResults(t, dataDir)
	})

	t.Run("corrupt wav", func(t *testing.T) {
		dir := t.TempDir()
		bad := filepath.Join(dir, "bad.wav")
		if err := os.WriteFile(bad, []byte("not a wav at all"), 0o644); err != nil {
			t.Fatalf("write bad wav: %v", err)
		}

		job := topic11Job(t)
		job.Inputs[0].Path = bad

		if _, _, err := RunMix(job, filepath.Join(dir, "out")); err == nil {
			t.Fatal("RunMix accepted a corrupt wav")
		}
		assertNoFinalResults(t, filepath.Join(dir, "out"))
	})
}

// assertNoFinalResults: неудавшееся сведение никогда не оставляет целых
// mix.wav или report.json; временные файлы удаляются в writeSynced.
func assertNoFinalResults(t *testing.T, dataDir string) {
	t.Helper()

	entries, err := os.ReadDir(dataDir)
	if os.IsNotExist(err) {
		return // directory not even created: also fine
	}
	if err != nil {
		t.Fatalf("read %s: %v", dataDir, err)
	}
	for _, entry := range entries {
		if entry.Name() == ResultWAVName || entry.Name() == ResultReportName {
			t.Fatalf("failed mix left %s behind", entry.Name())
		}
		if strings.Contains(entry.Name(), ".tmp-") {
			t.Fatalf("failed mix left temporary file %s behind", entry.Name())
		}
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.Size()
}
