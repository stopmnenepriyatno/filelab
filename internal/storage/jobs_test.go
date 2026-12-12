package storage

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestCreateJobStoresEveryFieldAndInputOrder(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()

	inputs := []Input{
		{Role: RoleWAV, Path: "/data/a.wav"},
		{Role: RoleWAV, Path: "/data/b.wav"},
		{Role: RoleOffsets, Path: "/data/offsets.json"},
	}
	job, err := store.CreateJob(ctx, KindForTest, `{"note":"тест"}`, inputs)
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	if job.State != StateQueued {
		t.Fatalf("new job state = %q, want queued", job.State)
	}
	if job.CreatedAt == "" || job.StartedAt != "" || job.FinishedAt != "" {
		t.Fatalf("timestamps of a fresh job: created=%q started=%q finished=%q",
			job.CreatedAt, job.StartedAt, job.FinishedAt)
	}
	if job.ParamsJSON != `{"note":"тест"}` {
		t.Fatalf("params = %q", job.ParamsJSON)
	}

	loaded, err := store.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if len(loaded.Inputs) != 3 {
		t.Fatalf("inputs = %d, want 3", len(loaded.Inputs))
	}
	for i, want := range inputs {
		if loaded.Inputs[i] != want {
			t.Fatalf("input %d = %+v, want %+v (order must follow submission)", i, loaded.Inputs[i], want)
		}
	}
	if got := loaded.WAVs(); len(got) != 2 || got[0] != "/data/a.wav" || got[1] != "/data/b.wav" {
		t.Fatalf("WAVs() = %v", got)
	}
	if loaded.Offsets() != "/data/offsets.json" {
		t.Fatalf("Offsets() = %q", loaded.Offsets())
	}
}

func TestCreateJobRejectsBadInput(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()

	twoWavs := []Input{
		{Role: RoleWAV, Path: "/a.wav"},
		{Role: RoleWAV, Path: "/b.wav"},
		{Role: RoleOffsets, Path: "/offsets.json"},
	}

	tests := []struct {
		name   string
		kind   string
		params string
		inputs []Input
	}{
		{"empty kind", "", `{}`, twoWavs},
		{"invalid params", KindForTest, `{oops`, twoWavs},
		{"one wav", KindForTest, `{}`, []Input{
			{Role: RoleWAV, Path: "/a.wav"},
			{Role: RoleOffsets, Path: "/offsets.json"},
		}},
		{"six wavs", KindForTest, `{}`, []Input{
			{Role: RoleWAV, Path: "/1.wav"}, {Role: RoleWAV, Path: "/2.wav"},
			{Role: RoleWAV, Path: "/3.wav"}, {Role: RoleWAV, Path: "/4.wav"},
			{Role: RoleWAV, Path: "/5.wav"}, {Role: RoleWAV, Path: "/6.wav"},
			{Role: RoleOffsets, Path: "/offsets.json"},
		}},
		{"no offsets", KindForTest, `{}`, []Input{
			{Role: RoleWAV, Path: "/a.wav"},
			{Role: RoleWAV, Path: "/b.wav"},
		}},
		{"two offsets", KindForTest, `{}`, []Input{
			{Role: RoleWAV, Path: "/a.wav"},
			{Role: RoleWAV, Path: "/b.wav"},
			{Role: RoleOffsets, Path: "/o1.json"},
			{Role: RoleOffsets, Path: "/o2.json"},
		}},
		{"unknown role", KindForTest, `{}`, []Input{
			{Role: RoleWAV, Path: "/a.wav"},
			{Role: RoleWAV, Path: "/b.wav"},
			{Role: "mp3", Path: "/c.mp3"},
			{Role: RoleOffsets, Path: "/offsets.json"},
		}},
		{"empty path", KindForTest, `{}`, []Input{
			{Role: RoleWAV, Path: "/a.wav"},
			{Role: RoleWAV, Path: ""},
			{Role: RoleOffsets, Path: "/offsets.json"},
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := store.CreateJob(ctx, tc.kind, tc.params, tc.inputs); err == nil {
				t.Fatal("CreateJob accepted invalid input, want error")
			}
		})
	}

	// Задача с пятью WAV — валидная верхняя граница правил темы.
	five := []Input{
		{Role: RoleWAV, Path: "/1.wav"}, {Role: RoleWAV, Path: "/2.wav"},
		{Role: RoleWAV, Path: "/3.wav"}, {Role: RoleWAV, Path: "/4.wav"},
		{Role: RoleWAV, Path: "/5.wav"},
		{Role: RoleOffsets, Path: "/offsets.json"},
	}
	if _, err := store.CreateJob(ctx, KindForTest, "", five); err != nil {
		t.Fatalf("five WAVs plus offsets must be accepted: %v", err)
	}
}

func TestGetJobNotFound(t *testing.T) {
	store := openStore(t)
	_, err := store.GetJob(context.Background(), "deadbeef")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetJob of missing id = %v, want ErrNotFound", err)
	}
}

func TestClaimJobSetsRunningWorkerAndLease(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()

	empty, err := store.ClaimJob(ctx, "w1", time.Minute)
	if err != nil {
		t.Fatalf("ClaimJob on empty queue: %v", err)
	}
	if empty != nil {
		t.Fatalf("ClaimJob on empty queue returned %+v, want nil", empty)
	}

	job, err := store.CreateJob(ctx, KindForTest, `{}`, sampleInputs(t))
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	claimed, err := store.ClaimJob(ctx, "worker-1", time.Minute)
	if err != nil {
		t.Fatalf("ClaimJob: %v", err)
	}
	if claimed == nil || claimed.ID != job.ID {
		t.Fatalf("claimed %+v, want job %s", claimed, job.ID)
	}
	if claimed.State != StateRunning {
		t.Fatalf("state after claim = %q, want running", claimed.State)
	}
	if claimed.WorkerID != "worker-1" {
		t.Fatalf("worker = %q, want worker-1", claimed.WorkerID)
	}
	if claimed.StartedAt == "" {
		t.Fatal("started_at not set by claim")
	}

	lease, ok := queryLease(t, store, job.ID)
	if !ok {
		t.Fatal("lease_expires_at not set by claim")
	}
	expires, err := time.Parse(TimeLayout, lease)
	if err != nil {
		t.Fatalf("lease %q unparseable: %v", lease, err)
	}
	if until := time.Until(expires); until < 50*time.Second || until > time.Minute {
		t.Fatalf("lease expires in %s, want roughly a minute", until)
	}

	// Тот же worker не должен получить её дважды, и другой тоже.
	again, err := store.ClaimJob(ctx, "worker-1", time.Minute)
	if err != nil {
		t.Fatalf("second ClaimJob: %v", err)
	}
	if again != nil {
		t.Fatalf("claimed job ran twice: %+v", again)
	}
}

func TestClaimJobRejectsBadArguments(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()

	if _, err := store.ClaimJob(ctx, "", time.Minute); err == nil {
		t.Fatal("ClaimJob with empty worker id must fail")
	}
	if _, err := store.ClaimJob(ctx, "w", 0); err == nil {
		t.Fatal("ClaimJob with zero lease must fail")
	}
}

func TestRenewLease(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()

	if _, err := store.CreateJob(ctx, KindForTest, `{}`, sampleInputs(t)); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	claimed, err := store.ClaimJob(ctx, "w1", 10*time.Second)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimJob: %v / %v", claimed, err)
	}

	oldLease, _ := queryLease(t, store, claimed.ID)
	ok, err := store.RenewLease(ctx, claimed.ID, "w1", time.Minute)
	if err != nil || !ok {
		t.Fatalf("RenewLease = %v, %v; want true, nil", ok, err)
	}
	newLease, _ := queryLease(t, store, claimed.ID)
	if newLease <= oldLease {
		t.Fatalf("lease did not move forward: %q -> %q", oldLease, newLease)
	}

	ok, err = store.RenewLease(ctx, claimed.ID, "someone-else", time.Minute)
	if err != nil {
		t.Fatalf("RenewLease as other worker: %v", err)
	}
	if ok {
		t.Fatal("RenewLease succeeded for a worker that does not own the job")
	}
}

func TestFinalizeSucceededRecordsResult(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()

	if _, err := store.CreateJob(ctx, KindForTest, `{}`, sampleInputs(t)); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	claimed, err := store.ClaimJob(ctx, "w1", time.Minute)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimJob: %v / %v", claimed, err)
	}

	done, err := store.Finalize(ctx, claimed.ID, "w1", StateSucceeded, &Result{
		WAVPath:    "/data/out/mix.wav",
		ReportPath: "/data/out/report.json",
		SizeBytes:  4172,
	}, nil)
	if err != nil || !done {
		t.Fatalf("Finalize = %v, %v; want true, nil", done, err)
	}

	got, err := store.GetJob(ctx, claimed.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if got.State != StateSucceeded || got.ErrorMessage != "" || got.ErrorCode != "" {
		t.Fatalf("job after success = %+v", got)
	}
	if got.FinishedAt == "" {
		t.Fatal("finished_at not set")
	}
	if got.Result == nil || got.Result.WAVPath != "/data/out/mix.wav" ||
		got.Result.ReportPath != "/data/out/report.json" || got.Result.SizeBytes != 4172 {
		t.Fatalf("result = %+v", got.Result)
	}

	// Терминальные состояния не принимают дальнейших переходов, кто бы ни
	// пытался.
	done, err = store.Finalize(ctx, claimed.ID, "w1", StateFailed, nil, &Failure{Code: "late"})
	if err != nil {
		t.Fatalf("Finalize after success: %v", err)
	}
	if done {
		t.Fatal("a succeeded job accepted a second transition")
	}
}

func TestFinalizeGuards(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()

	if _, err := store.CreateJob(ctx, KindForTest, `{}`, sampleInputs(t)); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	claimed, err := store.ClaimJob(ctx, "owner", time.Minute)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimJob: %v / %v", claimed, err)
	}

	// Worker, который больше не владеет задачей, не может записать её итог:
	// это то, что мешает воскресшему зомби-потомку перезаписать
	// восстановление.
	done, err := store.Finalize(ctx, claimed.ID, "thief", StateSucceeded, &Result{
		WAVPath: "/x", ReportPath: "/y",
	}, nil)
	if err != nil {
		t.Fatalf("Finalize as thief: %v", err)
	}
	if done {
		t.Fatal("Finalize by a non-owner succeeded")
	}

	// Queued-задачи тоже нельзя финализировать: только у захваченной
	// (running) задачи есть владелец, которому разрешено её закрыть.
	queued, err := store.CreateJob(ctx, KindForTest, `{}`, sampleInputs(t))
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	done, err = store.Finalize(ctx, queued.ID, "owner", StateFailed, nil, &Failure{Code: "x"})
	if err != nil {
		t.Fatalf("Finalize of queued: %v", err)
	}
	if done {
		t.Fatal("Finalize moved a queued job to failed without a claim")
	}

	// Проверка аргументов в обеих ветках.
	if _, err := store.Finalize(ctx, claimed.ID, "owner", StateSucceeded, nil, nil); err == nil {
		t.Fatal("succeeded finalize without result must fail")
	}
	if _, err := store.Finalize(ctx, claimed.ID, "owner", StateFailed, nil, nil); err == nil {
		t.Fatal("failed finalize without failure must fail")
	}
	if _, err := store.Finalize(ctx, claimed.ID, "owner", StateRunning, nil, nil); err == nil {
		t.Fatal("finalize into running must fail")
	}

	// Длинные сообщения режутся по границе рун, никогда посредине руны.
	long := strings.Repeat("аб", 2000) // 2-byte runes
	done, err = store.Finalize(ctx, claimed.ID, "owner", StateFailed, nil,
		&Failure{Code: "big", Message: long})
	if err != nil || !done {
		t.Fatalf("Finalize failed job: %v / %v", done, err)
	}
	got, err := store.GetJob(ctx, claimed.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if len(got.ErrorMessage) > maxErrorMessage {
		t.Fatalf("message length %d exceeds cap %d", len(got.ErrorMessage), maxErrorMessage)
	}
	if !utf8.ValidString(got.ErrorMessage) {
		t.Fatal("truncated message is not valid UTF-8")
	}
}

func TestExpireInterruptedRecoveryMatrix(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()

	// живые: running с будущей арендой (живой worker её продлевает).
	alive, err := store.CreateJob(ctx, KindForTest, `{}`, sampleInputs(t))
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	if _, err := store.ClaimJob(ctx, "w1", time.Hour); err != nil {
		t.Fatalf("ClaimJob alive: %v", err)
	}

	// мёртвые: running, у которого аренда уже истекла (worker умер).
	dead, err := store.CreateJob(ctx, KindForTest, `{}`, sampleInputs(t))
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	if _, err := store.ClaimJob(ctx, "w1", time.Hour); err != nil {
		t.Fatalf("ClaimJob dead: %v", err)
	}
	expired := time.Now().UTC().Add(-time.Minute).Format(TimeLayout)
	execSQL(t, store, `UPDATE jobs SET lease_expires_at = ? WHERE id = ?`, expired, dead.ID)

	// забытые: running вообще без аренды — невозможная, но допустимая
	// строка, из-за которой ExpireInterrupted не обязан падать или
	// пропускать обход.
	abandoned, err := store.CreateJob(ctx, KindForTest, `{}`, sampleInputs(t))
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	execSQL(t, store,
		`UPDATE jobs SET state = 'running', started_at = ?, lease_expires_at = NULL WHERE id = ?`,
		time.Now().UTC().Format(TimeLayout), abandoned.ID)

	// ожидание: queued, обязана остаться queued и позже захватываемой.
	waiting, err := store.CreateJob(ctx, KindForTest, `{}`, sampleInputs(t))
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	ids, err := store.ExpireInterrupted(ctx)
	if err != nil {
		t.Fatalf("ExpireInterrupted: %v", err)
	}
	if len(ids) != 2 {
		t.Fatalf("recovered ids = %v, want the two dead running jobs", ids)
	}

	for _, id := range []string{dead.ID, abandoned.ID} {
		job, err := store.GetJob(ctx, id)
		if err != nil {
			t.Fatalf("GetJob %s: %v", id, err)
		}
		if job.State != StateFailed || job.ErrorCode != CodeInterrupted {
			t.Fatalf("recovered job %s = %s/%s, want failed/interrupted", id, job.State, job.ErrorCode)
		}
		if job.FinishedAt == "" {
			t.Fatalf("recovered job %s has no finished_at", id)
		}
	}

	aliveJob, err := store.GetJob(ctx, alive.ID)
	if err != nil {
		t.Fatalf("GetJob alive: %v", err)
	}
	if aliveJob.State != StateRunning {
		t.Fatalf("live job was interrupted: %s", aliveJob.State)
	}

	waitingJob, err := store.GetJob(ctx, waiting.ID)
	if err != nil {
		t.Fatalf("GetJob waiting: %v", err)
	}
	if waitingJob.State != StateQueued {
		t.Fatalf("queued job became %s", waitingJob.State)
	}
	claimed, err := store.ClaimJob(ctx, "w2", time.Minute)
	if err != nil || claimed == nil || claimed.ID != waiting.ID {
		t.Fatalf("waiting job not claimable after recovery: %v / %v", claimed, err)
	}

	// Второй обход — пустая операция.
	ids, err = store.ExpireInterrupted(ctx)
	if err != nil || len(ids) != 0 {
		t.Fatalf("second ExpireInterrupted = %v, %v; want none, nil", ids, err)
	}
}

func TestRestartOfAnotherProcessDoesNotInterruptRunningJobs(t *testing.T) {
	// Сценарий, прямо названный в требовании: API перезапускается (открывает
	// и закрывает собственное соединение или даже выполняет свой обход
	// восстановления при живой аренде), а сведение worker'а идёт.
	dir := t.TempDir()
	path := dir + "/app.db"

	worker, err := Open(path)
	if err != nil {
		t.Fatalf("Open worker store: %v", err)
	}
	defer worker.Close()

	ctx := context.Background()
	if _, err := worker.CreateJob(ctx, KindForTest, `{}`, sampleInputs(t)); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	claimed, err := worker.ClaimJob(ctx, "w1", time.Hour)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimJob: %v / %v", claimed, err)
	}

	// «Перезапуск API»: совершенно новый handle хранилища на том же файле.
	api, err := Open(path)
	if err != nil {
		t.Fatalf("Open api store: %v", err)
	}
	ids, err := api.ExpireInterrupted(ctx)
	if err != nil {
		t.Fatalf("ExpireInterrupted from api: %v", err)
	}
	if len(ids) != 0 {
		t.Fatalf("api restart interrupted live jobs: %v", ids)
	}
	if err := api.Close(); err != nil {
		t.Fatalf("Close api: %v", err)
	}

	job, err := worker.GetJob(ctx, claimed.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.State != StateRunning {
		t.Fatalf("live job state after api restart = %q", job.State)
	}
}

func TestFinalizeAfterRecoveryIsIgnored(t *testing.T) {
	// Полная гонка в миниатюре: worker умирает, восстановление помечает
	// задачу прерванной, реальный потомок завершается поздно и не должен её
	// воскресить.
	store := openStore(t)
	ctx := context.Background()

	if _, err := store.CreateJob(ctx, KindForTest, `{}`, sampleInputs(t)); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	claimed, err := store.ClaimJob(ctx, "w1", time.Hour)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimJob: %v / %v", claimed, err)
	}
	expired := time.Now().UTC().Add(-time.Second).Format(TimeLayout)
	execSQL(t, store, `UPDATE jobs SET lease_expires_at = ? WHERE id = ?`, expired, claimed.ID)

	if ids, err := store.ExpireInterrupted(ctx); err != nil || len(ids) != 1 {
		t.Fatalf("ExpireInterrupted = %v, %v", ids, err)
	}

	done, err := store.Finalize(ctx, claimed.ID, "w1", StateSucceeded, &Result{
		WAVPath: "/out/mix.wav", ReportPath: "/out/report.json",
	}, nil)
	if err != nil {
		t.Fatalf("late Finalize: %v", err)
	}
	if done {
		t.Fatal("late Finalize resurrected an interrupted job")
	}
	job, err := store.GetJob(ctx, claimed.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.State != StateFailed || job.ErrorCode != CodeInterrupted {
		t.Fatalf("job after late finalize = %s/%s", job.State, job.ErrorCode)
	}
}

func TestHasPendingAndCountByState(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()

	pending, err := store.HasPending(ctx)
	if err != nil || pending {
		t.Fatalf("HasPending on empty store = %v, %v", pending, err)
	}

	a, err := store.CreateJob(ctx, KindForTest, `{}`, sampleInputs(t))
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	b, err := store.CreateJob(ctx, KindForTest, `{}`, sampleInputs(t))
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	pending, err = store.HasPending(ctx)
	if err != nil || !pending {
		t.Fatalf("HasPending with queued jobs = %v, %v", pending, err)
	}

	if _, err := store.ClaimJob(ctx, "w1", time.Hour); err != nil {
		t.Fatalf("ClaimJob: %v", err)
	}
	if _, err := store.ClaimJob(ctx, "w1", time.Hour); err != nil {
		t.Fatalf("ClaimJob: %v", err)
	}
	if _, err := store.Finalize(ctx, a.ID, "w1", StateFailed, nil,
		&Failure{Code: "x", Message: "m"}); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if _, err := store.Finalize(ctx, b.ID, "w1", StateSucceeded, &Result{
		WAVPath: "/m.wav", ReportPath: "/r.json",
	}, nil); err != nil {
		t.Fatalf("Finalize: %v", err)
	}

	counts, err := store.CountByState(ctx)
	if err != nil {
		t.Fatalf("CountByState: %v", err)
	}
	if counts[StateSucceeded] != 1 || counts[StateFailed] != 1 ||
		counts[StateQueued] != 0 || counts[StateRunning] != 0 {
		t.Fatalf("counts = %v", counts)
	}

	pending, err = store.HasPending(ctx)
	if err != nil || pending {
		t.Fatalf("HasPending after drain = %v, %v", pending, err)
	}
}
