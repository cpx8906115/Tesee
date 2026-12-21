package archiveexec

import (
	"context"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/internal/ai"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

// fakeIdentifier scripts AI verdicts and counts calls.
type fakeIdentifier struct {
	results []ai.IdentifyResult
	calls   int
	lastReq ai.IdentifyRequest
}

func (f *fakeIdentifier) Identify(_ context.Context, req ai.IdentifyRequest) (ai.IdentifyResult, error) {
	f.calls++
	f.lastReq = req
	if f.calls <= len(f.results) {
		return f.results[f.calls-1], nil
	}
	return ai.IdentifyResult{}, nil
}

func stalkerFake() *recognizeFakeTMDB {
	return &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"*": {
			{ID: 1398, Title: "潜行者", OriginalTitle: "Сталкер", Year: 1979, MediaType: "movie"},
			{ID: 9999, Title: "潜行者：重制版", Year: 2024, MediaType: "movie"},
		},
	}}
}

// English release name, Chinese TMDB title: rule score stays
// under threshold, AI pick from candidates archives.
func TestAIFallbackPicksCandidate(t *testing.T) {
	r := NewRecognizer(stalkerFake(), 0)
	fake := &fakeIdentifier{results: []ai.IdentifyResult{
		{TMDBID: 1398, MediaType: "movie", Confidence: 0.95, Reason: "Stalker 即《潜行者》"},
	}}
	r.AI = fake
	out := r.RecognizeTask(context.Background(),
		"/x/Stalker.1979.UHD.BluRay.1080p.mkv", true)
	if out.Recognition.Match == nil || out.Recognition.Match.ID != 1398 {
		t.Fatalf("match = %+v note=%s", out.Recognition.Match, out.Recognition.Note)
	}
	if !strings.Contains(out.Recognition.Note, "AI助手识别命中") {
		t.Fatalf("note = %s", out.Recognition.Note)
	}
	if fake.calls != 1 || len(fake.lastReq.Candidates) != 2 {
		t.Fatalf("calls=%d candidates=%d", fake.calls, len(fake.lastReq.Candidates))
	}
	// Same title again: run cache, no second model call.
	out = r.RecognizeTask(context.Background(),
		"/x/Stalker.1979.UHD.BluRay.1080p.mkv", true)
	if out.Recognition.Match == nil || fake.calls != 1 {
		t.Fatalf("cache miss: match=%+v calls=%d", out.Recognition.Match, fake.calls)
	}
}

// use_ai off: rule-unmatched stays unmatched, model untouched.
func TestAIFallbackGatedByUseAI(t *testing.T) {
	r := NewRecognizer(stalkerFake(), 0)
	fake := &fakeIdentifier{results: []ai.IdentifyResult{
		{TMDBID: 1398, MediaType: "movie", Confidence: 0.95},
	}}
	r.AI = fake
	out := r.RecognizeTask(context.Background(),
		"/x/Stalker.1979.UHD.BluRay.1080p.mkv", false)
	if out.Recognition.Match != nil || fake.calls != 0 {
		t.Fatalf("match=%+v calls=%d", out.Recognition.Match, fake.calls)
	}
}

// Low confidence, hallucinated id, and year-vetoed picks never
// archive.
func TestAIFallbackRejectsUnsafePicks(t *testing.T) {
	cases := []ai.IdentifyResult{
		{TMDBID: 1398, MediaType: "movie", Confidence: 0.5, Reason: "拿不准"},
		{TMDBID: 424242, MediaType: "movie", Confidence: 0.99, Reason: "编造"},
		{TMDBID: 9999, MediaType: "movie", Confidence: 0.99, Reason: "年份不合"},
	}
	for _, verdict := range cases {
		r := NewRecognizer(stalkerFake(), 0)
		r.AI = &fakeIdentifier{results: []ai.IdentifyResult{verdict}}
		out := r.RecognizeTask(context.Background(),
			"/x/Stalker.1979.UHD.BluRay.1080p.mkv", true)
		if out.Recognition.Match != nil {
			t.Fatalf("verdict %+v archived: %+v", verdict, out.Recognition.Match)
		}
		if !strings.Contains(out.Recognition.Note, "AI助手") {
			t.Fatalf("note lacks AI verdict: %s", out.Recognition.Note)
		}
	}
}

// No pick first round: suggested search titles re-search TMDB
// and the second verdict may pick from the new candidates.
func TestAIFallbackSearchTitles(t *testing.T) {
	fake := &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"潜行者": {
			{ID: 1398, Title: "潜行者", OriginalTitle: "Сталкер", Year: 1979, MediaType: "movie"},
		},
	}}
	r := NewRecognizer(fake, 0)
	id := &fakeIdentifier{results: []ai.IdentifyResult{
		{TMDBID: 0, Confidence: 0.4, SearchTitles: []string{"潜行者"}, Reason: "候选为空"},
		{TMDBID: 1398, MediaType: "movie", Confidence: 0.9, Reason: "重搜命中"},
	}}
	r.AI = id
	out := r.RecognizeTask(context.Background(),
		"/x/Stalker.1979.UHD.BluRay.1080p.mkv", true)
	if out.Recognition.Match == nil || out.Recognition.Match.ID != 1398 {
		t.Fatalf("match=%+v note=%s", out.Recognition.Match, out.Recognition.Note)
	}
	if id.calls != 2 {
		t.Fatalf("calls=%d", id.calls)
	}
}

// Parent-folder candidates join the AI pool: filename title
// finds nothing, parent title ties between two same-named
// shows, AI picks from the merged candidates and sees the
// full path (parent title included).
func TestAIParentCandidatesPool(t *testing.T) {
	fakeTMDB := &recognizeFakeTMDB{byTitle: map[string][]mediaserver.TMDBCandidate{
		"攻壳机动队": {
			{ID: 111, Title: "攻壳机动队", Year: 2026, MediaType: "tv"},
			{ID: 222, Title: "攻壳机动队", Year: 2026, MediaType: "tv"},
		},
	}}
	r := NewRecognizer(fakeTMDB, 0)
	fake := &fakeIdentifier{results: []ai.IdentifyResult{
		{TMDBID: 222, MediaType: "tv", Confidence: 0.9, Reason: "父目录标题对应新版"},
	}}
	r.AI = fake
	out := r.RecognizeTask(context.Background(),
		"/CloudNAS/光鸭云盘/来自：分享/攻壳机动队/Ghost.Shell.2026.S01E03.1080p.mkv", true)
	expectMatch(t, out, 222)
	if fake.calls != 1 || len(fake.lastReq.Candidates) != 2 {
		t.Fatalf("calls=%d candidates=%d, want 1/2",
			fake.calls, len(fake.lastReq.Candidates))
	}
	if !strings.Contains(fake.lastReq.Filename, "攻壳机动队") {
		t.Fatalf("AI filename = %q, want full path with parent title",
			fake.lastReq.Filename)
	}
}
