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

// State is a job lifecycle state.
type State string

const (
	StateQueued    State = "queued"
	StateRunning   State = "running"
	StateSucceeded State = "succeeded"
	StateFailed    State = "failed"
)

// Input roles of a topic-11 job: 2..5 WAV files plus exactly one offsets
// JSON. Paths are recorded as the worker will read them.
const (
	RoleWAV     = "wav"
	RoleOffsets = "offsets"
)

// ErrorCode values that FileLab itself produces. Everything else comes from
// the audio module's message and is stored under CodeWorkerFailed.
const (
	CodeInterrupted   = "interrupted"
	CodeTimeout       = "timeout"
	CodeCrashed       = "crashed"
	CodeSpawnFailed   = "spawn_failed"
	CodeLostLease     = "lost_lease"
	CodeWorkerFailed  = "worker_failed"
	CodeMissingResult = "missing_result"
)

// maxErrorMessage keeps user-influenced failure text bounded before it
// reaches the database.
const maxErrorMessage = 2000

// Input is one file attached to a job.
type Input struct {
	Role string
	Path string
}

// Result points at the files a successful job produced.
type Result struct {
	WAVPath    string
	ReportPath string
	SizeBytes  int64
}

// Failure carries why a job failed.
type Failure struct {
	Code    string
	Message string
}

// Job is one row of the jobs table with its inputs attached. Timestamps are
// UTC strings in TimeLayout; empty means absent.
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

// ScanInput lists inputs ordered by their position within the job.
func (j *Job) WAVs() []string {
	paths := make([]string, 0, len(j.Inputs))
	for _, in := range j.Inputs {
		if in.Role == RoleWAV {
			paths = append(paths, in.Path)
		}
	}
	return paths
}

// Offsets returns the path of the job's offsets JSON ("" when absent).
func (j *Job) Offsets() string {
	for _, in := range j.Inputs {
		if in.Role == RoleOffsets {
			return in.Path
		}
	}
	return ""
}

// CreateJob stores a new queued job with its inputs in one transaction.
// paramsJSON must be valid JSON ("" means no parameters).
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

// GetJob loads one job with its inputs, or ErrNotFound.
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

// ListJobs returns jobs newest first without their inputs (the list view
// needs the job state, the detail view uses GetJob). limit is passed
// straight to SQLite and must be positive; the HTTP layer caps it.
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

// rowScanner is satisfied by *sql.Row and *sql.Rows: one scan routine for
// the single and the list read keeps both column sets identical.
type rowScanner interface {
	Scan(dest ...any) error
}

const jobColumns = `id, kind, state, params_json, created_at, started_at, finished_at,
	        worker_id, lease_expires_at, error_code, error_message,
	        result_wav_path, result_report_path, result_size_bytes`

// scanJobRow reads one jobs row; sql.ErrNoRows passes through untouched so
// the caller can still tell "absent" from "unreadable".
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

// ClaimJob atomically moves the oldest queued job to running under workerID
// with a lease of the given duration, and returns it. It returns (nil, nil)
// when the queue is empty. The claim is one IMMEDIATE transaction, so two
// workers racing for the same job queue up on the SQLite write lock and
// exactly one of them takes the job.
func (s *Store) ClaimJob(ctx context.Context, workerID string, lease time.Duration) (*Job, error) {
	if workerID == "" {
		return nil, errors.New("storage: worker id is empty")
	}
	if lease <= 0 {
		return nil, errors.New("storage: lease duration must be positive")
	}

	var claimed string
	err := inTx(ctx, s.db, func(tx *sql.Tx) error {
		// inTx re-runs this whole callback when SQLite reports a lock, and a
		// plain SQLITE_BUSY can surface as late as COMMIT — after the pick
		// and the update below have already "succeeded" and been rolled
		// back. So every attempt starts by discarding the previous one's
		// result: only the attempt that reaches COMMIT (the last call,
		// right before inTx returns nil) may leave an id behind. Without
		// this reset a retried claim could return a job id from a rolled-
		// back attempt even when the retry itself claimed nothing.
		claimed = ""
		var id string
		err := tx.QueryRowContext(ctx,
			`SELECT id FROM jobs WHERE state = 'queued'
			 ORDER BY created_at, id LIMIT 1`).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // nothing to claim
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
			// The write lock is held for the whole transaction, so this is a
			// bug rather than a race; report it instead of claiming silently.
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

// RenewLease pushes the lease of a still-running job of this worker forward.
// It reports false when the job is no longer this worker's (finished,
// failed or taken away), which the runner treats as "stop the child".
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

// Finalize moves a job claimed by workerID to succeeded or failed. It only
// fires while the row is still 'running' under the same worker, so a worker
// whose lease expired and whose job was recovered as interrupted can never
// resurrect it. The second return value reports whether the transition
// happened; a false with nil error means "someone else already closed it".
//
// The caller must have the result files already renamed into place before
// calling with StateSucceeded: the database is the commit point.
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

// ExpireInterrupted recovers from an abrupt worker death: running jobs
// whose lease expired cannot have a live owner any more, because a working
// runner renews the lease of every running child far before it expires.
// Such jobs become failed with code interrupted; queued jobs are untouched
// and stay claimable. Returns the ids that were recovered.
//
// Nothing here runs implicitly at Open: the API process must be able to
// restart without touching jobs a live worker is still running.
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
			"worker stopped before the job finished; the mix must be submitted again")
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

// HasPending reports whether any queued job exists; the runner uses it to
// tell "queue empty, exit when idle" from "all slots busy".
func (s *Store) HasPending(ctx context.Context) (bool, error) {
	var count int
	err := s.queryRowOnce(ctx,
		`SELECT COUNT(*) FROM jobs WHERE state = 'queued'`).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("storage: count queued: %w", err)
	}
	return count > 0, nil
}

// CountByState returns how many jobs sit in each state.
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

// newID returns 32 hex characters from the system randomness: collision
// free for this course workload and safe as a directory name.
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
	// Cut on a rune boundary so the message stays valid UTF-8.
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
