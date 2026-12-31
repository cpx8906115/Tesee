package subs

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
)

// fakeStructuredSource records which sources were searched and
// returns canned per-source results.
type fakeStructuredSource struct {
	results  map[string]SourceResult
	inputs   map[string][]CandidateInput
	searched []string
}

func (f *fakeStructuredSource) SearchCandidates(ctx context.Context,
	sub Subscription, missing []int) ([]CandidateInput, error) {
	inputs, _, err := f.SearchCandidatesStructured(ctx, sub, missing, "", nil)
	return inputs, err
}

func (f *fakeStructuredSource) SearchCandidatesStructured(ctx context.Context,
	sub Subscription, missing []int, onlySource string,
	emit func(SourceResult)) ([]CandidateInput, []SourceResult, error) {
	sources := []string{"hdhaven", "jying"}
	if onlySource != "" {
		sources = []string{onlySource}
	}
	var out []CandidateInput
	var results []SourceResult
	succeeded := 0
	for _, source := range sources {
		f.searched = append(f.searched, source)
		r := f.results[source]
		r.Source = source
		r.Label = SourceLabel(source)
		results = append(results, r)
		if emit != nil {
			emit(r)
		}
		if !r.Failed() {
			succeeded++
			out = append(out, f.inputs[source]...)
		}
	}
	if succeeded == 0 {
		return nil, results, errors.New("candidate sources all unavailable")
	}
	return out, results, nil
}

// A1: streamed check emits start -> per-source -> done, the
// outcome + source health persist, and a single-source retry
// searches only that source.
func TestStreamCheckStructuredOutcomeHealth(t *testing.T) {
	ctx := context.Background()
	src := &fakeStructuredSource{
		results: map[string]SourceResult{
			"hdhaven": {Status: "auth_expired", Message: "HDHaven 登录失效，需重新绑定/登录"},
			"jying":   {Status: "empty", Message: "聚影 暂无候选"},
		},
		inputs: map[string][]CandidateInput{},
	}
	f := newFixture(t, Options{
		Source: src,
		LibraryEpisodes: func(context.Context, int64, int) ([]int, error) {
			return []int{1, 2}, nil
		},
	})
	sub := f.mustCreate(t, Subscription{
		Title: "大夏守墓人", MediaType: MediaTV, Season: 1, TotalEpisodes: 40,
	})
	var events []CheckEvent
	got, err := f.engine.CheckOneStream(ctx, sub.ID, "",
		func(ev CheckEvent) { events = append(events, ev) })
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 4 || events[0].Type != "start" ||
		events[1].Type != "source" || events[1].Result.Source != "hdhaven" ||
		events[2].Result.Source != "jying" || events[3].Type != "done" {
		t.Fatalf("events = %+v", events)
	}
	// Actionable auth failure outranks plain 等待资源.
	if got.LastOutcomeCode != OutcomeSourceAuthExpired ||
		!strings.Contains(got.LastOutcomeDetail, "登录失效") {
		t.Fatalf("outcome = %q %q", got.LastOutcomeCode, got.LastOutcomeDetail)
	}
	health, err := f.engine.SourceHealthList(ctx)
	if err != nil {
		t.Fatal(err)
	}
	bySource := map[string]SourceHealth{}
	for _, h := range health {
		bySource[h.Source] = h
	}
	if bySource["hdhaven"].Status != "auth_expired" ||
		bySource["hdhaven"].ConsecutiveFailures != 1 {
		t.Fatalf("hdhaven health = %+v", bySource["hdhaven"])
	}
	if bySource["jying"].Status != "empty" ||
		bySource["jying"].ConsecutiveFailures != 0 {
		t.Fatalf("jying health = %+v", bySource["jying"])
	}
	// Single-source retry: only jying searched.
	src.searched = nil
	if _, err := f.engine.CheckOneSource(ctx, sub.ID, "jying"); err != nil {
		t.Fatal(err)
	}
	if len(src.searched) != 1 || src.searched[0] != "jying" {
		t.Fatalf("searched = %v, want [jying]", src.searched)
	}
}

// A1: NDJSON endpoint + sources/calendar routes through HTTP.
func TestStreamAndSourcesHTTP(t *testing.T) {
	ctx := context.Background()
	src := &fakeStructuredSource{
		results: map[string]SourceResult{
			"hdhaven": {Status: "empty", Message: "HDHaven 暂无候选"},
			"jying":   {Status: "empty", Message: "聚影 暂无候选"},
		},
		inputs: map[string][]CandidateInput{},
	}
	f := newFixture(t, Options{Source: src})
	sub := f.mustCreate(t, Subscription{
		Title: "大夏守墓人", MediaType: MediaTV, Season: 1, TotalEpisodes: 40,
	})
	mux := http.NewServeMux()
	f.engine.RegisterAdmin(mux, func(h http.Handler) http.Handler { return h })
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	rec := do("POST", "/api/subs/"+itoa(sub.ID)+"/check/stream?source=jying", "")
	if rec.Code != 200 ||
		!strings.Contains(rec.Header().Get("Content-Type"), "ndjson") {
		t.Fatalf("stream = %d %s", rec.Code, rec.Body.String())
	}
	lines := strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("ndjson lines = %v", lines)
	}
	var last CheckEvent
	if err := json.Unmarshal([]byte(lines[2]), &last); err != nil ||
		last.Type != "done" || last.OutcomeCode != OutcomeWaitingResource {
		t.Fatalf("last event = %+v err=%v", last, err)
	}
	if rec := do("POST", "/api/subs/"+itoa(sub.ID)+"/check/stream?source=pt", ""); rec.Code != 400 {
		t.Fatalf("bad source = %d, want 400", rec.Code)
	}
	if rec := do("POST", "/api/subs/99999/check/stream", ""); rec.Code != 404 {
		t.Fatalf("missing sub stream = %d, want 404", rec.Code)
	}
	rec = do("GET", "/api/subs/sources", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "jying") {
		t.Fatalf("sources = %d %s", rec.Code, rec.Body.String())
	}
	rec = do("GET", "/api/subs/calendar", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"kind":"check"`) {
		t.Fatalf("calendar = %d %s", rec.Code, rec.Body.String())
	}
	_ = ctx
}

func itoa(id int64) string { return strconv.FormatInt(id, 10) }

// A3: calendar distinguishes air (cached per-episode + v1
// next-episode fallback) / check / done.
func TestCalendarAirCheckDone(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	sub := f.mustCreate(t, Subscription{
		Title: "大夏守墓人", TmdbID: 297924, MediaType: MediaTV,
		Season: 1, TotalEpisodes: 40,
	})
	done := f.mustCreate(t, Subscription{
		Title: "完结剧", TmdbID: 111, MediaType: MediaTV,
		Season: 1, TotalEpisodes: 12, Status: StatusDone,
	})
	today := f.now.Format("2006-01-02")
	tomorrow := f.now.AddDate(0, 0, 1).Format("2006-01-02")
	pool := f.engine.pool
	if _, err := pool.Exec(ctx, `
INSERT INTO tmdb_tv_totals(tmdb_id,title,status,total_episodes,seasons,
  next_air_date,next_season_no,next_episode_no)
VALUES(297924,'大夏守墓人','Returning Series',40,'{"1":40}'::jsonb,$1,1,24)
ON CONFLICT(tmdb_id) DO UPDATE SET next_air_date=EXCLUDED.next_air_date,
  next_season_no=1,next_episode_no=24`, tomorrow); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO tmdb_episode_airdates(tmdb_id,season,episode,air_date,name)
VALUES(297924,1,23,$1,'第二十三集')`, today); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE subscriptions SET next_check_at=$2 WHERE id=$1`,
		sub.ID, f.now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	events, err := f.engine.Calendar(ctx,
		f.now.AddDate(0, 0, -1).Format("2006-01-02"),
		f.now.AddDate(0, 0, 7).Format("2006-01-02"))
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string][]CalendarEvent{}
	for _, ev := range events {
		kinds[ev.Kind] = append(kinds[ev.Kind], ev)
	}
	if len(kinds["air"]) != 2 {
		t.Fatalf("air events = %+v", kinds["air"])
	}
	// Cached E23 today + v1 fallback E24 tomorrow.
	if kinds["air"][0].Episode != 23 || kinds["air"][0].Date != today ||
		kinds["air"][1].Episode != 24 || kinds["air"][1].Date != tomorrow ||
		kinds["air"][1].NextSeasonNo != 1 {
		t.Fatalf("air events = %+v", kinds["air"])
	}
	if len(kinds["check"]) != 1 || kinds["check"][0].SubID != sub.ID {
		t.Fatalf("check events = %+v", kinds["check"])
	}
	foundDone := false
	for _, ev := range kinds["done"] {
		if ev.SubID == done.ID {
			foundDone = true
		}
	}
	if !foundDone {
		t.Fatalf("done events = %+v", kinds["done"])
	}
	if _, err := f.engine.Calendar(ctx, "2026-13-01", ""); err == nil {
		t.Fatal("bad from date must fail")
	}
}

// A4: paid candidate preview is needs-unlock (no link leak);
// a visible share candidate previews annotated and a covering
// selection transfers + marks accepted; write gate closed
// refuses transfer.
func TestPreviewAndTransferSelected(t *testing.T) {
	ctx := context.Background()
	tree := drives.ShareTree{Drive: "115", Root: []*drives.ShareNode{
		{ID: "f1", Name: "大夏守墓人.S01E01.mkv"},
		{ID: "f2", Name: "大夏守墓人.S01E02.mkv"},
		{ID: "f3", Name: "大夏守墓人.S01E03.mkv"},
	}, TotalFiles: 3}
	var transferred []string
	f := newFixture(t, Options{
		LibraryEpisodes: func(context.Context, int64, int) ([]int, error) {
			return []int{1, 2}, nil
		},
		SharePreview: func(context.Context, string, string, string) (drives.ShareTree, error) {
			// Deep-ish copy: annotation mutates nodes.
			cp := tree
			cp.Root = make([]*drives.ShareNode, len(tree.Root))
			for i, n := range tree.Root {
				node := *n
				cp.Root[i] = &node
			}
			return cp, nil
		},
		ShareTransferSelected: func(_ context.Context,
			req SelectedTransferRequest) (SelectedTransferResult, error) {
			transferred = req.SelectedIDs
			return SelectedTransferResult{OK: true, Status: "ok",
				Message: "已选集转存", TargetDir: "最近接收"}, nil
		},
	})
	sub := f.mustCreate(t, Subscription{
		Title: "大夏守墓人", MediaType: MediaTV, Season: 1, TotalEpisodes: 3,
	})
	paidDetail, _ := json.Marshal(candidateDetail{
		Slug: "abc", PanType: "115", NeedsUnlock: true,
		Link: "https://115.com/s/secret?password=1234",
	})
	freeDetail, _ := json.Marshal(candidateDetail{
		PanType: "115", Link: "https://115.com/s/free1?password=1234",
	})
	cands, err := f.engine.UpsertCandidates(ctx, sub, []int{3}, []CandidateInput{
		{Source: "hdhaven", ResourceKey: "paid1", Title: sub.Title,
			EpisodeFrom: 1, EpisodeTo: 3, Points: 5, Detail: paidDetail},
		{Source: "radar", ResourceKey: "free1", Title: sub.Title,
			EpisodeFrom: 1, EpisodeTo: 3, Points: 0, Detail: freeDetail},
	})
	if err != nil {
		t.Fatal(err)
	}
	var paid, free Candidate
	for _, c := range cands {
		if c.Source == "hdhaven" {
			paid = c
		} else {
			free = c
		}
	}
	if _, err := f.engine.PreviewCandidate(ctx, paid.ID); !errors.Is(err, ErrNeedsUnlock) {
		t.Fatalf("paid preview err = %v, want ErrNeedsUnlock", err)
	} else if strings.Contains(err.Error(), "secret") {
		t.Fatalf("paid preview leaked link: %v", err)
	}
	preview, err := f.engine.PreviewCandidate(ctx, free.ID)
	if err != nil {
		t.Fatal(err)
	}
	if preview.AutoPlan.Mode != "selected" ||
		len(preview.AutoPlan.SelectedIDs) != 1 ||
		preview.AutoPlan.SelectedIDs[0] != "f3" {
		t.Fatalf("auto plan = %+v", preview.AutoPlan)
	}
	// Write gate closed: transfer refused before execution.
	if _, _, err := f.engine.TransferCandidateSelected(ctx, free.ID,
		[]string{"f3"}); !errors.Is(err, ErrCandidateDeferredPreSpend) {
		t.Fatalf("gate-closed transfer err = %v", err)
	}
	if len(transferred) != 0 {
		t.Fatal("transfer executed behind closed gate")
	}
	if err := f.settings.Set(ctx, KeyWriteEnabled, "1"); err != nil {
		t.Fatal(err)
	}
	res, _, err := f.engine.TransferCandidateSelected(ctx, free.ID,
		[]string{"f3"})
	if err != nil || !res.OK {
		t.Fatalf("transfer = %+v err=%v", res, err)
	}
	if len(transferred) != 1 || transferred[0] != "f3" {
		t.Fatalf("transferred = %v", transferred)
	}
	after, err := f.engine.ListCandidates(ctx, sub.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range after {
		if c.ID == free.ID && c.Status != CandidateAccepted {
			t.Fatalf("covering selection status = %q, want accepted", c.Status)
		}
	}
	// Unknown selection id refused.
	if _, _, err := f.engine.TransferCandidateSelected(ctx, free.ID,
		[]string{"nope"}); err == nil {
		t.Fatal("unknown selection must fail")
	}
}
