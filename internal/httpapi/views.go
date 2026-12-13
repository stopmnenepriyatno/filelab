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

// jobView — формат одной задачи на проводе, общая схема методички:
// id, state, createdAt, startedAt, finishedAt, error (null или объект с
// code и message) и results (массив name/size/url, пустой до успеха).
// kind и inputs — дополнительные поля этого сервиса: их использует
// страница, и они не мешают общей схеме. Времена — строки storage UTC как
// есть, отсутствующее время отдаётся null'ом, чтобы у клиента не было
// особого случая для «поля нет».
type jobView struct {
	ID         string       `json:"id"`
	Kind       string       `json:"kind"`
	State      string       `json:"state"`
	CreatedAt  string       `json:"createdAt"`
	StartedAt  *string      `json:"startedAt"`
	FinishedAt *string      `json:"finishedAt"`
	Error      *failureView `json:"error"`
	Results    []resultView `json:"results"`
	Inputs     []inputView  `json:"inputs"`
}

// failureView — причина отказа задачи: код для машины и текст, который
// можно показать человеку.
type failureView struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// inputView называет вход по роли и сгенерированному имени; исходное
// имя из браузера не сохраняется, поэтому ничего пользовательского не
// возвращается как путь.
type inputView struct {
	Role string `json:"role"`
	Name string `json:"name"`
}

// resultView — один файл результата: имя, размер в байтах и относительный
// адрес скачивания.
type resultView struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	URL  string `json:"url"`
}

// newJobView превращает сохранённую задачу; withDetails добавляет входы
// (ссылки результатов строятся всегда — они лежат в самой строке задачи).
func (s *Server) newJobView(job *storage.Job, withDetails bool) *jobView {
	view := &jobView{
		ID:         job.ID,
		Kind:       job.Kind,
		State:      string(job.State),
		CreatedAt:  job.CreatedAt,
		StartedAt:  optString(job.StartedAt),
		FinishedAt: optString(job.FinishedAt),
		Results:    s.resultsFor(job),
		Inputs:     []inputView{},
	}
	if job.ErrorCode != "" || job.ErrorMessage != "" {
		view.Error = &failureView{Code: job.ErrorCode, Message: job.ErrorMessage}
	}
	if withDetails {
		for _, in := range job.Inputs {
			view.Inputs = append(view.Inputs, inputView{
				Role: in.Role,
				Name: path.Base(filepath.ToSlash(in.Path)),
			})
		}
	}
	return view
}

// resultsFor перечисляет файлы успешной задачи; до успеха массив пуст —
// «результатов ещё нет» не должен превращаться в null или в ссылки на
// несуществующие файлы.
func (s *Server) resultsFor(job *storage.Job) []resultView {
	if job.State != storage.StateSucceeded || job.Result == nil {
		return []resultView{}
	}
	return []resultView{
		{
			Name: jobs.ResultWAVName,
			Size: fileSize(job.Result.WAVPath, job.Result.SizeBytes),
			URL:  resultURL(job.ID, jobs.ResultWAVName),
		},
		{
			Name: jobs.ResultReportName,
			Size: fileSize(job.Result.ReportPath, 0),
			URL:  resultURL(job.ID, jobs.ResultReportName),
		},
	}
}

// fileSize берёт фактический размер файла, чтобы поле size совпадало с
// Content-Length будущей загрузки; если файла уже нет (администратор
// почистил каталог), возвращает то, что обещает база данных.
func fileSize(filePath string, fallback int64) int64 {
	if info, err := os.Stat(filePath); err == nil && !info.IsDir() {
		return info.Size()
	}
	return fallback
}

// optString превращает пустое время storage в null.
func optString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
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
