package subs

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"time"

	"github.com/cpx8906115/Tesee/core/tmdb"
)

// Subscription calendar (P0 A3): real air events from the
// per-episode TMDB airdate cache (tmdb_episode_airdates, schema
// v55), distinguished from check events (next_check_at) and
// done events — the old calendar faked air dates from the next
// check time. The cache fills from the following-totals refresh
// and at subscribe time; a subscription whose season was never
// cached still gets its v1 next-episode air event from
// tmdb_tv_totals, so the calendar is never emptier than before.

// CalendarEvent is one dated calendar entry. Kind:
// air （播出） | check （下次检查） | done （已完成）.
type CalendarEvent struct {
	Date          string `json:"date"` // YYYY-MM-DD local
	Kind          string `json:"kind"`
	KindLabel     string `json:"kind_label"`
	SubID         int64  `json:"sub_id"`
	Title         string `json:"title"`
	MediaType     string `json:"media_type"`
	Season        int    `json:"season,omitempty"`
	Episode       int    `json:"episode,omitempty"`
	EpisodeName   string `json:"episode_name,omitempty"`
	Poster        string `json:"poster,omitempty"`
	Status        string `json:"status"`
	MissingCount  int    `json:"missing_count,omitempty"`
	NextSeasonNo  int    `json:"next_season_no,omitempty"`
	NextEpisodeNo int    `json:"next_episode_no,omitempty"`
	NextAirDate   string `json:"next_air_date,omitempty"`
	Detail        string `json:"detail,omitempty"`
}

var calendarKindLabels = map[string]string{
	"air": "播出", "check": "下次检查", "done": "已完成",
}

// cacheEpisodeAirdates fetches one season's per-episode
// airdates from TMDB into tmdb_episode_airdates. Best effort:
// a failure leaves the previous cache (and the v1 next-episode
// fallback) in place.
func (e *Engine) cacheEpisodeAirdates(ctx context.Context,
	client *tmdb.Client, tmdbID int64, season int) {
	if client == nil || tmdbID <= 0 || season <= 0 {
		return
	}
	eps, err := client.SeasonEpisodes(ctx, tmdbID, season)
	if err != nil {
		slog.Default().Debug("subs: 缓存逐集播出日失败",
			"tmdb", tmdbID, "season", season, "err", err)
		return
	}
	for _, ep := range eps {
		if ep.EpisodeNumber <= 0 {
			continue
		}
		_, _ = e.pool.Exec(ctx, `
INSERT INTO tmdb_episode_airdates(tmdb_id,season,episode,air_date,name,fetched_at)
VALUES($1,$2,$3,$4,$5,now())
ON CONFLICT(tmdb_id,season,episode) DO UPDATE SET
  air_date=EXCLUDED.air_date,name=EXCLUDED.name,fetched_at=now()`,
			tmdbID, season, ep.EpisodeNumber, ep.AirDate, ep.Name)
	}
}

// cacheAirdatesForSeries caches the followed season(s) plus the
// next-air season for one series (bounded: at most 3 seasons).
func (e *Engine) cacheAirdatesForSeries(ctx context.Context,
	client *tmdb.Client, tmdbID int64, nextSeason int) {
	seasons := map[int]bool{}
	if nextSeason > 0 {
		seasons[nextSeason] = true
	}
	rows, err := e.pool.Query(ctx, `
SELECT DISTINCT season FROM subscriptions
WHERE tmdb_id=$1 AND media_type='tv' AND season>0 LIMIT 3`, tmdbID)
	if err == nil {
		for rows.Next() {
			var s int
			if rows.Scan(&s) == nil && s > 0 {
				seasons[s] = true
			}
		}
		rows.Close()
	}
	for s := range seasons {
		e.cacheEpisodeAirdates(ctx, client, tmdbID, s)
	}
}

// Calendar returns events in [from,to] (YYYY-MM-DD, local).
// Empty bounds default to -7d..+45d around today.
func (e *Engine) Calendar(ctx context.Context, from, to string) ([]CalendarEvent, error) {
	loc := e.location()
	today := e.now().In(loc)
	if from == "" {
		from = today.AddDate(0, 0, -7).Format("2006-01-02")
	}
	if to == "" {
		to = today.AddDate(0, 0, 45).Format("2006-01-02")
	}
	if _, err := time.ParseInLocation("2006-01-02", from, loc); err != nil {
		return nil, fmt.Errorf("%w: from 日期不对（YYYY-MM-DD）", ErrInvalid)
	}
	if _, err := time.ParseInLocation("2006-01-02", to, loc); err != nil {
		return nil, fmt.Errorf("%w: to 日期不对（YYYY-MM-DD）", ErrInvalid)
	}
	if to < from {
		return nil, fmt.Errorf("%w: to 不能早于 from", ErrInvalid)
	}

	// Subscriptions with airing snapshot + missing count +
	// poster, one query.
	type subRow struct {
		sub     Subscription
		poster  string
		missing int
	}
	var subs []subRow
	byID := map[int64]*subRow{}
	rows, err := e.pool.Query(ctx, `
SELECT s.id,s.title,s.tmdb_id,s.media_type,s.season,s.status,
  s.next_check_at,s.updated_at,s.last_outcome_code,s.last_outcome_detail,
  COALESCE(t.next_air_date,''),COALESCE(t.next_season_no,0),
  COALESCE(t.next_episode_no,0),
  COALESCE((SELECT count(*) FROM sub_episodes se
    WHERE se.sub_id=s.id AND se.state='missing'),0),
  COALESCE((SELECT i.poster_path FROM items i
    WHERE i.tmdb_id=s.tmdb_id AND i.poster_path<>''
      AND i.missing_rounds=0
      AND i.type=CASE WHEN s.media_type='movie' THEN 'movie' ELSE 'series' END
    ORDER BY i.id LIMIT 1),'')
FROM subscriptions s
LEFT JOIN tmdb_tv_totals t ON t.tmdb_id=s.tmdb_id AND s.media_type='tv'`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r subRow
		var posterPath string
		if err := rows.Scan(&r.sub.ID, &r.sub.Title, &r.sub.TmdbID,
			&r.sub.MediaType, &r.sub.Season, &r.sub.Status,
			&r.sub.NextCheckAt, &r.sub.UpdatedAt,
			&r.sub.LastOutcomeCode, &r.sub.LastOutcomeDetail,
			&r.sub.NextAirDate, &r.sub.NextSeasonNo, &r.sub.NextEpisodeNo,
			&r.missing, &posterPath); err != nil {
			rows.Close()
			return nil, err
		}
		if posterPath != "" {
			r.poster = "/api/subs/hot/poster?w=342&path=" + url.QueryEscape(posterPath)
		}
		subs = append(subs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range subs {
		byID[subs[i].sub.ID] = &subs[i]
	}

	var events []CalendarEvent
	add := func(r *subRow, date, kind string, season, episode int,
		epName, detail string) {
		if date < from || date > to {
			return
		}
		events = append(events, CalendarEvent{
			Date: date, Kind: kind, KindLabel: calendarKindLabels[kind],
			SubID: r.sub.ID, Title: r.sub.Title,
			MediaType: r.sub.MediaType, Season: season, Episode: episode,
			EpisodeName: epName, Poster: r.poster, Status: r.sub.Status,
			MissingCount:  r.missing,
			NextSeasonNo:  r.sub.NextSeasonNo,
			NextEpisodeNo: r.sub.NextEpisodeNo,
			NextAirDate:   r.sub.NextAirDate,
			Detail:        detail,
		})
	}

	// Air events from the per-episode cache: followed season
	// and the next one (a new season premiere matters before
	// the user subscribes it).
	airSeen := map[string]bool{}
	rows, err = e.pool.Query(ctx, `
SELECT s.id,a.season,a.episode,a.air_date,a.name
FROM tmdb_episode_airdates a
JOIN subscriptions s ON s.tmdb_id=a.tmdb_id AND s.media_type='tv'
  AND a.season IN (s.season, s.season+1)
WHERE a.air_date BETWEEN $1 AND $2
ORDER BY a.air_date,a.season,a.episode`, from, to)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var subID int64
		var season, episode int
		var date, name string
		if err := rows.Scan(&subID, &season, &episode, &date, &name); err != nil {
			rows.Close()
			return nil, err
		}
		r := byID[subID]
		if r == nil {
			continue
		}
		airSeen[fmt.Sprintf("%d/%d/%d", subID, season, episode)] = true
		add(r, date, "air", season, episode, name,
			fmt.Sprintf("S%dE%d 播出", season, episode))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for i := range subs {
		r := &subs[i]
		// v1 fallback: next-episode air event when the cache
		// has no row for it yet.
		if r.sub.MediaType == MediaTV && r.sub.NextAirDate != "" &&
			r.sub.NextSeasonNo > 0 && r.sub.NextEpisodeNo > 0 &&
			!airSeen[fmt.Sprintf("%d/%d/%d", r.sub.ID,
				r.sub.NextSeasonNo, r.sub.NextEpisodeNo)] {
			add(r, r.sub.NextAirDate, "air",
				r.sub.NextSeasonNo, r.sub.NextEpisodeNo, "",
				fmt.Sprintf("S%dE%d 播出（TMDB 下一集）",
					r.sub.NextSeasonNo, r.sub.NextEpisodeNo))
		}
		switch r.sub.Status {
		case StatusFollowing:
			if r.sub.NextCheckAt != nil {
				detail := "下次检查 " +
					r.sub.NextCheckAt.In(loc).Format("01-02 15:04")
				if r.sub.LastOutcomeDetail != "" {
					detail += " · " + r.sub.LastOutcomeDetail
				}
				add(r, r.sub.NextCheckAt.In(loc).Format("2006-01-02"),
					"check", r.sub.Season, 0, "", detail)
			}
		case StatusDone:
			add(r, r.sub.UpdatedAt.In(loc).Format("2006-01-02"),
				"done", r.sub.Season, 0, "", "已完成入库")
		}
	}
	sort.Slice(events, func(i, j int) bool {
		if events[i].Date != events[j].Date {
			return events[i].Date < events[j].Date
		}
		if events[i].Kind != events[j].Kind {
			return events[i].Kind < events[j].Kind
		}
		if events[i].Title != events[j].Title {
			return events[i].Title < events[j].Title
		}
		return events[i].Episode < events[j].Episode
	})
	if events == nil {
		events = []CalendarEvent{}
	}
	return events, nil
}
