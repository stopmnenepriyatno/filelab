package httpapi

import (
	"errors"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"

	"filelab/internal/jobs"
	"filelab/internal/storage"
)

// jobView — формат одной задачи на проводе. Входы и ссылки результатов
// добавляет только подробный вид (с links строит здесь, браузер пути
// не угадывает). Времена — строки storage UTC как есть.
type jobView struct {
	ID           string      `json:"id"`
	Kind         string      `json:"kind"`
	State        string      `json:"state"`
	CreatedAt    string      `json:"createdAt"`
	StartedAt    string      `json:"startedAt,omitempty"`
	FinishedAt   string      `json:"finishedAt,omitempty"`
	ErrorCode    string      `json:"errorCode,omitempty"`
	ErrorMessage string      `json:"errorMessage,omitempty"`
	Inputs       []inputView `json:"inputs,omitempty"`
	Result       *resultView `json:"result,omitempty"`
}

// inputView называет вход по роли и сгенерированному имени; исходное
// имя из браузера не сохраняется, поэтому ничего пользовательского не
// возвращается как путь.
type inputView struct {
	Role string `json:"role"`
	Name string `json:"name"`
}

type resultView struct {
	MixURL    string `json:"mixUrl"`
	ReportURL string `json:"reportUrl"`
	SizeBytes int64  `json:"sizeBytes"`
}

// createdView — ответ 202 на POST /api/jobs.
type createdView struct {
	ID        string `json:"id"`
	State     string `json:"state"`
	CreatedAt string `json:"createdAt"`
	StatusURL string `json:"statusUrl"`
}

// newJobView превращает сохранённую задачу; withDetails добавляет входы и
// ссылки результатов успешной задачи.
func (s *Server) newJobView(job *storage.Job, withDetails bool) *jobView {
	view := &jobView{
		ID:           job.ID,
		Kind:         job.Kind,
		State:        string(job.State),
		CreatedAt:    job.CreatedAt,
		StartedAt:    job.StartedAt,
		FinishedAt:   job.FinishedAt,
		ErrorCode:    job.ErrorCode,
		ErrorMessage: job.ErrorMessage,
	}
	if withDetails {
		for _, in := range job.Inputs {
			view.Inputs = append(view.Inputs, inputView{
				Role: in.Role,
				Name: path.Base(filepath.ToSlash(in.Path)),
			})
		}
	}
	if job.State == storage.StateSucceeded && job.Result != nil {
		view.Result = &resultView{
			MixURL:    resultURL(job.ID, jobs.ResultWAVName),
			ReportURL: resultURL(job.ID, jobs.ResultReportName),
			SizeBytes: job.Result.SizeBytes,
		}
	}
	return view
}

func resultURL(id, name string) string {
	return "/api/jobs/" + id + "/results/" + name
}

func isNotFound(err error) bool {
	return errors.Is(err, storage.ErrNotFound)
}

// serveStoredFile пишет файл из базы данных с явным content type (типы по
// расширению меняются от ОС к ОС) и предоставляет Range самому
// ServeContent, чтобы аудиоплеер браузера мог перемотывать mix.wav.
func (s *Server) serveStoredFile(w http.ResponseWriter, r *http.Request,
	filePath, downloadName, contentType string) {
	file, err := os.Open(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			// База обещала файл, которого на файловой системе больше нет
			// (администратор почистил data/): сообщить, а не паниковать.
			writeError(w, http.StatusNotFound, "файл результата исчез на сервере")
			return
		}
		s.internalError(w, r, "open result file", err)
		return
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		s.internalError(w, r, "stat result file", err)
		return
	}

	if info.IsDir() {
		// Каталог вместо результата — это повреждение данными
		// администратором, а не файл, который браузер мог бы скачать;
		// ServeContent превратил бы его в листинг, который мы не хотим
		// показывать.
		writeError(w, http.StatusNotFound, "файл результата исчез на сервере")
		return
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", contentDisposition(downloadName))
	// Пустое имя не даёт ServeContent переопределить наш тип.
	http.ServeContent(w, r, "", info.ModTime(), file)
}

// contentDisposition экранирует и чистит имя скачивания: имя — наше,
// но синтаксис заголовка всё равно не должен ломаться ни на одном
// символе.
func contentDisposition(name string) string {
	safe := make([]rune, 0, len(name))
	for _, rn := range name {
		if rn == '"' || rn == '\\' || rn < 0x20 || rn == 0x7f {
			continue
		}
		safe = append(safe, rn)
	}
	return `attachment; filename=` + strconv.Quote(string(safe))
}
