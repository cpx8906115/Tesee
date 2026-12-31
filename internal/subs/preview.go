package subs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"strings"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/internal/unlock"
)

// Candidate 选集预览/转存 (P0 A4). The share tree is only read
// when the link is already legitimately in hand: a visible
// radar/free share link, or a link the unlock ledger already
// holds. A paid candidate still waiting for unlock answers
// ErrNeedsUnlock (HTTP 409) and never leaks a link — preview
// must not become a way around the paid gate. Transfer
// additionally requires cloud_write_enabled and refuses
// vetoed/blacklisted/rejected candidates.

var (
	// ErrNeedsUnlock: candidate has no usable link yet.
	ErrNeedsUnlock = errors.New("候选待解锁")
	// ErrPreviewUnavailable: preview/selected not wired.
	ErrPreviewUnavailable = errors.New("选集预览未配置")
)

// CandidatePreview is the annotated share tree for one candidate.
type CandidatePreview struct {
	CandidateID int64                `json:"candidate_id"`
	SubID       int64                `json:"sub_id"`
	Title       string               `json:"title"`
	SubTitle    string               `json:"sub_title"`
	Source      string               `json:"source"`
	Pan         string               `json:"pan"`
	Points      int                  `json:"points"`
	Status      string               `json:"status"`
	Missing     []int                `json:"missing,omitempty"`
	Have        []int                `json:"have,omitempty"`
	Tree        drives.ShareTree     `json:"tree"`
	AutoPlan    drives.ShareAutoPlan `json:"auto_plan"`
	Warning     string               `json:"warning,omitempty"`
}

// candidateLink resolves the legitimately-held share link for a
// candidate, or ErrNeedsUnlock with a Chinese reason.
func (e *Engine) candidateLink(ctx context.Context, cand Candidate) (link, pan, code string, err error) {
	var d candidateDetail
	_ = json.Unmarshal(cand.Detail, &d)
	// Ledger first: an already-unlocked candidate's link is
	// ours regardless of what the detail snapshot says.
	if cand.Source == unlock.SourceHDHaven || cand.Source == unlock.SourceJying {
		ledger := &PGLedger{Pool: e.pool}
		uc := unlockCandidate(cand)
		if entry, ok, lerr := ledger.Get(ctx, cand.Source, uc.ResourceKey()); lerr == nil &&
			ok && entry.Status == unlock.StatusUnlocked && entry.Link != "" {
			links := unlock.SplitLinks(entry.Link)
			if len(links) == 1 {
				p := unlock.NormalizePan(entry.PanType, links[0])
				if p == "115" || p == "guangya" {
					return links[0], p, "", nil
				}
				return "", "", "", fmt.Errorf("%w: 已解锁链接为 %s，不支持选集预览",
					ErrNeedsUnlock, p)
			}
			return "", "", "", fmt.Errorf(
				"%w: 已解锁为多条链接，不支持选集预览（整包转存）", ErrNeedsUnlock)
		}
	}
	if d.Link != "" {
		p := unlock.NormalizePan(d.PanType, d.Link)
		if (p == "115" || p == "guangya") && !d.NeedsUnlock {
			return d.Link, p, d.AccessCode, nil
		}
		if p == "115" || p == "guangya" {
			// Link visible but flagged needs-unlock: do not
			// trust the snapshot over the gate.
			return "", "", "", fmt.Errorf(
				"%w: 候选待解锁（%d 积分），解锁后才能预览选集",
				ErrNeedsUnlock, cand.Points)
		}
		// Resource page (hdhaven/jying): preview would need
		// the unlock first.
		if cand.Points > 0 || d.NeedsUnlock {
			return "", "", "", fmt.Errorf(
				"%w: 付费候选待解锁（%d 积分），解锁后才能预览选集",
				ErrNeedsUnlock, cand.Points)
		}
		return "", "", "", fmt.Errorf(
			"%w: 资源页候选尚无分享链接，先执行解锁/转存", ErrNeedsUnlock)
	}
	if cand.Points > 0 {
		return "", "", "", fmt.Errorf(
			"%w: 付费候选待解锁（%d 积分），解锁后才能预览选集",
			ErrNeedsUnlock, cand.Points)
	}
	return "", "", "", fmt.Errorf(
		"%w: 候选尚无可用分享链接", ErrNeedsUnlock)
}

func (e *Engine) getCandidate(ctx context.Context, id int64) (Candidate, Subscription, error) {
	cand, err := scanCand(e.pool.QueryRow(ctx,
		`SELECT `+candCols+` FROM sub_candidates WHERE id=$1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Candidate{}, Subscription{}, ErrNotFound
	}
	if err != nil {
		return Candidate{}, Subscription{}, err
	}
	sub, err := e.Get(ctx, cand.SubID)
	return cand, sub, err
}

// PreviewCandidate reads and annotates the candidate's share
// tree. Read-only: no unlock, no transfer, no state change.
func (e *Engine) PreviewCandidate(ctx context.Context, candidateID int64) (CandidatePreview, error) {
	if e.opts.SharePreview == nil {
		return CandidatePreview{}, ErrPreviewUnavailable
	}
	cand, sub, err := e.getCandidate(ctx, candidateID)
	if err != nil {
		return CandidatePreview{}, err
	}
	link, pan, code, err := e.candidateLink(ctx, cand)
	if err != nil {
		return CandidatePreview{}, err
	}
	tree, err := e.opts.SharePreview(ctx, pan, link, code)
	if err != nil {
		return CandidatePreview{}, err
	}
	_, missing, have, merr := e.missingHaveSub(ctx, sub)
	if merr != nil {
		// Annotation degrades to unknown; the tree itself is
		// still real. Say so instead of failing the preview.
		missing, have = nil, nil
	}
	drives.AnnotateShareTree(&tree, sub.Season, missing, have)
	preview := CandidatePreview{
		CandidateID: cand.ID, SubID: sub.ID, Title: cand.Title,
		SubTitle: sub.Title, Source: cand.Source, Pan: pan,
		Points: cand.Points, Status: cand.Status,
		Missing: missing, Have: have, Tree: tree,
		AutoPlan: drives.PlanAutoSelection(&tree, missing),
	}
	if cand.Vetoed {
		preview.Warning = "该候选已被否决（" + cand.VetoReason + "），仅可预览不可转存"
	} else if cand.Blacklisted {
		preview.Warning = "该候选已被拉黑，仅可预览不可转存"
	}
	if tree.Truncated {
		w := "分享目录过大，预览已截断（不完整）"
		if preview.Warning != "" {
			preview.Warning += "；" + w
		} else {
			preview.Warning = w
		}
	}
	return preview, nil
}

// TransferCandidateSelected executes a manual selection. The
// selection is validated against a fresh preview tree (ids
// must exist; coverage computed server-side, never trusted
// from the client), the write gate is checked, and a fully
// covering selection marks the candidate accepted.
func (e *Engine) TransferCandidateSelected(ctx context.Context,
	candidateID int64, selectedIDs []string) (SelectedTransferResult, CandidatePreview, error) {
	if e.opts.ShareTransferSelected == nil || e.opts.SharePreview == nil {
		return SelectedTransferResult{}, CandidatePreview{}, ErrPreviewUnavailable
	}
	if !WriteEnabled(ctx, e.settings) {
		return SelectedTransferResult{}, CandidatePreview{},
			fmt.Errorf("%w: 云盘写入未开启（cloud_write_enabled=0），选集转存未执行",
				ErrCandidateDeferredPreSpend)
	}
	cand, sub, err := e.getCandidate(ctx, candidateID)
	if err != nil {
		return SelectedTransferResult{}, CandidatePreview{}, err
	}
	if cand.Vetoed || cand.Blacklisted || cand.Status == CandidateRejected {
		reason := cand.VetoReason
		if cand.Blacklisted {
			reason = "候选已被拉黑"
		} else if cand.Status == CandidateRejected {
			reason = "候选已被拒绝"
		}
		return SelectedTransferResult{}, CandidatePreview{},
			fmt.Errorf("%w: %s，不可转存", ErrInvalid, reason)
	}
	if len(selectedIDs) == 0 {
		return SelectedTransferResult{}, CandidatePreview{},
			fmt.Errorf("%w: 未选择任何文件", ErrInvalid)
	}
	preview, err := e.PreviewCandidate(ctx, candidateID)
	if err != nil {
		return SelectedTransferResult{}, CandidatePreview{}, err
	}
	byID := preview.Tree.NodeByID()
	covered := map[int]bool{}
	for _, id := range selectedIDs {
		node := byID[strings.TrimSpace(id)]
		if node == nil {
			return SelectedTransferResult{}, preview,
				fmt.Errorf("%w: 所选文件不在该分享内，请重新预览选集", ErrInvalid)
		}
		eps := node.Episodes
		if node.Episode > 0 {
			eps = []int{node.Episode}
		}
		for _, ep := range eps {
			covered[ep] = true
		}
	}
	link, pan, code, err := e.candidateLink(ctx, cand)
	if err != nil {
		return SelectedTransferResult{}, preview, err
	}
	res, err := e.opts.ShareTransferSelected(ctx, SelectedTransferRequest{
		Title: cand.Title, Link: link, PanType: pan, AccessCode: code,
		SelectedIDs: selectedIDs, CandidateID: cand.ID, SubID: sub.ID,
	})
	if err != nil {
		return res, preview, err
	}
	if res.OK && (res.Status == "ok" || res.Status == "exists") {
		// Fully covering selection: candidate accepted so the
		// pool stops re-offering it; partial stays pending.
		full := len(preview.Missing) > 0
		for _, ep := range preview.Missing {
			if !covered[ep] {
				full = false
			}
		}
		if full && cand.Status == CandidatePending {
			_ = e.markAccepted(ctx, cand.ID, preview.Missing, len(preview.Have))
			res.Message += "；选集已覆盖全部缺集，候选已接受"
		} else if len(preview.Missing) > 0 {
			res.Message += "；选集未覆盖全部缺集，候选保留待处理"
		}
	}
	return res, preview, nil
}
