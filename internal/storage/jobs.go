package storage

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// State — состояние жизненного цикла задачи.
type State string

const (
	StateQueued    State = "queued"
	StateRunning   State = "running"
	StateSucceeded State = "succeeded"
	StateFailed    State = "failed"
)

// Роли входов задачи темы 11: 2..5 WAV-файлов плюс ровно один JSON
// смещений. Пути записываются так, как их будет читать worker.
const (
	RoleWAV     = "wav"
	RoleOffsets = "offsets"
)

// Значения ErrorCode, которые порождает сам FileLab. Всё остальное приходит
// из сообщений модуля audio и сохраняется под CodeWorkerFailed.
const (
	CodeInterrupted   = "interrupted"
	CodeTimeout       = "timeout"
	CodeCrashed       = "crashed"
	CodeSpawnFailed   = "spawn_failed"
	CodeLostLease     = "lost_lease"
	CodeWorkerFailed  = "worker_failed"
	CodeMissingResult = "missing_result"
)

// maxErrorMessage ограничивает текст отказа, зависящий от пользователя,
// до попадания в базу данных.
const maxErrorMessage = 2000

// Input — один файл, прикреплённый к задаче.
type Input struct {
	Role string
	Path string
}

// Result указывает на файлы, которые создала успешная задача.
type Result struct {
	WAVPath    string
	ReportPath string
	SizeBytes  int64
}

// Failure хранит причину падения задачи.
type Failure struct {
	Code    string
	Message string
}

// Job — одна строка таблицы jobs со своими входами. Времена — UTC-строки в
// TimeLayout; пустая строка означает отсутствие.
type Job struct {
	ID           string
	Kind         string
	State        State
	ParamsJSON   string
	Inputs       []Input
	CreatedAt    string
	StartedAt    string
	FinishedAt   string
	WorkerID     string
	LeaseExpires string
	ErrorCode    string
	ErrorMessage string
	Result       *Result
}

// WAVs перечисляет пути WAV-входов задачи.
func (j *Job) WAVs() []string {
	paths := make([]string, 0, len(j.Inputs))
	for _, in := range j.Inputs {
		if in.Role == RoleWAV {
			paths = append(paths, in.Path)
		}
	}
	return paths
}

// Offsets возвращает путь JSON смещений задачи ("" при отсутствии).
func (j *Job) Offsets() string {
	for _, in := range j.Inputs {
		if in.Role == RoleOffsets {
			return in.Path
		}
	}
	return ""
}

// CreateJob сохраняет новую queued-задачу с её входами в одной
// транзакции. paramsJSON обязан быть валидным JSON ("" означает «без
// параметров»).
func (s *Store) CreateJob(ctx context.Context, kind, paramsJSON string, inputs []Input) (*Job, error) {
	if strings.TrimSpace(kind) == "" {
		return nil, errors.New("storage: job kind is empty")
	}
	if paramsJSON == "" {
		paramsJSON = "{}"
	}
	if !json.Valid([]byte(paramsJSON)) {
		return nil, errors.New("storage: params are not valid JSON")
	}

	wavs, offsets := 0, 0
	for _, in := range inputs {
		switch in.Role {
		case RoleWAV:
			wavs++
		case RoleOffsets:
			offsets++
		default:
			return nil, fmt.Errorf("storage: unknown input role %q", in.Role)
		}
		if in.Path == "" {
			return nil, errors.New("storage: input path is empty")
		}
	}
	if wavs < 2 || wavs > 5 {
		return nil, fmt.Errorf("storage: expected 2..5 WAV inputs, got %d", wavs)
	}
	if offsets != 1 {
		return nil, fmt.Errorf("storage: expected exactly 1 offsets input, got %d", offsets)
	}

	id, err := newID()
	if err != nil {
		return nil, err
	}
	created := utc(time.Now())

	err = inTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO jobs (id, kind, state, params_json, created_at)
			 VALUES (?, ?, ?, ?, ?)`,
			id, kind, string(StateQueued), paramsJSON, created); err != nil {
			return fmt.Errorf("insert job: %w", err)
		}
		for pos, in := range inputs {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO job_inputs (job_id, position, role, path)
				 VALUES (?, ?, ?, ?)`,
				id, pos, in.Role, in.Path); err != nil {
				return fmt.Errorf("insert input %d: %w", pos, err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("storage: create job: %w", err)
	}

	return s.GetJob(ctx, id)
}

// GetJob загружает одну задачу с её входами либо ErrNotFound.
func (s *Store) GetJob(ctx context.Context, id string) (*Job, error) {
	j, err := scanJobRow(s.queryRowOnce(ctx,
		`SELECT `+jobColumns+`
		 FROM jobs WHERE id = ?`, id))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, fmt.Errorf("storage: job %q: %w", id, ErrNotFound)
	case err != nil:
		return nil, fmt.Errorf("storage: get job: %w", err)
	}

	inputs, err := s.listInputs(ctx, id)
	if err != nil {
		return nil, err
	}
	j.Inputs = inputs
	return j, nil
}

// ListJobs возвращает задачи от свежих к старым без входов (списку нужно
// только состояние, подробный вид использует GetJob). limit передаётся в
// SQLite как есть и обязан быть положительным; HTTP-слой его ограничивает.
func (s *Store) ListJobs(ctx context.Context, limit int) ([]*Job, error) {
	if limit < 1 {
		return nil, fmt.Errorf("storage: list limit must be >= 1, got %d", limit)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+jobColumns+`
		 FROM jobs ORDER BY created_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: list jobs: %w", err)
	}
	defer rows.Close()

	var jobs []*Job
	for rows.Next() {
		j, err := scanJobRow(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan job row: %w", err)
		}
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list jobs iterate: %w", err)
	}
	return jobs, nil
}

// rowScanner реализуют *sql.Row и *sql.Rows: одна процедура scan для
// одиночного и списочного чтения держит оба набора колонок одинаковыми.
type rowScanner interface {
	Scan(dest ...any) error
}

const jobColumns = `id, kind, state, params_json, created_at, started_at, finished_at,
	        worker_id, lease_expires_at, error_code, error_message,
	        result_wav_path, result_report_path, result_size_bytes`

// scanJobRow читает одну строку jobs; sql.ErrNoRows проходит нетронутым,
// чтобы вызывающий по-прежнему отличал «нет строки» от «нечего читать».
func scanJobRow(row rowScanner) (*Job, error) {
	var j Job
	var (
		startedAt, finishedAt sql.NullString
		workerID, lease       sql.NullString
		errCode, errMsg       sql.NullString
		wavPath, reportPath   sql.NullString
		sizeBytes             sql.NullInt64
	)
	err := row.Scan(&j.ID, &j.Kind, &j.State, &j.ParamsJSON, &j.CreatedAt,
		&startedAt, &finishedAt, &workerID, &lease,
		&errCode, &errMsg,
		&wavPath, &reportPath, &sizeBytes)
	if err != nil {
		return nil, err
	}
	j.StartedAt = startedAt.String
	j.FinishedAt = finishedAt.String
	j.WorkerID = workerID.String
	j.LeaseExpires = lease.String
	j.ErrorCode = errCode.String
	j.ErrorMessage = errMsg.String
	if wavPath.Valid && reportPath.Valid {
		j.Result = &Result{
			WAVPath:    wavPath.String,
			ReportPath: reportPath.String,
			SizeBytes:  sizeBytes.Int64,
		}
	}
	return &j, nil
}

func (s *Store) listInputs(ctx context.Context, jobID string) ([]Input, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT role, path FROM job_inputs WHERE job_id = ? ORDER BY position`, jobID)
	if err != nil {
		return nil, fmt.Errorf("storage: list inputs: %w", err)
	}
	defer rows.Close()

	var inputs []Input
	for rows.Next() {
		var in Input
		if err := rows.Scan(&in.Role, &in.Path); err != nil {
			return nil, fmt.Errorf("storage: scan input: %w", err)
		}
		inputs = append(inputs, in)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate inputs: %w", err)
	}
	return inputs, nil
}

// ClaimJob атомарно переносит старейшую queued-задачу в running под
// workerID с арендой указанной длительности и возвращает её. Возвращает
// (nil, nil), когда очередь пуста. Захват — одна транзакция IMMEDIATE,
// поэтому два worker'а, претендующие на одну задачу, выстраиваются в
// очередь на писательский лок SQLite, и ровно один забирает задачу.
func (s *Store) ClaimJob(ctx context.Context, workerID string, lease time.Duration) (*Job, error) {
	if workerID == "" {
		return nil, errors.New("storage: worker id is empty")
	}
	if lease <= 0 {
		return nil, errors.New("storage: lease duration must be positive")
	}

	var claimed string
	err := inTx(ctx, s.db, func(tx *sql.Tx) error {
		// inTx перезапускает весь этот колбэк, когда SQLite сообщает о
		// блокировке, а чистый SQLITE_BUSY может всплыть аж на COMMIT — после
		// того как выбор и обновление ниже уже «удались» и были откачены.
		// Поэтому каждая попытка начинается со сброса результата предыдущей:
		// id остаётся только от попытки, дошедшей до COMMIT (последний вызов,
		// прямо перед возвратом nil из inTx). Без этого сброса повторенный
		// захват мог бы вернуть id из откаченной попытки, даже если сам повтор
		// ничего не захватил.
		claimed = ""
		var id string
		err := tx.QueryRowContext(ctx,
			`SELECT id FROM jobs WHERE state = 'queued'
			 ORDER BY created_at, id LIMIT 1`).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // захватывать нечего
		}
		if err != nil {
			return fmt.Errorf("pick next job: %w", err)
		}

		now := time.Now().UTC()
		res, err := tx.ExecContext(ctx,
			`UPDATE jobs
			 SET state = 'running', started_at = ?, worker_id = ?, lease_expires_at = ?
			 WHERE id = ? AND state = 'queued'`,
			utc(now), workerID, utc(now.Add(lease)), id)
		if err != nil {
			return fmt.Errorf("claim job: %w", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("claim job rows: %w", err)
		}
		if affected != 1 {
			// Писательский лок удерживается всю транзакцию, поэтому это баг, а
			// не гонка; сообщаем о нём вместо молчаливого захвата.
			return fmt.Errorf("claim job %s: state changed under the write lock", id)
		}
		claimed = id
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("storage: claim: %w", err)
	}
	if claimed == "" {
		return nil, nil
	}
	return s.GetJob(ctx, claimed)
}

// RenewLease продлевает аренду всё ещё работающей задачи этого worker'а.
// Возвращает false, когда задача больше не принадлежит этому worker'у
// (завершена, упала или отобрана), — runner считает это как «остановить
// потомка».
func (s *Store) RenewLease(ctx context.Context, jobID, workerID string, lease time.Duration) (bool, error) {
	if lease <= 0 {
		return false, errors.New("storage: lease duration must be positive")
	}
	res, err := s.execOnce(ctx,
		`UPDATE jobs SET lease_expires_at = ?
		 WHERE id = ? AND worker_id = ? AND state = 'running'`,
		utc(time.Now().UTC().Add(lease)), jobID, workerID)
	if err != nil {
		return false, fmt.Errorf("storage: renew lease: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("storage: renew lease rows: %w", err)
	}
	return affected == 1, nil
}

// Finalize переводит задачу, захваченную workerID, в succeeded или failed.
// Переход удаётся, только пока строка всё ещё 'running' за тем же
// worker'ом, поэтому worker, у которого истекла аренда и чью задачу
// восстановление пометило прерванной, не может её воскресить. Второй
// результат сообщает, произошёл ли переход; false при nil-ошибке означает
// «кто-то уже закрыл задачу».
//
// Вызывающий обязан заранее переименовать файлы результатов на место:
// база данных — это точка коммита.
func (s *Store) Finalize(ctx context.Context, jobID, workerID string, state State, result *Result, failure *Failure) (bool, error) {
	if workerID == "" {
		return false, errors.New("storage: worker id is empty")
	}

	var query string
	var args []any

	switch state {
	case StateSucceeded:
		if result == nil || result.WAVPath == "" || result.ReportPath == "" {
			return false, errors.New("storage: succeeded finalize needs both result paths")
		}
		query = `UPDATE jobs
		         SET state = 'succeeded', finished_at = ?,
		             error_code = NULL, error_message = NULL,
		             result_wav_path = ?, result_report_path = ?, result_size_bytes = ?,
		             lease_expires_at = NULL
		         WHERE id = ? AND worker_id = ? AND state = 'running'`
		args = []any{utc(time.Now().UTC()),
			result.WAVPath, result.ReportPath, result.SizeBytes,
			jobID, workerID}
	case StateFailed:
		if failure == nil || failure.Code == "" {
			return false, errors.New("storage: failed finalize needs a failure code")
		}
		query = `UPDATE jobs
		         SET state = 'failed', finished_at = ?,
		             error_code = ?, error_message = ?,
		             lease_expires_at = NULL
		         WHERE id = ? AND worker_id = ? AND state = 'running'`
		args = []any{utc(time.Now().UTC()), failure.Code,
			truncate(failure.Message, maxErrorMessage), jobID, workerID}
	default:
		return false, fmt.Errorf("storage: cannot finalize into %q", state)
	}

	res, err := s.execOnce(ctx, query, args...)
	if err != nil {
		return false, fmt.Errorf("storage: finalize: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("storage: finalize rows: %w", err)
	}
	return affected == 1, nil
}

// ExpireInterrupted восстанавливает после внезапной смерти worker'а: у
// running-задач с истёкшей арендой не может быть живого владельца, потому
// что рабочий runner продлевает аренду каждого живого потомка задолго до
// истечения. Такие задачи становятся failed с кодом interrupted; queued
// не тронуты и остаются захватываемыми. Возвращает восстановленные id.
//
// Ничего из этого не выполняется молча при Open: процесс API должен
// перезапускаться, не трогая задачи, которые живой worker ещё выполняет.
func (s *Store) ExpireInterrupted(ctx context.Context) ([]string, error) {
	now := utc(time.Now().UTC())

	var ids []string
	err := inTx(ctx, s.db, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT id FROM jobs
			 WHERE state = 'running'
			   AND (lease_expires_at IS NULL OR lease_expires_at < ?)
			 ORDER BY created_at, id`, now)
		if err != nil {
			return fmt.Errorf("find expired: %w", err)
		}
		ids = nil
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return fmt.Errorf("scan expired: %w", err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate expired: %w", err)
		}
		rows.Close()

		if len(ids) == 0 {
			return nil
		}

		placeholders := strings.Repeat("?, ", len(ids))
		placeholders = strings.TrimRight(placeholders, ", ")
		args := make([]any, 0, len(ids)+3)
		args = append(args, now, CodeInterrupted,
			"worker остановился до завершения задачи; сведение нужно отправить заново")
		for _, id := range ids {
			args = append(args, id)
		}
		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`UPDATE jobs
			 SET state = 'failed', finished_at = ?, error_code = ?, error_message = ?,
			     lease_expires_at = NULL
			 WHERE state = 'running' AND id IN (%s)`, placeholders), args...); err != nil {
			return fmt.Errorf("expire interrupted: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("storage: expire interrupted: %w", err)
	}
	return ids, nil
}

// HasPending сообщает, есть ли хотя бы одна queued-задача; runner
// использует это, чтобы отличить «очередь пуста, выход по idle» от «все
// слоты заняты».
func (s *Store) HasPending(ctx context.Context) (bool, error) {
	var count int
	err := s.queryRowOnce(ctx,
		`SELECT COUNT(*) FROM jobs WHERE state = 'queued'`).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("storage: count queued: %w", err)
	}
	return count > 0, nil
}

// CountByState возвращает, сколько задач находится в каждом состоянии.
func (s *Store) CountByState(ctx context.Context) (map[State]int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT state, COUNT(*) FROM jobs GROUP BY state`)
	if err != nil {
		return nil, fmt.Errorf("storage: count states: %w", err)
	}
	defer rows.Close()

	counts := make(map[State]int)
	for rows.Next() {
		var state State
		var count int
		if err := rows.Scan(&state, &count); err != nil {
			return nil, fmt.Errorf("storage: scan state count: %w", err)
		}
		counts[state] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate state counts: %w", err)
	}
	return counts, nil
}

// newID возвращает 32 hex-символа из системного генератора случайных
// чисел: без коллизий для нагрузки этой курсовой и безопасно как имя
// каталога.
func newID() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("storage: generate job id: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}

func truncate(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	// Режем по границе рун, чтобы сообщение осталось валидным UTF-8.
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
