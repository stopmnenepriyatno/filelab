package jobs

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"filelab/internal/storage"
)

// ChildRun — всё тело дочернего процесса: он заново читает задачу из базы
// данных, выполняет сведение и оставляет результаты в dataDir. При отказе
// сообщение сохраняется в ChildReportName каталога задачи, чтобы
// родитель-worker записал его в базу; то же сообщение пишется в stderr для
// системного журнала.
//
// Дочерний процесс никогда сам не меняет состояние задачи. Родитель,
// владеющий захватом и арендой, — единственный писатель переходов задачи;
// так убитый или повреждённый потомок не может никак пометить свою задачу.
func ChildRun(ctx context.Context, store *storage.Store, jobID, dataDir string) error {
	err := run(ctx, store, jobID, dataDir)
	if err != nil {
		writeChildReport(dataDir, err)
	}
	return err
}

func run(ctx context.Context, store *storage.Store, jobID, dataDir string) error {
	if jobID == "" {
		return fmt.Errorf("jobs: дочерний процесс: не указан id задачи")
	}

	job, err := store.GetJob(ctx, jobID)
	if err != nil {
		return fmt.Errorf("jobs: child: %w", err)
	}
	if job.Kind != Kind {
		return fmt.Errorf("jobs: дочерний процесс: неизвестный род задачи %q", job.Kind)
	}
	// Свести можно только захваченную задачу: захват несёт worker и аренду,
	// а потомок, запущенный для любого другого состояния, записал бы
	// результаты, которые никто не коммитил.
	if job.State != storage.StateRunning {
		return fmt.Errorf("jobs: дочерний процесс: задача %s в состоянии %s, ожидалось running", job.ID, job.State)
	}

	if _, _, err := RunMix(job, dataDir); err != nil {
		return fmt.Errorf("jobs: child: %w", err)
	}
	return nil
}

// writeChildReport сохраняет не больше maxChildReport байт отказа, чтобы
// неостановимое сообщение не росло в каталоге задачи без предела.
const maxChildReport = 4096

func writeChildReport(dataDir string, cause error) {
	if dataDir == "" {
		return
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return
	}
	message := cause.Error()
	if len(message) > maxChildReport {
		message = message[:maxChildReport]
	}
	// По мере возможностей: родитель также откатывается к перехваченному
	// stderr.
	_ = os.WriteFile(filepath.Join(dataDir, ChildReportName), []byte(message), 0o644)
}
