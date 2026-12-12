package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"filelab/internal/audio"
	"filelab/internal/jobs"
	"filelab/internal/storage"
)

// handleCreateJob — это POST /api/jobs: принимает одну multipart-загрузку
// (поле "wavs" с 2..5 WAV-частями по порядку, поле "offsets" с одним
// JSON), складывает её в сгенерированный каталог задачи и создаёт строку
// queued. Здесь ничего не обрабатывается, кроме дешёвой проверки
// заголовка; ответ 202 отдаёт клиенту URL статуса, а остальное делает
// worker.
//
// Любой отказ удаляет частично записанный каталог загрузки; видимое
// обещание: «либо задача в очереди, либо ничего».
func (s *Server) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, MaxRequestBodyBytes)

	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" {
		writeError(w, http.StatusBadRequest,
			"ожидалась multipart/form-data-загрузка с полями 'wavs' и 'offsets'")
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "некорректная multipart-загрузка")
		return
	}

	dir, err := os.MkdirTemp(s.uploadRoot, "job-")
	if err != nil {
		s.internalError(w, r, "create upload directory", err)
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(dir) // откат: никаких наполовину созданных входов
		}
	}()

	var (
		wavPaths  []string
		offsets   []int
		offsetsAt string
		rate      uint32 // частота дискретизации первого WAV; у всех она одинакова
		total     int64
	)

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if !bodyFailure(w, err) {
				writeError(w, http.StatusBadRequest, "malformed multipart upload")
			}
			return
		}

		switch field := part.FormName(); field {
		case "wavs":
			if part.FileName() == "" {
				part.Close()
				writeError(w, http.StatusBadRequest, "поле 'wavs' должно содержать файлы")
				return
			}
			if len(wavPaths) >= MaxWAVFiles {
				part.Close()
				writeError(w, http.StatusBadRequest,
					fmt.Sprintf("поддерживается не более %d WAV-файлов", MaxWAVFiles))
				return
			}
			// Сгенерированные имена: имя пользовательского файла здесь — не путь.
			target := filepath.Join(dir, fmt.Sprintf("track-%d.wav", len(wavPaths)))
			n, err := saveLimited(part, target, MaxWAVFileBytes, nil, &total)
			part.Close()
			if err != nil {
				if !bodyFailure(w, err) {
					s.internalError(w, r, "store uploaded WAV", err)
				}
				return
			}
			if n > MaxWAVFileBytes {
				writeError(w, http.StatusRequestEntityTooLarge,
					fmt.Sprintf("файл %s больше %s",
						describeName(part.FileName()), humanBytes(MaxWAVFileBytes)))
				return
			}
			if total > MaxTotalUploadBytes {
				writeError(w, http.StatusRequestEntityTooLarge,
					fmt.Sprintf("суммарный размер загрузки больше %s", humanBytes(MaxTotalUploadBytes)))
				return
			}
			fileRate, err := sniffWAVHeader(target)
			if err != nil {
				writeError(w, http.StatusBadRequest,
					fmt.Sprintf("%s — не принятый WAV: %v", describeName(part.FileName()), err))
				return
			}
			if rate == 0 {
				rate = fileRate
			} else if fileRate != rate {
				writeError(w, http.StatusBadRequest,
					fmt.Sprintf("у файла %s частота дискретизации %d Гц, у предыдущего файла — %d Гц; все файлы должны иметь одну частоту дискретизации",
						describeName(part.FileName()), fileRate, rate))
				return
			}
			wavPaths = append(wavPaths, target)

		case "offsets":
			if part.FileName() == "" {
				part.Close()
				writeError(w, http.StatusBadRequest, "поле 'offsets' должно содержать JSON-файл со смещениями")
				return
			}
			if offsetsAt != "" {
				part.Close()
				writeError(w, http.StatusBadRequest, "ожидается ровно один JSON-файл со смещениями")
				return
			}
			// JSON маленький, поэтому копия в памяти даёт проверку
			// без повторного чтения файла.
			var payload bytes.Buffer
			target := filepath.Join(dir, "offsets.json")
			n, err := saveLimited(part, target, MaxOffsetsBytes, &payload, &total)
			part.Close()
			if err != nil {
				if !bodyFailure(w, err) {
					s.internalError(w, r, "store offsets file", err)
				}
				return
			}
			if n > MaxOffsetsBytes {
				writeError(w, http.StatusRequestEntityTooLarge,
					fmt.Sprintf("JSON-файл со смещениями больше %s", humanBytes(MaxOffsetsBytes)))
				return
			}
			if total > MaxTotalUploadBytes {
				writeError(w, http.StatusRequestEntityTooLarge,
					fmt.Sprintf("суммарный размер загрузки больше %s", humanBytes(MaxTotalUploadBytes)))
				return
			}
			offsets, err = parseOffsets(payload.Bytes())
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			offsetsAt = target

		default:
			part.Close()
			writeError(w, http.StatusBadRequest,
				`неожиданное поле формы `+describeName(field)+
					`; нужны поля 'wavs' (2..5 WAV-файлов) и 'offsets' (один JSON-файл)`)
			return
		}
	}

	if offsetsAt == "" {
		writeError(w, http.StatusBadRequest, "не найден JSON-файл со смещениями (поле 'offsets')")
		return
	}
	if len(wavPaths) < MinWAVFiles {
		writeError(w, http.StatusBadRequest,
			fmt.Sprintf("ожидалось %d..%d WAV-файлов, получено %d", MinWAVFiles, MaxWAVFiles, len(wavPaths)))
		return
	}
	if len(offsets) != len(wavPaths) {
		writeError(w, http.StatusBadRequest,
			fmt.Sprintf("в JSON-файле со смещениями %d значений, но загружено %d WAV-файлов",
				len(offsets), len(wavPaths)))
		return
	}

	// paramsJSON фиксирует то, что уже выяснила проверка заголовка:
	// частоту дискретизации сведения. Дешёвый контекст для списка задач,
	// наничего не влияет.
	paramsJSON, err := json.Marshal(map[string]any{"sampleRate": rate})
	if err != nil { // для одного поля uint32 невозможно
		s.internalError(w, r, "encode params", err)
		return
	}

	inputs := make([]storage.Input, 0, len(wavPaths)+1)
	for _, p := range wavPaths {
		inputs = append(inputs, storage.Input{Role: storage.RoleWAV, Path: p})
	}
	inputs = append(inputs, storage.Input{Role: storage.RoleOffsets, Path: offsetsAt})

	job, err := s.store.CreateJob(r.Context(), jobs.Kind, string(paramsJSON), inputs)
	if err != nil {
		// Слой хранилища перепроверяет форму; любой его отказ здесь значит,
		// что httpapi и storage разошлись, — это ошибка программы, а не
		// пользователя.
		s.internalError(w, r, "create job", err)
		return
	}
	committed = true

	writeJSON(w, http.StatusAccepted, createdView{
		ID:        job.ID,
		State:     string(job.State),
		CreatedAt: job.CreatedAt,
		StatusURL: "/api/jobs/" + job.ID,
	})
}

// saveLimited потоково пишет одну часть на диск по сгенерированному
// целевому имени, прочитав не больше limit+1 байт: лишний байт отличает
// «ровно на пределе» от «за пределом» без буферизации бесконечных данных,
// а вызывающий превращает это в чистый 413. Если mem не nil, байты
// дублируются туда (проверка offsets JSON без повторного чтения).
func saveLimited(part io.Reader, target string, limit int64, mem *bytes.Buffer, total *int64) (int64, error) {
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	var dst io.Writer = file
	if mem != nil {
		dst = io.MultiWriter(file, mem)
	}

	n, copyErr := io.Copy(dst, io.LimitReader(part, limit+1))
	*total += n

	// Входы должны пережить падение процесса до того, как строка в БД их
	// захватит, поэтому файл синхронизируется, пока открыт; при любом сбое
	// недописанный файл удаляется, а вместе с запросом уходит весь каталог.
	syncErr := file.Sync()
	closeErr := file.Close()

	switch {
	case copyErr != nil:
		_ = os.Remove(target)
		return n, copyErr
	case syncErr != nil:
		_ = os.Remove(target)
		return n, syncErr
	case closeErr != nil:
		_ = os.Remove(target)
		return n, closeErr
	}
	return n, nil
}

// parseOffsets проверяет контракт смещений из курсовой: JSON-массив
// неотрицательных целых. Сверка количества с WAV-файлами делает
// вызывающий, где известны оба числа.
func parseOffsets(payload []byte) ([]int, error) {
	if len(bytes.TrimSpace(payload)) == 0 {
		return nil, errors.New("файл со смещениями пуст")
	}
	dec := json.NewDecoder(bytes.NewReader(payload))

	var offsets []int
	if err := dec.Decode(&offsets); err != nil {
		return nil, fmt.Errorf("файл со смещениями должен быть JSON-массивом целых чисел: %v", err)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != nil {
		if !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("файл со смещениями должен быть JSON-массивом целых чисел: %v", err)
		}
	} else {
		return nil, errors.New("данные после JSON-массива со смещениями")
	}

	for i, o := range offsets {
		switch {
		case o < 0:
			return nil, fmt.Errorf("смещение #%d равно %d: смещения должны быть неотрицательными целыми отсчётами", i, o)
		case o >= audio.MaxMixFrames:
			return nil, fmt.Errorf("смещение #%d (%d) превышает предел %d отсчётов", i, o, audio.MaxMixFrames)
		}
	}
	return offsets, nil
}

// bodyFailure честно разбирает сбой чтения тела запроса: отказ
// MaxBytesReader — это 413 про размер, а тело, оборвавшееся на середине
// (ушёл клиент, прокси срезал угол), — это испорченный запрос, а не
// большой.
func bodyFailure(w http.ResponseWriter, err error) bool {
	switch {
	case strings.Contains(err.Error(), "request body too large"):
		// Go 1.19 сообщает об отказе MaxBytesReader этой текстовой строкой
		// (позднее оборачивает типизированную ошибку с тем же текстом), а
		// multipart-читатели могут передать её обёрнутой, поэтому проверка
		// текста работает на любых инструментальных цепочках.
		writeError(w, http.StatusRequestEntityTooLarge,
			humanBytes(MaxRequestBodyBytes)+" — максимально допустимый размер тела запроса")
	case errors.Is(err, io.ErrUnexpectedEOF):
		writeError(w, http.StatusBadRequest, "соединение оборвалось посреди загрузки")
	default:
		return false
	}
	return true
}

// describeName делает пользовательское имя или поле безопасным и коротким
// для сообщения об ошибке: имена с обратными слешами ("C:\sounds\a.wav")
// иначе тащили бы шум пути, а мегабайтное имя утопило бы сообщение.
func describeName(name string) string {
	name = filepath.Base(filepath.ToSlash(name))
	if len(name) > 64 {
		name = name[:61] + "..."
	}
	if name == "" || name == "." || name == "/" {
		return "(без имени)"
	}
	return name
}

// humanBytes показывает лимит так, как его должен прочесть текст сообщения.
func humanBytes(n int64) string {
	const mib = int64(1) << 20
	if n%mib == 0 {
		return fmt.Sprintf("%d MiB", n/mib)
	}
	return fmt.Sprintf("%d bytes", n)
}
