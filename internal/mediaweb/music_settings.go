package mediaweb

// 8360 音乐设置 (2026-12-22 用户): scrape source/rate
// switches, cover/lyrics retry, Navidrome compat and Emby
// music-library visibility. Admin only; guest read-only
// never reaches these handlers.
import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

type musicSettingsView struct {
	ScrapeEnabled     bool   `json:"scrape_enabled"`
	BatchPerMinute    int    `json:"batch_per_minute"`
	DomesticEnabled   bool   `json:"domestic_enabled"`
	ForeignEnabled    bool   `json:"foreign_enabled"`
	LyricsPrefetch    bool   `json:"lyrics_prefetch_enabled"`
	AvatarEnabled     bool   `json:"avatar_enabled"`
	SourcePriority    string `json:"source_priority"`
	LyricsSource      string `json:"lyrics_source"`
	CompilationScrape bool   `json:"compilation_scrape_enabled"`
	NeteaseEnabled    bool   `json:"netease_enabled"`
	QQEnabled         bool   `json:"qq_enabled"`
	KugouEnabled      bool   `json:"kugou_enabled"`
	ItunesEnabled     bool   `json:"itunes_enabled"`
	DeezerEnabled     bool   `json:"deezer_enabled"`
	MusicBrainzOn     bool   `json:"musicbrainz_enabled"`
	NavidromeOn       bool   `json:"navidrome_enabled"`
	EmbyHideMusic     bool   `json:"emby_hide_music_library"`
}

func (d Deps) musicSettings(w http.ResponseWriter, r *http.Request) musicSettingsView {
	cfg := d.Media.MusicSettings(r.Context())
	nav, _ := d.Settings.Get(r.Context(), "navidrome_enabled", "1")
	hide, _ := d.Settings.Get(r.Context(), "emby_hide_music_library", "1")
	return musicSettingsView{
		ScrapeEnabled: cfg.ScrapeEnabled, BatchPerMinute: cfg.BatchPerMinute,
		DomesticEnabled: cfg.DomesticEnabled, ForeignEnabled: cfg.ForeignEnabled,
		LyricsPrefetch: cfg.LyricsPrefetch, AvatarEnabled: cfg.AvatarEnabled,
		SourcePriority: cfg.SourcePriority, LyricsSource: cfg.LyricsSource,
		CompilationScrape: cfg.CompilationScrape,
		NeteaseEnabled:    cfg.NeteaseEnabled, QQEnabled: cfg.QQEnabled,
		KugouEnabled: cfg.KugouEnabled, ItunesEnabled: cfg.ItunesEnabled,
		DeezerEnabled: cfg.DeezerEnabled, MusicBrainzOn: cfg.MusicBrainzOn,
		NavidromeOn: nav != "0", EmbyHideMusic: hide != "0",
	}
}

func (d Deps) adminOnly(fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if u := auth.UserFromContext(r.Context()); u == nil || !u.IsAdmin {
			httpx.WriteJSON(w, 403, map[string]string{"error": "仅管理员可改音乐设置"})
			return
		}
		fn(w, r)
	}
}

func (d Deps) handleMusicSettingsGet(w http.ResponseWriter, r *http.Request) {
	run, log := mediaserver.MusicScrapeStatus()
	httpx.WriteJSON(w, 200, map[string]any{
		"settings": d.musicSettings(w, r),
		"scrape":   d.Media.MusicScrapeStats(r.Context()),
		"stats":    d.Media.MusicLibraryStats(r.Context()),
		"run":      run,
		"log":      log,
	})
}

// handleMusicScrapeStatus is the lightweight poll target
// while a manual scrape runs (progress + fresh coverage).
func (d Deps) handleMusicScrapeStatus(w http.ResponseWriter, r *http.Request) {
	run, log := mediaserver.MusicScrapeStatus()
	httpx.WriteJSON(w, 200, map[string]any{
		"run": run, "log": log,
		"scrape": d.Media.MusicScrapeStats(r.Context()),
		"stats":  d.Media.MusicLibraryStats(r.Context()),
	})
}

func (d Deps) handleMusicScrapeNow(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Section string `json:"section"`
		Rounds  int    `json:"rounds"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in)
	if in.Rounds == 0 {
		in.Rounds = 1
	}
	run, started := d.Media.StartMusicScrape(in.Section, in.Rounds)
	httpx.WriteJSON(w, 200, map[string]any{"run": run, "started": started})
}

func (d Deps) handleMusicScrapeStop(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, 200, map[string]any{"run": mediaserver.StopMusicScrape()})
}

func (d Deps) handleMusicCacheClear(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Kind string `json:"kind"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		httpx.WriteJSON(w, 400, map[string]string{"error": "请求格式错误"})
		return
	}
	n, err := d.Media.ClearMusicCache(r.Context(), in.Kind)
	if err != nil {
		httpx.WriteJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{"cleared": n})
}

func (d Deps) handleMusicSettingsPost(w http.ResponseWriter, r *http.Request) {
	var in musicSettingsView
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		httpx.WriteJSON(w, 400, map[string]string{"error": "请求格式错误"})
		return
	}
	if in.BatchPerMinute < 10 || in.BatchPerMinute > 200 {
		httpx.WriteJSON(w, 400, map[string]string{"error": "每分钟批次需在 10–200 之间"})
		return
	}
	if in.SourcePriority != "domestic_first" && in.SourcePriority != "foreign_first" {
		in.SourcePriority = "domestic_first"
	}
	switch in.LyricsSource {
	case "domestic_first", "lrclib_first", "domestic_only", "lrclib_only":
	default:
		in.LyricsSource = "domestic_first"
	}
	b := func(v bool) string {
		if v {
			return "1"
		}
		return "0"
	}
	kv := map[string]string{
		"media_music_scrape_enabled":       b(in.ScrapeEnabled),
		"music_scrape_batch":               strconv.Itoa(in.BatchPerMinute),
		"music_scrape_domestic_enabled":    b(in.DomesticEnabled),
		"music_scrape_foreign_enabled":     b(in.ForeignEnabled),
		"music_lyrics_prefetch_enabled":    b(in.LyricsPrefetch),
		"music_avatar_enabled":             b(in.AvatarEnabled),
		"music_source_priority":            in.SourcePriority,
		"music_lyrics_source":              in.LyricsSource,
		"music_compilation_scrape_enabled": b(in.CompilationScrape),
		"music_src_netease_enabled":        b(in.NeteaseEnabled),
		"music_src_qq_enabled":             b(in.QQEnabled),
		"music_src_kugou_enabled":          b(in.KugouEnabled),
		"music_src_itunes_enabled":         b(in.ItunesEnabled),
		"music_src_deezer_enabled":         b(in.DeezerEnabled),
		"music_src_musicbrainz_enabled":    b(in.MusicBrainzOn),
		"navidrome_enabled":                b(in.NavidromeOn),
		"emby_hide_music_library":          b(in.EmbyHideMusic),
	}
	for k, v := range kv {
		if err := d.Settings.Set(r.Context(), k, v); err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "保存失败"})
			return
		}
	}
	httpx.WriteJSON(w, 200, map[string]any{"settings": d.musicSettings(w, r)})
}

func (d Deps) handleMusicRetryCovers(w http.ResponseWriter, r *http.Request) {
	n, err := d.Media.RetryMusicCovers(r.Context())
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "重试排队失败"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{"requeued": n})
}

func (d Deps) handleMusicRetryLyrics(w http.ResponseWriter, r *http.Request) {
	n, err := d.Media.RetryMusicLyrics(r.Context())
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "清理失败"})
		return
	}
	httpx.WriteJSON(w, 200, map[string]any{"cleared": n})
}

// navidromeGate honours the 8360 Navidrome/Subsonic switch.
func (d Deps) navidromeGate(fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if v, _ := d.Settings.Get(r.Context(), "navidrome_enabled", "1"); v == "0" {
			httpx.WriteJSON(w, 403, map[string]string{"error": "Navidrome 接口已在音乐设置中关闭"})
			return
		}
		fn(w, r)
	}
}
