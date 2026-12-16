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
