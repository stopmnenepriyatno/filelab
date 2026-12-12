package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"filelab/internal/storage"
)

// Коды отказов задачи, которые производит этот runner; текст сохраняется
// на русском, потому что он показывается пользователю в интерфейсе.
const (
	CodeTimeout       = storage.CodeTimeout
	CodeCrashed       = storage.CodeCrashed
	CodeSpawnFailed   = storage.CodeSpawnFailed
	CodeLostLease     = storage.CodeLostLease
	CodeInterrupted   = storage.CodeInterrupted
	CodeMissingResult = storage.CodeMissingResult
	// CodeChildFailed помечает потомка, завершившегося с ненулевым кодом
	// и своей ошибкой (проверка, битый WAV, JSON смещений): сообщение берётся
	// из отчёта потомка или его перехваченного stderr.
	CodeChildFailed = storage.CodeWorkerFailed
)

// Config настраивает Runner. Нулевые длительности и MaxParallel получают
// значения из DefaultConfig; NewRunner проверяет остальное.
type Config struct {
	Store    *storage.Store
	DBPath   string // потомок открывает тот же файл базы данных
	DataDir  string // корень каталогов результатов задач
	WorkerID string // уникален на процесс worker; генерируется, если пустой

	MaxParallel  int           // одновременно работающих потомков (по умолчанию 1)
	PollInterval time.Duration // пауза между попытками захвата (по умолчанию 1с)
	Lease        time.Duration // аренда задачи, продлевается пока работает потомок (по умолчанию 3м)
	JobTimeout   time.Duration // жёсткий тайм-аут задачи, 0 оставляет значение по умолчанию (5м)

	HandlerPath  string // исполняемый файл для дочернего процесса (по умолчанию: свой бинарник)
	ExitWhenIdle bool   // вернуться, когда очередь опустеет и ничего не работает
	Log          *log.Logger
}

// DefaultConfig — конфигурация, под которым worker работает в бою: одна
// задача за раз, трёхминутная аренда, продлеваемая каждые треть от неё, и
// пятиминутный жёсткий тайм-аут. Задачи упавшего worker'а восстанавливаются
// не позднее чем через аренду после падения, а процесс API ничего из этого
// не выполняет.
func DefaultConfig() Config {
	return Config{
		MaxParallel:  1,
		PollInterval: time.Second,
		Lease:        3 * time.Minute,
		JobTimeout:   5 * time.Minute,
	}
}

// Runner захватывает queued-задачи и даёт каждой дочерний процесс. Run
// возвращается, когда ctx отменён (после сбора потомков) или, с
// ExitWhenIdle, когда очередь опустела и все потомки завершились.
type Runner struct {
	cfg      Config
	workerID string
	active   int64 // работающие сейчас потомки — для проверки ExitWhenIdle
}

func NewRunner(cfg Config) (*Runner, error) {
	if cfg.Store == nil {
		return nil, errors.New("jobs: runner needs a store")
	}
	if cfg.DBPath == "" {
		return nil, errors.New("jobs: runner needs the database path for children")
	}
	if cfg.DataDir == "" {
		return nil, errors.New("jobs: runner needs a data directory")
	}

	def := DefaultConfig()
	if cfg.MaxParallel == 0 {
		cfg.MaxParallel = def.MaxParallel
	}
	if cfg.PollInterval == 0 {
		cfg.PollInterval = def.PollInterval
	}
	if cfg.Lease == 0 {
		cfg.Lease = def.Lease
	}
	if cfg.JobTimeout == 0 {
		cfg.JobTimeout = def.JobTimeout
	}
	if cfg.WorkerID == "" {
		host, err := os.Hostname()
		if err != nil {
			host = "host"
		}
		cfg.WorkerID = fmt.Sprintf("%s-%d-%d", host, os.Getpid(), time.Now().UnixNano())
	}
	if cfg.HandlerPath == "" {
		self, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("jobs: cannot locate own binary for the child process: %w", err)
		}
		cfg.HandlerPath = self
	}
	if cfg.Log == nil {
		cfg.Log = log.New(os.Stderr, "worker ", log.LstdFlags|log.Lmsgprefix)
	}

	if cfg.MaxParallel < 1 {
		return nil, fmt.Errorf("jobs: MaxParallel must be >= 1, got %d", cfg.MaxParallel)
	}
	// Задача длиннее аренды допустима только потому, что runner продлевает
	// аренду каждые её трети; без запаса на продления долгое сведение
	// объявлялось бы прерванным, ещё работая. Нижняя граница 3 с позволяет
	// компонентным тестам наблюдать цикл продления примерно за секунду; в бою
	// аренды — минуты.
	if cfg.Lease < 3*time.Second || cfg.JobTimeout > 3*cfg.Lease {
		return nil, fmt.Errorf(
			"jobs: lease %s is too short for a job timeout of %s "+
				"(keep JobTimeout <= 3*Lease and Lease >= 3s)", cfg.Lease, cfg.JobTimeout)
	}
	if cfg.PollInterval < 10*time.Millisecond {
		return nil, fmt.Errorf("jobs: PollInterval %s would busy the database", cfg.PollInterval)
	}

	return &Runner{cfg: cfg, workerID: cfg.WorkerID}, nil
}

// Run — цикл worker'а: восстановление, затем захват пока есть слоты,
// затем ожидание следующего тика. Каждая проблема с базой по построению
// временная: хранилище уже повторяет блокировки, а остаток логируется и
// повторяется на следующем тике, а не роняет worker.
func (r *Runner) Run(ctx context.Context) error {
	if ids, err := r.cfg.Store.ExpireInterrupted(ctx); err != nil {
		r.cfg.Log.Printf("startup recovery skipped: %v", err)
	} else if len(ids) > 0 {
		r.cfg.Log.Printf("startup recovery: %d interrupted job(s)", len(ids))
	}

	sem := make(chan struct{}, r.cfg.MaxParallel)
	ticker := time.NewTicker(r.cfg.PollInterval)
	defer ticker.Stop()

	for {
		if ids, err := r.cfg.Store.ExpireInterrupted(ctx); err != nil {
			r.cfg.Log.Printf("lease recovery: %v", err)
		} else if len(ids) > 0 {
			r.cfg.Log.Printf("lease recovery: %d job(s) interrupted", len(ids))
		}

	claimed:
		for {
			select {
			case sem <- struct{}{}:
			default:
				break claimed // все слоты заняты
			}

			job, err := r.cfg.Store.ClaimJob(ctx, r.workerID, r.cfg.Lease)
			if err != nil {
				<-sem
				if ctx.Err() != nil {
					break claimed
				}
				r.cfg.Log.Printf("claim failed: %v", err)
				break claimed // повтор на следующем тике
			}
			if job == nil {
				<-sem
				break claimed // очередь пока пуста
			}

			atomic.AddInt64(&r.active, 1)
			go func(job *storage.Job) {
				defer func() {
					atomic.AddInt64(&r.active, -1)
					<-sem
				}()
				r.runJob(ctx, job)
			}(job)
		}

		if ctx.Err() != nil {
			break
		}
		if r.cfg.ExitWhenIdle && atomic.LoadInt64(&r.active) == 0 {
			pending, err := r.cfg.Store.HasPending(ctx)
			if err != nil {
				r.cfg.Log.Printf("pending check failed: %v", err)
			} else if !pending {
				return nil
			}
		}

		select {
		case <-ctx.Done():
			// Потомки запущены с этим контекстом, поэтому его отмена уже
			// подала им сигнал; ждём их сбора ниже.
		case <-ticker.C:
		}
		if ctx.Err() != nil {
			break
		}
	}

	// Штатная остановка: каждый потомок убит отменённым контекстом,
	// runJob зафиксирует отказ, а аренда того, что зафиксировать не
	// удалось, истечёт сама.
	done := make(chan struct{})
	go func() {
		// Wait собирает потомков; Run не должен вернуться раньше, чем их
		// финализаторы запишут базу, иначе супервизор увидит строки
		// 'running', которые уже завершены.
		for {
			if atomic.LoadInt64(&r.active) == 0 {
				close(done)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		r.cfg.Log.Printf("shutdown: children still alive after 15s, leaving leases to expire")
	}
	return ctx.Err()
}

// runJob надзирать за одним потомком: запуск, продление аренды, ожидание,
// затем ровно один защищённый переход в базе. Переход — точка коммита
// задачи, поэтому результаты полностью переименованы до его попытки.
func (r *Runner) runJob(ctx context.Context, job *storage.Job) {
	dataDir := filepath.Join(r.cfg.DataDir, job.ID)

	// Отчёт потомка от предыдущей попытки аренды этой же копии runner'а
	// существовать не может (ретраев пока нет), но удаление не даст
	// устаревшему файлу сойти за текущий отказ.
	_ = os.Remove(filepath.Join(dataDir, ChildReportName))

	// runCtx убивает потомка при остановке или тайм-ауте; шаги финализации
	// используют отдельный контекст, чтобы остановка всё равно записала
	// исход.
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	timedCtx := runCtx
	if r.cfg.JobTimeout > 0 {
		var cancelTimeout context.CancelFunc
		timedCtx, cancelTimeout = context.WithTimeout(runCtx, r.cfg.JobTimeout)
		defer cancelTimeout()
	}

	cmd := exec.CommandContext(timedCtx, r.cfg.HandlerPath,
		"-child",
		"-db", r.cfg.DBPath,
		"-data-dir", dataDir,
		"-job", job.ID,
	)
	// exec.CommandContext убивает только запущенный им процесс. Обработчик
	// сегодня обычная программа, но shell-обёртка, инструмент, порождающий
	// помощников, или тестовый скрипт с `sleep &` оставляют потомков, поэтому
	// дочерний процесс стартует в собственной группе процессов, и каждое
	// убийство ниже бьёт по всей группе.
	setChildProcGroup(cmd)

	// stderr идёт в приватный временный файл, а не в пайп: в пайпе
	// cmd.Wait блокировался бы, пока каждый внучатый процесс (примешанный
	// `sleep`, зависший инструмент) не закроет свою копию, поэтому убитый
	// потомок висел бы в Wait всю жизнь внука.
	stderrFile, fileErr := os.CreateTemp("", "filelab-child-stderr-")
	if fileErr != nil {
		r.fail(job, dataDir, CodeSpawnFailed, fmt.Sprintf("сбой создания файла stderr: %v", fileErr))
		return
	}
	defer func() {
		_ = stderrFile.Close()
		_ = os.Remove(stderrFile.Name())
	}()
	cmd.Stderr = stderrFile

	leaseLost := make(chan struct{})
	var lostOnce sync.Once
	stopRenew := make(chan struct{})
	go func() {
		ticker := time.NewTicker(r.cfg.Lease / 3)
		defer ticker.Stop()
		for {
			select {
			case <-stopRenew:
				return
			case <-ticker.C:
			}
			ok, err := r.cfg.Store.RenewLease(ctx, job.ID, r.workerID, r.cfg.Lease)
			if err != nil {
				r.cfg.Log.Printf("job %s: lease renew error: %v", job.ID, err)
				continue // временно: WAL-читатели нас не блокируют, блокировки уже повторены
			}
			if !ok {
				// Задача больше не наша (восстановлена или закрыта): остановить
				// потомка, чтобы два worker'а никогда не выполняли один id.
				lostOnce.Do(func() {
					close(leaseLost)
					cancelRun()
				})
				return
			}
		}
	}()
	defer func() { close(stopRenew) }()

	if err := cmd.Start(); err != nil {
		r.fail(job, dataDir, CodeSpawnFailed, fmt.Sprintf("не удалось запустить обработчик: %v", err))
		return
	}

	// Групповое убийство, когда истёк дедлайн: сам CommandContext бьёт
	// только по лидеру группы. Установлено после cmd.Start(), чтобы чтение
	// pid было упорядочено после exec. При любом исходе потомки не должны
	// пережить надзор: и нормально завершившийся потомок, оставивший фоновую
	// работу, получает то же групповое убийство (обычно no-op с ESRCH).
	childPid := cmd.Process.Pid
	go func() {
		<-timedCtx.Done()
		killChildProcGroup(childPid)
	}()
	defer killChildProcGroup(childPid)

	waitErr := make(chan error, 1)
	go func() { waitErr <- cmd.Wait() }()

	var err error
	select {
	case err = <-waitErr:
	case <-leaseLost:
		<-waitErr
		r.fail(job, dataDir, CodeLostLease, "аренда истекла во время выполнения задачи; возможно, её забрал другой worker")
		return
	case <-ctx.Done():
		// Остановка: контекст отменяет потомка; собрать его, чтобы не
		// осталось зомби, затем записать прерывание.
		<-waitErr
		r.fail(job, dataDir, CodeInterrupted, "worker остановлен во время выполнения задачи")
		return
	}

	if exit := exitCodeOf(err); exit == 0 {
		r.succeed(job, dataDir)
		return
	}

	message := readChildReport(dataDir)
	if message == "" {
		message = readTail(stderrFile, 4096)
	}
	if message == "" {
		message = fmt.Sprintf("обработчик завершился с кодом %d", exitCodeOf(err))
	}
	code := CodeChildFailed
	if sig := signalOf(err); sig != "" {
		code = CodeCrashed
		message = fmt.Sprintf("обработчик убит сигналом %s: %s", sig, message)
	}
	if errors.Is(err, context.DeadlineExceeded) || wasTimedOut(timedCtx, ctx, err) {
		code = CodeTimeout
		message = fmt.Sprintf("задача превысила тайм-аут %s: %s", r.cfg.JobTimeout, message)
	}
	r.fail(job, dataDir, code, message)
}

// succeed проверяет переименованные результаты потомка и коммитит задачу.
// наличию файлов не верят вслепую: база не должна указывать на пути,
// которых нет, когда HTTP-слой начнёт их отдавать.
func (r *Runner) succeed(job *storage.Job, dataDir string) {
	wavPath := filepath.Join(dataDir, ResultWAVName)
	reportPath := filepath.Join(dataDir, ResultReportName)

	info, err := os.Stat(wavPath)
	if err != nil {
		r.fail(job, dataDir, CodeMissingResult, fmt.Sprintf("обработчик завершился удачно, но %s отсутствует: %v", ResultWAVName, err))
		return
	}
	if _, err := os.Stat(reportPath); err != nil {
		r.fail(job, dataDir, CodeMissingResult, fmt.Sprintf("обработчик завершился удачно, но %s отсутствует: %v", ResultReportName, err))
		return
	}

	done, err := r.finalizeDetached(job, storage.StateSucceeded, &storage.Result{
		WAVPath:    wavPath,
		ReportPath: reportPath,
		SizeBytes:  info.Size(),
	}, nil)
	if err != nil {
		r.cfg.Log.Printf("job %s: results written but the database update failed: %v", job.ID, err)
		return
	}
	if !done {
		r.cfg.Log.Printf("job %s: results written but the job was already closed by recovery", job.ID)
		return
	}
	_ = os.Remove(filepath.Join(dataDir, ChildReportName))
	r.cfg.Log.Printf("job %s succeeded", job.ID)
}

// fail записывает переход в failed и логирует, когда восстановление успело
// раньше. Записанный отказ терминален, поэтому каталог данных задачи
// (недописанные временные файлы, отчёт потомка) удаляется сразу после
// перехода; только после done, иначе восстановление могло передать задачу
// worker'у, который уже пишет в тот же каталог.
func (r *Runner) fail(job *storage.Job, dataDir, code, message string) {
	done, err := r.finalizeDetached(job, storage.StateFailed, nil, &storage.Failure{
		Code:    code,
		Message: message,
	})
	if err != nil {
		r.cfg.Log.Printf("job %s: failure %q could not be stored: %v", job.ID, code, err)
		return
	}
	if !done {
		r.cfg.Log.Printf("job %s: failure %q ignored, job already closed", job.ID, code)
		return
	}
	_ = os.RemoveAll(dataDir)
	r.cfg.Log.Printf("job %s failed (%s): %s", job.ID, code, message)
}

// finalizeDetached пишет переход даже при отменённом контексте runner'а —
// именно поэтому штатная остановка может записать прерванную задачу, а не
// полагаться на истечение аренды.
func (r *Runner) finalizeDetached(job *storage.Job, state storage.State, result *storage.Result, failure *storage.Failure) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return r.cfg.Store.Finalize(ctx, job.ID, r.workerID, state, result, failure)
}

// wasTimedOut различает «тайм-аут задачи убил потомка» и «его убила
// остановка runner'а»: при отменённых обоих контекстах ошибка wait —
// одна и та же *ExitError, поэтому решает контекст дедлайна.
func wasTimedOut(timedCtx, runCtx context.Context, err error) bool {
	return errors.Is(timedCtx.Err(), context.DeadlineExceeded) && runCtx.Err() == nil
}

// exitCodeOf превращает ошибку wait в код завершения потомка (0 для nil).
func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

// signalOf называет сигнал, убивший потомка, "" если он завершился сам.
// exec заполняет Status значением syscall.WaitStatus только для прямых
// потомков.
func signalOf(err error) string {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return ""
	}
	status, ok := exitErr.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() {
		return ""
	}
	return status.Signal().String()
}

// readChildReport ограничивает, сколько может стоить неограниченное
// сообщение потомка.
func readChildReport(dataDir string) string {
	file, err := os.Open(filepath.Join(dataDir, ChildReportName))
	if err != nil {
		return ""
	}
	defer file.Close()

	payload, err := io.ReadAll(io.LimitReader(file, 8192))
	if err != nil {
		return ""
	}
	return string(payload)
}

// readTail возвращает не больше последних limit байт из f — именно то,
// что должно быть в сообщении об отказе: последние слова перед падением, а
// не начало бесконечного журнала. f читается параллельно с записями
// потомка через ReadAt, поэтому общий offset не участвует.
func readTail(f *os.File, limit int) string {
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return ""
	}
	start := int64(0)
	if size > int64(limit) {
		start = size - int64(limit)
	}
	buf := make([]byte, size-start)
	if _, err := f.ReadAt(buf, start); err != nil && !errors.Is(err, io.EOF) {
		return ""
	}
	return strings.TrimSpace(string(buf))
}
