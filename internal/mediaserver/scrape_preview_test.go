package mediaserver

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestScrapeDiffPure(t *testing.T) {
	target := &Item{Type: ItemMovie, Name: "错刮片名", Year: 1999,
		TmdbID: 43, CommunityRating: 9.9, Overview: "错简介",
		PosterPath: "/wrong.jpg", Genres: []string{"错类型"},
		RuntimeTicks: 90 * runtimeTicksPerMinute}
	meta := &TMDBMeta{TmdbID: 42, Title: "真片名", Year: 2020,
		Rating: 7.5, Overview: "对的", PosterPath: "/real.jpg",
		Genres: []string{"剧情"}, OriginCountry: []string{"CN"},
		RuntimeMin: 100}
	diff := scrapeDiff(target, meta)
	byField := map[string]scrapeDiffField{}
	for _, f := range diff {
		byField[f.Field] = f
	}
	if f := byField["name"]; !f.Changed || f.Old != "错刮片名" || f.New != "真片名" {
		t.Fatalf("name diff %+v", f)
	}
	if f := byField["runtime_min"]; f.Old != "90" || f.New != "100" || !f.Changed {
		t.Fatalf("runtime diff %+v", f)
	}
	// Series with no candidate runtime clears (apply rule mirror).
	series := &Item{Type: ItemSeries, Name: "剧", RuntimeTicks: 45 * runtimeTicksPerMinute}
	diff = scrapeDiff(series, &TMDBMeta{TmdbID: 1, Title: "剧"})
	for _, f := range diff {
		if f.Field == "runtime_min" && (f.New != "" || !f.Changed) {
			t.Fatalf("series runtime clear diff %+v", f)
		}
	}
}

func TestCheckExpectedPure(t *testing.T) {
	at := time.Date(2026, 12, 27, 10, 0, 0, 123456000, time.UTC)
	target := &Item{TmdbID: 42, UpdatedAt: at}
	exp := expectedOf(target)
	if err := checkExpected(target, &exp); err != nil {
		t.Fatalf("matching token: %v", err)
	}
	stale := scrapeExpected{TmdbID: 43, UpdatedAt: exp.UpdatedAt}
	if err := checkExpected(target, &stale); !errors.Is(err, errScrapeConflict) {
		t.Fatalf("stale tmdb: %v", err)
	}
	staleAt := scrapeExpected{TmdbID: 42,
		UpdatedAt: at.Add(time.Second).Format(time.RFC3339Nano)}
	if err := checkExpected(target, &staleAt); !errors.Is(err, errScrapeConflict) {
		t.Fatalf("stale updated_at: %v", err)
	}
	if err := checkExpected(target, &scrapeExpected{UpdatedAt: "junk"}); err == nil ||
		errors.Is(err, errScrapeConflict) {
		t.Fatalf("junk timestamp must be caller error: %v", err)
	}
	if err := checkExpected(target, nil); err != nil {
		t.Fatalf("nil token: %v", err)
	}
}

// Preview is read-only and its token gates apply: a stale token
// refuses (409 class) and leaves the row untouched; the fresh
// token applies.
func TestScrapePreviewAndOptimisticApply(t *testing.T) {
	f := newMissingFixture(t)
	fake := &manualFakeTMDB{details: map[string]string{
		"movie/42": `{"id":42,"title":"真片名","release_date":"2020-01-01",` +
			`"vote_average":7.5,"overview":"对的","poster_path":"/real.jpg",` +
			`"runtime":100,"genres":[{"name":"剧情"}]}`,
	}}
	f.manualTMDB(t, fake)
	id := f.insertManualItem(t, ItemMovie, "错刮片名",
		"/media/真片名 (2020)/真片名 (2020).mkv", 43, 0, 0, 0, 0)
	ctx := context.Background()

	out, err := f.svc.PreviewManualScrape(ctx, id, 42, "movie")
	if err != nil {
		t.Fatal(err)
	}
	if !out.ReadOnly || out.Changed == 0 || out.Expected.TmdbID != 43 {
		t.Fatalf("preview %+v", out)
	}
	// Read-only: stored row unchanged.
	if row := f.manualRow(t, id); row.Name != "错刮片名" || row.TmdbID != 43 {
		t.Fatalf("preview wrote: %+v", row)
	}
	// Stale token refuses and writes nothing.
	stale := out.Expected
	stale.TmdbID = 999
	if _, err := f.svc.ApplyManualScrapeExpected(ctx, id, 42, "movie", &stale); !errors.Is(err, errScrapeConflict) {
		t.Fatalf("stale apply err %v", err)
	}
	if row := f.manualRow(t, id); row.TmdbID != 43 {
		t.Fatalf("stale apply wrote: %+v", row)
	}
	// Fresh token applies.
	it, err := f.svc.ApplyManualScrapeExpected(ctx, id, 42, "movie", &out.Expected)
	if err != nil {
		t.Fatal(err)
	}
	if it.Name != "真片名" || it.TmdbID != 42 {
		t.Fatalf("applied %+v", it)
	}
	// The same token is now stale (row moved on).
	if _, err := f.svc.ApplyManualScrapeExpected(ctx, id, 42, "movie", &out.Expected); !errors.Is(err, errScrapeConflict) {
		t.Fatalf("replayed token err %v", err)
	}
	// Preview with no candidate = current identity （重刮预览）.
	out2, err := f.svc.PreviewManualScrape(ctx, id, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if out2.Candidate["tmdb_id"] != int64(42) ||
		!strings.Contains(strings.Join(out2.Warnings, ";"), "相同") {
		t.Fatalf("rescrape preview %+v", out2)
	}
}
