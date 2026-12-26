package mediaserver

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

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
	streams, mapping := people.CombinedStreams(it.ID, it.StreamInfo, it.Subtitles, token)
	if it.Type == ItemAudio {
		// Unprobed audio has no stored streams; advertise
		// the one audio stream the container implies so
		// players do not treat the leaf as stream-less.
		hasAudio := false
		next := 0
		for _, st := range streams {
			if m, ok := st.(map[string]any); ok {
				if m["Type"] == "Audio" {
					hasAudio = true
				}
				if idx, ok := m["Index"].(int); ok && idx >= next {
					next = idx + 1
				}
			}
		}
		if !hasAudio {
			source := it.SourcePath
			if source == "" {
				source = it.Path
			}
			codec := containerFromSource(source)
			if codec == "m4a" || codec == "m4b" {
				codec = "aac"
			}
			if codec == "" {
				codec = "mp3"
			}
			streams = append(streams, map[string]any{
				"Type": "Audio", "Codec": codec, "Index": next,
				"IsDefault": true, "IsExternal": false,
			})
		}
	}
	return streams, mapping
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
	s.attachStreamsOnly(ctx, items)
	s.attachMovieVersions(ctx, items)
}

// attachStreamsOnly loads probed streams/subtitles onto items
// without the movie-version expansion (attachMovieVersions
// uses it for the sibling copies, which must not recurse).
func (s *Service) attachStreamsOnly(ctx context.Context, items []Item) {
	infos, subs := people.StreamsForItems(ctx, s.pool, itemRefs(items))
	for i := range items {
		if infos[i] != nil {
			infos[i].Streams = s.dropMissingExternalSubs(infos[i].Streams)
			items[i].StreamInfo = infos[i]
		}
		if subs[i] != nil {
			// Only advertise subtitles whose file is actually
			// deliverable: 105/112 stored rows pointed at
			// cloud-mount paths absent locally, so nearly
			// every DeliveryUrl 404ed (2026-12-18 audit P1-3).
			kept := subs[i][:0]
			for _, sub := range subs[i] {
				if s.subtitleFileExists(sub.Path) {
					kept = append(kept, sub)
				}
			}
			items[i].Subtitles = kept
		}
	}
}

// attachMovieVersions loads, for each movie item, every
// playable copy of its identity group in the same library
// (canonical-rank order, empty-source STRMs excluded) onto
// it.versions, so the folded shelf card's detail/PlaybackInfo
// MediaSources offer 115 and 光鸭 as selectable versions
// instead of silently dropping the non-canonical copy. One
// batched sibling query + one batched stream load; identity-
// less movies and non-movies are untouched. Errors degrade to
// the single-source presentation (logged), never a 500.
func (s *Service) attachMovieVersions(ctx context.Context, items []Item) {
	var refIDs []int64
	for i := range items {
		if items[i].Type == ItemMovie {
			refIDs = append(refIDs, items[i].ID)
		}
	}
	if len(refIDs) == 0 {
		return
	}
	rows, err := s.pool.Query(ctx, `
SELECT ref.id, g.id, g.library_id, g.name, g.path,
       COALESCE(g.source_path,''), g.is_strm, g.file_size, g.runtime_ticks
FROM items ref
JOIN items g ON g.type='movie' AND g.missing_rounds=0
  AND `+identityGroupMatch("ref", "g")+`
WHERE ref.id = ANY($1) AND ref.type='movie'
  AND ref.identity_key<>''
  AND NOT (g.is_strm AND COALESCE(g.source_path,'')='')
ORDER BY ref.id, `+canonicalRankOrder("g", "ve"), refIDs)
	if err != nil {
		s.log.Warn("movie versions lookup failed", "err", err)
		return
	}
	defer rows.Close()
	byRef := map[int64][]Item{}
	var siblings []Item
	siblingIdx := map[int64]int{} // item id -> index in siblings
	for rows.Next() {
		var refID int64
		var v Item
		v.Type = ItemMovie
		if err := rows.Scan(&refID, &v.ID, &v.LibraryID, &v.Name, &v.Path,
			&v.SourcePath, &v.IsStrm, &v.FileSize, &v.RuntimeTicks); err != nil {
			s.log.Warn("movie versions scan failed", "err", err)
			return
		}
		byRef[refID] = append(byRef[refID], v)
		if _, ok := siblingIdx[v.ID]; !ok {
			siblingIdx[v.ID] = len(siblings)
			siblings = append(siblings, v)
		}
	}
	if err := rows.Err(); err != nil {
		s.log.Warn("movie versions lookup incomplete", "err", err)
		return
	}
	if len(siblings) == 0 {
		return
	}
	s.attachStreamsOnly(ctx, siblings)
	for i := range items {
		vs, ok := byRef[items[i].ID]
		if !ok || len(vs) == 0 {
			continue
		}
		for j := range vs {
			if vs[j].ID == items[i].ID {
				// Self keeps the already-attached streams and
				// the caller's richer row (runtime/name).
				self := items[i]
				self.versions = nil
				vs[j] = self
			} else if k, ok := siblingIdx[vs[j].ID]; ok {
				vs[j].StreamInfo = siblings[k].StreamInfo
				vs[j].Subtitles = siblings[k].Subtitles
			}
		}
		items[i].versions = vs
	}
}

// dropMissingExternalSubs removes probed external-subtitle
// streams whose file is gone; left in, they present as a
// selectable track with no DeliveryUrl behind it.
func (s *Service) dropMissingExternalSubs(streams []map[string]any) []map[string]any {
	out := streams[:0]
	for _, st := range streams {
		if st["Type"] == "Subtitle" && st["IsExternal"] == true {
			if path, _ := st["Path"].(string); path != "" &&
				!s.subtitleFileExists(path) {
				continue
			}
		}
		out = append(out, st)
	}
	return out
}

// subtitleExistTTL bounds how long an existence verdict is
// cached. Long enough that poster-wall/detail bursts stat each
// path once, short enough that a subtitle landing (or a mount
// appearing) shows up without a restart.
const subtitleExistTTL = 10 * time.Minute

// subtitleFileExists stats a subtitle path through the
// existence cache. Only regular local files count: the
// delivery endpoint serves local files only, so http/cloud
// logical paths are not deliverable even when "valid".
func (s *Service) subtitleFileExists(path string) bool {
	if path == "" || !strings.HasPrefix(path, "/") {
		return false
	}
	now := time.Now()
	s.subMu.Lock()
	if s.subExists == nil {
		s.subExists = map[string]subExistEntry{}
	}
	if e, ok := s.subExists[path]; ok && now.Before(e.expires) {
		s.subMu.Unlock()
		return e.exists
	}
	s.subMu.Unlock()
	fi, err := os.Stat(path)
	exists := err == nil && !fi.IsDir()
	s.subMu.Lock()
	if len(s.subExists) > 4096 {
		for k, e := range s.subExists {
			if now.After(e.expires) {
				delete(s.subExists, k)
			}
		}
	}
	s.subExists[path] = subExistEntry{exists: exists, expires: now.Add(subtitleExistTTL)}
	s.subMu.Unlock()
	return exists
}

// --- Persons endpoints --------------------------------------------------

type personRow = people.PersonRow

func (s *Service) personDTO(p *personRow, sid string) map[string]any {
	return people.PersonDTO(p, sid, emptyUserData())
}

func (s *Service) embyPersons(w http.ResponseWriter, r *http.Request, u *store.User) {
	search := qget(r, "SearchTerm", "searchTerm")
	// Same Limit/StartIndex semantics as item lists (Limit=0 is
	// an empty page with real total, cap 1000).
	limit, offset := pageParams(r, 100)
	// Exclude orphan people with no credits (92 in production):
	// they never surface anywhere else.
	where, args := "EXISTS (SELECT 1 FROM item_people ip WHERE ip.person_id=people.id)", []any{}
	if search != "" {
		esc := strings.NewReplacer(
			`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(search)
		args = append(args, "%"+esc+"%")
		where += ` AND name ILIKE $1 ESCAPE '\'`
	}
	var total int
	if err := s.pool.QueryRow(r.Context(),
		"SELECT count(*) FROM people WHERE "+where, args...).Scan(&total); err != nil {
		s.log.Warn("people count failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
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
