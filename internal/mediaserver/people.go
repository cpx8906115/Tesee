package mediaserver

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/store"

	"github.com/cpx8906115/Tesee/core/people"
)

// People / probed media streams / external subtitles (schema v9).
// Data arrives via the Tesee importer (ms_items person rows +
// ms_item_people / ms_media_streams / ms_subtitles); this file is
// the read side: batch loaders for Emby DTOs and the external
// subtitle delivery endpoint. The pure types/DTO assembly
// (combined streams etc.) live in core/people.
//
// Person ids live in their own namespace: Emby DTOs expose
// "person-{id}" (like library views' "lib-{id}") so they can
// never collide with item ids.

// PersonCredit/MediaStreamInfo/ExternalSubtitle and the pure DTO
// assembly live in the shared core/people module; these
// aliases keep existing call sites unchanged. The batch loaders
// and Persons endpoints below stay per-repo (pool/Item-coupled).
type (
	PersonCredit     = people.PersonCredit
	MediaStreamInfo  = people.MediaStreamInfo
	ExternalSubtitle = people.ExternalSubtitle
)

var (
	parsePersonViewID = people.ParseViewID
	peopleDTO         = people.DTO
	imageTag          = people.Tag
)

// combinedStreams is people.CombinedStreams over this item's
// batch-loaded stream/subtitle data.
func combinedStreams(it *Item, token string) ([]any, map[int]ExternalSubtitle) {
	return people.CombinedStreams(it.ID, it.StreamInfo, it.Subtitles, token)
}

// attachForRequest loads People / streams onto items when the
// Emby Fields parameter asks for them (list endpoints stay lean
// otherwise; detail/playback attach unconditionally).
func (s *Service) attachForRequest(r *http.Request, items []Item) {
	fields := strings.ToLower(qget(r, "Fields", "fields"))
	people := strings.Contains(fields, "people")
	streams := strings.Contains(fields, "mediastreams") ||
		strings.Contains(fields, "mediasources")
	if people || streams {
		s.attachPeopleStreams(r.Context(), items, people, streams)
	}
}

// attachPeopleStreams batch-loads credits (with season/episode
// inheritance from the series, Tesee's effective-people rule) and
// probed streams + external subtitles onto items in place.
// Errors are swallowed per-loader: a DTO without People beats a
// 500 on the poster wall.
func (s *Service) attachPeopleStreams(ctx context.Context, items []Item, people, streams bool) {
	if len(items) == 0 {
		return
	}
	if people {
		s.attachPeople(ctx, items)
	}
	if streams {
		s.attachStreams(ctx, items)
	}
}

// itemRefs projects items to the identity the shared loaders need.
func itemRefs(items []Item) []people.ItemRef {
	refs := make([]people.ItemRef, len(items))
	for i := range items {
		it := &items[i]
		refs[i] = people.ItemRef{ID: it.ID, ParentID: it.ParentID,
			SeriesID: it.SeriesID, Type: it.Type, Playable: it.Playable()}
	}
	return refs
}

func (s *Service) attachPeople(ctx context.Context, items []Item) {
	credits := people.CreditsForItems(ctx, s.pool, itemRefs(items))
	for i := range items {
		if credits[i] != nil {
			items[i].People = credits[i]
		}
	}
}

func (s *Service) attachStreams(ctx context.Context, items []Item) {
	infos, subs := people.StreamsForItems(ctx, s.pool, itemRefs(items))
	for i := range items {
		if infos[i] != nil {
			items[i].StreamInfo = infos[i]
		}
		if subs[i] != nil {
			items[i].Subtitles = subs[i]
		}
	}
}

// --- Persons endpoints --------------------------------------------------

type personRow = people.PersonRow

func (s *Service) personDTO(p *personRow, sid string) map[string]any {
	return people.PersonDTO(p, sid, emptyUserData())
}

func (s *Service) embyPersons(w http.ResponseWriter, r *http.Request, u *store.User) {
	search := qget(r, "SearchTerm", "searchTerm")
	limit := qint(r, 100, "Limit")
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	offset := qint(r, 0, "StartIndex")
	if offset < 0 {
		offset = 0 // negative OFFSET is a PG error, not a page
	}
	where, args := "1=1", []any{}
	if search != "" {
		esc := strings.NewReplacer(
			`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(search)
		args = append(args, "%"+esc+"%")
		where = `name ILIKE $1 ESCAPE '\'`
	}
	var total int
	if err := s.pool.QueryRow(r.Context(),
		"SELECT count(*) FROM people WHERE "+where, args...).Scan(&total); err != nil {
		s.log.Warn("people count failed", "err", err)
	}
	args = append(args, limit, offset)
	rows, err := s.pool.Query(r.Context(), fmt.Sprintf(`
SELECT id, tmdb_id, name, overview, poster_path, updated_at
FROM people WHERE %s ORDER BY lower(name), id LIMIT $%d OFFSET $%d`,
		where, len(args)-1, len(args)), args...)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	defer s.logRowsClose("persons", rows)
	sid := s.ServerID(r.Context())
	out := []any{}
	for rows.Next() {
		var p personRow
		if err := rows.Scan(&p.ID, &p.TmdbID, &p.Name, &p.Overview,
			&p.PosterPath, &p.UpdatedAt); err != nil {
			s.log.Warn("person scan failed", "err", err)
			break
		}
		out = append(out, s.personDTO(&p, sid))
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"Items": out, "TotalRecordCount": total, "StartIndex": offset,
	})
}

func (s *Service) getPerson(ctx context.Context, id int64) (*personRow, error) {
	return people.GetPerson(ctx, s.pool, id)
}

func (s *Service) embyPersonDetail(w http.ResponseWriter, r *http.Request, u *store.User) {
	id, ok := parsePersonViewID(r.PathValue("personId"))
	if !ok {
		// Bare numeric ids are accepted too (clients that strip
		// the prefix); they address people, not items, here.
		id, _ = strconv.ParseInt(r.PathValue("personId"), 10, 64)
	}
	p, err := s.getPerson(r.Context(), id)
	if err != nil || id == 0 {
		httpx.WriteJSON(w, 404, map[string]string{"error": "person not found"})
		return
	}
	httpx.WriteJSON(w, 200, s.personDTO(p, s.ServerID(r.Context())))
}

// servePersonImage serves a person's poster (TMDB redirect or
// local file, with thumbnail variants), mirroring serveImage.
func (s *Service) servePersonImage(w http.ResponseWriter, r *http.Request, id int64) {
	p, err := s.getPerson(r.Context(), id)
	if err != nil || p.PosterPath == "" {
		http.Error(w, "no image", http.StatusNotFound)
		return
	}
	s.serveImageFile(w, r, p.PosterPath)
}

// serveSubtitle delivers an external subtitle file by its combined
// stream index (the DeliveryUrl shape). Local files only, like
// Tesee: cloud-mount subtitle paths that are not present on disk
// 404 rather than proxying bytes.
func (s *Service) serveSubtitle(w http.ResponseWriter, r *http.Request, it *Item, index int) {
	items := []Item{*it}
	s.attachStreams(r.Context(), items)
	_, mapping := combinedStreams(&items[0], "")
	sub, ok := mapping[index]
	if !ok {
		http.Error(w, "subtitle not found", http.StatusNotFound)
		return
	}
	f, err := os.Open(sub.Path)
	if err != nil {
		http.Error(w, "subtitle file not accessible", http.StatusNotFound)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		http.Error(w, "subtitle file not accessible", http.StatusNotFound)
		return
	}
	mediaType := "text/plain; charset=utf-8"
	if strings.EqualFold(strings.TrimPrefix(sub.Codec, "."), "vtt") {
		mediaType = "text/vtt"
	}
	w.Header().Set("Content-Type", mediaType)
	http.ServeContent(w, r, filepath.Base(sub.Path), fi.ModTime(), f)
}
