package subs

// Zombie paid-confirmation cleanup (全自动，2026-12-31 用户批准
// 「僵尸待确认自动作废」): a pending candidate that was already
// pushed to the admin as a paid confirmation (paid_notified_at
// stamped, C3) becomes a zombie once the episodes it covers land
// in the library through another path — nobody will ever reply
// 确认 to it, and it keeps resurfacing as 待确认 noise. Such
// candidates are auto-voided (status='rejected',
// paid_notified_at=NULL); candidates still covering a missing
// episode are kept untouched, because their confirmation is
// still meaningful.
//
// The same pass drops expired TG pending-unlock stashes
// (settings tg_pending_unlock_<chatID>, written by tgbot's
// stashPendingTTL): the stash TTL is 10m/24h, so an expired row
// is dead weight that also blocks StashPaidConfirm's
// never-overwrite guard for that chat forever.
//
// CleanupZombiePaid is not wired into RunOnce here; the caller
// (jobs / RunOnce) decides the cadence.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

// zombiePaidCovered is the pure judgement: does cand no longer
// cover any episode the subscription still needs, given the
// subscription's current missing list and in-library episodes?
//
//   - Subscription already complete (complete()口径： unknown
//     total / unaired tail never counts) -> covered.
//   - Ranged candidate (episode_from..episode_to): covered only
//     when every covered episode is already in the library
//     (have). Partial coverage keeps the candidate — the
//     confirmation may still fill the remaining gap.
//   - range0 whole pack (0..0, unknown coverage): covered only
//     when missing is known-empty. missing=nil means the total
//     is unknown, so completeness is unprovable and the pack is
//     kept.
//   - A candidate from a different season than the subscription
//     is never judged against this season's have/missing.
func zombiePaidCovered(sub Subscription, cand Candidate, missing, have []int) bool {
	if cand.Season > 0 && sub.Season > 0 && cand.Season != sub.Season {
		return false
	}
	if complete(sub, missing) {
		return true
	}
	from, to := cand.EpisodeFrom, cand.EpisodeTo
	if from <= 0 && to <= 0 {
		// range0: missing known-empty (aired-complete counts;
		// a future episode re-searches fresh candidates) is
		// the only proof the pack is redundant.
		return missing != nil && len(missing) == 0
	}
	if from <= 0 {
		from = 1
	}
	if to <= 0 {
		to = from
	}
	if to < from {
		return false
	}
	present := make(map[int]bool, len(have))
	for _, ep := range have {
		if ep > 0 {
			present[ep] = true
		}
	}
	for ep := from; ep <= to; ep++ {
		if !present[ep] {
			return false
		}
	}
	return true
}

// CleanupZombiePaid voids zombie paid-confirmation candidates
// of following subscriptions and deletes expired TG
// pending-unlock stashes. It returns the total number of rows
// cleaned (voided candidates + deleted stash keys). A failure
// on one subscription does not stop the others; the joined
// error is returned alongside the count actually cleaned.
func (e *Engine) CleanupZombiePaid(ctx context.Context) (int, error) {
	rows, err := e.pool.Query(ctx, `
SELECT c.id, c.sub_id, c.title, c.season, c.episode_from, c.episode_to
FROM sub_candidates c
JOIN subscriptions s ON s.id = c.sub_id
WHERE s.status = 'following'
  AND c.status = 'pending'
  AND c.paid_notified_at IS NOT NULL
ORDER BY c.sub_id, c.id`)
	if err != nil {
		return 0, fmt.Errorf("subs: 查询僵尸待确认候选: %w", err)
	}
	bySub := map[int64][]Candidate{}
	var subOrder []int64
	for rows.Next() {
		var cand Candidate
		if err := rows.Scan(&cand.ID, &cand.SubID, &cand.Title,
			&cand.Season, &cand.EpisodeFrom, &cand.EpisodeTo); err != nil {
			rows.Close()
			return 0, fmt.Errorf("subs: 读取僵尸待确认候选: %w", err)
		}
		if _, seen := bySub[cand.SubID]; !seen {
			subOrder = append(subOrder, cand.SubID)
		}
		bySub[cand.SubID] = append(bySub[cand.SubID], cand)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("subs: 读取僵尸待确认候选: %w", err)
	}

	cleaned := 0
	var errs []error
	for _, subID := range subOrder {
		sub, err := e.Get(ctx, subID)
		if err != nil {
			errs = append(errs, fmt.Errorf("订阅 %d: %w", subID, err))
			continue
		}
		if sub.Status != StatusFollowing {
			continue // raced with a pause/done; leave it alone
		}
		// missingHaveSub applies the airing cap, so an
		// aired-complete subscription judges like checkOne.
		sub, missing, have, err := e.missingHaveSub(ctx, sub)
		if err != nil {
			errs = append(errs, fmt.Errorf("订阅 %d 缺集判断: %w", subID, err))
			continue
		}
		for _, cand := range bySub[subID] {
			if !zombiePaidCovered(sub, cand, missing, have) {
				continue
			}
			tag, err := e.pool.Exec(ctx, `
UPDATE sub_candidates
SET status = 'rejected', paid_notified_at = NULL, updated_at = now()
WHERE id = $1 AND status = 'pending' AND paid_notified_at IS NOT NULL`,
				cand.ID)
			if err != nil {
				errs = append(errs, fmt.Errorf("作废候选 %d: %w", cand.ID, err))
				continue
			}
			if tag.RowsAffected() > 0 {
				cleaned++
				slog.Default().Info("subs: 僵尸待确认自动作废（覆盖集已入库）",
					"sub", subID, "cand", cand.ID, "title", cand.Title,
					"episode_from", cand.EpisodeFrom, "episode_to", cand.EpisodeTo)
			}
		}
	}

	stash, err := e.cleanupExpiredPendingUnlock(ctx)
	cleaned += stash
	if err != nil {
		errs = append(errs, err)
	}
	return cleaned, errors.Join(errs...)
}

// pendingUnlockKeyPrefix mirrors tgbot.KeyPendingUnlock + "_"
// (tg_pending_unlock_<chatID>); subs must not import tgbot
// (tgbot imports subs), so the prefix is spelled out here.
const pendingUnlockKeyPrefix = "tg_pending_unlock_"

// pendingUnlockExpired reports whether a stashed pending-unlock
// JSON value is provably expired at now. The stash shape is
// tgbot.pendingUnlock: {"candidate":..., "chat_id":...,
// "expires_at":<unix seconds>}. An "ExpiresAt" field carrying
// unix seconds or an RFC3339 timestamp is also accepted.
// Anything unparseable, missing or zero is NOT expired — the
// row is left untouched rather than guessed at.
func pendingUnlockExpired(raw string, now time.Time) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	var stash struct {
		ExpiresAt    json.RawMessage `json:"expires_at"`
		ExpiresAtAlt json.RawMessage `json:"ExpiresAt"`
	}
	if err := json.Unmarshal([]byte(raw), &stash); err != nil {
		return false
	}
	field := stash.ExpiresAt
	if len(field) == 0 {
		field = stash.ExpiresAtAlt
	}
	if len(field) == 0 {
		return false
	}
	// Unix seconds (the production shape; mirrors tgbot's
	// takePending check now.Unix() > ExpiresAt).
	var unix int64
	if err := json.Unmarshal(field, &unix); err == nil {
		return unix > 0 && now.Unix() > unix
	}
	var secs float64
	if err := json.Unmarshal(field, &secs); err == nil {
		return secs > 0 && now.Unix() > int64(secs)
	}
	var text string
	if err := json.Unmarshal(field, &text); err == nil {
		text = strings.TrimSpace(text)
		if n, err := strconv.ParseInt(text, 10, 64); err == nil {
			return n > 0 && now.Unix() > n
		}
		if at, err := time.Parse(time.RFC3339, text); err == nil {
			return now.After(at)
		}
	}
	return false
}

// cleanupExpiredPendingUnlock deletes tg_pending_unlock_*
// settings rows whose stash JSON is expired. The delete is
// value-guarded (key + exact value read), so a fresh stash
// written between the read and the delete is never removed.
func (e *Engine) cleanupExpiredPendingUnlock(ctx context.Context) (int, error) {
	if e.pool == nil {
		return 0, nil
	}
	rows, err := e.pool.Query(ctx, `
SELECT key, value FROM settings
WHERE key LIKE $1 AND value <> ''`, pendingUnlockKeyPrefix+"%")
	if err != nil {
		return 0, fmt.Errorf("subs: 查询 TG 待确认暂存: %w", err)
	}
	type stashRow struct{ key, value string }
	var stashes []stashRow
	for rows.Next() {
		var r stashRow
		if err := rows.Scan(&r.key, &r.value); err != nil {
			rows.Close()
			return 0, fmt.Errorf("subs: 读取 TG 待确认暂存: %w", err)
		}
		// LIKE treats _ as a wildcard; require the literal
		// prefix so a lookalike key is never touched.
		if strings.HasPrefix(r.key, pendingUnlockKeyPrefix) {
			stashes = append(stashes, r)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("subs: 读取 TG 待确认暂存: %w", err)
	}

	now := e.now()
	cleaned := 0
	var errs []error
	for _, r := range stashes {
		if !pendingUnlockExpired(r.value, now) {
			continue
		}
		tag, err := e.pool.Exec(ctx,
			`DELETE FROM settings WHERE key = $1 AND value = $2`,
			r.key, r.value)
		if err != nil {
			errs = append(errs, fmt.Errorf("删除过期 TG 待确认暂存 %s: %w", r.key, err))
			continue
		}
		if tag.RowsAffected() > 0 {
			cleaned++
			if e.settings != nil {
				e.settings.Invalidate(r.key)
			}
			slog.Default().Info("subs: 过期 TG 待确认暂存已清理", "key", r.key)
		}
	}
	return cleaned, errors.Join(errs...)
}
