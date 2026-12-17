package pt

import (
	"context"
	"errors"
	"fmt"
	"github.com/cpx8906115/Tesee/core/logx"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// siteRequest performs one cookie-carrying GET/POST against a site.
// Error messages never contain the cookie or the full URL query.
func (s *Service) siteRequest(ctx context.Context, site Site, method, path string, form url.Values) (int, []byte, error) {
	base := NormalizeBaseURL(site.BaseURL)
	if base == "" {
		return 0, nil, errors.New("站点地址未配置")
	}
	target := path
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		target = base + "/" + strings.TrimLeft(path, "/")
	}
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return 0, nil, errors.New("站点网络请求失败")
	}
	req.Header.Set("User-Agent", defaultUA)
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	req.Header.Set("Referer", base+"/")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if cookie := s.cookie(ctx, site.ID); cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := s.httpClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
		return 0, nil, errors.New("站点网络请求失败")
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	return resp.StatusCode, data, nil
}

// SearchSite searches one site (torrents.php title search, dead
// torrents included like Tesee). The per-site timeout bounds the
// request; a login page answer means the cookie expired.
func (s *Service) SearchSite(ctx context.Context, site Site, keyword string) ([]Torrent, error) {
	ctx, cancel := context.WithTimeout(ctx, s.siteTimeout())
	defer cancel()
	params := url.Values{
		"search":      {keyword},
		"search_area": {"0"},
		"search_mode": {"0"},
		"incldead":    {"1"},
	}
	status, data, err := s.siteRequest(ctx, site, http.MethodGet, "torrents.php?"+params.Encode(), nil)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("站点搜索超时（%s）", s.siteTimeout())
		}
		return nil, err
	}
	if status >= 400 {
		return nil, fmt.Errorf("站点搜索返回 HTTP %d", status)
	}
	page := string(data)
	if loginPage(page) {
		return nil, errors.New("站点登录态失效，请更新 Cookie")
	}
	found := ParseTorrentList(page, site.BaseURL)
	for i := range found {
		found[i].SiteID = site.ID
		found[i].SiteName = site.Name
	}
	SortTorrents(found)
	return found, nil
}

// SearchStreamSites searches sites in parallel and sends each
// site's SiteResult on out as soon as that site answers — the
// progressive return the NDJSON endpoint streams to the UI, so a
// slow site never blocks fast ones. It closes out before returning
// (also on context cancellation). One site's failure is reported in
// its own SiteResult.Err and does not affect the others.
func (s *Service) SearchStreamSites(ctx context.Context, sites []Site, keyword string, out chan<- SiteResult) {
	defer close(out)
	var wg sync.WaitGroup
	for _, site := range sites {
		wg.Add(1)
		go func(site Site) {
			defer logx.Recover(s.log(), "pt-search-site")
			defer wg.Done()
			found, err := s.SearchSite(ctx, site, keyword)
			res := SiteResult{Site: site, Torrents: found}
			if res.Torrents == nil {
				res.Torrents = []Torrent{}
			}
			if err != nil {
				res.Err = err.Error()
			}
			select {
			case out <- res:
			case <-ctx.Done():
			}
		}(site)
	}
	wg.Wait()
}

// SearchStream is SearchStreamSites over the enabled sites in the
// database. A site-list load failure is delivered as a single
// SiteResult with Err set.
func (s *Service) SearchStream(ctx context.Context, keyword string, out chan<- SiteResult) {
	if !s.Enabled(ctx) {
		defer close(out)
		select {
		case out <- SiteResult{Torrents: []Torrent{}, Err: ErrDisabled.Error()}:
		case <-ctx.Done():
		}
		return
	}
	sites, err := s.ListSites(ctx, true)
	if err != nil {
		defer close(out)
		select {
		case out <- SiteResult{Torrents: []Torrent{}, Err: err.Error()}:
		case <-ctx.Done():
		}
		return
	}
	s.SearchStreamSites(ctx, sites, keyword, out)
}

// SearchDetailed aggregates SearchStream: per-site results in
// arrival order plus the merged, free-first sorted torrent list.
func (s *Service) SearchDetailed(ctx context.Context, keyword string) ([]Torrent, []SiteResult, error) {
	if !s.Enabled(ctx) {
		return []Torrent{}, []SiteResult{}, ErrDisabled
	}
	ch := make(chan SiteResult)
	logx.Go(s.log(), "pt-search-stream", func() { s.SearchStream(ctx, keyword, ch) })
	var merged []Torrent
	var results []SiteResult
	var errs []string
	for res := range ch {
		results = append(results, res)
		merged = append(merged, res.Torrents...)
		if res.Err != "" {
			errs = append(errs, res.Site.Name+": "+res.Err)
		}
	}
	SortTorrents(merged)
	if merged == nil {
		merged = []Torrent{}
	}
	if len(results) == 0 {
		return merged, results, errors.New("没有可用的 PT 站点（请添加并启用）")
	}
	if len(errs) == len(results) {
		return merged, results, errors.New(strings.Join(errs, "；"))
	}
	return merged, results, nil
}

// Search is the aggregate form: merged free-first results across
// enabled sites. Partial site failures are tolerated; an error is
// returned only when no site could be searched at all.
func (s *Service) Search(ctx context.Context, keyword string) ([]Torrent, error) {
	merged, _, err := s.SearchDetailed(ctx, keyword)
	return merged, err
}
