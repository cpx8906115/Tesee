package web

// Douban discover sources （发现页 豆瓣/豆瓣榜单/豆瓣片单）,
// 2026-12-18: the three source tabs were dead controls
// （暂未接入）; they now read Douban's public mobile (rexxar)
// JSON endpoints, which need no user credentials:
//
//   - 豆瓣：     subject_collection movie_hot_gaia / tv_hot
//   - 豆瓣榜单： subject_collection movie_top250 /
//     tv_chinese_best_weekly （华语口碑剧集榜）
//   - 豆瓣片单： doulist/{id}/items for a user-pasted 豆列
//     link/id (there is no stable public "hot doulists" feed,
//     so the tab loads the list the user points at instead of
//     pretending a preset exists)
//   - detail:    /movie/{id} or /tv/{id}
//
// Upstream discipline: requests are serialized with a minimum
// interval, list/detail payloads are cached (hot 30m, chart
// and detail 6h, doulist 1h), a failed refresh serves the
// stale cache flagged as such, and with no cache the handler
// returns a Chinese 502 — never fabricated items or flags.
// Posters go through a same-origin proxy restricted to
// *.doubanio.com (Douban images 403 on foreign Referer, and
// the phone webview may not reach the CDN directly).
//
// Subscribing stays manual: the detail page resolves the
// Douban title to a TMDB id (resolve endpoint, exact-title /
// year scoring, no match = no subscription) and then uses
// the existing admin /api/subs/from-tmdb. Nothing here
// auto-subscribes.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/tmdb"
)

const (
	doubanBaseURL = "https://m.douban.com/rexxar/api/v2"
	doubanUA      = "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) " +
		"AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1"
	doubanPageSize = 50
)

var (
	errDoubanRateLimited = errors.New("豆瓣请求过于频繁，请稍后再试")
	errDoubanForbidden   = errors.New("豆瓣拒绝了请求（可能触发限流），请稍后再试")
	errDoubanUpstream    = errors.New("豆瓣数据源暂时不可达，请稍后重试")
	errDoubanNotFound    = errors.New("豆瓣上没有找到该条目")
)

// doubanClient is the shared rexxar client: serialized,
// rate-limited upstream calls plus response/poster caches.
// One instance per process (Deps.douban, set by Register).
type doubanClient struct {
	base     string
	http     *http.Client
	interval time.Duration

	mu         sync.Mutex // serializes upstream API calls + cache
	next       time.Time
	cache      map[string]doubanCacheEntry
	posters    map[string]doubanPosterEntry
	posterSize int
	posterSem  chan struct{}
}

type doubanCacheEntry struct {
	at   time.Time
	ttl  time.Duration
	body []byte
}

type doubanPosterEntry struct {
	at    time.Time
	body  []byte // nil = negative cache
	ctype string
}

func newDoubanClient() *doubanClient {
	return &doubanClient{
		base:      doubanBaseURL,
		http:      httpx.NewClient(15 * time.Second),
		interval:  700 * time.Millisecond,
		cache:     map[string]doubanCacheEntry{},
		posters:   map[string]doubanPosterEntry{},
		posterSem: make(chan struct{}, 6),
	}
}

func (d Deps) doubanSvc() *doubanClient {
	if d.douban != nil {
		return d.douban
	}
	return newDoubanClient()
}

// getJSON fetches one rexxar path (with query) through the
// cache. refresh bypasses a fresh entry but a failed refresh
// still serves the stale body (stale=true) instead of erroring.
func (c *doubanClient) getJSON(ctx context.Context, path string,
	ttl time.Duration, refresh bool) (body []byte, stale bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.cache[path]; ok && !refresh && time.Since(e.at) < e.ttl {
		return e.body, false, nil
	}
	if wait := time.Until(c.next); wait > 0 {
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-time.After(wait):
		}
	}
	c.next = time.Now().Add(c.interval)
	body, err = c.fetch(ctx, path)
	if err != nil {
		if e, ok := c.cache[path]; ok {
			slog.Default().Warn("douban upstream failed, serving stale cache",
				"path", path, "err", err)
			return e.body, true, nil
		}
		return nil, false, err
	}
	if len(c.cache) > 512 { // bound: details accumulate
		c.cache = map[string]doubanCacheEntry{}
	}
	c.cache[path] = doubanCacheEntry{at: time.Now(), ttl: ttl, body: body}
	return body, false, nil
}

func (c *doubanClient) fetch(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, errDoubanUpstream
	}
	req.Header.Set("User-Agent", doubanUA)
	req.Header.Set("Referer", "https://m.douban.com/")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, errDoubanUpstream
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, errDoubanUpstream
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, errDoubanRateLimited
	case resp.StatusCode == http.StatusForbidden:
		return nil, errDoubanForbidden
	case resp.StatusCode == http.StatusNotFound:
		return nil, errDoubanNotFound
	case resp.StatusCode != http.StatusOK:
		return nil, errDoubanUpstream
	}
	// Anti-bot interstitials come back as HTML or an error
	// envelope with HTTP 200; neither may enter the cache.
	if !json.Valid(body) {
		return nil, errDoubanForbidden
	}
	var env struct {
		Code *int   `json:"code"`
		Msg  string `json:"msg"`
	}
	if json.Unmarshal(body, &env) == nil && env.Code != nil && *env.Code != 0 {
		return nil, errDoubanUpstream
	}
	return body, nil
}

// --- payload parsing -------------------------------------------------

// flexString accepts a JSON string or number (Douban ids and
// years flip between the two across endpoints).
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = flexString(s)
		return nil
	}
	*f = flexString(strings.TrimSpace(string(b)))
	return nil
}

// flexNames accepts ["name", ...] (collections) and
// [{"name": ...}, ...] (detail).
type flexNames []string

func (f *flexNames) UnmarshalJSON(b []byte) error {
	var strs []string
	if json.Unmarshal(b, &strs) == nil {
		*f = strs
		return nil
	}
	var objs []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(b, &objs); err != nil {
		return err
	}
	for _, o := range objs {
		if o.Name != "" {
			*f = append(*f, o.Name)
		}
	}
	return nil
}

type doubanRawRating struct {
	Value float64 `json:"value"`
	Count int     `json:"count"`
}

type doubanRawItem struct {
	ID            flexString       `json:"id"`
	TargetID      flexString       `json:"target_id"` // doulist items
	Title         string           `json:"title"`
	OriginalTitle string           `json:"original_title"`
	Type          string           `json:"type"`
	Subtype       string           `json:"subtype"`
	Year          flexString       `json:"year"`
	Rating        *doubanRawRating `json:"rating"`
	CoverURL      string           `json:"cover_url"`
	Cover         *struct {
		URL string `json:"url"`
	} `json:"cover"`
	Pic *struct {
		Large  string `json:"large"`
		Normal string `json:"normal"`
	} `json:"pic"`
	CardSubtitle string `json:"card_subtitle"`
	Subtitle     string `json:"subtitle"` // doulist items
	URI          string `json:"uri"`      // search items: douban://douban.com/tv|movie/<id>
	Abstract     string `json:"abstract"` // search items
	Description  string `json:"description"`
	Comment      string `json:"comment"`
	EpisodesInfo string `json:"episodes_info"`
	Rank         int    `json:"rank"`
}

func (r doubanRawItem) posterURL() string {
	switch {
	case r.CoverURL != "":
		return r.CoverURL
	case r.Cover != nil && r.Cover.URL != "":
		return r.Cover.URL
	case r.Pic != nil && r.Pic.Large != "":
		return r.Pic.Large
	case r.Pic != nil:
		return r.Pic.Normal
	}
	return ""
}

var yearRe = regexp.MustCompile(`(19|20)\d{2}`)

func (r doubanRawItem) year() int {
	if y, err := strconv.Atoi(strings.TrimSpace(string(r.Year))); err == nil && y > 0 {
		return y
	}
	for _, s := range []string{r.CardSubtitle, r.Subtitle} {
		if m := yearRe.FindString(s); m != "" {
			y, _ := strconv.Atoi(m)
			return y
		}
	}
	return 0
}

// doubanItem is one discover card (same field names the TMDB
// discover items use, plus douban_id/media_type/rank).
type doubanItem struct {
	DoubanID      string  `json:"douban_id"`
	MediaType     string  `json:"media_type"`
	Title         string  `json:"title"`
	OriginalTitle string  `json:"original_title,omitempty"`
	Year          int     `json:"year"`
	Rating        float64 `json:"rating"`
	RatingCount   int     `json:"rating_count,omitempty"`
	Overview      string  `json:"overview,omitempty"`
	Poster        string  `json:"poster,omitempty"`
	Rank          int     `json:"rank,omitempty"`
	EpisodesInfo  string  `json:"episodes_info,omitempty"`
	Season        int     `json:"season,omitempty"`
	InLib         bool    `json:"in_library"`
	Subbed        bool    `json:"subscribed"`
	// SubSeasons/SubStatus: title-matched subscription seasons
	// (display only — the authoritative per-TMDB check happens
	// in doubanResolve, since a same-title row may be another
	// work). Without it a TV hit already subscribed S1 looked
	// identical to a fresh one on the 豆瓣 card.
	SubSeasons []int          `json:"subscribed_seasons,omitempty"`
	SubStatus  map[int]string `json:"subscribed_season_status,omitempty"`
	Favorite   bool           `json:"favorite"`
}

func doubanPosterProxy(raw string) string {
	if _, ok := validDoubanPosterURL(raw); !ok {
		return ""
	}
	return "/api/discover/douban/poster?u=" + url.QueryEscape(raw)
}

func (r doubanRawItem) toItem(fallbackType string) (doubanItem, bool) {
	id := string(r.ID)
	if r.TargetID != "" { // doulist: id is the list entry, target is the subject
		id = string(r.TargetID)
	}
	mediaType := r.Type
	if mediaType != "movie" && mediaType != "tv" {
		// Search targets carry no type field; the uri does
		// (douban://douban.com/tv/<id>), and it outranks the
		// caller's fallback (a movie search still returns TV).
		switch {
		case strings.Contains(r.URI, "/tv/"):
			mediaType = "tv"
		case strings.Contains(r.URI, "/movie/"):
			mediaType = "movie"
		default:
			mediaType = fallbackType
		}
	}
	if id == "" || r.Title == "" || (mediaType != "movie" && mediaType != "tv") {
		return doubanItem{}, false
	}
	overview := strings.TrimSpace(r.Description)
	if overview == "" {
		overview = strings.TrimSpace(r.Comment)
	}
	if overview == "" {
		overview = strings.TrimSpace(r.Abstract)
	}
	if overview == "" && r.URI != "" {
		// Search targets: card_subtitle （国家/类型/主创） is
		// the only descriptive text on the card.
		overview = strings.TrimSpace(r.CardSubtitle)
	}
	if runes := []rune(overview); len(runes) > 300 {
		overview = string(runes[:300]) + "…"
	}
	it := doubanItem{
		DoubanID: id, MediaType: mediaType, Title: r.Title,
		OriginalTitle: r.OriginalTitle, Year: r.year(),
		Overview: overview, Poster: doubanPosterProxy(r.posterURL()),
		Rank: r.Rank, EpisodesInfo: r.EpisodesInfo,
		Season: doubanSeason(r.Title),
	}
	if r.Rating != nil {
		it.Rating = r.Rating.Value
		it.RatingCount = r.Rating.Count
	}
	return it, true
}

var (
	seasonCNRe = regexp.MustCompile(`第([一二三四五六七八九十百\d]+)季`)
	seasonENRe = regexp.MustCompile(`(?i)\bseason\s*(\d+)`)
)

var cnDigits = map[rune]int{'一': 1, '二': 2, '三': 3, '四': 4, '五': 5,
	'六': 6, '七': 7, '八': 8, '九': 9}

func cnNumber(s string) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	n, ten := 0, false
	for _, r := range s {
		switch {
		case r == '十':
			if n == 0 {
				n = 1
			}
			n *= 10
			ten = true
		case cnDigits[r] > 0:
			if ten {
				n += cnDigits[r]
				ten = false
			} else {
				n = cnDigits[r]
			}
		default:
			return 0
		}
	}
	return n
}

// doubanSeason extracts 第X季 / Season N from a Douban title
// (0 when absent).
func doubanSeason(title string) int {
	if m := seasonCNRe.FindStringSubmatch(title); m != nil {
		return cnNumber(m[1])
	}
	if m := seasonENRe.FindStringSubmatch(title); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return 0
}

// doubanMatchTitle strips the season suffix so TMDB search /
// library matching sees the series name.
func doubanMatchTitle(title string) string {
	t := seasonCNRe.ReplaceAllString(title, "")
	t = seasonENRe.ReplaceAllString(t, "")
	return strings.TrimSpace(strings.Trim(t, " ：:-·"))
}

// normDoubanTitle keeps letters/digits only, lowercased, for
// exact-title comparisons across punctuation variants.
func normDoubanTitle(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(doubanMatchTitle(s)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// --- in-library / subscribed flags ------------------------------------

// doubanFlags marks items already in the library or subscribed,
// matched by title (+original title) and media type with a
// year sanity check. Douban ids are not stored locally, so
// this is necessarily title-based; a query failure is an
// error, never silently-false flags (same rule as TMDB
// discover).
func (d Deps) doubanFlags(ctx context.Context, items []doubanItem) error {
	if len(items) == 0 {
		return nil
	}
	favSet := d.discoverFavoriteKeys(ctx)
	for i := range items {
		items[i].Favorite = favSet[discFavKey(items[i].MediaType, 0, items[i].DoubanID)]
	}
	if d.Store == nil {
		slog.Default().Warn("douban flags skipped: no store")
		return nil
	}
	seen := map[string]bool{}
	titles := []string{}
	for _, it := range items {
		for _, t := range []string{it.Title, doubanMatchTitle(it.Title), it.OriginalTitle} {
			if t = strings.ToLower(strings.TrimSpace(t)); t != "" && !seen[t] {
				seen[t] = true
				titles = append(titles, t)
			}
		}
	}
	type row struct {
		name, media string
		year        int
		inLib       bool
		season      int
		status      string
	}
	rows, err := d.Store.Pool().Query(ctx, `
SELECT lower(name), year, CASE type WHEN 'movie' THEN 'movie' ELSE 'tv' END, TRUE, 0, ''
FROM items WHERE type IN ('movie','series') AND missing_rounds = 0
  AND lower(name) = ANY($1)
UNION
SELECT lower(title), year, media_type, FALSE, season, status
FROM subscriptions WHERE lower(title) = ANY($1)`, titles)
	if err != nil {
		return err
	}
	defer rows.Close()
	var found []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.name, &r.year, &r.media, &r.inLib, &r.season, &r.status); err != nil {
			return err
		}
		found = append(found, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	yearOK := func(it doubanItem, y int) bool {
		if it.Year == 0 || y == 0 {
			return true
		}
		if it.MediaType == "tv" {
			// Series year is the first season's; a later
			// season's Douban year is >= it.
			return y <= it.Year
		}
		return y >= it.Year-1 && y <= it.Year+1
	}
	for i := range items {
		it := &items[i]
		names := map[string]bool{
			normDoubanTitle(it.Title):         true,
			normDoubanTitle(it.OriginalTitle): true,
		}
		delete(names, "")
		for _, r := range found {
			if r.media != it.MediaType || !names[normDoubanTitle(r.name)] ||
				!yearOK(*it, r.year) {
				continue
			}
			if r.inLib {
				it.InLib = true
			} else {
				it.Subbed = true
				if it.SubStatus == nil {
					it.SubStatus = map[int]string{}
				}
				if _, dup := it.SubStatus[r.season]; !dup {
					it.SubSeasons = append(it.SubSeasons, r.season)
				}
				it.SubStatus[r.season] = r.status
			}
		}
	}
	for i := range items {
		sort.Ints(items[i].SubSeasons)
	}
	return nil
}

// --- list endpoint -----------------------------------------------------

type doubanCollection struct {
	id, title string
	ttl       time.Duration
}

func doubanCollectionFor(source, mediaType string) (doubanCollection, bool) {
	switch source {
	case "hot":
		if mediaType == "tv" {
			return doubanCollection{"tv_hot", "近期热门剧集", 30 * time.Minute}, true
		}
		return doubanCollection{"movie_hot_gaia", "热门电影", 30 * time.Minute}, true
	case "chart":
		if mediaType == "tv" {
			return doubanCollection{"tv_chinese_best_weekly", "华语口碑剧集榜", 6 * time.Hour}, true
		}
		return doubanCollection{"movie_top250", "豆瓣电影 Top250", 6 * time.Hour}, true
	}
	return doubanCollection{}, false
}

var doulistRe = regexp.MustCompile(`(?:doulist/)?(\d{3,})`)

// parseDoulistID accepts a bare id or any douban.com/doulist/<id>
// link the user pastes.
func parseDoulistID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "doulist") {
		if m := regexp.MustCompile(`doulist/(\d+)`).FindStringSubmatch(raw); m != nil {
			return m[1]
		}
		return ""
	}
	if m := doulistRe.FindStringSubmatch(raw); m != nil && m[1] == raw {
		return m[1]
	}
	return ""
}

func doubanErr(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	if errors.Is(err, errDoubanNotFound) {
		status = http.StatusNotFound
	}
	httpx.WriteJSON(w, status, map[string]string{"error": err.Error()})
}

// doubanList backs GET /api/discover/douban?source=hot|chart|list.
func (d Deps) doubanList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	source := q.Get("source")
	mediaType := q.Get("type")
	if mediaType != "movie" {
		mediaType = "tv"
	}
	start, _ := strconv.Atoi(q.Get("start"))
	if start < 0 {
		start = 0
	}
	if start > 10000 {
		start = 10000
	}
	refresh := q.Get("refresh") == "1"
	svc := d.doubanSvc()

	var (
		listTitle string
		total     int
		skipped   int
		stale     bool
		items     = []doubanItem{}
	)
	switch source {
	case "hot", "chart":
		col, _ := doubanCollectionFor(source, mediaType)
		path := fmt.Sprintf("/subject_collection/%s/items?start=%d&count=%d",
			col.id, start, doubanPageSize)
		body, st, err := svc.getJSON(ctx, path, col.ttl, refresh)
		if err != nil {
			doubanErr(w, err)
			return
		}
		stale = st
		var payload struct {
			Total int             `json:"total"`
			Items []doubanRawItem `json:"subject_collection_items"`
		}
		if json.Unmarshal(body, &payload) != nil {
			doubanErr(w, errDoubanUpstream)
			return
		}
		listTitle, total = col.title, payload.Total
		for _, raw := range payload.Items {
			if it, ok := raw.toItem(mediaType); ok {
				items = append(items, it)
			} else {
				skipped++
			}
		}
	case "list":
		id := parseDoulistID(q.Get("doulist"))
		if id == "" {
			httpx.WriteJSON(w, 400, map[string]string{
				"error": "请粘贴豆瓣片单（豆列）链接或 ID"})
			return
		}
		metaBody, st1, err := svc.getJSON(ctx, "/doulist/"+id, time.Hour, refresh)
		if err != nil {
			doubanErr(w, err)
			return
		}
		var meta struct {
			Title string `json:"title"`
			Desc  string `json:"desc"`
		}
		_ = json.Unmarshal(metaBody, &meta)
		listTitle = meta.Title
		if listTitle == "" {
			listTitle = "豆瓣片单"
		}
		path := fmt.Sprintf("/doulist/%s/items?start=%d&count=%d",
			id, start, doubanPageSize)
		body, st2, err := svc.getJSON(ctx, path, time.Hour, refresh)
		if err != nil {
			doubanErr(w, err)
			return
		}
		stale = st1 || st2
		var payload struct {
			Total int             `json:"total"`
			Items []doubanRawItem `json:"items"`
		}
		if json.Unmarshal(body, &payload) != nil {
			doubanErr(w, errDoubanUpstream)
			return
		}
		total = payload.Total
		for _, raw := range payload.Items {
			// No fallback type: a doulist may mix movies, TV,
			// books and music; only movie/tv cards are shown.
			if it, ok := raw.toItem(""); ok {
				items = append(items, it)
			} else {
				skipped++
			}
		}
	default:
		httpx.WriteJSON(w, 400, map[string]string{"error": "未知豆瓣数据源"})
		return
	}
	if err := d.doubanFlags(ctx, items); err != nil {
		slog.Default().Warn("douban flags query failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "在库状态查询失败"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"configured": true, "source": source, "list_title": listTitle,
		"total": total, "start": start, "skipped": skipped,
		"stale": stale, "items": items,
	})
}

// --- search endpoint ---------------------------------------------------

// doubanSearch backs GET /api/discover/douban/search?q=&type=
// （订阅页合并搜索的豆瓣源，2026-12-23): rexxar
// /search/subjects returns subject targets whose media type
// lives in the uri; type=tv|movie filters client-side of the
// upstream page, empty/all keeps both. Same cache/rate-limit
// discipline as the lists; subscribing a hit resolves to TMDB
// first (doubanResolve), nothing auto-subscribes.
func (d Deps) doubanSearch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		httpx.WriteJSON(w, 400, map[string]string{"error": "请输入关键词"})
		return
	}
	mediaType := r.URL.Query().Get("type")
	path := "/search/subjects?q=" + url.QueryEscape(q) + "&type=movie"
	body, stale, err := d.doubanSvc().getJSON(ctx, path, 10*time.Minute, false)
	if err != nil {
		doubanErr(w, err)
		return
	}
	var payload struct {
		Subjects struct {
			Total int `json:"total"`
			Items []struct {
				Target doubanRawItem `json:"target"`
			} `json:"items"`
		} `json:"subjects"`
	}
	if json.Unmarshal(body, &payload) != nil {
		doubanErr(w, errDoubanUpstream)
		return
	}
	items := []doubanItem{}
	for _, entry := range payload.Subjects.Items {
		it, ok := entry.Target.toItem("")
		if !ok {
			continue
		}
		if (mediaType == "tv" || mediaType == "movie") &&
			it.MediaType != mediaType {
			continue
		}
		items = append(items, it)
	}
	if err := d.doubanFlags(ctx, items); err != nil {
		slog.Default().Warn("douban flags query failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "在库状态查询失败"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"configured": true, "source": "douban-search",
		"total": payload.Subjects.Total, "stale": stale, "items": items,
	})
}

// --- detail endpoint ---------------------------------------------------

// doubanDetail backs GET /api/discover/douban/detail?type=&id=,
// shaped like the TMDB discover detail so the frontend detail
// page is shared.
func (d Deps) doubanDetail(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	mediaType := r.URL.Query().Get("type")
	if mediaType != "movie" {
		mediaType = "tv"
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" || strings.ContainsAny(id, "/?# ") {
		httpx.WriteJSON(w, 400, map[string]string{"error": "缺少豆瓣条目编号"})
		return
	}
	body, stale, err := d.doubanSvc().getJSON(ctx,
		"/"+mediaType+"/"+url.PathEscape(id), 6*time.Hour,
		r.URL.Query().Get("refresh") == "1")
	if err != nil {
		doubanErr(w, err)
		return
	}
	var raw struct {
		ID            flexString       `json:"id"`
		Title         string           `json:"title"`
		OriginalTitle string           `json:"original_title"`
		Year          flexString       `json:"year"`
		Type          string           `json:"type"`
		IsTV          bool             `json:"is_tv"`
		Genres        []string         `json:"genres"`
		Countries     []string         `json:"countries"`
		Durations     []string         `json:"durations"`
		EpisodesCount int              `json:"episodes_count"`
		EpisodesInfo  string           `json:"episodes_info"`
		Intro         string           `json:"intro"`
		CardSubtitle  string           `json:"card_subtitle"`
		Rating        *doubanRawRating `json:"rating"`
		CoverURL      string           `json:"cover_url"`
		Directors     flexNames        `json:"directors"`
		Actors        flexNames        `json:"actors"`
		Pic           *struct {
			Large  string `json:"large"`
			Normal string `json:"normal"`
		} `json:"pic"`
	}
	if json.Unmarshal(body, &raw) != nil || raw.Title == "" {
		doubanErr(w, errDoubanUpstream)
		return
	}
	if raw.IsTV {
		mediaType = "tv"
	} else if raw.Type == "movie" || raw.Type == "tv" {
		mediaType = raw.Type
	}
	year, _ := strconv.Atoi(strings.TrimSpace(string(raw.Year)))
	if year == 0 {
		if m := yearRe.FindString(raw.CardSubtitle); m != "" {
			year, _ = strconv.Atoi(m)
		}
	}
	runtimeMin := 0
	if len(raw.Durations) > 0 {
		if m := regexp.MustCompile(`\d+`).FindString(raw.Durations[0]); m != "" {
			runtimeMin, _ = strconv.Atoi(m)
		}
	}
	posterRaw := raw.CoverURL
	if posterRaw == "" && raw.Pic != nil {
		posterRaw = raw.Pic.Large
	}
	rating, ratingCount := 0.0, 0
	if raw.Rating != nil {
		rating, ratingCount = raw.Rating.Value, raw.Rating.Count
	}
	items := []doubanItem{{
		DoubanID: string(raw.ID), MediaType: mediaType, Title: raw.Title,
		OriginalTitle: raw.OriginalTitle, Year: year,
	}}
	if err := d.doubanFlags(ctx, items); err != nil {
		slog.Default().Warn("douban flags query failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "在库状态查询失败"})
		return
	}
	genres := raw.Genres
	if genres == nil {
		genres = []string{}
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"configured": true, "source": "douban", "douban_id": string(raw.ID),
		"media_type": mediaType, "title": raw.Title,
		"original_title": raw.OriginalTitle, "year": year,
		"rating": rating, "rating_count": ratingCount,
		"overview": raw.Intro, "tagline": raw.CardSubtitle,
		"genres": genres, "countries": raw.Countries,
		"directors": []string(raw.Directors), "actors": []string(raw.Actors),
		"runtime_min":    runtimeMin,
		"poster":         doubanPosterProxy(posterRaw),
		"backdrop":       doubanPosterProxy(posterRaw),
		"episodes_count": raw.EpisodesCount, "episodes_info": raw.EpisodesInfo,
		"season":     doubanSeason(raw.Title),
		"douban_url": "https://movie.douban.com/subject/" + string(raw.ID) + "/",
		"stale":      stale,
		"in_library": items[0].InLib, "subscribed": items[0].Subbed,
	})
}

// --- TMDB resolve (manual subscribe) -----------------------------------

// scoreDoubanTMDB rates one TMDB candidate for a Douban title.
// Exact normalized title/original match dominates; year guards
// against remakes. >= 80 is subscribable.
func scoreDoubanTMDB(title, original string, year int, mediaType string,
	c tmdb.SearchResult) int {
	want := map[string]bool{normDoubanTitle(title): true,
		normDoubanTitle(original): true}
	delete(want, "")
	score := 0
	for _, cand := range []string{c.TitleText(), c.OriginalText()} {
		n := normDoubanTitle(cand)
		if n == "" {
			continue
		}
		if want[n] {
			score = max(score, 100)
			continue
		}
		for w := range want {
			if len([]rune(w)) >= 2 && len([]rune(n)) >= 2 &&
				(strings.Contains(n, w) || strings.Contains(w, n)) {
				score = max(score, 60)
			}
		}
	}
	if score == 0 {
		return 0
	}
	cy := c.Year()
	switch {
	case year == 0 || cy == 0:
	case cy == year:
		score += 20
	case mediaType == "tv" && cy < year:
		score += 10 // series started in an earlier season
	case cy >= year-1 && cy <= year+1:
		score += 10
	default:
		score -= 30
	}
	return score
}

// doubanResolve backs GET /api/discover/douban/resolve: map a
// Douban title to a TMDB id for the manual subscribe button.
// No confident match = matched:false; the frontend then tells
// the user and subscribes nothing.
func (d Deps) doubanResolve(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	mediaType := q.Get("type")
	if mediaType != "movie" {
		mediaType = "tv"
	}
	title := strings.TrimSpace(q.Get("title"))
	original := strings.TrimSpace(q.Get("original_title"))
	year, _ := strconv.Atoi(q.Get("year"))
	if title == "" {
		httpx.WriteJSON(w, 400, map[string]string{"error": "缺少标题"})
		return
	}
	var client *tmdb.Client
	if d.Settings != nil {
		client = tmdb.FromSettings(ctx, d.Settings)
	}
	if client == nil {
		httpx.WriteJSON(w, 200, map[string]any{
			"configured": false, "matched": false})
		return
	}
	queries := []string{doubanMatchTitle(title)}
	if original != "" && !strings.EqualFold(original, title) {
		queries = append(queries, original)
	}
	bestScore := 0
	var best *tmdb.SearchResult
	for _, query := range queries {
		results, err := client.Search(ctx, mediaType, query, year)
		if err != nil {
			httpx.WriteJSON(w, 502, map[string]string{
				"error": "TMDB 匹配失败，请稍后重试"})
			return
		}
		for i := range results {
			if s := scoreDoubanTMDB(title, original, year, mediaType,
				results[i]); s > bestScore {
				bestScore, best = s, &results[i]
			}
		}
		if bestScore >= 100 {
			break
		}
	}
	if best == nil || bestScore < 80 {
		httpx.WriteJSON(w, 200, map[string]any{
			"configured": true, "matched": false})
		return
	}
	resp := map[string]any{
		"configured": true, "matched": true,
		"tmdb_id": best.ID, "title": best.TitleText(),
		"year": best.Year(), "media_type": mediaType,
		"season": doubanSeason(title),
	}
	// Authoritative subscribed state for the matched TMDB id:
	// the card's title-matched flag cannot tell which season /
	// status, and re-subscribing a following season must be
	// refused up front (Create would silently dedupe), while
	// paused/done may reactivate. Query failure = omit the
	// fields; Create's dedupe still protects the data.
	if d.Store != nil {
		if rows, err := d.Store.Pool().Query(ctx, `
SELECT season, status FROM subscriptions
WHERE tmdb_id=$1 AND media_type=$2 ORDER BY season`, best.ID, mediaType); err == nil {
			seasons := []int{}
			status := map[int]string{}
			for rows.Next() {
				var season int
				var st string
				if rows.Scan(&season, &st) == nil {
					seasons = append(seasons, season)
					status[season] = st
				}
			}
			rows.Close()
			if len(seasons) > 0 {
				resp["subscribed_seasons"] = seasons
				resp["subscribed_season_status"] = status
			}
		}
	}
	httpx.WriteJSON(w, 200, resp)
}

// --- poster proxy --------------------------------------------------------

func validDoubanPosterURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return nil, false
	}
	host := strings.ToLower(u.Hostname())
	if !strings.HasSuffix(host, ".doubanio.com") {
		return nil, false
	}
	if p := u.Port(); p != "" && p != "443" {
		return nil, false
	}
	lower := strings.ToLower(u.Path)
	// Search covers come signed with an imageView2 transform
	// whose path ends /format/jpg instead of .jpg.
	for _, ext := range []string{".jpg", ".jpeg", ".png", ".webp",
		"/format/jpg", "/format/png", "/format/webp"} {
		if strings.HasSuffix(lower, ext) {
			return u, true
		}
	}
	return nil, false
}

// doubanPoster backs GET /api/discover/douban/poster?u= :
// same-origin proxy for doubanio posters only (not an open
// proxy), with an in-memory cache and bounded concurrency.
func (d Deps) doubanPoster(w http.ResponseWriter, r *http.Request) {
	raw := r.URL.Query().Get("u")
	u, ok := validDoubanPosterURL(raw)
	if !ok {
		httpx.WriteJSON(w, 400, map[string]string{"error": "海报地址无效"})
		return
	}
	sum := sha256.Sum256([]byte(raw))
	etag := `"` + hex.EncodeToString(sum[:8]) + `"`
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	svc := d.doubanSvc()
	svc.mu.Lock()
	if e, hit := svc.posters[raw]; hit {
		age := time.Since(e.at)
		if e.body != nil && age < 24*time.Hour {
			body, ctype := e.body, e.ctype
			svc.mu.Unlock()
			serveDoubanPoster(w, body, ctype, etag)
			return
		}
		if e.body == nil && age < 5*time.Minute {
			svc.mu.Unlock()
			httpx.WriteJSON(w, 502, map[string]string{"error": "豆瓣海报加载失败"})
			return
		}
	}
	svc.mu.Unlock()

	select {
	case svc.posterSem <- struct{}{}:
		defer func() { <-svc.posterSem }()
	case <-r.Context().Done():
		return
	}
	req, err := http.NewRequestWithContext(r.Context(),
		http.MethodGet, u.String(), nil)
	if err != nil {
		httpx.WriteJSON(w, 400, map[string]string{"error": "海报地址无效"})
		return
	}
	req.Header.Set("User-Agent", doubanUA)
	req.Header.Set("Referer", "https://m.douban.com/")
	resp, err := svc.http.Do(req)
	if err != nil {
		svc.cachePoster(raw, nil, "")
		httpx.WriteJSON(w, 502, map[string]string{"error": "豆瓣海报加载失败"})
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	ctype := resp.Header.Get("Content-Type")
	if err != nil || resp.StatusCode != http.StatusOK ||
		!strings.HasPrefix(ctype, "image/") || len(body) == 0 {
		svc.cachePoster(raw, nil, "")
		httpx.WriteJSON(w, 502, map[string]string{"error": "豆瓣海报加载失败"})
		return
	}
	svc.cachePoster(raw, body, ctype)
	serveDoubanPoster(w, body, ctype, etag)
}

func (c *doubanClient) cachePoster(raw string, body []byte, ctype string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.posters[raw]; ok {
		c.posterSize -= len(old.body)
	}
	// Bound the cache: evict oldest until under caps.
	for len(c.posters) >= 300 || c.posterSize+len(body) > 48<<20 {
		oldest, oldestAt := "", time.Time{}
		for k, e := range c.posters {
			if oldest == "" || e.at.Before(oldestAt) {
				oldest, oldestAt = k, e.at
			}
		}
		if oldest == "" {
			break
		}
		c.posterSize -= len(c.posters[oldest].body)
		delete(c.posters, oldest)
	}
	c.posters[raw] = doubanPosterEntry{at: time.Now(), body: body, ctype: ctype}
	c.posterSize += len(body)
}

func serveDoubanPoster(w http.ResponseWriter, body []byte, ctype, etag string) {
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Header().Set("ETag", etag)
	_, _ = w.Write(body)
}
