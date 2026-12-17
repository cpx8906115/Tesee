// Package tmdb is the shared TMDB v3 client (search, details,
// candidates, match Confidence) used by Tesea and Teseo. Extracted
// 2026-12-15 (stage 2) from the two repos' mediaserver/tmdb.go,
// which differed only in that Teseo's Details also parses
// belongs_to_collection; that superset is kept here and Tesea's
// applyMeta simply ignores the collection fields. The
// Service-coupled scrape/apply tail stays in each repo.
package tmdb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Client is a minimal TMDB v3 client: search + details, with a
// configurable base URL (反代), language and a strict request rate
// limiter. API key comes from settings (secret), never logged.
type Client struct {
	BaseURL  string // default https://api.themoviedb.org/3
	APIKey   string
	Language string // default zh-CN
	HTTP     *http.Client
	Interval time.Duration // min gap between requests

	mu   sync.Mutex
	next time.Time
}

var sharedHTTPClient = &http.Client{Timeout: 20 * time.Second}

// ErrNotFound marks a TMDB 404: the id does not exist (deleted /
// merged upstream), so retrying it forever is pure waste.
// Callers that track "checked" state should record it as done.
var ErrNotFound = errors.New("tmdb not found (404)")

// sanitizeErr strips the request URL (and with it any api_key
// query param) from transport errors. The inner cause (dial/DNS/
// TLS/timeout) is kept for diagnosis; the key is also scrubbed
// from the message text as a belt-and-braces measure.
func sanitizeErr(err error, key string) error {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		err = ue.Err
	}
	msg := err.Error()
	if key != "" {
		msg = strings.ReplaceAll(msg, key, "***")
	}
	return fmt.Errorf("tmdb request failed: %s", msg)
}

func (c *Client) wait(ctx context.Context) error {
	c.mu.Lock()
	now := time.Now()
	if c.next.Before(now) {
		c.next = now
	}
	at := c.next
	c.next = c.next.Add(c.Interval)
	c.mu.Unlock()
	if d := time.Until(at); d > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
		}
	}
	return nil
}

func (c *Client) get(ctx context.Context, path string, query url.Values, out any) error {
	if c.APIKey == "" {
		return fmt.Errorf("tmdb api key not configured")
	}
	base := strings.TrimSuffix(c.BaseURL, "/")
	if base == "" {
		base = "https://api.themoviedb.org/3"
	}
	if query == nil {
		query = url.Values{}
	}
	// A v4 Read Access Token (JWT) authenticates via Bearer header,
	// a v3 key via query param (Tesee parity: settings may hold
	// either form).
	bearer := strings.HasPrefix(c.APIKey, "eyJ") || strings.Count(c.APIKey, ".") >= 2
	if !bearer {
		query.Set("api_key", c.APIKey)
	}
	if c.Language != "" {
		query.Set("language", c.Language)
	}
	u := base + path + "?" + query.Encode()

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if err := c.wait(ctx); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return sanitizeErr(err, c.APIKey)
		}
		req.Header.Set("Accept", "application/json")
		if bearer {
			req.Header.Set("Authorization", "Bearer "+c.APIKey)
		}
		client := c.HTTP
		if client == nil {
			client = sharedHTTPClient
		}
		resp, err := client.Do(req)
		if err != nil {
			// *url.Error embeds the full URL incl. api_key; never
			// let it escape (callers log err verbatim).
			lastErr = sanitizeErr(err, c.APIKey)
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusOK:
			return json.Unmarshal(body, out)
		case resp.StatusCode == http.StatusTooManyRequests:
			wait := 2 * time.Second
			if ra := resp.Header.Get("Retry-After"); ra != "" {
				if secs, err := strconv.Atoi(ra); err == nil && secs <= 30 {
					wait = time.Duration(secs) * time.Second
				}
			}
			lastErr = fmt.Errorf("tmdb rate limited (429)")
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		case resp.StatusCode >= 500:
			lastErr = fmt.Errorf("tmdb server error %d", resp.StatusCode)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt+1) * time.Second):
			}
		case resp.StatusCode == http.StatusNotFound:
			return ErrNotFound
		default:
			// Other 4xx (bad key, ...): no retry, no key in message.
			return fmt.Errorf("tmdb request failed: status %d", resp.StatusCode)
		}
	}
	return lastErr
}

// Meta is the normalized metadata we persist.
type Meta struct {
	TmdbID       int64
	Title        string
	OriginalName string
	Overview     string
	Year         int
	Rating       float64
	Genres       []string
	PosterPath   string
	BackdropPath string
	RuntimeMin   int
	// CollectionID/Name come from belongs_to_collection (movies
	// only; 0/"" when the movie belongs to no TMDB collection).
	CollectionID   int64
	CollectionName string
	// Status / totals come from TV details (empty/0 for movies):
	// Status is TMDB's series status (Ended, Returning Series,
	// Canceled, In Production, Planned, Pilot).
	Status        string
	TotalEpisodes int
	TotalSeasons  int
	// Seasons carries per-season name/overview/poster/episode
	// count for TV details (empty for movies).
	Seasons []SeasonMeta
}

// SeasonMeta is one season entry from a TV detail response.
type SeasonMeta struct {
	SeasonNumber int
	Name         string
	Overview     string
	PosterPath   string
	EpisodeCount int
	AirDate      string
}

type SearchResult struct {
	ID            int64    `json:"id"`
	Title         string   `json:"title"`
	Name          string   `json:"name"`
	OriginalTitle string   `json:"original_title"`
	OriginalName  string   `json:"original_name"`
	ReleaseDate   string   `json:"release_date"`
	FirstAirDate  string   `json:"first_air_date"`
	VoteAverage   float64  `json:"vote_average"`
	VoteCount     int      `json:"vote_count"`
	Adult         bool     `json:"adult"`
	Popularity    float64  `json:"popularity"`
	GenreIDs      []int    `json:"genre_ids"`
	OriginCountry []string `json:"origin_country"`
	PosterPath    string   `json:"poster_path"`
	Overview      string   `json:"overview"`
}

// TitleText is the movie title or series name, whichever is set.
func (r SearchResult) TitleText() string {
	if r.Title != "" {
		return r.Title
	}
	return r.Name
}

// OriginalText is the original-language title/name.
func (r SearchResult) OriginalText() string {
	if r.OriginalTitle != "" {
		return r.OriginalTitle
	}
	return r.OriginalName
}

// Year is the release/first-air year (0 when unknown).
func (r SearchResult) Year() int {
	d := r.ReleaseDate
	if d == "" {
		d = r.FirstAirDate
	}
	if len(d) >= 4 {
		y, _ := strconv.Atoi(d[:4])
		return y
	}
	return 0
}

// Candidate is one search/detail result in the shape the
// archive recognizer scores (Tesee TMDBMatch parity: genre ids and
// origin countries drive category rules, popularity breaks ties).
type Candidate struct {
	ID            int64
	Title         string
	OriginalTitle string
	Year          int
	MediaType     string // "tv" | "movie"
	GenreIDs      []int
	OriginCountry []string
	Popularity    float64
	Rating        float64
	// PosterPath/Overview feed the post-archive rich notification
	// without a second TMDB round trip.
	PosterPath string
	Overview   string
}

// SearchCandidates is Search with exported results.
func (c *Client) SearchCandidates(ctx context.Context, mediaType, title string, year int) ([]Candidate, error) {
	results, err := c.Search(ctx, mediaType, title, year)
	if err != nil {
		return nil, err
	}
	out := make([]Candidate, 0, len(results))
	for _, r := range results {
		out = append(out, Candidate{
			ID: r.ID, Title: r.TitleText(), OriginalTitle: r.OriginalText(),
			Year: r.Year(), MediaType: mediaType, GenreIDs: r.GenreIDs,
			OriginCountry: r.OriginCountry, Popularity: r.Popularity,
			Rating: r.VoteAverage, PosterPath: r.PosterPath,
			Overview: r.Overview,
		})
	}
	return out, nil
}

// CandidateDetails fetches one title by id as a Candidate
// (genre ids from the detail payload; movie origin falls back to
// production_countries, as in Tesee).
func (c *Client) CandidateDetails(ctx context.Context, mediaType string, id int64) (*Candidate, error) {
	var raw struct {
		ID            int64    `json:"id"`
		Title         string   `json:"title"`
		Name          string   `json:"name"`
		OriginalTitle string   `json:"original_title"`
		OriginalName  string   `json:"original_name"`
		ReleaseDate   string   `json:"release_date"`
		FirstAirDate  string   `json:"first_air_date"`
		VoteAverage   float64  `json:"vote_average"`
		Popularity    float64  `json:"popularity"`
		OriginCountry []string `json:"origin_country"`
		PosterPath    string   `json:"poster_path"`
		Overview      string   `json:"overview"`
		Genres        []struct {
			ID int `json:"id"`
		} `json:"genres"`
		ProductionCountries []struct {
			ISO string `json:"iso_3166_1"`
		} `json:"production_countries"`
	}
	if err := c.get(ctx, fmt.Sprintf("/%s/%d", mediaType, id), nil, &raw); err != nil {
		return nil, err
	}
	if raw.ID == 0 {
		return nil, fmt.Errorf("tmdb %s/%d: empty detail", mediaType, id)
	}
	cand := &Candidate{
		ID: raw.ID, MediaType: mediaType, Popularity: raw.Popularity,
		Rating: raw.VoteAverage, OriginCountry: raw.OriginCountry,
		PosterPath: raw.PosterPath, Overview: raw.Overview,
	}
	cand.Title = raw.Title
	if cand.Title == "" {
		cand.Title = raw.Name
	}
	cand.OriginalTitle = raw.OriginalTitle
	if cand.OriginalTitle == "" {
		cand.OriginalTitle = raw.OriginalName
	}
	d := raw.ReleaseDate
	if d == "" {
		d = raw.FirstAirDate
	}
	if len(d) >= 4 {
		cand.Year, _ = strconv.Atoi(d[:4])
	}
	for _, g := range raw.Genres {
		if g.ID != 0 {
			cand.GenreIDs = append(cand.GenreIDs, g.ID)
		}
	}
	if len(cand.OriginCountry) == 0 {
		for _, pc := range raw.ProductionCountries {
			if pc.ISO != "" {
				cand.OriginCountry = append(cand.OriginCountry, pc.ISO)
			}
		}
	}
	return cand, nil
}

// Search finds candidates for a title. mediaType: movie|tv.
func (c *Client) Search(ctx context.Context, mediaType, title string, year int) ([]SearchResult, error) {
	q := url.Values{"query": {title}, "include_adult": {"false"}}
	// TV: never filter by first_air_date_year. Release names
	// carry the season's year (遮天 S01E194.2026 for a 2023
	// show), which filtered the real series out entirely;
	// scoring already weighs year distance. Movies keep the
	// year filter (release year is identity there).
	if year > 0 && mediaType == "movie" {
		q.Set("year", strconv.Itoa(year))
	}
	var out struct {
		Results []SearchResult `json:"results"`
	}
	err := c.get(ctx, "/search/"+mediaType, q, &out)
	if err == nil && len(out.Results) == 0 && mediaType == "movie" && year > 0 {
		// Filename year is not always the release year (festival
		// year, season year, mislabel): a year-filtered search
		// returning nothing must not end the scrape. Retry
		// unfiltered; Confidence still penalizes year mismatch.
		q.Del("year")
		err = c.get(ctx, "/search/"+mediaType, q, &out)
	}
	return out.Results, err
}

// List fetches one TMDB list endpoint (trending/discover) as
// search-shaped results. Path is caller-chosen ("/trending/tv/week",
// "/discover/tv"); query carries filters/sort/page.
func (c *Client) List(ctx context.Context, path string, query url.Values) ([]SearchResult, error) {
	var out struct {
		Results []SearchResult `json:"results"`
	}
	err := c.get(ctx, path, query, &out)
	return out.Results, err
}

// Details fetches full metadata by TMDB id.
func (c *Client) Details(ctx context.Context, mediaType string, id int64) (*Meta, error) {
	var raw struct {
		ID             int64   `json:"id"`
		Title          string  `json:"title"`
		Name           string  `json:"name"`
		OriginalTitle  string  `json:"original_title"`
		OriginalName   string  `json:"original_name"`
		Overview       string  `json:"overview"`
		ReleaseDate    string  `json:"release_date"`
		FirstAirDate   string  `json:"first_air_date"`
		VoteAverage    float64 `json:"vote_average"`
		PosterPath     string  `json:"poster_path"`
		BackdropPath   string  `json:"backdrop_path"`
		Runtime        int     `json:"runtime"`
		EpisodeRunTime []int   `json:"episode_run_time"`
		Status         string  `json:"status"`
		NumEpisodes    int     `json:"number_of_episodes"`
		NumSeasons     int     `json:"number_of_seasons"`
		Genres         []struct {
			Name string `json:"name"`
		} `json:"genres"`
		Seasons []struct {
			SeasonNumber int    `json:"season_number"`
			Name         string `json:"name"`
			Overview     string `json:"overview"`
			PosterPath   string `json:"poster_path"`
			EpisodeCount int    `json:"episode_count"`
			AirDate      string `json:"air_date"`
		} `json:"seasons"`
		BelongsToCollection *struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"belongs_to_collection"`
	}
	if err := c.get(ctx, fmt.Sprintf("/%s/%d", mediaType, id), nil, &raw); err != nil {
		return nil, err
	}
	m := &Meta{
		TmdbID: raw.ID, Overview: raw.Overview, Rating: raw.VoteAverage,
		PosterPath: raw.PosterPath, BackdropPath: raw.BackdropPath,
		RuntimeMin: raw.Runtime, Status: raw.Status,
		TotalEpisodes: raw.NumEpisodes, TotalSeasons: raw.NumSeasons,
	}
	m.Title = raw.Title
	if m.Title == "" {
		m.Title = raw.Name
	}
	m.OriginalName = raw.OriginalTitle
	if m.OriginalName == "" {
		m.OriginalName = raw.OriginalName
	}
	d := raw.ReleaseDate
	if d == "" {
		d = raw.FirstAirDate
	}
	if len(d) >= 4 {
		m.Year, _ = strconv.Atoi(d[:4])
	}
	if m.RuntimeMin == 0 && len(raw.EpisodeRunTime) > 0 {
		m.RuntimeMin = raw.EpisodeRunTime[0]
	}
	for _, g := range raw.Genres {
		m.Genres = append(m.Genres, g.Name)
	}
	for _, sn := range raw.Seasons {
		m.Seasons = append(m.Seasons, SeasonMeta{
			SeasonNumber: sn.SeasonNumber, Name: sn.Name,
			Overview: sn.Overview, PosterPath: sn.PosterPath,
			EpisodeCount: sn.EpisodeCount, AirDate: sn.AirDate,
		})
	}
	if raw.BelongsToCollection != nil {
		m.CollectionID = raw.BelongsToCollection.ID
		m.CollectionName = raw.BelongsToCollection.Name
	}
	return m, nil
}

// Confidence scores a search candidate against the parsed filename.
// Exact title + year ≈ 0.95; title only ≈ 0.75; fuzzy lower.
// {tmdb-…} hints are 1.0 and handled by the caller.
func Confidence(parsedTitle string, parsedYear int, r SearchResult) float64 {
	norm := func(s string) string {
		return strings.ToLower(strings.Join(strings.Fields(
			strings.NewReplacer(".", " ", "_", " ", "-", " ", ":", " ",
				"：", " ").Replace(s)), " "))
	}
	want := norm(parsedTitle)
	candTitle, candOriginal := norm(r.TitleText()), norm(r.OriginalText())
	score := 0.0
	switch {
	case want != "" && (candTitle == want || candOriginal == want):
		score = 0.8
	// Empty candidate title: strings.Contains(want, "") is
	// always true and used to score a title-less result 0.55,
	// above the 0.5 apply threshold.
	case want != "" && candTitle != "" &&
		(strings.Contains(candTitle, want) || strings.Contains(want, candTitle)):
		score = 0.55
	default:
		score = 0.3
	}
	if parsedYear > 0 && r.Year() > 0 {
		switch {
		case r.Year() == parsedYear:
			score += 0.15
		case abs(r.Year()-parsedYear) == 1:
			score += 0.05
		default:
			score -= 0.25 // year mismatch is a hard smell (sequels/remakes)
		}
	}
	if score > 0.98 {
		score = 0.98
	}
	if score < 0 {
		score = 0
	}
	return score
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// SettingsGetter is the settings subset FromSettings needs
// (*store.Settings satisfies it).
type SettingsGetter interface {
	Get(ctx context.Context, key, def string) (string, error)
}

// FromSettings returns the shared rate-limited client for the
// current settings (tmdb_api_key / tmdb_base_url / tmdb_language /
// tmdb_rate_ms), or nil when no key is configured. The client is
// cached process-wide keyed by a fingerprint of those settings:
// building a fresh client per scrape/recognize call reset the
// rate limiter's next-slot, so concurrent callers each got their
// own 250ms budget and burst past the configured rate. A settings
// change yields a new fingerprint and a fresh client; the cache
// holds at most a few fingerprints.
func FromSettings(ctx context.Context, settings SettingsGetter) *Client {
	key, _ := settings.Get(ctx, "tmdb_api_key", "")
	if strings.TrimSpace(key) == "" {
		return nil
	}
	base, _ := settings.Get(ctx, "tmdb_base_url", "https://api.themoviedb.org/3")
	lang, _ := settings.Get(ctx, "tmdb_language", "zh-CN")
	rateMs := 250
	if v, _ := settings.Get(ctx, "tmdb_rate_ms", ""); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 10000 {
			rateMs = n
		}
	}
	sum := sha256.Sum256([]byte(key + "\x00" + base + "\x00" + lang +
		"\x00" + strconv.Itoa(rateMs)))
	fp := hex.EncodeToString(sum[:])
	sharedClientsMu.Lock()
	defer sharedClientsMu.Unlock()
	if c, ok := sharedClients[fp]; ok {
		return c
	}
	c := &Client{
		BaseURL: base, APIKey: key, Language: lang,
		Interval: time.Duration(rateMs) * time.Millisecond,
	}
	if len(sharedClients) >= 4 {
		sharedClients = map[string]*Client{}
	}
	sharedClients[fp] = c
	return c
}

var (
	sharedClientsMu sync.Mutex
	sharedClients   = map[string]*Client{}
)
