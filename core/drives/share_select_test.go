package drives

import (
	"context"
	"fmt"
	"testing"
)

func TestParseShareEpisode(t *testing.T) {
	cases := []struct {
		name   string
		season int
		eps    []int
	}{
		{"Show.S01E05.1080p.mkv", 1, []int{5}},
		{"Show S02E01-E12 pack.mkv", 2, []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}},
		{"某某传 第5集.mkv", 0, []int{5}},
		{"某某传 第1-12集.mkv", 0, []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}},
		{"[Group] Show - 07 [1080p].mkv", 0, []int{7}},
		{"Show EP09.mkv", 0, []int{9}},
		{"Show 第09话.mkv", 0, []int{9}},
		{"Show.2024.1080p.WEB-DL.mkv", 0, nil},
		{"readme.txt", 0, nil},
	}
	for _, tc := range cases {
		season, eps := ParseShareEpisode(tc.name)
		if season != tc.season || fmt.Sprint(eps) != fmt.Sprint(tc.eps) {
			t.Errorf("ParseShareEpisode(%q) = (%d,%v), want (%d,%v)",
				tc.name, season, eps, tc.season, tc.eps)
		}
	}
}

func flatTree() *ShareTree {
	return &ShareTree{Drive: "115", Root: []*ShareNode{
		{ID: "f1", Name: "Show.S01E01.mkv"},
		{ID: "f2", Name: "Show.S01E02.mkv"},
		{ID: "f3", Name: "Show.S01E03.mkv"},
		{ID: "s3", Name: "Show.S01E03.srt"},
		{ID: "fx", Name: "Show.2024.1080p.mkv"},
		{ID: "fo", Name: "Show.S02E01.mkv"},
		{ID: "ft", Name: "notes.txt"},
	}}
}

func TestAnnotateAndPlanFlat(t *testing.T) {
	tree := flatTree()
	AnnotateShareTree(tree, 1, []int{3}, []int{1, 2})
	byID := tree.NodeByID()
	if byID["f1"].State != ShareStateHave || byID["f1"].Selected {
		t.Errorf("f1 = %+v, want have/unselected", byID["f1"])
	}
	if byID["f3"].State != ShareStateMissing || !byID["f3"].Selected {
		t.Errorf("f3 = %+v, want missing/selected", byID["f3"])
	}
	if byID["s3"].State != ShareStateSubtitle || !byID["s3"].Selected {
		t.Errorf("s3 = %+v, want subtitle/selected", byID["s3"])
	}
	if byID["fx"].State != ShareStateUnknown || byID["fx"].Selected {
		t.Errorf("fx = %+v, want unknown/unselected", byID["fx"])
	}
	if byID["fo"].State != ShareStateOther {
		t.Errorf("fo = %+v, want other (season 2)", byID["fo"])
	}
	plan := PlanAutoSelection(tree, []int{3})
	if plan.Mode != "selected" || fmt.Sprint(plan.SelectedIDs) != "[f3 s3]" ||
		fmt.Sprint(plan.CoveredEpisodes) != "[3]" {
		t.Errorf("plan = %+v, want selected [f3 s3] covering [3]", plan)
	}
}

func TestPlanNestedFallback(t *testing.T) {
	tree := &ShareTree{Drive: "guangya", Nested: true, Root: []*ShareNode{
		{ID: "d1", Name: "Season 1", IsDir: true, Children: []*ShareNode{
			{ID: "f3", Name: "Show.S01E03.mkv", Depth: 1},
		}},
	}}
	AnnotateShareTree(tree, 1, []int{3}, []int{1, 2})
	if tree.NodeByID()["f3"].Selected {
		t.Fatal("nested missing file must not be auto-selected")
	}
	plan := PlanAutoSelection(tree, []int{3})
	if plan.Mode != "whole_pack" || plan.Note == "" {
		t.Fatalf("plan = %+v, want whole_pack with explicit note", plan)
	}
}

func TestPlanNothingAndUnknown(t *testing.T) {
	tree := &ShareTree{Root: []*ShareNode{
		{ID: "f1", Name: "Show.S01E01.mkv"},
		{ID: "f2", Name: "Show.S01E02.mkv"},
	}}
	AnnotateShareTree(tree, 1, []int{3}, []int{1, 2})
	if plan := PlanAutoSelection(tree, []int{3}); plan.Mode != "nothing" {
		t.Fatalf("have-only plan = %+v, want nothing", plan)
	}
	tree2 := &ShareTree{Root: []*ShareNode{
		{ID: "fx", Name: "Show.2024.1080p.mkv"},
	}}
	AnnotateShareTree(tree2, 1, []int{3}, nil)
	if plan := PlanAutoSelection(tree2, []int{3}); plan.Mode != "whole_pack" {
		t.Fatalf("unknown-only plan = %+v, want whole_pack", plan)
	}
	tree3 := flatTree()
	tree3.Truncated = true
	AnnotateShareTree(tree3, 1, []int{3}, []int{1, 2})
	if plan := PlanAutoSelection(tree3, []int{3}); plan.Mode != "whole_pack" {
		t.Fatalf("truncated plan = %+v, want whole_pack", plan)
	}
}

func TestWalkShareTreeNestedAndCaps(t *testing.T) {
	list := func(_ context.Context, parentID string) ([]Entry, error) {
		switch parentID {
		case "":
			return []Entry{
				{ID: "d1", Name: "dir", IsDir: true},
				{ID: "f1", Name: "a.mkv"},
			}, nil
		case "d1":
			return []Entry{{ID: "f2", Name: "b.mkv"}}, nil
		}
		return nil, fmt.Errorf("unexpected parent %q", parentID)
	}
	tree, err := walkShareTree(context.Background(), "115", "share1", list)
	if err != nil {
		t.Fatal(err)
	}
	if !tree.Nested || tree.TotalFiles != 2 || tree.TotalDirs != 1 {
		t.Fatalf("tree = %+v", tree)
	}
	if got := tree.NodeByID()["f2"]; got == nil || got.Path != "dir/b.mkv" || got.Depth != 1 {
		t.Fatalf("f2 = %+v", got)
	}
	// Selection validation: unknown id refused, duplicates collapsed.
	nodes, err := selectedEntries(tree, []string{"f2", "f2", "f1"})
	if err != nil || len(nodes) != 2 {
		t.Fatalf("selectedEntries = %v, %v", nodes, err)
	}
	if _, err := selectedEntries(tree, []string{"nope"}); err == nil {
		t.Fatal("unknown selection id must be refused")
	}
	if _, err := selectedEntries(tree, nil); err == nil {
		t.Fatal("empty selection must be refused")
	}
}
