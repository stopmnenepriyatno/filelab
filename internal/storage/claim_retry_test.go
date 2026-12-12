package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// TestClaimJobRetryAfterBusyCommit моделирует повтор транзакций,
// который выполняет inTx: обычный SQLITE_BUSY может всплыть аж на COMMIT,
// поэтому первая попытка может выбрать задачу A, пометить её running и всё
// равно быть откаченной. Повтор обязан опубликовать только то, что
// коммитящая попытка захватила на самом деле — устаревший id из
// откаченной попытки отдал бы runner'у задачу, которую он никогда не
// захватывал (здесь ею владеет другой worker "thief").
//
// Занятость создаётся детерминированно: база работает в режиме
// rollback-journal с busy_timeout=0 у захватывающего, а отдельное
// соединение-читатель держит открытую транзакцию чтения через первые две
// попытки COMMIT захватывающего (COMMIT требует EXCLUSIVE и немедленно
// падает против SHARED-лока читателя). Второй worker за окно паузы
// вычерпывает всю очередь, поэтому третья, последняя попытка ничего не
// захватывает; после исправления она возвращает (nil, nil), до
// исправления возвращала id задачи первой попытки.
func TestClaimJobRetryAfterBusyCommit(t *testing.T) {
	const claimant = "retry-worker"
	const thief = "thief-worker"

	path := filepath.Join(t.TempDir(), "busy-retry.db")

	// Схема (и тестовые данные) через обычное хранилище, затем закрытие:
	// соединение-захватывающий переводит файл в режим rollback-journal при
	// первом подключении, где COMMIT против читателя действительно может
	// ответить SQLITE_BUSY.
	base, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	ids := make([]string, 3)
	for i := range ids {
		job, err := base.CreateJob(context.Background(), KindForTest, `{}`, sampleInputs(t))
		if err != nil {
			base.Close()
			t.Fatalf("seed job %d: %v", i, err)
		}
		ids[i] = job.ID
	}
	base.Close()

	// Захватывающий: транзакции IMMEDIATE, busy_timeout=0, чтобы залоченный
	// COMMIT падал сразу, и inTx повторял, а не ждал.
	claimantDB := openRaw(t, path, "_journal_mode=DELETE&_busy_timeout=0&_txlock=immediate")
	defer claimantDB.Close()
	claimantStore := &Store{db: claimantDB}

	// Читатель: BEGIN + SELECT паркует на файле SHARED-лок чтения;
	// каждый попытанный при открытом локе COMMIT падает с SQLITE_BUSY.
	reader := openRaw(t, path, "_busy_timeout=0")
	ctx := context.Background()
	rtx, err := reader.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("reader begin: %v", err)
	}
	var n int
	if err := rtx.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs`).Scan(&n); err != nil {
		rtx.Rollback()
		reader.Close()
		t.Fatalf("reader select: %v", err)
	}

	// Отпустить лок чтения через 80 мс: расписание попыток захватывающего
	// ограничено паузами (~t+2мс, ~t+42мс, ~t+122мс), поэтому освобождение
	// попадает между попыткой 2 (обязана всё ещё падать) и попыткой 3
	// (обязана удаться). Сон — это нижняя граница, никогда не досрочный
	// отпуск, что делает тест нечувствительным к загрузке планировщика.
	release := make(chan struct{})
	go func() {
		time.Sleep(80 * time.Millisecond)
		_ = rtx.Commit()
		_ = reader.Close()
		close(release)
	}()

	type claimResult struct {
		job *Job
		err error
	}
	claims := make(chan claimResult, 1)
	go func() {
		job, err := claimantStore.ClaimJob(ctx, claimant, time.Minute)
		claims <- claimResult{job, err}
	}()

	// Дать попыткам 1 и 2 сгореть о читателя, после чего второй worker
	// забирает всю очередь: к попытке 3 в очереди ничего не осталось.
	time.Sleep(50 * time.Millisecond)
	<-release
	thiefDB := openRaw(t, path, "_busy_timeout=10000&_txlock=immediate")
	defer thiefDB.Close()
	thiefStore := &Store{db: thiefDB}
	for i := 0; i < 3; i++ {
		if _, err := thiefStore.ClaimJob(ctx, thief, time.Minute); err != nil {
			t.Fatalf("thief claim %d: %v", i, err)
		}
	}

	res := <-claims
	if res.err != nil {
		// Терпимая деградация при тяжёлой загрузке планировщика: если и
		// последняя попытка проиграла конкуренцию за лок, ClaimJob вообще не
		// возвращает задачу, и устаревший id наружу не вырвется. Всё, кроме отказа
		// из-за занятости, по-прежнему ошибка.
		if !isBusy(res.err) {
			t.Fatalf("claim: unexpected error %v", res.err)
		}
		if res.job != nil {
			t.Fatalf("claim returned job %s together with error %v", res.job.ID, res.err)
		}
		t.Logf("claimant lost all three attempts to lock contention: schedule drifted, still safe")
		return
	}
	if res.job == nil {
		// Запланированная форма: последняя попытка ничего не захватила.
		return
	}
	// Возвращённая задача обязана быть захвачена именно этим вызовом.
	// Получить id первой (откаченной) попытки — теперь принадлежащий
	// thief — это тот баг, который тест и фиксирует.
	if res.job.WorkerID != claimant || res.job.State != StateRunning {
		t.Fatalf("claim returned job %s as %s/%s, but this call never committed a claim"+
			" (stale id from a rolled-back attempt)", res.job.ID, res.job.State, res.job.WorkerID)
	}
}

// openRaw открывает соединение с явной конфигурацией драйвера; тесты
// используют его, чтобы выйти за производственные pragma (WAL, большой
// busy_timeout) и детерминированно спровоцировать условия блокировки.
func openRaw(t *testing.T, path, options string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+path+"?"+options)
	if err != nil {
		t.Fatalf("open raw %q: %v", options, err)
	}
	// Одно соединение, чтобы «этот лок держится» было фактом о
	// соединении целиком, а не об одном соединении из пула.
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		t.Fatalf("ping raw %q: %v", options, err)
	}
	return db
}
