package tgbot

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/internal/subs"
)

// A4: selection-hash idempotency — same share + same selection
// executes once; a different selection is a different transfer.
func TestTransferSelectedIdempotent(t *testing.T) {
	w := openWiring(t)
	ctx := context.Background()
	var calls atomic.Int32
	w.selectedTransferFunc = func(_ context.Context, pan, link string,
		ids []string) (drives.TransferResult, error) {
		calls.Add(1)
		return drives.TransferResult{OK: true, Status: "ok",
			TargetDir: "最近接收", LandedNames: []string{"E03.mkv"},
			SelectedCount: len(ids)}, nil
	}
	svc := &LinkService{w: w}
	req := subs.SelectedTransferRequest{
		Title: "大夏守墓人", PanType: Kind115,
		Link:        "https://115.com/s/sharekey9?password=abcd",
		SelectedIDs: []string{"f3", "s3"},
	}
	res, err := svc.TransferShareSelected(ctx, req)
	if err != nil || !res.OK || res.IdemKey == "" ||
		!strings.Contains(res.IdemKey, ":sel:") {
		t.Fatalf("first = %+v err=%v", res, err)
	}
	// Same selection, different order: reuse, no second call.
	req.SelectedIDs = []string{"s3", "f3"}
	res, err = svc.TransferShareSelected(ctx, req)
	if err != nil || !res.OK || !res.Reused {
		t.Fatalf("retry = %+v err=%v", res, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls.Load())
	}
	// Different selection: executes again.
	req.SelectedIDs = []string{"f4"}
	res, err = svc.TransferShareSelected(ctx, req)
	if err != nil || !res.OK || res.Reused {
		t.Fatalf("different selection = %+v err=%v", res, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2", calls.Load())
	}
}

// A4 auto: flat missing-only selection; nested falls back to
// whole pack with the reason in the message; have-only defers.
func TestAutoTransferMissing(t *testing.T) {
	w := openWiring(t)
	ctx := context.Background()
	var selectedCalls, wholeCalls atomic.Int32
	w.selectedTransferFunc = func(_ context.Context, pan, link string,
		ids []string) (drives.TransferResult, error) {
		selectedCalls.Add(1)
		return drives.TransferResult{OK: true, Status: "ok",
			TargetDir: "最近接收", SelectedCount: len(ids)}, nil
	}
	w.transferFunc = func(_ context.Context, pan, link string) (drives.TransferResult, error) {
		wholeCalls.Add(1)
		return drives.TransferResult{OK: true, Status: "ok",
			TargetDir: "最近接收"}, nil
	}
	svc := &LinkService{w: w}
	req := subs.SelectedTransferRequest{
		Title: "大夏守墓人", PanType: Kind115,
		Link: "https://115.com/s/autokey1?password=abcd",
	}
	// Flat: only E03 selected.
	w.previewFunc = func(context.Context, string, string) (drives.ShareTree, error) {
		return drives.ShareTree{Drive: "115", TotalFiles: 3, Root: []*drives.ShareNode{
			{ID: "f1", Name: "Show.S01E01.mkv"},
			{ID: "f2", Name: "Show.S01E02.mkv"},
			{ID: "f3", Name: "Show.S01E03.mkv"},
		}}, nil
	}
	res, err := svc.AutoTransferMissing(ctx, req, 1, []int{3}, []int{1, 2})
	if err != nil || !res.OK || selectedCalls.Load() != 1 || wholeCalls.Load() != 0 {
		t.Fatalf("flat auto = %+v err=%v sel=%d whole=%d",
			res, err, selectedCalls.Load(), wholeCalls.Load())
	}
	if !strings.Contains(res.Message, "只转缺集") {
		t.Fatalf("flat message must明示: %q", res.Message)
	}
	// Nested: whole-pack fallback明示.
	req.Link = "https://115.com/s/autokey2?password=abcd"
	w.previewFunc = func(context.Context, string, string) (drives.ShareTree, error) {
		return drives.ShareTree{Drive: "115", Nested: true, TotalFiles: 1,
			Root: []*drives.ShareNode{
				{ID: "d1", Name: "S1", IsDir: true, Children: []*drives.ShareNode{
					{ID: "f3", Name: "Show.S01E03.mkv", Depth: 1},
				}},
			}}, nil
	}
	res, err = svc.AutoTransferMissing(ctx, req, 1, []int{3}, []int{1, 2})
	if err != nil || !res.OK || wholeCalls.Load() != 1 {
		t.Fatalf("nested auto = %+v err=%v whole=%d", res, err, wholeCalls.Load())
	}
	if !strings.Contains(res.Message, "嵌套") ||
		!strings.Contains(res.Message, "整包") {
		t.Fatalf("nested message must明示 fallback: %q", res.Message)
	}
	// Have-only: nothing transfers, deferred.
	req.Link = "https://115.com/s/autokey3?password=abcd"
	w.previewFunc = func(context.Context, string, string) (drives.ShareTree, error) {
		return drives.ShareTree{Drive: "115", TotalFiles: 2, Root: []*drives.ShareNode{
			{ID: "f1", Name: "Show.S01E01.mkv"},
			{ID: "f2", Name: "Show.S01E02.mkv"},
		}}, nil
	}
	res, err = svc.AutoTransferMissing(ctx, req, 1, []int{3}, []int{1, 2})
	if err != nil || res.Status != "deferred" ||
		selectedCalls.Load() != 1 || wholeCalls.Load() != 1 {
		t.Fatalf("have-only auto = %+v err=%v", res, err)
	}
}
