package subs

import (
	"reflect"
	"testing"
	"time"
)

func TestClassifySeason(t *testing.T) {
	cases := []struct {
		name    string
		total   int
		have    []int
		kind    string
		missing []int
	}{
		{"unknown total", 0, []int{1, 2}, "unknown", nil},
		{"complete", 3, []int{1, 2, 3}, "complete", nil},
		{"complete absolute numbering", 29, seq(31, 59), "complete", nil},
		{"missing tail", 59, seq(1, 23), "missing", seq(24, 59)},
		{"missing holes", 10, []int{1, 2, 4, 7, 8, 9, 10}, "missing", []int{3, 5, 6}},
		{"anomaly lone E721", 8, []int{1, 2, 3, 4, 5, 6, 721}, "anomaly", nil},
		{"anomaly partial absolute", 26, seq(60, 66), "anomaly", nil},
		{"empty season known total", 12, nil, "missing", seq(1, 12)},
		// count>=total with a hole + small overshoot: not complete.
		{"holed overshoot", 10, []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 11}, "missing", []int{10}},
		// 斗罗大陆 shape: 264 present vs 240 total, 25 real holes.
		{"small overshoot solid coverage", 240, append(seq(1, 215), 241, 242), "missing", seq(216, 240)},
		{"absolute with hole", 29, append(seq(31, 58), 60), "anomaly", nil},
	}
	for _, c := range cases {
		kind, missing := classifySeason(c.total, c.have)
		if kind != c.kind || !reflect.DeepEqual(missing, c.missing) {
			t.Errorf("%s: got %s %v, want %s %v", c.name, kind, missing, c.kind, c.missing)
		}
	}
}

func seq(a, b int) []int {
	var out []int
	for i := a; i <= b; i++ {
		out = append(out, i)
	}
	return out
}

func TestSelectGapRowsWholeSeason(t *testing.T) {
	rows := []GapRow{
		{Title: "eligible", Season: 1, Kind: "missing", Eligible: true, HaveCount: 9, Total: 10, MissingCount: 1, Status: "Ended"},
		{Title: "whole", Season: 2, Kind: "missing", HaveCount: 0, Total: 8, MissingCount: 8, Status: "Ended"},
		{Title: "lowcov", Season: 1, Kind: "missing", HaveCount: 1, Total: 100, MissingCount: 99, Status: "Ended"},
		{Title: "anomaly", Season: 1, Kind: "anomaly", HaveCount: 0, Total: 8, MissingCount: 8},
		{Title: "unknown", Season: 1, Kind: "unknown", HaveCount: 0},
		{Title: "already", Season: 3, Kind: "missing", HaveCount: 0, Total: 8, MissingCount: 8, Subscribed: true},
	}
	if got := selectGapRows(rows, false, 0); len(got) != 1 || got[0].Title != "eligible" {
		t.Fatalf("without whole: %v", got)
	}
	got := selectGapRows(rows, true, 0)
	if len(got) != 2 || got[0].Title != "eligible" || got[1].Title != "whole" {
		t.Fatalf("with whole: %v", got)
	}
}

func TestGapQueueStart(t *testing.T) {
	now := time.Date(2026, 12, 16, 15, 42, 0, 0, time.UTC)
	if got, occ := gapQueueStart(now, nil, 20, 12*time.Hour); !got.Equal(now) || occ != 0 {
		t.Fatalf("empty queue: %v", got)
	}
	// Two full batches of 20 at +6h and +18h: next slot +30h.
	var future []time.Time
	for i := 0; i < 20; i++ {
		future = append(future, now.Add(6*time.Hour))
		future = append(future, now.Add(18*time.Hour))
	}
	want := now.Add(30 * time.Hour)
	if got, occ := gapQueueStart(now, future, 20, 12*time.Hour); !got.Equal(want) || occ != 0 {
		t.Fatalf("queued: got %v want %v", got, want)
	}
	// A few future checks do not block the first slot, but
	// they occupy part of it: first batch fills the remainder.
	if got, occ := gapQueueStart(now, future[:3], 20, 12*time.Hour); !got.Equal(now) || occ != 2 {
		t.Fatalf("sparse queue: %v occ=%d", got, occ)
	}
	if gapBatchOffset(17, 18, 20) != 0 || gapBatchOffset(18, 18, 20) != 1 ||
		gapBatchOffset(37, 18, 20) != 1 || gapBatchOffset(38, 18, 20) != 2 {
		t.Fatal("gapBatchOffset wrong")
	}
}
