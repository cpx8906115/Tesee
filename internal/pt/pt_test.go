package pt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/archive"
)

// nexusFixture mimics a NexusPHP torrents.php table: free/2xfree
// markers with remaining time, a discount row, an escaped-SVG
// subtitle, a truncated title with a longer title attribute, and a
// sidebar row that must be filtered out.
const nexusFixture = `<html><body>
<div class="sidebar"><tr><td><a href="details.php?id=999">侧边栏推荐</a></td></tr></div>
<table class="torrents">
<tr><td class="colhead">类型</td><td class="colhead">标题</td><td>评论</td><td>发布时间</td><td>大小</td><td>做种</td><td>下载</td><td>完成</td><td>发布者</td></tr>
<tr>
  <td><a href="torrents.php?cat=401">剧集</a></td>
  <td><a href="details.php?id=101" title="某剧 S01E01-E12 2160p WEB-DL 全集包">某剧 S01E01-E12 2160p…</a>
      <img class="pro_2xfree" alt="2xfree" title="2x免费 剩余时间：2天 03:04:05">
      <br>副标题 &lt;svg&gt;&lt;path d="M450 10"&gt;&lt;/svg&gt; 中文字幕
      <a href="download.php?id=101"><img alt="download"></a></td>
  <td>12</td><td>2026-12-01 10:00:00</td><td>45.50 GB</td>
  <td><a href="seeders.php?id=101">88</a></td><td>5</td><td>300</td><td>uploader1</td>
</tr>
<tr>
  <td>电影</td>
  <td><a href="details.php?id=102">某电影 2026 1080p BluRay</a>
      <font class="free">免费</font> 剩余 12时30分
      <a href="download.php?id=102">下载</a></td>
  <td>3</td><td>2026-12-02 11:00:00</td><td>12.00 GB</td>
  <td>200</td><td>20</td><td>900</td><td>uploader2</td>
</tr>
<tr>
  <td>电影</td>
  <td><a href="details.php?id=103">另一部电影 2025 2160p</a>
      <img class="pro_50percent" alt="50%"> 50% 优惠
      <a href="download.php?id=103">下载</a></td>
  <td>0</td><td>2026-12-03 12:00:00</td><td>30.00 GB</td>
  <td>500</td><td>10</td><td>1000</td><td>uploader3</td>
</tr>
<tr>
  <td>剧集</td>
  <td><a href="details.php?id=104">某剧 S01E05 1080p</a>
      <a href="download.php?id=104">下载</a></td>
  <td>1</td><td>2026-12-04 09:30:00</td><td>1.50 GB</td>
  <td>9</td><td>1</td><td>50</td><td>uploader4</td>
</tr>
</table></body></html>`

func TestParseTorrentList(t *testing.T) {
	got := ParseTorrentList(nexusFixture, "https://pt.example.com")
	if len(got) != 4 {
		t.Fatalf("parsed %d torrents, want 4: %+v", len(got), got)
	}
	pack := got[0]
	if pack.ID != "101" || pack.Title != "某剧 S01E01-E12 2160p WEB-DL 全集包" {
		t.Errorf("pack title/id: %+v", pack)
	}
	if !pack.Free || pack.FreeKind != "2xfree" || pack.Promo != "2x免费" {
		t.Errorf("pack free: %+v", pack)
	}
	if !strings.Contains(pack.FreeRemaining, "2天") {
		t.Errorf("pack remaining=%q", pack.FreeRemaining)
	}
	if pack.SizeBytes != int64(45.5*1024*1024*1024) || pack.Seeders != 88 ||
		pack.Leechers != 5 || pack.Completed != 300 {
		t.Errorf("pack numbers: %+v", pack)
	}
	if pack.DetailURL != "https://pt.example.com/details.php?id=101" ||
		pack.DownloadURL != "https://pt.example.com/download.php?id=101" {
		t.Errorf("pack urls: %+v", pack)
	}
	if strings.Contains(pack.Subtitle, "path") || strings.Contains(pack.Subtitle, "<") {
		t.Errorf("subtitle leaked escaped SVG: %q", pack.Subtitle)
	}
	if !strings.Contains(pack.Subtitle, "中文字幕") {
		t.Errorf("subtitle=%q", pack.Subtitle)
	}
	free := got[1]
	if !free.Free || free.FreeKind != "free" || free.Promo != "免费" || free.Seeders != 200 {
		t.Errorf("free row: %+v", free)
	}
	discount := got[2]
	if discount.Free || discount.Promo != "50% 优惠" || discount.Seeders != 500 {
		t.Errorf("discount row: %+v", discount)
	}
	if got[3].AddedAt != "2026-12-04 09:30:00" {
		t.Errorf("added_at=%q", got[3].AddedAt)
	}
}

func TestSortTorrentsFreeFirst(t *testing.T) {
	got := ParseTorrentList(nexusFixture, "")
	SortTorrents(got)
	want := []string{"101", "102", "103", "104"} // 2xfree, free, then seeders desc
	for i, id := range want {
		if got[i].ID != id {
			t.Fatalf("order[%d]=%s want %s (all: %+v)", i, got[i].ID, id, got)
		}
	}
}

// fakePTSite serves a NexusPHP search page after an optional delay.
func fakePTSite(t *testing.T, delay time.Duration, page string, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, page)
	}))
	t.Cleanup(srv.Close)
	return srv
}

const loggedInMark = `<a href="logout.php">退出</a><a href="userdetails.php?id=1">me</a>`

func TestSearchStreamProgressive(t *testing.T) {
	fast := fakePTSite(t, 0, loggedInMark+nexusFixture, nil)
	slow := fakePTSite(t, 400*time.Millisecond, loggedInMark+nexusFixture, nil)
	svc := &Service{SiteTimeout: 5 * time.Second}
	sites := []Site{
		{ID: 1, Name: "slow", BaseURL: slow.URL, Enabled: true},
		{ID: 2, Name: "fast", BaseURL: fast.URL, Enabled: true},
	}
	ch := make(chan SiteResult)
	start := time.Now()
	go svc.SearchStreamSites(context.Background(), sites, "某剧", ch)
	first, ok := <-ch
	if !ok {
		t.Fatal("stream closed with no results")
	}
	if first.Site.Name != "fast" {
		t.Fatalf("first result=%s, want fast (progressive)", first.Site.Name)
	}
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("first result took %v; slow site blocked the stream", elapsed)
	}
	if len(first.Torrents) != 4 || first.Torrents[0].SiteName != "fast" {
		t.Errorf("first torrents: %+v", first.Torrents)
	}
	second := <-ch
	if second.Site.Name != "slow" || second.Err != "" {
		t.Errorf("second=%+v", second)
	}
	if _, ok := <-ch; ok {
		t.Fatal("stream not closed after all sites")
	}
}

func TestSearchSiteTimeoutAndLogin(t *testing.T) {
	slow := fakePTSite(t, 2*time.Second, loggedInMark+nexusFixture, nil)
	svc := &Service{SiteTimeout: 100 * time.Millisecond}
	_, err := svc.SearchSite(context.Background(),
		Site{ID: 1, Name: "slow", BaseURL: slow.URL}, "x")
	if err == nil || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("timeout err=%v", err)
	}
	login := fakePTSite(t, 0,
		`<form action="takelogin.php"><input name="password"></form><a href="login.php">登录</a>`, nil)
	_, err = svc.SearchSite(context.Background(),
		Site{ID: 2, Name: "login", BaseURL: login.URL}, "x")
	if err == nil || !strings.Contains(err.Error(), "登录态失效") {
		t.Fatalf("login err=%v", err)
	}
}

func TestParseAttendance(t *testing.T) {
	cases := []struct {
		page, status string
	}{
		{loggedInMark + `签到成功，获得 15 魔力，连续签到 7 天`, "ok"},
		{loggedInMark + `您今天已经签到过了`, "already"},
		{loggedInMark + `今日已签到`, "already"},
		{`<a href="login.php">登录</a><input name="password">`, "needs_login"},
		{loggedInMark + `<form action="attendance.php"><input type="submit" value="签到"></form>`, "pending"},
		{loggedInMark + `无关页面`, "unknown"},
	}
	for _, tc := range cases {
		if got := ParseAttendance(tc.page); got.Status != tc.status {
			t.Errorf("ParseAttendance(%q)=%s want %s", tc.page, got.Status, tc.status)
		}
	}
	ok := ParseAttendance(loggedInMark + `签到成功，获得 15 魔力，连续签到 7 天`)
	if ok.Bonus != "15" || ok.StreakDays != 7 {
		t.Errorf("bonus/streak: %+v", ok)
	}
}

// fakeQBAdd is a qBittorrent WebUI double for the adapter.
type fakeQBAdd struct {
	conflict  bool
	calls     []string
	category  string
	urlsField string
	fileName  string
	fileBody  string
}

func (f *fakeQBAdd) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls = append(f.calls, r.URL.Path)
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "x"})
			w.WriteHeader(http.StatusNoContent)
		case "/api/v2/torrents/add":
			if f.conflict {
				w.WriteHeader(http.StatusConflict)
				return
			}
			_ = r.ParseMultipartForm(1 << 20)
			f.category = r.FormValue("category")
			f.urlsField = r.FormValue("urls")
			if file, header, err := r.FormFile("torrents"); err == nil {
				data, _ := io.ReadAll(file)
				f.fileName = header.Filename
				f.fileBody = string(data)
				file.Close()
			}
			fmt.Fprint(w, "Ok.")
		default:
			http.NotFound(w, r)
		}
	})
}

func TestPushGateAndQBAdapter(t *testing.T) {
	fake := &fakeQBAdd{}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	adapter := &QBAdapter{QB: &archive.QBClient{BaseURL: srv.URL, Username: "u", Password: "p"}}
	svc := &Service{QB: adapter}

	// Gate off: no qB traffic at all.
	if _, err := svc.Push(context.Background(), false,
		PushRequest{DownloadURL: "magnet:?xt=urn:btih:abc"}); !errors.Is(err, ErrWriteDisabled) {
		t.Fatalf("gate err=%v", err)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("gate-off push touched qB: %v", fake.calls)
	}

	// URL push lands in the tesee category.
	res, err := svc.Push(context.Background(), true,
		PushRequest{DownloadURL: "magnet:?xt=urn:btih:abc", Title: "x"})
	if err != nil || res.Status != "pushed" || res.Category != "tesee" {
		t.Fatalf("push res=%+v err=%v", res, err)
	}
	if fake.category != "tesee" || !strings.Contains(fake.urlsField, "magnet:") {
		t.Errorf("qb form category=%q urls=%q", fake.category, fake.urlsField)
	}

	// File push.
	if _, err := svc.Push(context.Background(), true, PushRequest{
		FileName: "a.torrent", FileData: []byte("d4:infoe"),
	}); err != nil {
		t.Fatal(err)
	}
	if fake.fileName != "a.torrent" || fake.fileBody != "d4:infoe" {
		t.Errorf("qb file name=%q body=%q", fake.fileName, fake.fileBody)
	}

	// 409 = already pushed, success.
	fake.conflict = true
	res, err = svc.Push(context.Background(), true,
		PushRequest{DownloadURL: "magnet:?xt=urn:btih:abc"})
	if err != nil || res.Status != "already" {
		t.Fatalf("409 res=%+v err=%v", res, err)
	}
}

func TestPushViaSiteDownload(t *testing.T) {
	var cookieSeen string
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookieSeen = r.Header.Get("Cookie")
		if r.URL.Path == "/download.php" && r.URL.Query().Get("id") == "101" {
			fmt.Fprint(w, "d4:infoe")
			return
		}
		http.NotFound(w, r)
	}))
	defer site.Close()
	fake := &fakeQBAdd{}
	qbSrv := httptest.NewServer(fake.handler())
	defer qbSrv.Close()
	svc := &Service{QB: &QBAdapter{QB: &archive.QBClient{
		BaseURL: qbSrv.URL, Username: "u", Password: "p"}}}
	ptSite := Site{ID: 7, Name: "s", BaseURL: site.URL}
	res, err := svc.Push(context.Background(), true,
		PushRequest{Site: &ptSite, TorrentID: "101", Title: "pack"})
	if err != nil || res.Status != "pushed" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if fake.fileName != "pt-7-101.torrent" || fake.fileBody != "d4:infoe" {
		t.Errorf("qb file name=%q body=%q", fake.fileName, fake.fileBody)
	}
	_ = cookieSeen // cookie comes from settings; none wired here
}

func TestParseEpisodes(t *testing.T) {
	cases := []struct {
		title    string
		total    int
		season   int
		episodes []int
		complete bool
	}{
		{"某剧 S01E03 1080p", 12, 1, []int{3}, false},
		{"某剧 S02E03-E05 1080p", 12, 2, []int{3, 4, 5}, false},
		{"某剧 第3-5集", 12, 0, []int{3, 4, 5}, false},
		{"某剧 全12集 完结", 12, 0, []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}, true},
		{"某剧 S01 Complete Pack", 4, 1, []int{1, 2, 3, 4}, true},
		{"某剧 更新至6集", 12, 0, []int{1, 2, 3, 4, 5, 6}, true},
		{"某电影 2026 2160p", 0, 0, nil, false},
	}
	for _, tc := range cases {
		season, eps, complete := ParseEpisodes(tc.title, tc.total)
		if season != tc.season || complete != tc.complete ||
			fmt.Sprint(eps) != fmt.Sprint(tc.episodes) {
			t.Errorf("ParseEpisodes(%q)=(%d,%v,%v) want (%d,%v,%v)",
				tc.title, season, eps, complete, tc.season, tc.episodes, tc.complete)
		}
	}
}

func TestSelectCandidatesGreedy(t *testing.T) {
	missing := []int{1, 2, 3, 4, 5, 6}
	cands := []Torrent{
		{ID: "single-free", Title: "某剧 S01E01 1080p", Seeders: 100, Free: true, FreeKind: "free"},
		{ID: "pack", Title: "某剧 S01E01-E06 全集", Seeders: 10},
		{ID: "dead", Title: "某剧 S01E01-E06 全集", Seeders: 0, Free: true, FreeKind: "free"},
		{ID: "wrong-season", Title: "某剧 S02E01-E06 全集", Seeders: 100, Free: true, FreeKind: "free"},
	}
	picks := SelectCandidates(cands, missing, SelectOptions{
		Season: 1, Total: 6, MinSeeders: 1, FreeFirst: true})
	if len(picks) != 1 || picks[0].Torrent.ID != "pack" {
		t.Fatalf("picks=%+v, want the whole-season pack first", picks)
	}
	if fmt.Sprint(picks[0].Covered) != "[1 2 3 4 5 6]" {
		t.Errorf("covered=%v", picks[0].Covered)
	}

	// Equal coverage: free wins via the bonus.
	picks = SelectCandidates([]Torrent{
		{ID: "paid", Title: "某剧 S01E03", Seeders: 100},
		{ID: "free", Title: "某剧 S01E03", Seeders: 5, Free: true, FreeKind: "free"},
	}, []int{3}, SelectOptions{Season: 1, MinSeeders: 1, FreeFirst: true})
	if len(picks) != 1 || picks[0].Torrent.ID != "free" {
		t.Fatalf("free tie-break picks=%+v", picks)
	}
}

func TestBackoff(t *testing.T) {
	if Backoff(0) != 30*time.Minute || Backoff(1) != time.Hour ||
		Backoff(2) != 2*time.Hour || Backoff(10) != 6*time.Hour {
		t.Errorf("backoff: %v %v %v %v", Backoff(0), Backoff(1), Backoff(2), Backoff(10))
	}
}
