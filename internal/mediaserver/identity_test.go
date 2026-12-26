package mediaserver

import "testing"

// Pure identity-key / ranking / audit grouping tests
// (DB-backed presentation tests live in identity_db_test.go).

func TestIdentityKeys(t *testing.T) {
	if got := tmdbIdentityKey(ItemSeries, 124003); got != "tmdb:tv:124003" {
		t.Errorf("series tmdb key = %q", got)
	}
	if got := tmdbIdentityKey(ItemMovie, 124003); got != "tmdb:movie:124003" {
		t.Errorf("movie tmdb key = %q (namespace must differ)", got)
	}
	if got := tmdbIdentityKey(ItemSeries, 0); got != "" {
		t.Errorf("zero tmdb key = %q", got)
	}
	// Local key: title+year+type, normalization-insensitive.
	a := localIdentityKey(ItemSeries, "黑盒子", 2024)
	b := localIdentityKey(ItemSeries, "黑 盒子!", 2024)
	if a == "" || a != b {
		t.Errorf("local keys %q vs %q", a, b)
	}
	if localIdentityKey(ItemSeries, "黑盒子", 2025) == a {
		t.Error("local key must include year")
	}
	if localIdentityKey(ItemMovie, "黑盒子", 2024) == a {
		t.Error("local key must include type")
	}
	// Thin evidence never keys: no year, generic, too short.
	if localIdentityKey(ItemSeries, "黑盒子", 0) != "" {
		t.Error("yearless local key must be empty")
	}
	if localIdentityKey(ItemSeries, "Season 2", 2024) != "" {
		t.Error("generic season shell must not key")
	}
	if localIdentityKey(ItemSeries, "金", 2024) != "" {
		t.Error("single-rune title must not key")
	}
	// Hint outranks local.
	if got := identityKeyFor(ItemSeries, "Perfect World", 2021, 124003); got != "tmdb:tv:124003" {
		t.Errorf("hint key = %q", got)
	}
}

func TestShellRankOrder(t *testing.T) {
	// 遮天： 195-ep shell beats the 2-ep wrong-art shell even
	// when the small shell is more complete.
	big := shellRank{episodes: 195, completeness: 3, id: 9}
	small := shellRank{episodes: 2, completeness: 7, id: 1}
	if !big.betterThan(small) || small.betterThan(big) {
		t.Error("episode count must outrank completeness")
	}
	// Locked fields outrank episode count (human-vouched).
	locked := shellRank{locked: 3, episodes: 2, id: 5}
	if !locked.betterThan(big) {
		t.Error("locked fields must outrank episodes")
	}
	// Completeness, then lowest id.
	fuller := shellRank{episodes: 10, completeness: 5, id: 8}
	thinner := shellRank{episodes: 10, completeness: 2, id: 1}
	if !fuller.betterThan(thinner) {
		t.Error("completeness must break episode ties")
	}
	older := shellRank{episodes: 10, completeness: 5, id: 1}
	if !older.betterThan(fuller) {
		t.Error("lowest id must break full ties")
	}
}

func TestAuditShellsGrouping(t *testing.T) {
	shell := func(id, lib int64, name string, tmdb int64, eps int, poster string) *identityShell {
		return &identityShell{ID: id, LibraryID: lib, Type: ItemSeries,
			Name: name, TmdbID: tmdb, Episodes: eps, PosterPath: poster,
			IdentityKey: tmdbIdentityKey(ItemSeries, tmdb)}
	}
	shells := []*identityShell{
		// 遮天 same identity, same library: auto-merge class,
		// 195-ep canonical.
		shell(1, 10, "遮天", 888, 195, "/zhetian.jpg"),
		shell(2, 10, "遮天", 888, 2, "/suit-man.jpg"),
		// 完美世界 same identity across libraries: manual.
		shell(3, 10, "完美世界", 124003, 50, "/pw.jpg"),
		shell(4, 20, "完美世界", 124003, 287, "/pw.jpg"),
		// 新聊斋 same name, different tmdb + tiny shell.
		shell(5, 10, "新聊斋", 48774, 40, "/liaozhai.jpg"),
		shell(6, 10, "新聊斋", 999999, 2, "/liaozhai.jpg"),
		// Poster suspects.
		{ID: 7, LibraryID: 10, Type: ItemMovie, Name: "黑盒子",
			TmdbID: 42, PosterPath: "/same.jpg", BackdropPath: "/same.jpg"},
	}
	a := auditShells(shells)
	if len(a.SameTmdbMultiShell) != 2 {
		t.Fatalf("same-tmdb groups = %d, want 2: %+v", len(a.SameTmdbMultiShell), a.SameTmdbMultiShell)
	}
	var auto, manual *IdentityAuditGroup
	for i := range a.SameTmdbMultiShell {
		g := &a.SameTmdbMultiShell[i]
		if g.Action == "auto_merge_metadata" {
			auto = g
		} else {
			manual = g
		}
	}
	if auto == nil || auto.CanonicalID != 1 {
		t.Errorf("遮天 auto group canonical = %+v, want id 1", auto)
	}
	if manual == nil || manual.Name != "完美世界" {
		t.Errorf("跨库 group = %+v, want manual 完美世界", manual)
	}
	if len(a.SameNameDiffTmdb) != 1 || a.SameNameDiffTmdb[0].Action != "manual" {
		t.Errorf("same-name-diff-tmdb = %+v", a.SameNameDiffTmdb)
	}
	if len(a.TinyShells) != 1 {
		t.Errorf("tiny shells = %+v, want 新聊斋 2 vs 40", a.TinyShells)
	}
	// poster==backdrop + poster shared across tmdb （新聊斋 pair
	// shares /liaozhai.jpg across identities).
	kinds := map[string]bool{}
	for _, g := range a.PosterSuspects {
		kinds[g.Kind] = true
	}
	if !kinds["poster_equals_backdrop"] || !kinds["poster_shared_diff_tmdb"] {
		t.Errorf("poster suspect kinds = %v", kinds)
	}
	if a.AutoMergeGroups != 1 || a.ManualGroups == 0 {
		t.Errorf("auto=%d manual=%d", a.AutoMergeGroups, a.ManualGroups)
	}
}
