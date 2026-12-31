package subs

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Per-source structured search results + per-subscription last
// outcome (P0 A1+A3). Before this, a check collapsed every
// source into one error string ("candidate sources all
// unavailable: ...") and the card could only show fail_streak —
// a dead HDHaven login, a 聚影 cooldown and plain 等待资源 all
// looked identical. Now each source reports its own result,
// streamed live to the UI, persisted to source_search_health,
// and the subscription's last_outcome_code/detail carries the
// classified Chinese verdict to cards and detail.

// SourceResult is one source's outcome in one search round.
type SourceResult struct {
	Source string `json:"source"`
	Label  string `json:"label"`
	// Status: ok|empty|cooldown|budget|not_configured|
	// auth_expired|restricted|rate_limited|error
	Status         string     `json:"status"`
	Code           string     `json:"code"`
	Message        string     `json:"message"` // Chinese, UI-verbatim
	CandidateCount int        `json:"candidate_count"`
	CooldownUntil  *time.Time `json:"cooldown_until,omitempty"`
	DurationMS     int64      `json:"duration_ms,omitempty"`
}

// Failed reports whether this result counts as a source failure
// for health/outcome classification (empty is a success: the
// source answered, it just has nothing yet).
func (r SourceResult) Failed() bool {
	switch r.Status {
	case "ok", "empty":
		return false
	}
	return true
}

// StructuredCandidateSource is the optional per-source search
// interface. onlySource restricts the round to one source
// (单源重试） — cooldown, search budget and every unlock gate
// still apply exactly as in a full round; it only skips the
// other sources. emit, when non-nil, receives each source's
// result as soon as that source settles (streaming UI).
type StructuredCandidateSource interface {
	SearchCandidatesStructured(ctx context.Context, sub Subscription,
		missing []int, onlySource string,
		emit func(SourceResult)) ([]CandidateInput, []SourceResult, error)
}

// CheckEvent is one NDJSON event of a streamed check
// (POST /api/subs/{id}/check/stream).
type CheckEvent struct {
	Type         string        `json:"type"` // start|source|done|error
	SubID        int64         `json:"sub_id,omitempty"`
	Title        string        `json:"title,omitempty"`
	OnlySource   string        `json:"only_source,omitempty"`
	Result       *SourceResult `json:"result,omitempty"`
	OutcomeCode  string        `json:"outcome_code,omitempty"`
	OutcomeLabel string        `json:"outcome_label,omitempty"`
	Detail       string        `json:"detail,omitempty"`
	Error        string        `json:"error,omitempty"`
	Subscription *Subscription `json:"subscription,omitempty"`
}

// Known search sources in search order.
var knownSources = []string{"hdhaven", "jying"}

// SourceLabel is the display name of a candidate source.
func SourceLabel(source string) string {
	switch source {
	case "hdhaven":
		return "HDHaven"
	case "jying":
		return "聚影"
	case "radar":
		return "频道雷达"
	}
	return source
}

// ValidSearchSource reports whether source may be named in a
// single-source retry.
func ValidSearchSource(source string) bool {
	for _, s := range knownSources {
		if s == source {
			return true
		}
	}
	return false
}

// Outcome codes persisted in subscriptions.last_outcome_code.
const (
	OutcomeDone                = "done"
	OutcomeWaitingAir          = "waiting_air"
	OutcomeWaitingResource     = "waiting_resource"
	OutcomeOffered             = "offered"
	OutcomeChecked             = "checked"
	OutcomeDeferredPaid        = "deferred_paid"
	OutcomeDeferredGate        = "deferred_gate"
	OutcomeDeferredTransfer    = "deferred_transfer"
	OutcomeSourceAuthExpired   = "source_auth_expired"
	OutcomeSourceRestricted    = "source_restricted"
	OutcomeSourceRateLimited   = "source_rate_limited"
	OutcomeSourceCooldown      = "source_cooldown"
	OutcomeSourceBudget        = "source_budget"
	OutcomeSourceNotConfigured = "source_not_configured"
	OutcomeSourceError         = "source_error"
	OutcomeLibraryError        = "library_error"
	OutcomeCandidateError      = "candidate_error"
	OutcomeCheckError          = "check_error"
)

var outcomeLabels = map[string]string{
	OutcomeDone:                "已完成",
	OutcomeWaitingAir:          "等待播出",
	OutcomeWaitingResource:     "等待资源",
	OutcomeOffered:             "已接受候选",
	OutcomeChecked:             "有候选未执行",
	OutcomeDeferredPaid:        "付费待确认",
	OutcomeDeferredGate:        "门控未放行",
	OutcomeDeferredTransfer:    "已解锁待转存",
	OutcomeSourceAuthExpired:   "来源登录失效",
	OutcomeSourceRestricted:    "来源风控冷却",
	OutcomeSourceRateLimited:   "来源限流",
	OutcomeSourceCooldown:      "来源冷却中",
	OutcomeSourceBudget:        "搜索预算已满",
	OutcomeSourceNotConfigured: "来源未配置",
	OutcomeSourceError:         "来源搜索失败",
	OutcomeLibraryError:        "媒体库查询失败",
	OutcomeCandidateError:      "候选执行失败",
	OutcomeCheckError:          "检查失败",
}

// OutcomeLabel is the Chinese card/detail label for a code.
func OutcomeLabel(code string) string {
	if l := outcomeLabels[code]; l != "" {
		return l
	}
	return code
}

// sourceStatusOutcome maps a failed SourceResult to the
// subscription outcome code it implies.
func sourceStatusOutcome(status string) string {
	switch status {
	case "auth_expired":
		return OutcomeSourceAuthExpired
	case "restricted":
		return OutcomeSourceRestricted
	case "rate_limited":
		return OutcomeSourceRateLimited
	case "cooldown":
		return OutcomeSourceCooldown
	case "budget":
		return OutcomeSourceBudget
	case "not_configured":
		return OutcomeSourceNotConfigured
	}
	return OutcomeSourceError
}

// worstSourceFailure picks the most actionable failed result:
// a dead login needs the user, a cooldown just needs time.
func worstSourceFailure(results []SourceResult) (SourceResult, bool) {
	rank := map[string]int{
		"auth_expired": 0, "restricted": 1, "not_configured": 2,
		"rate_limited": 3, "cooldown": 4, "budget": 5, "error": 6,
	}
	best, found := SourceResult{}, false
	for _, r := range results {
		if !r.Failed() {
			continue
		}
		if !found || rank[r.Status] < rank[best.Status] {
			best, found = r, true
		}
	}
	return best, found
}

type checkOptions struct {
	onlySource string
	emit       func(CheckEvent)
}

// checkTrace accumulates what outcome classification needs from
// inside checkOneInner without changing every return site.
type checkTrace struct {
	sourceResults  []SourceResult
	searchFailed   bool
	waitingAir     bool
	usable         int
	offered        int
	deferredCode   string
	deferredDetail string
	// onlySourceSkipped counts pool candidates from other
	// sources a single-source retry deliberately did not offer.
	onlySourceSkipped int
}

func classifyOutcome(out outcome, err error, tr *checkTrace) (string, string) {
	if tr == nil {
		tr = &checkTrace{}
	}
	failNote := ""
	if r, ok := worstSourceFailure(tr.sourceResults); ok {
		failNote = r.Message
	}
	join := func(parts ...string) string {
		var keep []string
		for _, p := range parts {
			if strings.TrimSpace(p) != "" {
				keep = append(keep, strings.TrimSpace(p))
			}
		}
		return strings.Join(keep, "；")
	}
	if err != nil {
		if tr.searchFailed {
			if r, ok := worstSourceFailure(tr.sourceResults); ok {
				return sourceStatusOutcome(r.Status), r.Message
			}
			return OutcomeSourceError, "候选搜索失败：" + trimErr(err)
		}
		msg := err.Error()
		switch {
		case strings.HasPrefix(msg, "library episodes"):
			return OutcomeLibraryError, "媒体库集数查询失败：" + trimErr(err)
		case strings.HasPrefix(msg, "on candidate"):
			return OutcomeCandidateError, "候选执行失败：" + trimErr(err)
		case strings.HasPrefix(msg, "persist candidates"):
			return OutcomeCheckError, "候选落库失败：" + trimErr(err)
		}
		return OutcomeCheckError, trimErr(err)
	}
	switch out {
	case outcomeDone:
		return OutcomeDone, "已入库齐全"
	case outcomeOffered:
		return OutcomeOffered, join(
			fmt.Sprintf("已接受 %d 个候选，转存/入库对账中", max(tr.offered, 1)),
			failNote)
	case outcomeDeferred:
		code := tr.deferredCode
		if code == "" {
			code = OutcomeDeferredGate
		}
		return code, join(tr.deferredDetail, failNote)
	case outcomeWaiting:
		if tr.waitingAir {
			return OutcomeWaitingAir, "已播集齐全，等待下一集播出"
		}
		// An actionable source failure outranks plain
		// 等待资源： the user must re-bind / wait out a
		// cooldown, and the card must say which.
		if r, ok := worstSourceFailure(tr.sourceResults); ok &&
			(r.Status == "auth_expired" || r.Status == "restricted" ||
				r.Status == "not_configured") {
			return sourceStatusOutcome(r.Status),
				join(r.Message, "其余来源暂无可用资源")
		}
		return OutcomeWaitingResource, join("暂无可用资源，等待更新", failNote)
	default: // outcomeChecked
		skipNote := ""
		if tr.onlySourceSkipped > 0 {
			skipNote = "单源重试：其他来源候选未执行"
		}
		if tr.usable > 0 {
			return OutcomeChecked, join(
				fmt.Sprintf("找到 %d 个可用候选，未自动执行（分数/门控）", tr.usable),
				skipNote, failNote)
		}
		return OutcomeChecked, join("检查完成", skipNote, failNote)
	}
}

func trimErr(err error) string {
	msg := err.Error()
	for _, p := range []string{
		"candidate search: ", "library episodes: ",
		"on candidate: ", "persist candidates: ",
	} {
		msg = strings.TrimPrefix(msg, p)
	}
	if r := []rune(msg); len(r) > 300 {
		msg = string(r[:300]) + "…"
	}
	return msg
}

// searchCandidates dispatches to the structured per-source
// interface when the source implements it; a plain injected
// source keeps the old all-in-one behaviour and cannot do
// single-source retry.
func (e *Engine) searchCandidates(ctx context.Context, sub Subscription,
	missing []int, opts checkOptions) ([]CandidateInput, []SourceResult, error) {
	if structured, ok := e.opts.Source.(StructuredCandidateSource); ok {
		var emit func(SourceResult)
		if opts.emit != nil {
			emit = func(r SourceResult) {
				opts.emit(CheckEvent{Type: "source", SubID: sub.ID, Result: &r})
			}
		}
		return structured.SearchCandidatesStructured(
			ctx, sub, missing, opts.onlySource, emit)
	}
	if opts.onlySource != "" {
		return nil, nil, fmt.Errorf("%w: 来源 %s 不支持单源重试",
			ErrInvalid, opts.onlySource)
	}
	inputs, err := e.opts.Source.SearchCandidates(ctx, sub, missing)
	return inputs, nil, err
}

// recordOutcome persists the classified verdict (best effort: a
// bookkeeping failure must never fail the check itself).
func (e *Engine) recordOutcome(ctx context.Context, subID int64, code, detail string) {
	if r := []rune(detail); len(r) > 500 {
		detail = string(r[:500])
	}
	_, _ = e.pool.Exec(ctx, `
UPDATE subscriptions SET last_outcome_code=$2, last_outcome_detail=$3,
  last_outcome_at=$4 WHERE id=$1`,
		subID, code, detail, e.now())
}

// recordSourceHealth upserts each source result into
// source_search_health (best effort, same rationale).
func (e *Engine) recordSourceHealth(ctx context.Context, results []SourceResult) {
	now := e.now()
	for _, r := range results {
		var cooldown any
		if r.CooldownUntil != nil {
			cooldown = *r.CooldownUntil
		}
		if r.Failed() {
			_, _ = e.pool.Exec(ctx, `
INSERT INTO source_search_health(source,status,code,detail,candidate_count,
  consecutive_failures,last_fail_at,cooldown_until,last_checked_at,updated_at)
VALUES($1,$2,$3,$4,$5,1,$6,$7,$6,now())
ON CONFLICT(source) DO UPDATE SET status=EXCLUDED.status,code=EXCLUDED.code,
  detail=EXCLUDED.detail,candidate_count=EXCLUDED.candidate_count,
  consecutive_failures=source_search_health.consecutive_failures+1,
  last_fail_at=EXCLUDED.last_fail_at,
  cooldown_until=EXCLUDED.cooldown_until,
  last_checked_at=EXCLUDED.last_checked_at,updated_at=now()`,
				r.Source, r.Status, r.Code, r.Message, r.CandidateCount,
				now, cooldown)
		} else {
			_, _ = e.pool.Exec(ctx, `
INSERT INTO source_search_health(source,status,code,detail,candidate_count,
  consecutive_failures,last_ok_at,cooldown_until,last_checked_at,updated_at)
VALUES($1,$2,$3,$4,$5,0,$6,NULL,$6,now())
ON CONFLICT(source) DO UPDATE SET status=EXCLUDED.status,code=EXCLUDED.code,
  detail=EXCLUDED.detail,candidate_count=EXCLUDED.candidate_count,
  consecutive_failures=0,last_ok_at=EXCLUDED.last_ok_at,
  cooldown_until=NULL,last_checked_at=EXCLUDED.last_checked_at,
  updated_at=now()`,
				r.Source, r.Status, r.Code, r.Message, r.CandidateCount, now)
		}
	}
}

// SourceHealth is one row of GET /api/subs/sources: persisted
// health merged with live configured/cooldown state.
type SourceHealth struct {
	Source              string     `json:"source"`
	Label               string     `json:"label"`
	Configured          bool       `json:"configured"`
	Status              string     `json:"status"` // ok|empty|cooldown|...|unknown|not_configured
	Code                string     `json:"code,omitempty"`
	Message             string     `json:"message"`
	CandidateCount      int        `json:"candidate_count"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	LastOKAt            *time.Time `json:"last_ok_at,omitempty"`
	LastFailAt          *time.Time `json:"last_fail_at,omitempty"`
	CooldownUntil       *time.Time `json:"cooldown_until,omitempty"`
	LastCheckedAt       *time.Time `json:"last_checked_at,omitempty"`
}

// SourceHealthList returns health for every known search source.
func (e *Engine) SourceHealthList(ctx context.Context) ([]SourceHealth, error) {
	rows, err := e.pool.Query(ctx, `
SELECT source,status,code,detail,candidate_count,consecutive_failures,
  last_ok_at,last_fail_at,cooldown_until,last_checked_at
FROM source_search_health`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	bySource := map[string]*SourceHealth{}
	for rows.Next() {
		h := &SourceHealth{}
		if err := rows.Scan(&h.Source, &h.Status, &h.Code, &h.Message,
			&h.CandidateCount, &h.ConsecutiveFailures, &h.LastOKAt,
			&h.LastFailAt, &h.CooldownUntil, &h.LastCheckedAt); err != nil {
			return nil, err
		}
		bySource[h.Source] = h
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var clients *UnlockClients
	if e.wiring != nil {
		clients = e.wiring.clientsFor(ctx)
	}
	now := e.now()
	out := make([]SourceHealth, 0, len(knownSources))
	for _, source := range knownSources {
		h := bySource[source]
		if h == nil {
			h = &SourceHealth{Source: source, Status: "unknown",
				Message: "尚未搜索过"}
		}
		h.Label = SourceLabel(source)
		if clients != nil {
			h.Configured = clients.Configured(source)
			if !h.Configured && bySource[source] == nil {
				h.Status = "not_configured"
				h.Message = SourceLabel(source) + " 未配置登录"
			} else if h.Configured {
				if until := e.wiring.cooldownUntil(ctx, source, clients); !until.IsZero() {
					h.Status = "cooldown"
					h.CooldownUntil = &until
					h.Message = SourceLabel(source) + " 风控冷却中（至 " +
						until.Format("01-02 15:04:05") + "）"
				}
			}
		} else {
			// Injected source (tests): a health row means it ran.
			h.Configured = bySource[source] != nil
		}
		if h.CooldownUntil != nil && !h.CooldownUntil.After(now) &&
			h.Status == "cooldown" {
			h.CooldownUntil = nil
			h.Status = "unknown"
			h.Message = "冷却已结束，待下次搜索确认"
		}
		if h.Message == "" {
			h.Message = SourceLabel(source) + " 正常"
		}
		out = append(out, *h)
	}
	return out, nil
}
