package httpapi

import (
	"net/http"
	"strings"

	"filelab/internal/jobs"
	"filelab/internal/storage"
)

// healthView answers GET /api/health.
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

// handleJobsCollection serves the exact path /api/jobs:
// GET lists the newest jobs, POST accepts an upload and queues one.
func (s *Server) handleJobsCollection(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		s.handleCreateJob(w, r)
	case http.MethodGet, http.MethodHead:
		s.handleListJobs(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListJobs(r.Context(), defaultListLimit)
	if err != nil {
		s.internalError(w, r, "list jobs", err)
		return
	}
	// Always a JSON array, never null, so the browser loop needs no
	// special case for an empty service.
	views := make([]*jobView, 0, len(list))
	for _, job := range list {
		views = append(views, s.newJobView(job, false))
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": views})
}

// handleJobSubtree routes /api/jobs/{id} and /api/jobs/{id}/results/{name}.
// Go 1.19 ServeMux has no path parameters, so the id is cut out here and
// validated before it may touch the database.
func (s *Server) handleJobSubtree(w http.ResponseWriter, r *http.Request) {
	if !methodAllowed(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/jobs/")
	if rest == "" {
		writeError(w, http.StatusNotFound, "no such endpoint")
		return
	}
	id, remainder, _ := strings.Cut(rest, "/")
	if !jobIDPattern.MatchString(id) {
		// Uniform "not found": an unknown id and a malformed one are
		// indistinguishable to a user, and neither is worth a hint.
		writeError(w, http.StatusNotFound, "job not found")
		return
	}

	switch {
	case remainder == "":
		s.handleJobDetail(w, r, id)
	case remainder == "results":
		// "/results" without a trailing "/" names no file.
		writeError(w, http.StatusNotFound, "no such endpoint")
	case strings.HasPrefix(remainder, "results/"):
		name := remainder[len("results/"):]
		if name == "" || strings.Contains(name, "/") {
			writeError(w, http.StatusNotFound, "no such endpoint")
			return
		}
		s.handleResultDownload(w, r, id, name)
	default:
		writeError(w, http.StatusNotFound, "no such endpoint")
	}
}

func (s *Server) handleJobDetail(w http.ResponseWriter, r *http.Request, id string) {
	job, err := s.store.GetJob(r.Context(), id)
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, "job not found")
			return
		}
		s.internalError(w, r, "get job "+id, err)
		return
	}
	writeJSON(w, http.StatusOK, s.newJobView(job, true))
}

// handleResultDownload serves mix.wav or report.json of a succeeded job.
// The file path always comes from the database (the worker wrote it); the
// user supplies only the name, and only the two known names pass.
func (s *Server) handleResultDownload(w http.ResponseWriter, r *http.Request, id, name string) {
	if !jobs.IsResultName(name) {
		writeError(w, http.StatusNotFound, "unknown result file")
		return
	}
	job, err := s.store.GetJob(r.Context(), id)
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, "job not found")
			return
		}
		s.internalError(w, r, "get job "+id, err)
		return
	}
	if job.State != storage.StateSucceeded || job.Result == nil {
		writeError(w, http.StatusConflict,
			"results are available only after a job succeeds; this job is "+string(job.State))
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
