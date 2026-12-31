package subs

// Subscription debug view （订阅调试）: per-candidate "why was this
// not picked" reasons, in Chinese, judged by the exact same code
// paths as the real pipeline — vetoReasons (year/season/sequel/
// regex), scoreWithWeights, and pickOfferable for offer-pool
// eligibility and the first pick. Nothing here searches, writes,
// unlocks or advances state; it only explains.
//
// Entry points for the admin route/UI wiring:
//   - Engine.DebugSubscription(ctx, id): read-only DB view of one
//     subscription — missing episodes, every persisted candidate
//     (vetoed included) re-judged under the current rules, points
//     caps and gate configuration read from settings.
//   - Engine.DebugCandidateInputs(ctx, sub, missing, inputs):
//     same judgement for fresh search results before/without
//     persisting them, with settings caps/weights applied.
//   - DebugCandidates(sub, missing, inputs, opts): pure version
//     (default weights, caller-supplied caps), for tests/previews.
//
// Scores and vetoes are recomputed under the current rules, not
// read from the candidate row: after the user edits a regex rule
// or the subscription year/season, the debug view shows the new
// judgement immediately. The stored judgement is carried in
// StoredScore/StoredVetoed/StoredVetoReason, and a mismatch is
// flagged (stored_veto_stale). Offerable/Selected, however,
// judge the pool as the next check round will actually see it:
// stored score/veto for persisted candidates (a candidate the
// next search does not re-find keeps them), with regex rules
// re-checked live by pickOfferable — so a candidate the current
// rules would veto can still show Selected with a
// stored_veto_stale warning, and one the rules now allow stays
// blocked until a re-search refreshes its stored veto.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/internal/unlock"
)

// DebugReason is one Chinese explanation attached to a candidate.
// Blocking=true means the candidate currently cannot be picked or
// auto-executed for this reason （否决/已入库/分数不足/积分超限
// 需确认/状态不对）; Blocking=false is a hint （非法正则已忽略、
// 整包排后、未选中但仍在池中…).
type DebugReason struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	Blocking bool   `json:"blocking"`
}

// CandidateDebug is one candidate with its current-rule judgement
// and every applicable not-picked reason.
type CandidateDebug struct {
	CandidateID int64  `json:"candidate_id,omitempty"` // 0 for unpersisted inputs
	Source      string `json:"source"`
	ResourceKey string `json:"resource_key"`
	Title       string `json:"title"`
	Year        int    `json:"year"`
	Season      int    `json:"season"`
	EpisodeFrom int    `json:"episode_from"`
	EpisodeTo   int    `json:"episode_to"`
	Points      int    `json:"points"`
	Status      string `json:"status"` // pending|accepted|rejected|done (inputs: pending)

	// Score/Vetoed are recomputed under the current rules.
	Score  float64 `json:"score"`
	Vetoed bool    `json:"vetoed"`
	// Stored* is the persisted judgement (DebugSubscription
	// only; zero for inputs).
	StoredScore      float64 `json:"stored_score,omitempty"`
	StoredVetoed     bool    `json:"stored_vetoed,omitempty"`
	StoredVetoReason string  `json:"stored_veto_reason,omitempty"`

	TitleSimilarity float64 `json:"title_similarity"`
	// CoversMissing lists the missing episodes this candidate's
	// range covers (empty for range0 packs and movies).
	CoversMissing []int `json:"covers_missing,omitempty"`
	// Offerable: in the offer pool under pickOfferable口径
	// (pending, non-vetoed, score >= threshold, covers uncovered
	// missing or is a fallback). A points-over-cap candidate is
	// still Offerable — the real flow tries it, defers pre-spend
	// for confirmation, and moves to the next — but carries a
	// blocking 积分超限 reason and NeedsConfirm.
	Offerable    bool `json:"offerable"`
	Selected     bool `json:"selected"` // first pick of the next check round
	NeedsConfirm bool `json:"needs_confirm,omitempty"`

	Reasons []DebugReason `json:"reasons"`
}

// DebugSummary counts the debug rows by outcome.
type DebugSummary struct {
	Total        int `json:"total"`
	Offerable    int `json:"offerable"`
	Vetoed       int `json:"vetoed"`
	NeedsConfirm int `json:"needs_confirm"`
	Blocked      int `json:"blocked"` // not offerable and not vetoed （已入库/低分/状态…)
}

// SubscriptionDebug is the full read-only debug report for one
// subscription.
type SubscriptionDebug struct {
	Subscription Subscription `json:"subscription"`
	// Missing is nil when the TV total is unknown （还在播）;
	// MissingKnown distinguishes that from "nothing missing".
	Missing      []int   `json:"missing"`
	MissingKnown bool    `json:"missing_known"`
	Have         []int   `json:"have,omitempty"` // episodes already in the library
	Complete     bool    `json:"complete"`       // 已入库齐全
	MinScore     float64 `json:"min_score"`

	Candidates          []CandidateDebug `json:"candidates"`
	SelectedCandidateID int64            `json:"selected_candidate_id,omitempty"`
	Summary             DebugSummary     `json:"summary"`

	// Warnings are subscription-level hints （非法正则等）.
	Warnings []string `json:"warnings,omitempty"`
	// GateNotes explain configuration-level blocks read from
	// settings （云盘写入未开启/自动解锁关闭/预算为 0/订阅暂停）.
	// Read-only: the unlock gate itself is never touched here.
	GateNotes []string `json:"gate_notes,omitempty"`
}

// DebugOptions tunes the pure DebugCandidates judgement.
type DebugOptions struct {
	// MinScore is the offer threshold; 0 uses the default (60),
	// negative disables it (same口径 as Options.MinScore).
	MinScore float64
	// PointsCaps is the per-source direct points cap
	// (lowercase source -> cap; cap 0 present = free-only).
	// Sources absent from the map get no direct-cap judgement.
	// Nil disables direct-cap reasons entirely.
	PointsCaps map[string]int
	// MaxPointsPerItem is unlock_max_points_per_item
	// (0 = paid paused unless MaxPointsUnlimited).
	MaxPointsPerItem   int
	MaxPointsUnlimited bool
	// Have lists episodes already in the library, used to tell
	// 已入库 apart from 未覆盖缺集. HaveKnown=false means the
	// caller does not know, and the reason stays generic.
	Have      []int
	HaveKnown bool
	// Accepted carries already accepted/done candidates whose
	// coverage blocks duplicate offers (DebugSubscription fills
	// it from the pool; pure callers may leave it empty).
	Accepted []Candidate
}

func (o DebugOptions) minScore() float64 {
	if o.MinScore == 0 {
		return defaultMinScore
	}
	return o.MinScore
}

// debugRow pairs an input with its persisted row (if any) while
// evaluating.
type debugRow struct {
	in     CandidateInput
	stored *Candidate // nil for fresh inputs
	status string
}

// DebugCandidates judges fresh candidate inputs against a
// subscription's missing episodes (nil missing = TV total
// unknown). Pure: default score weights, caps from opts. Rows are
// returned best-first (non-vetoed, score desc, points asc — the
// candidate-pool order), each with all applicable reasons.
func DebugCandidates(sub Subscription, missing []int, inputs []CandidateInput, opts DebugOptions) []CandidateDebug {
	rows := make([]debugRow, 0, len(inputs))
	for _, in := range inputs {
		rows = append(rows, debugRow{in: in, status: CandidatePending})
	}
	return evaluateDebug(sub, missing, rows, opts, defaultScoreWeights, DefaultSourceWeights)
}

// DebugCandidateInputs is DebugCandidates with the engine's live
// configuration: settings score weights, the unlock gate's direct
// points caps and per-item cap, and the engine's MinScore. It
// does not persist anything and never touches the gate.
func (e *Engine) DebugCandidateInputs(ctx context.Context, sub Subscription, missing []int, inputs []CandidateInput) []CandidateDebug {
	rows := make([]debugRow, 0, len(inputs))
	for _, in := range inputs {
		rows = append(rows, debugRow{in: in, status: CandidatePending})
	}
	return evaluateDebug(sub, missing, rows, e.debugOptions(ctx), e.loadScoreWeights(ctx), e.sourceWeights())
}

// DebugSubscription builds the read-only debug report for one
// persisted subscription: current missing episodes, every pool
// candidate (vetoed included) re-judged under the current rules,
// and configuration-level gate notes. It does not search, check,
// offer or advance any state, and is safe on paused/done
// subscriptions (the status itself becomes a reason).
func (e *Engine) DebugSubscription(ctx context.Context, id int64) (SubscriptionDebug, error) {
	sub, err := e.Get(ctx, id)
	if err != nil {
		return SubscriptionDebug{}, err
	}
	var have []int
	haveKnown := e.opts.LibraryEpisodes != nil
	if haveKnown {
		have, err = e.opts.LibraryEpisodes(ctx, sub.TmdbID, sub.Season)
		if err != nil {
			return SubscriptionDebug{}, fmt.Errorf("library episodes: %w", err)
		}
	}
	e.loadAiring(ctx, &sub)
	missing := capMissingToAired(sub, have, MissingEpisodes(sub, have))
	pool, err := e.ListCandidates(ctx, id, true)
	if err != nil {
		return SubscriptionDebug{}, err
	}
	rows := make([]debugRow, 0, len(pool))
	var accepted []Candidate
	for i := range pool {
		c := pool[i]
		if c.Status == CandidateAccepted || c.Status == CandidateDone {
			accepted = append(accepted, c)
		}
		rows = append(rows, debugRow{
			in: CandidateInput{
				Source: c.Source, ResourceKey: c.ResourceKey, Title: c.Title,
				Year: c.Year, Season: c.Season,
				EpisodeFrom: c.EpisodeFrom, EpisodeTo: c.EpisodeTo,
				Points: c.Points, Detail: c.Detail,
			},
			stored: &pool[i],
			status: c.Status,
		})
	}
	opts := e.debugOptions(ctx)
	opts.Have, opts.HaveKnown, opts.Accepted = have, haveKnown, accepted
	cands := evaluateDebug(sub, missing, rows, opts, e.loadScoreWeights(ctx), e.sourceWeights())

	rep := SubscriptionDebug{
		Subscription: sub,
		Missing:      missing,
		MissingKnown: missing != nil,
		Have:         have,
		Complete:     complete(sub, missing),
		MinScore:     e.minScore(),
		Candidates:   cands,
		Warnings:     ValidateRegexRules(sub),
		GateNotes:    e.debugGateNotes(ctx, sub),
	}
	for _, c := range cands {
		rep.Summary.Total++
		switch {
		case c.Vetoed:
			rep.Summary.Vetoed++
		case c.Offerable:
			rep.Summary.Offerable++
		default:
			rep.Summary.Blocked++
		}
		if c.NeedsConfirm {
			rep.Summary.NeedsConfirm++
		}
		if c.Selected {
			rep.SelectedCandidateID = c.CandidateID
		}
	}
	if rep.Candidates == nil {
		rep.Candidates = []CandidateDebug{}
	}
	return rep, nil
}

// debugOptions reads the points caps from the unlock gate
// settings (read-only). Only the unlock sources carry a direct
// cap; radar/pt candidates are not judged against one (their
// execution paths have their own caps).
func (e *Engine) debugOptions(ctx context.Context) DebugOptions {
	opts := DebugOptions{MinScore: e.minScore()}
	if e.settings == nil {
		return opts
	}
	cfg := GateConfigFromSettings(ctx, e.settings)
	opts.PointsCaps = map[string]int{
		unlock.SourceHDHaven: cfg.DirectMaxPoints(unlock.SourceHDHaven),
		unlock.SourceJying:   cfg.DirectMaxPoints(unlock.SourceJying),
	}
	opts.MaxPointsPerItem = cfg.MaxPointsPerItem
	opts.MaxPointsUnlimited = cfg.MaxPointsUnlimited
	return opts
}

// debugGateNotes surfaces configuration-level reasons no candidate
// can execute right now. Budget consumption （今日已用） lives in
// the unlock ledger and is deliberately not guessed here.
func (e *Engine) debugGateNotes(ctx context.Context, sub Subscription) []string {
	var notes []string
	switch sub.Status {
	case StatusPaused:
		notes = append(notes, "订阅已暂停，检查不会运行")
	case StatusDone:
		notes = append(notes, "订阅已完成，检查不会运行")
	}
	if e.settings == nil {
		return notes
	}
	if !WriteEnabled(ctx, e.settings) {
		notes = append(notes, "云盘写入未开启（cloud_write_enabled=0），候选只记录不执行")
	}
	cfg := GateConfigFromSettings(ctx, e.settings)
	switch {
	case !cfg.AutoUnlock:
		notes = append(notes, "自动解锁已关闭（auto_unlock=0），候选不会自动解锁")
	case cfg.DailyMax <= 0:
		notes = append(notes, "每日解锁上限为 0（unlock_daily_max），解锁暂停")
	case cfg.PerRunMax <= 0:
		notes = append(notes, "单轮解锁上限为 0（unlock_max_per_run），解锁暂停")
	}
	return notes
}

// evaluateDebug is the shared judgement core. weights/sourceWeights
// match the scoring口径 of the caller (settings vs defaults).
func evaluateDebug(sub Subscription, missing []int, rows []debugRow, opts DebugOptions, w scoreWeights, sourceWeights map[string]float64) []CandidateDebug {
	minScore := opts.minScore()
	have := map[int]bool{}
	for _, ep := range opts.Have {
		if ep > 0 {
			have[ep] = true
		}
	}
	missSet := map[int]bool{}
	for _, ep := range missing {
		missSet[ep] = true
	}
	subBlocked := sub.Status == StatusPaused || sub.Status == StatusDone
	isComplete := complete(sub, missing)

	// First pass: score/veto under current rules, collect reasons
	// that do not depend on pool eligibility.
	out := make([]CandidateDebug, 0, len(rows))
	synthetic := make([]Candidate, 0, len(rows)) // for pickOfferable
	eng := &Engine{opts: Options{SourceWeights: sourceWeights}}
	for _, row := range rows {
		in := fillFromTitle(row.in)
		score, vetoed, _ := eng.scoreWithWeights(sub, in, missing, w)
		cd := CandidateDebug{
			Source: in.Source, ResourceKey: in.ResourceKey, Title: in.Title,
			Year: in.Year, Season: in.Season,
			EpisodeFrom: in.EpisodeFrom, EpisodeTo: in.EpisodeTo,
			Points: in.Points, Status: row.status,
			Score: score, Vetoed: vetoed,
			TitleSimilarity: TitleSimilarity(sub.Title, in.Title),
			Reasons:         []DebugReason{},
		}
		if row.stored != nil {
			cd.CandidateID = row.stored.ID
			cd.StoredScore = row.stored.Score
			cd.StoredVetoed = row.stored.Vetoed
			cd.StoredVetoReason = row.stored.VetoReason
		}
		// Hard vetoes, all of them （年份/季标记/续作/正则）.
		cd.Reasons = append(cd.Reasons, vetoReasons(sub, in)...)
		// Invalid regex warnings ride along per candidate so a
		// single row explains itself; the report also lifts them
		// to subscription level.
		_, warnings := evalRegexRules(sub, in.Title)
		cd.Reasons = append(cd.Reasons, warnings...)
		if row.stored != nil && row.stored.Vetoed != vetoed {
			if row.stored.Vetoed {
				cd.Reasons = append(cd.Reasons, DebugReason{
					Code: "stored_veto_stale", Blocking: true,
					Message: fmt.Sprintf("库中仍标记否决（旧规则：%s），下次搜索再命中刷新后恢复", row.stored.VetoReason),
				})
			} else {
				cd.Reasons = append(cd.Reasons, DebugReason{
					Code:    "stored_veto_stale",
					Message: "按当前规则应否决，库中标记尚未刷新（正则规则在提供时现查，其余下次搜索命中时刷新）",
				})
			}
		}
		// Status.
		switch row.status {
		case CandidateRejected:
			cd.Reasons = append(cd.Reasons, DebugReason{
				Code: "status_rejected", Blocking: true,
				Message: "已拒绝（不再提供）",
			})
		case CandidateAccepted:
			cd.Reasons = append(cd.Reasons, DebugReason{
				Code: "status_accepted", Blocking: true,
				Message: "已接受（已交接解锁/转存，不重复提供）",
			})
		case CandidateDone:
			cd.Reasons = append(cd.Reasons, DebugReason{
				Code: "status_done", Blocking: true,
				Message: "已完成（覆盖集数已入库）",
			})
		}
		if subBlocked {
			cd.Reasons = append(cd.Reasons, DebugReason{
				Code: "sub_not_following", Blocking: true,
				Message: fmt.Sprintf("订阅状态为 %s，检查不会运行", sub.Status),
			})
		}
		// Score threshold (vetoed candidates score 0 by
		// definition; the veto reason already explains them).
		if !vetoed && minScore > 0 && score < minScore {
			cd.Reasons = append(cd.Reasons, DebugReason{
				Code: "low_score", Blocking: true,
				Message: fmt.Sprintf("分数不足（%.1f < 门槛 %.0f，标题相似度 %.0f%%）",
					score, minScore, cd.TitleSimilarity*100),
			})
		}
		// Coverage / 已入库.
		cd.CoversMissing = coversMissing(in, missing)
		cd.Reasons = append(cd.Reasons,
			coverageReasons(sub, in, missing, missSet, have, opts.HaveKnown, isComplete)...)
		// Points caps （积分超限需确认；只读判定，不改门控）.
		if reasons, needsConfirm := pointsReasons(in, opts); len(reasons) > 0 {
			cd.Reasons = append(cd.Reasons, reasons...)
			cd.NeedsConfirm = needsConfirm
		}
		out = append(out, cd)
		poolScore, poolVetoed := score, vetoed
		if row.stored != nil {
			// The real offer pool judges persisted candidates
			// by their stored score/veto (regex re-checked
			// live in pickOfferable); mirror that here so
			// Offerable/Selected match the next check round.
			poolScore, poolVetoed = row.stored.Score, row.stored.Vetoed
		}
		sc := Candidate{
			ID: cd.CandidateID, Source: in.Source, ResourceKey: in.ResourceKey,
			Title: in.Title, Year: in.Year, Season: in.Season,
			EpisodeFrom: in.EpisodeFrom, EpisodeTo: in.EpisodeTo,
			Score: poolScore, Vetoed: poolVetoed, Status: row.status, Points: in.Points,
		}
		if row.stored != nil {
			sc.CooldownUntil = row.stored.CooldownUntil
			sc.FailCount = row.stored.FailCount
			sc.Blacklisted = row.stored.Blacklisted
		}
		synthetic = append(synthetic, sc)
	}

	// Pool order (non-vetoed, score desc, points asc), then the
	// real pick judgement over the re-scored pool plus accepted
	// coverage. Accepted rows already in the pool are not added
	// twice: opts.Accepted only carries coverage for pure
	// callers whose rows exclude them — DebugSubscription's rows
	// include them, so detect that by candidate id.
	pool := synthetic
	if len(opts.Accepted) > 0 {
		inPool := map[int64]bool{}
		for _, c := range synthetic {
			if c.ID > 0 {
				inPool[c.ID] = true
			}
		}
		for _, c := range opts.Accepted {
			if c.ID == 0 || !inPool[c.ID] {
				pool = append(pool, c)
			}
		}
	}
	order := make([]int, len(pool))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		ca, cb := pool[order[a]], pool[order[b]]
		if ca.Vetoed != cb.Vetoed {
			return !ca.Vetoed
		}
		if ca.Score != cb.Score {
			return ca.Score > cb.Score
		}
		return ca.Points < cb.Points
	})
	sortedPool := make([]Candidate, len(pool))
	for i, idx := range order {
		sortedPool[i] = pool[idx]
	}
	eligible, pick, uncovered := pickOfferable(sub, missing, sortedPool, minScore, nil)
	if subBlocked {
		eligible = make([]bool, len(sortedPool))
		pick = -1
	}
	// Map eligibility/pick back to rows (pool indexes < len(out)
	// are rows; appended accepted-coverage rows have no debug row).
	eligibleByRow := make([]bool, len(out))
	selectedRow := -1
	for i, idx := range order {
		if idx < len(out) && eligible[i] {
			eligibleByRow[idx] = true
		}
		if i == pick && idx < len(out) {
			selectedRow = idx
		}
	}

	// Second pass: eligibility-dependent reasons.
	for i := range out {
		cd := &out[i]
		cd.Offerable = eligibleByRow[i]
		cd.Selected = i == selectedRow
		if cd.Selected {
			cd.Reasons = append(cd.Reasons, DebugReason{
				Code: "selected", Message: "已命中（当前最优候选，下轮检查先提供它）",
			})
			continue
		}
		if cd.Offerable {
			cd.Reasons = append(cd.Reasons, DebugReason{
				Code:    "not_selected",
				Message: "未选中（同轮有更优候选先行，仍在候选池）",
			})
			continue
		}
		// Not offerable: if nothing blocking explains it yet,
		// the blocker is accepted coverage / pool state.
		if !hasBlocking(cd.Reasons) {
			cd.Reasons = append(cd.Reasons,
				poolBlockReason(sub, synthetic[i], missing, uncovered))
		}
	}

	// Return in pool order (rows only).
	result := make([]CandidateDebug, 0, len(out))
	for _, idx := range order {
		if idx < len(out) {
			result = append(result, out[idx])
		}
	}
	return result
}

func hasBlocking(reasons []DebugReason) bool {
	for _, r := range reasons {
		if r.Blocking {
			return true
		}
	}
	return false
}

// coversMissing lists the missing episodes inside the candidate's
// known range (sorted, as missing is).
func coversMissing(in CandidateInput, missing []int) []int {
	if in.EpisodeFrom <= 0 || len(missing) == 0 {
		return nil
	}
	to := in.EpisodeTo
	if to < in.EpisodeFrom {
		to = in.EpisodeFrom
	}
	var out []int
	for _, ep := range missing {
		if ep >= in.EpisodeFrom && ep <= to {
			out = append(out, ep)
		}
	}
	return out
}

// coverageReasons explains 已入库 / 未覆盖缺集 / 整包排后. It
// stays silent for a ranged candidate that covers missing
// episodes at a healthy share, and for movies still missing.
func coverageReasons(sub Subscription, in CandidateInput, missing []int, missSet, have map[int]bool, haveKnown, isComplete bool) []DebugReason {
	if isComplete {
		if sub.MediaType == MediaMovie {
			return []DebugReason{{Code: "already_in_library", Blocking: true,
				Message: "已入库（电影已在库，无缺集）"}}
		}
		return []DebugReason{{Code: "already_in_library", Blocking: true,
			Message: "已入库（本季已齐，无缺集）"}}
	}
	if sub.MediaType == MediaMovie || len(missing) == 0 {
		// Movie still missing, or TV total unknown: coverage
		// cannot block; ranking decides.
		return nil
	}
	if in.EpisodeFrom <= 0 {
		return []DebugReason{{Code: "range_unknown",
			Message: "集数范围未知（整包候选，排在有明确集数候选之后）"}}
	}
	to := in.EpisodeTo
	if to < in.EpisodeFrom {
		to = in.EpisodeFrom
	}
	covered := 0
	for ep := in.EpisodeFrom; ep <= to; ep++ {
		if missSet[ep] {
			covered++
		}
	}
	span := to - in.EpisodeFrom + 1
	if covered == 0 {
		// Entirely already in the library?
		if haveKnown {
			allHave := true
			for ep := in.EpisodeFrom; ep <= to; ep++ {
				if !have[ep] {
					allHave = false
					break
				}
			}
			if allHave {
				return []DebugReason{{Code: "already_in_library", Blocking: true,
					Message: fmt.Sprintf("已入库（候选 E%d-E%d 均已在库，不补缺集）",
						in.EpisodeFrom, to)}}
			}
		}
		return []DebugReason{{Code: "no_missing_coverage", Blocking: true,
			Message: fmt.Sprintf("未覆盖缺集（候选 E%d-E%d 与缺集无交集）",
				in.EpisodeFrom, to)}}
	}
	if span > 20 && covered*10 < span {
		return []DebugReason{{Code: "low_yield",
			Message: fmt.Sprintf("新增集占比过低（整包 %d 集仅补 %d 集缺集，排在明确集数候选之后）",
				span, covered)}}
	}
	return nil
}

// pointsReasons judges the candidate price against the direct
// cap and the per-item cap, mirroring unlock.CheckDirectPoints /
// CheckItemPoints口径 without calling the gate. Over-cap is
// blocking for auto-execution （需确认） but the candidate stays
// in the pool.
func pointsReasons(in CandidateInput, opts DebugOptions) ([]DebugReason, bool) {
	var reasons []DebugReason
	needsConfirm := false
	if cap, ok := opts.PointsCaps[strings.ToLower(strings.TrimSpace(in.Source))]; ok &&
		in.Points > cap {
		reasons = append(reasons, DebugReason{
			Code: "points_over_cap", Blocking: true,
			Message: fmt.Sprintf("积分超限（需 %d 分，来源自动上限 %d 分，超限需确认）",
				in.Points, cap),
		})
		needsConfirm = true
	}
	if !opts.MaxPointsUnlimited && in.Points > 0 &&
		(opts.MaxPointsPerItem <= 0 || in.Points > opts.MaxPointsPerItem) {
		msg := fmt.Sprintf("积分超限（需 %d 分，单条上限 %d 分）",
			in.Points, opts.MaxPointsPerItem)
		if opts.MaxPointsPerItem <= 0 {
			msg = fmt.Sprintf("单条积分上限为 0（付费暂停，需 %d 分；设上限或开「单条不限」）", in.Points)
		}
		reasons = append(reasons, DebugReason{
			Code: "points_over_item_cap", Blocking: true, Message: msg,
		})
		needsConfirm = true
	}
	if in.Points == 0 && priceUnknown(in.Detail) {
		reasons = append(reasons, DebugReason{
			Code:    "points_unknown",
			Message: "积分未知（解锁前需复核价格）",
		})
	}
	return reasons, needsConfirm
}

func priceUnknown(detail json.RawMessage) bool {
	if len(detail) == 0 {
		return false
	}
	var d candidateDetail
	return json.Unmarshal(detail, &d) == nil && d.PriceUnknown
}

// poolBlockReason is the fallback explanation for a candidate the
// pool judgement excludes without any earlier blocking reason:
// its missing coverage is already handled by an accepted/done
// candidate (duplicate-unlock guard).
func poolBlockReason(sub Subscription, c Candidate, missing []int, uncovered map[int]bool) DebugReason {
	if c.Blacklisted {
		return DebugReason{Code: "blacklisted", Blocking: true,
			Message: "在途超时失败 3 次已拉黑（不再提供）"}
	}
	if c.CooldownUntil != nil && c.CooldownUntil.After(time.Now()) {
		return DebugReason{Code: "cooldown", Blocking: true,
			Message: "整包对账过期冷却中（防同一整包反复选中），冷却后可再选"}
	}
	if c.EpisodeFrom <= 0 && sub.MediaType != MediaMovie {
		return DebugReason{Code: "pack_in_flight", Blocking: true,
			Message: "已有整包在等待入库对账，同一时间只推一个整包（定向集数候选不受限）"}
	}
	if sub.MediaType != MediaMovie && len(missing) > 0 && len(uncovered) == 0 {
		return DebugReason{Code: "covered_by_accepted", Blocking: true,
			Message: "缺集已被已接受候选覆盖（避免重复解锁）"}
	}
	if c.EpisodeFrom > 0 && len(missing) > 0 {
		to := c.EpisodeTo
		if to < c.EpisodeFrom {
			to = c.EpisodeFrom
		}
		stillUncovered := 0
		for ep := c.EpisodeFrom; ep <= to; ep++ {
			if uncovered[ep] {
				stillUncovered++
			}
		}
		if stillUncovered == 0 {
			return DebugReason{Code: "covered_by_accepted", Blocking: true,
				Message: "覆盖的缺集已被已接受候选覆盖（避免重复解锁）"}
		}
	}
	return DebugReason{Code: "not_offerable", Blocking: true,
		Message: "不在可提供池（已被已接受候选覆盖或同轮已处理）"}
}
