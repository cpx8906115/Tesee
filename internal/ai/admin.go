package ai

// Admin HTTP API: status, chat, confirm/cancel. All behind cookie
// auth; the API key is only ever read from settings, never returned.

import (
	"encoding/json"
	"errors"
	"net/http"
	"github.com/cpx8906115/Tesee/internal/httpx"
)

// RegisterAdmin mounts /api/ai* on mux behind requireAuth.
func (s *Service) RegisterAdmin(mux *http.ServeMux, requireAuth func(http.Handler) http.Handler) {
	reg := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, requireAuth(fn))
	}
	reg("GET /api/ai/status", func(w http.ResponseWriter, r *http.Request) {
		st, err := s.Status(r.Context())
		if err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, st)
	})
	reg("POST /api/ai/chat", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []Message `json:"messages"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		reply, err := s.Chat(r.Context(), body.Messages)
		if err != nil {
			status := http.StatusBadGateway
			if errors.Is(err, ErrNotConfigured) {
				status = http.StatusServiceUnavailable
			}
			httpx.WriteJSON(w, status, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, reply)
	})
	reg("POST /api/ai/confirm", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil || body.ID == "" {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "id required"})
			return
		}
		summary, err := s.Confirm(r.Context(), body.ID)
		if err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "summary": summary})
	})
	reg("POST /api/ai/cancel", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil || body.ID == "" {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "id required"})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": s.Cancel(body.ID)})
	})
}
