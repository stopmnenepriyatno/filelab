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

// Имена полей формы, которые требует методичка.
const (
	FormFieldFiles  = "files"  // повторяющееся поле входных файлов
	FormFieldParams = "params" // строка JSON с параметрами темы
)

// Роль загруженного файла внутри темы 11. Файл не «называется» полем
// (методичка даёт одно поле files для всех входов), поэтому роль
// определяется по содержимому: RIFF/WAVE — дорожка, JSON-массив —
// смещения.
const (
	fileKindWAV     = "wav"
	fileKindOffsets = "offsets"
)

// handleCreateJob — это POST /api/jobs: принимает multipart-загрузку в
// формате методички (повторяющееся поле "files": WAV-дорожки, затем
// offsets.json, и строковое поле "params" с JSON-объектом параметров, для
// стандартной фикстуры — "{}"; отсутствующее поле означает «без
// параметров»), складывает её в сгенерированный каталог
// задачи и создаёт строку queued. Роль каждого файла определяется по
// его содержимому, а внутри каталога задачи файлы получают привычные
// worker'у имена track-N.wav и offsets.json — внутренняя схема передачи
// данных не меняется. Здесь ничего не обрабатывается, кроме дешёвой
// проверки заголовка; ответ 202 отдаёт клиенту описание задачи, а
// остальное делает worker.
//
// Любой отказ удаляет частично записанный каталог загрузки; видимое
// обещание: «либо задача в очереди, либо ничего».
func (s *Server) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, MaxRequestBodyBytes)

	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" {
		writeError(w, http.StatusBadRequest,
			"ожидалась multipart/form-data-загрузка с полями 'files' и 'params'")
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
		fileCount  int
		wavPaths   []string
		offsets    []int
		offsetsAt  string
		rate       uint32 // частота дискретизации первого WAV; у всех она одинакова
		paramsJSON = "{}" // методичка допускает отсутствующий params — это «без параметров»
		paramsSet  bool
		total      int64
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
		case FormFieldFiles:
			if part.FileName() == "" {
				part.Close()
				writeError(w, http.StatusBadRequest, "поле 'files' должно содержать файлы")
				return
			}
			if fileCount >= MaxFormFiles {
				part.Close()
				writeError(w, http.StatusBadRequest,
					fmt.Sprintf("загрузка не может содержать больше %d файлов", MaxFormFiles))
				return
			}
			// Сгенерированные имена: имя пользовательского файла здесь — не путь.
			// Промежуточное имя даёт прочитать первые байты и решить, дорожка
			// это или JSON, а потом переименовать файл по его роли.
			target := filepath.Join(dir, fmt.Sprintf("incoming-%d", fileCount))
			n, err := saveLimited(part, target, MaxFileBytes, &total)
			part.Close()
			if err != nil {
				if !bodyFailure(w, err) {
					s.internalError(w, r, "store uploaded file", err)
				}
				return
			}
			if n > MaxFileBytes {
				writeError(w, http.StatusRequestEntityTooLarge,
					fmt.Sprintf("файл %s больше %s",
						describeName(part.FileName()), humanBytes(MaxFileBytes)))
				return
			}
			if total > MaxTotalUploadBytes {
				writeError(w, http.StatusRequestEntityTooLarge,
					fmt.Sprintf("суммарный размер загрузки больше %s", humanBytes(MaxTotalUploadBytes)))
				return
			}
			fileCount++

			kind, fileRate, err := classifyUploadedFile(target)
			if err != nil {
				writeError(w, http.StatusBadRequest,
					fmt.Sprintf("%s — %v", describeName(part.FileName()), err))
				return
			}

			switch kind {
			case fileKindWAV:
				// Методичка ставит offsets.json последним; дорожка после него
				// означает перепутанный порядок файлов, а не новый вход.
				if offsetsAt != "" {
					writeError(w, http.StatusBadRequest,
						fmt.Sprintf("файл %s идёт после offsets.json; порядок по методичке: WAV-дорожки, затем offsets.json",
							describeName(part.FileName())))
					return
				}
				if len(wavPaths) >= MaxWAVFiles {
					writeError(w, http.StatusBadRequest,
						fmt.Sprintf("поддерживается не более %d WAV-файлов", MaxWAVFiles))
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
				final := filepath.Join(dir, fmt.Sprintf("track-%d.wav", len(wavPaths)))
				if err := os.Rename(target, final); err != nil {
					s.internalError(w, r, "rename uploaded WAV", err)
					return
				}
				wavPaths = append(wavPaths, final)

			case fileKindOffsets:
				if offsetsAt != "" {
					writeError(w, http.StatusBadRequest, "ожидается ровно один JSON-файл со смещениями")
					return
				}
				final := filepath.Join(dir, "offsets.json")
				if err := os.Rename(target, final); err != nil {
					s.internalError(w, r, "rename uploaded offsets", err)
					return
				}
				// Файл уже на диске и под общим лимитом 10 МиБ; тема 11 даёт
				// смещениям свой, более тесный лимит, поэтому размер
				// перепроверяется здесь и даёт честный 413.
				payload, oversized, err := readCappedFile(final, MaxOffsetsBytes)
				if err != nil {
					s.internalError(w, r, "read offsets file", err)
					return
				}
				if oversized {
					writeError(w, http.StatusRequestEntityTooLarge,
						fmt.Sprintf("JSON-файл со смещениями больше %s", humanBytes(MaxOffsetsBytes)))
					return
				}
				offsets, err = parseOffsets(payload)
				if err != nil {
					writeError(w, http.StatusBadRequest, err.Error())
					return
				}
				offsetsAt = final
			}

		case FormFieldParams:
			if paramsSet {
				part.Close()
				writeError(w, http.StatusBadRequest, "ожидается ровно одно поле 'params'")
				return
			}
			var payload bytes.Buffer
			n, err := io.Copy(&payload, io.LimitReader(part, MaxParamsBytes+1))
			part.Close()
			if err != nil && !bodyFailure(w, err) {
				s.internalError(w, r, "read params field", err)
				return
			}
			if n > MaxParamsBytes {
				writeError(w, http.StatusRequestEntityTooLarge,
					fmt.Sprintf("поле 'params' больше %s", humanBytes(MaxParamsBytes)))
				return
			}
			value := string(bytes.TrimSpace(payload.Bytes()))
			if value != "" {
				// Параметры темы — JSON-объект (стандартная фикстура темы 11
				// приходит как «{}»): массив или строка значимых параметров
				// не несут, поэтому отказ здесь честнее, чем молчаливый
				// их выбор.
				var paramsObject map[string]any
				if err := json.Unmarshal([]byte(value), &paramsObject); err != nil {
					writeError(w, http.StatusBadRequest,
						"поле 'params' должно содержать JSON-объект с параметрами темы")
					return
				}
				paramsJSON = value
			}
			paramsSet = true

		default:
			part.Close()
			writeError(w, http.StatusBadRequest,
				`неожиданное поле формы `+describeName(field)+
					`; нужны поля 'files' (файлы по порядку темы 11: 2..5 WAV-дорожек, затем offsets.json) и 'params' (JSON-параметры)`)
			return
		}
	}

	if offsetsAt == "" {
		writeError(w, http.StatusBadRequest,
			"в загрузке нет JSON-файла со смещениями (offsets.json среди поля 'files')")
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

	// Ответ 202 — то же описание задачи, что и GET /api/jobs/{id}: клиент
	// не разбирает двух форм одного объекта.
	writeJSON(w, http.StatusAccepted, s.newJobView(job, true))
}

// classifyUploadedFile решает, чем является сохранённый файл — дорожкой
// WAV или JSON смещений, — по его началу, и для WAV возвращает частоту
// дискретизации. Поле формы здесь одно на все входы, поэтому роль
// берётся из содержимого, а не из имени поля.
func classifyUploadedFile(path string) (kind string, sampleRate uint32, err error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, fmt.Errorf("не удалось открыть загруженный файл: %w", err)
	}
	defer file.Close()

	head := make([]byte, 512)
	n, readErr := io.ReadFull(file, head)
	if readErr != nil &&
		!errors.Is(readErr, io.ErrUnexpectedEOF) && !errors.Is(readErr, io.EOF) {
		return "", 0, fmt.Errorf("не удалось прочитать начало файла: %w", readErr)
	}
	head = head[:n]

	if len(head) >= 12 && string(head[0:4]) == "RIFF" && string(head[8:12]) == "WAVE" {
		rate, err := sniffWAVHeader(path)
		if err != nil {
			return "", 0, err
		}
		return fileKindWAV, rate, nil
	}

	trimmed := bytes.TrimLeft(head, " \t\r\n")
	if len(trimmed) > 0 && (trimmed[0] == '[' || trimmed[0] == '{') {
		// JSON-файл: массив смещений разберёт parseOffsets, здесь только
		// решение «это не WAV».
		return fileKindOffsets, 0, nil
	}
	return "", 0, errors.New("файл не похож ни на WAV (RIFF/WAVE), ни на JSON-файл смещений")
}

// readCappedFile читает весь файл, но не больше limit+1 байт; второй
// результат сообщает, что файл оказался за пределом, — вызывающий
// превращает это в 413.
func readCappedFile(path string, limit int64) ([]byte, bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer file.Close()

	payload, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(payload)) > limit {
		return nil, true, nil
	}
	return payload, false, nil
}

// saveLimited потоково пишет одну часть на диск по сгенерированному
// целевому имени, прочитав не больше limit+1 байт: лишний байт отличает
// «ровно на пределе» от «за пределом» без буферизации бесконечных данных,
// а вызывающий превращает это в чистый 413.
func saveLimited(part io.Reader, target string, limit int64, total *int64) (int64, error) {
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	var dst io.Writer = file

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
