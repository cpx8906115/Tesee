package subs

import (
	"context"
	"strings"
	"testing"
)

// 选片标尺： DV > HDR10+ > HDR > plain; REMUX > WEB-DL > WEBRip;
// CAM heavily penalised; no markers = 0 (previous scores intact).
func TestQualityTierDelta(t *testing.T) {
	dv := qualityTierDelta(CandidateInput{Title: "某剧 S01 2160p WEB-DL DV HEVC"})
	hdr10p := qualityTierDelta(CandidateInput{Title: "某剧 S01 2160p WEB-DL HDR10+ HEVC"})
	hdr := qualityTierDelta(CandidateInput{Title: "某剧 S01 2160p WEB-DL HDR HEVC"})
	plain := qualityTierDelta(CandidateInput{Title: "某剧 S01 2160p 中字"})
	remux := qualityTierDelta(CandidateInput{Title: "某剧 2024 2160p BluRay REMUX HEVC"})
	webrip := qualityTierDelta(CandidateInput{Title: "某剧 2024 1080p WEBRip x264"})
	cam := qualityTierDelta(CandidateInput{Title: "某剧 2024 HDCAM"})
	if !(dv > hdr10p && hdr10p > hdr && hdr > plain) {
		t.Fatalf("dynamic range order: dv=%v hdr10+=%v hdr=%v plain=%v", dv, hdr10p, hdr, plain)
	}
	if plain != 0 {
		t.Fatalf("plain delta=%v, want 0", plain)
	}
	if !(remux > webrip && cam < 0) {
		t.Fatalf("source order: remux=%v webrip=%v cam=%v", remux, webrip, cam)
	}
}

// Set-cover execution: disjoint packs fill in one check instead of
// one pack per interval; overlapping candidates are not re-offered.
func TestCheckOneSetCoverMultiOffer(t *testing.T) {
	ctx := context.Background()
	var offered []Candidate
	f := newFixture(t, Options{
		Source: CandidateSourceFunc(func(_ context.Context, sub Subscription, _ []int) ([]CandidateInput, error) {
			return []CandidateInput{
				{Source: "radar", ResourceKey: "a", Title: sub.Title, EpisodeFrom: 3, EpisodeTo: 4},
				{Source: "radar", ResourceKey: "b", Title: sub.Title, EpisodeFrom: 5, EpisodeTo: 6},
				{Source: "radar", ResourceKey: "c", Title: sub.Title, EpisodeFrom: 3, EpisodeTo: 6},
			}, nil
		}),
		OnCandidate: func(_ context.Context, _ Subscription, c Candidate) error {
			offered = append(offered, c)
			return nil
		},
		LibraryEpisodes: func(context.Context, int64, int) ([]int, error) {
			return []int{1, 2}, nil
		},
	})
	sub := f.mustCreate(t, Subscription{
		Title: "大夏守墓人", MediaType: MediaTV, Season: 1, TotalEpisodes: 6,
	})
	if _, err := f.engine.CheckOne(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	// Coverage of offered set must be exactly {3,4,5,6} with no
	// episode offered twice (either c alone, or a+b).
	covered := map[int]int{}
	for _, c := range offered {
		for ep := c.EpisodeFrom; ep <= c.EpisodeTo; ep++ {
			covered[ep]++
		}
	}
	for ep := 3; ep <= 6; ep++ {
		if covered[ep] != 1 {
			t.Fatalf("offered=%+v covered=%v, want each of 3-6 exactly once", offered, covered)
		}
	}
}

// 入库对账： accepted candidate whose episodes landed becomes
// done and the now-complete subscription closes in RunOnce's
// reconcile pre-pass, without a due check/search.
func TestReconcileAcceptedClosesCompleteSub(t *testing.T) {
	ctx := context.Background()
	searched := 0
	f := newFixture(t, Options{
		Source: CandidateSourceFunc(func(context.Context, Subscription, []int) ([]CandidateInput, error) {
			searched++
			return nil, nil
		}),
		LibraryEpisodes: func(context.Context, int64, int) ([]int, error) {
			return []int{1, 2, 3, 4}, nil // all landed
		},
	})
	sub := f.mustCreate(t, Subscription{
		Title: "大夏守墓人", MediaType: MediaTV, Season: 1, TotalEpisodes: 4,
	})
	cands, err := f.engine.UpsertCandidates(ctx, sub, []int{3, 4}, []CandidateInput{
		{Source: "radar", ResourceKey: "a", Title: sub.Title, EpisodeFrom: 3, EpisodeTo: 4},
	})
	if err != nil || len(cands) != 1 {
		t.Fatalf("upsert: %v %+v", err, cands)
	}
	if _, err := f.engine.SetCandidateStatus(ctx, cands[0].ID, CandidateAccepted); err != nil {
		t.Fatal(err)
	}
	res, err := f.engine.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Done != 1 || searched != 0 {
		t.Fatalf("res=%+v searched=%d, want done=1 searched=0", res, searched)
	}
	got, err := f.engine.Get(ctx, sub.ID)
	if err != nil || got.Status != StatusDone {
		t.Fatalf("sub=%+v err=%v, want done", got, err)
	}
	list, _ := f.engine.ListCandidates(ctx, sub.ID, false)
	if len(list) != 1 || list[0].Status != CandidateDone {
		t.Fatalf("candidates=%+v, want done", list)
	}
}

// 海报墙富集： poster + have/missing counts, movie/TV same TMDB id
// never cross.
func TestListEnrichedWall(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Options{})
	var libID, seriesID int64
	if err := f.engine.pool.QueryRow(ctx,
		`INSERT INTO libraries(name) VALUES('剧集') RETURNING id`).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.pool.QueryRow(ctx, `
INSERT INTO items(library_id,type,name,tmdb_id,poster_path)
VALUES($1,'series','剧777',777,'/tv777.jpg') RETURNING id`, libID).Scan(&seriesID); err != nil {
		t.Fatal(err)
	}
	for _, ep := range []int{1, 2, 4} {
		if _, err := f.engine.pool.Exec(ctx, `
INSERT INTO items(library_id,series_id,type,season_no,episode_no,path)
VALUES($1,$2,'episode',1,$3,$4)`, libID, seriesID, ep,
			"/tv777/e"+strings.Repeat("x", ep)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.engine.pool.Exec(ctx, `
INSERT INTO items(library_id,type,name,tmdb_id,poster_path)
VALUES($1,'movie','影777',777,'/mv777.jpg')`, libID); err != nil {
		t.Fatal(err)
	}
	f.mustCreate(t, Subscription{Title: "剧777", TmdbID: 777,
		MediaType: MediaTV, Season: 1, TotalEpisodes: 5})
	f.mustCreate(t, Subscription{Title: "影777", TmdbID: 777,
		MediaType: MediaMovie})
	subs, err := f.engine.ListEnriched(ctx, "")
	if err != nil || len(subs) != 2 {
		t.Fatalf("subs=%+v err=%v", subs, err)
	}
	byType := map[string]Subscription{}
	for _, s := range subs {
		byType[s.MediaType] = s
	}
	tv, mv := byType[MediaTV], byType[MediaMovie]
	if tv.HaveCount != 3 || tv.MissingCount != 2 ||
		!strings.Contains(tv.Poster, "tv777") {
		t.Fatalf("tv wall=%+v, want have3 missing2 tv poster", tv)
	}
	if mv.HaveCount != 1 || mv.MissingCount != 0 ||
		!strings.Contains(mv.Poster, "mv777") {
		t.Fatalf("movie wall=%+v, want have1 missing0 movie poster", mv)
	}
}
