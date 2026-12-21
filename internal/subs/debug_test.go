package subs

import (
	"context"
	"strings"
	"testing"
)

func reasonCodes(cd CandidateDebug) map[string]DebugReason {
	out := map[string]DebugReason{}
	for _, r := range cd.Reasons {
		out[r.Code] = r
	}
	return out
}

func findDebug(t *testing.T, rows []CandidateDebug, key string) CandidateDebug {
	t.Helper()
	for _, r := range rows {
		if r.ResourceKey == key {
			return r
		}
	}
	t.Fatalf("candidate %q not in debug rows %+v", key, rows)
	return CandidateDebug{}
}

// --- regex rules in scoring ---------------------------------------------------

func TestRegexRulesVeto(t *testing.T) {
	base := Subscription{Title: "某某传", MediaType: MediaTV, Year: 2024, Season: 2, TotalEpisodes: 12}
	cases := []struct {
		name    string
		include string
		exclude string
		title   string
		vetoed  bool
		reason  string
	}{
		{"include match", `2160p`, "", "某某传 第二季 2160p", false, ""},
		{"include miss", `2160p`, "", "某某传 第二季 720p", true, "正则排除（标题未匹配包含正则"},
		{"include case-insensitive flag", `(?i)web-dl`, "", "某某传 第二季 WEB-DL", false, ""},
		{"exclude hit", "", `枪版|CAM`, "某某传 第二季 枪版", true, "正则排除（标题匹配排除正则"},
		{"exclude miss", "", `枪版|CAM`, "某某传 第二季 2160p", false, ""},
		{"no rules", "", "", "某某传 第二季 枪版", false, ""},
		{"invalid include ignored", `[`, "", "某某传 第二季 2160p", false, ""},
		{"invalid exclude ignored", "", `(`, "某某传 第二季 2160p", false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sub := base
			sub.IncludeRegex, sub.ExcludeRegex = tc.include, tc.exclude
			score, vetoed, reason := ScoreCandidate(sub,
				CandidateInput{Source: "hdhaven", ResourceKey: "k", Title: tc.title, Year: 2024, Season: 2},
				[]int{5}, DefaultSourceWeights)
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

func TestRegexInvalidWarnsNotVetoes(t *testing.T) {
	sub := Subscription{Title: "某某传", MediaType: MediaTV, Year: 2024, Season: 2,
		TotalEpisodes: 12, IncludeRegex: "[", ExcludeRegex: "("}
	warnings := ValidateRegexRules(sub)
	if len(warnings) != 2 ||
		!strings.Contains(warnings[0], "包含正则非法") ||
		!strings.Contains(warnings[1], "排除正则非法") {
		t.Fatalf("warnings=%v", warnings)
	}
	if got := ValidateRegexRules(Subscription{IncludeRegex: "2160p"}); len(got) != 0 {
		t.Fatalf("valid rule warnings=%v", got)
	}
	rows := DebugCandidates(sub, []int{5}, []CandidateInput{
		{Source: "hdhaven", ResourceKey: "good", Title: "某某传 第二季 E05 2160p", Year: 2024},
	}, DebugOptions{})
	cd := findDebug(t, rows, "good")
	if cd.Vetoed || !cd.Offerable || !cd.Selected {
		t.Fatalf("invalid regex must not kill candidate: %+v", cd)
	}
	codes := reasonCodes(cd)
	for _, code := range []string{"invalid_include_regex", "invalid_exclude_regex"} {
		r, ok := codes[code]
		if !ok || r.Blocking {
			t.Fatalf("missing non-blocking %s in %+v", code, cd.Reasons)
		}
	}
}

// --- debug reasons (pure) -----------------------------------------------------

func TestDebugCandidatesReasons(t *testing.T) {
	sub := Subscription{Title: "某某传", MediaType: MediaTV, Year: 2024, Season: 2,
		TotalEpisodes: 12, Status: StatusFollowing, ExcludeRegex: "枪版"}
	inputs := []CandidateInput{
		{Source: "hdhaven", ResourceKey: "good", Title: "某某传 第二季 E05-E06 2160p", Year: 2024},
		{Source: "hdhaven", ResourceKey: "year", Title: "某某传 第二季 E05-E06", Year: 2023},
		{Source: "hdhaven", ResourceKey: "season", Title: "某某传 第一季 E05-E06", Year: 2024},
		{Source: "hdhaven", ResourceKey: "regex", Title: "某某传 第二季 E05-E06 枪版", Year: 2024},
		{Source: "hdhaven", ResourceKey: "inlib", Title: "某某传 第二季 E01-E04", Year: 2024},
		{Source: "hdhaven", ResourceKey: "nocov", Title: "某某传 第二季 E10", Year: 2024},
		{Source: "hdhaven", ResourceKey: "points", Title: "某某传 第二季 E05-E06 2160p", Year: 2024, Points: 20},
		{Source: "hdhaven", ResourceKey: "lowscore", Title: "完全无关的片子 E05", Year: 2024, Season: 2},
		{Source: "hdhaven", ResourceKey: "range0", Title: "某某传 第二季 全集", Year: 2024},
		{Source: "hdhaven", ResourceKey: "lowyield", Title: "某某传 第二季 合集", Year: 2024,
			EpisodeFrom: 1, EpisodeTo: 30},
	}
	rows := DebugCandidates(sub, []int{5, 6}, inputs, DebugOptions{
		PointsCaps: map[string]int{"hdhaven": 6},
		Have:       []int{1, 2, 3, 4}, HaveKnown: true,
	})
	if len(rows) != len(inputs) {
		t.Fatalf("rows=%d want %d", len(rows), len(inputs))
	}

	good := findDebug(t, rows, "good")
	if !good.Selected || !good.Offerable || good.Vetoed {
		t.Fatalf("good not selected: %+v", good)
	}
	if len(good.CoversMissing) != 2 {
		t.Fatalf("good covers=%v want [5 6]", good.CoversMissing)
	}
	if _, ok := reasonCodes(good)["selected"]; !ok {
		t.Fatalf("good reasons=%+v", good.Reasons)
	}

	want := map[string]string{
		"year":     "year_mismatch",
		"season":   "season_marker",
		"regex":    "regex_exclude",
		"inlib":    "already_in_library",
		"nocov":    "no_missing_coverage",
		"points":   "points_over_cap",
		"lowscore": "low_score",
		"range0":   "range_unknown",
		"lowyield": "low_yield",
	}
	for key, code := range want {
		cd := findDebug(t, rows, key)
		r, ok := reasonCodes(cd)[code]
		if !ok {
			t.Fatalf("%s: missing reason %s in %+v", key, code, cd.Reasons)
		}
		_ = r
	}
	for _, key := range []string{"year", "season", "regex"} {
		if cd := findDebug(t, rows, key); !cd.Vetoed || cd.Offerable {
			t.Fatalf("%s should be vetoed/not offerable: %+v", key, cd)
		}
	}
	for _, key := range []string{"inlib", "nocov", "lowscore"} {
		if cd := findDebug(t, rows, key); cd.Offerable {
			t.Fatalf("%s should not be offerable: %+v", key, cd)
		}
	}
	// Points over cap: still in the pool (tried, deferred for
	// confirmation), but flagged blocking + NeedsConfirm.
	points := findDebug(t, rows, "points")
	if !points.NeedsConfirm || !reasonCodes(points)["points_over_cap"].Blocking {
		t.Fatalf("points debug: %+v", points)
	}
	if !strings.Contains(reasonCodes(points)["points_over_cap"].Message, "积分超限") {
		t.Fatalf("points message: %+v", points.Reasons)
	}
	// Exactly one selected.
	selected := 0
	for _, r := range rows {
		if r.Selected {
			selected++
		}
	}
	if selected != 1 {
		t.Fatalf("selected=%d want 1", selected)
	}
	// Reasons are Chinese.
	if msg := reasonCodes(findDebug(t, rows, "year"))["year_mismatch"].Message; !strings.Contains(msg, "年份不符") {
		t.Fatalf("year message %q", msg)
	}
}

func TestDebugCandidatesAllVetoReasonsListed(t *testing.T) {
	// Year + season + regex all wrong: debug lists every reason,
	// while the persisted veto_reason keeps the first （年份）.
	sub := Subscription{Title: "某某传", MediaType: MediaTV, Year: 2024, Season: 2,
		TotalEpisodes: 12, ExcludeRegex: "枪版"}
	in := CandidateInput{Source: "hdhaven", ResourceKey: "bad",
		Title: "某某传 第一季 E05 枪版", Year: 2020}
	rows := DebugCandidates(sub, []int{5}, []CandidateInput{in}, DebugOptions{})
	codes := reasonCodes(rows[0])
	for _, code := range []string{"year_mismatch", "season_marker", "regex_exclude"} {
		if _, ok := codes[code]; !ok {
			t.Fatalf("missing %s in %+v", code, rows[0].Reasons)
		}
	}
	if _, _, reason := ScoreCandidate(sub, in, []int{5}, nil); !strings.Contains(reason, "年份不符") {
		t.Fatalf("persisted reason=%q want 年份不符 first", reason)
	}
}

func TestDebugCandidatesCompletePausedAccepted(t *testing.T) {
	// Movie already in library.
	movie := Subscription{Title: "流浪地球", MediaType: MediaMovie, Year: 2019, Status: StatusFollowing}
	rows := DebugCandidates(movie, []int{}, []CandidateInput{
		{Source: "hdhaven", ResourceKey: "m", Title: "流浪地球 2019 2160p", Year: 2019},
	}, DebugOptions{Have: []int{1}, HaveKnown: true})
	if rows[0].Offerable || rows[0].Selected {
		t.Fatalf("complete movie offerable: %+v", rows[0])
	}
	if _, ok := reasonCodes(rows[0])["already_in_library"]; !ok {
		t.Fatalf("complete movie reasons=%+v", rows[0].Reasons)
	}

	// Paused subscription.
	paused := Subscription{Title: "某某传", MediaType: MediaTV, Year: 2024, Season: 2,
		TotalEpisodes: 12, Status: StatusPaused}
	rows = DebugCandidates(paused, []int{5}, []CandidateInput{
		{Source: "hdhaven", ResourceKey: "p", Title: "某某传 第二季 E05", Year: 2024},
	}, DebugOptions{})
	if rows[0].Offerable {
		t.Fatalf("paused offerable: %+v", rows[0])
	}
	if _, ok := reasonCodes(rows[0])["sub_not_following"]; !ok {
		t.Fatalf("paused reasons=%+v", rows[0].Reasons)
	}

	// Accepted coverage blocks a duplicate pending pack.
	tv := Subscription{Title: "某某传", MediaType: MediaTV, Year: 2024, Season: 2,
		TotalEpisodes: 12, Status: StatusFollowing}
	rows = DebugCandidates(tv, []int{5, 6}, []CandidateInput{
		{Source: "hdhaven", ResourceKey: "dup", Title: "某某传 第二季 E05-E06 2160p", Year: 2024},
	}, DebugOptions{Accepted: []Candidate{
		{Source: "hdhaven", ResourceKey: "acc", Title: "某某传 第二季 E05-E06",
			Status: CandidateAccepted, EpisodeFrom: 5, EpisodeTo: 6, Score: 90},
	}})
	if rows[0].Offerable || rows[0].Selected {
		t.Fatalf("duplicate of accepted offerable: %+v", rows[0])
	}
	if _, ok := reasonCodes(rows[0])["covered_by_accepted"]; !ok {
		t.Fatalf("duplicate reasons=%+v", rows[0].Reasons)
	}
}

// --- regex rules persisted + pool behaviour (DB) -------------------------------

func TestRegexRulesPersistAndPool(t *testing.T) {
	ctx := context.Background()
	var offered []Candidate
	f := newFixture(t, Options{
		LibraryEpisodes: func(_ context.Context, _ int64, _ int) ([]int, error) {
			return []int{1, 2, 3, 4}, nil
		},
		Source: CandidateSourceFunc(func(_ context.Context, _ Subscription, _ []int) ([]CandidateInput, error) {
			return nil, nil // pool-only round
		}),
		OnCandidate: func(_ context.Context, _ Subscription, c Candidate) error {
			offered = append(offered, c)
			return nil
		},
	})
	sub := f.mustCreate(t, Subscription{
		Title: "某某传", TmdbID: 777, MediaType: MediaTV, Year: 2024,
		Season: 2, TotalEpisodes: 12, ExcludeRegex: "枪版",
	})
	if sub.ExcludeRegex != "枪版" {
		t.Fatalf("created exclude_regex=%q", sub.ExcludeRegex)
	}
	// Dedup create with empty rules preserves; with new rules updates.
	again := f.mustCreate(t, Subscription{
		Title: "某某传", TmdbID: 777, MediaType: MediaTV, Year: 2024, Season: 2,
	})
	if again.ID != sub.ID || again.ExcludeRegex != "枪版" {
		t.Fatalf("dedup empty rules wiped rule: %+v", again)
	}
	again = f.mustCreate(t, Subscription{
		Title: "某某传", TmdbID: 777, MediaType: MediaTV, Year: 2024, Season: 2,
		IncludeRegex: "2160p",
	})
	if again.IncludeRegex != "2160p" || again.ExcludeRegex != "" {
		t.Fatalf("dedup with rules did not update both: %+v", again)
	}
	// Update clears rules with empty strings.
	again.IncludeRegex, again.ExcludeRegex = "", "枪版"
	sub, err := f.engine.Update(ctx, again)
	if err != nil || sub.IncludeRegex != "" || sub.ExcludeRegex != "枪版" {
		t.Fatalf("update rules: %+v err=%v", sub, err)
	}
	if sub.NextCheckAt == nil || !sub.NextCheckAt.Equal(f.now) {
		t.Fatalf("rule change should wake subscription: next=%v now=%v", sub.NextCheckAt, f.now)
	}

	// Scoring persists the regex veto.
	cands, err := f.engine.UpsertCandidates(ctx, sub, []int{5, 6}, []CandidateInput{
		{Source: "hdhaven", ResourceKey: "bad", Title: "某某传 第二季 E05-E06 枪版", Year: 2024},
		{Source: "hdhaven", ResourceKey: "good", Title: "某某传 第二季 E05-E06 2160p", Year: 2024},
	})
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]Candidate{}
	for _, c := range cands {
		byKey[c.ResourceKey] = c
	}
	if !byKey["bad"].Vetoed || !strings.Contains(byKey["bad"].VetoReason, "正则排除") {
		t.Fatalf("regex candidate not vetoed: %+v", byKey["bad"])
	}
	if byKey["good"].Vetoed {
		t.Fatalf("good candidate vetoed: %+v", byKey["good"])
	}

	// Tighten the rule after the good candidate is already in the
	// pool: offer time re-checks, so it must not be offered even
	// though its stored veto flag is still false.
	sub.ExcludeRegex = "2160p"
	if sub, err = f.engine.Update(ctx, sub); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.CheckOne(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	if len(offered) != 0 {
		t.Fatalf("regex-tightened pool candidate was offered: %+v", offered)
	}
	rep, err := f.engine.DebugSubscription(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	good := findDebug(t, rep.Candidates, "good")
	if !good.Vetoed || good.Offerable || good.StoredVetoed {
		t.Fatalf("debug tightened candidate: %+v", good)
	}
	codes := reasonCodes(good)
	if _, ok := codes["regex_exclude"]; !ok {
		t.Fatalf("debug missing regex_exclude: %+v", good.Reasons)
	}
	if _, ok := codes["stored_veto_stale"]; !ok {
		t.Fatalf("debug missing stored_veto_stale: %+v", good.Reasons)
	}
	// Neither candidate can be picked: "good" is regex-vetoed
	// under the tightened rule (live re-check), "bad" is allowed
	// by the new rule but its stored veto still blocks it until
	// a re-search refreshes the row.
	bad := findDebug(t, rep.Candidates, "bad")
	if bad.Vetoed || !bad.StoredVetoed || bad.Offerable {
		t.Fatalf("debug relaxed candidate: %+v", bad)
	}
	if _, ok := reasonCodes(bad)["stored_veto_stale"]; !ok {
		t.Fatalf("bad missing stored_veto_stale: %+v", bad.Reasons)
	}
	if rep.SelectedCandidateID != 0 || rep.Summary.Offerable != 0 ||
		rep.Summary.Vetoed != 1 || rep.Summary.Blocked != 1 {
		t.Fatalf("debug summary: %+v selected=%d", rep.Summary, rep.SelectedCandidateID)
	}
}

func TestDebugSubscriptionReport(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{
		LibraryEpisodes: func(_ context.Context, _ int64, _ int) ([]int, error) {
			return []int{1, 2, 3, 4}, nil
		},
	})
	if err := f.settings.Set(ctx, KeyHDHavenMaxPoints, "6"); err != nil {
		t.Fatal(err)
	}
	sub := f.mustCreate(t, Subscription{
		Title: "某某传", TmdbID: 888, MediaType: MediaTV, Year: 2024,
		Season: 2, TotalEpisodes: 12, IncludeRegex: "(?i)2160p",
	})
	if _, err := f.engine.UpsertCandidates(ctx, sub, []int{5, 6, 7, 8, 9, 10, 11, 12}, []CandidateInput{
		{Source: "hdhaven", ResourceKey: "free", Title: "某某传 第二季 E05-E06 2160p", Year: 2024},
		{Source: "hdhaven", ResourceKey: "paid", Title: "某某传 第二季 E05-E06 2160p", Year: 2024, Points: 20},
		{Source: "hdhaven", ResourceKey: "miss", Title: "某某传 第二季 E05-E06 720p", Year: 2024},
		{Source: "hdhaven", ResourceKey: "inlib", Title: "某某传 第二季 E01-E04 2160p", Year: 2024},
	}); err != nil {
		t.Fatal(err)
	}
	rep, err := f.engine.DebugSubscription(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.MissingKnown || len(rep.Missing) != 8 || rep.Complete {
		t.Fatalf("missing=%v known=%v complete=%v", rep.Missing, rep.MissingKnown, rep.Complete)
	}
	if rep.Summary.Total != 4 || rep.Summary.Vetoed != 1 {
		t.Fatalf("summary=%+v", rep.Summary)
	}
	free := findDebug(t, rep.Candidates, "free")
	if !free.Selected || rep.SelectedCandidateID != free.CandidateID {
		t.Fatalf("free not selected: %+v rep selected=%d", free, rep.SelectedCandidateID)
	}
	paid := findDebug(t, rep.Candidates, "paid")
	if !paid.NeedsConfirm {
		t.Fatalf("paid should need confirm over cap 6: %+v", paid)
	}
	if _, ok := reasonCodes(paid)["points_over_cap"]; !ok {
		t.Fatalf("paid reasons=%+v", paid.Reasons)
	}
	miss := findDebug(t, rep.Candidates, "miss")
	if !miss.Vetoed {
		t.Fatalf("include-miss not vetoed: %+v", miss)
	}
	if _, ok := reasonCodes(miss)["regex_include_miss"]; !ok {
		t.Fatalf("miss reasons=%+v", miss.Reasons)
	}
	inlib := findDebug(t, rep.Candidates, "inlib")
	if _, ok := reasonCodes(inlib)["already_in_library"]; !ok {
		t.Fatalf("inlib reasons=%+v", inlib.Reasons)
	}
	// Gate notes: cloud writes + auto unlock are off by default.
	joined := strings.Join(rep.GateNotes, "；")
	if !strings.Contains(joined, "cloud_write_enabled") ||
		!strings.Contains(joined, "自动解锁已关闭") {
		t.Fatalf("gate notes=%v", rep.GateNotes)
	}
	if _, err := f.engine.DebugSubscription(ctx, 999999); err == nil {
		t.Fatal("debug unknown sub should error")
	}
}
