package httpapi

import (
	"net/http"
	"strings"

	"filelab/internal/jobs"
	"filelab/internal/storage"
)

// healthView отвечает на GET /api/health.
type healthView struct {
	Status  string `json:"status"`
	Version string `json:"version"`
	Topic   int    `json:"topic"`
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if !methodAllowed(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, healthView{
		Status:  "ok",
		Version: s.version,
		Topic:   s.topic,
	})
}

// handleJobsCollection обслуживает точный путь /api/jobs:
// GET перечисляет свежие задачи, POST принимает загрузку и ставит задачу.
func (s *Server) handleJobsCollection(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		s.handleCreateJob(w, r)
	case http.MethodGet, http.MethodHead:
		s.handleListJobs(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, "метод не разрешён")
	}
}

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListJobs(r.Context(), defaultListLimit)
	if err != nil {
		s.internalError(w, r, "list jobs", err)
		return
	}
	// Всегда JSON-массив, никогда не null, чтобы браузерному циклу не
	// нужен был особый случай для пустого сервиса.
	views := make([]*jobView, 0, len(list))
	for _, job := range list {
		views = append(views, s.newJobView(job, false))
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": views})
}

// handleJobSubtree распределяет /api/jobs/{id} и /api/jobs/{id}/results/{name}.
// В ServeMux Go 1.19 нет path-параметров, поэтому id вырезается здесь и
// проверяется, прежде чем дотянуть до базы данных.
func (s *Server) handleJobSubtree(w http.ResponseWriter, r *http.Request) {
	if !methodAllowed(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/jobs/")
	if rest == "" {
		writeError(w, http.StatusNotFound, "нет такого адреса")
		return
	}
	id, remainder, _ := strings.Cut(rest, "/")
	if !jobIDPattern.MatchString(id) {
		// Одинаковый "not found": неизвестный id и кривой id для
		// пользователя неразличимы, и тот и другой не стоят подсказки.
		writeError(w, http.StatusNotFound, "задача не найдена")
		return
	}

	switch {
	case remainder == "":
		s.handleJobDetail(w, r, id)
	case remainder == "results":
		// "/results" без косой черты не называет файла.
		writeError(w, http.StatusNotFound, "нет такого адреса")
	case strings.HasPrefix(remainder, "results/"):
		name := remainder[len("results/"):]
		if name == "" || strings.Contains(name, "/") {
			writeError(w, http.StatusNotFound, "нет такого адреса")
			return
		}
		s.handleResultDownload(w, r, id, name)
	default:
		writeError(w, http.StatusNotFound, "нет такого адреса")
	}
}

func (s *Server) handleJobDetail(w http.ResponseWriter, r *http.Request, id string) {
	job, err := s.store.GetJob(r.Context(), id)
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, "задача не найдена")
			return
		}
		s.internalError(w, r, "get job "+id, err)
		return
	}
	writeJSON(w, http.StatusOK, s.newJobView(job, true))
}

// handleResultDownload отдаёт mix.wav или report.json успешной задачи.
// Путь к файлу всегда из базы данных (его записал worker); пользователь
// задаёт только имя, и проходят только два известных имени.
func (s *Server) handleResultDownload(w http.ResponseWriter, r *http.Request, id, name string) {
	if !jobs.IsResultName(name) {
		writeError(w, http.StatusNotFound, "неизвестный файл результата")
		return
	}
	job, err := s.store.GetJob(r.Context(), id)
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, "задача не найдена")
			return
		}
		s.internalError(w, r, "get job "+id, err)
		return
	}
	if job.State != storage.StateSucceeded || job.Result == nil {
		writeError(w, http.StatusConflict,
			"результаты доступны только после успешного выполнения; текущее состояние задачи — "+string(job.State))
		return
	}

	path := job.Result.ReportPath
	contentType := "application/json"
	if name == jobs.ResultWAVName {
		path = job.Result.WAVPath
		contentType = "audio/wav"
	}
	s.serveStoredFile(w, r, path, name, contentType)
}
