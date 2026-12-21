package mediaserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// 时长回填 regression tests: TMDB season-episode runtimes fill
// the runtime=0 stock (国漫 episode_run_time empty), detail
// average is the fallback, non-zero runtimes are never
// overwritten, unfillable titles are marked checked and rotate
// out of the batch instead of blocking it, and the setting
// switch gates automatic runs but not the manual trigger.

type runtimeFakeTMDB struct {
	hits atomic.Int64
}

func (f *runtimeFakeTMDB) handler() http.Handler {
	mux := http.NewServeMux()
	handle := func(pattern, body string) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			f.hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, body)
		})
	}
	// 国漫： detail has no episode_run_time, season payload
	// knows per-episode runtimes (ep3 unknown, ep4 known).
	handle("/tv/1001/season/1", `{"season_number":1,"episodes":[
		{"season_number":1,"episode_number":1,"runtime":24,"name":"一"},
		{"season_number":1,"episode_number":2,"runtime":25,"name":"二"},
		{"season_number":1,"episode_number":3,"runtime":null,"name":"三"},
		{"season_number":1,"episode_number":4,"runtime":24,"name":"四"}]}`)
	handle("/tv/1001", `{"id":1001,"name":"国漫甲","episode_run_time":[]}`)
	// Season payload knows nothing; detail average fills.
	handle("/tv/1002/season/1", `{"season_number":1,"episodes":[
		{"season_number":1,"episode_number":1,"runtime":null},
		{"season_number":1,"episode_number":2,"runtime":null}]}`)
	handle("/tv/1002", `{"id":1002,"name":"剧乙","episode_run_time":[40]}`)
	// Nothing anywhere: season 404, detail without runtime.
	mux.HandleFunc("/tv/1003/season/1", func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		http.NotFound(w, r)
	})
	handle("/tv/1003", `{"id":1003,"name":"剧丙","episode_run_time":[]}`)
	handle("/movie/2001", `{"id":2001,"title":"电影甲","runtime":118}`)
	// Rescrape average must not overwrite a known series runtime.
	handle("/tv/1005", `{"id":1005,"name":"剧戊","episode_run_time":[45]}`)
	return mux
}

func (f *missingFixture) insertRuntimeItem(t *testing.T, typ, name string, tmdbID, seriesID int64, seasonNo, episodeNo int, runtimeMin int) int64 {
	t.Helper()
	var id int64
	err := f.st.Pool().QueryRow(context.Background(), `
INSERT INTO items(library_id,root_id,series_id,type,name,sort_name,
  tmdb_id,season_no,episode_no,path,runtime_ticks,scrape_status)
VALUES($1,$2,NULLIF($3,0),$4,$5,$5,$6,$7,$8,$9,$10,'ok') RETURNING id`,
		f.libID, f.root.ID, seriesID, typ, name, tmdbID, seasonNo, episodeNo,
		filepath.Join(f.dir, fmt.Sprintf("%s-%s-%d-%d-%d-%d.mkv",
			typ, name, tmdbID, seriesID, seasonNo, episodeNo)),
		int64(runtimeMin)*runtimeTicksPerMinute).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *missingFixture) runtimeMin(t *testing.T, id int64) int64 {
	t.Helper()
	var ticks int64
	if err := f.st.Pool().QueryRow(context.Background(),
		`SELECT runtime_ticks FROM items WHERE id=$1`, id).Scan(&ticks); err != nil {
		t.Fatal(err)
	}
	return ticks / runtimeTicksPerMinute
}

func TestRuntimeBackfillFromTMDBSeasonAndDetail(t *testing.T) {
	f := newMissingFixture(t)
	ctx := context.Background()
	fake := &runtimeFakeTMDB{}
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	_ = f.settings.SetSecret(ctx, "tmdb_api_key", "test-key")
	_ = f.settings.Set(ctx, "tmdb_base_url", srv.URL)
	_ = f.settings.Set(ctx, "tmdb_rate_ms", "0")

	// 国漫甲： series+eps all zero except ep4 (known 99).
	s1 := f.insertRuntimeItem(t, ItemSeries, "国漫甲", 1001, 0, 0, 0, 0)
	e11 := f.insertRuntimeItem(t, ItemEpisode, "E1", 0, s1, 1, 1, 0)
	e12 := f.insertRuntimeItem(t, ItemEpisode, "E2", 0, s1, 1, 2, 0)
	e13 := f.insertRuntimeItem(t, ItemEpisode, "E3", 0, s1, 1, 3, 0)
	e14 := f.insertRuntimeItem(t, ItemEpisode, "E4", 0, s1, 1, 4, 99)
	// 剧乙： average fallback.
	s2 := f.insertRuntimeItem(t, ItemSeries, "剧乙", 1002, 0, 0, 0, 0)
	e21 := f.insertRuntimeItem(t, ItemEpisode, "E1", 0, s2, 1, 1, 0)
	e22 := f.insertRuntimeItem(t, ItemEpisode, "E2", 0, s2, 1, 2, 0)
	// 剧丙： unfillable.
	s3 := f.insertRuntimeItem(t, ItemSeries, "剧丙", 1003, 0, 0, 0, 0)
	e31 := f.insertRuntimeItem(t, ItemEpisode, "E1", 0, s3, 1, 1, 0)
	// 电影甲 zero + a known-runtime copy of the same TMDB movie.
	m1 := f.insertRuntimeItem(t, ItemMovie, "电影甲", 2001, 0, 0, 0, 0)
	m1b := f.insertRuntimeItem(t, ItemMovie, "电影甲副本", 2001, 0, 0, 0, 90)
	// Local propagation only (no TMDB id): series known, eps zero.
	s4 := f.insertRuntimeItem(t, ItemSeries, "本地剧", 0, 0, 0, 0, 30)
	e41 := f.insertRuntimeItem(t, ItemEpisode, "E1", 0, s4, 1, 1, 0)

	res, err := f.svc.BackfillRuntimes(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if res.Label != "时长回填" || res.Checked != 4 || res.Failed != 0 {
		t.Fatalf("result = %+v", res)
	}
	if got := f.runtimeMin(t, e11); got != 24 {
		t.Errorf("e11 = %dmin, want exact season runtime 24", got)
	}
	if got := f.runtimeMin(t, e12); got != 25 {
		t.Errorf("e12 = %dmin, want 25", got)
	}
	// ep3 unknown upstream: series median of the fetched
	// runtimes (24,25,24 -> 24) fills it.
	if got := f.runtimeMin(t, e13); got != 24 {
		t.Errorf("e13 = %dmin, want series median 24", got)
	}
	if got := f.runtimeMin(t, e14); got != 99 {
		t.Errorf("e14 = %dmin, want untouched 99", got)
	}
	if got := f.runtimeMin(t, s1); got != 24 {
		t.Errorf("s1 = %dmin, want median 24", got)
	}
	if got := f.runtimeMin(t, e21); got != 40 {
		t.Errorf("e21 = %dmin, want detail average 40", got)
	}
	if got := f.runtimeMin(t, e22); got != 40 {
		t.Errorf("e22 = %dmin, want 40", got)
	}
	if got := f.runtimeMin(t, s2); got != 40 {
		t.Errorf("s2 = %dmin, want 40", got)
	}
	if got := f.runtimeMin(t, m1); got != 118 {
		t.Errorf("m1 = %dmin, want 118", got)
	}
	if got := f.runtimeMin(t, m1b); got != 90 {
		t.Errorf("m1b = %dmin, want untouched 90", got)
	}
	if got := f.runtimeMin(t, e41); got != 30 {
		t.Errorf("e41 = %dmin, want local propagation 30", got)
	}
	if res.FilledLocal < 1 {
		t.Errorf("filled_local = %d, want >=1", res.FilledLocal)
	}
	// Only 剧丙's episode remains at zero.
	if res.Remaining != 1 || f.runtimeMin(t, e31) != 0 {
		t.Fatalf("remaining = %d (e31=%d), want 1", res.Remaining, f.runtimeMin(t, e31))
	}
	if !strings.Contains(res.Message, "时长回填") {
		t.Errorf("message = %q, want Chinese label", res.Message)
	}

	// Idempotent / reentrant: a second batch checks nothing and
	// spends no TMDB requests (unfillable 剧丙 is marked).
	hits := fake.hits.Load()
	res, err = f.svc.BackfillRuntimes(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if res.Checked != 0 || fake.hits.Load() != hits {
		t.Fatalf("second run checked=%d hits %d->%d, want no-op",
			res.Checked, hits, fake.hits.Load())
	}

	// After the recheck window the unfillable title is retried.
	if _, err := f.st.Pool().Exec(ctx, `
UPDATE items SET runtime_checked_at=now()-interval '8 days' WHERE id=$1`, s3); err != nil {
		t.Fatal(err)
	}
	res, err = f.svc.BackfillRuntimes(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if res.Checked != 1 || fake.hits.Load() <= hits {
		t.Fatalf("recheck run = %+v hits=%d, want 剧丙 retried", res, fake.hits.Load())
	}

	// Rescrape (applyMeta) must not overwrite a known runtime
	// with the detail average, but still fills zero episodes.
	s5 := f.insertRuntimeItem(t, ItemSeries, "剧戊", 1005, 0, 0, 0, 33)
	e51 := f.insertRuntimeItem(t, ItemEpisode, "E1", 0, s5, 1, 1, 0)
	if err := f.svc.ScrapeItem(ctx, s5); err != nil {
		t.Fatal(err)
	}
	if got := f.runtimeMin(t, s5); got != 33 {
		t.Errorf("s5 after rescrape = %dmin, want untouched 33", got)
	}
	// Zero episodes inherit the known series runtime, not the
	// rescrape average.
	if got := f.runtimeMin(t, e51); got != 33 {
		t.Errorf("e51 after rescrape = %dmin, want series runtime 33", got)
	}
}

func TestRuntimeBackfillSwitchAndManualEndpoint(t *testing.T) {
	f := newMissingFixture(t)
	ctx := context.Background()
	fake := &runtimeFakeTMDB{}
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	_ = f.settings.SetSecret(ctx, "tmdb_api_key", "test-key")
	_ = f.settings.Set(ctx, "tmdb_base_url", srv.URL)
	_ = f.settings.Set(ctx, "tmdb_rate_ms", "0")
	_ = f.settings.Set(ctx, "media_runtime_backfill_enabled", "0")

	s1 := f.insertRuntimeItem(t, ItemSeries, "国漫甲", 1001, 0, 0, 0, 0)
	e11 := f.insertRuntimeItem(t, ItemEpisode, "E1", 0, s1, 1, 1, 0)

	// Switch off: automatic entry skips without TMDB traffic.
	_, ran, err := f.svc.TryBackfillRuntimes(ctx, 25)
	if err != nil || ran || fake.hits.Load() != 0 {
		t.Fatalf("try with switch off: ran=%v err=%v hits=%d", ran, err, fake.hits.Load())
	}
	// Status read reports the switch and the stock.
	st, err := f.svc.RuntimeBackfillStatus(ctx)
	if err != nil || st.Enabled || st.Remaining != 1 || st.Label != "时长回填" {
		t.Fatalf("status = %+v err=%v", st, err)
	}

	// Manual trigger endpoint runs despite the switch.
	mux := http.NewServeMux()
	pass := func(h http.Handler) http.Handler { return h }
	f.svc.RegisterAdmin(mux, pass, pass)
	req := httptest.NewRequest("POST", "/api/media/runtime-backfill",
		strings.NewReader(`{"limit":10}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("manual trigger status = %d body=%s", rec.Code, rec.Body)
	}
	var res RuntimeBackfillResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Label != "时长回填" || res.Checked != 1 || res.Remaining != 0 {
		t.Fatalf("manual result = %+v", res)
	}
	if got := f.runtimeMin(t, e11); got != 24 {
		t.Fatalf("e11 = %dmin, want 24", got)
	}
}

func TestMedianMinutes(t *testing.T) {
	if got := medianMinutes(nil); got != 0 {
		t.Errorf("empty = %d, want 0", got)
	}
	if got := medianMinutes([]int{24, 25, 90}); got != 25 {
		t.Errorf("median = %d, want 25 (special does not skew)", got)
	}
	if got := medianMinutes([]int{40}); got != 40 {
		t.Errorf("single = %d, want 40", got)
	}
}
