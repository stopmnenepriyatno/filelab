// Тесты обязательного контракта из методички. Они проверяют контракт
// снаружи, а не через внутренние типы пакета: загрузка идёт полем 'files'
// и строковым полем 'params', а описание задачи читается как JSON по
// ключам. Так регрессия преподавателя («стандартный проверочный запрос
// возвращает 400») не могла бы спрятаться за совпадением структуры jobView
// и собственного же теста.
package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filelab/internal/audio"
	"filelab/internal/storage"
)

// sendMethodologyUpload отправляет multipart ровно как описывает
// методичка: повторяющееся поле 'files' с WAV-дорожками по порядку и
// offsets.json последним, плюс строковое (не файловое) поле 'params'.
func sendMethodologyUpload(t *testing.T, env *testEnv, params string,
	files ...uploadFile) *httptest.ResponseRecorder {
	t.Helper()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, f := range files {
		if f.field != FormFieldFiles {
			t.Fatalf("sendMethodologyUpload принимает только поле %q, получил %q",
				FormFieldFiles, f.field)
		}
		part, err := writer.CreateFormFile(FormFieldFiles, f.filename)
		if err != nil {
			t.Fatalf("create form file: %v", err)
		}
		if _, err := part.Write(f.content); err != nil {
			t.Fatalf("write form file: %v", err)
		}
	}
	if params != "" {
		part, err := writer.CreateFormField(FormFieldParams)
		if err != nil {
			t.Fatalf("create params field: %v", err)
		}
		// params — значение поля формы, а не файл: методичка передаёт его
		// строкой JSON.
		if _, err := part.Write([]byte(params)); err != nil {
			t.Fatalf("write params: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/jobs", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return env.do(t, req)
}

// fixtureUpload — стандартная фикстура темы 11 (a.wav, b.wav,
// offsets.json) файлами поля 'files'.
func fixtureUpload(t *testing.T) []uploadFile {
	t.Helper()
	return []uploadFile{
		{field: FormFieldFiles, filename: "a.wav", content: readFixture(t, "a.wav")},
		{field: FormFieldFiles, filename: "b.wav", content: readFixture(t, "b.wav")},
		{field: FormFieldFiles, filename: "offsets.json", content: readFixture(t, "offsets.json")},
	}
}

// fixtureWithOffsets — стандартная фикстура с другим содержимым
// offsets.json: случаи отказа меняют только смещения, не трогая дорожки.
func fixtureWithOffsets(t *testing.T, offsetsJSON string) []uploadFile {
	t.Helper()
	files := fixtureUpload(t)
	files[2] = uploadFile{
		field: FormFieldFiles, filename: "offsets.json",
		content: []byte(offsetsJSON),
	}
	return files
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	path := filepath.Join("..", "..", "tests", "fixtures", "11", name)
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("fixture %s: %v", name, err)
	}
	return content
}

// assertJobSchema читает описание задачи как JSON по ключам и проверяет
// обязательную схему методички: id, state, createdAt, startedAt,
// finishedAt, error (null или объект с code и message) и results (массив
// объектов с name, size, url). Лишние поля сервиса (kind, inputs) схему
// не ломают, поэтому проверяются только обязательные ключи.
func assertJobSchema(t *testing.T, payload []byte) map[string]any {
	t.Helper()

	var job map[string]any
	if err := json.Unmarshal(payload, &job); err != nil {
		t.Fatalf("job is not a JSON object: %v\n%s", err, payload)
	}
	for _, key := range []string{"id", "state", "createdAt", "startedAt",
		"finishedAt", "error", "results"} {
		value, ok := job[key]
		if !ok {
			t.Fatalf("job JSON misses field %q:\n%s", key, payload)
		}
		switch key {
		case "id", "state", "createdAt":
			if text, ok := value.(string); !ok || text == "" {
				t.Fatalf("field %q must be a non-empty string, got %#v", key, value)
			}
		case "startedAt", "finishedAt":
			if value != nil {
				if _, ok := value.(string); !ok {
					t.Fatalf("field %q must be a string or null, got %#v", key, value)
				}
			}
		case "error":
			if value == nil {
				continue
			}
			detail, ok := value.(map[string]any)
			if !ok {
				t.Fatalf("field 'error' must be null or an object, got %#v", value)
			}
			for _, name := range []string{"code", "message"} {
				if _, ok := detail[name].(string); !ok {
					t.Fatalf("error.%s must be a string, got %#v in %s", name, detail[name], payload)
				}
			}
		case "results":
			list, ok := value.([]any)
			if !ok {
				t.Fatalf("field 'results' must be an array, got %#v", value)
			}
			for _, item := range list {
				result, ok := item.(map[string]any)
				if !ok {
					t.Fatalf("results item must be an object, got %#v", item)
				}
				for _, name := range []string{"name", "url"} {
					if text, ok := result[name].(string); !ok || text == "" {
						t.Fatalf("results.%s must be a non-empty string, got %#v", name, result[name])
					}
				}
				size, ok := result["size"].(float64)
				if !ok || size < 0 {
					t.Fatalf("results.size must be a number, got %#v", result["size"])
				}
			}
		}
	}
	return job
}

// TestMethodologyContractFullFlow — тот самый интеграционный тест
// методички: два WAV, offsets.json и params='{}', путь через настоящего
// worker'а, схема ответов и скачивание обоих результатов.
func TestMethodologyContractFullFlow(t *testing.T) {
	bin := buildWorkerBinary(t)
	env := newTestEnv(t)
	dataDir := filepath.Join(t.TempDir(), "data")

	rec := sendMethodologyUpload(t, env, "{}", fixtureUpload(t)...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("upload = %d, want 202: %s", rec.Code, rec.Body)
	}
	created := assertJobSchema(t, rec.Body.Bytes())
	if created["state"] != string(storage.StateQueued) {
		t.Fatalf("created state = %v", created["state"])
	}
	if results, ok := created["results"].([]any); !ok || len(results) != 0 {
		t.Fatalf("queued job must advertise no results: %v", created["results"])
	}
	id, _ := created["id"].(string)

	runWorkerToIdle(t, bin, env.dbPath, dataDir)

	rec = env.get(t, "/api/jobs/"+id)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail = %d: %s", rec.Code, rec.Body)
	}
	detail := assertJobSchema(t, rec.Body.Bytes())
	if detail["state"] != string(storage.StateSucceeded) {
		t.Fatalf("state after worker = %v", detail["state"])
	}
	if detail["error"] != nil {
		t.Fatalf("succeeded job carries an error: %v", detail["error"])
	}
	if detail["startedAt"] == nil || detail["finishedAt"] == nil {
		t.Fatalf("succeeded job must report both times: %v", detail)
	}

	// После успеха в results лежат ровно mix.wav и report.json с
	// относительными адресами и nonzero размером.
	results, _ := detail["results"].([]any)
	if len(results) != 2 {
		t.Fatalf("results = %v, want mix.wav and report.json", results)
	}
	got := map[string]map[string]any{}
	for _, item := range results {
		result := item.(map[string]any)
		got[result["name"].(string)] = result
	}
	for _, name := range []string{"mix.wav", "report.json"} {
		result, ok := got[name]
		if !ok {
			t.Fatalf("results have no %q: %v", name, results)
		}
		url := result["url"].(string)
		if want := "/api/jobs/" + id + "/results/" + name; url != want {
			t.Fatalf("%s url = %q, want %q", name, url, want)
		}

		download := env.get(t, url)
		if download.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", url, download.Code, download.Body)
		}
		size := int64(result["size"].(float64))
		if size != int64(download.Body.Len()) {
			t.Fatalf("%s size = %d, but download is %d bytes", name, size, download.Body.Len())
		}
		if length := download.Header().Get("Content-Length"); length != fmt.Sprint(size) {
			t.Fatalf("%s Content-Length = %q, size field = %d", name, length, size)
		}

		if name == "mix.wav" {
			wav, err := audio.ReadWAV(bytes.NewReader(download.Body.Bytes()))
			if err != nil {
				t.Fatalf("served mix.wav is not readable: %v", err)
			}
			facts := loadControlFacts(t)
			for i, want := range facts.Samples {
				if wav.Samples[i] != want {
					t.Fatalf("sample %d = %d, want %d", i, wav.Samples[i], want)
				}
			}
		} else {
			var report audio.MixReport
			if err := json.Unmarshal(download.Body.Bytes(), &report); err != nil {
				t.Fatalf("report.json is not valid JSON: %v\n%s", err, download.Body)
			}
			if report.Length != loadControlFacts(t).Frames {
				t.Fatalf("report.length = %d, want %d", report.Length, loadControlFacts(t).Frames)
			}
		}
	}

	// GET /api/jobs использует ту же схему для каждой строки.
	rec = env.get(t, "/api/jobs")
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d", rec.Code)
	}
	var list struct {
		Jobs []json.RawMessage `json:"jobs"`
	}
	decodeView(t, rec, &list)
	if len(list.Jobs) != 1 {
		t.Fatalf("list has %d jobs, want 1", len(list.Jobs))
	}
	if row := assertJobSchema(t, list.Jobs[0]); row["id"] != id {
		t.Fatalf("list row id = %v, want %s", row["id"], id)
	}
}

// TestStandardRequestIsNotRejected — регрессия на отказ преподавателя:
// корректный запрос методички не имеет права ответить 400.
func TestStandardRequestIsNotRejected(t *testing.T) {
	env := newTestEnv(t)

	rec := sendMethodologyUpload(t, env, "{}", fixtureUpload(t)...)
	if rec.Code == http.StatusBadRequest {
		t.Fatalf("valid methodology request answered 400: %s", rec.Body)
	}
	if rec.Code != http.StatusAccepted {
		t.Fatalf("upload = %d, want 202: %s", rec.Code, rec.Body)
	}
	assertJobSchema(t, rec.Body.Bytes())
}

// TestContractBadRequestsStayBadRequest — неправильный JSON смещений и
// недопустимые параметры по-прежнему отвечают 400.
func TestContractBadRequestsStayBadRequest(t *testing.T) {
	cases := []struct {
		name   string
		params string
		files  []uploadFile
		reason string
	}{
		{
			name:   "offsets is not JSON at all",
			params: "{}",
			files:  fixtureWithOffsets(t, "{not json]"),
			reason: "смещени",
		},
		{
			name:   "negative offset",
			params: "{}",
			files:  fixtureWithOffsets(t, "[-1, 0]"),
			reason: "неотрицательными",
		},
		{
			name:   "offset count does not match the tracks",
			params: "{}",
			files:  fixtureWithOffsets(t, "[0]"),
			reason: "1 значений, но загружено 2",
		},
		{
			name:   "params is not JSON",
			params: "sampleRate: 8000",
			files:  fixtureUpload(t),
			reason: "'params'",
		},
		{
			name:   "params is an array, not an object",
			params: "[8000]",
			files:  fixtureUpload(t),
			reason: "'params'",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			rec := sendMethodologyUpload(t, env, tc.params, tc.files...)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body)
			}
			if msg := decodeError(t, rec); !containsFold(msg, tc.reason) {
				t.Fatalf("message %q does not mention %q", msg, tc.reason)
			}
			env.assertNothingStored(t)
		})
	}
}

// TestContractOversizeStaysTooLarge — превышение лимита файла остаётся
// 413, а не превращается в 400.
func TestContractOversizeStaysTooLarge(t *testing.T) {
	env := newTestEnv(t)

	big := okWAV(8000, int(MaxFileBytes)/2+4096) // ровно за пределами 10 МиБ
	rec := sendMethodologyUpload(t, env, "{}",
		uploadFile{field: FormFieldFiles, filename: "big.wav", content: big},
		uploadFile{field: FormFieldFiles, filename: "b.wav", content: readFixture(t, "b.wav")},
		uploadFile{field: FormFieldFiles, filename: "offsets.json", content: readFixture(t, "offsets.json")},
	)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413: %s", rec.Code, rec.Body)
	}
	if msg := decodeError(t, rec); !containsFold(msg, "10 MiB") {
		t.Fatalf("message %q does not name the limit", msg)
	}
	env.assertNothingStored(t)
}

// TestContractUnknownJobIs404 — неизвестное задание отвечает 404 телом
// ошибки, а не пустым описанием.
func TestContractUnknownJobIs404(t *testing.T) {
	env := newTestEnv(t)

	for _, path := range []string{
		"/api/jobs/00000000000000000000000000000000",
		"/api/jobs/00000000000000000000000000000000/results/mix.wav",
	} {
		rec := env.get(t, path)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404: %s", path, rec.Code, rec.Body)
		}
		if msg := decodeError(t, rec); msg == "" {
			t.Fatalf("GET %s returned no error message", path)
		}
	}
}

func containsFold(text, needle string) bool {
	return strings.Contains(strings.ToLower(text), strings.ToLower(needle))
}
