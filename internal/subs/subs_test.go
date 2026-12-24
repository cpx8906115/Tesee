package subs

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

// v4 tables are created by the parent migration; tests create them
// IF NOT EXISTS so the package is testable before/after it lands.
// The v28 regex columns (MIGRATION-v28.md) are added the same way:
// store.Open migrates to v27 until the v28 migration lands in
// internal/store, and the ALTER below is a no-op afterwards.
const testSchema = `
CREATE TABLE IF NOT EXISTS subscriptions (
    id             BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    title          TEXT NOT NULL DEFAULT '',
    tmdb_id        BIGINT NOT NULL DEFAULT 0,
    media_type     TEXT NOT NULL DEFAULT 'movie',
    year           INTEGER NOT NULL DEFAULT 0,
    season         INTEGER NOT NULL DEFAULT 0,
    total_episodes INTEGER NOT NULL DEFAULT 0,
    status         TEXT NOT NULL DEFAULT 'following',
    include_regex  TEXT NOT NULL DEFAULT '',
    exclude_regex  TEXT NOT NULL DEFAULT '',
    last_checked_at TIMESTAMPTZ,
    next_check_at  TIMESTAMPTZ,
    fail_streak    INTEGER NOT NULL DEFAULT 0,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS sub_candidates (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    sub_id       BIGINT NOT NULL REFERENCES subscriptions(id) ON DELETE CASCADE,
    source       TEXT NOT NULL,
    resource_key TEXT NOT NULL,
    title        TEXT NOT NULL DEFAULT '',
    year         INTEGER NOT NULL DEFAULT 0,
    season       INTEGER NOT NULL DEFAULT 0,
    episode_from INTEGER NOT NULL DEFAULT 0,
    episode_to   INTEGER NOT NULL DEFAULT 0,
    score        DOUBLE PRECISION NOT NULL DEFAULT 0,
    vetoed       BOOLEAN NOT NULL DEFAULT FALSE,
    veto_reason  TEXT NOT NULL DEFAULT '',
    status       TEXT NOT NULL DEFAULT 'pending',
    points       INTEGER NOT NULL DEFAULT 0,
    detail       JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE(sub_id, source, resource_key)
);`

type fixture struct {
	engine   *Engine
	settings *store.Settings
	now      time.Time
}

func newFixture(t *testing.T, opts Options) *fixture {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if _, err := st.Pool().Exec(ctx, testSchema); err != nil {
		t.Fatal(err)
	}
	// v28 columns on the store-migrated table (see testSchema).
	if _, err := st.Pool().Exec(ctx, `
ALTER TABLE subscriptions
  ADD COLUMN IF NOT EXISTS include_regex TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS exclude_regex TEXT NOT NULL DEFAULT ''`); err != nil {
		t.Fatal(err)
	}
	settings, err := store.NewSettings(st, "", filepath.Join(t.TempDir(), "key"))
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{settings: settings, now: time.Now().Truncate(time.Second)}
	if opts.Now == nil {
		opts.Now = func() time.Time { return f.now }
	}
	if opts.Jitter == nil {
		opts.Jitter = func(d time.Duration) time.Duration { return d }
	}
	f.engine = New(st, settings, opts)
	return f
}

func (f *fixture) mustCreate(t *testing.T, s Subscription) Subscription {
	t.Helper()
	sub, err := f.engine.Create(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

// --- hard vetoes (pure) -------------------------------------------------------

func TestHardVetoes(t *testing.T) {
	movie := Subscription{Title: "流浪地球", MediaType: MediaMovie, Year: 2019}
	sequel := Subscription{Title: "复仇者联盟5", MediaType: MediaMovie, Year: 2026}
	tv := Subscription{Title: "某某传", MediaType: MediaTV, Year: 2024, Season: 2, TotalEpisodes: 12}
	cases := []struct {
		name   string
		sub    Subscription
		cand   CandidateInput
		vetoed bool
		reason string
	}{
		{"year mismatch movie", movie, CandidateInput{Title: "流浪地球", Year: 2023}, true, "年份不符"},
		{"year mismatch tv", tv, CandidateInput{Title: "某某传 第二季", Year: 2025, Season: 2}, true, "年份不符"},
		{"year unknown ok", movie, CandidateInput{Title: "流浪地球"}, false, ""},
		{"year match ok", movie, CandidateInput{Title: "流浪地球 2019 2160p", Year: 2019}, false, ""},
		{"season field mismatch", tv, CandidateInput{Title: "某某传", Year: 2024, Season: 1}, true, "季不符"},
		{"season marker CN mismatch", tv, CandidateInput{Title: "某某传 第一季", Year: 2024}, true, "续作序号不符"},
		{"season marker EN mismatch", tv, CandidateInput{Title: "某某传 Season 3", Year: 2024}, true, "续作序号不符"},
		{"season marker S0N mismatch", tv, CandidateInput{Title: "某某传 S01E05", Year: 2024}, true, "续作序号不符"},
		{"season marker CN match", tv, CandidateInput{Title: "某某传 第二季", Year: 2024}, false, ""},
		{"multi-season pack includes sub", tv, CandidateInput{Title: "某某传 S01-S02 全集", Year: 2024}, false, ""},
		{"CN season marker beats mislabeled S01 tag", Subscription{Title: "D5小队", MediaType: MediaTV, Year: 2019, Season: 1, TotalEpisodes: 13},
			CandidateInput{Title: "D5小队 第二季[全12集].D5.Xiao.Dui.2021.S01.Complete.2160p", Source: "jying"}, true, "续作序号不符"},
		{"sequel cand for plain sub", movie, CandidateInput{Title: "流浪地球2", Year: 2019}, true, "续作序号不符"},
		{"sequel cand 3 for plain sub", movie, CandidateInput{Title: "流浪地球3 2160p", Year: 2019}, true, "续作序号不符"},
		{"part marker sequel", movie, CandidateInput{Title: "流浪地球 第二部", Year: 2019}, true, "续作序号不符"},
		{"roman sequel", Subscription{Title: "Avengers", MediaType: MediaMovie, Year: 2012},
			CandidateInput{Title: "Avengers II", Year: 2012}, true, "续作序号不符"},
		{"wrong sequel number", sequel, CandidateInput{Title: "复仇者联盟4：终局之战", Year: 2026}, true, "续作序号不符"},
		{"plain cand for sequel sub", sequel, CandidateInput{Title: "复仇者联盟", Year: 2026}, true, "续作序号不符"},
		{"right sequel with subtitle", sequel, CandidateInput{Title: "复仇者联盟5：毁灭日 2160p", Year: 2026}, false, ""},
		{"first-film tail ok for plain sub", movie, CandidateInput{Title: "流浪地球1", Year: 2019}, false, ""},
		{"season marker for movie", movie, CandidateInput{Title: "流浪地球 第一季", Year: 2019}, true, "季不符"},
		{"roman sequel sub matches", Subscription{Title: "Avengers II", MediaType: MediaMovie, Year: 2015},
			CandidateInput{Title: "Avengers II 2160p", Year: 2015}, false, ""},
		{"part sequel sub matches", Subscription{Title: "流浪地球 第二部", MediaType: MediaMovie, Year: 2023},
			CandidateInput{Title: "流浪地球2", Year: 2023}, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			score, vetoed, reason := ScoreCandidate(tc.sub, tc.cand, nil, DefaultSourceWeights)
			if vetoed != tc.vetoed {
				t.Fatalf("vetoed=%v want %v (reason %q score %.1f)", vetoed, tc.vetoed, reason, score)
			}
			if tc.vetoed && !strings.Contains(reason, tc.reason) {
				t.Fatalf("reason %q, want containing %q", reason, tc.reason)
			}
			if tc.vetoed && score != 0 {
				t.Fatalf("vetoed score=%v want 0", score)
			}
		})
	}
}

// --- scoring order (pure) -----------------------------------------------------

func TestScoringOrder(t *testing.T) {
	sub := Subscription{Title: "某某传", MediaType: MediaTV, Year: 2024, Season: 1, TotalEpisodes: 12}
	missing := []int{6, 7, 8, 9, 10, 11, 12}
	score := func(in CandidateInput) float64 {
		s, vetoed, reason := ScoreCandidate(sub, in, missing, DefaultSourceWeights)
		if vetoed {
			t.Fatalf("unexpected veto %q for %+v", reason, in)
		}
		return s
	}
	pack := score(CandidateInput{Source: "hdhaven", Title: "某某传 S01 全12集", Year: 2024, EpisodeFrom: 1, EpisodeTo: 12})
	single := score(CandidateInput{Source: "hdhaven", Title: "某某传 S01E06", Year: 2024, EpisodeFrom: 6, EpisodeTo: 6})
	alreadyHave := score(CandidateInput{Source: "hdhaven", Title: "某某传 S01E01", Year: 2024, EpisodeFrom: 1, EpisodeTo: 1})
	if !(pack > single && single > alreadyHave) {
		t.Fatalf("coverage order pack=%.1f single=%.1f have=%.1f", pack, single, alreadyHave)
	}
	free := score(CandidateInput{Source: "hdhaven", Title: "某某传 S01", Year: 2024, EpisodeFrom: 1, EpisodeTo: 12, Points: 0})
	paid := score(CandidateInput{Source: "hdhaven", Title: "某某传 S01", Year: 2024, EpisodeFrom: 1, EpisodeTo: 12, Points: 8})
	if free <= paid {
		t.Fatalf("points penalty: free=%.1f paid=%.1f", free, paid)
	}
	weighted := score(CandidateInput{Source: "hdhaven", Title: "某某传 S01", Year: 2024, EpisodeFrom: 1, EpisodeTo: 12})
	unweighted := score(CandidateInput{Source: "unknown", Title: "某某传 S01", Year: 2024, EpisodeFrom: 1, EpisodeTo: 12})
	if weighted <= unweighted {
		t.Fatalf("source weight: %.1f vs %.1f", weighted, unweighted)
	}
	exact := score(CandidateInput{Source: "pt", Title: "某某传", Year: 2024, EpisodeFrom: 1, EpisodeTo: 12})
	fuzzy := score(CandidateInput{Source: "pt", Title: "某某外传", Year: 2024, EpisodeFrom: 1, EpisodeTo: 12})
	if exact <= fuzzy {
		t.Fatalf("similarity: exact=%.1f fuzzy=%.1f", exact, fuzzy)
	}
	// Title-parsed episode range feeds coverage when fields are empty.
	parsed := score(CandidateInput{Source: "pt", Title: "某某传 第6-12集", Year: 2024})
	if parsed <= alreadyHave {
		t.Fatalf("parsed range coverage: %.1f vs %.1f", parsed, alreadyHave)
	}
	if sim := TitleSimilarity("某某传", "某某传.2024.S01E06.2160p.WEB-DL.H265"); sim < 0.85 {
		t.Fatalf("release-name similarity=%.2f", sim)
	}
}

func TestMissingEpisodesAndBackoff(t *testing.T) {
	tv := Subscription{MediaType: MediaTV, Season: 1, TotalEpisodes: 5}
	if got := MissingEpisodes(tv, []int{1, 2, 4}); len(got) != 2 || got[0] != 3 || got[1] != 5 {
		t.Fatalf("missing=%v", got)
	}
	if got := MissingEpisodes(tv, []int{1, 2, 3, 4, 5, 6}); len(got) != 0 {
		t.Fatalf("complete missing=%v", got)
	}
	unknown := Subscription{MediaType: MediaTV, Season: 1}
	if got := MissingEpisodes(unknown, []int{1, 2}); got != nil {
		t.Fatalf("unknown total missing=%v want nil", got)
	}
	// Absolute numbering (P3-9): S02 carrying E31-E59 for a
	// 29-episode season is complete, not missing E1-E29.
	abs := Subscription{MediaType: MediaTV, Season: 2, TotalEpisodes: 29}
	var have []int
	for ep := 31; ep <= 59; ep++ {
		have = append(have, ep)
	}
	if got := MissingEpisodes(abs, have); len(got) != 0 {
		t.Fatalf("absolute-numbered complete missing=%v", got)
	}
	// Holed absolute run is anomaly: never complete.
	if got := MissingEpisodes(abs, have[:len(have)-1]); len(got) == 0 {
		t.Fatal("holed absolute run must not be complete")
	}
	movie := Subscription{MediaType: MediaMovie, TotalEpisodes: 1}
	if got := MissingEpisodes(movie, nil); len(got) != 1 {
		t.Fatalf("movie missing=%v", got)
	}
	if got := MissingEpisodes(movie, []int{1}); len(got) != 0 {
		t.Fatalf("movie present missing=%v", got)
	}
	want := []time.Duration{30 * time.Minute, time.Hour, 2 * time.Hour, 4 * time.Hour,
		8 * time.Hour, 16 * time.Hour, 24 * time.Hour, 24 * time.Hour}
	for i, w := range want {
		if got := BackoffDelay(i + 1); got != w {
			t.Fatalf("BackoffDelay(%d)=%v want %v", i+1, got, w)
		}
	}
}

// --- CRUD + TMDB pick -----------------------------------------------------------

func TestCreateFromTMDBAndCRUD(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{
		Searcher: SearcherFunc(func(_ context.Context, q, mt string) ([]TMDBResult, error) {
			if q == "" {
				return nil, errors.New("empty query")
			}
			return []TMDBResult{{ID: 42, Title: "某某传", Year: 2024, MediaType: MediaTV, TotalEpisodes: 12}}, nil
		}),
	})
	results, err := f.engine.SearchTMDB(ctx, "某某传", MediaTV)
	if err != nil || len(results) != 1 {
		t.Fatalf("search: %v %+v", err, results)
	}
	sub, err := f.engine.CreateFromTMDB(ctx, results[0])
	if err != nil {
		t.Fatal(err)
	}
	if sub.Season != 1 || sub.Status != StatusFollowing || sub.NextCheckAt == nil {
		t.Fatalf("created from tmdb: %+v", sub)
	}
	movie := f.mustCreate(t, Subscription{Title: "流浪地球", MediaType: MediaMovie, Year: 2019})
	if movie.TotalEpisodes != 1 || movie.Season != 0 {
		t.Fatalf("movie defaults: %+v", movie)
	}
	if _, err := f.engine.Create(ctx, Subscription{Title: "x", MediaType: "book"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid media_type err=%v", err)
	}
	sub.TotalEpisodes = 24
	if sub, err = f.engine.Update(ctx, sub); err != nil || sub.TotalEpisodes != 24 {
		t.Fatalf("update: %v %+v", err, sub)
	}
	if sub, err = f.engine.SetStatus(ctx, sub.ID, StatusPaused); err != nil || sub.Status != StatusPaused {
		t.Fatalf("pause: %v %+v", err, sub)
	}
	if list, _ := f.engine.List(ctx, StatusPaused); len(list) != 1 {
		t.Fatalf("paused list=%d", len(list))
	}
	if sub, err = f.engine.SetStatus(ctx, sub.ID, StatusFollowing); err != nil ||
		sub.NextCheckAt == nil || !sub.NextCheckAt.Equal(f.now) {
		t.Fatalf("resume due now: %v %+v", err, sub)
	}
	if err := f.engine.Delete(ctx, movie.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.Get(ctx, movie.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get deleted err=%v", err)
	}
}

// --- RunOnce: done / waiting / dedup -------------------------------------------

func TestRunOnceDoneWaitingAndCandidateDedup(t *testing.T) {
	ctx := context.Background()
	library := map[int64][]int{100: {1, 2, 3}, 200: {1, 2, 3, 4, 5}}
	f := newFixture(t, Options{
		LibraryEpisodes: func(_ context.Context, tmdbID int64, _ int) ([]int, error) {
			return library[tmdbID], nil
		},
		Source: CandidateSourceFunc(func(_ context.Context, sub Subscription, missing []int) ([]CandidateInput, error) {
			switch sub.TmdbID {
			case 200:
				if len(missing) != 7 || missing[0] != 6 {
					t.Errorf("missing passed to source=%v", missing)
				}
				good := CandidateInput{Source: "hdhaven", ResourceKey: "slug-1",
					Title: "某某传 S01 全12集", Year: 2024, Points: 0,
					Detail: json.RawMessage(`{"slug":"slug-1"}`)}
				return []CandidateInput{
					good, good, // duplicate in one batch
					{Source: "jying", ResourceKey: "r1", Title: "某某传 S01", Year: 2023}, // year veto
					{Source: "", ResourceKey: "x", Title: "no source"},                 // skipped
				}, nil
			default:
				return nil, nil // 等待资源
			}
		}),
		// OnCandidate nil: record only, never execute.
	})
	done := f.mustCreate(t, Subscription{Title: "已齐剧", TmdbID: 100, MediaType: MediaTV, Year: 2024, Season: 1, TotalEpisodes: 3})
	follow := f.mustCreate(t, Subscription{Title: "某某传", TmdbID: 200, MediaType: MediaTV, Year: 2024, Season: 1, TotalEpisodes: 12})
	waiting := f.mustCreate(t, Subscription{Title: "复仇者联盟5", TmdbID: 300, MediaType: MediaMovie, Year: 2026})

	res, err := f.engine.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Checked != 3 || res.Done != 1 || res.Waiting != 1 || res.Failed != 0 || res.Offered != 0 {
		t.Fatalf("result=%+v", res)
	}
	if got, _ := f.engine.Get(ctx, done.ID); got.Status != StatusDone || got.NextCheckAt != nil {
		t.Fatalf("done sub=%+v", got)
	}
	got, _ := f.engine.Get(ctx, waiting.ID)
	if got.Status != StatusFollowing || got.FailStreak != 0 ||
		got.NextCheckAt == nil || !got.NextCheckAt.Equal(f.now.Add(30*time.Minute)) {
		t.Fatalf("waiting sub=%+v", got)
	}
	cands, err := f.engine.ListCandidates(ctx, follow.ID, true)
	if err != nil || len(cands) != 2 {
		t.Fatalf("candidates=%+v err=%v", cands, err)
	}
	if cands[0].Vetoed || cands[0].Status != CandidatePending || !cands[1].Vetoed ||
		!strings.Contains(cands[1].VetoReason, "年份不符") {
		t.Fatalf("candidate order/veto: %+v", cands)
	}
	if usable, _ := f.engine.ListCandidates(ctx, follow.ID, false); len(usable) != 1 {
		t.Fatalf("usable=%+v", usable)
	}

	// Re-check: same resources re-found -> still 2 rows (dedup), and a
	// rejected candidate is not resurrected to pending.
	if _, err := f.engine.SetCandidateStatus(ctx, cands[0].ID, CandidateRejected); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.CheckOne(ctx, follow.ID); err != nil {
		t.Fatal(err)
	}
	cands, _ = f.engine.ListCandidates(ctx, follow.ID, true)
	if len(cands) != 2 || cands[0].Status != CandidateRejected {
		t.Fatalf("after recheck candidates=%+v", cands)
	}

	// Waiting backoff escalates without touching fail_streak.
	f.now = f.now.Add(30 * time.Minute)
	if _, err := f.engine.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = f.engine.Get(ctx, waiting.ID)
	if got.FailStreak != 0 || got.NextCheckAt == nil ||
		!got.NextCheckAt.Equal(f.now.Add(time.Hour)) {
		t.Fatalf("waiting escalate: %+v next=%v", got, got.NextCheckAt)
	}
}

// --- RunOnce: failure backoff + isolation ---------------------------------------

func TestRunOnceFailureBackoffAndIsolation(t *testing.T) {
	ctx := context.Background()
	fail := true
	f := newFixture(t, Options{
		Source: CandidateSourceFunc(func(_ context.Context, sub Subscription, _ []int) ([]CandidateInput, error) {
			if sub.Title == "坏源剧" && fail {
				return nil, errors.New("source down")
			}
			return []CandidateInput{{Source: "pt", ResourceKey: "k1", Title: sub.Title, Year: 2024}}, nil
		}),
	})
	bad := f.mustCreate(t, Subscription{Title: "坏源剧", MediaType: MediaTV, Year: 2024, Season: 1, TotalEpisodes: 12})
	good := f.mustCreate(t, Subscription{Title: "好源剧", MediaType: MediaTV, Year: 2024, Season: 1, TotalEpisodes: 12})

	res, err := f.engine.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Checked != 2 || res.Failed != 1 || res.Errors[bad.ID] == "" {
		t.Fatalf("isolation result=%+v", res)
	}
	got, _ := f.engine.Get(ctx, bad.ID)
	if got.FailStreak != 1 || got.NextCheckAt == nil ||
		!got.NextCheckAt.Equal(f.now.Add(30*time.Minute)) {
		t.Fatalf("first failure: %+v", got)
	}
	if got, _ := f.engine.Get(ctx, good.ID); got.FailStreak != 0 {
		t.Fatalf("good sub streak=%d", got.FailStreak)
	}
	// Second failure: streak 2, 1h. (Only the bad sub is due,
	// so the round is all-failed and returns ErrAllFailed.)
	f.now = f.now.Add(30 * time.Minute)
	if _, err := f.engine.RunOnce(ctx); !errors.Is(err, ErrAllFailed) {
		t.Fatalf("second failure err=%v, want ErrAllFailed", err)
	}
	got, _ = f.engine.Get(ctx, bad.ID)
	if got.FailStreak != 2 || got.NextCheckAt == nil ||
		!got.NextCheckAt.Equal(f.now.Add(time.Hour)) {
		t.Fatalf("second failure: %+v", got)
	}
	// Recovery clears the streak.
	fail = false
	f.now = f.now.Add(time.Hour)
	if _, err := f.engine.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = f.engine.Get(ctx, bad.ID)
	if got.FailStreak != 0 || got.Status != StatusFollowing {
		t.Fatalf("recovered: %+v", got)
	}
}

// --- OnCandidate hand-off ---------------------------------------------------------

func TestOnCandidateOfferedOnceAndErrorBacksOff(t *testing.T) {
	ctx := context.Background()
	var offered []Candidate
	f := newFixture(t, Options{
		Source: CandidateSourceFunc(func(_ context.Context, sub Subscription, _ []int) ([]CandidateInput, error) {
			return []CandidateInput{
				{Source: "hdhaven", ResourceKey: "free", Title: sub.Title, Year: 2026, Points: 0},
				{Source: "jying", ResourceKey: "paid", Title: sub.Title, Year: 2026, Points: 8},
			}, nil
		}),
		OnCandidate: func(_ context.Context, _ Subscription, cand Candidate) error {
			offered = append(offered, cand)
			return nil
		},
	})
	sub := f.mustCreate(t, Subscription{Title: "复仇者联盟5", MediaType: MediaMovie, Year: 2026})
	res, err := f.engine.RunOnce(ctx)
	if err != nil || res.Offered != 1 || len(offered) != 1 || offered[0].ResourceKey != "free" {
		t.Fatalf("offer: res=%+v offered=%+v err=%v", res, offered, err)
	}
	cands, _ := f.engine.ListCandidates(ctx, sub.ID, false)
	if cands[0].Status != CandidateAccepted {
		t.Fatalf("accepted marking: %+v", cands)
	}
	// Already handed off: a recheck must not offer the runner-up.
	if _, err := f.engine.CheckOne(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	if len(offered) != 1 {
		t.Fatalf("offered again: %+v", offered)
	}

	// Callback failure: candidate stays pending, streak backs off.
	f2 := newFixture(t, Options{
		Source: CandidateSourceFunc(func(_ context.Context, sub Subscription, _ []int) ([]CandidateInput, error) {
			return []CandidateInput{{Source: "hdhaven", ResourceKey: "k", Title: sub.Title, Year: 2026}}, nil
		}),
		OnCandidate: func(context.Context, Subscription, Candidate) error {
			return errors.New("unlock refused")
		},
	})
	sub2 := f2.mustCreate(t, Subscription{Title: "某电影", MediaType: MediaMovie, Year: 2026})
	res, err = f2.engine.RunOnce(ctx)
	if !errors.Is(err, ErrAllFailed) || res.Failed != 1 {
		t.Fatalf("callback failure res=%+v err=%v", res, err)
	}
	got, _ := f2.engine.Get(ctx, sub2.ID)
	cands, _ = f2.engine.ListCandidates(ctx, sub2.ID, false)
	if got.FailStreak != 1 || len(cands) != 1 || cands[0].Status != CandidatePending {
		t.Fatalf("after callback failure sub=%+v cands=%+v", got, cands)
	}
}

// --- daily brief dedup -------------------------------------------------------------

func TestDailyBriefDedup(t *testing.T) {
	ctx := context.Background()
	sends := 0
	failSend := true
	f := newFixture(t, Options{
		LibraryEpisodes: func(context.Context, int64, int) ([]int, error) {
			return []int{1, 2, 3, 4, 5}, nil
		},
		Source: CandidateSourceFunc(func(_ context.Context, sub Subscription, _ []int) ([]CandidateInput, error) {
			return []CandidateInput{{Source: "hdhaven", ResourceKey: "k1",
				Title: "某某传 S01 全12集", Year: 2024}}, nil
		}),
		BriefSender: func(_ context.Context, text string) error {
			sends++
			if failSend {
				return errors.New("tg down")
			}
			// Summary always present; the per-sub line only
			// while its candidate is fresh (<24h).
			if !strings.Contains(text, "跟进中 1 部") || !strings.Contains(text, "缺集共 7") {
				t.Errorf("brief text:\n%s", text)
			}
			if strings.Contains(text, "新候选 1 个") &&
				(!strings.Contains(text, "某某传") || !strings.Contains(text, "缺 7 集")) {
				t.Errorf("brief fresh line:\n%s", text)
			}
			return nil
		},
	})
	f.mustCreate(t, Subscription{Title: "某某传", TmdbID: 200, MediaType: MediaTV, Year: 2024, Season: 1, TotalEpisodes: 12})
	if _, err := f.engine.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if txt, err := f.engine.BuildBrief(ctx); err != nil ||
		!strings.Contains(txt, "新候选 1 个") {
		t.Fatalf("brief fresh candidates: err=%v\n%s", err, txt)
	}

	// Failed send is not marked; retry goes through.
	if sent, _, err := f.engine.SendDailyBrief(ctx, false); err == nil || sent {
		t.Fatalf("failed send: sent=%v err=%v", sent, err)
	}
	if v, _ := f.settings.Get(ctx, SettingBriefSentDate, ""); v != "" {
		t.Fatalf("marked after failure: %q", v)
	}
	failSend = false
	if sent, text, err := f.engine.SendDailyBrief(ctx, false); err != nil || !sent || text == "" {
		t.Fatalf("send: sent=%v err=%v", sent, err)
	}
	// Same day: skipped without sending; force resends.
	if sent, _, err := f.engine.SendDailyBrief(ctx, false); err != nil || sent {
		t.Fatalf("dedup: sent=%v err=%v", sent, err)
	}
	if sent, _, err := f.engine.SendDailyBrief(ctx, true); err != nil || !sent {
		t.Fatalf("force: sent=%v err=%v", sent, err)
	}
	// Next day: sends again.
	f.now = f.now.Add(25 * time.Hour)
	if sent, _, err := f.engine.SendDailyBrief(ctx, false); err != nil || !sent {
		t.Fatalf("next day: sent=%v err=%v", sent, err)
	}
	if sends != 4 { // 1 failed + 1 ok + 1 force + 1 next day
		t.Fatalf("sends=%d want 4", sends)
	}
}

// --- admin API -----------------------------------------------------------------------

func TestRegisterAdmin(t *testing.T) {
	f := newFixture(t, Options{
		Searcher: SearcherFunc(func(context.Context, string, string) ([]TMDBResult, error) {
			return []TMDBResult{{ID: 7, Title: "某某传", Year: 2024, MediaType: MediaTV, TotalEpisodes: 12}}, nil
		}),
	})
	mux := http.NewServeMux()
	f.engine.RegisterAdmin(mux, func(h http.Handler) http.Handler { return h })
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	if rec := do("GET", "/api/subs/search?q=x&media_type=tv", ""); rec.Code != 200 ||
		!strings.Contains(rec.Body.String(), "某某传") {
		t.Fatalf("search: %d %s", rec.Code, rec.Body)
	}
	rec := do("POST", "/api/subs/from-tmdb", `{"id":7,"title":"某某传","year":2024,"media_type":"tv","total_episodes":12}`)
	if rec.Code != 201 {
		t.Fatalf("from-tmdb: %d %s", rec.Code, rec.Body)
	}
	var sub Subscription
	if err := json.Unmarshal(rec.Body.Bytes(), &sub); err != nil || sub.ID == 0 {
		t.Fatalf("created: %v %s", err, rec.Body)
	}
	if rec := do("GET", "/api/subs?status=following", ""); rec.Code != 200 ||
		!strings.Contains(rec.Body.String(), "某某传") {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	if rec := do("POST", "/api/subs/99999/check", ""); rec.Code != 404 {
		t.Fatalf("missing: %d", rec.Code)
	}
	if rec := do("POST", "/api/subs", `{"title":"x","media_type":"book"}`); rec.Code != 400 {
		t.Fatalf("invalid: %d %s", rec.Code, rec.Body)
	}
	if rec := do("DELETE", "/api/subs/"+strconv.FormatInt(sub.ID, 10), ""); rec.Code != 200 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
}

// Brief length cap: many fresh-candidate lines must fit under
// Telegram's 4096-char limit with an omitted-count note.
func TestCapBrief(t *testing.T) {
	lines := make([]string, 730)
	for i := range lines {
		lines[i] = "• 《某部很长很长的剧集名字》 S01 缺 12 集（E1–E12 等） · 新候选 3 个（最佳 90 分，hdhaven，0 积分）"
	}
	text := capBrief("📺 订阅简报 2026-12-17\n跟进中 730 部，缺集共 9000，新候选 2190 个\n近 24 小时有新候选：", lines)
	if n := len([]rune(text)); n > briefMaxRunes || n > 4096 {
		t.Fatalf("brief too long: %d runes", n)
	}
	if !strings.Contains(text, "其余 ") || !strings.Contains(text, "未列") {
		t.Fatalf("missing omitted note:\n%s", text[len(text)-200:])
	}
	short := capBrief("头", []string{"• 《甲》"})
	if short != "头\n• 《甲》" {
		t.Fatalf("short brief mangled: %q", short)
	}
}

// Create deduplicates by work+season and reactivates a paused row
// instead of inserting a duplicate.
func TestCreateDedup(t *testing.T) {
	f := newFixture(t, Options{})
	ctx := context.Background()
	a := f.mustCreate(t, Subscription{Title: "某剧", TmdbID: 42, MediaType: MediaTV,
		Season: 2, TotalEpisodes: 10, Status: StatusFollowing})
	b, err := f.engine.Create(ctx, Subscription{Title: "某剧（别名）", TmdbID: 42,
		MediaType: MediaTV, Season: 2, TotalEpisodes: 10, Status: StatusFollowing})
	if err != nil || b.ID != a.ID {
		t.Fatalf("duplicate tmdb create: %+v err=%v want id %d", b, err, a.ID)
	}
	// Different season is a different subscription.
	c := f.mustCreate(t, Subscription{Title: "某剧", TmdbID: 42, MediaType: MediaTV,
		Season: 3, TotalEpisodes: 10, Status: StatusFollowing})
	if c.ID == a.ID {
		t.Fatal("different season deduplicated")
	}
	// Title identity when tmdb_id=0 (case/space-insensitive).
	d := f.mustCreate(t, Subscription{Title: "无 ID 片", MediaType: MediaMovie, Year: 2020})
	e2, err := f.engine.Create(ctx, Subscription{Title: " 无 id 片 ", MediaType: MediaMovie, Year: 2020})
	if err != nil || e2.ID != d.ID {
		t.Fatalf("duplicate title create: %+v err=%v want id %d", e2, err, d.ID)
	}
	// Paused row + following request reactivates the same row.
	if _, err := f.engine.SetStatus(ctx, a.ID, StatusPaused); err != nil {
		t.Fatal(err)
	}
	r, err := f.engine.Create(ctx, Subscription{Title: "某剧", TmdbID: 42,
		MediaType: MediaTV, Season: 2, Status: StatusFollowing})
	if err != nil || r.ID != a.ID || r.Status != StatusFollowing {
		t.Fatalf("reactivate: %+v err=%v", r, err)
	}
	subs, err := f.engine.List(ctx, "")
	if err != nil || len(subs) != 3 {
		t.Fatalf("subs=%d err=%v, want 3", len(subs), err)
	}
}

// RunOnce with every due subscription failing returns ErrAllFailed.
func TestRunOnceAllFailed(t *testing.T) {
	f := newFixture(t, Options{
		LibraryEpisodes: func(context.Context, int64, int) ([]int, error) {
			return nil, errors.New("library down")
		},
	})
	f.mustCreate(t, Subscription{Title: "甲", TmdbID: 1, MediaType: MediaTV,
		Season: 1, TotalEpisodes: 5, Status: StatusFollowing})
	res, err := f.engine.RunOnce(context.Background())
	if !errors.Is(err, ErrAllFailed) || res.Failed != 1 || res.Error == "" {
		t.Fatalf("all-fail run: res=%+v err=%v", res, err)
	}
}

func TestMissingEpisodesRange(t *testing.T) {
	sub := Subscription{MediaType: MediaTV, Season: 1, TotalEpisodes: 10, EpisodeFrom: 5}
	if got := MissingEpisodes(sub, []int{1, 2, 3, 4, 5, 7}); len(got) != 4 || got[0] != 6 || got[3] != 10 {
		t.Fatalf("from-range missing = %v, want [6 8 9 10]", got)
	}
	sub.EpisodeTo = 7
	if got := MissingEpisodes(sub, []int{5, 6, 7}); len(got) != 0 {
		t.Fatalf("bounded complete missing = %v", got)
	}
	sub.TotalEpisodes = 0
	if got := MissingEpisodes(sub, []int{5, 7}); len(got) != 1 || got[0] != 6 {
		t.Fatalf("bounded unknown-total missing = %v", got)
	}
}

// Range follow-ups: candidates entirely outside the subscribed
// range are vetoed and never offered (even with unknown total,
// where missing=nil and the best candidate would otherwise win),
// and a bounded range completes instead of parking as returning.
func TestRangeCandidateOutsideAndBoundedDone(t *testing.T) {
	sub := Subscription{Title: "某剧", MediaType: MediaTV, Season: 1,
		Year: 2026, EpisodeFrom: 5, EpisodeTo: 7}
	if _, vetoed, _ := ScoreCandidate(sub, CandidateInput{
		Title: "某剧 S01E01-E04 1080p", Year: 2026,
		EpisodeFrom: 1, EpisodeTo: 4}, nil, nil); !vetoed {
		t.Fatal("candidate before range not vetoed")
	}
	if _, vetoed, _ := ScoreCandidate(sub, CandidateInput{
		Title: "某剧 S01E08-E10 1080p", Year: 2026,
		EpisodeFrom: 8, EpisodeTo: 10}, nil, nil); !vetoed {
		t.Fatal("candidate after range not vetoed")
	}
	if _, vetoed, _ := ScoreCandidate(sub, CandidateInput{
		Title: "某剧 S01E05-E07 1080p", Year: 2026,
		EpisodeFrom: 5, EpisodeTo: 7}, nil, nil); vetoed {
		t.Fatal("candidate inside range vetoed")
	}
	pool := []Candidate{
		{ID: 1, Status: CandidatePending, Score: 95, EpisodeFrom: 1, EpisodeTo: 4},
		{ID: 2, Status: CandidatePending, Score: 90, EpisodeFrom: 5, EpisodeTo: 7},
	}
	// From-only range with unknown total: missing=nil.
	fromOnly := sub
	fromOnly.EpisodeTo = 0
	if _, pick, _ := pickOfferable(fromOnly, nil, pool, 50, nil); pick != 1 {
		t.Fatalf("pickOfferable unknown-total pick = %d, want 1 (inside range)", pick)
	}
	if parkReturning(sub) {
		t.Fatal("bounded range must not park as returning")
	}
	sub.EpisodeTo = 0
	if !parkReturning(sub) {
		t.Fatal("unbounded TV range should park as returning")
	}
}
