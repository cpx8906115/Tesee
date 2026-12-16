package mediaserver

// Missing-accounting guards (B-group round 2), layered on the
// two-round rule in scanner.go:
//
//   - Minimum interval between counting rounds: an item's
//     missing streak (items.missing_since, stamped when rounds
//     goes 0 -> 1) must age at least
//     media_missing_min_interval_minutes (default 60, 0 = off)
//     before the next round may increment/delete it. Back-to-back
//     scans (manual double-scan, post-archive scan right after
//     the daily scan) therefore cannot delete. Legacy/imported
//     streaks (missing_since NULL, unknown age) converge as
//     before.
//   - Enumeration drop / missing surge guard: a complete
//     enumeration that suddenly sees far fewer files than the
//     root's baseline (partial mount, truncated cloud listing),
//     or where missing candidates outnumber seen files, pauses
//     missing accounting for that pass and alerts (Warn log +
//     scan-run note + audit_log). It converges only when a later
//     complete enumeration, at least the minimum interval after
//     the trip, confirms a similar size — or the enumeration
//     recovers toward the baseline, which clears the guard.
//   - Operator pause (media_missing_delete_paused=1) freezes
//     accounting entirely for investigation of a mass-missing
//     cohort; see missingDeletePaused.
//   - Empty-mount protection already existed (zero files seen
//     while items exist skips accounting); it is kept in
//     applyMissing and the baseline is not updated by such a
//     pass, so a remount compares against the pre-outage size.

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/internal/store"
)

const (
	// Drop guard only arms on roots with a meaningful baseline;
	// small roots converge under the two-round rule alone.
	missingGuardMinBaseline = 50
	// Trip when seen drops below half the baseline...
	missingGuardDropRatio = 0.5
	// ...or missing candidates reach this many and outnumber seen.
	missingGuardMinSurge = 50
)

// missingMinInterval reads the setting (minutes; default 60).
func (s *Service) missingMinInterval(ctx context.Context) time.Duration {
	v, _ := s.settings.Get(ctx, "media_missing_min_interval_minutes", "")
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
		return time.Duration(n) * time.Minute
	}
	return time.Hour
}

// missingDeletePaused is the operator kill switch
// (media_missing_delete_paused=1): missing accounting freezes
// entirely — no round increments, no deletions — until the
// operator turns it off. Used when a mass-missing cohort needs
// investigation before the two-round rule may delete it; the
// streaks keep their age, so resuming converges normally.
func (s *Service) missingDeletePaused(ctx context.Context) bool {
	v, _ := s.settings.Get(ctx, "media_missing_delete_paused", "")
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "y", "on", "t":
		return true
	}
	return false
}

type missingGuardState struct {
	baseline  int
	guardSeen int
	guardAt   *time.Time
}

// checkMissingGuard evaluates the drop/surge guard for one
// complete enumeration. pause=true means: do not increment or
// delete this pass. Guard state transitions are persisted here;
// the baseline itself only moves in recordEnumBaseline after a
// pass that actually ran accounting.
func (s *Service) checkMissingGuard(ctx context.Context, root Root,
	seen *scanSeenTable, seenCount int, rootPath, prefix string) (pause bool, note string) {
	var st missingGuardState
	if err := s.pool.QueryRow(ctx, `
SELECT last_enum_seen, missing_guard_seen, missing_guard_at
FROM library_roots WHERE id=$1`, root.ID).
		Scan(&st.baseline, &st.guardSeen, &st.guardAt); err != nil {
		// Guard state unreadable: fail safe, skip accounting.
		s.log.Warn("missing guard state unreadable; accounting skipped",
			"root", root.Path, "err", err)
		return true, "missing guard state unreadable; accounting skipped"
	}

	// Missing candidates: under-root items absent from this
	// enumeration with no seen child protecting them (the same
	// set the increment would touch).
	var candidates int
	if err := seen.conn.QueryRow(ctx, `
SELECT count(*) FROM items i
WHERE i.root_id=$1
  AND (i.path = $2 OR starts_with(i.path, $3))
  AND NOT EXISTS (SELECT 1 FROM `+seen.name+` t WHERE t.path=i.path)
  AND NOT EXISTS (SELECT 1 FROM items c
    JOIN `+seen.name+` t ON t.path=c.path
    WHERE c.root_id=$1 AND (c.parent_id=i.id OR c.series_id=i.id))`,
		root.ID, rootPath, prefix).Scan(&candidates); err != nil {
		s.log.Warn("missing candidate count failed; accounting skipped",
			"root", root.Path, "err", err)
		return true, "missing candidate count failed; accounting skipped"
	}

	dropTrip := st.baseline >= missingGuardMinBaseline &&
		float64(seenCount) < float64(st.baseline)*missingGuardDropRatio
	surgeTrip := candidates >= missingGuardMinSurge && candidates > seenCount
	if !dropTrip && !surgeTrip {
		if st.guardSeen >= 0 {
			// Enumeration recovered; clear the guard.
			s.execLog(ctx, `
UPDATE library_roots SET missing_guard_seen=-1, missing_guard_at=NULL
WHERE id=$1`, root.ID)
			s.log.Info("missing guard cleared (enumeration recovered)",
				"root", root.Path, "seen", seenCount, "baseline", st.baseline)
		}
		return false, ""
	}

	reason := fmt.Sprintf(
		"枚举骤降保护：本轮枚举 %d 个文件（基线 %d，missing 候选 %d），暂停 missing 判定",
		seenCount, st.baseline, candidates)
	interval := s.missingMinInterval(ctx)
	if st.guardSeen >= 0 && st.guardAt != nil {
		tolerance := st.guardSeen / 10
		if tolerance < 5 {
			tolerance = 5
		}
		similar := seenCount-st.guardSeen <= tolerance &&
			st.guardSeen-seenCount <= tolerance
		if similar && time.Since(*st.guardAt) >= interval {
			// A second complete enumeration, spaced by the
			// minimum interval, confirms the new size: this is
			// a real mass removal, converge normally.
			s.log.Warn("missing guard confirmed by spaced enumeration; "+
				"accounting resumes", "root", root.Path,
				"seen", seenCount, "baseline", st.baseline,
				"candidates", candidates)
			_ = store.WriteAudit(ctx, s.pool, "system",
				"media_missing_guard_confirmed", "library_root",
				strconv.FormatInt(root.ID, 10), map[string]any{
					"root": root.Path, "seen": seenCount,
					"baseline": st.baseline, "candidates": candidates,
				})
			return false, reason + "；间隔后复核枚举确认，恢复判定"
		}
		if similar {
			return true, reason + fmt.Sprintf(
				"；等待至少 %s 后复核枚举确认", interval)
		}
		// Size moved materially again: restart the confirmation
		// clock from this observation.
		s.execLog(ctx, `
UPDATE library_roots SET missing_guard_seen=$2, missing_guard_at=now()
WHERE id=$1`, root.ID, seenCount)
		s.alertMissingGuard(ctx, root, seenCount, st.baseline, candidates)
		return true, reason + "；枚举量仍在变化，重新计时确认"
	}

	// First trip: record the observation and alert.
	s.execLog(ctx, `
UPDATE library_roots SET missing_guard_seen=$2, missing_guard_at=now()
WHERE id=$1`, root.ID, seenCount)
	s.alertMissingGuard(ctx, root, seenCount, st.baseline, candidates)
	return true, reason + "；等待间隔后复核枚举确认（防挂载/列举异常误删）"
}

func (s *Service) alertMissingGuard(ctx context.Context, root Root,
	seenCount, baseline, candidates int) {
	s.log.Warn("missing guard tripped; accounting paused",
		"root", root.Path, "seen", seenCount,
		"baseline", baseline, "candidates", candidates)
	_ = store.WriteAudit(ctx, s.pool, "system",
		"media_missing_guard_tripped", "library_root",
		strconv.FormatInt(root.ID, 10), map[string]any{
			"root": root.Path, "seen": seenCount,
			"baseline": baseline, "candidates": candidates,
		})
}

// recordEnumBaseline stores a complete enumeration's size as the
// new baseline and clears any guard state. Only called after a
// pass that ran missing accounting (never for poisoned/empty/
// guard-paused passes).
func (s *Service) recordEnumBaseline(ctx context.Context,
	rootID int64, seenCount int) {
	s.execLog(ctx, `
UPDATE library_roots SET last_enum_seen=$2, last_enum_at=now(),
  missing_guard_seen=-1, missing_guard_at=NULL
WHERE id=$1`, rootID, seenCount)
}
