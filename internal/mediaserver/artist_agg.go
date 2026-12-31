package mediaserver

// Shared music-artist aggregation (D4, 2026-12-27 复查):
// the "歌手 - 歌名" prefix GROUP BY over ~141k audio rows used
// to run independently in four places (8360 overview count,
// 8360 artist list+count = 2 passes, Subsonic list+count,
// Emby /Artists, plus a separate pinyin cache) with no shared
// cache, so one music-page open could scan the audio table
// 2-3 times under the 0.95-core cap. MusicArtists is now the
// single aggregation: one pass, cached per library, shared by
// every consumer. Search-filtered queries (q != "") keep their
// SQL (sort_name prefix semantics cannot be pre-aggregated)
// but merge count+page into one window-count pass at the call
// site.
//
// Invalidation: TTL 5m (artist set changes only via scan /
// link-sync, both slow) + explicit invalidation from
// invalidateLibStats (every ScanLibrary finish) and after
// avatar scrape batches / music cache clears. A stale entry
// therefore lives at most 5 minutes, and never across a scan.

import (
	"context"
	"sort"
	"strings"
	"time"
)

// ArtistAgg is one aggregated artist row.
type ArtistAgg struct {
	Name       string
	TrackCount int
	AlbumCount int
	AvatarURL  string
}

const artistAggTTL = 5 * time.Minute

type artistAggEntry struct {
	at   time.Time
	rows []ArtistAgg // sorted by Name asc
}

// MusicArtists returns the full artist aggregation for a
// library (libraryID 0 = all libraries), sorted by
// name. The slice is shared cache state: callers must not
// mutate it (copy before re-sorting). On query failure it
// returns nil (callers render empty, same as before).
func (s *Service) MusicArtists(ctx context.Context, libraryID int64) []ArtistAgg {
	s.artistMu.Lock()
	defer s.artistMu.Unlock()
	if e, ok := s.artistCache[libraryID]; ok &&
		time.Since(e.at) < artistAggTTL {
		return e.rows
	}
	rows, err := s.pool.Query(ctx, `
		SELECT split_part(i.name,' - ',1) AS artist,
		       count(*) AS tracks,
		       count(DISTINCT i.parent_id) AS albums,
		       coalesce(max(ma.avatar_url),'')
		FROM items i
		LEFT JOIN music_artists ma ON ma.name=split_part(i.name,' - ',1)
		WHERE i.type='audio' AND i.missing_rounds=0
		  AND i.name LIKE '% - %'
		  AND btrim(split_part(i.name,' - ',1)) <> ''
		  AND split_part(i.name,' - ',1) NOT IN ('群星','合辑','合集','Various Artists')
		  AND ($1=0 OR i.library_id=$1)
		GROUP BY 1 ORDER BY 1`, libraryID)
	if err != nil {
		s.log.Warn("music artists aggregate failed", "err", err)
		return nil
	}
	defer rows.Close()
	out := []ArtistAgg{}
	for rows.Next() {
		var a ArtistAgg
		if err := rows.Scan(&a.Name, &a.TrackCount, &a.AlbumCount,
			&a.AvatarURL); err == nil && a.Name != "" {
			out = append(out, a)
		}
	}
	if rows.Err() != nil {
		return nil
	}
	if s.artistCache == nil {
		s.artistCache = map[int64]artistAggEntry{}
	}
	s.artistCache[libraryID] = artistAggEntry{at: time.Now(), rows: out}
	return out
}

// InvalidateMusicArtists drops the shared aggregation (scan
// finish, avatar batch, cache clear).
func (s *Service) InvalidateMusicArtists() {
	s.artistMu.Lock()
	s.artistCache = nil
	s.artistMu.Unlock()
}

// ArtistsByTrackCount returns a copy sorted count-desc, name
// asc (8360 artist list order).
func ArtistsByTrackCount(in []ArtistAgg) []ArtistAgg {
	out := append([]ArtistAgg(nil), in...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].TrackCount != out[j].TrackCount {
			return out[i].TrackCount > out[j].TrackCount
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// FilterArtistsByName is the in-memory equivalent of the Emby
// ILIKE '%q%' artist-name filter (case-insensitive substring).
func FilterArtistsByName(in []ArtistAgg, q string) []ArtistAgg {
	if q == "" {
		return in
	}
	lq := strings.ToLower(q)
	out := []ArtistAgg{}
	for _, a := range in {
		if strings.Contains(strings.ToLower(a.Name), lq) {
			out = append(out, a)
		}
	}
	return out
}
