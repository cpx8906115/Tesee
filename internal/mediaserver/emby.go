package mediaserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/cpx8906115/Tesee/core/auth"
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
	// B4: browser landing page (8240 is a player API, not a
	// web UI — explain and jump to 8320) + unified 404 for
	// everything else. Specific Emby patterns win over "/".
	admin := func(r *http.Request) string {
		if s.settings == nil {
			return ""
		}
		v, _ := s.settings.Get(r.Context(), "public_url", "")
		return httpx.ParseAdminOrigin(v)
	}
	landing := httpx.EmbyLanding(admin)
	mux.HandleFunc("GET /{$}", landing)
	mux.HandleFunc("GET /emby/{$}", landing)
	mux.HandleFunc("GET /emby", landing)
	mux.Handle("/", httpx.NotFound("Emby 8240", 8240, admin))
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
	reg("GET", "/Users/{userId}/Configuration", s.embyAuth(s.embyUserConfiguration))
	reg("GET", "/Users/{userId}/Views", s.embyAuth(s.embyViews))
	reg("GET", "/Users/{userId}/Items", s.embyAuth(s.embyItems))
	reg("GET", "/Users/{userId}/Items/Resume", s.embyAuth(s.embyResume))
	reg("GET", "/Users/{userId}/Items/Latest", s.embyAuth(s.embyLatest))
	reg("GET", "/Users/{userId}/Items/Counts", s.embyAuth(s.embyCounts))
	reg("GET", "/Users/{userId}/Items/{itemId}", s.embyAuth(s.embyItemDetail))
	reg("GET", "/Users/{userId}/Items/{itemId}/Similar", s.embyAuth(s.embySimilar))
	reg("POST", "/Users/{userId}/PlayedItems/{itemId}", s.embyAuth(s.embyMarkPlayed(true)))
	reg("DELETE", "/Users/{userId}/PlayedItems/{itemId}", s.embyAuth(s.embyMarkPlayed(false)))
	reg("POST", "/Users/{userId}/FavoriteItems/{itemId}", s.embyAuth(s.embyMarkFavorite(true)))
	reg("POST", "/Users/{userId}/Items/{itemId}/UserData", s.embyAuth(s.embyUpdateUserData))
	reg("DELETE", "/Users/{userId}/FavoriteItems/{itemId}", s.embyAuth(s.embyMarkFavorite(false)))
	reg("GET", "/Items", s.embyAuth(s.embyItems))
	reg("GET", "/Items/Counts", s.embyAuth(s.embyCounts))
	reg("GET", "/Items/{itemId}", s.embyAuth(s.embyItemDetail))
	reg("GET", "/Items/{itemId}/Similar", s.embyAuth(s.embySimilar))
	// Facet lists clients probe on library screens
	// (emby_compat.go): real aggregation, Studios honestly
	// empty (no studio data stored).
	reg("GET", "/Genres", s.embyAuth(s.embyGenres(false)))
	reg("GET", "/MusicGenres", s.embyAuth(s.embyGenres(true)))
	reg("GET", "/Years", s.embyAuth(s.embyYears))
	reg("GET", "/Studios", s.embyAuth(s.embyStudios))
	reg("GET", "/Artists", s.embyAuth(s.embyArtists))
	reg("GET", "/Collections", s.embyAuth(s.embyCollections))
	reg("GET", "/Collections/{collectionId}", s.embyAuth(s.embyCollectionDetail))
	reg("GET", "/Collections/{collectionId}/Items", s.embyAuth(s.embyCollectionItems))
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
	reg("GET", "/DisplayPreferences/{id}", s.embyAuth(s.embyDisplayPreferencesGet))
	reg("POST", "/DisplayPreferences/{id}", s.embyAuth(s.embyDisplayPreferencesPost))
	reg("GET", "/Search/Hints", s.embyAuth(s.embySearchHints))
	reg("GET", "/Items/{itemId}/Download", s.embyAuth(s.embyDownload))
	reg("HEAD", "/Items/{itemId}/Download", s.embyAuth(s.embyDownload))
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
		// Read-only API keys (scope=read, schema v33) may only
		// use safe methods; session tokens and full keys carry
		// no restriction. Expired keys never resolve above.
		if auth.ReadOnlyAPIKey(u, r.Method) {
			httpx.WriteJSON(w, http.StatusForbidden,
				map[string]string{"error": "只读 API 密钥不能执行写操作"})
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

// versionOrDev is the injected build version (server.Version
// via main); bare/dev builds report "dev", never a stale
// hardcoded release number.
func (s *Service) versionOrDev() string {
	if s.Version == "" {
		return "dev"
	}
	return s.Version
}

func (s *Service) embyInfoPublic(w http.ResponseWriter, r *http.Request) {
	version := s.versionOrDev()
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
	version := s.versionOrDev()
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
		"Configuration": userConfiguration(),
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
	// Two-factor accounts cannot log in here: Emby clients have
	// no field for a TOTP code, and silently skipping the
	// second factor would make it decorative. Refuse with the
	// reason (the password already proved, so naming 2FA leaks
	// nothing to a guesser) and point at the guest account,
	// which is the intended player login. Not counted as a
	// limiter failure — the password was correct, and a client
	// auto-retrying its stored password must not lock the
	// account out of the web login too. Existing session/API
	// tokens are unaffected (they were issued before/without
	// this password path).
	if u.TOTPEnabled {
		httpx.WriteJSON(w, http.StatusUnauthorized,
			map[string]string{"error": "该账号已开启二次验证，Emby 客户端不支持验证码登录，请改用访客用户登录播放器，或在网页端关闭二次验证"})
		return
	}
	limiter.Clear(key)
	token, err := s.store.CreateSession(r.Context(), u.ID,
		30*24*time.Hour, r.UserAgent())
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	if s.OnLoginSuccess != nil {
		s.OnLoginSuccess(r, u, "播放器端（Emby）")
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

// embyHideMusic: 音乐库默认不在 Emby 视图出现（音乐走
// 8360/Navidrome）；设置 emby_hide_music_library=0 可恢复。
func (s *Service) embyHideMusic(ctx context.Context) bool {
	v, _ := s.settings.Get(ctx, "emby_hide_music_library", "1")
	return v != "0"
}

func (s *Service) embyViews(w http.ResponseWriter, r *http.Request, u *store.User) {
	libs, err := s.ListLibraries(r.Context())
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	sid := s.ServerID(r.Context())
	hideMusic := s.embyHideMusic(r.Context())
	items := []any{}
	for _, lib := range libs {
		if hideMusic && lib.Type == "music" {
			continue
		}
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
	// Rule libraries （规则动态分库） ride along as extra
	// CollectionFolders after the physical libraries. A
	// failure here (e.g. pre-v32 database during a rolling
	// upgrade) must not blank the player's whole home screen:
	// log and serve the physical views alone.
	if rules, err := s.ListRuleLibraries(r.Context(), u.ID, true); err != nil {
		s.log.Warn("rule libraries for views failed", "err", err)
	} else {
		for i := range rules {
			items = append(items, ruleViewDTO(&rules[i], sid))
		}
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"Items": items, "TotalRecordCount": len(items), "StartIndex": 0,
	})
}

func (s *Service) embyVirtualFolders(w http.ResponseWriter, r *http.Request, u *store.User) {
	libs, _ := s.ListLibraries(r.Context())
	hideMusic := s.embyHideMusic(r.Context())
	out := []any{}
	for _, lib := range libs {
		if hideMusic && lib.Type == "music" {
			continue
		}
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
	ItemAlbum: "MusicAlbum", ItemAudiobook: "AudioBook",
	ItemAudio: "Audio",
}
var embyTypeReverse = map[string]string{
	"Movie": ItemMovie, "Series": ItemSeries, "Season": ItemSeason,
	"Episode": ItemEpisode, "Video": ItemVideo, "Folder": ItemFolder,
	"MusicAlbum": ItemAlbum, "AudioBook": ItemAudiobook,
	"Audio": ItemAudio,
}

// Clients send IncludeItemTypes in varying case (episode/Episode).
var embyTypeReverseLower = func() map[string]string {
	out := map[string]string{}
	for k, v := range embyTypeReverse {
		out[strings.ToLower(k)] = v
	}
	return out
}()

// fieldsAskStreams reports whether the request's Fields
// parameter asks for MediaSources/MediaStreams.
func fieldsAskStreams(r *http.Request) bool {
	fields := strings.ToLower(qget(r, "Fields", "fields"))
	return strings.Contains(fields, "mediasources") ||
		strings.Contains(fields, "mediastreams")
}

func (s *Service) itemDTO(r *http.Request, it *Item, sid string) map[string]any {
	return s.itemDTODetail(r, it, sid, false)
}

// itemDTODetail renders one item. List rows carry
// MediaSources/MediaStreams only when Fields asks for them:
// unconditionally attaching them made every list row pay for
// (and players trust) placeholder stream data that was never
// probed (2026-12-18 audit P1-4). Detail rows always carry
// them, with real attached data.
func (s *Service) itemDTODetail(r *http.Request, it *Item, sid string, detail bool) map[string]any {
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
	if it.IsAudioFamily() {
		dto["MediaType"] = "Audio"
	} else if it.Playable() {
		dto["MediaType"] = "Video"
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
		switch {
		case it.Type == ItemEpisode || it.Type == ItemVideo:
			dto["PrimaryImageAspectRatio"] = 16.0 / 9.0
		case it.IsAudioFamily():
			dto["PrimaryImageAspectRatio"] = 1.0
		default:
			dto["PrimaryImageAspectRatio"] = 2.0 / 3.0
		}
	}
	if it.BackdropPath != "" {
		dto["BackdropImageTags"] = []string{imageTag(it.BackdropPath, it.UpdatedAt)}
	}
	if it.ChildCount > 0 || it.Type == ItemSeries || it.Type == ItemSeason ||
		it.Type == ItemAlbum || it.Type == ItemAudiobook {
		dto["ChildCount"] = it.ChildCount
	}
	if it.Type == ItemAlbum || it.Type == ItemAudiobook {
		dto["RecursiveItemCount"] = it.ChildCount
		dto["LeafCount"] = it.ChildCount
	}
	// Episode-count badge fields (Emby BaseItemDto): players
	// (SenPlayer/Infuse/Emby clients) draw the poster badge
	// from UserData.UnplayedItemCount (see userDataDTO).
	// The user wants that badge to be the TOTAL episode count
	// in the library (2026-12-19: 《沉默的荣耀》 badge read
	// 24 unwatched, actual total 39), so every unplayed-count
	// field carries EpisodeCount, not the real unwatched
	// count. Real watch state still rides in
	// UserData.Played/PlayedPercentage (computed from the
	// true UnplayedCount in userDataDTO) and episode-level
	// UserData; only the badge number is total.
	// RecursiveItemCount is likewise the EPISODE (leaf)
	// count — adding the season count (0.8.16) inflated
	// every series badge by its season count （猎魔人 36 vs
	// 32集）. ChildCount/SeasonCount carry the season count.
	// Counts are sent even when zero so a player never falls
	// back to a stale/ChildCount badge.
	if it.Type == ItemSeries || it.Type == ItemSeason {
		if it.Type == ItemSeries {
			dto["SeasonCount"] = it.ChildCount
		}
		dto["RecursiveItemCount"] = it.EpisodeCount
		dto["RecursiveUnplayedItemCount"] = it.EpisodeCount
		dto["EpisodeCount"] = it.EpisodeCount
		dto["LeafCount"] = it.EpisodeCount
		dto["UnplayedItemCount"] = it.EpisodeCount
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
	case ItemAudio:
		// Track/chapter number; disc number (when the album
		// flattened CD1/CD2 dirs) rides as ParentIndexNumber.
		dto["IndexNumber"] = it.EpisodeNo
		if it.SeasonNo > 0 {
			dto["ParentIndexNumber"] = it.SeasonNo
		}
		if it.ParentID > 0 {
			dto["AlbumId"] = strconv.FormatInt(it.ParentID, 10)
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
		if it.Type != ItemAudio {
			dto["VideoType"] = "VideoFile"
		}
		dto["LocationType"] = "FileSystem"
		if it.IsStrm {
			dto["LocationType"] = "Remote"
		}
		// An empty-source STRM has nothing to play: presenting
		// a MediaSource for it advertised a playable copy that
		// 404s (PlaybackInfo/stream now 404 it too).
		emptySource := it.IsStrm && it.SourcePath == ""
		if !emptySource && (detail || fieldsAskStreams(r)) {
			// combinedStreams + token extraction once per item
			// (was twice: here and inside mediaSource).
			token := extractToken(r)
			streams, _ := combinedStreams(it, token)
			dto["MediaSources"] = s.mediaSources(it, token, streams)
			dto["MediaStreams"] = streams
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
		// Badge = total episodes (see itemDTODetail); Played
		// and PlayedPercentage below still use the real
		// unwatched count.
		d["UnplayedItemCount"] = it.EpisodeCount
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

// mediaSources renders one MediaSource per playable copy:
// a dual-root movie's versions (attachMovieVersions, canonical
// first) each carry their own Id/DirectStreamUrl/size/streams,
// so the player's version picker can choose 115 vs 光鸭 even
// though the shelf folded them to one card. Multi-version
// sources are named by file basename (the title alone cannot
// tell copies apart in the picker); a single source keeps the
// historical title name. streams is the already-computed
// combinedStreams for it itself.
func (s *Service) mediaSources(it *Item, token string, streams []any) []any {
	if len(it.versions) <= 1 {
		return []any{s.mediaSourceWith(it, token, streams)}
	}
	out := make([]any, 0, len(it.versions))
	for i := range it.versions {
		v := &it.versions[i]
		vStreams := streams
		if v.ID != it.ID {
			vStreams, _ = combinedStreams(v, token)
		}
		src := s.mediaSourceWith(v, token, vStreams)
		if name := displayPath(v.Path); name != "" {
			src["Name"] = name
		}
		out = append(out, src)
	}
	return out
}

// containerFromSource derives the container from a source
// path/URL extension, or "" when it cannot be known. Unlike
// mediaparse.ContainerOf it never defaults to mkv: reporting
// mkv for an unknown container made players mis-handle the
// stream (2026-12-18 audit P2-11).
func containerFromSource(source string) string {
	s := source
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	ext := ""
	if i := strings.LastIndex(s, "."); i >= 0 &&
		!strings.Contains(s[i:], "/") {
		ext = strings.ToLower(s[i+1:])
	}
	return normalizeContainer(ext)
}

// normalizeContainer canonicalises a probed/derived container
// name (ffprobe format names and extensions) or returns ""
// for anything unrecognised.
func normalizeContainer(c string) string {
	c = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(c, ".")))
	// ffprobe format_name can be a comma list ("mov,mp4,m4a,…").
	if i := strings.Index(c, ","); i >= 0 {
		c = c[:i]
	}
	switch c {
	case "mkv", "matroska":
		return "mkv"
	case "mp4", "m4v", "mov", "quicktime":
		if c == "mov" || c == "quicktime" {
			return "mov"
		}
		return c
	case "ts", "mpegts", "m2ts", "mts":
		if c == "m2ts" || c == "mts" {
			return "m2ts"
		}
		return "ts"
	case "avi", "wmv", "webm", "flv", "mpg", "mpeg", "rmvb", "asf", "3gp":
		return c
	case "mp3", "flac", "m4a", "m4b", "aac", "ogg", "opus", "wav",
		"ape", "wma":
		return c
	}
	return ""
}

func (s *Service) mediaSourceWith(it *Item, token string, streams []any) map[string]any {
	source := it.SourcePath
	if source == "" {
		source = it.Path
	}
	// Decide the container first (probed value wins over the
	// source extension), then build DirectStreamUrl from it:
	// the two used to disagree whenever the probed container
	// differed from the extension, and unknown containers were
	// reported as mkv.
	container := ""
	if it.Type == ItemAudio {
		// Probed format names for m4a/m4b arrive as
		// "mov,mp4,m4a,…" and would report mov; the source
		// extension is the container players expect.
		container = containerFromSource(source)
	}
	if container == "" && it.StreamInfo != nil {
		container = normalizeContainer(it.StreamInfo.Container)
	}
	if container == "" {
		container = containerFromSource(source)
	}
	direct := fmt.Sprintf("/Videos/%d/stream", it.ID)
	if container != "" {
		direct += "." + container
	}
	if token != "" {
		direct += "?api_key=" + token
	}
	// Real size only: probed size_bytes, else local file size.
	// An unprobed STRM's file_size is pointer-text length and
	// must not be reported as the media size.
	size := int64(0)
	if it.StreamInfo != nil && it.StreamInfo.SizeBytes > 0 {
		size = it.StreamInfo.SizeBytes
	} else if !it.IsStrm {
		size = it.FileSize
	}
	out := map[string]any{
		"Id": strconv.FormatInt(it.ID, 10), "Name": it.Name,
		"Path": displayPath(source), "Protocol": "Http",
		"Type": "Default", "RunTimeTicks": it.RuntimeTicks,
		"SupportsDirectPlay": true, "SupportsDirectStream": true,
		"SupportsTranscoding": false, "IsRemote": it.IsStrm,
		"DirectStreamUrl": direct,
		"MediaStreams":    streams,
	}
	if container != "" {
		out["Container"] = container
	}
	if size > 0 {
		out["Size"] = size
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

// shelfDTO renders one shelf row: a collapsed BoxSet card as
// a BoxSet DTO, anything else as an item DTO.
func (s *Service) shelfDTO(r *http.Request, it *Item, sid string) map[string]any {
	if it.Type == ItemBoxSet {
		return s.boxSetDTO(it.boxSetRow(), sid)
	}
	return s.itemDTO(r, it, sid)
}

func (s *Service) itemsResponse(w http.ResponseWriter, r *http.Request, items []Item, total, start int) {
	s.attachForRequest(r, items)
	sid := s.ServerID(r.Context())
	out := make([]any, 0, len(items))
	for i := range items {
		out = append(out, s.shelfDTO(r, &items[i], sid))
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"Items": out, "TotalRecordCount": total, "StartIndex": start,
	})
}

// parseIncludeTypes parses IncludeItemTypes into internal item
// types plus whether BoxSet was requested. ok=false when the
// parameter was present but named nothing known (caller returns
// empty rather than unfiltered).
func parseIncludeTypes(r *http.Request) (types []string, boxSet bool, present, ok bool) {
	raw := qget(r, "IncludeItemTypes")
	if raw == "" {
		return nil, false, false, true
	}
	for _, t := range strings.Split(raw, ",") {
		t = strings.TrimSpace(t)
		if strings.EqualFold(t, "BoxSet") {
			boxSet = true
			continue
		}
		if mapped, hit := embyTypeReverseLower[strings.ToLower(t)]; hit {
			types = append(types, mapped)
		}
	}
	return types, boxSet, true, len(types) > 0 || boxSet
}

// qboolPtr parses an optional boolean query parameter:
// nil when absent/unparseable, else its value. IsPlayed=false
// and friends must filter, not be silently ignored.
func qboolPtr(r *http.Request, names ...string) *bool {
	v := strings.ToLower(strings.TrimSpace(qget(r, names...)))
	switch v {
	case "true", "1", "yes":
		t := true
		return &t
	case "false", "0", "no":
		f := false
		return &f
	}
	return nil
}

// embySort maps SortBy/SortOrder to an internal sort. SortBy
// may carry several comma-separated keys; the first wins (the
// rest were previously compared verbatim and fell through to
// the default). SortOrder applies to every key, not just
// DateCreated. Defaults keep the historical directions
// (newest/highest first) when SortOrder is absent.
func embySort(r *http.Request) string {
	sortBy := qget(r, "SortBy")
	if i := strings.Index(sortBy, ","); i >= 0 {
		sortBy = sortBy[:i]
	}
	asc := strings.EqualFold(qget(r, "SortOrder"), "Ascending")
	desc := strings.EqualFold(qget(r, "SortOrder"), "Descending")
	pick := func(defAsc bool, ascName, descName string) string {
		if asc {
			return ascName
		}
		if desc {
			return descName
		}
		if defAsc {
			return ascName
		}
		return descName
	}
	switch strings.TrimSpace(sortBy) {
	case "SortName", "Name":
		return pick(true, "name", "name_desc")
	case "ProductionYear", "PremiereDate":
		return pick(false, "year_asc", "year_desc")
	case "CommunityRating", "CriticRating":
		return pick(false, "rating_asc", "rating_desc")
	case "DatePlayed":
		return pick(false, "played_asc", "played_desc")
	case "PlayCount":
		return pick(false, "playcount_asc", "playcount_desc")
	case "Runtime":
		return pick(false, "runtime_asc", "runtime_desc")
	case "DateLastContentAdded":
		return pick(false, "latest_asc", "latest_desc")
	case "IndexNumber", "ParentIndexNumber":
		// Track/chapter (and episode) order.
		return "episode"
	case "Random":
		return "random"
	case "DateCreated", "":
		return pick(false, "added_asc", "added_desc")
	default:
		return pick(false, "added_asc", "added_desc")
	}
}

func (s *Service) embyItems(w http.ResponseWriter, r *http.Request, u *store.User) {
	f := ItemFilter{UserID: u.ID} // counts feed player badge
	parent := qget(r, "ParentId", "parentId")
	recursive := qbool(r, "Recursive")
	// ruleParent: ParentId named a rule library; the rule spec
	// rides in f.Rule and the usual IncludeItemTypes/SearchTerm/
	// paging/sort parsing below applies on top of it.
	ruleParent := false
	if parent != "" {
		if libID, ok := parseLibraryViewID(parent); ok && libID > 0 {
			f.LibraryID = libID
			if !recursive {
				zero := int64(0)
				f.ParentID = &zero
			}
		} else if ruleID, ok := parseRuleViewID(parent); ok {
			// ParentId=rule-{id} lists the rule's live matches.
			// Absent/disabled/invalid rule ids answer empty,
			// never the whole library.
			rl, err := s.ruleLibraryForEmby(r.Context(), ruleID, u.ID, false)
			if err != nil {
				if errors.Is(err, ErrNotFound) {
					s.itemsResponse(w, r, []Item{}, 0, 0)
					return
				}
				httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
				return
			}
			spec := rl.Rules
			f.Rule = &spec
			ruleParent = true
		} else if collID, ok := parseCollectionViewID(parent); ok && collID > 0 {
			// ParentId=<boxset> lists its members.
			s.embyCollectionItemsFor(w, r, u, collID)
			return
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
	types, wantBoxSet, typesPresent, typesOK := parseIncludeTypes(r)
	if typesPresent && !typesOK {
		// All requested types unknown: empty, not unfiltered.
		s.itemsResponse(w, r, []Item{}, 0, 0)
		return
	}
	f.Types = types
	f.Search = qget(r, "SearchTerm", "searchTerm")
	if ids := qget(r, "Ids"); ids != "" {
		// Fetch specific ids (clients batch details), preserving
		// REQUEST order across item/boxset/person ids, honouring
		// IncludeItemTypes/SearchTerm/IsPlayed/IsFavorite filters
		// and Limit/StartIndex paging. TotalRecordCount is the
		// full filtered count.
		sid := s.ServerID(r.Context())
		type idRef struct {
			kind string // item|boxset|person
			id   int64
		}
		var refs []idRef
		seenRef := map[string]bool{}
		var idList []int64
		for _, part := range strings.Split(ids, ",") {
			part = strings.TrimSpace(part)
			if part == "" || seenRef[part] {
				continue
			}
			seenRef[part] = true
			if collID, ok := parseCollectionViewID(part); ok {
				refs = append(refs, idRef{"boxset", collID})
				continue
			}
			if ruleID, ok := parseRuleViewID(part); ok {
				refs = append(refs, idRef{"rule", ruleID})
				continue
			}
			if pid, ok := parsePersonViewID(part); ok {
				refs = append(refs, idRef{"person", pid})
				continue
			}
			if id, err := strconv.ParseInt(part, 10, 64); err == nil && id > 0 {
				refs = append(refs, idRef{"item", id})
				idList = append(idList, id)
			}
			if len(refs) >= 1000 {
				break
			}
		}
		// Ids naming folded shells present the canonical card
		// once, like detail (GetItem) does.
		canonOf := s.canonicalShellIDMap(r.Context(), idList)
		if len(canonOf) > 0 {
			kept := refs[:0]
			seenItem := map[int64]bool{}
			for _, ref := range refs {
				if ref.kind == "item" {
					if canon, ok := canonOf[ref.id]; ok {
						ref.id = canon
					}
					if seenItem[ref.id] {
						continue
					}
					seenItem[ref.id] = true
				}
				kept = append(kept, ref)
			}
			refs = kept
			seenID := map[int64]bool{}
			uniq := idList[:0]
			for _, id := range idList {
				if canon, ok := canonOf[id]; ok {
					id = canon
				}
				if !seenID[id] {
					seenID[id] = true
					uniq = append(uniq, id)
				}
			}
			idList = uniq
		}
		items, _ := s.GetItemsByIDs(r.Context(), idList, u.ID)
		s.attachForRequest(r, items)
		byID := map[int64]*Item{}
		for i := range items {
			byID[items[i].ID] = &items[i]
		}
		filters := strings.ToLower(qget(r, "Filters"))
		wantPlayed := qboolPtr(r, "IsPlayed")
		if strings.Contains(filters, "isunplayed") {
			f2 := false
			wantPlayed = &f2
		} else if strings.Contains(filters, "isplayed") {
			t2 := true
			wantPlayed = &t2
		}
		wantFav := qboolPtr(r, "IsFavorite")
		if strings.Contains(filters, "isnotfavorite") {
			f2 := false
			wantFav = &f2
		} else if strings.Contains(filters, "isfavorite") {
			t2 := true
			wantFav = &t2
		}
		typeSet := map[string]bool{}
		for _, t := range types {
			typeSet[t] = true
		}
		var out []any
		for _, ref := range refs {
			switch ref.kind {
			case "boxset":
				if typesPresent && !wantBoxSet {
					continue
				}
				if dto, err := s.boxSetDTOByID(r.Context(), ref.id, u.ID, sid); err == nil {
					if f.Search == "" || s.boxSetMatchesSearch(r.Context(), ref.id, f.Search) {
						out = append(out, dto)
					}
				}
			case "rule":
				// Same gate as boxset: a concrete item-types
				// filter without BoxSet excludes folder views.
				if typesPresent && !wantBoxSet {
					continue
				}
				if rl, err := s.ruleLibraryForEmby(r.Context(), ref.id, u.ID, true); err == nil {
					if f.Search == "" || strings.Contains(strings.ToLower(rl.Name), strings.ToLower(f.Search)) {
						out = append(out, ruleViewDTO(rl, sid))
					}
				}
			case "person":
				if person, err := s.getPerson(r.Context(), ref.id); err == nil {
					if f.Search == "" || strings.Contains(strings.ToLower(person.Name), strings.ToLower(f.Search)) {
						out = append(out, s.personDTO(person, sid))
					}
				}
			default:
				it, ok := byID[ref.id]
				if !ok {
					continue
				}
				if len(typeSet) > 0 && !typeSet[it.Type] {
					continue
				}
				if f.Search != "" && !strings.Contains(strings.ToLower(it.Name), strings.ToLower(f.Search)) &&
					!strings.Contains(strings.ToLower(it.SortName), strings.ToLower(f.Search)) {
					continue
				}
				if wantPlayed != nil && it.Played != *wantPlayed {
					continue
				}
				if wantFav != nil && it.Favorite != *wantFav {
					continue
				}
				out = append(out, s.itemDTO(r, it, sid))
			}
		}
		limit, startIdx := pageParams(r, 1000)
		total := len(out)
		if startIdx > total {
			startIdx = total
		}
		endIdx := startIdx + limit
		if endIdx > total {
			endIdx = total
		}
		page := out[startIdx:endIdx]
		if page == nil {
			page = []any{}
		}
		httpx.WriteJSON(w, 200, map[string]any{
			"Items": page, "TotalRecordCount": total, "StartIndex": startIdx,
		})
		return
	}
	// Filters=IsPlayed,IsFavorite,… and the standalone
	// IsPlayed/IsFavorite/IsResumable parameters both apply;
	// the standalone forms were silently ignored before
	// (2026-12-18 audit P2-7).
	filters := strings.ToLower(qget(r, "Filters"))
	if strings.Contains(filters, "isunplayed") {
		t := false
		f.Played = &t
	} else if strings.Contains(filters, "isplayed") {
		t := true
		f.Played = &t
	}
	if strings.Contains(filters, "isnotfavorite") {
		t := false
		f.FavoriteFilter = &t
	} else if strings.Contains(filters, "isfavorite") {
		t := true
		f.FavoriteFilter = &t
	}
	if strings.Contains(filters, "isresumable") {
		f.Resume = true
	}
	if v := qboolPtr(r, "IsPlayed"); v != nil {
		f.Played = v
	}
	if v := qboolPtr(r, "IsFavorite"); v != nil {
		f.FavoriteFilter = v
	}
	if v := qboolPtr(r, "IsResumable"); v != nil {
		if *v {
			f.Resume = true
		} else {
			f.ExcludeResume = true
		}
	}
	// Genre/Genres, Years, PersonIds (all silently ignored
	// before): comma-separated, any-of semantics.
	for _, name := range []string{"Genres", "Genre"} {
		for _, g := range strings.Split(qget(r, name), ",") {
			if g = strings.TrimSpace(g); g != "" {
				f.Genres = append(f.Genres, g)
			}
		}
	}
	for _, y := range strings.Split(qget(r, "Years"), ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(y)); err == nil && n > 0 {
			f.Years = append(f.Years, n)
		}
	}
	// Facet-Id round-trip (emby_compat.go): facet Ids are the
	// facet names, so GenreIds/YearIds/ArtistIds filter exactly
	// like Genres/Years/artist names. Studios have no backing
	// data: a studio filter matches nothing instead of being
	// silently ignored into an unfiltered library dump.
	f.Genres = append(f.Genres,
		parseFacetFilterNames(r, "GenreIds", "GenreId", "MusicGenreIds")...)
	for _, y := range parseFacetFilterNames(r, "YearIds", "YearId") {
		if n, err := strconv.Atoi(y); err == nil && n > 0 {
			f.Years = append(f.Years, n)
		}
	}
	f.Artists = parseFacetFilterNames(r,
		"ArtistIds", "ArtistId", "AlbumArtistIds", "Artists", "AlbumArtists")
	if len(parseFacetFilterNames(r, "StudioIds", "StudioId", "Studios", "Studio")) > 0 {
		_, startIdx := pageParams(r, 100)
		s.itemsResponse(w, r, []Item{}, 0, startIdx)
		return
	}
	for _, name := range []string{"PersonIds", "PersonId"} {
		for _, part := range strings.Split(qget(r, name), ",") {
			part = strings.TrimSpace(part)
			if pid, ok := parsePersonViewID(part); ok {
				f.PersonIDs = append(f.PersonIDs, pid)
			} else if pid, err := strconv.ParseInt(part, 10, 64); err == nil && pid > 0 {
				f.PersonIDs = append(f.PersonIDs, pid)
			}
		}
	}
	f.Sort = embySort(r)
	f.Limit, f.Offset = pageParams(r, 100)
	if ruleParent && wantBoxSet && len(f.Types) == 0 {
		// IncludeItemTypes=BoxSet inside a rule library: rule
		// libraries contain works, not box sets — empty, and
		// never the global collections page.
		s.itemsResponse(w, r, []Item{}, 0, f.Offset)
		return
	}
	if wantBoxSet && len(f.Types) == 0 {
		// BoxSet-only listing, scoped to the parent library
		// when one was named; search hits display/member names.
		s.embyCollectionsPage(w, r, u, f.Search, f.LibraryID, f.Limit, f.Offset)
		return
	}
	// Shelf collapse (collapse.go): marked two-part sets fold
	// into one BoxSet card whether or not the client asks;
	// CollapseBoxSetItems=true folds every collection
	// (standard Emby parameter); explicitly listing BoxSet
	// among the types injects every set without hiding
	// unmarked members. Resume listings keep the playable
	// member (collapseEligible also guards children/types).
	collapseMode := CollapseMarked
	if qbool(r, "CollapseBoxSetItems") {
		collapseMode = CollapseAll
	}
	f.ExcludeBoxSetMembers = collapseMode
	f.InjectBoxSets = collapseMode
	if wantBoxSet {
		f.InjectBoxSets = CollapseAll
	}
	items, total, err := s.listPage(r, f)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	s.itemsResponse(w, r, items, total, f.Offset)
}

func (s *Service) embyItemDetail(w http.ResponseWriter, r *http.Request, u *store.User) {
	if collID, ok := parseCollectionViewID(r.PathValue("itemId")); ok {
		// A collapsed shelf card opens here: the BoxSet DTO
		// (members ride ParentId=collection-{id}). This route
		// 404'd before, so players could not open the card.
		dto, err := s.boxSetDTOByID(r.Context(), collID, u.ID, s.ServerID(r.Context()))
		if err != nil {
			httpx.WriteJSON(w, 404, map[string]string{"error": "collection not found"})
			return
		}
		httpx.WriteJSON(w, 200, dto)
		return
	}
	if ruleID, ok := parseRuleViewID(r.PathValue("itemId")); ok {
		rl, err := s.ruleLibraryForEmby(r.Context(), ruleID, u.ID, true)
		if err != nil {
			httpx.WriteJSON(w, 404, map[string]string{"error": "规则库不存在"})
			return
		}
		httpx.WriteJSON(w, 200, ruleViewDTO(rl, s.ServerID(r.Context())))
		return
	}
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
	// Detail ids canonicalize like list rows: a season/episode
	// of a non-canonical shell must report the canonical
	// ParentId/SeriesId/SeasonId (audit P2-5).
	s.canonicalizePresentation(r.Context(), items)
	s.attachPeopleStreams(r.Context(), items, true, true)
	httpx.WriteJSON(w, 200, s.itemDTODetail(r, &items[0], s.ServerID(r.Context()), true))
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
	// Continue-watching is a video surface: music/audiobook
	// tracks never belong here (《挪威的森林》有声书混入
	// SenPlayer 继续观看， 2026-12-27), whatever types the
	// client asks for. Same口径 as the 8320 resume shelf.
	f := ItemFilter{
		UserID: u.ID, Resume: true, Sort: "played_desc",
		Limit: limit, Offset: start,
		Types: []string{ItemMovie, ItemEpisode, ItemVideo},
	}
	if types, _, present, ok := parseIncludeTypes(r); present {
		if !ok || len(types) == 0 {
			s.itemsResponse(w, r, []Item{}, 0, start)
			return
		}
		var video []string
		for _, t := range types {
			if t == ItemMovie || t == ItemEpisode || t == ItemVideo {
				video = append(video, t)
			}
		}
		if len(video) == 0 {
			s.itemsResponse(w, r, []Item{}, 0, start)
			return
		}
		f.Types = video
	}
	items, total, err := s.listPage(r, f)
	if err != nil {
		s.log.Warn("emby resume failed", "user", u.ID, "err", err)
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	s.itemsResponse(w, r, items, total, start)
}

func (s *Service) embyLatest(w http.ResponseWriter, r *http.Request, u *store.User) {
	zero := int64(0)
	limit, start := pageParams(r, 20)
	f := ItemFilter{
		UserID: u.ID, ParentID: &zero, Sort: "latest_desc",
		SkipTotal: true,
		Limit:     limit, Offset: start,
		Types: []string{ItemMovie, ItemSeries, ItemVideo,
			ItemAlbum, ItemAudiobook, ItemAudio},
	}
	types, wantBoxSet, typesPresent, typesOK := parseIncludeTypes(r)
	boxSetOnly := false
	if typesPresent {
		if !typesOK {
			httpx.WriteJSON(w, 200, []any{})
			return
		}
		if len(types) == 0 {
			// Latest BoxSets only: merge every set into a
			// movie/series/video sequence, then keep the
			// cards. Fetch wide enough that limit cards
			// survive the filter in the common case.
			boxSetOnly = true
			f.Types = []string{ItemMovie, ItemSeries, ItemVideo}
			f.Limit = min(limit+200, 1000)
		} else {
			f.Types = types
		}
		// Episodes/seasons are not top-level rows: keeping the
		// parent_id IS NULL restriction would empty the list.
		for _, t := range types {
			if t == ItemEpisode || t == ItemSeason || t == ItemAudio {
				f.ParentID = nil
			}
		}
	}
	if parent := qget(r, "ParentId"); parent != "" {
		if libID, ok := parseLibraryViewID(parent); ok && libID > 0 {
			f.LibraryID = libID
		} else if ruleID, ok := parseRuleViewID(parent); ok {
			// Latest inside a rule library: rule spec ANDs
			// with the top-level/type defaults above.
			// Absent/disabled rule -> empty, never global.
			rl, err := s.ruleLibraryForEmby(r.Context(), ruleID, u.ID, false)
			if err != nil {
				httpx.WriteJSON(w, 200, []any{})
				return
			}
			spec := rl.Rules
			f.Rule = &spec
		} else {
			httpx.WriteJSON(w, 200, []any{})
			return
		}
	}
	// Shelf collapse, same口径 as Items: marked sets fold,
	// CollapseBoxSetItems=true folds all, an explicit BoxSet
	// type injects every set.
	collapseMode := CollapseMarked
	if qbool(r, "CollapseBoxSetItems") {
		collapseMode = CollapseAll
	}
	f.ExcludeBoxSetMembers = collapseMode
	f.InjectBoxSets = collapseMode
	if wantBoxSet {
		f.InjectBoxSets = CollapseAll
	}
	items, _, err := s.listPage(r, f)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	if boxSetOnly {
		cards := items[:0]
		for _, it := range items {
			if it.Type == ItemBoxSet {
				cards = append(cards, it)
			}
		}
		if len(cards) > limit {
			cards = cards[:limit]
		}
		items = cards
	}
	// Latest returns a bare array in Emby.
	s.attachForRequest(r, items)
	sid := s.ServerID(r.Context())
	out := make([]any, 0, len(items))
	for i := range items {
		out = append(out, s.shelfDTO(r, &items[i], sid))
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
           ORDER BY `+copyPlayableRank("i")+` DESC,
                    `+episodeStateRank("i", "$1")+` DESC,
                    `+copySizeExpr("i")+` DESC, i.id) AS copy_rn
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
	limit, start := pageParams(r, 1000)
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
				     OR `+identityGroupMatch("o", "g")+`)
				   ORDER BY `+canonicalRankOrder("g", "oe")+` LIMIT 1),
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
    AND `+identityGroupMatch("x", "y")+`)`,
		a, b).Scan(&ok)
	return err == nil && ok
}

func (s *Service) embyCounts(w http.ResponseWriter, r *http.Request, u *store.User) {
	counts, statsErr := s.Stats(r.Context())
	if statsErr != nil {
		// A5: counts may be empty on failure; log instead of
		// silently advertising zeroes to players.
		s.log.Warn("emby counts stats failed", "err", statsErr)
	}
	var boxSets int
	if err := s.pool.QueryRow(r.Context(),
		`SELECT count(*) FROM collections`).Scan(&boxSets); err != nil {
		s.log.Warn("boxset count failed", "err", err)
	}
	httpx.WriteJSON(w, 200, map[string]any{
		"MovieCount": counts[ItemMovie], "SeriesCount": counts[ItemSeries],
		"EpisodeCount": counts[ItemEpisode], "VideoCount": counts[ItemVideo],
		"FolderCount": counts[ItemFolder], "BoxSetCount": boxSets,
		"AlbumCount": counts[ItemAlbum], "SongCount": counts[ItemAudio],
		"AudioBookCount": counts[ItemAudiobook],
		"ItemCount": counts[ItemMovie] + counts[ItemSeries] +
			counts[ItemEpisode] + counts[ItemVideo] +
			counts[ItemAlbum] + counts[ItemAudiobook] + counts[ItemAudio],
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
	if collID, ok := parseCollectionViewID(raw); ok {
		s.serveCollectionCover(w, r, collID)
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
	if err != nil || !it.Playable() || (it.IsStrm && it.SourcePath == "") {
		// Empty-source STRM: nothing to play, say so here
		// instead of handing out a DirectStreamUrl that 404s.
		httpx.WriteJSON(w, 404, map[string]string{"error": "item not playable"})
		return
	}
	// Preheat cloud caches for the imminent stream request
	// (115 path only / Guangya direct URL; background, deduped).
	s.warmPlaybackInfo(r, it)
	items := []Item{*it}
	s.attachPeopleStreams(r.Context(), items, false, true)
	// Every copy of a dual-root movie is a selectable source
	// here too, not just the requested/canonical one: the
	// player version picker reads PlaybackInfo, and dropping
	// the sibling silently removed the 115/光鸭 choice.
	token := extractToken(r)
	streams, _ := combinedStreams(&items[0], token)
	httpx.WriteJSON(w, 200, map[string]any{
		"MediaSources":  s.mediaSources(&items[0], token, streams),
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
	if s.serveStream(w, r, it) && r.Method == http.MethodGet {
		s.RecordPlayStartAsync(r.Context(), u.ID, it.ID, r.UserAgent())
	}
}

func (s *Service) embySessionPlaying(event string) embyHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, u *store.User) {
		var body struct {
			ItemID        string `json:"ItemId"`
			PositionTicks int64  `json:"PositionTicks"`
			RunTimeTicks  int64  `json:"RunTimeTicks"`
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
		// No RecordPlayStart here: the session declaration
		// precedes the stream GET, and counting it charged a
		// play even when the stream then failed to resolve.
		// The stream handler records after a successful
		// 302/local serve (dedup window covers both orders).
		if body.PositionTicks > 0 || event != "start" {
			_ = s.UpdateProgressWithDuration(r.Context(), u.ID, it,
				body.PositionTicks, body.RunTimeTicks, event, r.UserAgent())
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Service) embyMarkPlayed(played bool) embyHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, u *store.User) {
		id, _ := strconv.ParseInt(r.PathValue("itemId"), 10, 64)
		var datePlayed *time.Time
		if v := qget(r, "DatePlayed"); v != "" && played {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				httpx.WriteJSON(w, 400, map[string]string{"error": "invalid DatePlayed"})
				return
			}
			datePlayed = &t
		}
		if err := s.SetPlayedAt(r.Context(), u.ID, id, played, datePlayed); err != nil {
			if err == ErrNotFound {
				httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
				return
			}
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
			if err == ErrNotFound {
				httpx.WriteJSON(w, 404, map[string]string{"error": "条目不存在"})
				return
			}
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
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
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
