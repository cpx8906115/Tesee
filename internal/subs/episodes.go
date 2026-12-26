package subs

import (
	"context"
	"sort"
	"time"
)

// Episode-level state machine (2026-12-26 缺集中心改造): the
// subscription's unit of progress is the episode, not the
// candidate pack. A candidate hand-off marks only the episodes
// it covers inflight; it can never block offers for other
// episodes. sub_episodes (schema v47) persists the state so
// the wall can show per-episode progress/reasons and inflight
// episodes recycle individually after inflightTimeout.
const (
	EpisodeMissing   = "missing"
	EpisodeInflight  = "inflight"
	EpisodeHave      = "have"
	EpisodeAbandoned = "abandoned"
)

// inflightTimeout: an accepted candidate that has not landed
// its episodes within this window is recycled (candidate back
// to pending + cooldown + fail count; 3 fails blacklist it).
const inflightTimeout = 6 * time.Hour

type EpisodeState struct {
	Episode     int        `json:"episode"`
	State       string     `json:"state"`
	Source      string     `json:"source,omitempty"`
	CandidateID int64      `json:"candidate_id,omitempty"`
	Deadline    *time.Time `json:"deadline,omitempty"`
	Reason      string     `json:"reason,omitempty"`
}

type EpisodeSummary struct {
	Missing   int `json:"missing"`
	Inflight  int `json:"inflight"`
	Have      int `json:"have"`
	Abandoned int `json:"abandoned"`
	Total     int `json:"total"`
}

// episodeUniverse bounds the followed episode range. Unknown
// totals roll forward: hi is the max of the followed bound,
// in-library episodes and ranged candidate coverage, never
// below lo (完美世界 S3 from E289 with no total -> [289,289]
// until a candidate or the library proves a later episode).
func episodeUniverse(sub Subscription, have []int, cands []Candidate) (lo, hi int) {
	lo = sub.EpisodeFrom
	if lo <= 0 {
		lo = 1
	}
	hi = sub.EpisodeTo
	if hi <= 0 {
		hi = sub.TotalEpisodes
	}
	if sub.MediaType == MediaMovie {
		return 1, 1
	}
	if hi <= 0 {
		hi = lo
		for _, ep := range have {
			if ep > hi {
				hi = ep
			}
		}
		for _, c := range cands {
			if c.Vetoed || c.Blacklisted {
				continue
			}
			if c.EpisodeTo > hi && c.EpisodeTo >= lo &&
				(c.EpisodeFrom <= 0 || c.EpisodeTo >= lo) {
				// Only candidates reaching into the followed
				// range extend the universe; a pack entirely
				// before lo (E1-E288 for an E289 follow) does not.
				if c.EpisodeFrom > 0 && c.EpisodeFrom <= c.EpisodeTo {
					hi = c.EpisodeTo
				}
			}
		}
	}
	if hi < lo {
		hi = lo
	}
	if hi-lo > 2000 {
		hi = lo + 2000
	}
	return lo, hi
}

// buildEpisodeStates is the pure state judgement: have >
// inflight (accepted coverage; a range0 pack marks every
// missing episode inflight but, per pickOfferable, never
// blocks ranged offers) > missing with a stuck reason.
func buildEpisodeStates(sub Subscription, have, missing []int, cands []Candidate, now time.Time) []EpisodeState {
	lo, hi := episodeUniverse(sub, have, cands)
	present := map[int]bool{}
	for _, ep := range have {
		if ep > 0 {
			present[ep] = true
		}
	}
	if sub.MediaType == MediaMovie {
		st := EpisodeMissing
		reason := "无候选"
		if len(present) > 0 {
			st, reason = EpisodeHave, ""
		}
		return []EpisodeState{{Episode: 1, State: st, Reason: reason}}
	}
	// missing==nil (unknown total): every non-have episode in
	// the universe counts as missing for state purposes.
	missSet := map[int]bool{}
	if missing == nil {
		for ep := lo; ep <= hi; ep++ {
			if !present[ep] {
				missSet[ep] = true
			}
		}
	} else {
		for _, ep := range missing {
			missSet[ep] = true
		}
	}
	type cover struct {
		cand     Candidate
		deadline time.Time
	}
	inflight := map[int]cover{}
	var pack *Candidate // accepted range0 whole pack
	for i := range cands {
		c := cands[i]
		if c.Status != CandidateAccepted {
			continue
		}
		if c.EpisodeFrom <= 0 {
			if pack == nil {
				cc := c
				pack = &cc
			}
			continue
		}
		for ep := c.EpisodeFrom; ep <= c.EpisodeTo; ep++ {
			if ep >= lo && ep <= hi && missSet[ep] {
				inflight[ep] = cover{c, c.UpdatedAt.Add(inflightTimeout)}
			}
		}
	}
	// Pending coverage for stuck reasons.
	paidCover := map[int]bool{}
	anyCover := map[int]bool{}
	packPending := false
	for _, c := range cands {
		if c.Status != CandidatePending || c.Vetoed || c.Blacklisted {
			continue
		}
		if c.EpisodeFrom <= 0 {
			packPending = true
			continue
		}
		for ep := c.EpisodeFrom; ep <= c.EpisodeTo; ep++ {
			if missSet[ep] {
				anyCover[ep] = true
				if c.Points > 0 {
					paidCover[ep] = true
				}
			}
		}
	}
	out := make([]EpisodeState, 0, hi-lo+1)
	for ep := lo; ep <= hi; ep++ {
		es := EpisodeState{Episode: ep}
		switch {
		case present[ep] && !missSet[ep]:
			es.State = EpisodeHave
		case inflight[ep].cand.ID != 0:
			cv := inflight[ep]
			es.State = EpisodeInflight
			es.Source = cv.cand.Source
			es.CandidateID = cv.cand.ID
			dl := cv.deadline
			es.Deadline = &dl
			if now.After(dl) {
				es.Reason = "在途超时"
			}
		case pack != nil && missSet[ep]:
			es.State = EpisodeInflight
			es.Source = pack.Source
			es.CandidateID = pack.ID
			dl := pack.UpdatedAt.Add(inflightTimeout)
			es.Deadline = &dl
			if now.After(dl) {
				es.Reason = "在途超时"
			} else {
				es.Reason = "整包在途"
			}
		case missSet[ep]:
			es.State = EpisodeMissing
			switch {
			case paidCover[ep] && !anyCoverFree(cands, ep):
				es.Reason = "付费待确认"
			case anyCover[ep] || packPending:
				es.Reason = "等待解锁"
			default:
				es.Reason = "无候选"
			}
		default:
			// Inside the universe, not have, not judged
			// missing (absolute numbering already complete
			// past this episode): count as have.
			es.State = EpisodeHave
		}
		out = append(out, es)
	}
	return out
}

func anyCoverFree(cands []Candidate, ep int) bool {
	for _, c := range cands {
		if c.Status == CandidatePending && !c.Vetoed && !c.Blacklisted &&
			c.Points == 0 && c.EpisodeFrom > 0 &&
			ep >= c.EpisodeFrom && ep <= c.EpisodeTo {
			return true
		}
	}
	return false
}

func summarizeEpisodes(states []EpisodeState) EpisodeSummary {
	var s EpisodeSummary
	for _, es := range states {
		s.Total++
		switch es.State {
		case EpisodeMissing:
			s.Missing++
		case EpisodeInflight:
			s.Inflight++
		case EpisodeHave:
			s.Have++
		case EpisodeAbandoned:
			s.Abandoned++
		}
	}
	return s
}

// syncEpisodeStates persists the judged states (best effort:
// a sync failure never blocks the check round). Rows outside
// the current universe become abandoned, never deleted, so a
// range change keeps its history.
func (e *Engine) syncEpisodeStates(ctx context.Context, sub Subscription, have, missing []int) []EpisodeState {
	cands, err := e.ListCandidates(ctx, sub.ID, true)
	if err != nil {
		return nil
	}
	states := buildEpisodeStates(sub, have, missing, cands, e.now())
	if len(states) == 0 {
		return states
	}
	lo, hi := states[0].Episode, states[len(states)-1].Episode
	_, _ = e.pool.Exec(ctx, `
UPDATE sub_episodes SET state='abandoned', updated_at=now()
WHERE sub_id=$1 AND (episode<$2 OR episode>$3) AND state<>'abandoned'`,
		sub.ID, lo, hi)
	for _, es := range states {
		var candID any
		if es.CandidateID > 0 {
			candID = es.CandidateID
		}
		var deadline any
		if es.Deadline != nil {
			deadline = *es.Deadline
		}
		_, _ = e.pool.Exec(ctx, `
INSERT INTO sub_episodes(sub_id, episode, state, source, candidate_id, deadline, reason, updated_at)
VALUES($1,$2,$3,$4,$5,$6,$7,now())
ON CONFLICT(sub_id, episode) DO UPDATE SET
  state=EXCLUDED.state, source=EXCLUDED.source,
  candidate_id=EXCLUDED.candidate_id, deadline=EXCLUDED.deadline,
  reason=EXCLUDED.reason, updated_at=now()`,
			sub.ID, es.Episode, es.State, es.Source, candID, deadline, es.Reason)
	}
	return states
}

// episodeStatesForWall bulk-loads persisted states for the
// wall (one query for all subscriptions). Missing/inflight
// episodes come first in the per-sub list; have episodes are
// counted in the summary but truncated in the list so a
// 288-episode series does not ship 288 rows to the phone.
func (e *Engine) episodeStatesForWall(ctx context.Context, subIDs []int64) (map[int64][]EpisodeState, map[int64]EpisodeSummary, map[int64]*time.Time) {
	lists := map[int64][]EpisodeState{}
	sums := map[int64]EpisodeSummary{}
	next := map[int64]*time.Time{}
	if len(subIDs) == 0 {
		return lists, sums, next
	}
	rows, err := e.pool.Query(ctx, `
SELECT sub_id, episode, state, source, candidate_id, deadline, reason
FROM sub_episodes WHERE sub_id = ANY($1)
ORDER BY sub_id, episode`, subIDs)
	if err != nil {
		return lists, sums, next
	}
	defer rows.Close()
	for rows.Next() {
		var subID int64
		var es EpisodeState
		var candID *int64
		if err := rows.Scan(&subID, &es.Episode, &es.State, &es.Source,
			&candID, &es.Deadline, &es.Reason); err != nil {
			continue
		}
		if candID != nil {
			es.CandidateID = *candID
		}
		s := sums[subID]
		s.Total++
		switch es.State {
		case EpisodeMissing:
			s.Missing++
		case EpisodeInflight:
			s.Inflight++
		case EpisodeHave:
			s.Have++
		case EpisodeAbandoned:
			s.Abandoned++
		}
		sums[subID] = s
		if es.State == EpisodeInflight && es.Deadline != nil {
			if cur := next[subID]; cur == nil || es.Deadline.Before(*cur) {
				dl := *es.Deadline
				next[subID] = &dl
			}
		}
		if es.State != EpisodeHave && es.State != EpisodeAbandoned &&
			len(lists[subID]) < 60 {
			lists[subID] = append(lists[subID], es)
		}
	}
	for id := range lists {
		sort.Slice(lists[id], func(i, j int) bool {
			return lists[id][i].Episode < lists[id][j].Episode
		})
	}
	return lists, sums, next
}

// sourceHealthWeights derives per-source offer weights from
// candidate outcomes: sources whose packs land (done) weigh
// up, sources accumulating fails/blacklists weigh down.
// Bounded [0.7, 1.15] so health never overrides coverage.
func (e *Engine) sourceHealthWeights(ctx context.Context) map[string]float64 {
	rows, err := e.pool.Query(ctx, `
SELECT source,
  COUNT(*) FILTER (WHERE status='done'),
  COALESCE(SUM(fail_count),0),
  COUNT(*) FILTER (WHERE blacklisted)
FROM sub_candidates GROUP BY source`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := map[string]float64{}
	for rows.Next() {
		var src string
		var done, fails, black int
		if err := rows.Scan(&src, &done, &fails, &black); err != nil {
			continue
		}
		w := 1.0 + float64(done)*0.01 - float64(fails)*0.03 - float64(black)*0.05
		if w < 0.7 {
			w = 0.7
		}
		if w > 1.15 {
			w = 1.15
		}
		out[src] = w
	}
	return out
}

// coverageValue ranks a candidate by new missing episodes per
// point of cost. Range0 packs use a discounted expectation
// (half the missing count) — they may cover everything or
// nothing. Radar posts with an explicit range weigh highest
// (the link is already visible, no unlock search needed).
func coverageValue(c Candidate, newEps int, missingCount int, health map[string]float64) float64 {
	cov := float64(newEps)
	if c.EpisodeFrom <= 0 {
		cov = float64(missingCount) * 0.5
		if cov < 0.5 {
			cov = 0.5
		}
	}
	v := cov / float64(1+c.Points)
	if c.Source == "radar" && c.EpisodeFrom > 0 {
		v *= 1.5
	}
	if health != nil {
		if w, ok := health[c.Source]; ok {
			v *= w
		}
	}
	if c.FailCount > 0 {
		v /= float64(1 + c.FailCount)
	}
	return v
}

// capNextCheckByAirDate pulls the next check in to shortly
// after the next episode airs (TMDB next_episode_to_air,
// cached in tmdb_tv_totals): a waiting/backoff subscription
// must not sleep through a release. No cached date = no cap
// (never fabricated). Ended shows have no next date and are
// judged by the full missing set as before.
func (e *Engine) capNextCheckByAirDate(ctx context.Context, sub Subscription, proposed time.Time) time.Time {
	if sub.MediaType != MediaTV || sub.TmdbID <= 0 {
		return proposed
	}
	var airDate string
	var seasonNo int
	if err := e.pool.QueryRow(ctx,
		`SELECT next_air_date, next_season_no FROM tmdb_tv_totals WHERE tmdb_id=$1`,
		sub.TmdbID).Scan(&airDate, &seasonNo); err != nil || airDate == "" {
		return proposed
	}
	if seasonNo > 0 && sub.Season > 0 && seasonNo != sub.Season {
		return proposed
	}
	air, err := time.ParseInLocation("2006-01-02", airDate, e.now().Location())
	if err != nil {
		return proposed
	}
	// Pre-search one round ahead of the air date (air_date
	// has no time-of-day; half a day early plus the normal
	// check interval covers release day). If that moment
	// already passed, aim just after air instead; never
	// schedule in the past.
	target := air.Add(-12 * time.Hour)
	if target.Before(e.now().Add(15 * time.Minute)) {
		target = air.Add(30 * time.Minute)
	}
	if target.Before(e.now().Add(15 * time.Minute)) {
		return proposed
	}
	if proposed.After(target) {
		return target
	}
	return proposed
}
