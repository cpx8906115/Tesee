package mediaserver

// Missing guard tests (min interval + enumeration drop/surge),
// real PostgreSQL via the missing fixture.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Back-to-back scans must not delete: the second counting round
// is held until the streak ages past the minimum interval.
func TestMissingMinIntervalHoldsSecondRound(t *testing.T) {
	f := newMissingFixture(t)
	ctx := context.Background()
	_ = f.settings.Set(ctx, "media_missing_min_interval_minutes", "60")
	f.write(t, "保留片 (2024).mkv")
	target := f.write(t, "目标片 (2023).mkv")
	f.scan(t)

	_ = os.Remove(target)
	run := f.scan(t)
	if run.Missing != 1 || run.Removed != 0 {
		t.Fatalf("round1 missing=%d removed=%d", run.Missing, run.Removed)
	}
	// The just-counted round-1 row must not be reported as held
	// by the interval gate (held is counted before increment).
	if strings.Contains(run.Error, "未满最小间隔") {
		t.Fatalf("round1 note falsely claims held: %q", run.Error)
	}
	run = f.scan(t) // immediate re-scan: held
	if run.Removed != 0 {
		t.Fatalf("immediate round2 removed=%d, want held", run.Removed)
	}
	if !strings.Contains(run.Error, "未满最小间隔") {
		t.Fatalf("held note = %q", run.Error)
	}
	if rounds, ok := f.itemState(t, target); !ok || rounds != 1 {
		t.Fatalf("held rounds=%d exists=%v, want 1/true", rounds, ok)
	}
	// Age the streak past the interval: next complete
	// enumeration deletes.
	if _, err := f.st.Pool().Exec(ctx, `
UPDATE items SET missing_since=now()-interval '2 hours'
WHERE root_id=$1 AND path=$2`, f.root.ID, target); err != nil {
		t.Fatal(err)
	}
	run = f.scan(t)
	if run.Removed != 1 {
		t.Fatalf("aged round removed=%d, want 1", run.Removed)
	}
	if _, ok := f.itemState(t, target); ok {
		t.Fatal("item not deleted after interval elapsed")
	}
}

// Enumeration collapse vs baseline pauses accounting + alerts;
// a spaced re-enumeration confirming the size resumes it.
func TestMissingDropGuardPausesThenConfirms(t *testing.T) {
	f := newMissingFixture(t)
	ctx := context.Background()
	_ = f.settings.Set(ctx, "media_missing_min_interval_minutes", "60")
	var paths []string
	for i := 0; i < 60; i++ {
		paths = append(paths, f.write(t,
			fmt.Sprintf("片%02d (2024).mkv", i)))
	}
	run := f.scan(t)
	if run.Seen != 60 {
		t.Fatalf("baseline scan seen=%d", run.Seen)
	}
	// Collapse: 40 of 60 vanish at once (partial mount shape).
	for _, p := range paths[:40] {
		_ = os.Remove(p)
	}
	run = f.scan(t)
	if run.Missing != 0 || run.Removed != 0 {
		t.Fatalf("guard pass missing=%d removed=%d, want paused",
			run.Missing, run.Removed)
	}
	if !strings.Contains(run.Error, "枚举骤降保护") {
		t.Fatalf("guard note = %q", run.Error)
	}
	if rounds, ok := f.itemState(t, paths[0]); !ok || rounds != 0 {
		t.Fatalf("guard touched rounds=%d exists=%v", rounds, ok)
	}
	var audits int
	if err := f.st.Pool().QueryRow(ctx, `
SELECT count(*) FROM audit_log
WHERE action='media_missing_guard_tripped'`).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("guard audit rows=%d err=%v, want 1", audits, err)
	}
	// Immediate re-scan: still paused (confirmation must be spaced).
	run = f.scan(t)
	if run.Missing != 0 || run.Removed != 0 {
		t.Fatalf("unspaced confirm missing=%d removed=%d", run.Missing, run.Removed)
	}
	// Space the confirmation: accounting resumes (round 1).
	if _, err := f.st.Pool().Exec(ctx, `
UPDATE library_roots SET missing_guard_at=now()-interval '2 hours'
WHERE id=$1`, f.root.ID); err != nil {
		t.Fatal(err)
	}
	run = f.scan(t)
	if run.Missing != 40 || run.Removed != 0 {
		t.Fatalf("confirmed pass missing=%d removed=%d, want 40/0",
			run.Missing, run.Removed)
	}
	// Age streaks: deletion converges.
	if _, err := f.st.Pool().Exec(ctx, `
UPDATE items SET missing_since=now()-interval '2 hours'
WHERE root_id=$1 AND missing_rounds>0`, f.root.ID); err != nil {
		t.Fatal(err)
	}
	run = f.scan(t)
	if run.Removed != 40 {
		t.Fatalf("converge removed=%d, want 40", run.Removed)
	}
}

// Missing candidates outnumbering seen files pauses accounting
// even without a baseline (imported-stock shape).
func TestMissingSurgeGuardPauses(t *testing.T) {
	f := newMissingFixture(t)
	f.write(t, "唯一片 (2024).mkv")
	for i := 0; i < 60; i++ {
		f.insertItem(t, filepath.Join(f.dir,
			fmt.Sprintf("幽灵%02d (2020).mkv", i)), 0, 0)
	}
	run := f.scan(t)
	if run.Missing != 0 || run.Removed != 0 {
		t.Fatalf("surge pass missing=%d removed=%d, want paused",
			run.Missing, run.Removed)
	}
	if !strings.Contains(run.Error, "枚举骤降保护") {
		t.Fatalf("surge note = %q", run.Error)
	}
}

// Operator pause freezes missing accounting entirely (no
// increment, no delete) until turned off; streaks keep their
// age so resuming converges under the normal rules.
func TestMissingDeletePausedFreezes(t *testing.T) {
	f := newMissingFixture(t)
	ctx := context.Background()
	f.write(t, "保留片 (2024).mkv")
	target := f.write(t, "目标片 (2023).mkv")
	f.scan(t)
	_ = os.Remove(target)
	_ = f.settings.Set(ctx, "media_missing_delete_paused", "1")
	for i := 0; i < 2; i++ {
		run := f.scan(t)
		if run.Missing != 0 || run.Removed != 0 {
			t.Fatalf("paused pass %d missing=%d removed=%d",
				i, run.Missing, run.Removed)
		}
		if !strings.Contains(run.Error, "缺失删除已暂停") {
			t.Fatalf("paused note = %q", run.Error)
		}
		if rounds, ok := f.itemState(t, target); !ok || rounds != 0 {
			t.Fatalf("paused rounds=%d exists=%v, want 0/true", rounds, ok)
		}
	}
	_ = f.settings.Set(ctx, "media_missing_delete_paused", "0")
	run := f.scan(t)
	if run.Missing != 1 || run.Removed != 0 {
		t.Fatalf("resumed round1 missing=%d removed=%d",
			run.Missing, run.Removed)
	}
}

// Integrity gate: the re-enumeration fingerprint must reproduce
// the first enumeration exactly, otherwise accounting pauses
// (ingest-only). Unit-level: a first enumeration containing a
// path that is not on disk (partial/flapping listing shape)
// trips; a faithful enumeration passes; hidden/sample files are
// excluded from both sides identically.
func TestEnumIntegrityGateVerify(t *testing.T) {
	dir := t.TempDir()
	for _, rel := range []string{
		"片A (2024).mkv", "剧/片B S01E01.strm",
		".hidden.mkv", "片C (2024).1080p.sample.mkv",
	} {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files, walkErrs, _, err := enumerateRoot(dir)
	if err != nil || walkErrs != 0 || len(files) != 2 {
		t.Fatalf("enumerate files=%d errs=%d err=%v", len(files), walkErrs, err)
	}
	f := newMissingFixture(t)
	root := Root{ID: f.root.ID, Path: dir}
	if ok, note := f.svc.verifyEnumIntegrity(
		context.Background(), root, files); !ok {
		t.Fatalf("faithful enumeration tripped gate: %q", note)
	}
	// Ghost path in the first enumeration (listing saw a file
	// the re-enumeration cannot reproduce): gate trips, note
	// says ingest-only, audit row written.
	ghost := append(append([]fileEntry(nil), files...),
		fileEntry{path: filepath.Join(dir, "幽灵 (2020).mkv")})
	ok, note := f.svc.verifyEnumIntegrity(
		context.Background(), root, ghost)
	if ok || !strings.Contains(note, "完整性校验未通过") ||
		!strings.Contains(note, "只入库") {
		t.Fatalf("ghost enumeration ok=%v note=%q", ok, note)
	}
	var audits int
	if err := f.st.Pool().QueryRow(context.Background(), `
SELECT count(*) FROM audit_log
WHERE action='media_missing_integrity_gate_tripped'`).
		Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("gate audit rows=%d err=%v, want 1", audits, err)
	}
	// Fingerprint is order-insensitive and path-sensitive.
	a := enumPathsFingerprint([]string{"/a", "/b"})
	b := enumPathsFingerprint([]string{"/b", "/a"})
	c := enumPathsFingerprint([]string{"/a", "/c"})
	if a != b || a == c || len(a) != 64 {
		t.Fatalf("fingerprint a=%s b=%s c=%s", a, b, c)
	}
}

// Gate default-on, explicit off disables; with the gate on a
// stable root still converges missing deletion end to end, and
// the scan snapshot carries the enumeration fingerprint.
func TestMissingIntegrityGateDefaultAndConverge(t *testing.T) {
	f := newMissingFixture(t)
	ctx := context.Background()
	if !f.svc.missingIntegrityGateEnabled(ctx) {
		t.Fatal("gate must default on")
	}
	_ = f.settings.Set(ctx, "media_missing_integrity_gate", "0")
	if f.svc.missingIntegrityGateEnabled(ctx) {
		t.Fatal("explicit 0 must disable gate")
	}
	_ = f.settings.Set(ctx, "media_missing_integrity_gate", "1")
	f.write(t, "保留片 (2024).mkv")
	target := f.write(t, "目标片 (2023).mkv")
	f.scan(t)
	var snap string
	if err := f.st.Pool().QueryRow(ctx,
		`SELECT snapshot::text FROM library_roots WHERE id=$1`,
		f.root.ID).Scan(&snap); err != nil ||
		!strings.Contains(snap, "enum_sha256") {
		t.Fatalf("snapshot=%q err=%v, want enum_sha256", snap, err)
	}
	_ = os.Remove(target)
	if run := f.scan(t); run.Missing != 1 || run.Removed != 0 {
		t.Fatalf("round1 missing=%d removed=%d", run.Missing, run.Removed)
	}
	if run := f.scan(t); run.Removed != 1 {
		t.Fatalf("round2 removed=%d, want 1 (gate on, stable root)",
			run.Removed)
	}
}

// Settle-delay parsing: unset/unparseable/negative fail safe to
// the 24h default; explicit 0 disables; huge values cap.
func TestParseMissingSettleHours(t *testing.T) {
	cases := map[string]time.Duration{
		"":      24 * time.Hour,
		"abc":   24 * time.Hour,
		"1.5":   24 * time.Hour,
		"-3":    24 * time.Hour,
		"0":     0,
		"24":    24 * time.Hour,
		" 48 ":  48 * time.Hour,
		"99999": maxMissingSettleHours * time.Hour,
	}
	for in, want := range cases {
		if got := parseMissingSettleHours(in); got != want {
			t.Errorf("parseMissingSettleHours(%q)=%s, want %s", in, got, want)
		}
	}
}

// Settle delay: rounds may converge (1 -> 2) inside the window,
// but deletion waits until the streak ages past
// media_missing_settle_hours since first marking.
func TestMissingSettleDelayHoldsDeletion(t *testing.T) {
	f := newMissingFixture(t)
	ctx := context.Background()
	_ = f.settings.Set(ctx, "media_missing_settle_hours", "24")
	f.write(t, "保留片 (2024).mkv")
	target := f.write(t, "目标片 (2023).mkv")
	f.scan(t)

	_ = os.Remove(target)
	if run := f.scan(t); run.Missing != 1 || run.Removed != 0 {
		t.Fatalf("round1 missing=%d removed=%d", run.Missing, run.Removed)
	}
	// Round 2 converges the count but the settle delay holds
	// the deletion, and the note says so.
	run := f.scan(t)
	if run.Removed != 0 {
		t.Fatalf("settle-held removed=%d, want 0", run.Removed)
	}
	if !strings.Contains(run.Error, "延迟结算") {
		t.Fatalf("settle note = %q", run.Error)
	}
	if rounds, ok := f.itemState(t, target); !ok || rounds != 2 {
		t.Fatalf("settle-held rounds=%d exists=%v, want 2/true", rounds, ok)
	}
	// Still held on repeat scans inside the window.
	if run := f.scan(t); run.Removed != 0 {
		t.Fatalf("repeat settle-held removed=%d", run.Removed)
	}
	// Age the streak past the settle delay: deletion proceeds.
	if _, err := f.st.Pool().Exec(ctx, `
UPDATE items SET missing_since=now()-interval '25 hours'
WHERE root_id=$1 AND path=$2`, f.root.ID, target); err != nil {
		t.Fatal(err)
	}
	if run := f.scan(t); run.Removed != 1 {
		t.Fatalf("settled removed=%d, want 1", run.Removed)
	}
	if _, ok := f.itemState(t, target); ok {
		t.Fatal("item not deleted after settle delay elapsed")
	}
}

// Legacy streaks (missing_since NULL, unknown age) are stamped
// at their next counting round and settle from there — unknown
// age never reads as old enough to delete.
func TestMissingSettleLegacyNullStreak(t *testing.T) {
	f := newMissingFixture(t)
	ctx := context.Background()
	_ = f.settings.Set(ctx, "media_missing_settle_hours", "24")
	f.write(t, "保留片 (2024).mkv")
	ghost := filepath.Join(f.dir, "存量缺失 (2020).mkv")
	f.insertItem(t, ghost, 1, 0) // rounds=1, missing_since NULL

	run := f.scan(t)
	if run.Removed != 0 {
		t.Fatalf("legacy NULL removed=%d, want settle-held", run.Removed)
	}
	var stamped bool
	if err := f.st.Pool().QueryRow(ctx, `
SELECT missing_since IS NOT NULL FROM items
WHERE root_id=$1 AND path=$2`, f.root.ID, ghost).Scan(&stamped); err != nil || !stamped {
		t.Fatalf("legacy streak stamped=%v err=%v, want true", stamped, err)
	}
	if rounds, ok := f.itemState(t, ghost); !ok || rounds != 2 {
		t.Fatalf("legacy rounds=%d exists=%v, want 2/true", rounds, ok)
	}
	if _, err := f.st.Pool().Exec(ctx, `
UPDATE items SET missing_since=now()-interval '25 hours'
WHERE root_id=$1 AND path=$2`, f.root.ID, ghost); err != nil {
		t.Fatal(err)
	}
	if run := f.scan(t); run.Removed != 1 {
		t.Fatalf("legacy settled removed=%d, want 1", run.Removed)
	}
}

// Source unreachable freezes accounting: the root directory
// vanishing (unmounted) fails the scan with zero increments
// and zero deletions, even for a fully-aged doomed streak.
func TestMissingRootUnreachableFreezes(t *testing.T) {
	f := newMissingFixture(t)
	ctx := context.Background()
	f.write(t, "保留片 (2024).mkv")
	target := f.write(t, "目标片 (2023).mkv")
	f.scan(t)
	_ = os.Remove(target)
	if run := f.scan(t); run.Missing != 1 {
		t.Fatalf("round1 missing=%d", run.Missing)
	}
	// Fully aged + converged: would delete on any clean pass.
	if _, err := f.st.Pool().Exec(ctx, `
UPDATE items SET missing_rounds=2,
  missing_since=now()-interval '72 hours'
WHERE root_id=$1 AND path=$2`, f.root.ID, target); err != nil {
		t.Fatal(err)
	}
	// Root becomes unreachable (mount gone).
	if err := os.RemoveAll(f.dir); err != nil {
		t.Fatal(err)
	}
	runs, err := f.svc.ScanLibrary(ctx, f.libID, ScanOptions{})
	if err == nil {
		t.Fatal("unreachable root scan should error")
	}
	if len(runs) != 1 || runs[0].Missing != 0 || runs[0].Removed != 0 {
		t.Fatalf("unreachable runs=%+v, want zero missing/removed", runs)
	}
	if rounds, ok := f.itemState(t, target); !ok || rounds != 2 {
		t.Fatalf("frozen rounds=%d exists=%v, want 2/true", rounds, ok)
	}
}
