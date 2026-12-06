package daemon

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/x-maues/dupevm/agent"
	"github.com/x-maues/dupevm/api"
)

// Handler returns the daemon's HTTP API.
func Handler(m *Manager, log *slog.Logger, version string) http.Handler {
	s := &server{m: m, log: log, version: version}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/info", s.info)

	mux.HandleFunc("POST /v1/vms", s.createVM)
	mux.HandleFunc("GET /v1/vms", s.listVMs)
	mux.HandleFunc("GET /v1/vms/{id}", s.getVM)
	mux.HandleFunc("DELETE /v1/vms/{id}", s.destroyVM)
	mux.HandleFunc("POST /v1/vms/{id}/exec", s.exec)
	mux.HandleFunc("POST /v1/vms/{id}/jobs", s.startJob)
	mux.HandleFunc("GET /v1/vms/{id}/jobs/{job}", s.job)
	mux.HandleFunc("DELETE /v1/vms/{id}/jobs/{job}", s.killJob)
	mux.HandleFunc("GET /v1/vms/{id}/files", s.readFile)
	mux.HandleFunc("PUT /v1/vms/{id}/files", s.writeFile)
	mux.HandleFunc("POST /v1/vms/{id}/pause", s.pause)
	mux.HandleFunc("POST /v1/vms/{id}/resume", s.resume)
	mux.HandleFunc("POST /v1/vms/{id}/snapshot", s.snapshot)
	mux.HandleFunc("POST /v1/vms/{id}/fork", s.fork)

	mux.HandleFunc("GET /v1/snapshots", s.listSnapshots)
	mux.HandleFunc("GET /v1/snapshots/{id}", s.getSnapshot)
	mux.HandleFunc("DELETE /v1/snapshots/{id}", s.deleteSnapshot)
	mux.HandleFunc("POST /v1/snapshots/{id}/restore", s.restore)
	return s.logged(noBrowsers(mux))
}

// noBrowsers keeps web pages from driving the API. The daemon has no auth, so
// without this any site open in a browser could POST to 127.0.0.1:7070.
//   - Browsers send Origin on cross-site and on non-GET requests; our clients
//     never do.
//   - A plain HTML form can POST, but not as application/json. Requiring it
//     makes the browser ask first (CORS preflight), and we never say yes.
//   - DNS rebinding makes an attacker's domain point at 127.0.0.1, so the
//     browser thinks it's same-site. Only accept localhost or a bare IP as Host.
func noBrowsers(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" {
			writeError(w, http.StatusForbidden, "requests from browsers are not allowed")
			return
		}
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if host != "localhost" && net.ParseIP(strings.Trim(host, "[]")) == nil {
			writeError(w, http.StatusForbidden, "host must be localhost or an IP address")
			return
		}
		if r.Method == http.MethodPost {
			mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if mt != "application/json" {
				writeError(w, http.StatusUnsupportedMediaType, "POST needs Content-Type: application/json")
				return
			}
		}
		h.ServeHTTP(w, r)
	})
}

type server struct {
	m       *Manager
	log     *slog.Logger
	version string
}

func (s *server) info(w http.ResponseWriter, r *http.Request) {
	info := s.m.Info()
	info.Version = s.version
	writeJSON(w, http.StatusOK, info)
}

func (s *server) createVM(w http.ResponseWriter, r *http.Request) {
	var req api.CreateVMRequest
	if !readJSON(w, r, &req) {
		return
	}
	vm, err := s.m.Create(r.Context(), req)
	s.respond(w, http.StatusCreated, vm, err)
}

func (s *server) listVMs(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.m.List())
}

func (s *server) getVM(w http.ResponseWriter, r *http.Request) {
	vm, err := s.m.Get(r.PathValue("id"))
	s.respond(w, http.StatusOK, vm, err)
}

func (s *server) destroyVM(w http.ResponseWriter, r *http.Request) {
	err := s.m.Destroy(r.Context(), r.PathValue("id"))
	if err != nil {
		s.respond(w, 0, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) exec(w http.ResponseWriter, r *http.Request) {
	var req agent.ExecRequest
	if !readJSON(w, r, &req) {
		return
	}
	res, err := s.m.Exec(r.Context(), r.PathValue("id"), req)
	s.respond(w, http.StatusOK, res, err)
}

func (s *server) startJob(w http.ResponseWriter, r *http.Request) {
	var req agent.ExecRequest
	if !readJSON(w, r, &req) {
		return
	}
	st, err := s.m.StartJob(r.Context(), r.PathValue("id"), req)
	s.respond(w, http.StatusCreated, st, err)
}

// job reports a job. ?wait=30s waits up to that long for it to finish.
func (s *server) job(w http.ResponseWriter, r *http.Request) {
	var wait time.Duration
	if v := r.URL.Query().Get("wait"); v != "" {
		var err error
		if wait, err = time.ParseDuration(v); err != nil || wait < 0 {
			writeError(w, http.StatusBadRequest, "wait must be a duration like 30s")
			return
		}
	}
	st, err := s.m.Job(r.Context(), r.PathValue("id"), r.PathValue("job"), min(wait, 5*time.Minute))
	s.respond(w, http.StatusOK, st, err)
}

func (s *server) killJob(w http.ResponseWriter, r *http.Request) {
	if err := s.m.KillJob(r.Context(), r.PathValue("id"), r.PathValue("job")); err != nil {
		s.respond(w, 0, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) readFile(w http.ResponseWriter, r *http.Request) {
	rc, err := s.m.ReadFile(r.Context(), r.PathValue("id"), r.URL.Query().Get("path"))
	if err != nil {
		s.respond(w, 0, nil, err)
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	io.Copy(w, rc)
}

func (s *server) writeFile(w http.ResponseWriter, r *http.Request) {
	mode := uint64(0o644)
	if m := r.URL.Query().Get("mode"); m != "" {
		var err error
		if mode, err = strconv.ParseUint(m, 8, 32); err != nil {
			writeError(w, http.StatusBadRequest, "mode must be octal, like 755")
			return
		}
	}
	err := s.m.WriteFile(r.Context(), r.PathValue("id"), r.URL.Query().Get("path"), uint32(mode), r.Body)
	if err != nil {
		s.respond(w, 0, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) pause(w http.ResponseWriter, r *http.Request) {
	vm, err := s.m.Pause(r.Context(), r.PathValue("id"))
	s.respond(w, http.StatusOK, vm, err)
}

func (s *server) resume(w http.ResponseWriter, r *http.Request) {
	vm, err := s.m.Resume(r.Context(), r.PathValue("id"))
	s.respond(w, http.StatusOK, vm, err)
}

func (s *server) snapshot(w http.ResponseWriter, r *http.Request) {
	snap, err := s.m.Snapshot(r.Context(), r.PathValue("id"))
	s.respond(w, http.StatusCreated, snap, err)
}

func (s *server) fork(w http.ResponseWriter, r *http.Request) {
	req := api.ForkRequest{Count: 1}
	if !readJSON(w, r, &req) {
		return
	}
	res, err := s.m.Fork(r.Context(), r.PathValue("id"), req.Count, req.Keep)
	s.respond(w, http.StatusCreated, res, err)
}

func (s *server) listSnapshots(w http.ResponseWriter, r *http.Request) {
	snaps, err := s.m.ListSnapshots()
	if snaps == nil {
		snaps = []*api.Snapshot{}
	}
	s.respond(w, http.StatusOK, snaps, err)
}

func (s *server) getSnapshot(w http.ResponseWriter, r *http.Request) {
	snap, err := s.m.GetSnapshot(r.PathValue("id"))
	s.respond(w, http.StatusOK, snap, err)
}

func (s *server) deleteSnapshot(w http.ResponseWriter, r *http.Request) {
	if err := s.m.DeleteSnapshot(r.PathValue("id")); err != nil {
		s.respond(w, 0, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) restore(w http.ResponseWriter, r *http.Request) {
	req := api.RestoreRequest{Count: 1}
	if !readJSON(w, r, &req) {
		return
	}
	vms, err := s.m.Restore(r.Context(), r.PathValue("id"), req.Count)
	s.respond(w, http.StatusCreated, vms, err)
}

func (s *server) respond(w http.ResponseWriter, code int, v any, err error) {
	switch {
	case err == nil:
		writeJSON(w, code, v)
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrConflict):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		s.log.Error("request failed", "err", err)
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func (s *server) logged(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		h.ServeHTTP(rec, r)
		s.log.Debug("http", "method", r.Method, "path", r.URL.Path, "status", rec.code, "ms", msSince(start))
	})
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}

// readJSON decodes the body, allowing it to be empty so defaults apply.
func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
	if err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "bad json: "+err.Error())
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, api.Error{Error: msg})
}
