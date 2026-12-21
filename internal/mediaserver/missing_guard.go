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
//   - Integrity gate (media_missing_integrity_gate, default
//     on): before any increment/delete, an independent
//     path-only re-enumeration must reproduce the first
//     enumeration's SHA-256 fingerprint exactly — the
//     strm-gen rule (sync deletion only on a .sha256-verified
//     tree; unverified: generate only, never delete) adapted
//     to a local STRM root, where the "tree" is the walk
//     itself. Mismatch (mount flapping, concurrent archive
//     writes, silently partial listing) pauses accounting
//     for that pass with a note + Warn + audit; ingest of
//     what was seen already happened. The fingerprint is
//     also stored in library_roots.snapshot (enum_sha256)
//     as the pass's manifest checksum.
//   - Operator pause (media_missing_delete_paused=1) freezes
//     accounting entirely for investigation of a mass-missing
//     cohort; see missingDeletePaused.
//   - Settle delay (media_missing_settle_hours, default 24,
//     0 = off): deletion additionally requires the streak to
//     have aged at least that long since first marking
//     (missing_since). Counting rounds may still advance, so a
//     source that comes back within the window (mount restored,
//     cloud listing fixed) resets the streak before anything is
//     deleted. Legacy streaks with missing_since NULL (unknown
//     age) are stamped at their next counting round and settle
//     from there — unknown age never reads as "old enough".
//   - Source unreachable freezes accounting: a root that
//     cannot be stat'ed/walked fails the scan before
//     applyMissing, any enumeration error poisons the pass
//     (zero increments, zero deletions), and an empty
//     enumeration over a non-empty root is a bad mount, not a
//     mass deletion (all in scanner.go).
//   - Empty-mount protection already existed (zero files seen
//     while items exist skips accounting); it is kept in
//     applyMissing and the baseline is not updated by such a
//     pass, so a remount compares against the pre-outage size.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/boolx"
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

// DefaultMissingSettleHours is the settle delay used when
// media_missing_settle_hours is unset or unparseable.
const DefaultMissingSettleHours = 24

// maxMissingSettleHours caps the setting (settingsapi validates
// 0..8760; the cap here keeps a hand-edited value from producing
// an absurd interval).
const maxMissingSettleHours = 8760

// parseMissingSettleHours parses media_missing_settle_hours:
// empty/unparseable/negative -> default 24h (fail safe toward
// waiting, never toward deleting sooner); explicit 0 disables
// the settle delay.
func parseMissingSettleHours(v string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return DefaultMissingSettleHours * time.Hour
	}
	if n > maxMissingSettleHours {
		n = maxMissingSettleHours
	}
	return time.Duration(n) * time.Hour
}

// missingSettle reads the settle delay. A settings read failure
// also yields the default (parse of ""), so deletion waits.
func (s *Service) missingSettle(ctx context.Context) time.Duration {
	if s.settings == nil {
		return DefaultMissingSettleHours * time.Hour
	}
	v, _ := s.settings.Get(ctx, "media_missing_settle_hours", "")
	return parseMissingSettleHours(v)
}

// missingDeletePaused is the operator kill switch
// (media_missing_delete_paused=1): missing accounting freezes
// entirely — no round increments, no deletions — until the
// operator turns it off. Used when a mass-missing cohort needs
// investigation before the two-round rule may delete it; the
// streaks keep their age, so resuming converges normally.
func (s *Service) missingDeletePaused(ctx context.Context) bool {
	if s.settings == nil {
		return true // fail closed: cannot prove deletion is allowed
	}
	v, err := s.settings.Get(ctx, "media_missing_delete_paused", "")
	if err != nil {
		// Fail closed: a settings read failure must not read
		// as "not paused" and let deletion proceed while the
		// operator believes it is frozen (audit P3 纵深).
		s.log.Warn("missing-delete pause setting unreadable; "+
			"treating as paused", "err", err)
		return true
	}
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

// enumFingerprint is the enumeration manifest checksum: SHA-256
// over the sorted media-file paths, one per line. Presence is
// what missing accounting relies on, so paths alone are hashed
// (size/mtime churn must not trip the gate).
func enumFingerprint(files []fileEntry) string {
	paths := make([]string, 0, len(files))
	for _, f := range files {
		paths = append(paths, f.path)
	}
	return enumPathsFingerprint(paths)
}

func enumPathsFingerprint(paths []string) string {
	sorted := append([]string(nil), paths...)
	sort.Strings(sorted)
	h := sha256.New()
	for _, p := range sorted {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// missingIntegrityGateEnabled reads
// media_missing_integrity_gate (default on; only an explicit
// off value disables the re-enumeration check).
func (s *Service) missingIntegrityGateEnabled(ctx context.Context) bool {
	v, _ := s.settings.Get(ctx, "media_missing_integrity_gate", "")
	return boolx.Parse(v, true)
}

// verifyEnumIntegrity re-enumerates the root (path-only) and
// compares fingerprints. ok=false carries the operator note;
// the trip is logged and audited here.
func (s *Service) verifyEnumIntegrity(ctx context.Context, root Root,
	files []fileEntry) (ok bool, note string) {
	return s.verifyEnumIntegrityFor(ctx, LibraryMixed, root, files)
}

// verifyEnumIntegrityFor re-enumerates with the same library
// predicate the scan used, so the fingerprint comparison is
// apples-to-apples for music/audiobook/mixed roots alike.
func (s *Service) verifyEnumIntegrityFor(ctx context.Context, libType string, root Root,
	files []fileEntry) (ok bool, note string) {
	want := enumFingerprint(files)
	paths, walkErrs, walkErr := enumerateRootPaths(root.Path, libType)
	got := enumPathsFingerprint(paths)
	if walkErr == nil && walkErrs == 0 && got == want {
		return true, ""
	}
	reason := fmt.Sprintf(
		"枚举完整性校验未通过（首轮 %d 个文件，复核 %d 个，指纹不一致），"+
			"本轮只入库、未做缺失/删除判定", len(files), len(paths))
	if walkErr != nil || walkErrs > 0 {
		reason = fmt.Sprintf(
			"枚举完整性校验未通过（复核枚举 %d 个错误），"+
				"本轮只入库、未做缺失/删除判定", walkErrs)
		if walkErr != nil {
			reason += "：" + walkErr.Error()
		}
	}
	s.log.Warn("missing integrity gate tripped; accounting paused",
		"root", root.Path, "seen", len(files), "verify_seen", len(paths),
		"enum_sha256", want, "verify_sha256", got,
		"walk_errs", walkErrs, "walk_err", walkErr)
	_ = store.WriteAudit(ctx, s.pool, "system",
		"media_missing_integrity_gate_tripped", "library_root",
		strconv.FormatInt(root.ID, 10), map[string]any{
			"root": root.Path, "seen": len(files),
			"verify_seen": len(paths), "enum_sha256": want,
			"verify_sha256": got, "walk_errs": walkErrs,
		})
	return false, reason
}
