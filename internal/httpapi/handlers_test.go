package httpapi

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filelab/internal/jobs"
	"filelab/internal/storage"
)

// ---- тестовая обвязка ----------------------------------------------------

type testEnv struct {
	handler    http.Handler
	store      *storage.Store
	uploadRoot string
	dbPath     string // в сквозных тестах его разделяют с процессами worker'а
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "db.sqlite")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	uploads := filepath.Join(dir, "uploads")
	if err := os.MkdirAll(uploads, 0o755); err != nil {
		t.Fatalf("uploads dir: %v", err)
	}

	api, err := New(Config{
		Store:      store,
		UploadRoot: uploads,
		Version:    "test",
		Log:        log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &testEnv{handler: api.Handler(), store: store, uploadRoot: uploads, dbPath: dbPath}
}

func (e *testEnv) do(t *testing.T, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

func (e *testEnv) get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	return e.do(t, httptest.NewRequest(http.MethodGet, path, nil))
}

// upload отправляет multipart-тело в формате методички: переданными
// частями формы плюс поле 'params' со значением {} (стандартная фикстура
// темы 11 не имеет параметров). Тестам, которые проверяют сам params,
// нужен uploadRaw.
func (e *testEnv) upload(t *testing.T, files ...uploadFile) *httptest.ResponseRecorder {
	t.Helper()
	return e.uploadRaw(t, append([]uploadFile{paramsField("{}")}, files...)...)
}

// uploadRaw отправляет части формы ровно так, как их попросили, ничего
// не добавляя.
func (e *testEnv) uploadRaw(t *testing.T, files ...uploadFile) *httptest.ResponseRecorder {
	t.Helper()
	body, contentType := multipartBody(t, files)
	req := httptest.NewRequest(http.MethodPost, "/api/jobs", body)
	req.Header.Set("Content-Type", contentType)
	return e.do(t, req)
}

type uploadFile struct {
	field    string
	filename string // пустое имя — строковое поле формы, а не файл
	content  []byte
}

func multipartBody(t *testing.T, files []uploadFile) (*bytes.Buffer, string) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, f := range files {
		var part io.Writer
		var err error
		if f.filename == "" {
			part, err = writer.CreateFormField(f.field)
		} else {
			part, err = writer.CreateFormFile(f.field, f.filename)
		}
		if err != nil {
			t.Fatalf("create form part %s: %v", f.field, err)
		}
		if _, err := part.Write(f.content); err != nil {
			t.Fatalf("write form part %s: %v", f.field, err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	return &body, writer.FormDataContentType()
}

// ---- сборщики WAV ----------------------------------------------------------
// Фикстуры из tests/fixtures использует сквозной тест; модульные тесты
// синтезируют ровно достаточно канонической таблицы RIFF, чтобы пройти
// или не пройти проверку заголовка. audio.ReadWAV остаётся глубоким
// валидатором, поэтому заявленный размер data может намеренно не
// совпадать с фактическими байтами.

func buildWAV(rate uint32, channels, bits, format uint16, samples int, declaredDataBytes uint32) []byte {
	pcmLen := samples * int(channels) * int(bits) / 8
	if declaredDataBytes == 0 {
		declaredDataBytes = uint32(pcmLen)
	}
	riffSize := uint32(16) + 8 + declaredDataBytes // fmt chunk body + data chunk

	var buf bytes.Buffer
	binary.Write(&buf, binary.LittleEndian, []byte("RIFF"))
	binary.Write(&buf, binary.LittleEndian, riffSize)
	binary.Write(&buf, binary.LittleEndian, []byte("WAVE"))
	binary.Write(&buf, binary.LittleEndian, []byte("fmt "))
	binary.Write(&buf, binary.LittleEndian, uint32(16))
	binary.Write(&buf, binary.LittleEndian, format)
	binary.Write(&buf, binary.LittleEndian, channels)
	binary.Write(&buf, binary.LittleEndian, rate)
	binary.Write(&buf, binary.LittleEndian, rate*uint32(channels)*uint32(bits)/8)
	binary.Write(&buf, binary.LittleEndian, uint16(channels*bits/8))
	binary.Write(&buf, binary.LittleEndian, bits)
	binary.Write(&buf, binary.LittleEndian, []byte("data"))
	binary.Write(&buf, binary.LittleEndian, declaredDataBytes)
	// Детерминированный заполнитель держит размеры маленькими не из-за
	// нулей, а благодаря структуре.
	for i := 0; i < pcmLen; i++ {
		buf.WriteByte(byte(i*31 + 7))
	}
	return buf.Bytes()
}

func okWAV(rate uint32, samples int) []byte {
	return buildWAV(rate, 1, 16, 1, samples, 0)
}

// offsetsOf — JSON смещений одним из файлов поля 'files' (порядку он
// идёт последним).
func offsetsOf(values ...int) uploadFile {
	payload, _ := json.Marshal(values)
	return uploadFile{field: FormFieldFiles, filename: "offsets.json", content: payload}
}

func wavUpload(name string, content []byte) uploadFile {
	return uploadFile{field: FormFieldFiles, filename: name, content: content}
}

// paramsField — строковое поле 'params' (не файл): методичка передаёт его
// именно так.
func paramsField(payload string) uploadFile {
	return uploadFile{field: FormFieldParams, content: []byte(payload)}
}

// rawOffsets — JSON смещений дословно, без кодирования массива.
func rawOffsets(payload string) uploadFile {
	return uploadFile{field: FormFieldFiles, filename: "o.json", content: []byte(payload)}
}

// manyWAVFiles строит загрузку из n WAV-дорожек и offsets.json на n
// смещений: она проверяет общий потолок «не больше 10 файлов», который
// стоит выше правил самой темы 11.
func manyWAVFiles(n, samples int) []uploadFile {
	files := make([]uploadFile, 0, n+1)
	offsets := make([]int, n)
	for i := 0; i < n; i++ {
		files = append(files, wavUpload(fmt.Sprintf("track-%d.wav", i+1), okWAV(8000, samples)))
	}
	files = append(files, offsetsOf(offsets...))
	return files
}

// ---- вспомогательные проверки ---------------------------------------------

func decodeView(t *testing.T, rec *httptest.ResponseRecorder, target any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), target); err != nil {
		t.Fatalf("decode %s: %v\nbody: %s", rec.Header().Get("Content-Type"), err, rec.Body)
	}
}

func decodeError(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var view struct {
		Error string `json:"error"`
	}
	decodeView(t, rec, &view)
	if view.Error == "" {
		t.Fatalf("error response carries no message: %s", rec.Body)
	}
	return view.Error
}

// assertNothingStored проверяет обещание «отвергнутая загрузка не оставляет
// ни строки задачи, ни файлов входов».
func (e *testEnv) assertNothingStored(t *testing.T) {
	t.Helper()
	counts, err := e.store.CountByState(context.Background())
	if err != nil {
		t.Fatalf("count states: %v", err)
	}
	if total := counts[storage.StateQueued] + counts[storage.StateRunning] +
		counts[storage.StateSucceeded] + counts[storage.StateFailed]; total != 0 {
		t.Fatalf("rejected upload stored %d job(s): %v", total, counts)
	}
	entries, err := os.ReadDir(e.uploadRoot)
	if err != nil {
		t.Fatalf("read upload root: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("rejected upload left %d file(s) under %v", len(entries), e.uploadRoot)
	}
}

// ---- тесты ------------------------------------------------------------------

func TestHealthReportsTopicAndVersion(t *testing.T) {
	env := newTestEnv(t)
	rec := env.get(t, "/api/health")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}
	var view healthView
	decodeView(t, rec, &view)
	if view.Status != "ok" || view.Topic != "11" || view.Version != "test" {
		t.Fatalf("health view = %+v", view)
	}

	// Неверные методы не должны отвечать документом health.
	rec = env.do(t, httptest.NewRequest(http.MethodPost, "/api/health", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/health = %d, want 405", rec.Code)
	}
	if allow := rec.Header().Get("Allow"); !strings.Contains(allow, http.MethodGet) {
		t.Fatalf("405 without Allow: %q", allow)
	}
}

func TestUploadCreatesQueuedJob(t *testing.T) {
	env := newTestEnv(t)

	rec := env.upload(t,
		wavUpload("первая.wav", okWAV(44100, 8)),
		wavUpload("вторая.wav", okWAV(44100, 12)),
		offsetsOf(0, 4),
	)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body)
	}
	var created jobView
	decodeView(t, rec, &created)
	if created.ID == "" || created.State != string(storage.StateQueued) {
		t.Fatalf("created view = %+v", created)
	}
	// Ответ 202 — то же описание задачи, что и GET: без результата, без
	// ошибки и со списком входов, который уже можно показать.
	if created.Error != nil || len(created.Results) != 0 || len(created.Inputs) != 3 {
		t.Fatalf("created view = %+v", created)
	}

	// Строка в базе обязана существовать с тремя входами в порядке
	// загрузки.
	job, err := env.store.GetJob(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.State != storage.StateQueued || job.Kind != jobs.Kind {
		t.Fatalf("stored job = %s/%s", job.State, job.Kind)
	}
	if len(job.Inputs) != 3 || job.Inputs[2].Role != storage.RoleOffsets {
		t.Fatalf("inputs = %+v", job.Inputs)
	}
	for i, in := range job.Inputs[:2] {
		if in.Role != storage.RoleWAV {
			t.Fatalf("input %d role = %q", i, in.Role)
		}
		if _, err := os.Stat(in.Path); err != nil {
			t.Fatalf("input %d file missing: %v", i, err)
		}
		if filepath.Dir(in.Path) != filepath.Dir(job.Offsets()) ||
			!strings.HasPrefix(in.Path, env.uploadRoot) {
			t.Fatalf("input path %q is not inside a per-job upload directory", in.Path)
		}
	}

	// Подробный вид обязан показывать входы и (для queued-задачи) отсутствие
	// результата.
	rec = env.get(t, "/api/jobs/"+created.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status = %d: %s", rec.Code, rec.Body)
	}
	var detail jobView
	decodeView(t, rec, &detail)
	if len(detail.Inputs) != 3 || len(detail.Results) != 0 || detail.Error != nil {
		t.Fatalf("detail view = %+v", detail)
	}
}

func TestUploadRejections(t *testing.T) {
	cases := []struct {
		name   string
		files  []uploadFile
		want   int
		reason string
	}{
		{
			name:   "one WAV is below the minimum",
			files:  []uploadFile{wavUpload("a.wav", okWAV(8000, 4)), offsetsOf(0)},
			want:   http.StatusBadRequest,
			reason: "2..5",
		},
		{
			name: "six WAVs exceed the maximum",
			files: []uploadFile{
				wavUpload("1.wav", okWAV(8000, 4)), wavUpload("2.wav", okWAV(8000, 4)),
				wavUpload("3.wav", okWAV(8000, 4)), wavUpload("4.wav", okWAV(8000, 4)),
				wavUpload("5.wav", okWAV(8000, 4)), wavUpload("6.wav", okWAV(8000, 4)),
				offsetsOf(0, 0, 0, 0, 0, 0),
			},
			want:   http.StatusBadRequest,
			reason: "не более 5",
		},
		{
			name:   "offsets file missing",
			files:  []uploadFile{wavUpload("a.wav", okWAV(8000, 4)), wavUpload("b.wav", okWAV(8000, 4))},
			want:   http.StatusBadRequest,
			reason: "смещениями",
		},
		{
			name:   "offsets count mismatches the files",
			files:  []uploadFile{wavUpload("a.wav", okWAV(8000, 4)), wavUpload("b.wav", okWAV(8000, 4)), offsetsOf(0)},
			want:   http.StatusBadRequest,
			reason: "1 значений, но загружено 2",
		},
		{
			name:   "offsets object instead of an array",
			files:  []uploadFile{wavUpload("a.wav", okWAV(8000, 4)), wavUpload("b.wav", okWAV(8000, 4)), rawOffsets(`{"0":0}`)},
			want:   http.StatusBadRequest,
			reason: "массивом целых",
		},
		{
			name:   "negative offset",
			files:  []uploadFile{wavUpload("a.wav", okWAV(8000, 4)), wavUpload("b.wav", okWAV(8000, 4)), offsetsOf(0, -1)},
			want:   http.StatusBadRequest,
			reason: "неотрицательными",
		},
		{
			name: "fractional offset",
			files: []uploadFile{wavUpload("a.wav", okWAV(8000, 4)), wavUpload("b.wav", okWAV(8000, 4)),
				rawOffsets("[0, 1.5]"),
			},
			want:   http.StatusBadRequest,
			reason: "массивом целых",
		},
		{
			name: "trailing garbage after the offsets array",
			files: []uploadFile{wavUpload("a.wav", okWAV(8000, 4)), wavUpload("b.wav", okWAV(8000, 4)),
				rawOffsets("[0, 1]\n[2]"),
			},
			want:   http.StatusBadRequest,
			reason: "после JSON-массива",
		},
		{
			name:   "mixed sample rates are refused",
			files:  []uploadFile{wavUpload("a.wav", okWAV(44100, 4)), wavUpload("b.wav", okWAV(48000, 4)), offsetsOf(0, 0)},
			want:   http.StatusBadRequest,
			reason: "частота дискретизации",
		},
		{
			name:   "not a WAV at all",
			files:  []uploadFile{wavUpload("a.wav", []byte(strings.Repeat("MP3data", 40))), wavUpload("b.wav", okWAV(8000, 4)), offsetsOf(0, 0)},
			want:   http.StatusBadRequest,
			reason: "ни на WAV",
		},
		{
			name:   "stereo WAV",
			files:  []uploadFile{wavUpload("a.wav", buildWAV(8000, 2, 16, 1, 8, 0)), wavUpload("b.wav", okWAV(8000, 4)), offsetsOf(0, 0)},
			want:   http.StatusBadRequest,
			reason: "монофонические",
		},
		{
			name:   "24-bit WAV",
			files:  []uploadFile{wavUpload("a.wav", buildWAV(8000, 1, 24, 1, 8, 0)), wavUpload("b.wav", okWAV(8000, 4)), offsetsOf(0, 0)},
			want:   http.StatusBadRequest,
			reason: "16-битные",
		},
		{
			name:   "IEEE float format",
			files:  []uploadFile{wavUpload("a.wav", buildWAV(8000, 1, 16, 3, 8, 0)), wavUpload("b.wav", okWAV(8000, 4)), offsetsOf(0, 0)},
			want:   http.StatusBadRequest,
			reason: "PCM",
		},
		{
			name:   "WAV above the per-file limit",
			files:  []uploadFile{wavUpload("big.wav", okWAV(8000, int(MaxFileBytes)/2+4096)), wavUpload("b.wav", okWAV(8000, 4)), offsetsOf(0, 0)},
			want:   http.StatusRequestEntityTooLarge,
			reason: "10 MiB",
		},
		{
			name: "offsets JSON above its limit",
			files: []uploadFile{wavUpload("a.wav", okWAV(8000, 4)), wavUpload("b.wav", okWAV(8000, 4)),
				rawOffsets("[" + strings.Repeat("0,", int(MaxOffsetsBytes/2)) + "0]"),
			},
			want:   http.StatusRequestEntityTooLarge,
			reason: "1 MiB",
		},
		{
			name:   "unknown form field",
			files:  []uploadFile{wavUpload("a.wav", okWAV(8000, 4)), wavUpload("b.wav", okWAV(8000, 4)), offsetsOf(0, 0), {field: "comment", filename: "c.txt", content: []byte("hi")}},
			want:   http.StatusBadRequest,
			reason: "comment",
		},
		{
			// Общий потолок метода (10 файлов) стоит ниже правил темы, и
			// загрузка из 11 WAV упирается сначала в «не более 5 WAV».
			// Обе проверки дают 400; здесь важна именно она.
			name:   "far too many files",
			files:  manyWAVFiles(11, 4),
			want:   http.StatusBadRequest,
			reason: "не более 5",
		},
		{
			name: "WAV after offsets.json breaks the agreed order",
			files: []uploadFile{
				wavUpload("a.wav", okWAV(8000, 4)),
				offsetsOf(0, 0),
				wavUpload("c.wav", okWAV(8000, 4)),
			},
			want:   http.StatusBadRequest,
			reason: "offsets.json",
		},
		{
			name: "a second offsets JSON",
			files: []uploadFile{
				wavUpload("a.wav", okWAV(8000, 4)),
				rawOffsets("[0, 0]"),
				rawOffsets("[0, 0]"),
				wavUpload("b.wav", okWAV(8000, 4)),
			},
			want:   http.StatusBadRequest,
			reason: "ровно один JSON-файл со смещениями",
		},
		{
			name: "file part without a filename",
			files: []uploadFile{
				wavUpload("a.wav", okWAV(8000, 4)),
				wavUpload("b.wav", okWAV(8000, 4)),
				{field: FormFieldFiles, content: []byte("[0, 0]")},
			},
			want:   http.StatusBadRequest,
			reason: "'files'",
		},
		{
			name: "params is not JSON",
			files: []uploadFile{
				paramsField("sampleRate=8000"),
				wavUpload("a.wav", okWAV(8000, 4)),
				wavUpload("b.wav", okWAV(8000, 4)),
				offsetsOf(0, 0),
			},
			want:   http.StatusBadRequest,
			reason: "'params'",
		},
		{
			name: "two params fields",
			files: []uploadFile{
				paramsField("{}"),
				paramsField("{}"),
				wavUpload("a.wav", okWAV(8000, 4)),
				wavUpload("b.wav", okWAV(8000, 4)),
				offsetsOf(0, 0),
			},
			want:   http.StatusBadRequest,
			reason: "ровно одно поле 'params'",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			// Тело присылает сам случай: часть случаев проверяет как раз
			// поле params, поэтому upload со своим params={} здесь не годится.
			rec := env.uploadRaw(t, tc.files...)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.want, rec.Body)
			}
			message := decodeError(t, rec)
			if !strings.Contains(strings.ToLower(message), strings.ToLower(tc.reason)) {
				t.Fatalf("error message %q does not mention %q", message, tc.reason)
			}
			env.assertNothingStored(t)
		})
	}
}

// TestUploadCutShortBodyIsRejected покрывает честную классификацию тела,
// оборвавшегося на середине потока: закрывающая граница так и не пришла,
// что означает испорченный запрос, а не «слишком большой».
func TestUploadCutShortBodyIsRejected(t *testing.T) {
	env := newTestEnv(t)

	full, contentType := multipartBody(t, []uploadFile{
		wavUpload("a.wav", okWAV(8000, 4)),
		wavUpload("b.wav", okWAV(8000, 4)),
		offsetsOf(0, 0),
	})
	truncated := full.Bytes()[:full.Len()-8] // убираем закрывающую границу

	req := httptest.NewRequest(http.MethodPost, "/api/jobs", bytes.NewReader(truncated))
	req.Header.Set("Content-Type", contentType)
	rec := env.do(t, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body)
	}
	if msg := decodeError(t, rec); !strings.Contains(msg, "посреди загрузки") {
		t.Fatalf("message %q should say the upload was cut short", msg)
	}
	env.assertNothingStored(t)
}

func TestUploadRejectsNonMultipart(t *testing.T) {
	env := newTestEnv(t)
	req := httptest.NewRequest(http.MethodPost, "/api/jobs",
		strings.NewReader(`{"files":["a.wav"]}`))
	req.Header.Set("Content-Type", "application/json")
	rec := env.do(t, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body)
	}
	if msg := decodeError(t, rec); !strings.Contains(msg, "multipart") {
		t.Fatalf("message %q should explain the expected content type", msg)
	}
	env.assertNothingStored(t)
}

func TestListJobsNewestFirst(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	ids := make([]string, 3)
	for i := range ids {
		job, err := env.store.CreateJob(ctx, jobs.Kind, `{}`, []storage.Input{
			{Role: storage.RoleWAV, Path: "/x/a.wav"},
			{Role: storage.RoleWAV, Path: "/x/b.wav"},
			{Role: storage.RoleOffsets, Path: "/x/o.json"},
		})
		if err != nil {
			t.Fatalf("CreateJob %d: %v", i, err)
		}
		ids[i] = job.ID
		// created_at имеет микросекундное разрешение; гарантируем
		// различимый порядок даже на грубых часах.
		time.Sleep(time.Millisecond)
	}

	rec := env.get(t, "/api/jobs")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	var list struct {
		Jobs []jobView `json:"jobs"`
	}
	decodeView(t, rec, &list)
	if len(list.Jobs) != 3 {
		t.Fatalf("jobs = %d, want 3", len(list.Jobs))
	}
	for i := 1; i < len(list.Jobs); i++ {
		if !(list.Jobs[i-1].CreatedAt > list.Jobs[i].CreatedAt) {
			t.Fatalf("not newest first: %q then %q",
				list.Jobs[i-1].CreatedAt, list.Jobs[i].CreatedAt)
		}
	}
	for _, view := range list.Jobs {
		if view.State != string(storage.StateQueued) || view.ID == "" {
			t.Fatalf("list row = %+v", view)
		}
	}
	// «Свежие первыми» означает, что последняя созданная — первая строка.
	if list.Jobs[0].ID != ids[2] {
		t.Fatalf("first row = %s, want %s", list.Jobs[0].ID, ids[2])
	}
}

func TestListJobsEmptyIsAnArray(t *testing.T) {
	env := newTestEnv(t)
	rec := env.get(t, "/api/jobs")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if body := strings.TrimSpace(rec.Body.String()); body != `{"jobs":[]}` {
		t.Fatalf("empty list body = %s, want {\"jobs\":[]}", body)
	}
}

func TestJobDetailUnknownAndMalformedIDs(t *testing.T) {
	env := newTestEnv(t)
	for _, path := range []string{
		"/api/jobs/00000000000000000000000000000000",   // корректный, но никогда не создавался
		"/api/jobs/%20%200000000000000000000000000000", // закодированный мусор — не id
		"/api/jobs/short",
		"/api/jobs/",
		"/api/jobs/DEADBEEFDEADBEEFDEADBEEFDEADBEEF", // верхний регистр — не наши id
	} {
		rec := env.get(t, path)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404: %s", path, rec.Code, rec.Body)
		}
	}
}

func TestResultsRequireSucceededJob(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// Заводим одну задачу через настоящий путь очереди, чтобы работали
	// стражи Finalize.
	if _, err := env.store.CreateJob(ctx, jobs.Kind, `{}`, []storage.Input{
		{Role: storage.RoleWAV, Path: "/x/a.wav"},
		{Role: storage.RoleWAV, Path: "/x/b.wav"},
		{Role: storage.RoleOffsets, Path: "/x/o.json"},
	}); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	claimed, err := env.store.ClaimJob(ctx, "w-test", time.Minute)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimJob: %v %v", claimed, err)
	}

	// Running: результаты conceptually есть, но ещё не закоммичены.
	rec := env.get(t, "/api/jobs/"+claimed.ID+"/results/mix.wav")
	if rec.Code != http.StatusConflict {
		t.Fatalf("running job download = %d, want 409: %s", rec.Code, rec.Body)
	}

	// Finalize как отказ: сообщение о конфликте обязано сказать это прямо.
	ok, err := env.store.Finalize(ctx, claimed.ID, "w-test", storage.StateFailed,
		nil, &storage.Failure{Code: storage.CodeWorkerFailed, Message: "bad wav"})
	if err != nil || !ok {
		t.Fatalf("Finalize failed: %v %v", ok, err)
	}
	rec = env.get(t, "/api/jobs/"+claimed.ID+"/results/mix.wav")
	if rec.Code != http.StatusConflict {
		t.Fatalf("failed job download = %d, want 409", rec.Code)
	}

	// Вторая задача доходит до succeeded с настоящими файлами на диске.
	mixPath := filepath.Join(t.TempDir(), "mix.wav")
	if err := os.WriteFile(mixPath, []byte("RIFFmixed"), 0o644); err != nil {
		t.Fatal(err)
	}
	reportPath := filepath.Join(t.TempDir(), "report.json")
	if err := os.WriteFile(reportPath, []byte(`{"length":3}`), 0o644); err != nil {
		t.Fatal(err)
	}
	job2, err := env.store.CreateJob(ctx, jobs.Kind, `{}`, []storage.Input{
		{Role: storage.RoleWAV, Path: "/x/a.wav"},
		{Role: storage.RoleWAV, Path: "/x/b.wav"},
		{Role: storage.RoleOffsets, Path: "/x/o.json"},
	})
	if err != nil {
		t.Fatalf("CreateJob 2: %v", err)
	}
	claimed2, err := env.store.ClaimJob(ctx, "w-test", time.Minute)
	if err != nil || claimed2 == nil || claimed2.ID != job2.ID {
		t.Fatalf("second claim: %v %v", claimed2, err)
	}
	if _, err := env.store.Finalize(ctx, job2.ID, "w-test", storage.StateSucceeded,
		&storage.Result{WAVPath: mixPath, ReportPath: reportPath, SizeBytes: 9}, nil); err != nil {
		t.Fatalf("Finalize ok: %v", err)
	}

	rec = env.get(t, "/api/jobs/"+job2.ID+"/results/mix.wav")
	if rec.Code != http.StatusOK {
		t.Fatalf("succeeded mix download = %d: %s", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "audio/wav" {
		t.Fatalf("content type = %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "mix.wav") {
		t.Fatalf("content disposition = %q", cd)
	}
	if rec.Body.String() != "RIFFmixed" {
		t.Fatalf("body = %q", rec.Body)
	}

	rec = env.get(t, "/api/jobs/"+job2.ID+"/results/report.json")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("report download = %d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}

	// Запросы Range обязаны работать, чтобы браузер мог перемотывать mix.wav.
	rangeReq := httptest.NewRequest(http.MethodGet, "/api/jobs/"+job2.ID+"/results/mix.wav", nil)
	rangeReq.Header.Set("Range", "bytes=1-3")
	rec = env.do(t, rangeReq)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "IFF" {
		t.Fatalf("range = %d %q, want 206 \"IFF\"", rec.Code, rec.Body)
	}

	// Неизвестные имена результатов и неизвестные id не раскрывают файловую
	// систему.
	rec = env.get(t, "/api/jobs/"+job2.ID+"/results/secret.txt")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown result = %d, want 404", rec.Code)
	}
	rec = env.get(t, "/api/jobs/"+job2.ID+"/results/child-report.txt")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("internal file exposed: %d", rec.Code)
	}
	rec = env.get(t, "/api/jobs/00000000000000000000000000000001/results/mix.wav")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown id download = %d, want 404", rec.Code)
	}

	// Успешная задача, у которой файл исчез из-под ног API, отвечает 404,
	// а не паникует.
	if err := os.Remove(mixPath); err != nil {
		t.Fatalf("remove mix: %v", err)
	}
	rec = env.get(t, "/api/jobs/"+job2.ID+"/results/mix.wav")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("vanished file = %d, want 404: %s", rec.Code, rec.Body)
	}

	// Подробный вид успешной задачи предлагает ровно два файла результата
	// с именами, размерами и относительными адресами. mix.wav к этому
	// моменту удалён с диска (проверка «файл исчез»), поэтому его размер
	// берётся из того, что обещает база данных, а report.json — с диска.
	rec = env.get(t, "/api/jobs/"+job2.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail = %d", rec.Code)
	}
	var detail jobView
	decodeView(t, rec, &detail)
	if len(detail.Results) != 2 {
		t.Fatalf("detail results = %+v", detail.Results)
	}
	reportInfo, err := os.Stat(reportPath)
	if err != nil {
		t.Fatalf("stat report: %v", err)
	}
	for i, want := range []struct {
		name string
		size int64
	}{
		{name: "mix.wav", size: 9},
		{name: "report.json", size: reportInfo.Size()},
	} {
		got := detail.Results[i]
		if got.Name != want.name || got.URL != "/api/jobs/"+job2.ID+"/results/"+want.name {
			t.Fatalf("result %d = %+v, want %s at /api/jobs/%s/results/%s",
				i, got, want.name, job2.ID, want.name)
		}
		if got.Size != want.size {
			t.Fatalf("result %d size = %d, want %d (%s)", i, got.Size, want.size, got.Name)
		}
	}
	if detail.Error != nil {
		t.Fatalf("succeeded job carries an error: %+v", detail.Error)
	}
}

func TestMethodGuards(t *testing.T) {
	env := newTestEnv(t)
	for _, tc := range []struct{ method, path string }{
		{http.MethodPut, "/api/jobs"},
		{http.MethodDelete, "/api/jobs"},
		{http.MethodPost, "/api/jobs/00000000000000000000000000000000"},
		{http.MethodDelete, "/api/jobs/00000000000000000000000000000000/results/mix.wav"},
	} {
		rec := env.do(t, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s = %d, want 405", tc.method, tc.path, rec.Code)
		}
	}
}

func TestWebUIIsServed(t *testing.T) {
	env := newTestEnv(t)

	rec := env.get(t, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("content type = %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "FileLab") ||
		!strings.Contains(rec.Body.String(), `id="wavs"`) {
		t.Fatal("index page does not carry the expected markup")
	}

	for _, path := range []string{"/style.css", "/app.js"} {
		rec := env.get(t, path)
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("GET %s = %d (%d bytes)", path, rec.Code, rec.Body.Len())
		}
	}

	// Никаких листингов каталогов, никаких обходов путей, никаких
	// сюрпризов: неизвестные имена — обычные 404 (встроенная FS содержит
	// ровно три файла).
	for _, path := range []string{"/secrets", "/internal/web.go", "/nonexistent.css", "/app.js.map"} {
		rec := env.get(t, path)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s = %d (%s), want 404", path, rec.Code, rec.Body)
		}
	}
}
