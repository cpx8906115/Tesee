package mediaserver

// Emby client-compat completion (2026-12-25 B组6):
//   - GET /Search/Hints: typeahead clients probe this;
//     unregistered it 404'd and search boxes stayed empty.
//   - POST /DisplayPreferences/{id}: clients save view prefs
//     on every library screen; only GET existed, so saves
//     405'd. Prefs persist per user+id+client (v42 table)
//     and GET returns what was saved.
//   - GET /Items/{id}/Download: userDTO policy advertises
//     EnableContentDownloading=true, so the endpoint must
//     exist — same 302/local stream path as playback, but a
//     download is not a play and writes no play record.
import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/store"
)

func (s *Service) embySearchHints(w http.ResponseWriter, r *http.Request, u *store.User) {
	term := strings.TrimSpace(qget(r, "SearchTerm", "searchTerm"))
	limit, _ := pageParams(r, 20)
	if limit <= 0 || limit > 100 {
		limit = min(max(limit, 1), 100)
	}
	hints := []any{}
	if term != "" {
		types := []string{ItemMovie, ItemSeries, ItemEpisode, ItemVideo, ItemAlbum, ItemAudio}
		wantBoxSet := false
		if raw := qget(r, "IncludeItemTypes", "includeItemTypes"); raw != "" {
			var want []string
			for _, t := range strings.Split(raw, ",") {
				if strings.EqualFold(strings.TrimSpace(t), "BoxSet") {
					wantBoxSet = true
					continue
				}
				if internal, ok := embyTypeReverse[strings.TrimSpace(t)]; ok {
					want = append(want, internal)
				}
			}
			if len(want) > 0 {
				types = want
			} else if wantBoxSet {
				types = []string{ItemMovie, ItemSeries, ItemVideo}
			}
		}
		// Shelf collapse: a marked set hints as one BoxSet
		// (Chinese display/member names match), its parts do
		// not hint separately.
		collapseMode := CollapseMarked
		if qbool(r, "CollapseBoxSetItems") {
			collapseMode = CollapseAll
		}
		f := ItemFilter{
			Types: types, Search: term, Sort: "name",
			Limit: limit, UserID: u.ID, SkipTotal: true,
			ExcludeBoxSetMembers: collapseMode,
			InjectBoxSets:        collapseMode,
		}
		if wantBoxSet {
			f.InjectBoxSets = CollapseAll
		}
		items, _, err := s.ListItems(r.Context(), f)
		if err == nil {
			sid := s.ServerID(r.Context())
			for i := range items {
				it := &items[i]
				hintID := strconv.FormatInt(it.ID, 10)
				hintType := embyTypeNames[it.Type]
				if it.Type == ItemBoxSet {
					hintID = collectionViewID(it.CollectionID)
					hintType = "BoxSet"
				}
				hint := map[string]any{
					"ItemId":   hintID,
					"Id":       hintID,
					"Name":     it.Name,
					"Type":     hintType,
					"ServerId": sid,
					"IsFolder": it.IsFolder(),
				}
				if it.Year > 0 {
					hint["ProductionYear"] = it.Year
				}
				if it.PosterURL != "" || it.PosterPath != "" || it.CoverItemID > 0 {
					hint["PrimaryImageTag"] = "poster"
				}
				if it.SeriesID > 0 {
					hint["SeriesId"] = strconv.FormatInt(it.SeriesID, 10)
				}
				if it.ParentID > 0 {
					hint["ParentId"] = strconv.FormatInt(it.ParentID, 10)
				}
				hints = append(hints, hint)
			}
		}
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"SearchHints": hints, "TotalRecordCount": len(hints),
	})
}

func (s *Service) embyDisplayPreferencesGet(w http.ResponseWriter, r *http.Request, u *store.User) {
	id := r.PathValue("id")
	client := qget(r, "client", "Client")
	var raw []byte
	err := s.pool.QueryRow(r.Context(),
		`SELECT prefs FROM display_preferences
		 WHERE user_id=$1 AND pref_id=$2 AND client=$3`,
		u.ID, id, client).Scan(&raw)
	if err != nil || len(raw) == 0 {
		httpx.WriteJSON(w, 200, map[string]any{
			"Id": id, "CustomPrefs": map[string]any{},
		})
		return
	}
	var prefs map[string]any
	if json.Unmarshal(raw, &prefs) != nil {
		prefs = map[string]any{}
	}
	if _, ok := prefs["Id"]; !ok {
		prefs["Id"] = id
	}
	if _, ok := prefs["CustomPrefs"]; !ok {
		prefs["CustomPrefs"] = map[string]any{}
	}
	httpx.WriteJSON(w, 200, prefs)
}

func (s *Service) embyDisplayPreferencesPost(w http.ResponseWriter, r *http.Request, u *store.User) {
	id := r.PathValue("id")
	client := qget(r, "client", "Client")
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
	if err != nil || !json.Valid(body) {
		httpx.WriteJSON(w, 400, map[string]string{"error": "invalid json"})
		return
	}
	if _, err := s.pool.Exec(r.Context(), `
		INSERT INTO display_preferences (user_id,pref_id,client,prefs,updated_at)
		VALUES ($1,$2,$3,$4::jsonb,now())
		ON CONFLICT (user_id,pref_id,client)
		DO UPDATE SET prefs=EXCLUDED.prefs,updated_at=now()`,
		u.ID, id, client, string(body)); err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) embyDownload(w http.ResponseWriter, r *http.Request, u *store.User) {
	id, _ := strconv.ParseInt(r.PathValue("itemId"), 10, 64)
	it, err := s.streamItem(r.Context(), id)
	if err != nil || !it.Playable() {
		http.Error(w, "item not downloadable", http.StatusNotFound)
		return
	}
	// Attachment hint for the local-serve path; the cloud
	// 302 target decides its own disposition. No play record:
	// downloading is not playing.
	w.Header().Set("Content-Disposition", "attachment")
	s.serveStream(w, r, it)
}
