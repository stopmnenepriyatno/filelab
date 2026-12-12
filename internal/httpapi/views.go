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

// jobView is the wire shape of one job. Inputs and result links are added
// by the detail view only (links are built here, the browser never guesses
// paths). Timestamps are the storage UTC strings verbatim.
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

// inputView names an input by its role and generated file name; the
// original browser-side name is not stored, so nothing user-typed is ever
// echoed back as a path.
type inputView struct {
	Role string `json:"role"`
	Name string `json:"name"`
}

type resultView struct {
	MixURL    string `json:"mixUrl"`
	ReportURL string `json:"reportUrl"`
	SizeBytes int64  `json:"sizeBytes"`
}

// createdView is the 202 answer of POST /api/jobs.
type createdView struct {
	ID        string `json:"id"`
	State     string `json:"state"`
	CreatedAt string `json:"createdAt"`
	StatusURL string `json:"statusUrl"`
}

// newJobView converts a stored job; withDetails attaches inputs and the
// result links of a succeeded job.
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

// serveStoredFile writes a database-referenced file with an explicit
// content type (extension-derived types vary per OS) and lets
// ServeContent handle Range requests, so the browser audio player can
// seek inside mix.wav.
func (s *Server) serveStoredFile(w http.ResponseWriter, r *http.Request,
	filePath, downloadName, contentType string) {
	file, err := os.Open(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			// The database promised a file the filesystem no longer has
			// (an operator cleaned data/): report, never panic.
			writeError(w, http.StatusNotFound, "result file is missing from the server")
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
		// A directory under a result path is operator damage, not a file
		// the browser could download; ServeContent would turn it into a
		// listing we never want to show.
		writeError(w, http.StatusNotFound, "result file is missing from the server")
		return
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", contentDisposition(downloadName))
	// Passing an empty name stops ServeContent from overriding our type.
	http.ServeContent(w, r, "", info.ModTime(), file)
}

// contentDisposition quotes and sanitises the download name: the name is
// one of ours, but the header syntax still must not break on any character.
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
