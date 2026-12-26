package radar

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/subs"
	"github.com/cpx8906115/Tesee/internal/tgbot"
)

// Real post shapes captured 2026-12-26 from the two followed
// channels (oneonefivewpfx / guangya_hdhive): "[剧集·115] 标题
// (年份)" first line, release line, 简介， TMDB: <id> line,
// 直达链接 anchor to re0.me （影巢）. Regression corpus for B6:
// these posts used to be invisible to matching because the
// re0.me link was unrecognized and processPost required links.
func realPost(channel string, id int64, titleLine, releaseLine string, tmdbID string) Post {
	text := titleLine + "\n" + releaseLine +
		"\n\n简介：……\n\n分享：热心网友 | TMDB: " + tmdbID +
		" | 大小：10GB | 字幕：内封简中\n\n直达链接\n\n标签：#动画"
	p := Post{
		Channel: channel, PostID: id, Text: text,
		TitleCandidate: TitleCandidate(text),
		TMDBID:         ParseTMDBID(text),
		Links:          []tgbot.Link{{Kind: tgbot.KindRe0, URL: "https://re0.me/resource/abc123"}},
	}
	p.Year = ParsePostYear(p.TitleCandidate, text)
	return p
}

func TestMatchRealChannelPosts(t *testing.T) {
	// The four live subscriptions (2026-12-26).
	xuezhong := subs.Subscription{ID: 743, Title: "雪中悍刀行", TmdbID: 297921, MediaType: "tv", Season: 1, Year: 2026}
	xinliaozhai := subs.Subscription{ID: 744, Title: "新聊斋", TmdbID: 284200, MediaType: "tv", Season: 1, Year: 2026}
	zhetian := subs.Subscription{ID: 745, Title: "遮天", TmdbID: 224839, MediaType: "tv", Season: 1, Year: 2023}
	wanmei := subs.Subscription{ID: 748, Title: "完美世界", TmdbID: 124003, MediaType: "tv", Season: 1, Year: 2021}
	all := []subs.Subscription{xuezhong, xinliaozhai, zhetian, wanmei}
	aliases := map[int64][]string{
		743: {"Warriors Brisk in Snow"},
		748: {"Perfect World"},
		745: {"Shrouding the Heavens"},
	}

	cases := []struct {
		name string
		post Post
		want int64 // matched sub id, 0 = none
		via  string
	}{
		{"tmdb id + chinese title",
			realPost("oneonefivewpfx", 1, "[剧集·115] 雪中悍刀行 (2026)", "S01E06-E09 WEB-DL.HEVC", "297921"),
			743, "tmdb"},
		{"tmdb id only, english title",
			realPost("guangya_hdhive", 2, "[剧集·光鸭] Perfect World (2021)", "S01 4K WEB-DL", "124003"),
			748, "tmdb"},
		{"traditional title, no tmdb line match needed",
			realPost("oneonefivewpfx", 3, "[剧集·115] 新聊齋 (2026)", "S01E23-E24 WEB-DL", "284200"),
			744, "tmdb"},
		{"same-name different work vetoed by tmdb id",
			realPost("guangya_hdhive", 4, "[剧集·光鸭] 完美世界 (2000)", "S01 1080P WEB-DL", "7120"),
			0, ""},
		{"unrelated real post",
			realPost("oneonefivewpfx", 5, "[剧集·115] 火旺 (2026)", "S01E01-E06 WEB-DL.HEVC.SDR.10bit", "261305"),
			0, ""},
		{"unrelated movie post",
			realPost("guangya_hdhive", 6, "[电影·光鸭] 惊天危机 (2013)", "1080P蓝光原盘REMUX", "117251"),
			0, ""},
	}
	for _, tc := range cases {
		var gotID int64
		var gotVia string
		for _, sub := range all {
			if m := MatchSubscription(sub, tc.post, aliases[sub.ID]); m.Matched {
				gotID, gotVia = sub.ID, m.Via
			}
		}
		if gotID != tc.want || (tc.want != 0 && gotVia != tc.via) {
			t.Errorf("%s: matched sub %d via %q, want %d via %q",
				tc.name, gotID, gotVia, tc.want, tc.via)
		}
	}

	// Without a TMDB line, title/alias/traditional evidence
	// still matches each of the four subscriptions.
	noTMDB := []struct {
		sub   subs.Subscription
		title string
		via   string
	}{
		{xuezhong, "[剧集·115] 雪中悍刀行 (2026)", "title"},
		{xuezhong, "[剧集·115] Warriors Brisk in Snow (2026)", "alias"},
		{xinliaozhai, "[剧集·光鸭] 新聊齋 (2026)", "title"},
		{zhetian, "[剧集·115] 遮天 (2023)", "title"},
		{zhetian, "[剧集·115] Shrouding the Heavens (2023)", "alias"},
		{wanmei, "[剧集·光鸭] 完美世界 (2021)", "title"},
		{wanmei, "[剧集·光鸭] Perfect World (2021)", "alias"},
	}
	for _, tc := range noTMDB {
		p := realPost("oneonefivewpfx", 99, tc.title, "S01E01 WEB-DL", "")
		p.TMDBID = 0
		m := MatchSubscription(tc.sub, p, aliases[tc.sub.ID])
		if !m.Matched || m.Via != tc.via {
			t.Errorf("no-tmdb %q vs %s: %+v, want via %s",
				tc.title, tc.sub.Title, m, tc.via)
		}
	}

	// Year veto on the text path: same name, different year,
	// no TMDB line = not this work (candidate scorer would
	// veto it anyway; matching must not notify/wake either).
	pY := realPost("guangya_hdhive", 101, "[剧集·光鸭] 完美世界 (2000)", "S01 1080P", "")
	pY.TMDBID = 0
	if m := MatchSubscription(wanmei, pY, aliases[748]); m.Matched {
		t.Errorf("year-veto false match: %+v", m)
	}
	// Unknown post year does not veto.
	pY2 := realPost("guangya_hdhive", 102, "[剧集·光鸭] 完美世界", "S01 1080P", "")
	pY2.TMDBID, pY2.Year = 0, 0
	if m := MatchSubscription(wanmei, pY2, aliases[748]); !m.Matched {
		t.Errorf("unknown-year should still match: %+v", m)
	}

	// Latin alias must be whole tokens, not substrings.
	p := realPost("oneonefivewpfx", 100, "[剧集·115] Perfect Worlds Apart (2026)", "S01E01", "")
	p.TMDBID = 0
	if m := MatchSubscription(wanmei, p, aliases[748]); m.Matched {
		t.Errorf("substring alias false match: %+v", m)
	}
}

func TestParseSeasonEpisodesRealFormats(t *testing.T) {
	cases := []struct {
		text             string
		season, from, to int
	}{
		{"S01E01-E06 WEB-DL.HEVC", 1, 1, 6},
		{"4K流媒体 [S01E01 - E08] [WEB-DL]", 1, 1, 8},
		{"4K流媒体 [S01全] [WEB-DL]", 1, 0, 0},
		{"S11 4K MIGU WEB-DL", 11, 0, 0},
		{"S01-S02 4K Netflix WEB-DL", 0, 0, 0},
		{"S01 1080P BiliBili WEB-DL", 1, 0, 0},
		{"第3集 更新", 0, 3, 3},
		{"更新至12集", 0, 1, 12},
		{"更新至第12集", 0, 1, 12},
		{"连载至第9集", 0, 1, 9},
		{"全26集", 0, 1, 26},
		{"26集全", 0, 1, 26},
		{"EP05 1080P", 0, 5, 5},
		{"E05 1080P", 0, 5, 5},
		{"EP01-EP12", 0, 1, 12},
		{"E01-E12", 0, 1, 12},
		{"第5话", 0, 5, 5},
		{"第1-12话", 0, 1, 12},
		{"第五集", 0, 5, 5},
		{"第十二集", 0, 12, 12},
		{"第二季 第3集", 2, 3, 3},
		{"第1-12集", 0, 1, 12},
		{"1-12集", 0, 1, 12},
		{"WEB-DL.HEVC.SDR.10bit.DDP5.1", 0, 0, 0},
		{"S02E01 - E09", 2, 1, 9},
	}
	for _, tc := range cases {
		s, f, to := parseSeasonEpisodes(tc.text)
		if s != tc.season || f != tc.from || to != tc.to {
			t.Errorf("parseSeasonEpisodes(%q) = (%d,%d,%d), want (%d,%d,%d)",
				tc.text, s, f, to, tc.season, tc.from, tc.to)
		}
	}
}

func TestParseTMDBIDAndYear(t *testing.T) {
	if id := ParseTMDBID("分享：方糖 | TMDB: 254630 | 大小：54GB"); id != 254630 {
		t.Errorf("tmdb line = %d", id)
	}
	if id := ParseTMDBID("[tmdbid-44263] 蓝光原盘"); id != 44263 {
		t.Errorf("tmdbid tag = %d", id)
	}
	if id := ParseTMDBID("没有编号 2026"); id != 0 {
		t.Errorf("no tmdb = %d", id)
	}
	if y := ParsePostYear("雪中悍刀行 (2026)", ""); y != 2026 {
		t.Errorf("year = %d", y)
	}
}

// A matched 影巢-only post notifies and wakes the subscription
// but writes no candidate (影巢 unlock stays removed); a matched
// post with an executable link still enters the candidate flow.
func TestProcessPostRe0OnlyMatchPG(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "", filepath.Join(t.TempDir(), "key"))
	if err != nil {
		t.Fatal(err)
	}
	engine := subs.New(st, nil, subs.Options{
		LibraryEpisodes: func(context.Context, int64, int) ([]int, error) {
			return []int{1, 2, 3, 4, 5}, nil
		},
	})
	sub, err := engine.Create(ctx, subs.Subscription{
		Title: "雪中悍刀行", TmdbID: 297921, MediaType: subs.MediaTV,
		Season: 1, Year: 2026, TotalEpisodes: 26,
		Status: subs.StatusFollowing,
	})
	if err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(20 * time.Hour)
	if _, err := st.Pool().Exec(ctx,
		`UPDATE subscriptions SET fail_streak=5, next_check_at=$2 WHERE id=$1`,
		sub.ID, future); err != nil {
		t.Fatal(err)
	}
	svc := New(Options{Settings: settings, Subs: engine})

	re0Post := realPost("oneonefivewpfx", 46124,
		"[剧集·115] 雪中悍刀行 (2026)", "S01E06-E09 WEB-DL", "297921")
	matched, written, err := svc.processPost(ctx, re0Post,
		[]subs.Subscription{sub}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(matched) != 1 || written != 0 {
		t.Fatalf("re0-only: matched=%v written=%d, want 1 match 0 candidates",
			matched, written)
	}
	got, err := engine.Get(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.FailStreak != 0 || got.NextCheckAt == nil ||
		got.NextCheckAt.After(time.Now().Add(time.Hour)) {
		t.Fatalf("sub not woken by re0 match: %+v", got)
	}
	if cands, _ := engine.ListCandidates(ctx, sub.ID, true); len(cands) != 0 {
		t.Fatalf("re0 match wrote candidates: %v", cands)
	}

	// Same post with a 115 share link: candidate enters flow,
	// identity-confirmed scoring, year carried for the veto.
	sharePost := re0Post
	sharePost.PostID = 46125
	sharePost.Links = []tgbot.Link{{Kind: tgbot.Kind115,
		URL: "https://115.com/s/swabc?password=ab12", Code: "ab12"}}
	matched, written, err = svc.processPost(ctx, sharePost,
		[]subs.Subscription{sub}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(matched) != 1 || written != 1 {
		t.Fatalf("share: matched=%v written=%d", matched, written)
	}
	cands, err := engine.ListCandidates(ctx, sub.ID, true)
	if err != nil || len(cands) != 1 {
		t.Fatalf("candidates = %v %v", cands, err)
	}
	c := cands[0]
	if c.Vetoed || c.EpisodeFrom != 6 || c.EpisodeTo != 9 ||
		c.Year != 2026 || c.Score < 80 {
		t.Fatalf("candidate = %+v", c)
	}
	if !strings.Contains(string(c.Detail), "115.com/s/swabc") {
		t.Fatalf("candidate detail = %s", c.Detail)
	}
}
