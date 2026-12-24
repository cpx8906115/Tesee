package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/core/tmdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

// doubanUpstream is a fake rexxar server with per-path hit
// counts and a switchable failure mode.
type doubanUpstream struct {
	srv  *httptest.Server
	hits map[string]*atomic.Int32
	fail atomic.Bool
}

func newDoubanUpstream(t *testing.T) *doubanUpstream {
	t.Helper()
	u := &doubanUpstream{hits: map[string]*atomic.Int32{}}
	mux := http.NewServeMux()
	handle := func(pattern, body string) {
		u.hits[pattern] = &atomic.Int32{}
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			u.hits[pattern].Add(1)
			if u.fail.Load() {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"code":403,"msg":"blocked"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, body)
		})
	}
	handle("GET /subject_collection/movie_hot_gaia/items", `{
		"total": 2, "subject_collection_items": [
			{"id":"37854570","title":"以他人之名","type":"movie","year":"2026",
			 "original_title":"En nombre de otro",
			 "rating":{"value":8.4,"count":14282},
			 "cover":{"url":"https://img9.doubanio.com/view/photo/m_ratio_poster/public/p1.jpg"},
			 "card_subtitle":"2026 / 西班牙 / 剧情"},
			{"id":1292052,"title":"肖申克的救赎","type":"movie",
			 "rating":{"value":9.7,"count":3373932},"rank":1,
			 "cover_url":"https://img3.doubanio.com/view/photo/m_ratio_poster/public/p2.jpg",
			 "card_subtitle":"1994 / 美国 / 剧情 犯罪"}
		]}`)
	handle("GET /subject_collection/tv_hot/items", `{
		"total": 1, "subject_collection_items": [
			{"id":"36155236","title":"伟大的长征","type":"tv","year":2026,
			 "episodes_info":"60集全","rating":{"value":8.8,"count":35346},
			 "pic":{"large":"https://img3.doubanio.com/view/photo/m_ratio_poster/public/p3.jpg"},
			 "comment":"长征题材剧集。"}
		]}`)
	handle("GET /doulist/240962", `{"id":"240962","title":"豆瓣高分电影榜","desc":"x"}`)
	handle("GET /doulist/240962/items", `{
		"total": 3, "items": [
			{"id":"111","target_id":"1292052","title":"肖申克的救赎","type":"movie",
			 "subtitle":"1994 / 美国","rating":{"value":9.7,"count":10},
			 "cover_url":"https://qnmob3-sign.doubanio.com/view/photo/large/public/p2.jpg?sa_ct=abc"},
			{"id":"112","target_id":"999","title":"某本书","type":"book",
			 "subtitle":"2020","cover_url":"https://img1.doubanio.com/view/subject/l/public/s1.jpg"},
			{"id":"113","target_id":"36155236","title":"伟大的长征 第二季","type":"tv",
			 "subtitle":"2026 / 中国大陆","rating":{"value":8.8,"count":5},
			 "cover_url":"https://img3.doubanio.com/view/photo/m_ratio_poster/public/p3.jpg"}
		]}`)
	handle("GET /search/subjects", `{
		"subjects": {"total": 2, "count": 20, "items": [
			{"layout":"subject","target":{"id":"35639782","title":"遮天 年番1",
			 "uri":"douban://douban.com/tv/35639782","year":"2023",
			 "rating":{"value":6.0,"count":11756},
			 "cover_url":"https://qnmob3-sign.doubanio.com/view/photo/large/public/p9.jpg?sa_ct=abc&imageView2/0/q/80/format/jpg",
			 "card_subtitle":"中国大陆 / 动画 奇幻"}},
			{"layout":"subject","target":{"id":"1292052","title":"肖申克的救赎",
			 "uri":"douban://douban.com/movie/1292052","year":"1994",
			 "rating":{"value":9.7,"count":3375132},
			 "cover_url":"https://img3.doubanio.com/view/photo/m_ratio_poster/public/p2.jpg",
			 "card_subtitle":"美国 / 剧情 犯罪"}}
		]}}`)
	handle("GET /movie/1292052", `{
		"id":"1292052","title":"肖申克的救赎","original_title":"The Shawshank Redemption",
		"year":"1994","type":"movie","is_tv":false,"genres":["剧情","犯罪"],
		"countries":["美国"],"durations":["142分钟"],"intro":"银行家安迪入狱。",
		"card_subtitle":"1994 / 美国 / 剧情 犯罪",
		"rating":{"value":9.7,"count":3373932},
		"cover_url":"https://img3.doubanio.com/view/photo/m_ratio_poster/public/p2.jpg",
		"directors":[{"name":"弗兰克·德拉邦特"}],
		"actors":[{"name":"蒂姆·罗宾斯"},{"name":"摩根·弗里曼"}]}`)
	u.srv = httptest.NewServer(mux)
	t.Cleanup(u.srv.Close)
	return u
}

func (u *doubanUpstream) deps() Deps {
	svc := newDoubanClient()
	svc.base = u.srv.URL
	svc.interval = 0
	return Deps{douban: svc}
}

func callDouban(t *testing.T, h http.HandlerFunc, target string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, target, nil))
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s: non-JSON %q", target, rec.Body.String())
	}
	return rec.Code, out
}

func TestDoubanListHotAndCache(t *testing.T) {
	u := newDoubanUpstream(t)
	d := u.deps()
	code, out := callDouban(t, d.doubanList,
		"/api/discover/douban?source=hot&type=movie")
	if code != 200 || out["list_title"] != "热门电影" || out["total"] != float64(2) {
		t.Fatalf("hot list: %d %+v", code, out)
	}
	items := out["items"].([]any)
	first := items[0].(map[string]any)
	if first["douban_id"] != "37854570" || first["year"] != float64(2026) ||
		first["rating"] != 8.4 ||
		!strings.HasPrefix(first["poster"].(string), "/api/discover/douban/poster?u=") {
		t.Fatalf("first item: %+v", first)
	}
	second := items[1].(map[string]any)
	if second["douban_id"] != "1292052" || second["year"] != float64(1994) {
		t.Fatalf("year must fall back to card_subtitle: %+v", second)
	}
	// Second call is served from cache, no new upstream hit.
	if _, _ = callDouban(t, d.doubanList,
		"/api/discover/douban?source=hot&type=movie"); u.hits["GET /subject_collection/movie_hot_gaia/items"].Load() != 1 {
		t.Fatalf("cache miss: upstream hits=%d",
			u.hits["GET /subject_collection/movie_hot_gaia/items"].Load())
	}
	// Failed refresh serves stale cache, flagged.
	u.fail.Store(true)
	code, out = callDouban(t, d.doubanList,
		"/api/discover/douban?source=hot&type=movie&refresh=1")
	if code != 200 || out["stale"] != true || len(out["items"].([]any)) != 2 {
		t.Fatalf("stale fallback: %d %+v", code, out)
	}
}

func TestDoubanListUpstreamFailureNoCache(t *testing.T) {
	u := newDoubanUpstream(t)
	u.fail.Store(true)
	code, out := callDouban(t, u.deps().doubanList,
		"/api/discover/douban?source=hot&type=tv")
	if code != 502 || !strings.Contains(out["error"].(string), "豆瓣") {
		t.Fatalf("want Chinese 502, got %d %+v", code, out)
	}
}

func TestDoubanDoulist(t *testing.T) {
	u := newDoubanUpstream(t)
	d := u.deps()
	code, out := callDouban(t, d.doubanList,
		"/api/discover/douban?source=list&type=movie&doulist="+
			url.QueryEscape("https://www.douban.com/doulist/240962/"))
	if code != 200 || out["list_title"] != "豆瓣高分电影榜" {
		t.Fatalf("doulist: %d %+v", code, out)
	}
	items := out["items"].([]any)
	if len(items) != 2 || out["skipped"] != float64(1) {
		t.Fatalf("book entry must be skipped: %+v", out)
	}
	if items[0].(map[string]any)["douban_id"] != "1292052" {
		t.Fatalf("target_id must win over entry id: %+v", items[0])
	}
	tv := items[1].(map[string]any)
	if tv["media_type"] != "tv" || tv["season"] != float64(2) {
		t.Fatalf("tv season parse: %+v", tv)
	}
	// Garbage input is a Chinese 400, not an upstream call.
	code, out = callDouban(t, d.doubanList,
		"/api/discover/douban?source=list&doulist=hello")
	if code != 400 || !strings.Contains(out["error"].(string), "片单") {
		t.Fatalf("bad doulist: %d %+v", code, out)
	}
}

func TestDoubanDetail(t *testing.T) {
	u := newDoubanUpstream(t)
	code, out := callDouban(t, u.deps().doubanDetail,
		"/api/discover/douban/detail?type=movie&id=1292052")
	if code != 200 || out["title"] != "肖申克的救赎" ||
		out["runtime_min"] != float64(142) || out["year"] != float64(1994) ||
		out["rating_count"] != float64(3373932) {
		t.Fatalf("detail: %d %+v", code, out)
	}
	if dirs := out["directors"].([]any); len(dirs) != 1 || dirs[0] != "弗兰克·德拉邦特" {
		t.Fatalf("directors: %+v", out["directors"])
	}
}

func TestDoubanPosterProxy(t *testing.T) {
	var hits atomic.Int32
	img := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("\xff\xd8\xff\xe0fake-jpeg"))
		}))
	defer img.Close()
	// Point the proxy at the fake CDN by rewriting the host:
	// validDoubanPosterURL only accepts *.doubanio.com, so the
	// fetch target is swapped via a custom transport.
	svc := newDoubanClient()
	svc.interval = 0
	target, _ := url.Parse(img.URL)
	svc.http = &http.Client{Transport: rewriteHost{target}}
	d := Deps{douban: svc}

	poster := "https://img3.doubanio.com/view/photo/m_ratio_poster/public/p2.jpg"
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		d.doubanPoster(rec, httptest.NewRequest(http.MethodGet,
			"/api/discover/douban/poster?u="+url.QueryEscape(poster), nil))
		if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/jpeg" ||
			!strings.Contains(rec.Header().Get("Cache-Control"), "max-age=86400") {
			t.Fatalf("poster %d: %d %v", i, rec.Code, rec.Header())
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("poster cache: upstream hits=%d, want 1", hits.Load())
	}
	for _, bad := range []string{
		"https://evil.example.com/p2.jpg",
		"https://doubanio.com.evil.example.com/p2.jpg",
		"http://img3.doubanio.com/p2.jpg",
		"https://img3.doubanio.com:8443/p2.jpg",
		"https://img3.doubanio.com/view/photo/p2.txt",
	} {
		rec := httptest.NewRecorder()
		d.doubanPoster(rec, httptest.NewRequest(http.MethodGet,
			"/api/discover/douban/poster?u="+url.QueryEscape(bad), nil))
		if rec.Code != 400 {
			t.Fatalf("poster %q: %d, want 400", bad, rec.Code)
		}
	}
}

type rewriteHost struct{ target *url.URL }

func (rw rewriteHost) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = rw.target.Scheme
	clone.URL.Host = rw.target.Host
	return http.DefaultTransport.RoundTrip(clone)
}

func TestParseDoulistID(t *testing.T) {
	for in, want := range map[string]string{
		"240962":                                  "240962",
		"https://www.douban.com/doulist/240962/":  "240962",
		"https://movie.douban.com/doulist/240962": "240962",
		"m.douban.com/doulist/240962/?start=25":   "240962",
		"":                                        "",
		"hello":                                   "",
		"https://movie.douban.com/subject/1292052": "",
	} {
		if got := parseDoulistID(in); got != want {
			t.Errorf("parseDoulistID(%q)=%q want %q", in, got, want)
		}
	}
}

func TestDoubanSeasonAndMatchTitle(t *testing.T) {
	for title, want := range map[string]int{
		"伟大的长征": 0, "某剧 第二季": 2, "某剧第十二季": 12,
		"某剧 第3季": 3, "Show Season 4": 4,
	} {
		if got := doubanSeason(title); got != want {
			t.Errorf("doubanSeason(%q)=%d want %d", title, got, want)
		}
	}
	if got := doubanMatchTitle("某剧 第二季"); got != "某剧" {
		t.Errorf("match title=%q", got)
	}
}

func TestScoreDoubanTMDB(t *testing.T) {
	exact := tmdb.SearchResult{ID: 1, Title: "肖申克的救赎",
		OriginalTitle: "The Shawshank Redemption", ReleaseDate: "1994-09-23"}
	if s := scoreDoubanTMDB("肖申克的救赎", "The Shawshank Redemption",
		1994, "movie", exact); s < 80 {
		t.Fatalf("exact score=%d", s)
	}
	remake := tmdb.SearchResult{ID: 2, Title: "肖申克的救赎",
		ReleaseDate: "2020-01-01"}
	if s := scoreDoubanTMDB("肖申克的救赎", "", 1994, "movie", remake); s >= 80 {
		t.Fatalf("remake year must veto, score=%d", s)
	}
	other := tmdb.SearchResult{ID: 3, Title: "完全不同的电影",
		ReleaseDate: "1994-01-01"}
	if s := scoreDoubanTMDB("肖申克的救赎", "", 1994, "movie", other); s != 0 {
		t.Fatalf("unrelated score=%d", s)
	}
	series := tmdb.SearchResult{ID: 4, Name: "某剧", FirstAirDate: "2024-01-01"}
	if s := scoreDoubanTMDB("某剧 第二季", "", 2026, "tv", series); s < 80 {
		t.Fatalf("later-season tv score=%d", s)
	}
}

// 已入库/已订阅标记： title+type+year matching against the real
// items/subscriptions tables (DB-backed; skips without test PG).
func TestDoubanFlagsDB(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	pool := st.Pool()
	var libID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO libraries(name) VALUES('电影') RETURNING id`).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO items(library_id,type,name,year) VALUES
($1,'movie','肖申克的救赎',1994),($1,'series','伟大的长征',2026),
($1,'movie','同名电影',1980)`, libID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO subscriptions(title,media_type,year,season,total_episodes,status)
VALUES('云初令','tv',2026,1,24,'following')`); err != nil {
		t.Fatal(err)
	}
	items := []doubanItem{
		{Title: "肖申克的救赎", MediaType: "movie", Year: 1994},
		{Title: "伟大的长征 第二季", MediaType: "tv", Year: 2027},
		{Title: "云初令", MediaType: "tv", Year: 2026},
		{Title: "同名电影", MediaType: "movie", Year: 2026}, // remake year: no flag
		{Title: "不在库", MediaType: "movie", Year: 2026},
	}
	d := Deps{Store: st}
	if err := d.doubanFlags(ctx, items); err != nil {
		t.Fatal(err)
	}
	if !items[0].InLib || items[0].Subbed {
		t.Errorf("movie in-library flag: %+v", items[0])
	}
	if !items[1].InLib {
		t.Errorf("later-season tv flag: %+v", items[1])
	}
	if !items[2].Subbed || items[2].InLib {
		t.Errorf("subscribed flag: %+v", items[2])
	}
	if items[3].InLib || items[4].InLib || items[4].Subbed {
		t.Errorf("false flags: %+v %+v", items[3], items[4])
	}
}

func TestDoubanSearch(t *testing.T) {
	u := newDoubanUpstream(t)
	d := u.deps()
	// Empty query never reaches upstream.
	if code, out := callDouban(t, d.doubanSearch,
		"/api/discover/douban/search?q=%20"); code != 400 ||
		out["error"] != "请输入关键词" {
		t.Fatalf("empty search: %d %+v", code, out)
	}
	code, out := callDouban(t, d.doubanSearch,
		"/api/discover/douban/search?q="+url.QueryEscape("遮天"))
	if code != 200 || out["total"] != float64(2) {
		t.Fatalf("search: %d %+v", code, out)
	}
	items := out["items"].([]any)
	first := items[0].(map[string]any)
	// Media type comes from the uri; the signed imageView2
	// cover (path ends /format/jpg) still gets a poster proxy.
	if first["media_type"] != "tv" || first["douban_id"] != "35639782" ||
		first["year"] != float64(2023) ||
		!strings.HasPrefix(first["poster"].(string),
			"/api/discover/douban/poster?u=") {
		t.Fatalf("first hit: %+v", first)
	}
	// type filter keeps only the requested kind.
	_, out = callDouban(t, d.doubanSearch,
		"/api/discover/douban/search?q=x&type=movie")
	items = out["items"].([]any)
	if len(items) != 1 ||
		items[0].(map[string]any)["media_type"] != "movie" {
		t.Fatalf("movie filter: %+v", items)
	}
}
