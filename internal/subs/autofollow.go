package subs

// 全自动追更 (2026-12-31, 用户: 「全自动追更，热播剧自动
// 订阅，媒体库有的媒体不再重复，只追缺集，全自动的」+
// 预算包批准). Two daily jobs feed the existing missing-
// episode engine; neither spends points by itself — unlocks
// stay behind the approved budget gate (单条≤5分、日付费≤2).
//
//   - HotAutoSubscribe: TMDB 热播 (CN origin, recent, by
//     popularity) TV only, rating/vote floors, daily cap,
//     latest aired season, seen-ledger so a deleted/paused
//     show is never auto-recreated.
//   - LibraryAutoFollow: library seasons with trustworthy
//     missing episodes (>=50% already in library, the gaps
//     eligibility rule) plus returning shows caught up to
//     their latest season (parked follow for future episodes),
//     daily cap, staggered next_check_at.
//
// In-library episodes are never re-followed: the engine's
// missing judgement (MissingEpisodes + aired cap + candidate
// coverage) only ever offers missing episodes, so a 30-episode
// season with E1-E25 in library only chases E26-E30.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/tmdb"
)

// AutoFollowResult summarizes one auto-follow pass.
type AutoFollowResult struct {
	Created []string `json:"created"`
	Skipped int      `json:"skipped"`
}

func (e *Engine) settingBool(ctx context.Context, key string, def bool) bool {
	if e.settings == nil {
		return def
	}
	v, err := e.settings.Get(ctx, key, "")
	if err != nil || strings.TrimSpace(v) == "" {
		return def
	}
	return v == "1" || strings.EqualFold(v, "true")
}

func (e *Engine) settingInt(ctx context.Context, key string, def int) int {
	if e.settings == nil {
		return def
	}
	v, err := e.settings.Get(ctx, key, "")
	if err != nil {
		return def
	}
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
		return n
	}
	return def
}

func (e *Engine) settingFloat(ctx context.Context, key string, def float64) float64 {
	if e.settings == nil {
		return def
	}
	v, err := e.settings.Get(ctx, key, "")
	if err != nil {
		return def
	}
	if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
		return f
	}
	return def
}

// hotEligible is the pure 热播门槛 judgement: TV list row must
// be a recent CN-origin drama/animation with enough votes and
// rating, not news/reality/talk, already premiered.
func hotEligible(r tmdb.SearchResult, minRating float64, minVotes int, now time.Time) bool {
	if r.ID <= 0 || r.TitleText() == "" || r.Adult {
		return false
	}
	if r.VoteCount < minVotes || r.VoteAverage < minRating {
		return false
	}
	for _, g := range r.GenreIDs {
		if g == 10763 || g == 10764 || g == 10767 { // news/reality/talk
			return false
		}
	}
	if len(r.OriginCountry) > 0 {
		cn := false
		for _, c := range r.OriginCountry {
			if strings.EqualFold(c, "CN") || strings.EqualFold(c, "TW") ||
				strings.EqualFold(c, "HK") {
				cn = true
			}
		}
		if !cn {
			return false
		}
	}
	air := strings.TrimSpace(r.FirstAirDate)
	if len(air) < 10 {
		return false
	}
	d, err := time.Parse("2006-01-02", air[:10])
	if err != nil || d.After(now) || d.Before(now.AddDate(0, 0, -180)) {
		return false
	}
	return true
}

// pickHotSeason chooses the season to follow from TMDB details:
// the latest season that has premiered with episodes. Returns
// season, season total, aired estimate (next-episode based when
// known). ok=false when nothing has aired yet.
func pickHotSeason(meta *tmdb.Meta, now time.Time) (season, total, aired int, ok bool) {
	for _, sn := range meta.Seasons {
		if sn.SeasonNumber <= 0 || sn.EpisodeCount <= 0 {
			continue
		}
		if sn.AirDate != "" && len(sn.AirDate) >= 10 {
			if d, err := time.Parse("2006-01-02", sn.AirDate[:10]); err == nil && d.After(now) {
				continue
			}
		}
		if sn.SeasonNumber >= season {
			season, total = sn.SeasonNumber, sn.EpisodeCount
		}
	}
	if season <= 0 {
		return 0, 0, 0, false
	}
	aired = total
	if meta.NextEpisodeSeason == season && meta.NextEpisodeNumber > 0 {
		aired = meta.NextEpisodeNumber - 1
	}
	if aired < 0 {
		aired = 0
	}
	if aired == 0 && meta.Status != "Ended" && meta.Status != "Canceled" {
		// Next episode is E1 of this season: not premiered.
		return season, total, 0, false
	}
	return season, total, aired, true
}

// createdToday counts subscriptions created today (local date)
// with the given origin, for the daily caps.
func (e *Engine) createdToday(ctx context.Context, origin string) int {
	loc := e.location()
	now := e.now().In(loc)
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	var n int
	_ = e.pool.QueryRow(ctx, `
SELECT count(*) FROM subscriptions
WHERE origin=$1 AND created_at >= $2`, origin, start).Scan(&n)
	return n
}

// HotAutoSubscribe creates subscriptions for hot CN dramas.
// Defaults (settings-tunable): enabled, ≤3/day, rating ≥6.5,
// votes ≥30. Only the subscription is created; resource search
// and unlocks run through the normal gated pipeline.
func (e *Engine) HotAutoSubscribe(ctx context.Context) (AutoFollowResult, error) {
	var res AutoFollowResult
	if !e.settingBool(ctx, "hot_auto_subscribe_enabled", true) {
		return res, nil
	}
	dailyMax := e.settingInt(ctx, "hot_auto_subscribe_daily_max", 3)
	if dailyMax <= 0 {
		return res, nil
	}
	remaining := dailyMax - e.createdToday(ctx, "hot")
	if remaining <= 0 {
		return res, nil
	}
	minRating := e.settingFloat(ctx, "hot_auto_subscribe_min_rating", 6.5)
	minVotes := e.settingInt(ctx, "hot_auto_subscribe_min_votes", 30)
	if e.settings == nil {
		return res, nil
	}
	client := tmdb.FromSettings(ctx, e.settings)
	if client == nil {
		return res, fmt.Errorf("%w: TMDB 未配置", ErrInvalid)
	}
	now := e.now()
	q := url.Values{
		"page": {"1"}, "include_adult": {"false"},
		"with_origin_country": {"CN"},
		"sort_by":             {"popularity.desc"},
		"first_air_date.gte":  {now.AddDate(0, 0, -180).Format("2006-01-02")},
		"first_air_date.lte":  {now.Format("2006-01-02")},
	}
	results, _, _, err := client.ListPage(ctx, "/discover/tv", q)
	if err != nil {
		return res, err
	}
	sort.SliceStable(results, func(i, j int) bool {
		return results[i].Popularity > results[j].Popularity
	})
	for _, r := range results {
		if len(res.Created) >= remaining {
			break
		}
		if !hotEligible(r, minRating, minVotes, now) {
			res.Skipped++
			continue
		}
		// Seen ledger + any existing subscription (any status,
		// any season of this series already followed counts as
		// the user's call — never auto-add a second season row
		// for a show he already manages manually... except a
		// newer season than the followed one is exactly追更;
		// the season check below handles that after Details).
		var seen bool
		_ = e.pool.QueryRow(ctx, `
SELECT EXISTS(SELECT 1 FROM hot_auto_subscribe_seen
  WHERE tmdb_id=$1 AND media_type='tv')`, r.ID).Scan(&seen)
		if seen {
			res.Skipped++
			continue
		}
		meta, err := client.Details(ctx, MediaTV, r.ID)
		if err != nil {
			res.Skipped++
			continue
		}
		season, total, aired, ok := pickHotSeason(meta, now)
		if !ok {
			res.Skipped++
			continue
		}
		// Existing row for this exact season (paused/done
		// included): the user already decided; record seen and
		// never resurrect.
		var exists bool
		_ = e.pool.QueryRow(ctx, `
SELECT EXISTS(SELECT 1 FROM subscriptions
  WHERE tmdb_id=$1 AND media_type='tv' AND season=$2)`,
			r.ID, season).Scan(&exists)
		if exists {
			e.markHotSeen(ctx, r.ID, season, r.TitleText(), "already_subscribed")
			res.Skipped++
			continue
		}
		// Library reconciliation: ended + already complete in
		// library -> nothing to chase.
		var have []int
		if e.opts.LibraryEpisodes != nil {
			have, _ = e.opts.LibraryEpisodes(ctx, r.ID, season)
		}
		ended := meta.Status == "Ended" || meta.Status == "Canceled"
		if ended && len(MissingEpisodes(Subscription{
			MediaType: MediaTV, Season: season, TotalEpisodes: total,
		}, have)) == 0 {
			e.markHotSeen(ctx, r.ID, season, r.TitleText(), "in_library_complete")
			res.Skipped++
			continue
		}
		e.cacheTVTotals(ctx, r.ID, meta)
		next := now.Add(time.Duration(len(res.Created)) * 30 * time.Minute)
		sub, err := e.Create(ctx, Subscription{
			Title: r.TitleText(), TmdbID: r.ID, MediaType: MediaTV,
			Year: r.Year(), Season: season, TotalEpisodes: total,
			Status: StatusFollowing, Origin: "hot", NextCheckAt: &next,
		})
		if err != nil {
			slog.Default().Warn("subs: 热播自动订阅创建失败",
				"title", r.TitleText(), "tmdb", r.ID, "err", err)
			res.Skipped++
			continue
		}
		e.markHotSeen(ctx, r.ID, season, r.TitleText(), "subscribed")
		_ = aired
		res.Created = append(res.Created,
			fmt.Sprintf("%s S%d（库内已有%d集，只追缺集）", sub.Title, season, len(have)))
	}
	if len(res.Created) > 0 {
		slog.Default().Info("subs: 热播自动订阅",
			"created", len(res.Created), "titles", strings.Join(res.Created, "、"))
	}
	return res, nil
}

func (e *Engine) markHotSeen(ctx context.Context, tmdbID int64, season int, title, action string) {
	_, _ = e.pool.Exec(ctx, `
INSERT INTO hot_auto_subscribe_seen(tmdb_id, media_type, season, title, action)
VALUES($1,'tv',$2,$3,$4) ON CONFLICT DO NOTHING`,
		tmdbID, season, title, action)
}

// LibraryAutoFollow backfills follow subscriptions for library
// shows: eligible missing seasons first (only missing episodes
// are chased), then returning shows caught up to their latest
// season (parked for future episodes). Daily cap default 20,
// staggered by the gaps queue.
func (e *Engine) LibraryAutoFollow(ctx context.Context) (AutoFollowResult, error) {
	var res AutoFollowResult
	if !e.settingBool(ctx, "library_auto_follow_enabled", true) {
		return res, nil
	}
	dailyMax := e.settingInt(ctx, "library_auto_follow_daily_max", 20)
	if dailyMax <= 0 {
		return res, nil
	}
	remaining := dailyMax - e.createdToday(ctx, "library")
	if remaining <= 0 {
		return res, nil
	}
	created, rows, err := e.SubscribeGapsOpts(ctx, SubscribeGapOptions{
		Limit: remaining, Origin: "library",
		// Spread first checks 5 per 3h so a 20-show backfill
		// day does not exhaust the 聚影 search window at once.
		BatchPerWindow: 5, Window: 3 * time.Hour,
	})
	if err != nil {
		return res, err
	}
	for _, r := range rows {
		res.Created = append(res.Created, fmt.Sprintf(
			"%s S%d（已有%d/%d集，只追缺%d集）",
			r.Title, r.Season, r.HaveCount, r.Total, r.MissingCount))
	}
	remaining -= created
	if remaining <= 0 {
		return res, nil
	}
	// Returning shows caught up: follow the latest season so
	// future episodes are chased automatically (parkReturning
	// keeps the subscription following on a long recheck).
	parked, err := e.followReturningCaughtUp(ctx, remaining)
	if err != nil {
		slog.Default().Warn("subs: 库内未完结剧补建追更失败", "err", err)
		return res, nil
	}
	res.Created = append(res.Created, parked...)
	return res, nil
}

func (e *Engine) followReturningCaughtUp(ctx context.Context, limit int) ([]string, error) {
	rows, err := e.pool.Query(ctx, `
SELECT t.tmdb_id, t.title, t.seasons,
       COALESCE((SELECT max(year) FROM items
                 WHERE type='series' AND tmdb_id=t.tmdb_id), 0)
FROM tmdb_tv_totals t
WHERE t.status IN ('Returning Series','In Production')
  AND EXISTS (SELECT 1 FROM items
              WHERE type='series' AND tmdb_id=t.tmdb_id
                AND missing_rounds=0)
ORDER BY t.title`)
	if err != nil {
		return nil, err
	}
	type cand struct {
		id     int64
		title  string
		season int
		total  int
		year   int
	}
	var cands []cand
	for rows.Next() {
		var id int64
		var title string
		var raw []byte
		var year int
		if err := rows.Scan(&id, &title, &raw, &year); err != nil {
			rows.Close()
			return nil, err
		}
		var seasons map[string]int
		if json.Unmarshal(raw, &seasons) != nil {
			continue
		}
		season, total := 0, 0
		for k, v := range seasons {
			sn, err := strconv.Atoi(k)
			if err == nil && sn > season && v > 0 {
				season, total = sn, v
			}
		}
		if season > 0 {
			cands = append(cands, cand{id, title, season, total, year})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []string
	now := e.now()
	for _, c := range cands {
		if len(out) >= limit {
			break
		}
		var exists bool
		_ = e.pool.QueryRow(ctx, `
SELECT EXISTS(SELECT 1 FROM subscriptions
  WHERE tmdb_id=$1 AND media_type='tv' AND season=$2)`,
			c.id, c.season).Scan(&exists)
		if exists {
			continue
		}
		var have []int
		if e.opts.LibraryEpisodes != nil {
			have, _ = e.opts.LibraryEpisodes(ctx, c.id, c.season)
		}
		if len(have) == 0 {
			continue // latest season not in library at all: gaps path owns it
		}
		missing := MissingEpisodes(Subscription{
			MediaType: MediaTV, Season: c.season, TotalEpisodes: c.total,
		}, have)
		if len(missing) > 0 && (c.total-len(missing))*2 < c.total {
			continue // low coverage: not trustworthy
		}
		next := now.Add(time.Duration(len(out)) * 30 * time.Minute)
		sub, err := e.Create(ctx, Subscription{
			Title: c.title, TmdbID: c.id, MediaType: MediaTV,
			Year: c.year, Season: c.season, TotalEpisodes: c.total,
			Status: StatusFollowing, Origin: "library", NextCheckAt: &next,
		})
		if err != nil {
			continue
		}
		out = append(out, fmt.Sprintf("%s S%d（未完结，已有%d集，只追后续）",
			sub.Title, c.season, len(have)))
	}
	return out, nil
}
