package pt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/episodemark"
	"sort"
	"strconv"
	"strings"
	"time"
)

// PT subscriptions: missing episodes come from the injected
// MissingFunc (library accounting is the caller's), candidates are
// searched across enabled sites and chosen by greedy episode
// coverage — a whole-season pack covering many missing episodes
// wins first, free torrents get a score bonus within equal
// coverage, and a min-seeders floor filters dead torrents. State
// advance/backoff follows the subs口径 in simplified form: a round
// that finds candidates resets the streak and rechecks in 30min; a
// round with no candidates (or an error) grows fail_streak and
// backs off 30min·2^streak capped at 6h; no missing episodes means
// completed. Pushing is gated by the caller's enabled flag; with
// the gate off the round is a dry run that only reports picks.

// Episode patterns: PT variants in core/episodemark
// (1-4 digit episodes, distinct口径 preserved there).
var (
	epRangeRe    = episodemark.PTRange
	epSingleRe   = episodemark.PTSingle
	epOnlyRe     = episodemark.PTEpOnly
	seasonRe     = episodemark.PTSeason
	seasonCNRe   = episodemark.PTSeasonCN
	epCNRangeRe  = episodemark.PTCNRange
	epCNSingleRe = episodemark.PTCNSingle
	epTotalRe    = episodemark.PTTotal
	completeRe   = episodemark.PTComplete
)

// ParseEpisodes extracts (season, episodes, complete) from a
// torrent title. Simplified from Tesee's episode parser: SxxEyy
// ranges/singles, bare Eyy, 第N集 ranges/singles (Arabic numerals),
// 全N集/N集全/更新至N集， and whole-pack markers （全集/整季/Complete).
// A complete pack with no explicit episodes expands to 1..total
// when total > 0. Season 0 means the title does not say.
func ParseEpisodes(title string, total int) (season int, episodes []int, complete bool) {
	text := title
	if m := seasonCNRe.FindStringSubmatch(text); m != nil {
		season, _ = strconv.Atoi(m[1])
	} else if m := seasonRe.FindStringSubmatch(text); m != nil {
		season, _ = strconv.Atoi(m[1])
	}
	complete = completeRe.MatchString(text)
	set := map[int]bool{}
	addRange := func(a, b int) {
		if a > b {
			a, b = b, a
		}
		if b-a > 2000 {
			return
		}
		for e := a; e <= b; e++ {
			set[e] = true
		}
	}
	if m := epRangeRe.FindStringSubmatch(text); m != nil {
		season, _ = strconv.Atoi(m[1])
		a, _ := strconv.Atoi(m[2])
		b, _ := strconv.Atoi(m[3])
		addRange(a, b)
	} else if ms := epSingleRe.FindAllStringSubmatch(text, -1); len(ms) > 0 {
		season, _ = strconv.Atoi(ms[0][1])
		for _, m := range ms {
			e, _ := strconv.Atoi(m[2])
			set[e] = true
		}
	} else if m := epCNRangeRe.FindStringSubmatch(text); m != nil {
		a, _ := strconv.Atoi(m[1])
		b, _ := strconv.Atoi(m[2])
		addRange(a, b)
	} else if ms := epCNSingleRe.FindAllStringSubmatch(text, -1); len(ms) > 0 {
		for _, m := range ms {
			e, _ := strconv.Atoi(m[1])
			set[e] = true
		}
	} else if ms := epOnlyRe.FindAllStringSubmatch(text, -1); len(ms) > 0 {
		for _, m := range ms {
			e, _ := strconv.Atoi(m[1])
			set[e] = true
		}
	}
	if m := epTotalRe.FindStringSubmatch(text); m != nil {
		n := 0
		for _, g := range m[1:] {
			if g != "" {
				n, _ = strconv.Atoi(g)
			}
		}
		if n > 0 {
			complete = true
			if len(set) == 0 {
				addRange(1, n)
			}
		}
	}
	if complete && len(set) == 0 && total > 0 {
		addRange(1, total)
	}
	for e := range set {
		episodes = append(episodes, e)
	}
	sort.Ints(episodes)
	return season, episodes, complete
}

// ScoreCandidate ranks a candidate covering coveredCount new
// episodes: coverage dominates, free adds a bonus (Tesee: +25),
// seeders add a capped tail. Exported for UI display.
func ScoreCandidate(t Torrent, coveredCount int, freeFirst bool) float64 {
	score := float64(coveredCount) * 10
	if freeFirst && t.Free {
		score += 25
	}
	seeders := t.Seeders
	if seeders > 50 {
		seeders = 50
	}
	if seeders < 0 {
		seeders = 0
	}
	return score + float64(seeders)*0.2
}

// SelectOptions tunes SelectCandidates.
type SelectOptions struct {
	Season     int  // subscription season; mismatched titles are skipped (0 = any)
	Total      int  // total episodes, expands whole packs
	MinSeeders int  // seeders floor (0 = no floor)
	FreeFirst  bool // free bonus in scoring
	MaxPerRun  int  // pick cap (default 3)
}

// Selection is one greedily chosen torrent and the missing
// episodes it newly covers.
type Selection struct {
	Torrent  Torrent `json:"torrent"`
	Covered  []int   `json:"covered"`
	Complete bool    `json:"complete,omitempty"`
	Score    float64 `json:"score"`
}

// SelectCandidates greedily covers missing episodes: each round
// picks the candidate covering the most still-missing episodes
// (whole-season packs first), breaking ties by ScoreCandidate
// (free bonus, then seeders) and size. Candidates below the
// seeders floor, from another season, or covering nothing missing
// are filtered out. A missing set of {0} (movie) is covered by any
// candidate.
func SelectCandidates(cands []Torrent, missing []int, opts SelectOptions) []Selection {
	maxPerRun := opts.MaxPerRun
	if maxPerRun <= 0 {
		maxPerRun = 3
	}
	remaining := map[int]bool{}
	for _, e := range missing {
		remaining[e] = true
	}
	type cand struct {
		t        Torrent
		eps      map[int]bool
		complete bool
	}
	var pool []cand
	for _, t := range cands {
		if t.Seeders < opts.MinSeeders {
			continue
		}
		season, eps, complete := ParseEpisodes(t.Title+" "+t.Subtitle, opts.Total)
		if opts.Season > 0 && season > 0 && season != opts.Season {
			continue
		}
		set := map[int]bool{}
		for _, e := range eps {
			set[e] = true
		}
		if remaining[0] && len(remaining) == 1 {
			set[0] = true // movie: any candidate covers it
		}
		pool = append(pool, cand{t: t, eps: set, complete: complete})
	}
	var picks []Selection
	for len(remaining) > 0 && len(pool) > 0 && len(picks) < maxPerRun {
		bestIdx := -1
		var bestCovered []int
		bestScore := 0.0
		for i, c := range pool {
			var covered []int
			for e := range c.eps {
				if remaining[e] {
					covered = append(covered, e)
				}
			}
			if len(covered) == 0 {
				continue
			}
			sort.Ints(covered)
			score := ScoreCandidate(c.t, len(covered), opts.FreeFirst)
			better := bestIdx < 0 ||
				len(covered) > len(bestCovered) ||
				(len(covered) == len(bestCovered) && score > bestScore) ||
				(len(covered) == len(bestCovered) && score == bestScore &&
					c.t.SizeBytes > pool[bestIdx].t.SizeBytes)
			if better {
				bestIdx, bestCovered, bestScore = i, covered, score
			}
		}
		if bestIdx < 0 {
			break
		}
		best := pool[bestIdx]
		picks = append(picks, Selection{
			Torrent: best.t, Covered: bestCovered,
			Complete: best.complete, Score: bestScore,
		})
		for _, e := range bestCovered {
			delete(remaining, e)
		}
		pool = append(pool[:bestIdx], pool[bestIdx+1:]...)
	}
	if picks == nil {
		picks = []Selection{}
	}
	return picks
}

// Backoff is the recheck delay after streak consecutive fruitless
// rounds: 30min base, doubling, capped at 6h (subs口径).
func Backoff(streak int) time.Duration {
	const base = 30 * time.Minute
	const cap = 6 * time.Hour
	if streak <= 0 {
		return base
	}
	d := base << uint(streak)
	if d > cap || d <= 0 {
		return cap
	}
	return d
}

// CheckSubOptions tunes one subscription check round.
type CheckSubOptions struct {
	// Enabled is the caller-side write gate for pushing picks.
	Enabled bool
	// MinSeeders overrides the pt_min_seeders setting (default 1).
	MinSeeders int
	MaxPerRun  int
	// Interval is the recheck delay after a fruitful round
	// (default 30min).
	Interval time.Duration
	// Keyword overrides the search term (default sub title).
	Keyword string
}

// CheckSubResult is one subscription round's outcome.
type CheckSubResult struct {
	SubID       int64       `json:"sub_id"`
	Title       string      `json:"title"`
	Missing     []int       `json:"missing"`
	Picks       []Selection `json:"picks"`
	Pushed      int         `json:"pushed"`
	Already     int         `json:"already"`
	Failed      int         `json:"failed"`
	Done        bool        `json:"done"`
	DryRun      bool        `json:"dry_run,omitempty"` // gate off: picks reported, not pushed
	Errors      []string    `json:"errors,omitempty"`
	NextCheckAt *time.Time  `json:"next_check_at,omitempty"`
}

func (s *Service) minSeeders(ctx context.Context, override int) int {
	if override > 0 {
		return override
	}
	if s.Settings != nil {
		if v, _ := s.Settings.Get(ctx, KeyMinSeeders, ""); v != "" {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				return n
			}
		}
	}
	return 1
}

func (s *Service) freeFirst(ctx context.Context) bool {
	if s.Settings == nil {
		return true
	}
	v, _ := s.Settings.Get(ctx, KeyFreeFirst, "1")
	return boolx.Parse(v, true)
}

// CheckSub runs one subscription round: missing episodes via the
// injected callback → multi-site search → greedy selection → push
// (only when opts.Enabled) → persist status/next-check/streak.
// Search itself is read-only, so a gate-off round is a dry run.
func (s *Service) CheckSub(ctx context.Context, sub PTSub, opts CheckSubOptions) (CheckSubResult, error) {
	res := CheckSubResult{SubID: sub.ID, Title: sub.Title, Picks: []Selection{}}
	if !s.Enabled(ctx) {
		return res, ErrDisabled
	}
	if s.Missing == nil {
		return res, errors.New("pt: 缺集回调（Missing）未注入")
	}
	now := s.now()
	missing, err := s.Missing(ctx, sub)
	if err != nil {
		streak := sub.FailStreak + 1
		next := now.Add(Backoff(streak))
		_ = s.updateSubState(ctx, sub.ID, sub.Status, now, &next, streak)
		res.NextCheckAt = &next
		return res, fmt.Errorf("pt: 计算缺集失败: %w", err)
	}
	sort.Ints(missing)
	res.Missing = missing
	if len(missing) == 0 {
		res.Done = true
		if err := s.updateSubState(ctx, sub.ID, "completed", now, nil, 0); err != nil {
			return res, err
		}
		return res, nil
	}
	keyword := strings.TrimSpace(opts.Keyword)
	if keyword == "" {
		keyword = sub.Title
	}
	found, err := s.Search(ctx, keyword)
	if err != nil {
		streak := sub.FailStreak + 1
		next := now.Add(Backoff(streak))
		_ = s.updateSubState(ctx, sub.ID, "following", now, &next, streak)
		res.NextCheckAt = &next
		res.Errors = append(res.Errors, err.Error())
		return res, err
	}
	res.Picks = SelectCandidates(found, missing, SelectOptions{
		Season: sub.Season, Total: sub.TotalEpisodes,
		MinSeeders: s.minSeeders(ctx, opts.MinSeeders),
		FreeFirst:  s.freeFirst(ctx),
		MaxPerRun:  opts.MaxPerRun,
	})
	if len(res.Picks) == 0 {
		streak := sub.FailStreak + 1
		next := now.Add(Backoff(streak))
		if err := s.updateSubState(ctx, sub.ID, "following", now, &next, streak); err != nil {
			return res, err
		}
		res.NextCheckAt = &next
		return res, nil
	}
	if !opts.Enabled {
		res.DryRun = true
		next := now.Add(intervalOr(opts.Interval, 30*time.Minute))
		if err := s.updateSubState(ctx, sub.ID, "following", now, &next, 0); err != nil {
			return res, err
		}
		res.NextCheckAt = &next
		return res, nil
	}
	for i, pick := range res.Picks {
		if i > 0 {
			s.sleepInterval(ctx)
		}
		// Anti-duplicate ledger: a torrent already pushed (by an
		// earlier round or imported from Tesee) is never
		// re-downloaded/re-pushed. The per-torrent advisory lock
		// serializes concurrent rounds racing the same pick.
		release, already, lerr := s.ledgerClaim(ctx, pick.Torrent)
		if lerr != nil {
			res.Failed++
			res.Errors = append(res.Errors, lerr.Error())
			continue
		}
		if already {
			res.Already++
			release()
			continue
		}
		req := PushRequest{TorrentID: pick.Torrent.ID,
			DownloadURL: pick.Torrent.DownloadURL, Title: pick.Torrent.Title}
		if pick.Torrent.SiteID != 0 && s.Store != nil {
			if site, err := s.GetSite(ctx, pick.Torrent.SiteID); err == nil {
				req.Site = &site
			}
		}
		outcome, err := s.Push(ctx, true, req)
		s.ledgerRecord(ctx, sub, pick, outcome.Status, err)
		release()
		switch {
		case err != nil:
			res.Failed++
			res.Errors = append(res.Errors, err.Error())
		case outcome.Status == "already":
			res.Already++
		default:
			res.Pushed++
		}
	}
	if res.Pushed+res.Already == 0 && res.Failed > 0 {
		streak := sub.FailStreak + 1
		next := now.Add(Backoff(streak))
		_ = s.updateSubState(ctx, sub.ID, "following", now, &next, streak)
		res.NextCheckAt = &next
		return res, fmt.Errorf("pt: 推送全部失败：%s", strings.Join(res.Errors, "；"))
	}
	next := now.Add(intervalOr(opts.Interval, 30*time.Minute))
	if err := s.updateSubState(ctx, sub.ID, "following", now, &next, 0); err != nil {
		return res, err
	}
	res.NextCheckAt = &next
	return res, nil
}

func intervalOr(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// RunDueSubs checks every due subscription sequentially. Push
// gating rides in opts.Enabled; per-sub failures are collected in
// their results, and an all-failed aggregate returns ErrAllFailed
// so the job does not report fake success.
func (s *Service) RunDueSubs(ctx context.Context, opts CheckSubOptions) ([]CheckSubResult, error) {
	if !s.Enabled(ctx) {
		return []CheckSubResult{}, ErrDisabled
	}
	subs, err := s.DueSubs(ctx)
	if err != nil {
		return nil, err
	}
	return s.runSubs(ctx, subs, opts)
}

// RunAllSubs checks every following subscription now, ignoring
// next_check_at (manual 立即轮询全部 from the PT page).
func (s *Service) RunAllSubs(ctx context.Context, opts CheckSubOptions) ([]CheckSubResult, error) {
	if !s.Enabled(ctx) {
		return []CheckSubResult{}, ErrDisabled
	}
	all, err := s.ListSubs(ctx)
	if err != nil {
		return nil, err
	}
	subs := []PTSub{}
	for _, sub := range all {
		if sub.Status == "" || sub.Status == "following" {
			subs = append(subs, sub)
		}
	}
	return s.runSubs(ctx, subs, opts)
}

func (s *Service) runSubs(ctx context.Context, subs []PTSub, opts CheckSubOptions) ([]CheckSubResult, error) {
	out := []CheckSubResult{}
	failed := 0
	for _, sub := range subs {
		res, err := s.CheckSub(ctx, sub, opts)
		if err != nil && len(res.Errors) == 0 {
			res.Errors = append(res.Errors, err.Error())
		}
		if err != nil {
			failed++
		}
		out = append(out, res)
	}
	if len(out) > 0 && failed == len(out) {
		return out, fmt.Errorf("%w: PT 订阅检查全部失败（%d 个）", ErrAllFailed, len(out))
	}
	return out, nil
}

// ledgerClaim takes the per-torrent advisory lock and reports
// whether pt_download_ledger already holds a successful push for
// (site, torrent). Without a store/site/torrent id it is a no-op
// (already=false). The caller must call release after recording.
func (s *Service) ledgerClaim(ctx context.Context, tor Torrent) (
	release func(), already bool, err error) {
	noop := func() {}
	if s.Store == nil || tor.SiteID == 0 || tor.ID == "" {
		return noop, false, nil
	}
	conn, err := s.Store.Pool().Acquire(ctx)
	if err != nil {
		return noop, false, err
	}
	key := fmt.Sprintf("pt-push:%d:%s", tor.SiteID, tor.ID)
	if _, err := conn.Exec(ctx,
		`SELECT pg_advisory_lock(hashtextextended($1, 0))`, key); err != nil {
		conn.Release()
		return noop, false, err
	}
	release = func() {
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		if _, err := conn.Exec(bg,
			`SELECT pg_advisory_unlock(hashtextextended($1, 0))`, key); err != nil {
			s.log().Warn("pt advisory unlock failed", "err", err)
		}
		cancel()
		conn.Release()
	}
	var n int
	err = conn.QueryRow(ctx, `
SELECT count(*) FROM pt_download_ledger
WHERE site_id=$1 AND torrent_id=$2 AND status IN ('pushed','already')`,
		tor.SiteID, tor.ID).Scan(&n)
	if err != nil {
		release()
		return noop, false, err
	}
	return release, n > 0, nil
}

// ledgerRecord persists one push outcome (best effort, detached
// context): success/already rows are the anti-duplicate anchor
// for later rounds; a failed row is updated in place on retry
// instead of accumulating duplicates.
func (s *Service) ledgerRecord(ctx context.Context, sub PTSub,
	pick Selection, status string, pushErr error) {
	if s.Store == nil || pick.Torrent.SiteID == 0 || pick.Torrent.ID == "" {
		return
	}
	if pushErr != nil {
		status = "failed"
	} else if status == "" {
		status = "pushed"
	}
	eps, _ := json.Marshal(pick.Covered)
	errText := ""
	if pushErr != nil {
		errText = pushErr.Error()
	}
	bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	// Update a previous failed row for this torrent if present.
	tag, err := s.Store.Pool().Exec(bg, `
UPDATE pt_download_ledger SET sub_id=NULLIF($3,0), title=$4, episodes=$5::jsonb,
  size_bytes=$6, free=$7, seeders=$8, status=$9, error=$10,
  updated_at=now()
WHERE id = (SELECT id FROM pt_download_ledger
  WHERE site_id=$1 AND torrent_id=$2 AND status='failed'
  ORDER BY id DESC LIMIT 1)`,
		pick.Torrent.SiteID, pick.Torrent.ID, sub.ID, pick.Torrent.Title,
		string(eps), pick.Torrent.SizeBytes, pick.Torrent.Free,
		pick.Torrent.Seeders, status, errText)
	if err == nil && tag.RowsAffected() > 0 {
		return
	}
	if _, err := s.Store.Pool().Exec(bg, `
INSERT INTO pt_download_ledger(sub_id, site_id, torrent_id, title,
  episodes, size_bytes, free, seeders, status, error)
VALUES(NULLIF($1,0),$2,$3,$4,$5::jsonb,$6,$7,$8,$9,$10)`,
		sub.ID, pick.Torrent.SiteID, pick.Torrent.ID, pick.Torrent.Title,
		string(eps), pick.Torrent.SizeBytes, pick.Torrent.Free,
		pick.Torrent.Seeders, status, errText); err != nil {
		s.log().Warn("pt download ledger insert failed", "err", err)
	}
}
