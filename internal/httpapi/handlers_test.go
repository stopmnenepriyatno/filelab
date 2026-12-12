package httpapi

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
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

// ---- harness -------------------------------------------------------------

type testEnv struct {
	handler    http.Handler
	store      *storage.Store
	uploadRoot string
	dbPath     string // shared with worker subprocesses in full-flow tests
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

// upload POSTs a multipart body of (field, filename, bytes) triples.
func (e *testEnv) upload(t *testing.T, files ...uploadFile) *httptest.ResponseRecorder {
	t.Helper()
	body, contentType := multipartBody(t, files)
	req := httptest.NewRequest(http.MethodPost, "/api/jobs", body)
	req.Header.Set("Content-Type", contentType)
	return e.do(t, req)
}

type uploadFile struct {
	field    string
	filename string
	content  []byte
}

func multipartBody(t *testing.T, files []uploadFile) (*bytes.Buffer, string) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, f := range files {
		part, err := writer.CreateFormFile(f.field, f.filename)
		if err != nil {
			t.Fatalf("create form file %s: %v", f.field, err)
		}
		if _, err := part.Write(f.content); err != nil {
			t.Fatalf("write form file %s: %v", f.field, err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	return &body, writer.FormDataContentType()
}

// ---- WAV builders ---------------------------------------------------------
// The fixtures under tests/fixtures are used by the full-flow test; the
// unit tests synthesise just enough of a canonical RIFF table to pass or
// fail the header sniff. audio.ReadWAV remains the deep validator, so a
// declared data size may deliberately disagree with the bytes present.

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
	// A deterministic filler pattern keeps sizes small without all-zeros.
	for i := 0; i < pcmLen; i++ {
		buf.WriteByte(byte(i*31 + 7))
	}
	return buf.Bytes()
}

func okWAV(rate uint32, samples int) []byte {
	return buildWAV(rate, 1, 16, 1, samples, 0)
}

func offsetsOf(values ...int) uploadFile {
	payload, _ := json.Marshal(values)
	return uploadFile{field: "offsets", filename: "offsets.json", content: payload}
}

func wavUpload(name string, content []byte) uploadFile {
	return uploadFile{field: "wavs", filename: name, content: content}
}

// ---- assertions helpers ----------------------------------------------------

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

// assertNothingStored checks the promise "a rejected upload leaves neither
// a job row nor input files behind".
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

// ---- tests -----------------------------------------------------------------

func TestHealthReportsTopicAndVersion(t *testing.T) {
	env := newTestEnv(t)
	rec := env.get(t, "/api/health")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}
	var view healthView
	decodeView(t, rec, &view)
	if view.Status != "ok" || view.Topic != 11 || view.Version != "test" {
		t.Fatalf("health view = %+v", view)
	}

	// Wrong methods must not answer the health document.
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
	var created createdView
	decodeView(t, rec, &created)
	if created.ID == "" || created.State != string(storage.StateQueued) {
		t.Fatalf("created view = %+v", created)
	}
	if created.StatusURL != "/api/jobs/"+created.ID {
		t.Fatalf("statusUrl = %q", created.StatusURL)
	}

	// The database row must exist with the three inputs in upload order.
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

	// Detail view must show the inputs and (for a queued job) no result.
	rec = env.get(t, "/api/jobs/"+created.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status = %d: %s", rec.Code, rec.Body)
	}
	var detail jobView
	decodeView(t, rec, &detail)
	if len(detail.Inputs) != 3 || detail.Result != nil {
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
			reason: "at most 5",
		},
		{
			name:   "offsets file missing",
			files:  []uploadFile{wavUpload("a.wav", okWAV(8000, 4)), wavUpload("b.wav", okWAV(8000, 4))},
			want:   http.StatusBadRequest,
			reason: "offsets",
		},
		{
			name:   "offsets count mismatches the files",
			files:  []uploadFile{wavUpload("a.wav", okWAV(8000, 4)), wavUpload("b.wav", okWAV(8000, 4)), offsetsOf(0)},
			want:   http.StatusBadRequest,
			reason: "1 values but 2",
		},
		{
			name:   "offsets object instead of an array",
			files:  append([]uploadFile{wavUpload("a.wav", okWAV(8000, 4)), wavUpload("b.wav", okWAV(8000, 4))}, uploadFile{field: "offsets", filename: "o.json", content: []byte(`{"0":0}`)}),
			want:   http.StatusBadRequest,
			reason: "array of integers",
		},
		{
			name:   "negative offset",
			files:  []uploadFile{wavUpload("a.wav", okWAV(8000, 4)), wavUpload("b.wav", okWAV(8000, 4)), offsetsOf(0, -1)},
			want:   http.StatusBadRequest,
			reason: "non-negative",
		},
		{
			name: "fractional offset",
			files: []uploadFile{wavUpload("a.wav", okWAV(8000, 4)), wavUpload("b.wav", okWAV(8000, 4)),
				uploadFile{field: "offsets", filename: "o.json", content: []byte("[0, 1.5]")},
			},
			want:   http.StatusBadRequest,
			reason: "array of integers",
		},
		{
			name: "trailing garbage after the offsets array",
			files: []uploadFile{wavUpload("a.wav", okWAV(8000, 4)), wavUpload("b.wav", okWAV(8000, 4)),
				uploadFile{field: "offsets", filename: "o.json", content: []byte("[0, 1]\n[2]")},
			},
			want:   http.StatusBadRequest,
			reason: "unexpected data",
		},
		{
			name:   "mixed sample rates are refused",
			files:  []uploadFile{wavUpload("a.wav", okWAV(44100, 4)), wavUpload("b.wav", okWAV(48000, 4)), offsetsOf(0, 0)},
			want:   http.StatusBadRequest,
			reason: "sample rate",
		},
		{
			name:   "not a WAV at all",
			files:  []uploadFile{wavUpload("a.wav", []byte(strings.Repeat("MP3data", 40))), wavUpload("b.wav", okWAV(8000, 4)), offsetsOf(0, 0)},
			want:   http.StatusBadRequest,
			reason: "RIFF",
		},
		{
			name:   "stereo WAV",
			files:  []uploadFile{wavUpload("a.wav", buildWAV(8000, 2, 16, 1, 8, 0)), wavUpload("b.wav", okWAV(8000, 4)), offsetsOf(0, 0)},
			want:   http.StatusBadRequest,
			reason: "mono",
		},
		{
			name:   "24-bit WAV",
			files:  []uploadFile{wavUpload("a.wav", buildWAV(8000, 1, 24, 1, 8, 0)), wavUpload("b.wav", okWAV(8000, 4)), offsetsOf(0, 0)},
			want:   http.StatusBadRequest,
			reason: "16-bit",
		},
		{
			name:   "IEEE float format",
			files:  []uploadFile{wavUpload("a.wav", buildWAV(8000, 1, 16, 3, 8, 0)), wavUpload("b.wav", okWAV(8000, 4)), offsetsOf(0, 0)},
			want:   http.StatusBadRequest,
			reason: "PCM",
		},
		{
			name:   "WAV above the per-file limit",
			files:  []uploadFile{wavUpload("big.wav", okWAV(8000, int(MaxWAVFileBytes)/2+4096)), wavUpload("b.wav", okWAV(8000, 4)), offsetsOf(0, 0)},
			want:   http.StatusRequestEntityTooLarge,
			reason: "10 MiB",
		},
		{
			name: "offsets JSON above its limit",
			files: []uploadFile{wavUpload("a.wav", okWAV(8000, 4)), wavUpload("b.wav", okWAV(8000, 4)),
				uploadFile{field: "offsets", filename: "o.json",
					content: []byte("[" + strings.Repeat("0,", int(MaxOffsetsBytes/2)) + "0]")},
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
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			rec := env.upload(t, tc.files...)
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

// TestUploadCutShortBodyIsRejected covers the honest classification of a
// body that ends mid-stream: the closing boundary never arrives, which is
// a malformed request, not a "too large" one.
func TestUploadCutShortBodyIsRejected(t *testing.T) {
	env := newTestEnv(t)

	full, contentType := multipartBody(t, []uploadFile{
		wavUpload("a.wav", okWAV(8000, 4)),
		wavUpload("b.wav", okWAV(8000, 4)),
		offsetsOf(0, 0),
	})
	truncated := full.Bytes()[:full.Len()-8] // drop the closing boundary

	req := httptest.NewRequest(http.MethodPost, "/api/jobs", bytes.NewReader(truncated))
	req.Header.Set("Content-Type", contentType)
	rec := env.do(t, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body)
	}
	if msg := decodeError(t, rec); !strings.Contains(msg, "middle of the upload") {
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
		// created_at has microsecond resolution; guarantee a visible order
		// even on a coarse clock.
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
	// Newest first means the last created is the first row.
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
		"/api/jobs/00000000000000000000000000000000",   // well formed, never created
		"/api/jobs/%20%200000000000000000000000000000", // encoded junk is not an id
		"/api/jobs/short",
		"/api/jobs/",
		"/api/jobs/DEADBEEFDEADBEEFDEADBEEFDEADBEEF", // uppercase is not our ids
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

	// Seed one job through the real queue path so Finalize guards apply.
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

	// Running: results exist conceptually but are not committed yet.
	rec := env.get(t, "/api/jobs/"+claimed.ID+"/results/mix.wav")
	if rec.Code != http.StatusConflict {
		t.Fatalf("running job download = %d, want 409: %s", rec.Code, rec.Body)
	}

	// Finalize as failed: the conflict message must say so plainly.
	ok, err := env.store.Finalize(ctx, claimed.ID, "w-test", storage.StateFailed,
		nil, &storage.Failure{Code: storage.CodeWorkerFailed, Message: "bad wav"})
	if err != nil || !ok {
		t.Fatalf("Finalize failed: %v %v", ok, err)
	}
	rec = env.get(t, "/api/jobs/"+claimed.ID+"/results/mix.wav")
	if rec.Code != http.StatusConflict {
		t.Fatalf("failed job download = %d, want 409", rec.Code)
	}

	// A second job reaches succeeded with real files on disk.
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

	// Range requests must work so the browser can seek inside mix.wav.
	rangeReq := httptest.NewRequest(http.MethodGet, "/api/jobs/"+job2.ID+"/results/mix.wav", nil)
	rangeReq.Header.Set("Range", "bytes=1-3")
	rec = env.do(t, rangeReq)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "IFF" {
		t.Fatalf("range = %d %q, want 206 \"IFF\"", rec.Code, rec.Body)
	}

	// Unknown result names and unknown ids never leak the filesystem.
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

	// A succeeded job whose file vanished underneath the API reports 404
	// instead of panicking.
	if err := os.Remove(mixPath); err != nil {
		t.Fatalf("remove mix: %v", err)
	}
	rec = env.get(t, "/api/jobs/"+job2.ID+"/results/mix.wav")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("vanished file = %d, want 404: %s", rec.Code, rec.Body)
	}

	// The detail view of the succeeded job offers exactly the two links.
	rec = env.get(t, "/api/jobs/"+job2.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail = %d", rec.Code)
	}
	var detail jobView
	decodeView(t, rec, &detail)
	if detail.Result == nil ||
		detail.Result.MixURL != "/api/jobs/"+job2.ID+"/results/mix.wav" ||
		detail.Result.ReportURL != "/api/jobs/"+job2.ID+"/results/report.json" {
		t.Fatalf("detail result links = %+v", detail.Result)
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

	// No directory listings, no traversal, no surprises: unknown names are
	// plain 404s (the embedded FS holds exactly three files).
	for _, path := range []string{"/secrets", "/internal/web.go", "/nonexistent.css", "/app.js.map"} {
		rec := env.get(t, path)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s = %d (%s), want 404", path, rec.Code, rec.Body)
		}
	}
}
