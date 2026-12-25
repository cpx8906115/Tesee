package ai

// Admin HTTP API: status, chat, confirm/cancel. All behind cookie
// auth; the API key is only ever read from settings, never returned.

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/auth"
)

// RegisterAdmin mounts /api/ai* on mux behind requireAdmin.
func (s *Service) RegisterAdmin(mux *http.ServeMux, requireAdmin func(http.Handler) http.Handler) {
	reg := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, requireAdmin(fn))
	}
	reg("GET /api/ai/status", func(w http.ResponseWriter, r *http.Request) {
		st, err := s.Status(r.Context())
		if err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, st)
	})
	reg("GET /api/ai/history", func(w http.ResponseWriter, r *http.Request) {
		u := auth.UserFromContext(r.Context())
		if u == nil {
			httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		msgs, err := s.History(r.Context(), u.ID)
		if err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"messages": msgs})
	})
	reg("DELETE /api/ai/history", func(w http.ResponseWriter, r *http.Request) {
		u := auth.UserFromContext(r.Context())
		if u == nil {
			httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		if err := s.ClearHistory(r.Context(), u.ID); err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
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
		// Persist the exchange so reopening /ai restores it.
		if u := auth.UserFromContext(r.Context()); u != nil {
			for i := len(body.Messages) - 1; i >= 0; i-- {
				if body.Messages[i].Role == "user" {
					s.appendHistory(r.Context(), u.ID, body.Messages[i].Content, reply.Content)
					break
				}
			}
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
