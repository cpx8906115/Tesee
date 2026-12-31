// Package tmdb is the shared TMDB v3 client (search, details,
// candidates, match Confidence) used by Tesea and Teseo. Extracted
// 2026-12-15 (stage 2) from the two repos' mediaserver/tmdb.go,
// which differed only in that Teseo's Details also parses
// belongs_to_collection; that superset is kept here and Tesea's
// applyMeta persists the collection fields (schema v21 columns
// tmdb_collection_*), same as manual scraping. The
// Service-coupled scrape/apply tail stays in each repo.
package tmdb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cpx8906115/Tesee/core/httpx"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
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

var sharedHTTPClient = httpx.NewClient(20 * time.Second)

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
	Tagline      string
	Year         int
	Rating       float64
	Genres       []string
	// OriginCountry is the ISO 3166-1 origin list (TV
	// origin_country; movies fall back to production_countries,
	// same口径 as CandidateDetails). Empty when TMDB has none.
	OriginCountry []string
	PosterPath    string
	BackdropPath  string
	RuntimeMin    int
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
	// NextEpisodeAirDate / NextEpisodeSeason / NextEpisodeNumber
	// come from next_episode_to_air (TV details; ""/0 when TMDB
	// has none — ended shows and many domestic entries).
	NextEpisodeAirDate string
	NextEpisodeSeason  int
	NextEpisodeNumber  int
	// Credits is populated only by DetailsWithCredits (nil from
	// plain Details): cast first (billing order), then the
	// crew kinds the library stores.
	Credits []Credit
}

// normalizeCountries upper-cases, trims, drops non-2-letter
// entries and de-duplicates ISO country codes.
func normalizeCountries(in []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, c := range in {
		c = strings.ToUpper(strings.TrimSpace(c))
		if len(c) != 2 || seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}

// Credit is one cast/crew entry normalized to the library's
// people shape: Kind is Actor/Director/Writer/Creator/Producer,
// Role is the character name for actors ("" for crew),
// ProfilePath is the TMDB-relative headshot ("" when TMDB has
// none — common for minor domestic cast).
type Credit struct {
	TmdbID      int64
	Name        string
	Role        string
	Kind        string
	ProfilePath string
	Order       int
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
	// RuntimeMin is detail-only (movie runtime / TV episode
	// runtime); search results leave it 0. The archive
	// recognizer uses it for the duration/size veto.
	RuntimeMin int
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
		Runtime        int   `json:"runtime"`
		EpisodeRunTime []int `json:"episode_run_time"`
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
	cand.RuntimeMin = raw.Runtime
	if cand.RuntimeMin == 0 && len(raw.EpisodeRunTime) > 0 {
		cand.RuntimeMin = raw.EpisodeRunTime[0]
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
	results, _, _, err := c.ListPage(ctx, path, query)
	return results, err
}

// ListPage is List plus TMDB pagination totals (discover 榜单
// 加载更多 needs total_results to know when to stop).
func (c *Client) ListPage(ctx context.Context, path string, query url.Values) ([]SearchResult, int, int, error) {
	var out struct {
		Results      []SearchResult `json:"results"`
		TotalPages   int            `json:"total_pages"`
		TotalResults int            `json:"total_results"`
	}
	err := c.get(ctx, path, query, &out)
	return out.Results, out.TotalPages, out.TotalResults, err
}

// Details fetches full metadata by TMDB id.
func (c *Client) Details(ctx context.Context, mediaType string, id int64) (*Meta, error) {
	return c.details(ctx, mediaType, id, false)
}

// DetailsWithCredits is Details plus the cast/crew in the same
// request (append_to_response): credits for movies,
// aggregate_credits for TV (plain TV credits only carry the
// latest season's cast). One rate-limiter slot per title.
func (c *Client) DetailsWithCredits(ctx context.Context, mediaType string, id int64) (*Meta, error) {
	return c.details(ctx, mediaType, id, true)
}

func (c *Client) details(ctx context.Context, mediaType string, id int64, withCredits bool) (*Meta, error) {
	var raw struct {
		ID             int64   `json:"id"`
		Title          string  `json:"title"`
		Name           string  `json:"name"`
		OriginalTitle  string  `json:"original_title"`
		OriginalName   string  `json:"original_name"`
		Overview       string  `json:"overview"`
		Tagline        string  `json:"tagline"`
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
		OriginCountry       []string `json:"origin_country"`
		ProductionCountries []struct {
			ISO string `json:"iso_3166_1"`
		} `json:"production_countries"`
		Seasons []struct {
			SeasonNumber int    `json:"season_number"`
			Name         string `json:"name"`
			Overview     string `json:"overview"`
			PosterPath   string `json:"poster_path"`
			EpisodeCount int    `json:"episode_count"`
			AirDate      string `json:"air_date"`
		} `json:"seasons"`
		NextEpisodeToAir *struct {
			AirDate       string `json:"air_date"`
			SeasonNumber  int    `json:"season_number"`
			EpisodeNumber int    `json:"episode_number"`
		} `json:"next_episode_to_air"`
		BelongsToCollection *struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"belongs_to_collection"`
		CreatedBy []struct {
			ID          int64  `json:"id"`
			Name        string `json:"name"`
			ProfilePath string `json:"profile_path"`
		} `json:"created_by"`
		Credits          *rawCredits `json:"credits"`
		AggregateCredits *rawCredits `json:"aggregate_credits"`
	}
	var query url.Values
	if withCredits {
		appendTo := "credits"
		if mediaType == "tv" {
			appendTo = "aggregate_credits"
		}
		query = url.Values{"append_to_response": {appendTo}}
	}
	if err := c.get(ctx, fmt.Sprintf("/%s/%d", mediaType, id), query, &raw); err != nil {
		return nil, err
	}
	m := &Meta{
		TmdbID: raw.ID, Overview: raw.Overview, Tagline: raw.Tagline, Rating: raw.VoteAverage,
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
	m.OriginCountry = normalizeCountries(raw.OriginCountry)
	if len(m.OriginCountry) == 0 {
		var pcs []string
		for _, pc := range raw.ProductionCountries {
			pcs = append(pcs, pc.ISO)
		}
		m.OriginCountry = normalizeCountries(pcs)
	}
	for _, sn := range raw.Seasons {
		m.Seasons = append(m.Seasons, SeasonMeta{
			SeasonNumber: sn.SeasonNumber, Name: sn.Name,
			Overview: sn.Overview, PosterPath: sn.PosterPath,
			EpisodeCount: sn.EpisodeCount, AirDate: sn.AirDate,
		})
	}
	if raw.NextEpisodeToAir != nil {
		m.NextEpisodeAirDate = raw.NextEpisodeToAir.AirDate
		m.NextEpisodeSeason = raw.NextEpisodeToAir.SeasonNumber
		m.NextEpisodeNumber = raw.NextEpisodeToAir.EpisodeNumber
	}
	if raw.BelongsToCollection != nil {
		m.CollectionID = raw.BelongsToCollection.ID
		m.CollectionName = raw.BelongsToCollection.Name
	}
	if withCredits {
		credits := raw.Credits
		if credits == nil {
			credits = raw.AggregateCredits
		}
		m.Credits = normalizeCredits(credits)
		// created_by can repeat a Creator already present in
		// crew (or list one person twice); appending blindly
		// produced duplicate person+kind+role credits that
		// broke the item_people upsert downstream.
		seenCreator := map[int64]bool{}
		for _, cr := range m.Credits {
			if cr.Kind == "Creator" {
				seenCreator[cr.TmdbID] = true
			}
		}
		for _, cb := range raw.CreatedBy {
			if cb.ID > 0 && cb.Name != "" && !seenCreator[cb.ID] {
				seenCreator[cb.ID] = true
				m.Credits = append(m.Credits, Credit{
					TmdbID: cb.ID, Name: cb.Name, Kind: "Creator",
					ProfilePath: cb.ProfilePath, Order: len(m.Credits),
				})
			}
		}
	}
	return m, nil
}

// rawCredits covers both credits shapes: movie/TV credits carry
// character/job directly; aggregate_credits nests them under
// roles[]/jobs[].
type rawCredits struct {
	Cast []struct {
		ID          int64  `json:"id"`
		Name        string `json:"name"`
		Character   string `json:"character"`
		Order       int    `json:"order"`
		ProfilePath string `json:"profile_path"`
		Roles       []struct {
			Character string `json:"character"`
		} `json:"roles"`
	} `json:"cast"`
	Crew []struct {
		ID          int64  `json:"id"`
		Name        string `json:"name"`
		Job         string `json:"job"`
		ProfilePath string `json:"profile_path"`
		Jobs        []struct {
			Job string `json:"job"`
		} `json:"jobs"`
	} `json:"crew"`
}

const (
	maxCastCredits = 60
	maxCrewCredits = 30
)

// crewKind maps a TMDB job to the stored people kind; "" drops
// the entry (the library only ever stored these kinds).
func crewKind(job string) string {
	switch job {
	case "Director":
		return "Director"
	case "Writer", "Screenplay", "Story", "Novel", "Comic Book", "Characters":
		return "Writer"
	case "Producer", "Executive Producer", "Co-Producer":
		return "Producer"
	case "Creator":
		return "Creator"
	}
	return ""
}

// normalizeCredits flattens raw credits: cast in billing order
// (capped), then mapped crew (capped), deduped by person+kind
// keeping the first (highest-billed) entry. Order is resequenced
// 0..n-1 for item_people.sort_order.
func normalizeCredits(raw *rawCredits) []Credit {
	if raw == nil {
		return nil
	}
	var out []Credit
	seen := map[string]bool{}
	add := func(c Credit) bool {
		if c.TmdbID <= 0 || c.Name == "" {
			return false
		}
		key := fmt.Sprintf("%d/%s", c.TmdbID, c.Kind)
		if seen[key] {
			return false
		}
		seen[key] = true
		c.Order = len(out)
		out = append(out, c)
		return true
	}
	cast := 0
	for _, p := range raw.Cast {
		if cast >= maxCastCredits {
			break
		}
		role := p.Character
		if role == "" && len(p.Roles) > 0 {
			role = p.Roles[0].Character
		}
		if add(Credit{TmdbID: p.ID, Name: p.Name, Role: role,
			Kind: "Actor", ProfilePath: p.ProfilePath}) {
			cast++
		}
	}
	crew := 0
	for _, p := range raw.Crew {
		if crew >= maxCrewCredits {
			break
		}
		jobs := []string{p.Job}
		for _, j := range p.Jobs {
			jobs = append(jobs, j.Job)
		}
		for _, job := range jobs {
			kind := crewKind(job)
			if kind == "" {
				continue
			}
			if add(Credit{TmdbID: p.ID, Name: p.Name, Kind: kind,
				ProfilePath: p.ProfilePath}) {
				crew++
			}
			break // one kind per person, first mapped job wins
		}
	}
	return out
}

// EpisodeMeta is one episode entry from a TV season response.
// RuntimeMin is the per-episode runtime TMDB carries on the
// season endpoint (0 when TMDB has none — common for 国漫,
// whose series detail often has an empty episode_run_time too,
// but the season payload frequently still knows each episode).
type EpisodeMeta struct {
	SeasonNumber  int
	EpisodeNumber int
	RuntimeMin    int
	Name          string
	// AirDate is the per-episode air_date (YYYY-MM-DD, "" when
	// TMDB has none) — the subscription calendar's real air
	// events, cached in tmdb_episode_airdates (schema v55).
	AirDate string
}

// SeasonEpisodes fetches /tv/{id}/season/{n}: the episode list
// with per-episode runtimes. ErrNotFound when TMDB has no such
// season (numbering mismatch / specials), which callers treat
// as "checked, no data" rather than a transient failure.
func (c *Client) SeasonEpisodes(ctx context.Context, tvID int64, season int) ([]EpisodeMeta, error) {
	var raw struct {
		SeasonNumber int `json:"season_number"`
		Episodes     []struct {
			SeasonNumber  int    `json:"season_number"`
			EpisodeNumber int    `json:"episode_number"`
			Runtime       int    `json:"runtime"`
			Name          string `json:"name"`
			AirDate       string `json:"air_date"`
		} `json:"episodes"`
	}
	if err := c.get(ctx, fmt.Sprintf("/tv/%d/season/%d", tvID, season), nil, &raw); err != nil {
		return nil, err
	}
	out := make([]EpisodeMeta, 0, len(raw.Episodes))
	for _, ep := range raw.Episodes {
		sn := ep.SeasonNumber
		if sn == 0 && season != 0 {
			sn = season
		}
		out = append(out, EpisodeMeta{
			SeasonNumber: sn, EpisodeNumber: ep.EpisodeNumber,
			RuntimeMin: ep.Runtime, Name: ep.Name,
			AirDate: strings.TrimSpace(ep.AirDate),
		})
	}
	return out, nil
}

// AlternativeTitles fetches /{tv|movie}/{id}/alternative_titles:
// the work's other names (English/original/regional spellings),
// for alias matching where a post or release carries a
// non-Chinese title. TV answers under "results", movies under
// "titles"; both are read. Deduped, order preserved, capped.
func (c *Client) AlternativeTitles(ctx context.Context, mediaType string, id int64) ([]string, error) {
	if mediaType != "tv" && mediaType != "movie" {
		return nil, fmt.Errorf("tmdb alternative titles: bad media type %q", mediaType)
	}
	var raw struct {
		Results []struct {
			Title string `json:"title"`
		} `json:"results"`
		Titles []struct {
			Title string `json:"title"`
		} `json:"titles"`
	}
	if err := c.get(ctx, fmt.Sprintf("/%s/%d/alternative_titles", mediaType, id), nil, &raw); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	add := func(t string) {
		t = strings.TrimSpace(t)
		if t == "" || seen[strings.ToLower(t)] {
			return
		}
		seen[strings.ToLower(t)] = true
		out = append(out, t)
	}
	for _, r := range raw.Results {
		add(r.Title)
	}
	for _, r := range raw.Titles {
		add(r.Title)
	}
	if len(out) > 30 {
		out = out[:30]
	}
	return out, nil
}

// normalizeTitle folds a title to its identity characters:
// lower-cased letters/digits only, so spacing and punctuation
// ("Rambo: III" vs "Rambo III", "第一滴血 3" vs "第一滴血3")
// never decide a match.
func normalizeTitle(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// titleMatch classifies want against one candidate title:
// exact, or substring with the length ratio (shorter/longer, in
// runes) that says how much of the longer title the shorter one
// actually accounts for. Empty titles match nothing —
// strings.Contains(want, "") is always true and used to score a
// title-less result above the apply threshold.
func titleMatch(want, cand string) (exact bool, substringRatio float64) {
	if want == "" || cand == "" {
		return false, 0
	}
	if want == cand {
		return true, 1
	}
	if strings.Contains(cand, want) || strings.Contains(want, cand) {
		short, long := len([]rune(want)), len([]rune(cand))
		if short > long {
			short, long = long, short
		}
		return false, float64(short) / float64(long)
	}
	return false, 0
}

// TitleSimilarity is a 0..1 title-similarity estimate for
// sanity checks (not match scoring): 1 for identical normalized
// titles, the length ratio for containment, otherwise the Dice
// coefficient over rune bigrams. Alias titles that share no
// wording score near 0, which is why callers must combine it
// with a second signal (e.g. a year clash) before acting.
func TitleSimilarity(a, b string) float64 {
	na, nb := normalizeTitle(a), normalizeTitle(b)
	if na == "" || nb == "" {
		return 0
	}
	if exact, ratio := titleMatch(na, nb); exact || ratio > 0 {
		return ratio
	}
	bigrams := func(s string) map[string]int {
		r := []rune(s)
		out := map[string]int{}
		for i := 0; i+1 < len(r); i++ {
			out[string(r[i:i+2])]++
		}
		return out
	}
	ba, bb := bigrams(na), bigrams(nb)
	if len(ba) == 0 || len(bb) == 0 {
		return 0 // single-rune titles that differ share nothing
	}
	shared, total := 0, 0
	for g, n := range ba {
		total += n
		if m := bb[g]; m < n {
			shared += m
		} else {
			shared += n
		}
	}
	for _, n := range bb {
		total += n
	}
	return 2 * float64(shared) / float64(total)
}

// Confidence scores a search candidate against the parsed
// filename, with movie year semantics (see ConfidenceFor).
// Exact title + year ≈ 0.95. {tmdb-…} hints are 1.0 and handled
// by the caller. The scrape apply threshold is 0.5.
func Confidence(parsedTitle string, parsedYear int, r SearchResult) float64 {
	return ConfidenceFor("movie", -1, parsedTitle, parsedYear, r)
}

// ConfidenceFor is Confidence with the media type (and, for TV,
// the season the parsed name belongs to: -1 unknown, 0 specials)
// known, because the parsed year means different things:
//
//   - Movie: the year is identity. An exact title more than a
//     year off is a sequel/remake until a human says otherwise,
//     so it is pressed below the 0.5 apply threshold (0.45)
//     instead of the old 0.55 that auto-applied.
//   - TV: the parsed year is often the season's year, not the
//     first-air year （遮天 S01E194.2026 for a 2023 show), so a
//     >1 gap only dents the score — an exact title still
//     applies, and same-name remakes are left to the caller's
//     best-vs-runner-up ambiguity check. A known season ≥2 (or
//     specials) makes the season-year reading explicit and the
//     dent smaller still.
//
// Substring title matches score by length ratio instead of a
// flat 0.55: a short title contained in a much longer one
// （金关 in 金关大冒险传奇） is weak evidence and stays below
// threshold even when the year agrees, while a near-complete
// containment （流浪地球 in 流浪地球2) still passes on title
// alone — with the movie year rule above catching the sequel
// case whenever a year is known.
func ConfidenceFor(mediaType string, season int, parsedTitle string, parsedYear int, r SearchResult) float64 {
	want := normalizeTitle(parsedTitle)
	exact, ratio := titleMatch(want, normalizeTitle(r.TitleText()))
	if e2, r2 := titleMatch(want, normalizeTitle(r.OriginalText())); e2 || r2 > ratio {
		exact, ratio = e2, r2
	}
	score := 0.3
	lowRatioSubstring := false
	switch {
	case exact:
		score = 0.8
	case ratio > 0:
		score = 0.25 + 0.40*ratio
		lowRatioSubstring = ratio < 0.5
	}
	if parsedYear > 0 && r.Year() > 0 {
		switch diff := abs(r.Year() - parsedYear); {
		case diff == 0:
			score += 0.15
		case diff == 1:
			score += 0.05
		case mediaType == "tv" && (season == 0 || season >= 2):
			score -= 0.05 // season year, not first-air year
		case mediaType == "tv":
			score -= 0.15
		default:
			score -= 0.35 // movie year mismatch: below threshold
		}
	}
	if lowRatioSubstring && score > 0.49 {
		// A same-year bonus must not lift a short-in-long
		// containment over the apply threshold.
		score = 0.49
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
