package web

// Manual write-path recovery APIs (B-group round 2): stuck unlock
// pending rows. A pending row may already have spent points, so
// it is never auto-reclaimed; the operator checks the site's own
// history/balance and resolves it here (charged / not charged).
// Resolution + audit_log commit in one transaction inside
// unlock.PGLedger.ResolvePending; upstream is never called.

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/httpx"
	"github.com/cpx8906115/Tesee/internal/unlock"
)

type pendingUnlockRow struct {
	ID          int64     `json:"id"`
	Source      string    `json:"source"`
	ResourceKey string    `json:"resource_key"`
	Title       string    `json:"title"`
	Points      int       `json:"points"`
	Status      string    `json:"status"`
	Error       string    `json:"error,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func (d Deps) unlockPending(w http.ResponseWriter, r *http.Request) {
	ledger := &unlock.PGLedger{Pool: d.Store.Pool()}
	entries, err := ledger.ListPending(r.Context(), 100)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	out := make([]pendingUnlockRow, 0, len(entries))
	for _, e := range entries {
		out = append(out, pendingUnlockRow{
			ID: e.ID, Source: e.Source, ResourceKey: e.ResourceKey,
			Title: e.Title, Points: e.Points, Status: e.Status,
			Error: e.Error, CreatedAt: e.CreatedAt, UpdatedAt: e.UpdatedAt,
		})
	}
	httpx.WriteJSON(w, 200, out)
}

// unlockResolvePending applies the operator decision:
// {action:"charged", link?, pan_type?, points?, note?} or
// {action:"not_charged", note?}. Charged without a link parks
// the row in charged_no_link (still no re-claim); not_charged
// releases it to failed for a later re-claim.
func (d Deps) unlockResolvePending(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Action  string `json:"action"`
		Link    string `json:"link"`
		PanType string `json:"pan_type"`
		Points  *int   `json:"points"`
		Note    string `json:"note"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).
		Decode(&body); err != nil {
		httpx.WriteJSON(w, 400, map[string]string{"error": "invalid body"})
		return
	}
	points := -1
	if body.Points != nil {
		points = *body.Points
	}
	actor := ""
	if u := auth.UserFromContext(r.Context()); u != nil {
		actor = u.Username
	}
	ledger := &unlock.PGLedger{Pool: d.Store.Pool()}
	entry, err := ledger.ResolvePending(r.Context(), pathID(r),
		body.Action, actor, body.Link, body.PanType, points, body.Note)
	if errors.Is(err, unlock.ErrNotResolvable) {
		httpx.WriteJSON(w, 409, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		httpx.WriteJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"id": entry.ID, "status": entry.Status, "points": entry.Points,
		"has_link": entry.Link != "",
	})
}
