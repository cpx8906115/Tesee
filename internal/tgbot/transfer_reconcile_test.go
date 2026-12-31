package tgbot

// A1 pending-transfer reconciler tests (real PG; skip without
// TESEA_TEST_DATABASE_URL).

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
)

func seedPending(t *testing.T, w *linkWiring, key, link string,
	expected []string, age time.Duration) {
	t.Helper()
	ctx := context.Background()
	detail := mustJSON(map[string]any{
		"detail": "pending", "landed": []string{}, "expected": expected})
	if _, err := w.store.Pool().Exec(ctx, `
INSERT INTO transfer_records(source, drive, resource_key, title,
  target_path, status, detail, idem_key, created_at, updated_at)
VALUES('subs-auto','115',$1,'某剧','最近接收','pending',$2::jsonb,$3,
  now()-$4::interval, now()-$4::interval)`,
		link, detail, key, age.String()); err != nil {
		t.Fatal(err)
	}
}

func rowStatus(t *testing.T, w *linkWiring, key string) string {
	t.Helper()
	var st string
	if err := w.store.Pool().QueryRow(context.Background(),
		`SELECT status FROM transfer_records WHERE idem_key=$1`, key).
		Scan(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

// Landed pending row: reconciler marks ok; a resubmit after
// 30m reuses it instead of re-transferring the whole pack.
func TestReconcilePendingLandedMarksOK(t *testing.T) {
	w := openWiring(t)
	ctx := context.Background()
	link := "https://115.com/s/recon1"
	seedPending(t, w, "115:recon1", link,
		[]string{"某剧.S01E01.mkv", "某剧.S01E02.mkv"}, 40*time.Minute)
	w.listTargetNamesFunc = func(_ context.Context, pan, target string) ([]string, error) {
		return []string{"某剧.S01E01.mkv", "某剧.S01E02.mkv", "别的.mkv"}, nil
	}
	var calls atomic.Int32
	w.transferFunc = func(_ context.Context, pan, l string) (drives.TransferResult, error) {
		calls.Add(1)
		return drives.TransferResult{OK: true}, nil
	}
	marked, err := (&LinkService{w: w}).ReconcilePendingTransfers(ctx)
	if err != nil || marked != 1 {
		t.Fatalf("reconcile marked=%d err=%v, want 1,nil", marked, err)
	}
	if st := rowStatus(t, w, "115:recon1"); st != "ok" {
		t.Fatalf("row status=%q, want ok", st)
	}
	res, err := w.transfer(ctx, Kind115, link, "某剧", "manual")
	if err != nil || !res.OK || !res.Reused {
		t.Fatalf("resubmit = %+v err=%v, want reused ok", res, err)
	}
	if calls.Load() != 0 {
		t.Fatalf("upstream calls=%d, want 0 (no whole-pack re-transfer)", calls.Load())
	}
}

// Archive-record evidence counts even when the landing dir no
// longer holds the files (already staged/archived away).
func TestReconcilePendingArchiveEvidence(t *testing.T) {
	w := openWiring(t)
	ctx := context.Background()
	link := "https://115.com/s/recon2"
	seedPending(t, w, "115:recon2", link, []string{"某剧包"}, 40*time.Minute)
	w.listTargetNamesFunc = func(_ context.Context, pan, target string) ([]string, error) {
		return nil, nil // landing dir empty: already moved on
	}
	if _, err := w.store.Pool().Exec(ctx, `
INSERT INTO archive_records(source, drive, title, target_path, status, source_path)
VALUES('poll','p115','某剧','/媒体/某剧/某剧.S01E01.mkv','success',
  '/CloudNAS/115open/最近接收/某剧包/某剧.S01E01.mkv')`); err != nil {
		t.Fatal(err)
	}
	marked, err := (&LinkService{w: w}).ReconcilePendingTransfers(ctx)
	if err != nil || marked != 1 || rowStatus(t, w, "115:recon2") != "ok" {
		t.Fatalf("marked=%d err=%v status=%q", marked, err, rowStatus(t, w, "115:recon2"))
	}
}

// Stale pending positively not landed: reclaim + execute.
// Inconclusive (listing failure): stay pending, no execution.
func TestStalePendingReclaimOnlyWhenNotLanded(t *testing.T) {
	w := openWiring(t)
	ctx := context.Background()
	var calls atomic.Int32
	w.transferFunc = func(_ context.Context, pan, l string) (drives.TransferResult, error) {
		calls.Add(1)
		return drives.TransferResult{OK: true, TargetDir: "最近接收",
			LandedNames: []string{"a.mkv"}, ExpectedNames: []string{"a.mkv"}}, nil
	}
	// Not landed.
	seedPending(t, w, "115:recon3", "https://115.com/s/recon3",
		[]string{"a.mkv"}, 40*time.Minute)
	w.listTargetNamesFunc = func(_ context.Context, pan, target string) ([]string, error) {
		return []string{"无关.mkv"}, nil
	}
	res, err := w.transfer(ctx, Kind115, "https://115.com/s/recon3", "", "manual")
	if err != nil || !res.OK || calls.Load() != 1 {
		t.Fatalf("not-landed reclaim res=%+v err=%v calls=%d", res, err, calls.Load())
	}
	// Inconclusive.
	seedPending(t, w, "115:recon4", "https://115.com/s/recon4",
		[]string{"a.mkv"}, 40*time.Minute)
	w.listTargetNamesFunc = func(_ context.Context, pan, target string) ([]string, error) {
		return nil, errors.New("network timeout")
	}
	res, err = w.transfer(ctx, Kind115, "https://115.com/s/recon4", "", "manual")
	if err != nil || res.Status != StatusPending || calls.Load() != 1 {
		t.Fatalf("inconclusive res=%+v err=%v calls=%d, want pending, no execute",
			res, err, calls.Load())
	}
	if st := rowStatus(t, w, "115:recon4"); st != "pending" {
		t.Fatalf("inconclusive row status=%q, want pending", st)
	}
	// Partial landing stays pending too.
	seedPending(t, w, "115:recon5", "https://115.com/s/recon5",
		[]string{"a.mkv", "b.mkv"}, 40*time.Minute)
	w.listTargetNamesFunc = func(_ context.Context, pan, target string) ([]string, error) {
		return []string{"a.mkv"}, nil
	}
	res, err = w.transfer(ctx, Kind115, "https://115.com/s/recon5", "", "manual")
	if err != nil || res.Status != StatusPending || calls.Load() != 1 {
		t.Fatalf("partial res=%+v err=%v calls=%d", res, err, calls.Load())
	}
}
