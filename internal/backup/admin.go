package backup

// Admin HTTP API, mounted admin-only like the other
// RegisterAdmin surfaces. Restore is two-step by construction:
// POST preview (diff + token) then POST restore with that token.

import (
	"errors"
	"github.com/cpx8906115/Tesee/core/httpx"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
)

// RegisterAdmin mounts /api/backups* on mux behind requireAdmin.
func (s *Service) RegisterAdmin(mux *http.ServeMux, requireAdmin func(http.Handler) http.Handler) {
	reg := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, requireAdmin(fn))
	}
	reg("GET /api/backups", func(w http.ResponseWriter, r *http.Request) {
		entries, err := s.List(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, entries)
	})
	reg("POST /api/backups", func(w http.ResponseWriter, r *http.Request) {
		ent, err := s.Create(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusCreated, ent)
	})
	reg("GET /api/backups/{name}/download", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		f, err := s.Open(name)
		if err != nil {
			writeErr(w, err)
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			writeErr(w, err)
			return
		}
		ctype := "application/sql; charset=utf-8"
		if strings.HasSuffix(name, ".gz") {
			ctype = "application/gzip"
		}
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
		_, _ = io.Copy(w, f)
	})
	reg("DELETE /api/backups/{name}", func(w http.ResponseWriter, r *http.Request) {
		if err := s.Delete(r.PathValue("name")); err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	reg("POST /api/backups/{name}/preview", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Mode Mode `json:"mode"`
		}
		if !httpx.DecodeJSONOptional(w, r, &body) {
			return
		}
		if body.Mode == "" {
			body.Mode = ModeMerge
		}
		preview, err := s.PreviewRestore(r.Context(), r.PathValue("name"), body.Mode)
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, preview)
	})
	reg("POST /api/backups/{name}/restore", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Mode    Mode   `json:"mode"`
			Token   string `json:"token"`
			Confirm bool   `json:"confirm"`
		}
		if !httpx.DecodeJSONOptional(w, r, &body) {
			return
		}
		if !body.Confirm || body.Token == "" {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{
				"error": "restore requires the preview token and confirm=true"})
			return
		}
		result, err := s.Restore(r.Context(), r.PathValue("name"), body.Mode, body.Token)
		if err != nil {
			writeErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, result)
	})
}

func writeErr(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, ErrBusy):
		status = http.StatusConflict
	case errors.Is(err, os.ErrNotExist):
		status = http.StatusNotFound
	case err.Error() == "invalid backup name":
		status = http.StatusBadRequest
	}
	httpx.WriteJSON(w, status, map[string]string{"error": err.Error()})
}
