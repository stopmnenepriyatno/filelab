// Пакет jobs выполняет задачи сведения так, как требует архитектура
// курсовой: независимый процесс worker забирает задачи из SQLite и даёт
// каждой задаче собственный дочерний процесс, поэтому упавшее или
// текущее памятью сведение не роняет worker, а жёсткий тайм-аут может
// его остановить.
//
// Восстановление после падения построено на арендах: пока работает
// потомок, worker продлевает аренду задачи; у задачи с истёкшей арендой
// больше нет живого владельца (аренду продлевает только runner), и
// ExpireInterrupted помечает её failed с кодом interrupted. Ничего в этом
// пакете не трогает состояния задач при старте процесса дальше этой
// проверки аренд, поэтому перезапуск API — и даже любое чтение той же
// БД — не прерывает работающее сведение.
package jobs

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"filelab/internal/audio"
	"filelab/internal/storage"
)

// Kind — единственный род задач, который этот сервис производит сегодня.
const Kind = "audio_mix"

// Имена файлов результатов внутри каталога задачи.
const (
	ResultWAVName    = "mix.wav"
	ResultReportName = "report.json"

	// ChildReportName — способ, которым дочерний процесс передаёт сообщение
	// о падении родителю-воркеру; лежит в том же приватном каталоге задачи и
	// никогда не предлагается пользователям как результат.
	ChildReportName = "child-report.txt"
)

// IsResultName сообщает, является ли name одним из двух файлов, которые
// пользователь может скачать для успешной задачи. HTTP-слой принимает
// только эти имена, поэтому строка пользователя никогда не становится
// путём; сам отдаваемый путь всегда берётся из базы данных, его записал
// worker.
func IsResultName(name string) bool {
	return name == ResultWAVName || name == ResultReportName
}

// RunMix выполняет обработку темы 11 для захваченной задачи и атомарно
// материализует результаты в dataDir: каждый файл пишется по временному
// имени, синхронизируется и только потом переименовывается на место.
// Читатель (или падение) поэтому видит только целые файлы, а вызывающий
// переводит задачу в succeeded только после обоих переименований.
//
// dataDir обязан быть приватным для задачи; вызывающий гарантирует это
// каталогом с именем задачи.
func RunMix(job *storage.Job, dataDir string) (*audio.MixReport, storage.Result, error) {
	if job == nil {
		return nil, storage.Result{}, fmt.Errorf("jobs: задача не передана")
	}
	offsetsPath := job.Offsets()
	if offsetsPath == "" {
		return nil, storage.Result{}, fmt.Errorf("jobs: задача %s не имеет входа offsets", job.ID)
	}

	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, storage.Result{}, fmt.Errorf("jobs: не удалось создать каталог %s: %w", dataDir, err)
	}

	offsetsFile, err := os.Open(offsetsPath)
	if err != nil {
		return nil, storage.Result{}, fmt.Errorf("jobs: не удалось открыть файл смещений: %w", err)
	}

	wav, report, err := audio.ProcessFiles(job.WAVs(), offsetsFile)

	closeErr := offsetsFile.Close()
	if err != nil {
		return nil, storage.Result{}, err
	}
	if closeErr != nil {
		return nil, storage.Result{}, fmt.Errorf("jobs: не удалось закрыть файл смещений: %w", closeErr)
	}

	wavPath := filepath.Join(dataDir, ResultWAVName)
	size, err := writeSynced(wavPath, func(w *os.File) error {
		buffered := bufio.NewWriter(w)
		if err := audio.WriteWAV(buffered, wav); err != nil {
			return err
		}
		return buffered.Flush()
	})
	if err != nil {
		return nil, storage.Result{}, fmt.Errorf("jobs: не удалось записать %s: %w", ResultWAVName, err)
	}

	reportPayload, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return nil, storage.Result{}, fmt.Errorf("jobs: не удалось закодировать отчёт: %w", err)
	}
	reportPayload = append(reportPayload, '\n')

	reportPath := filepath.Join(dataDir, ResultReportName)
	_, err = writeSynced(reportPath, func(w *os.File) error {
		_, err := w.Write(reportPayload)
		return err
	})
	if err != nil {
		return nil, storage.Result{}, fmt.Errorf("jobs: не удалось записать %s: %w", ResultReportName, err)
	}

	return report, storage.Result{
		WAVPath:    wavPath,
		ReportPath: reportPath,
		SizeBytes:  size,
	}, nil
}

// writeSynced пишет во временный файл финального каталога, сбрасывает и
// fsync'ит его, затем переименовывает поверх name. Переименование
// атомарно в пределах одной файловой системы — поэтому каталог задачи
// держат на том же томе, что и его временные файлы.
func writeSynced(name string, write func(*os.File) error) (int64, error) {
	dir := filepath.Dir(name)
	tmp, err := os.CreateTemp(dir, filepath.Base(name)+".tmp-")
	if err != nil {
		return 0, err
	}

	err = write(tmp)
	if err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(tmp.Name())
		return 0, err
	}

	if err := os.Rename(tmp.Name(), name); err != nil {
		os.Remove(tmp.Name())
		return 0, err
	}

	info, err := os.Stat(name)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}
