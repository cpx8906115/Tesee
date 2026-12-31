package subs

import (
	"context"
	"strings"
	"time"
)

// Airing-aware judgement (2026-12-27 追更 A/B): TMDB total is
// the planned season size, not the aired count. Missing,
// inflight and failure judgement must cap at aired episodes
// (next_episode_no-1 in the followed season); unaired episodes
// are neither missing nor failures.

func (e *Engine) loadAiring(ctx context.Context, sub *Subscription) {
	if sub.MediaType != MediaTV || sub.TmdbID <= 0 {
		return
	}
	var status, airDate string
	var seasonNo, episodeNo int
	if err := e.pool.QueryRow(ctx, `
SELECT status, next_air_date, next_season_no, next_episode_no
FROM tmdb_tv_totals WHERE tmdb_id=$1`, sub.TmdbID).
		Scan(&status, &airDate, &seasonNo, &episodeNo); err != nil {
		return
	}
	sub.NextAirDate, sub.NextSeasonNo, sub.NextEpisodeNo = airDate, seasonNo, episodeNo
	switch {
	case seasonNo > 0 && sub.Season > 0 && seasonNo < sub.Season:
		sub.AiredEpisodes = 0 // followed season has not started
		// Explicit zero is ambiguous with unknown; use -1 sentinel
		// internally via NextSeasonNo check in airedCap.
	case seasonNo == sub.Season && episodeNo > 0:
		sub.AiredEpisodes = episodeNo - 1
		// Stale cache: the announced air date already passed,
		// so that episode has aired even if TMDB has not yet
		// rolled next_episode forward.
		if airDate != "" && airDate <= e.now().In(e.location()).Format("2006-01-02") {
			sub.AiredEpisodes = episodeNo
		}
	case seasonNo > sub.Season:
		// Followed season fully aired.
		sub.AiredEpisodes = sub.TotalEpisodes
	case airDate == "" && (status == "Ended" || status == "Canceled"):
		sub.AiredEpisodes = sub.TotalEpisodes
	}
}

// airedCap returns the highest episode that has aired in the
// followed season, or -1 when unknown. A future season means
// cap 0 (nothing aired yet).
func airedCap(sub Subscription) int {
	if sub.MediaType != MediaTV {
		return -1
	}
	if sub.NextSeasonNo > 0 && sub.Season > 0 && sub.NextSeasonNo < sub.Season {
		return 0
	}
	if sub.AiredEpisodes > 0 {
		return sub.AiredEpisodes
	}
	if sub.NextSeasonNo == sub.Season && sub.NextEpisodeNo == 1 {
		return 0
	}
	if sub.NextSeasonNo > sub.Season && sub.TotalEpisodes > 0 {
		return sub.TotalEpisodes
	}
	return -1
}

// capMissingToAired filters missing to aired episodes. When
// total is unknown (missing=nil) but aired is known, it
// materializes the concrete aired missing list.
func capMissingToAired(sub Subscription, have, missing []int) []int {
	capEp := airedCap(sub)
	if capEp < 0 {
		return missing
	}
	lo := sub.EpisodeFrom
	if lo <= 0 {
		lo = 1
	}
	hi := capEp
	if sub.EpisodeTo > 0 && sub.EpisodeTo < hi {
		hi = sub.EpisodeTo
	}
	if missing == nil {
		present := map[int]bool{}
		for _, ep := range have {
			present[ep] = true
		}
		out := []int{}
		for ep := lo; ep <= hi; ep++ {
			if !present[ep] {
				out = append(out, ep)
			}
		}
		return out
	}
	out := []int{}
	for _, ep := range missing {
		if ep >= lo && ep <= hi {
			out = append(out, ep)
		}
	}
	return out
}

// hasUnairedTail reports whether planned episodes beyond the
// aired cap remain in the followed range.
func hasUnairedTail(sub Subscription) bool {
	capEp := airedCap(sub)
	if capEp < 0 {
		return false
	}
	hi := sub.EpisodeTo
	if hi <= 0 {
		hi = sub.TotalEpisodes
	}
	return hi > capEp
}

// airCheckpoints are the B1 release-window check points
// around the air date (TMDB gives a date, no time: midnight
// local is the anchor, -12h pre-search covers early drops).
func airCheckpoints(air time.Time) []time.Time {
	return []time.Time{
		air.Add(-12 * time.Hour),
		air.Add(30 * time.Minute),
		air.Add(2 * time.Hour),
		air.Add(4 * time.Hour),
		air.Add(8 * time.Hour),
	}
}

// scheduleNextCheck applies B1/B3 to a proposed next check:
// release-window checkpoints, hourly cap inside the window
// (air date -12h .. +24h) while episodes are missing, and
// alignment to source/candidate cooldown expiry so a retry
// never fires into a known cooldown.
func (e *Engine) scheduleNextCheck(ctx context.Context, sub Subscription, proposed time.Time, missing []int) time.Time {
	now := e.now()
	next := proposed
	if sub.MediaType == MediaTV && sub.NextAirDate != "" &&
		(sub.NextSeasonNo == 0 || sub.NextSeasonNo == sub.Season) {
		if air, err := time.ParseInLocation("2006-01-02", sub.NextAirDate, now.Location()); err == nil {
			for _, cp := range airCheckpoints(air) {
				if cp.After(now.Add(5 * time.Minute)) {
					if next.After(cp) {
						next = cp
					}
					break
				}
			}
			// Inside the release window with aired missing
			// episodes: never sleep more than an hour.
			if len(missing) > 0 && !now.Before(air.Add(-12*time.Hour)) &&
				now.Before(air.Add(24*time.Hour)) {
				if capAt := now.Add(time.Hour); next.After(capAt) {
					next = capAt
				}
			}
		}
	}
	if next.Before(now.Add(5 * time.Minute)) {
		next = now.Add(5 * time.Minute)
	}
	return next
}

func (e *Engine) cooldownAlignUntil(ctx context.Context, sub Subscription) time.Time {
	var latest time.Time
	now := e.now()
	if e.settings != nil {
		for _, source := range []string{"hdhaven", "jying"} {
			v, _ := e.settings.Get(ctx, sourceCooldownKey(source), "")
			parts := strings.SplitN(v, "|", 3)
			if len(parts) < 1 {
				continue
			}
			if until, err := time.Parse(time.RFC3339, parts[0]); err == nil &&
				until.After(now) && until.After(latest) {
				latest = until
			}
		}
	}
	var candUntil *time.Time
	if err := e.pool.QueryRow(ctx, `
SELECT MIN(cooldown_until) FROM sub_candidates
WHERE sub_id=$1 AND status='pending' AND cooldown_until > $2`,
		sub.ID, now).Scan(&candUntil); err == nil && candUntil != nil &&
		candUntil.After(latest) {
		// Only align to candidate cooldown when it is the
		// earliest unblock; MIN is exactly that.
		if latest.IsZero() || candUntil.Before(latest) {
			latest = *candUntil
		}
	}
	return latest
}

// alignToCooldown (B3) moves a failure/waiting retry that
// would fire inside a known source/candidate cooldown to the
// cooldown expiry (+1m), instead of burning a check (and a
// fail streak) against a source that cannot answer.
func (e *Engine) alignToCooldown(ctx context.Context, sub Subscription, next time.Time) time.Time {
	if until := e.cooldownAlignUntil(ctx, sub); !until.IsZero() {
		if aligned := until.Add(time.Minute); next.Before(aligned) {
			return aligned
		}
	}
	return next
}
