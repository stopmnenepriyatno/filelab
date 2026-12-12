// Пакет storage хранит задачи в SQLite: создание, чтение, очередь
// захвата FIFO и восстановление после падения. Все времена — UTC-строки в
// TimeLayout, который сравнивается лексикографически в хронологическом
// порядке, поэтому обычных строковых сравнений SQLite достаточно и для
// порядка задач, и для истечения аренд.
package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"filelab/migrations"

	_ "github.com/mattn/go-sqlite3"
)

// TimeLayout — это RFC3339 с обязательной шестизначной дробной частью и
// смещением UTC. Фиксированная ширина делает «раньше/позже» одинаковым и
// для этих строк, и для стоящих за ними моментов.
const TimeLayout = "2006-01-02T15:04:05.000000Z07:00"

// ErrNotFound возвращает GetJob, если id задачи не существует.
var ErrNotFound = errors.New("storage: job not found")

type Store struct {
	db *sql.DB
}

// Open открывает (создавая при необходимости) базу SQLite по path,
// применяет встроенные миграции и возвращает готовое хранилище. Путь может
// быть простым именем файла или любым URI, который принимает драйвер
// (включая ":memory:").
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite3", uri(path))
	if err != nil {
		return nil, fmt.Errorf("storage: open %q: %w", path, err)
	}

	// Одно соединение на процесс: каждая запись — короткая IMMEDIATE-
	// транзакция, а busy_timeout сериализует остальное, поэтому несколько
	// процессов делят файл без взаимных блокировок чтения-в записи.
	db.SetMaxOpenConns(1)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("storage: ping %q: %w", path, err)
	}
	if err := applyMigrations(ctx, db); err != nil {
		db.Close()
		return nil, err
	}

	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// DB отдаёт сырой handle слоям выше (пакету jobs), которые выполняют свои
// запросы; они обязаны держать все транзакции короткими.
func (s *Store) DB() *sql.DB { return s.db }

// uri добавляет то, на что рассчитывает конструкция очереди: WAL даёт
// читателям работать рядом с единственным писателем, busy_timeout заставляет
// межпроцессный захват ждать блокировку вместо отказа, _txlock=immediate
// берёт писательский лок сразу, чтобы два захвата не deadlock'нулись на
// повышении чтения до записи, а foreign_keys держит живым каскад job_inputs.
func uri(path string) string {
	// Драйвер mattn принимает по одному именованному параметру на pragma, а
	// не общий список _pragma=.
	const options = "_busy_timeout=10000&_journal_mode=WAL&_foreign_keys=1&_txlock=immediate"
	switch {
	case strings.HasPrefix(path, "file:"):
		if strings.Contains(path, "?") {
			return path + "&" + options
		}
		return path + "?" + options
	case path == ":memory:":
		// Обычный handle ":memory:" даёт каждому соединению собственную базу,
		// что ломает разделение; shared-cache file URI — нет.
		return "file:filelab-memory?mode=memory&cache=shared&" + options
	default:
		return "file:" + path + "?" + options
	}
}

// isBusy определяет, что SQLite отказался выполнять из-за блокировки у
// другого писателя даже после busy_timeout. Драйвер не экспортирует для
// это сентинел, поэтому проверяется текст; вызывающие считают busy
// временной ошибкой, но точно не падением задачи.
func isBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "SQLITE_BUSY")
}

// retryBusy выполняет op до 3 раз с короткими паузами, пока ошибка — это
// блокировка и контекст ещё жив.
func retryBusy(ctx context.Context, op func() error) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(20 * time.Millisecond << attempt)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		err = op()
		if err == nil || !isBusy(err) {
			return err
		}
	}
	return err
}

// applyMigrations создаёт schema_migrations и применяет каждый встроенный
// .sql-файл, номера которого ещё не записаны, по одному файлу на
// транзакцию.
func applyMigrations(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx,
		`CREATE TABLE IF NOT EXISTS schema_migrations (
			version    INTEGER PRIMARY KEY,
			applied_at TEXT NOT NULL
		)`); err != nil {
		return fmt.Errorf("storage: create schema_migrations: %w", err)
	}

	files, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		return fmt.Errorf("storage: list migrations: %w", err)
	}
	sort.Strings(files)

	applied := make(map[int]bool)
	rows, err := db.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("storage: read schema_migrations: %w", err)
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return fmt.Errorf("storage: scan schema_migrations: %w", err)
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("storage: iterate schema_migrations: %w", err)
	}
	rows.Close()

	for _, name := range files {
		version, err := versionOf(name)
		if err != nil {
			return err
		}
		if applied[version] {
			continue
		}

		payload, err := migrations.FS.ReadFile(name)
		if err != nil {
			return fmt.Errorf("storage: read migration %s: %w", name, err)
		}

		err = inTx(ctx, db, func(tx *sql.Tx) error {
			// Чтение набора применённых выше происходит до захвата писательского
			// лока, поэтому API и worker, одновременно открывающие новую базу,
			// могут оба дойти до этого места. Транзакция IMMEDIATE, поэтому
			// конкурентное применение либо закоммитилось до нашего лока (повторная
			// проверка ниже это увидит и пропустит), либо ждёт нашего коммита:
			// один и тот же файл никогда не выполнится дважды до "table already
			// exists".
			var seen int
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, version).Scan(&seen); err != nil {
				return fmt.Errorf("recheck %s: %w", name, err)
			}
			if seen > 0 {
				return nil // пока мы ждали, победитель гонки уже всё закоммитил
			}
			if _, err := tx.ExecContext(ctx, string(payload)); err != nil {
				return fmt.Errorf("exec %s: %w", name, err)
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
				version, utc(time.Now())); err != nil {
				return fmt.Errorf("record %s: %w", name, err)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("storage: apply migration: %w", err)
		}
	}
	return nil
}

// versionOf вынимает числовой префикс из "0001_init.sql". Файл без него —
// ошибка сборки, а не пользовательский ввод, поэтому это жёсткая ошибка.
func versionOf(name string) (int, error) {
	base := path.Base(name)
	digits := base
	for i, r := range base {
		if r < '0' || r > '9' {
			digits = base[:i]
			break
		}
	}
	if digits == "" {
		return 0, fmt.Errorf("storage: migration %q has no numeric prefix", base)
	}
	version, err := strconv.Atoi(digits)
	if err != nil {
		return 0, fmt.Errorf("storage: migration %q has bad prefix: %w", base, err)
	}
	return version, nil
}

// inTx выполняет fn внутри одной IMMEDIATE-транзакции (соединение открыто с
// _txlock=immediate) и повторяет транзакцию целиком, пока SQLite сообщает о
// блокировке.
func inTx(ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) error) error {
	return retryBusy(ctx, func() error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("storage: begin: %w", err)
		}
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback()
			}
		}()
		if err := fn(tx); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("storage: commit: %w", err)
		}
		committed = true
		return nil
	})
}

// execOnce выполняет один запрос, повторяя, пока SQLite сообщает о
// блокировке.
func (s *Store) execOnce(ctx context.Context, query string, args ...any) (sql.Result, error) {
	var result sql.Result
	err := retryBusy(ctx, func() error {
		var err error
		result, err = s.db.ExecContext(ctx, query, args...)
		return err
	})
	return result, err
}

// queryRowOnce выполняет запрос на одну строку, повторяя, пока SQLite
// сообщает о блокировке.
func (s *Store) queryRowOnce(ctx context.Context, query string, args ...any) *sql.Row {
	// У Row нет собственного повтора: оберните scan маленьким хелпером в
	// месте вызова. Для чтений здесь этого достаточно, потому что с WAL
	// читатели не блокируются надолго.
	return s.db.QueryRowContext(ctx, query, args...)
}

// utc показывает t как UTC-строку в TimeLayout.
func utc(t time.Time) string { return t.UTC().Format(TimeLayout) }
