package mediaweb

// B组2-8 (2026-12-25) unit tests: sampling math, search
// escaping/pinyin fragment, bookmarks round-trip, now-playing
// registry. DB-backed paths run under test-pg / NAS verify.
import (
	"context"
	"strings"
	"testing"
)

func TestSamplePct(t *testing.T) {
	if got := samplePct(141131, 60); got < 1.2 || got > 1.35 {
		t.Fatalf("samplePct(141k,60)=%v want ~1.28", got)
	}
	if got := samplePct(100, 60); got != 100 {
		t.Fatalf("small library must not sample: %v", got)
	}
	if got := samplePct(0, 10); got != 100 {
		t.Fatalf("empty: %v", got)
	}
	if sampleClause(100) != "" || !strings.Contains(sampleClause(1.5), "TABLESAMPLE SYSTEM") {
		t.Fatal("sampleClause shape")
	}
}

func TestSearchCondEscapesAndPinyin(t *testing.T) {
	cond, args := searchCond("%", 3)
	if args[0] != `\%` {
		t.Fatalf("%% must escape, args=%v", args)
	}
	if !strings.Contains(cond, "sort_name") || !strings.Contains(cond, "ESCAPE") {
		t.Fatalf("cond missing pinyin arm: %s", cond)
	}
	// Pure CJK gets the name_chars pre-filter at placeholder+1.
	cond, args = searchCond("周杰伦", 3)
	if !strings.Contains(cond, "name_chars") || len(args) != 2 {
		t.Fatalf("CJK prefilter missing: %s %v", cond, args)
	}
	// Artist cond: pinyin is prefix-only.
	cond, _ = artistSearchCond("zhou", 2)
	if !strings.Contains(cond, "sort_name ILIKE $2||'%'") {
		t.Fatalf("artist pinyin must be prefix: %s", cond)
	}
}

func TestSubBookmarksRoundTrip(t *testing.T) {
	d, sc := subTestDeps()
	resp := callExtra(t, d, sc, false, "createBookmark", "id=so-11&position=42000&comment=hi")
	if resp["status"] != "ok" {
		t.Fatalf("createBookmark = %v", resp)
	}
	bms := loadBookmarks(context.Background(), d.subKV(), sc.user.ID)
	if len(bms) != 1 || bms[0].SongID != 11 || bms[0].Position != 42000 {
		t.Fatalf("stored bookmarks = %+v", bms)
	}
	// Update in place, then delete.
	callExtra(t, d, sc, false, "createBookmark", "id=so-11&position=1000")
	bms = loadBookmarks(context.Background(), d.subKV(), sc.user.ID)
	if len(bms) != 1 || bms[0].Position != 1000 {
		t.Fatalf("bookmark update = %+v", bms)
	}
	resp = callExtra(t, d, sc, false, "getBookmarks", "")
	if _, ok := resp["bookmarks"].(map[string]any)["bookmark"].([]any); !ok {
		t.Fatalf("getBookmarks shape = %v", resp)
	}
	callExtra(t, d, sc, false, "deleteBookmark", "id=so-11")
	if bms := loadBookmarks(context.Background(), d.subKV(), sc.user.ID); len(bms) != 0 {
		t.Fatalf("bookmark not deleted: %+v", bms)
	}
	// Guest writes rejected.
	resp = callExtra(t, d, sc, true, "createBookmark", "id=so-11&position=1")
	if resp["status"] != "failed" {
		t.Fatalf("guest bookmark must fail: %v", resp)
	}
}

func TestNowPlayingRegistry(t *testing.T) {
	_, sc := subTestDeps()
	noteNowPlaying(sc, 99, "DSOne")
	defer func() {
		nowPlayingReg.Lock()
		delete(nowPlayingReg.byUser, sc.user.ID)
		nowPlayingReg.Unlock()
	}()
	entries := nowPlayingEntries()
	found := false
	for _, e := range entries {
		if e.songID == 99 && e.username == "alice" && e.player == "DSOne" {
			found = true
		}
	}
	if !found {
		t.Fatalf("now playing entry missing: %+v", entries)
	}
}
