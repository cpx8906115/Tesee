package mediaserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/cpx8906115/Tesee/core/loginlimit"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/logx"
	"github.com/cpx8906115/Tesee/internal/store"
)

// EmbyHandler serves the Emby-compatible subset SenPlayer/Infuse
// need: system info, authenticate, views, items, seasons/episodes,
// images, playback info, stream (Range/302), session progress.
// Mounted at both / and /emby (dual mount, like Tesee).
func (s *Service) EmbyHandler() http.Handler {
	mux := http.NewServeMux()
	s.registerEmby(mux, "")
	s.registerEmby(mux, "/emby")
	return mux
}

func (s *Service) registerEmby(mux *http.ServeMux, prefix string) {
	reg := func(method, path string, fn http.HandlerFunc) {
		mux.HandleFunc(method+" "+prefix+path, func(w http.ResponseWriter, r *http.Request) {
			// Item/badge JSON must never be cached by players
			// or proxies: a stale UnplayedItemCount reads as a
			// wrong badge long after the library changed.
			// Image/stream handlers set their own headers after.
			w.Header().Set("Cache-Control", "no-store")
			fn(w, r)
		})
	}
	reg("GET", "/System/Info/Public", s.embyInfoPublic)
	reg("GET", "/System/Info", s.embyAuth(s.embyInfo))
	reg("GET", "/System/Ping", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "Emby Server")
	})
	reg("POST", "/System/Ping", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "Emby Server")
	})
	reg("GET", "/System/Endpoint", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, 200, map[string]any{"IsLocal": true, "IsInNetwork": true})
	})
	reg("GET", "/Branding/Configuration", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, 200, map[string]any{"LoginDisclaimer": "", "CustomCss": ""})
	})
	reg("POST", "/Users/AuthenticateByName", s.embyAuthenticate)
	reg("GET", "/Auth/Keys", s.embyAuth(s.embyAuthKeys))
	reg("POST", "/Auth/Keys", s.embyAuth(s.embyCreateAuthKey))
	reg("DELETE", "/Auth/Keys/{key}", s.embyAuth(s.embyDeleteAuthKey))
	reg("GET", "/Users/Public", s.embyUsersPublic)
	reg("GET", "/Users", s.embyAuth(s.embyUsers))
	reg("GET", "/Users/Query", s.embyAuth(s.embyUsersQuery))
	reg("GET", "/Users/{userId}", s.embyAuth(s.embyUserDetail))
	reg("GET", "/Users/{userId}/Views", s.embyAuth(s.embyViews))
	reg("GET", "/Users/{userId}/Items", s.embyAuth(s.embyItems))
	reg("GET", "/Users/{userId}/Items/Resume", s.embyAuth(s.embyResume))
	reg("GET", "/Users/{userId}/Items/Latest", s.embyAuth(s.embyLatest))
	reg("GET", "/Users/{userId}/Items/{itemId}", s.embyAuth(s.embyItemDetail))
	reg("POST", "/Users/{userId}/PlayedItems/{itemId}", s.embyAuth(s.embyMarkPlayed(true)))
	reg("DELETE", "/Users/{userId}/PlayedItems/{itemId}", s.embyAuth(s.embyMarkPlayed(false)))
	reg("POST", "/Users/{userId}/FavoriteItems/{itemId}", s.embyAuth(s.embyMarkFavorite(true)))
	reg("DELETE", "/Users/{userId}/FavoriteItems/{itemId}", s.embyAuth(s.embyMarkFavorite(false)))
	reg("GET", "/Items", s.embyAuth(s.embyItems))
	reg("GET", "/Items/Counts", s.embyAuth(s.embyCounts))
	reg("GET", "/Items/{itemId}", s.embyAuth(s.embyItemDetail))
	reg("GET", "/Shows/NextUp", s.embyAuth(s.embyNextUp))
	reg("GET", "/Shows/{seriesId}/Seasons", s.embyAuth(s.embySeasons))
	reg("GET", "/Shows/{seriesId}/Episodes", s.embyAuth(s.embyEpisodes))
	reg("GET", "/Persons", s.embyAuth(s.embyPersons))
	reg("GET", "/Persons/{personId}", s.embyAuth(s.embyPersonDetail))
	reg("GET", "/Items/{itemId}/Images/{imageType}", s.embyAuth(s.embyImage))
	reg("GET", "/Items/{itemId}/Images/{imageType}/{index}", s.embyAuth(s.embyImage))
	reg("GET", "/Items/{itemId}/PlaybackInfo", s.embyAuth(s.embyPlaybackInfo))
	reg("POST", "/Items/{itemId}/PlaybackInfo", s.embyAuth(s.embyPlaybackInfo))
	// stream / stream.mkv / {sourceId}/stream[.ext] — Go mux
	// wildcards must own a whole segment, so one rest pattern.
	reg("GET", "/Videos/{itemId}/{rest...}", s.embyAuth(s.embyStream))
	reg("HEAD", "/Videos/{itemId}/{rest...}", s.embyAuth(s.embyStream))
	reg("POST", "/Sessions/Playing", s.embyAuth(s.embySessionPlaying("start")))
	reg("POST", "/Sessions/Playing/Progress", s.embyAuth(s.embySessionPlaying("progress")))
	reg("POST", "/Sessions/Playing/Stopped", s.embyAuth(s.embySessionPlaying("stopped")))
	reg("GET", "/Sessions", s.embyAuth(func(w http.ResponseWriter, r *http.Request, u *store.User) {
		httpx.WriteJSON(w, 200, []any{})
	}))
	reg("GET", "/Library/VirtualFolders", s.embyAuth(s.embyVirtualFolders))
	reg("GET", "/Library/MediaFolders", s.embyAuth(s.embyViews))
	reg("GET", "/DisplayPreferences/{id}", s.embyAuth(func(w http.ResponseWriter, r *http.Request, u *store.User) {
		httpx.WriteJSON(w, 200, map[string]any{
			"Id": r.PathValue("id"), "CustomPrefs": map[string]any{},
		})
	}))
}

var embyTokenRe = regexp.MustCompile(`Token="([^"]+)"`)

type embyHandlerFunc func(w http.ResponseWriter, r *http.Request, u *store.User)

// extractToken reads Emby auth from the places clients put it.
type embyCtxKey int

const (
	embyTokenKey embyCtxKey = iota
	embyQueryKey
)

// parsedQuery returns the request query parsed once per request.
// qget/extractToken previously called r.URL.Query() on every
// lookup (a dozen-plus full parses per Emby Items request).
// embyAuth seeds the context; other callers (admin API) fall
// back to a direct parse.
func parsedQuery(r *http.Request) url.Values {
	if q, ok := r.Context().Value(embyQueryKey).(url.Values); ok {
		return q
	}
	return r.URL.Query()
}

func extractToken(r *http.Request) string {
	if tok, ok := r.Context().Value(embyTokenKey).(string); ok {
		return tok
	}
	for _, h := range []string{"X-Emby-Token", "X-MediaBrowser-Token"} {
		if v := r.Header.Get(h); v != "" {
			return v
		}
	}
	for _, h := range []string{"Authorization",
		"X-Emby-Authorization", "X-MediaBrowser-Authorization"} {
		auth := r.Header.Get(h)
		if auth == "" {
			continue
		}
		if m := embyTokenRe.FindStringSubmatch(auth); m != nil {
			return m[1]
		}
		if strings.HasPrefix(auth, "Bearer ") {
			return strings.TrimPrefix(auth, "Bearer ")
		}
	}
	if v := parsedQuery(r).Get("api_key"); v != "" {
		return v
	}
	return parsedQuery(r).Get("ApiKey")
}

func (s *Service) embyAuth(fn embyHandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := extractToken(r)
		if token == "" {
			httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		u, err := s.store.TokenUser(r.Context(), token)
		if err != nil {
			httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		ctx := context.WithValue(r.Context(), embyTokenKey, token)
		ctx = context.WithValue(ctx, embyQueryKey, r.URL.Query())
		fn(w, r.WithContext(ctx), u)
	}
}

func (s *Service) serverName(r *http.Request) string {
	name, _ := s.settings.Get(r.Context(), "server_name", "Tesea")
	if name == "" {
		name = "Tesea"
	}
	return name
}

func (s *Service) embyInfoPublic(w http.ResponseWriter, r *http.Request) {
	version := s.Version
	if version == "" {
		version = "0.2.0-dev"
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"LocalAddress":           "http://" + r.Host,
		"ServerName":             s.serverName(r),
		"Version":                version,
		"ProductName":            "Tesea",
		"OperatingSystem":        "Linux",
		"Id":                     s.ServerID(r.Context()),
		"StartupWizardCompleted": true,
	})
}

func (s *Service) embyInfo(w http.ResponseWriter, r *http.Request, u *store.User) {
	version := s.Version
	if version == "" {
		version = "0.2.0-dev"
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"LocalAddress": "http://" + r.Host, "ServerName": s.serverName(r),
		"Version": version, "ProductName": "Tesea",
		"OperatingSystem": "Linux", "Id": s.ServerID(r.Context()),
		"StartupWizardCompleted": true, "HasPendingRestart": false,
		"HasUpdateAvailable": false, "SupportsLibraryMonitor": false,
		"CanSelfRestart": false, "CanLaunchWebBrowser": false,
		"HardwareAccelerationRequiresPremiere": false,
	})
}

func userDTO(u *store.User, serverID string) map[string]any {
	return map[string]any{
		"Name": u.Username, "ServerId": serverID,
		"Id":          strconv.FormatInt(u.ID, 10),
		"HasPassword": true, "HasConfiguredPassword": true,
		"HasConfiguredEasyPassword": false, "EnableAutoLogin": false,
		"LastLoginDate": embyTime(time.Now()),
		"Configuration": map[string]any{
			"PlayDefaultAudioTrack": true, "SubtitleLanguagePreference": "",
			"DisplayMissingEpisodes": false, "GroupedFolders": []any{},
			"SubtitleMode": "Default", "DisplayCollectionsView": false,
			"EnableLocalPassword": false, "OrderedViews": []any{},
			"LatestItemsExcludes": []any{}, "MyMediaExcludes": []any{},
			"HidePlayedInLatest": true, "RememberAudioSelections": true,
			"RememberSubtitleSelections": true, "EnableNextEpisodeAutoPlay": true,
		},
		"Policy": map[string]any{
			"IsAdministrator": u.IsAdmin, "IsHidden": false,
			"EnableCollectionManagement":     u.IsAdmin,
			"EnableSubtitleManagement":       u.IsAdmin,
			"EnableLyricManagement":          false,
			"IsDisabled":                     false,
			"EnableAllFolders":               true,
			"EnableMediaPlayback":            true,
			"EnableAudioPlaybackTranscoding": false,
			"EnableVideoPlaybackTranscoding": false,
			"EnablePlaybackRemuxing":         false,
			"EnableContentDownloading":       true,
			"EnableSyncTranscoding":          false,
			"EnableMediaConversion":          false,
			"EnableAllDevices":               true,
		},
	}
}

// loginLimiter returns the shared limiter, lazily creating a
// private one when main did not wire the web-login instance.
func (s *Service) loginLimiter() *loginlimit.Limiter {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	if s.LoginLimiter == nil {
		s.LoginLimiter = loginlimit.New()
	}
	return s.LoginLimiter
}

// embyAuthenticate is rate-limited with exactly the web-login
// 口径 (shared limiter instance: 10 failures per username+IP per
// 15min, success clears). Client retries with the correct
// password are unaffected; a client with a stale stored password
// retrying in a loop earns the same lock as web guessing and
// gets 429 + Retry-After instead of a bcrypt oracle. Empty
// username/password probes are rejected without counting (some
// clients probe the endpoint before prompting).
func (s *Service) embyAuthenticate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"Username"`
		Pw       string `json:"Pw"`
		Password string `json:"Password"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
	pw := body.Pw
	if pw == "" {
		pw = body.Password
	}
	username := strings.TrimSpace(body.Username)
	if username == "" || pw == "" {
		httpx.WriteJSON(w, http.StatusUnauthorized,
			map[string]string{"error": "invalid username or password"})
		return
	}
	limiter := s.loginLimiter()
	key := loginlimit.Key(username, r)
	if locked, retryAfter := limiter.Locked(key); locked {
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())+1))
		httpx.WriteJSON(w, http.StatusTooManyRequests,
			map[string]string{"error": "too many attempts, try later"})
		return
	}
	u, err := s.store.UserByName(r.Context(), username)
	if err != nil {
		// Spend comparable time to avoid user-enumeration timing
		// (same dummy hash as web login).
		_ = bcrypt.CompareHashAndPassword(
			[]byte("$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"),
			[]byte(pw))
		limiter.RecordFailure(key)
		httpx.WriteJSON(w, http.StatusUnauthorized,
			map[string]string{"error": "invalid username or password"})
		return
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(pw)) != nil {
		limiter.RecordFailure(key)
		httpx.WriteJSON(w, http.StatusUnauthorized,
			map[string]string{"error": "invalid username or password"})
		return
	}
	limiter.Clear(key)
	token, err := s.store.CreateSession(r.Context(), u.ID,
		30*24*time.Hour, r.UserAgent())
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	sid := s.ServerID(r.Context())
	httpx.WriteJSON(w, 200, map[string]any{
		"User": userDTO(u, sid), "AccessToken": token, "ServerId": sid,
	})
}

func (s *Service) embyUsersPublic(w http.ResponseWriter, r *http.Request) {
	// Single-admin start: expose no user list pre-auth beyond shape.
	httpx.WriteJSON(w, 200, []any{})
}

func (s *Service) embyUsers(w http.ResponseWriter, r *http.Request, u *store.User) {
	httpx.WriteJSON(w, 200, []any{userDTO(u, s.ServerID(r.Context()))})
}
func (s *Service) embyUsersQuery(w http.ResponseWriter, r *http.Request, u *store.User) {
	httpx.WriteJSON(w, 200, map[string]any{
		"Items":            []any{userDTO(u, s.ServerID(r.Context()))},
		"TotalRecordCount": 1,
	})
}
func (s *Service) embyUserDetail(w http.ResponseWriter, r *http.Request, u *store.User) {
	httpx.WriteJSON(w, 200, userDTO(u, s.ServerID(r.Context())))
}

func libraryViewID(id int64) string { return fmt.Sprintf("lib-%d", id) }
func parseLibraryViewID(v string) (int64, bool) {
	if strings.HasPrefix(v, "lib-") {
		n, err := strconv.ParseInt(strings.TrimPrefix(v, "lib-"), 10, 64)
		return n, err == nil
	}
	return 0, false
}

func (s *Service) embyViews(w http.ResponseWriter, r *http.Request, u *store.User) {
	libs, err := s.ListLibraries(r.Context())
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	sid := s.ServerID(r.Context())
	items := []any{}
	for _, lib := range libs {
		view := map[string]any{
			"Name": lib.Name, "ServerId": sid, "Id": libraryViewID(lib.ID),
			"Type": "CollectionFolder", "IsFolder": true,
			"CollectionType": lib.Type,
			"ChildCount":     lib.ItemCount,
			"ImageTags":      map[string]any{},
			"UserData":       emptyUserData(),
		}
		// Advertise the dynamic mosaic cover: without a tag
		// players never request the image and the library
		// card stays blank.
		if picks := s.libraryCoverPicks(r.Context(), lib.ID); len(picks) > 0 {
			tag := libraryCoverTag(lib.ID, picks)
			view["ImageTags"] = map[string]any{
				"Primary": tag, "Thumb": tag}
			view["BackdropImageTags"] = []string{tag}
			view["PrimaryImageAspectRatio"] = 16.0 / 9.0
		}
		items = append(items, view)
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"Items": items, "TotalRecordCount": len(items), "StartIndex": 0,
	})
}

func (s *Service) embyVirtualFolders(w http.ResponseWriter, r *http.Request, u *store.User) {
	libs, _ := s.ListLibraries(r.Context())
	out := []any{}
	for _, lib := range libs {
		locations := []string{}
		if u != nil && u.IsAdmin {
			// Real filesystem paths are admin-only; other
			// users get the folder without its locations.
			for _, root := range lib.Roots {
				locations = append(locations, root.Path)
			}
		}
		out = append(out, map[string]any{
			"Name": lib.Name, "Locations": locations,
			"CollectionType": lib.Type, "ItemId": libraryViewID(lib.ID),
		})
	}
	httpx.WriteJSON(w, 200, out)
}

func emptyUserData() map[string]any {
	return map[string]any{
		"PlaybackPositionTicks": 0, "PlayCount": 0,
		"IsFavorite": false, "Played": false, "PlayedPercentage": 0,
	}
}

func embyTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.0000000Z")
}

var embyTypeNames = map[string]string{
	ItemMovie: "Movie", ItemSeries: "Series", ItemSeason: "Season",
	ItemEpisode: "Episode", ItemVideo: "Video", ItemFolder: "Folder",
}
var embyTypeReverse = map[string]string{
	"Movie": ItemMovie, "Series": ItemSeries, "Season": ItemSeason,
	"Episode": ItemEpisode, "Video": ItemVideo, "Folder": ItemFolder,
}

// Clients send IncludeItemTypes in varying case (episode/Episode).
var embyTypeReverseLower = func() map[string]string {
	out := map[string]string{}
	for k, v := range embyTypeReverse {
		out[strings.ToLower(k)] = v
	}
	return out
}()

func (s *Service) itemDTO(r *http.Request, it *Item, sid string) map[string]any {
	dto := map[string]any{
		"Name": it.Name, "ServerId": sid,
		"Id":   strconv.FormatInt(it.ID, 10),
		"Type": embyTypeNames[it.Type], "IsFolder": it.IsFolder(),
		"DateCreated":      embyTime(it.AddedAt),
		"DateLastModified": embyTime(it.UpdatedAt),
		"UserData":         userDataDTO(it),
		"ImageTags":        map[string]any{},
	}
	if it.ParentID > 0 {
		dto["ParentId"] = strconv.FormatInt(it.ParentID, 10)
	} else {
		dto["ParentId"] = libraryViewID(it.LibraryID)
	}
	if it.Overview != "" {
		dto["Overview"] = it.Overview
	}
	if it.Year > 0 {
		dto["ProductionYear"] = it.Year
	}
	if it.CommunityRating > 0 {
		dto["CommunityRating"] = it.CommunityRating
	}
	if it.RuntimeTicks > 0 {
		dto["RunTimeTicks"] = it.RuntimeTicks
	}
	if len(it.Genres) > 0 {
		dto["Genres"] = it.Genres
	}
	if it.TmdbID > 0 {
		dto["ProviderIds"] = map[string]any{
			"Tmdb": strconv.FormatInt(it.TmdbID, 10),
		}
	}
	// Thumb drives landscape cards (continue watching): without
	// it players show a blank tile even when art exists. Episode
	// art is inherited from the series in the item query
	// (artFallback), so resume rows carry tags too.
	tags := map[string]any{}
	if it.PosterPath != "" {
		tags["Primary"] = imageTag(it.PosterPath, it.UpdatedAt)
	}
	if thumb := it.BackdropPath; thumb != "" {
		tags["Thumb"] = imageTag(thumb, it.UpdatedAt)
	} else if it.PosterPath != "" {
		tags["Thumb"] = imageTag(it.PosterPath, it.UpdatedAt)
	}
	if len(tags) > 0 {
		dto["ImageTags"] = tags
		if it.Type == ItemEpisode || it.Type == ItemVideo {
			dto["PrimaryImageAspectRatio"] = 16.0 / 9.0
		} else {
			dto["PrimaryImageAspectRatio"] = 2.0 / 3.0
		}
	}
	if it.BackdropPath != "" {
		dto["BackdropImageTags"] = []string{imageTag(it.BackdropPath, it.UpdatedAt)}
	}
	if it.ChildCount > 0 || it.Type == ItemSeries || it.Type == ItemSeason {
		dto["ChildCount"] = it.ChildCount
	}
	// Episode-count badge fields (Emby BaseItemDto): players
	// (SenPlayer/Infuse/Emby clients) draw the poster badge
	// from UserData.UnplayedItemCount (see userDataDTO) and
	// read the total from RecursiveItemCount, which for a
	// series/season is the EPISODE (leaf) count — verified
	// against live Jellyfin semantics (RecursiveItemCount =
	// total episodes, watched = Recursive - Unplayed).
	// Adding the season count (0.8.16) inflated every series
	// badge by its season count （猎魔人 36 vs 32集）.
	// ChildCount/SeasonCount carry the season count instead.
	// Counts are sent even when zero so a player never falls
	// back to a stale/ChildCount badge.
	if it.Type == ItemSeries || it.Type == ItemSeason {
		if it.Type == ItemSeries {
			dto["SeasonCount"] = it.ChildCount
		}
		dto["RecursiveItemCount"] = it.EpisodeCount
		dto["RecursiveUnplayedItemCount"] = it.UnplayedCount
		dto["EpisodeCount"] = it.EpisodeCount
		dto["LeafCount"] = it.EpisodeCount
		dto["UnplayedItemCount"] = it.UnplayedCount
	}
	switch it.Type {
	case ItemEpisode:
		dto["IndexNumber"] = it.EpisodeNo
		dto["ParentIndexNumber"] = it.SeasonNo
		if it.SeriesID > 0 {
			dto["SeriesId"] = strconv.FormatInt(it.SeriesID, 10)
			dto["SeriesName"] = it.SeriesName
		}
		if it.ParentID > 0 {
			dto["SeasonId"] = strconv.FormatInt(it.ParentID, 10)
		}
	case ItemSeason:
		dto["IndexNumber"] = it.SeasonNo
		seriesID := it.SeriesID
		if seriesID == 0 {
			seriesID = it.ParentID
		}
		if seriesID > 0 {
			dto["SeriesId"] = strconv.FormatInt(seriesID, 10)
			dto["SeriesName"] = it.SeriesName
		}
	}
	if len(it.People) > 0 {
		dto["People"] = peopleDTO(it.People)
	}
	if it.Playable() {
		dto["Path"] = displayPath(it.Path)
		// combinedStreams + token extraction once per item
		// (was twice: here and inside mediaSource).
		token := extractToken(r)
		streams, _ := combinedStreams(it, token)
		dto["MediaSources"] = []any{s.mediaSourceWith(it, token, streams)}
		dto["MediaStreams"] = streams
		dto["VideoType"] = "VideoFile"
		dto["LocationType"] = "FileSystem"
		if it.IsStrm {
			dto["LocationType"] = "Remote"
		}
	}
	return dto
}

// imageTag is people.Tag via the alias in people.go
// (shared core/people).

// displayPath trims a stored media path to its file name for
// Emby DTOs: players render Path verbatim at the bottom of the
// detail page, and the full cloud path is noise there. Playback
// goes through DirectStreamUrl, never Path.
func displayPath(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

func userDataDTO(it *Item) map[string]any {
	pct := 0.0
	if it.Played {
		pct = 100
	} else if it.RuntimeTicks > 0 && it.PositionTicks > 0 {
		pct = float64(it.PositionTicks) / float64(it.RuntimeTicks) * 100
		if pct > 100 {
			pct = 100
		}
	}
	d := map[string]any{
		"PlaybackPositionTicks": it.PositionTicks,
		"PlayCount":             it.PlayCount,
		"IsFavorite":            it.Favorite,
		"Played":                it.Played,
		"PlayedPercentage":      pct,
	}
	if it.Type == ItemSeries || it.Type == ItemSeason {
		d["UnplayedItemCount"] = it.UnplayedCount
		if it.EpisodeCount > 0 {
			d["PlayedPercentage"] = float64(it.EpisodeCount-it.UnplayedCount) /
				float64(it.EpisodeCount) * 100
			d["Played"] = it.UnplayedCount == 0
		}
	}
	if it.LastPlayedAt != nil {
		d["LastPlayedDate"] = embyTime(*it.LastPlayedAt)
	}
	return d
}

func (s *Service) mediaSource(r *http.Request, it *Item) map[string]any {
	token := extractToken(r)
	streams, _ := combinedStreams(it, token)
	return s.mediaSourceWith(it, token, streams)
}

func (s *Service) mediaSourceWith(it *Item, token string, streams []any) map[string]any {
	source := it.SourcePath
	if source == "" {
		source = it.Path
	}
	container := containerOf(source)
	direct := fmt.Sprintf("/Videos/%d/stream.%s", it.ID, container)
	if token != "" {
		direct += "?api_key=" + token
	}
	size := it.FileSize
	if it.StreamInfo != nil {
		if it.StreamInfo.Container != "" {
			container = it.StreamInfo.Container
		}
		if it.StreamInfo.SizeBytes > 0 {
			size = it.StreamInfo.SizeBytes
		}
	}
	out := map[string]any{
		"Id": strconv.FormatInt(it.ID, 10), "Name": it.Name,
		"Path": displayPath(source), "Protocol": "Http",
		"Type": "Default", "Container": container,
		"Size": size, "RunTimeTicks": it.RuntimeTicks,
		"SupportsDirectPlay": true, "SupportsDirectStream": true,
		"SupportsTranscoding": false, "IsRemote": it.IsStrm,
		"DirectStreamUrl": direct,
		"MediaStreams":    streams,
	}
	// Standard Emby field players use for buffer sizing /
	// direct-play decisions; probed bitrate was stored but
	// never surfaced (stream-level BitRate stays trimmed).
	if it.StreamInfo != nil && it.StreamInfo.Bitrate > 0 {
		out["Bitrate"] = it.StreamInfo.Bitrate
	}
	return out
}

// query helpers (Emby params are case-insensitive in practice)
func qget(r *http.Request, names ...string) string {
	q := parsedQuery(r)
	for _, n := range names {
		if v := q.Get(n); v != "" {
			return v
		}
	}
	// case-insensitive fallback
	for k, vs := range q {
		for _, n := range names {
			if strings.EqualFold(k, n) && len(vs) > 0 {
				return vs[0]
			}
		}
	}
	return ""
}
func qint(r *http.Request, def int, names ...string) int {
	if v := qget(r, names...); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}
func qbool(r *http.Request, names ...string) bool {
	v := strings.ToLower(qget(r, names...))
	return boolx.Parse(v, false)
}

func (s *Service) itemsResponse(w http.ResponseWriter, r *http.Request, items []Item, total, start int) {
	s.attachForRequest(r, items)
	sid := s.ServerID(r.Context())
	out := make([]any, 0, len(items))
	for i := range items {
		out = append(out, s.itemDTO(r, &items[i], sid))
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"Items": out, "TotalRecordCount": total, "StartIndex": start,
	})
}

func (s *Service) embyItems(w http.ResponseWriter, r *http.Request, u *store.User) {
	f := ItemFilter{UserID: u.ID} // counts feed player badge
	parent := qget(r, "ParentId", "parentId")
	recursive := qbool(r, "Recursive")
	if parent != "" {
		if libID, ok := parseLibraryViewID(parent); ok && libID > 0 {
			f.LibraryID = libID
			if !recursive {
				zero := int64(0)
				f.ParentID = &zero
			}
		} else if pid, err := strconv.ParseInt(parent, 10, 64); err == nil && pid > 0 {
			f.ParentID = &pid
			// ParentId=<series>&Recursive=true&IncludeItemTypes=Episode
			// is how some clients pull a series' episodes.
			f.Recursive = recursive
		} else {
			// Invalid ParentId: empty result, never the whole
			// library (a typo'd id used to dump everything).
			s.itemsResponse(w, r, []Item{}, 0, 0)
			return
		}
	}
	if types := qget(r, "IncludeItemTypes"); types != "" {
		for _, t := range strings.Split(types, ",") {
			if mapped, ok := embyTypeReverseLower[strings.ToLower(strings.TrimSpace(t))]; ok {
				f.Types = append(f.Types, mapped)
			}
		}
		if len(f.Types) == 0 {
			// All requested types unknown: empty, not unfiltered.
			s.itemsResponse(w, r, []Item{}, 0, 0)
			return
		}
	}
	f.Search = qget(r, "SearchTerm", "searchTerm")
	if ids := qget(r, "Ids"); ids != "" {
		// Fetch specific ids in one query (clients batch details).
		sid := s.ServerID(r.Context())
		var idList []int64
		for _, part := range strings.Split(ids, ",") {
			if id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil {
				idList = append(idList, id)
			}
			if len(idList) >= 1000 {
				break
			}
		}
		items, _ := s.GetItemsByIDs(r.Context(), idList, u.ID)
		s.attachForRequest(r, items)
		out := make([]any, 0, len(items))
		for i := range items {
			out = append(out, s.itemDTO(r, &items[i], sid))
		}
		httpx.WriteJSON(w, 200, map[string]any{
			"Items": out, "TotalRecordCount": len(out), "StartIndex": 0,
		})
		return
	}
	filters := strings.ToLower(qget(r, "Filters"))
	if strings.Contains(filters, "isplayed") {
		t := true
		f.Played = &t
	}
	if strings.Contains(filters, "isunplayed") {
		t := false
		f.Played = &t
	}
	if strings.Contains(filters, "isfavorite") {
		f.Favorite = true
	}
	if strings.Contains(filters, "isresumable") {
		f.Resume = true
	}
	switch qget(r, "SortBy") {
	case "SortName", "Name":
		f.Sort = "name"
	case "ProductionYear", "PremiereDate":
		f.Sort = "year_desc"
	case "CommunityRating":
		f.Sort = "rating_desc"
	case "DatePlayed":
		f.Sort = "played_desc"
	case "DateCreated":
		f.Sort = "added_desc"
		if strings.EqualFold(qget(r, "SortOrder"), "Ascending") {
			f.Sort = "added_asc"
		}
	default:
		f.Sort = "added_desc"
	}
	f.Limit, f.Offset = pageParams(r, 100)
	items, total, err := s.listPage(r, f)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	s.itemsResponse(w, r, items, total, f.Offset)
}

func (s *Service) embyItemDetail(w http.ResponseWriter, r *http.Request, u *store.User) {
	if pid, ok := parsePersonViewID(r.PathValue("itemId")); ok {
		p, err := s.getPerson(r.Context(), pid)
		if err != nil {
			httpx.WriteJSON(w, 404, map[string]string{"error": "person not found"})
			return
		}
		httpx.WriteJSON(w, 200, s.personDTO(p, s.ServerID(r.Context())))
		return
	}
	id, err := strconv.ParseInt(r.PathValue("itemId"), 10, 64)
	if err != nil {
		httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
		return
	}
	it, err := s.GetItem(r.Context(), id, u.ID)
	if err != nil {
		httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
		return
	}
	// Lazy scrape: browsing an unscraped item kicks TMDB in the
	// background (按需懒加载), response never waits on it.
	if (it.Type == ItemMovie || it.Type == ItemSeries) && it.TmdbID == 0 {
		go func() {
			defer logx.Recover(s.log, "lazy-scrape")
			ctx, cancel := contextWithTimeout(60 * time.Second)
			defer cancel()
			_ = s.ScrapeItem(ctx, it.ID)
		}()
	}
	items := []Item{*it}
	s.attachPeopleStreams(r.Context(), items, true, true)
	httpx.WriteJSON(w, 200, s.itemDTO(r, &items[0], s.ServerID(r.Context())))
}

// pageParams normalizes Emby Limit/StartIndex: absent/invalid/
// negative Limit -> def, Limit=0 -> 0 (an explicitly empty page,
// total still reported), Limit capped at 1000; StartIndex
// absent/invalid/negative -> 0. The echoed StartIndex is the
// normalized value actually applied, never the raw parameter.
func pageParams(r *http.Request, def int) (limit, start int) {
	limit = def
	if v := qget(r, "Limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			limit = n
		}
	}
	if limit > 1000 {
		limit = 1000
	}
	if v := qget(r, "StartIndex"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			start = n
		}
	}
	return limit, start
}

// listPage runs ListItems honouring Limit=0 (empty page, real
// total) which ListItems itself would rewrite to its default.
func (s *Service) listPage(r *http.Request, f ItemFilter) ([]Item, int, error) {
	if f.Limit == 0 {
		f.Limit = 1
		f.Offset = 0
		_, total, err := s.ListItems(r.Context(), f)
		return []Item{}, total, err
	}
	return s.ListItems(r.Context(), f)
}

func (s *Service) embyResume(w http.ResponseWriter, r *http.Request, u *store.User) {
	limit, start := pageParams(r, 20)
	items, total, err := s.listPage(r, ItemFilter{
		UserID: u.ID, Resume: true, Sort: "played_desc",
		Limit: limit, Offset: start,
	})
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	s.itemsResponse(w, r, items, total, start)
}

func (s *Service) embyLatest(w http.ResponseWriter, r *http.Request, u *store.User) {
	zero := int64(0)
	limit, _ := pageParams(r, 20)
	f := ItemFilter{
		UserID: u.ID, ParentID: &zero, Sort: "latest_desc",
		SkipTotal: true,
		Limit:     limit,
		Types:     []string{ItemMovie, ItemSeries, ItemVideo},
	}
	if parent := qget(r, "ParentId"); parent != "" {
		if libID, ok := parseLibraryViewID(parent); ok && libID > 0 {
			f.LibraryID = libID
		} else {
			httpx.WriteJSON(w, 200, []any{})
			return
		}
	}
	items, _, err := s.listPage(r, f)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	// Latest returns a bare array in Emby.
	s.attachForRequest(r, items)
	sid := s.ServerID(r.Context())
	out := make([]any, 0, len(items))
	for i := range items {
		out = append(out, s.itemDTO(r, &items[i], sid))
	}
	httpx.WriteJSON(w, 200, out)
}

// embyNextUp returns, per series the user has started (any
// episode played / in progress), the first unplayed episode in
// season/episode order — including the episode after a completed
// one, which has no play_state row of its own (the old query
// joined play_states on the candidate itself and missed exactly
// that case, returning only in-progress episodes). Specials
// (season 0) are not next-up candidates. Series are ordered by
// most recent activity. Limit/StartIndex page the series list;
// TotalRecordCount is the full series count, StartIndex echoes
// the applied offset. SeriesId filters to one series.
func (s *Service) embyNextUp(w http.ResponseWriter, r *http.Request, u *store.User) {
	limit, start := pageParams(r, 20)
	var seriesID int64
	if v := qget(r, "SeriesId", "seriesId"); v != "" {
		parsed, err := strconv.ParseInt(v, 10, 64)
		if err != nil || parsed <= 0 {
			// Invalid SeriesId: empty, not every series' next-up.
			s.itemsResponse(w, r, []Item{}, 0, start)
			return
		}
		seriesID = parsed
	}
	// Merge-group aware (merge.go): started/next-up are computed
	// per (library, tmdb) group, an episode counts played when
	// any copy is, and the returned copy prefers the in-progress
	// one. SeriesId may name any shell of the group.
	rows, err := s.pool.Query(r.Context(), `
WITH grp AS (
  SELECT s.id AS series_id,
         CASE WHEN s.tmdb_id>0 THEN 't:'||s.library_id||':'||s.tmdb_id
              ELSE 's:'||s.id END AS gkey
  FROM items s WHERE s.type='series'
), started AS (
  SELECT g.gkey,
         MAX(COALESCE(ps.last_played_at, ps.updated_at)) AS last_activity
  FROM items i
  JOIN grp g ON g.series_id=i.series_id
  JOIN play_states ps ON ps.item_id=i.id AND ps.user_id=$1
  WHERE i.type='episode' AND i.missing_rounds=0 AND i.episode_no>0
    AND i.season_no > 0
    AND (ps.played OR ps.position_ticks > 0)
  GROUP BY g.gkey
), cand AS (
  SELECT i.id, g.gkey, st.last_activity, i.season_no, i.episode_no,
         ROW_NUMBER() OVER (PARTITION BY g.gkey, i.season_no, i.episode_no
           ORDER BY `+episodeStateRank("i", "$1")+` DESC,
                    i.file_size DESC, i.id) AS copy_rn
  FROM items i
  JOIN grp g ON g.series_id=i.series_id
  JOIN started st ON st.gkey=g.gkey
  WHERE i.type='episode' AND i.missing_rounds=0 AND i.season_no > 0 AND i.episode_no > 0
    AND NOT EXISTS (
      SELECT 1 FROM items x
      JOIN grp gx ON gx.series_id=x.series_id AND gx.gkey=g.gkey
      JOIN play_states px ON px.item_id=x.id AND px.user_id=$1 AND px.played
      WHERE x.type='episode' AND x.missing_rounds=0 AND x.season_no=i.season_no
        AND x.episode_no=i.episode_no)
    AND ($4::bigint = 0 OR g.gkey = (SELECT gkey FROM grp WHERE series_id=$4))
), next_up AS (
  SELECT DISTINCT ON (gkey) id, gkey, last_activity
  FROM cand WHERE copy_rn=1
  ORDER BY gkey, season_no, episode_no
)
SELECT COALESCE(page.id, 0), totals.total
FROM (SELECT COUNT(*) AS total FROM next_up) totals
LEFT JOIN (
  SELECT id FROM next_up
  ORDER BY last_activity DESC NULLS LAST, gkey
  LIMIT $2 OFFSET $3
) page ON TRUE`, u.ID, limit, start, seriesID)
	if err != nil {
		s.log.Warn("next-up query failed", "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	var ids []int64
	total := 0
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id, &total); err != nil {
			s.log.Warn("next-up scan failed", "err", err)
			continue
		}
		if id > 0 {
			ids = append(ids, id)
		}
	}
	s.logRowsClose("next-up", rows)
	items, _ := s.GetItemsByIDs(r.Context(), ids, u.ID)
	s.itemsResponse(w, r, items, total, start)
}

func (s *Service) embySeasons(w http.ResponseWriter, r *http.Request, u *store.User) {
	seriesID, err := strconv.ParseInt(r.PathValue("seriesId"), 10, 64)
	if err != nil || seriesID <= 0 {
		s.itemsResponse(w, r, nil, 0, 0)
		return
	}
	limit, start := pageParams(r, 100)
	items, total, err := s.listPage(r, ItemFilter{
		UserID: u.ID, ParentID: &seriesID, Types: []string{ItemSeason},
		Sort: "episode", Limit: limit, Offset: start,
	})
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	s.itemsResponse(w, r, items, total, start)
}

// embyEpisodes pages a series' episodes. Season filters in SQL
// (total/StartIndex apply to the filtered set); Season=0 is
// specials, a real filter distinct from absent. SeasonId (the
// season item id some clients send instead) resolves to its
// season number. Limit=0 returns an empty page with the real
// total; StartIndex echoes the applied offset.
func (s *Service) embyEpisodes(w http.ResponseWriter, r *http.Request, u *store.User) {
	seriesID, err := strconv.ParseInt(r.PathValue("seriesId"), 10, 64)
	if err != nil || seriesID <= 0 {
		s.itemsResponse(w, r, nil, 0, 0)
		return
	}
	limit, start := pageParams(r, 500)
	f := ItemFilter{
		UserID: u.ID, SeriesID: seriesID, Types: []string{ItemEpisode},
		Sort: "episode", Limit: limit, Offset: start,
	}
	if v := qget(r, "Season", "season"); v != "" {
		season, err := strconv.Atoi(v)
		if err != nil || season < 0 {
			s.itemsResponse(w, r, []Item{}, 0, start)
			return
		}
		f.SeasonNo, f.SeasonSet = season, true
	}
	if v := qget(r, "SeasonId", "seasonId"); v != "" {
		seasonItemID, err := strconv.ParseInt(v, 10, 64)
		if err != nil || seasonItemID <= 0 {
			s.itemsResponse(w, r, []Item{}, 0, start)
			return
		}
		if !f.SeasonSet {
			var seasonNo int
			var ownerSeries int64
			// Orphan season rows carry series_id pointing at
			// the old pack-folder season row, not a series
			// （猎魔人 S3): using it verbatim as SeriesID
			// matched no episodes. Resolve through that
			// row's tmdb identity to a real series shell.
			err := s.pool.QueryRow(r.Context(),
				`SELECT sn.season_no, COALESCE((
				   SELECT g.id FROM items g
				   WHERE g.type='series' AND (
				     (o.type='series' AND g.id=o.id)
				     OR (o.tmdb_id>0 AND g.tmdb_id=o.tmdb_id
				         AND g.library_id=o.library_id))
				   ORDER BY g.id LIMIT 1),
				  (SELECT e.series_id FROM items e
				   JOIN items es ON es.id=e.series_id AND es.type='series'
				   WHERE e.parent_id=sn.id AND e.type='episode'
				   ORDER BY e.id LIMIT 1),0)
				 FROM items sn
				 LEFT JOIN items o
				   ON o.id=COALESCE(sn.series_id,sn.parent_id)
				 WHERE sn.id=$1 AND sn.type='season'`, seasonItemID).
				Scan(&seasonNo, &ownerSeries)
			if err != nil {
				s.itemsResponse(w, r, []Item{}, 0, start)
				return
			}
			// Ownership: the season must belong to the requested
			// series group. A SeasonId from another show must
			// not leak its episodes under this series.
			if ownerSeries > 0 && !s.sameSeriesGroup(r.Context(), ownerSeries, seriesID) {
				s.itemsResponse(w, r, []Item{}, 0, start)
				return
			}
			f.SeasonNo, f.SeasonSet = seasonNo, true
			if ownerSeries > 0 {
				f.SeriesID = ownerSeries
			}
		}
	}
	items, total, err := s.listPage(r, f)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	s.itemsResponse(w, r, items, total, start)
}

// sameSeriesGroup reports whether two series shell ids present
// as one show (same id, or same library+tmdb group).
func (s *Service) sameSeriesGroup(ctx context.Context, a, b int64) bool {
	if a == b {
		return true
	}
	var ok bool
	err := s.pool.QueryRow(ctx, `
SELECT EXISTS (
  SELECT 1 FROM items x JOIN items y ON y.id=$2
  WHERE x.id=$1 AND x.type='series' AND y.type='series'
    AND x.tmdb_id>0 AND x.library_id=y.library_id AND x.tmdb_id=y.tmdb_id)`,
		a, b).Scan(&ok)
	return err == nil && ok
}

func (s *Service) embyCounts(w http.ResponseWriter, r *http.Request, u *store.User) {
	counts, _ := s.Stats(r.Context())
	var boxSets int
	_ = s.pool.QueryRow(r.Context(),
		`SELECT count(*) FROM collections`).Scan(&boxSets)
	httpx.WriteJSON(w, 200, map[string]any{
		"MovieCount": counts[ItemMovie], "SeriesCount": counts[ItemSeries],
		"EpisodeCount": counts[ItemEpisode], "VideoCount": counts[ItemVideo],
		"FolderCount": counts[ItemFolder], "BoxSetCount": boxSets,
		"ItemCount": counts[ItemMovie] + counts[ItemSeries] +
			counts[ItemEpisode] + counts[ItemVideo],
	})
}

func (s *Service) embyImage(w http.ResponseWriter, r *http.Request, u *store.User) {
	raw := r.PathValue("itemId")
	if pid, ok := parsePersonViewID(raw); ok {
		s.servePersonImage(w, r, pid)
		return
	}
	if libID, ok := parseLibraryViewID(raw); ok {
		s.serveLibraryCover(w, r, libID, r.PathValue("imageType"))
		return
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		http.Error(w, "no image", http.StatusNotFound)
		return
	}
	it, err := s.imageItem(r.Context(), id)
	if err != nil {
		http.Error(w, "no image", http.StatusNotFound)
		return
	}
	s.serveImage(w, r, it, r.PathValue("imageType"))
}

func (s *Service) embyPlaybackInfo(w http.ResponseWriter, r *http.Request, u *store.User) {
	id, _ := strconv.ParseInt(r.PathValue("itemId"), 10, 64)
	it, err := s.playbackInfoItem(r.Context(), id)
	if err != nil || !it.Playable() {
		httpx.WriteJSON(w, 404, map[string]string{"error": "item not playable"})
		return
	}
	// Preheat cloud caches for the imminent stream request
	// (115 path only / Guangya direct URL; background, deduped).
	s.warmPlaybackInfo(r, it)
	items := []Item{*it}
	s.attachPeopleStreams(r.Context(), items, false, true)
	httpx.WriteJSON(w, 200, map[string]any{
		"MediaSources":  []any{s.mediaSource(r, &items[0])},
		"PlaySessionId": fmt.Sprintf("tesea-%d-%d", it.ID, time.Now().UnixNano()),
	})
}

// playbackInfoItem loads only the fields mediaSource needs.
// The full GetItem (lateral counts, art fallback, favorite
// group probe, play-state join) ran on every PlaybackInfo —
// the first request of every play — for a response that
// carries none of it.
func (s *Service) playbackInfoItem(ctx context.Context, id int64) (*Item, error) {
	var it Item
	err := s.pool.QueryRow(ctx, `
SELECT id, COALESCE(parent_id,0), COALESCE(series_id,0), type, name,
       path, COALESCE(source_path,''), is_strm, file_size, runtime_ticks
FROM items WHERE id=$1 AND missing_rounds=0`, id).Scan(&it.ID, &it.ParentID, &it.SeriesID,
		&it.Type, &it.Name, &it.Path, &it.SourcePath, &it.IsStrm,
		&it.FileSize, &it.RuntimeTicks)
	if err != nil {
		return nil, err
	}
	return &it, nil
}

func (s *Service) embyStream(w http.ResponseWriter, r *http.Request, u *store.User) {
	id, _ := strconv.ParseInt(r.PathValue("itemId"), 10, 64)
	it, err := s.streamItem(r.Context(), id)
	if err != nil || !it.Playable() {
		http.Error(w, "item not playable", http.StatusNotFound)
		return
	}
	// External subtitle delivery:
	// /Videos/{itemId}/{sourceId}/Subtitles/{index}/Stream.{ext}
	if parts := strings.Split(r.PathValue("rest"), "/"); len(parts) == 4 &&
		parts[1] == "Subtitles" && strings.HasPrefix(parts[3], "Stream.") {
		if index, err := strconv.Atoi(parts[2]); err == nil {
			s.serveSubtitle(w, r, it, index)
			return
		}
	}
	if r.Method == http.MethodGet {
		s.RecordPlayStartAsync(r.Context(), u.ID, it.ID, r.UserAgent())
	}
	s.serveStream(w, r, it)
}

func (s *Service) embySessionPlaying(event string) embyHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, u *store.User) {
		var body struct {
			ItemID        string `json:"ItemId"`
			PositionTicks int64  `json:"PositionTicks"`
			PlaySessionID string `json:"PlaySessionId"`
			MediaSourceID string `json:"MediaSourceId"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		id, err := strconv.ParseInt(body.ItemID, 10, 64)
		if err != nil {
			httpx.WriteJSON(w, 400, map[string]string{"error": "invalid ItemId"})
			return
		}
		it, err := s.GetItem(r.Context(), id, u.ID)
		if err != nil {
			httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
			return
		}
		if event == "start" {
			s.RecordPlayStart(r.Context(), u.ID, it.ID, r.UserAgent())
		}
		if body.PositionTicks > 0 || event != "start" {
			_ = s.UpdateProgress(r.Context(), u.ID, it,
				body.PositionTicks, event, r.UserAgent())
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Service) embyMarkPlayed(played bool) embyHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, u *store.User) {
		id, _ := strconv.ParseInt(r.PathValue("itemId"), 10, 64)
		if err := s.SetPlayed(r.Context(), u.ID, id, played); err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		it, err := s.GetItem(r.Context(), id, u.ID)
		if err != nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		httpx.WriteJSON(w, 200, userDataDTO(it))
	}
}

func (s *Service) embyMarkFavorite(fav bool) embyHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, u *store.User) {
		id, _ := strconv.ParseInt(r.PathValue("itemId"), 10, 64)
		if err := s.SetFavorite(r.Context(), u.ID, id, fav); err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		it, err := s.GetItem(r.Context(), id, u.ID)
		if err != nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		httpx.WriteJSON(w, 200, userDataDTO(it))
	}
}

// --- API keys (Emby /Auth/Keys, admin only) ---
// Tokens are hash-stored and shown once at creation, so list
// responses carry an empty AccessToken (deviation from Emby,
// which re-shows the full key).

func (s *Service) embyAuthKeys(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !u.IsAdmin {
		httpx.WriteJSON(w, 403, map[string]string{"error": "admin only"})
		return
	}
	keys, err := s.store.ListAPIKeys(r.Context())
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "list keys failed"})
		return
	}
	items := []map[string]any{}
	for _, k := range keys {
		items = append(items, map[string]any{
			"Id": strconv.FormatInt(k.ID, 10), "AppName": k.AppName,
			"AccessToken": "", "DateCreated": embyTime(k.CreatedAt),
		})
	}
	httpx.WriteJSON(w, 200, map[string]any{"Items": items, "TotalRecordCount": len(items)})
}

func (s *Service) embyCreateAuthKey(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !u.IsAdmin {
		httpx.WriteJSON(w, 403, map[string]string{"error": "admin only"})
		return
	}
	app := r.URL.Query().Get("App")
	if app == "" {
		var body struct{ AppName string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		app = body.AppName
	}
	if app == "" {
		app = "第三方应用"
	}
	k, token, err := s.store.CreateAPIKey(r.Context(), u.ID, app)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "create key failed"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"Id": strconv.FormatInt(k.ID, 10), "AppName": k.AppName,
		"AccessToken": token, "DateCreated": embyTime(k.CreatedAt),
	})
}

func (s *Service) embyDeleteAuthKey(w http.ResponseWriter, r *http.Request, u *store.User) {
	if !u.IsAdmin {
		httpx.WriteJSON(w, 403, map[string]string{"error": "admin only"})
		return
	}
	ok, err := s.store.DeleteAPIKey(r.Context(), r.PathValue("key"))
	if err != nil || !ok {
		httpx.WriteJSON(w, 404, map[string]string{"error": "key not found"})
		return
	}
	w.WriteHeader(204)
}
