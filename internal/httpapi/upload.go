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

// handleCreateJob is POST /api/jobs: it accepts one multipart upload
// (fields "wavs" with 2..5 WAV parts in order, field "offsets" with one
// JSON), files it under a generated per-job directory and creates the
// queued row. Nothing is processed here beyond a cheap header sniff; the
// 202 response hands the client a status URL and the worker does the rest.
//
// Any rejection deletes the partially written upload directory; the
// caller-visible promise is "either a queued job or nothing at all".
func (s *Server) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, MaxRequestBodyBytes)

	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" {
		writeError(w, http.StatusBadRequest,
			"expected a multipart/form-data upload with fields 'wavs' and 'offsets'")
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "malformed multipart upload")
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
			_ = os.RemoveAll(dir) // rollback: no half-created inputs
		}
	}()

	var (
		wavPaths  []string
		offsets   []int
		offsetsAt string
		rate      uint32 // sample rate of the first WAV; all must match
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
				writeError(w, http.StatusBadRequest, "field 'wavs' must carry files")
				return
			}
			if len(wavPaths) >= MaxWAVFiles {
				part.Close()
				writeError(w, http.StatusBadRequest,
					fmt.Sprintf("at most %d WAV files are supported", MaxWAVFiles))
				return
			}
			// Generated names: the user file name is never a path here.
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
					fmt.Sprintf("file %s is larger than %s",
						describeName(part.FileName()), humanBytes(MaxWAVFileBytes)))
				return
			}
			if total > MaxTotalUploadBytes {
				writeError(w, http.StatusRequestEntityTooLarge,
					fmt.Sprintf("the upload is larger than %s in total", humanBytes(MaxTotalUploadBytes)))
				return
			}
			fileRate, err := sniffWAVHeader(target)
			if err != nil {
				writeError(w, http.StatusBadRequest,
					fmt.Sprintf("%s is not an accepted WAV: %v", describeName(part.FileName()), err))
				return
			}
			if rate == 0 {
				rate = fileRate
			} else if fileRate != rate {
				writeError(w, http.StatusBadRequest,
					fmt.Sprintf("%s has sample rate %d Hz but the earlier file has %d Hz; all files must share one sample rate",
						describeName(part.FileName()), fileRate, rate))
				return
			}
			wavPaths = append(wavPaths, target)

		case "offsets":
			if part.FileName() == "" {
				part.Close()
				writeError(w, http.StatusBadRequest, "field 'offsets' must carry the offsets JSON file")
				return
			}
			if offsetsAt != "" {
				part.Close()
				writeError(w, http.StatusBadRequest, "exactly one offsets JSON file is expected")
				return
			}
			// The JSON is small, so a memory copy serves validation
			// without re-reading the file.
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
					fmt.Sprintf("the offsets JSON is larger than %s", humanBytes(MaxOffsetsBytes)))
				return
			}
			if total > MaxTotalUploadBytes {
				writeError(w, http.StatusRequestEntityTooLarge,
					fmt.Sprintf("the upload is larger than %s in total", humanBytes(MaxTotalUploadBytes)))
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
				`unexpected form field `+describeName(field)+
					`; expected 'wavs' (2..5 WAV files) and 'offsets' (one JSON file)`)
			return
		}
	}

	if offsetsAt == "" {
		writeError(w, http.StatusBadRequest, "missing the offsets JSON file (field 'offsets')")
		return
	}
	if len(wavPaths) < MinWAVFiles {
		writeError(w, http.StatusBadRequest,
			fmt.Sprintf("expected %d..%d WAV files, got %d", MinWAVFiles, MaxWAVFiles, len(wavPaths)))
		return
	}
	if len(offsets) != len(wavPaths) {
		writeError(w, http.StatusBadRequest,
			fmt.Sprintf("the offsets JSON holds %d values but %d WAV files were uploaded",
				len(offsets), len(wavPaths)))
		return
	}

	// paramsJSON records what the sniff already pinned down: the mix's
	// sample rate. Cheap extra context for the job list, no authority.
	paramsJSON, err := json.Marshal(map[string]any{"sampleRate": rate})
	if err != nil { // cannot happen for one uint32 field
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
		// The storage layer re-validates the shape; whatever it rejects
		// here means httpapi and storage disagree, which is a bug, not a
		// user error.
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

// saveLimited streams one part to disk under the generated target name,
// reading at most limit+1 bytes: the extra byte distinguishes "exactly at
// the limit" from "over it" without buffering endless data, and the
// caller turns it into a clean 413. When mem is non-nil the bytes are
// mirrored there (offsets JSON validation without a re-read).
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

	// Inputs must survive a crash before the database row claims them, so
	// the file is synced while still open; on any failure the half-written
	// file is removed and the whole directory goes with the request.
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

// parseOffsets validates the offsets contract the coursework defines:
// a JSON array of non-negative integers. Count matching against the WAV
// files happens at the caller, where both counts are known.
func parseOffsets(payload []byte) ([]int, error) {
	if len(bytes.TrimSpace(payload)) == 0 {
		return nil, errors.New("the offsets file is empty")
	}
	dec := json.NewDecoder(bytes.NewReader(payload))

	var offsets []int
	if err := dec.Decode(&offsets); err != nil {
		return nil, fmt.Errorf("the offsets file must be a JSON array of integers: %v", err)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != nil {
		if !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("the offsets file must be a JSON array of integers: %v", err)
		}
	} else {
		return nil, errors.New("unexpected data after the offsets JSON array")
	}

	for i, o := range offsets {
		switch {
		case o < 0:
			return nil, fmt.Errorf("offset #%d is %d: offsets must be non-negative whole sample counts", i, o)
		case o >= audio.MaxMixFrames:
			return nil, fmt.Errorf("offset #%d (%d) is above the %d sample limit", i, o, audio.MaxMixFrames)
		}
	}
	return offsets, nil
}

// bodyFailure maps a read failure from the request body stream onto the
// honest status: the MaxBytesReader refusal is a 413 about size, while a
// body that simply ended mid-stream (client disconnect, proxy cutting a
// corner) is a malformed request, not a large one.
func bodyFailure(w http.ResponseWriter, err error) bool {
	switch {
	case strings.Contains(err.Error(), "request body too large"):
		// Go 1.19 reports the MaxBytesReader refusal as this plain text
		// (later releases wrap a typed error carrying the same message),
		// and multipart readers may hand it up wrapped, so a message
		// check keeps working across toolchains.
		writeError(w, http.StatusRequestEntityTooLarge,
			humanBytes(MaxRequestBodyBytes)+" is the largest request body accepted")
	case errors.Is(err, io.ErrUnexpectedEOF):
		writeError(w, http.StatusBadRequest, "the connection ended in the middle of the upload")
	default:
		return false
	}
	return true
}

// describeName makes a user-supplied name or field safe and short for an
// error message: backslash-separated names ("C:\sounds\a.wav") would
// otherwise carry path noise, and a megabyte-long filename would drown
// the message.
func describeName(name string) string {
	name = filepath.Base(filepath.ToSlash(name))
	if len(name) > 64 {
		name = name[:61] + "..."
	}
	if name == "" || name == "." || name == "/" {
		return "(unnamed)"
	}
	return name
}

// humanBytes renders a limit the way the message should read it.
func humanBytes(n int64) string {
	const mib = int64(1) << 20
	if n%mib == 0 {
		return fmt.Sprintf("%d MiB", n/mib)
	}
	return fmt.Sprintf("%d bytes", n)
}
