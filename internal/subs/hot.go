package subs

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/tmdb"
)

// Hot list (热播榜单, 2026-12-17): pull TMDB's weekly trending lists plus
// recent mainland-China popular TV/movies and show them as poster
// cards in 发现. Manual subscribe only (维护者: 展示海报等信息，
// 不要自动订阅）: tapping 订阅 creates the subscription and runs
// it through the normal candidate search -> gated unlock ->
// transfer -> archive pipeline. Nothing here bypasses
// cloud_write_enabled or the unlock gates.
//
// Dedup is three-layered: existing subscriptions (any status, so
// a paused/done sub is never resurrected), the
// hot_auto_subscribe_seen ledger (a sub the user deleted is not
// recreated for the same season), and in-library completeness
// (a season already fully present is skipped and recorded).

// Only the rating floor remains configurable; the old
// auto-subscribe enabled/time/daily-max keys were retired with
// the auto-create job (2026-12-17) and are no longer read.
const SettingHotMinRating = "hot_auto_subscribe_min_rating"

type hotCandidate struct {
	result    tmdb.SearchResult
	mediaType string
	score     float64
}

// hotSources lists the TMDB list endpoints merged per round.
// CN discover (recent, popularity-sorted) is weighted above the
// global trending lists so domestic hot dramas rank first, which
// is what the existing-tool plugin's list looks like in practice.
func hotSources(now time.Time) []struct {
	mediaType string
	path      string
	query     url.Values
	weight    float64
} {
	tvFrom := now.AddDate(0, 0, -180).Format("2006-01-02")
	movieFrom := now.AddDate(0, 0, -365).Format("2006-01-02")
	today := now.Format("2006-01-02")
	return []struct {
		mediaType string
		path      string
		query     url.Values
		weight    float64
	}{
		{MediaTV, "/discover/tv", url.Values{
			"with_origin_country": {"CN"}, "sort_by": {"popularity.desc"},
			"first_air_date.gte": {tvFrom}, "first_air_date.lte": {today},
			"include_adult": {"false"}, "page": {"1"},
		}, 300},
		{MediaTV, "/trending/tv/week", url.Values{"page": {"1"}}, 200},
		{MediaMovie, "/discover/movie", url.Values{
			"with_origin_country": {"CN"}, "sort_by": {"popularity.desc"},
			"primary_release_date.gte": {movieFrom},
			"primary_release_date.lte": {today},
			"include_adult":            {"false"}, "page": {"1"},
		}, 150},
		{MediaMovie, "/trending/movie/week", url.Values{"page": {"1"}}, 100},
	}
}

// mergeHotCandidates dedupes by (mediaType, tmdbID), keeping the
// best rank score (source weight - rank), and sorts descending.
func mergeHotCandidates(lists [][]hotCandidate) []hotCandidate {
	best := map[string]hotCandidate{}
	for _, list := range lists {
		for _, c := range list {
			key := c.mediaType + "/" + strconv.FormatInt(c.result.ID, 10)
			if old, ok := best[key]; !ok || c.score > old.score {
				best[key] = c
			}
		}
	}
	out := make([]hotCandidate, 0, len(best))
	for _, c := range best {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		return out[i].result.Popularity > out[j].result.Popularity
	})
	return out
}

var hotExcludedGenres = map[int]bool{
	10763: true, // News
	10764: true, // Reality
	10767: true, // Talk
}

func hotEligible(c hotCandidate, minRating float64) bool {
	r := c.result
	if r.ID <= 0 || r.TitleText() == "" || r.Adult {
		return false
	}
	for _, g := range r.GenreIDs {
		if hotExcludedGenres[g] {
			return false
		}
	}
	// Rating floor only applies once enough votes exist; a brand
	// new show with 3 votes at 4.0 is noise, not a verdict.
	if minRating > 0 && r.VoteCount >= 20 && r.VoteAverage < minRating {
		return false
	}
	return true
}

// latestAiredSeason picks the newest regular season whose air
// date has passed. Returns season number and its episode count.
func latestAiredSeason(meta *tmdb.Meta, today string) (int, int, bool) {
	season, eps := 0, 0
	for _, sn := range meta.Seasons {
		if sn.SeasonNumber <= 0 || sn.AirDate == "" || sn.AirDate > today {
			continue
		}
		if sn.SeasonNumber > season {
			season, eps = sn.SeasonNumber, sn.EpisodeCount
		}
	}
	return season, eps, season > 0
}

func (e *Engine) hotSetting(ctx context.Context, key, def string) string {
	if e.settings == nil {
		return def
	}
	v, _ := e.settings.Get(ctx, key, def)
	return strings.TrimSpace(v)
}

func (e *Engine) hotMarkSeen(ctx context.Context, tmdbID int64, mediaType string, season int, title, action string) {
	_, _ = e.pool.Exec(ctx, `
INSERT INTO hot_auto_subscribe_seen(tmdb_id, media_type, season, title, action)
VALUES($1,$2,$3,$4,$5)
ON CONFLICT (tmdb_id, media_type, season) DO NOTHING`,
		tmdbID, mediaType, season, title, action)
}

// HotSeen is one dedup-ledger row for the 热播 page.
type HotSeen struct {
	Title     string    `json:"title"`
	MediaType string    `json:"media_type"`
	Season    int       `json:"season"`
	Action    string    `json:"action"`
	CreatedAt time.Time `json:"created_at"`
}

// HotStatusView backs GET /api/subs/hot/status (热播 page).
type HotStatusView struct {
	MinRating    float64   `json:"min_rating"`
	Created      int       `json:"created"`
	CreatedToday int       `json:"created_today"`
	InLibrary    int       `json:"in_library"`
	Recent       []HotSeen `json:"recent"`
}

func (e *Engine) HotStatus(ctx context.Context) (HotStatusView, error) {
	st := HotStatusView{Recent: []HotSeen{}}
	st.MinRating, _ = strconv.ParseFloat(e.hotSetting(ctx, SettingHotMinRating, "5.5"), 64)
	err := e.pool.QueryRow(ctx, `
SELECT count(*) FILTER (WHERE action='created'),
       count(*) FILTER (WHERE action='created'
         AND created_at >= date_trunc('day', now() AT TIME ZONE 'Asia/Shanghai')
                            AT TIME ZONE 'Asia/Shanghai'),
       count(*) FILTER (WHERE action='in_library')
FROM hot_auto_subscribe_seen`).Scan(&st.Created, &st.CreatedToday, &st.InLibrary)
	if err != nil {
		return st, err
	}
	rows, err := e.pool.Query(ctx, `
SELECT title, media_type, season, action, created_at
FROM hot_auto_subscribe_seen ORDER BY created_at DESC LIMIT 50`)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var h HotSeen
		if err := rows.Scan(&h.Title, &h.MediaType, &h.Season, &h.Action, &h.CreatedAt); err != nil {
			return st, err
		}
		st.Recent = append(st.Recent, h)
	}
	return st, rows.Err()
}

// HotItem is one poster card on the 热播 page (manual subscribe).
type HotItem struct {
	TmdbID     int64   `json:"tmdb_id"`
	Title      string  `json:"title"`
	MediaType  string  `json:"media_type"`
	Year       int     `json:"year"`
	Rating     float64 `json:"rating"`
	VoteCount  int     `json:"vote_count"`
	Poster     string  `json:"poster,omitempty"`
	Overview   string  `json:"overview,omitempty"`
	Subscribed bool    `json:"subscribed"`
	InLibrary  bool    `json:"in_library"`
}

// HotList returns the merged trending candidates for manual
// picking. It creates nothing (2026-12-17: 不要自动订阅).
func (e *Engine) HotList(ctx context.Context) ([]HotItem, error) {
	client := tmdb.FromSettings(ctx, e.settings)
	if client == nil {
		return []HotItem{}, nil
	}
	minRating, _ := strconv.ParseFloat(e.hotSetting(ctx, SettingHotMinRating, "5.5"), 64)
	now := e.now().In(e.location())
	var lists [][]hotCandidate
	var firstErr error
	for _, src := range hotSources(now) {
		results, err := client.List(ctx, src.path, src.query)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		list := make([]hotCandidate, 0, len(results))
		for i, r := range results {
			list = append(list, hotCandidate{result: r, mediaType: src.mediaType, score: src.weight - float64(i)})
		}
		lists = append(lists, list)
	}
	if len(lists) == 0 {
		return nil, fmt.Errorf("hot list: %w", firstErr)
	}
	cands := mergeHotCandidates(lists)
	items := []HotItem{}
	ids := []int64{}
	for _, c := range cands {
		if len(items) >= 40 {
			break
		}
		if !hotEligible(c, minRating) {
			continue
		}
		r := c.result
		poster := ""
		if r.PosterPath != "" {
			poster = "/api/subs/hot/poster?w=342&path=" + url.QueryEscape(r.PosterPath)
		}
		items = append(items, HotItem{TmdbID: r.ID, Title: r.TitleText(), MediaType: c.mediaType,
			Year: r.Year(), Rating: r.VoteAverage, VoteCount: r.VoteCount, Poster: poster, Overview: r.Overview})
		ids = append(ids, r.ID)
	}
	// markHotItems flags 已在库/已订阅 by media_type+tmdb_id.
	e.markHotItems(ctx, items, ids)
	return items, nil
}

// markHotItems cross-checks library + subscriptions.
func (e *Engine) markHotItems(ctx context.Context, items []HotItem, ids []int64) {
	if len(ids) > 0 {
		// Keyed by media_type+tmdb_id: TMDB movie/tv id spaces
		// overlap, an id-only match flags the wrong work.
		rows, err := e.pool.Query(ctx, `
SELECT tmdb_id, CASE type WHEN 'movie' THEN 'movie' ELSE 'tv' END, TRUE, FALSE
FROM items WHERE tmdb_id = ANY($1) AND type IN ('movie','series')
  AND missing_rounds = 0
UNION SELECT tmdb_id, media_type, FALSE, TRUE FROM subscriptions
WHERE tmdb_id = ANY($1)`, ids)
		if err == nil {
			defer rows.Close()
			type key struct {
				media string
				id    int64
			}
			inLib, subbed := map[key]bool{}, map[key]bool{}
			for rows.Next() {
				var id int64
				var media string
				var a, b bool
				if rows.Scan(&id, &media, &a, &b) == nil {
					k := key{media, id}
					if a {
						inLib[k] = true
					}
					if b {
						subbed[k] = true
					}
				}
			}
			for i := range items {
				k := key{items[i].MediaType, items[i].TmdbID}
				items[i].InLibrary = inLib[k]
				items[i].Subscribed = subbed[k]
			}
		}
	}
}

// HotSubscribeManual creates one subscription from the 热播 page
// and immediately searches it through the gated pipeline.
func (e *Engine) HotSubscribeManual(ctx context.Context, tmdbID int64, mediaType string) (Subscription, error) {
	if tmdbID <= 0 || (mediaType != MediaTV && mediaType != MediaMovie) {
		return Subscription{}, ErrNotFound
	}
	client := tmdb.FromSettings(ctx, e.settings)
	if client == nil {
		return Subscription{}, ErrNoSearcher
	}
	meta, err := client.Details(ctx, mediaType, tmdbID)
	if err != nil {
		return Subscription{}, err
	}
	season, total := 0, 1
	if mediaType == MediaTV {
		s, eps, ok := latestAiredSeason(meta, e.now().In(e.location()).Format("2006-01-02"))
		if !ok {
			return Subscription{}, ErrNotFound
		}
		season, total = s, eps
	}
	sub, err := e.Create(ctx, Subscription{Title: meta.Title, TmdbID: tmdbID,
		MediaType: mediaType, Year: meta.Year, Season: season,
		TotalEpisodes: total, Status: StatusFollowing})
	if err != nil {
		return Subscription{}, err
	}
	e.hotMarkSeen(ctx, tmdbID, mediaType, season, meta.Title, "created")
	if e.runMu.TryLock() {
		if e.wiring != nil {
			e.wiring.beginRun()
		}
		_, _, _ = e.checkOne(ctx, sub)
		e.runMu.Unlock()
		if fresh, err := e.Get(ctx, sub.ID); err == nil {
			sub = fresh
		}
	}
	return sub, nil
}
