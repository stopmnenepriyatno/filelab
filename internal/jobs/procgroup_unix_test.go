//go:build darwin || linux

package jobs

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"filelab/internal/storage"
)

// TestRunnerKillsWholeProcessGroupOnTimeout проверяет пункт 2 разбора:
// exec.CommandContext убивает только запущенный им процесс. Приведённый
// ниже обработчик запускает фоновый sleep, затем исполняет через exec
// долгий сон на переднем плане, поэтому убийство лидера (исполненного сна)
// доказанно оставляет фоновый сон живым, если сигнал не послан всей
// группе процессов.
func TestRunnerKillsWholeProcessGroupOnTimeout(t *testing.T) {
	// Файл pid обязан жить вне каталога данных задачи: записанный отказ
	// удаляет этот каталог, а pid нужен тесту и после закрытия задачи.
	// Потомок наследует окружение тест-процесса (runner никогда не задаёт
	// cmd.Env), поэтому цель указывает переменная окружения.
	pidFile := filepath.Join(t.TempDir(), "sleep.pid")
	t.Setenv("FILELAB_TEST_SLEEP_PID", pidFile)

	handler := writeHandler(t, `
mkdir -p "$dir"
sleep 20 &
echo $! > "$FILELAB_TEST_SLEEP_PID"
exec sleep 30
`)
	// Тайм-аут щедрый (1.5 с), чтобы медленный старт процесса на
	// загруженном CI не выиграл гонку у записи скриптом своего pid-файла;
	// стороне обнаружения всё равно: без группового убийства фоновый сон
	// прожил бы до t+20 с, далеко за пределами 3-секундного окна опроса
	// ниже.
	h := newHarness(t, handler, func(c *Config) { c.JobTimeout = 1500 * time.Millisecond })
	job := h.createJob(t)

	runToIdle(t, h)

	got := h.waitForTerminal(t, job.ID)
	if got.State != storage.StateFailed || got.ErrorCode != CodeTimeout {
		t.Fatalf("job = %s/%s, want failed/%s", got.State, got.ErrorCode, CodeTimeout)
	}

	pid := readPid(t, pidFile)

	// Лидер (сон на переднем плане) мёртв, задача закрыта; фоновый сон
	// обязан последовать за ним в свой срок гибели. Без группового
	// убийства он оставался бы жив примерно до t+20 с, далеко за пределами
	// ~3 с ниже.
	deadline := time.Now().Add(3 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return // нет в живых: групповое убийство добралось до потомка
		}
		if err != nil && !errors.Is(err, syscall.EPERM) {
			t.Fatalf("signal %d: unexpected error %v", pid, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("background sleep %d survived the job timeout: the process group was not killed", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// readPid немного ждёт, пока обработчик запишет фоновый pid, и разбирает
// его.
func readPid(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		payload, err := os.ReadFile(path)
		if err == nil {
			pid, convErr := strconv.Atoi(strings.TrimSpace(string(payload)))
			if convErr != nil || pid <= 1 {
				t.Fatalf("pid file %q holds %q", path, payload)
			}
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("read %s: %v", path, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
