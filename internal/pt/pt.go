// Package pt is Tesea's NexusPHP PT module, ported in
// behaviour from Tesee's app/pt: site management (cookie login state
// stored as an encrypted setting pt_site_cookie_{id}, never returned
// by the API), multi-site torrent search with progressive per-site
// results and free-first ranking, PT subscriptions (missing episodes
// supplied by an injected callback, greedy coverage selection with a
// free bonus and a min-seeders filter), daily attendance check-in
// (idempotent per site+day) and qBittorrent push (category tesee,
// HTTP 409 counts as already pushed).
//
// Write paths stay gated: Push and
// Checkin take an explicit enabled flag from the caller (wire it to
// Service.WriteEnabled, which reads cloud_write_enabled, default
// off), so nothing here can double-push or double-check-in while
// Tesee is still the live writer. Search and candidate selection are
// read-only and always allowed (演练模式).
package pt

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Setting keys.
const (
	// KeyEnabled is the master PT switch (search, subscription
	// polling, check-in and push). Default on; set to 0 to pause
	// the whole PT module without deleting sites/subscriptions.
	KeyEnabled = "pt_enabled"
	// KeyWriteEnabled gates every PT write path (push, check-in).
	KeyWriteEnabled = "cloud_write_enabled"
	// KeyMinSeeders is the default seeders floor for subscriptions.
	KeyMinSeeders = "pt_min_seeders"
	// KeyFreeFirst toggles the free bonus in candidate scoring.
	KeyFreeFirst = "pt_free_first"
)

// CookieKey is the settings key holding a site's login cookie
// (stored encrypted via store.Settings.SetSecret).
func CookieKey(siteID int64) string { return fmt.Sprintf("pt_site_cookie_%d", siteID) }

// ErrWriteDisabled is returned by write paths while the caller-side
// gate (cloud_write_enabled) is off.
var ErrWriteDisabled = errors.New("pt: write paths disabled (cloud_write_enabled=0)")

// ErrDisabled is returned while the master PT switch is off.
var ErrDisabled = errors.New("PT 已关闭（可在 PT 页面重新开启）")

// ErrInvalid marks caller-input validation failures (admin API
// maps it to 400 instead of 500).
var ErrInvalid = errors.New("pt: 输入无效")

// ErrAlreadyPushed marks a torrent qBittorrent already has (HTTP
// 409 on add); callers treat it as success.
var ErrAlreadyPushed = errors.New("pt: torrent already in qBittorrent")

const defaultUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// Site is one NexusPHP site row (pt_sites). The cookie itself is
// never part of this struct; HasCookie only reports presence.
type Site struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	BaseURL   string    `json:"base_url"`
	Enabled   bool      `json:"enabled"`
	HasCookie bool      `json:"has_cookie"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Torrent is one parsed search result row.
type Torrent struct {
	ID            string `json:"id"` // NexusPHP torrent id
	SiteID        int64  `json:"site_id"`
	SiteName      string `json:"site_name"`
	Title         string `json:"title"`
	Subtitle      string `json:"subtitle,omitempty"`
	SizeBytes     int64  `json:"size_bytes"`
	SizeText      string `json:"size_text,omitempty"`
	Seeders       int    `json:"seeders"`
	Leechers      int    `json:"leechers"`
	Completed     int    `json:"completed"`
	AddedAt       string `json:"added_at,omitempty"` // "2006-01-02 15:04:05" as shown by the site
	Free          bool   `json:"free"`
	FreeKind      string `json:"free_kind,omitempty"` // "free" | "2xfree"
	Promo         string `json:"promo,omitempty"`     // 免费 / 2x免费 / 50% 优惠
	FreeRemaining string `json:"free_remaining,omitempty"`
	DetailURL     string `json:"detail_url"`
	DownloadURL   string `json:"download_url"`
}

// SiteResult is one site's slice of a multi-site search, delivered
// progressively by SearchStream as each site answers. Err is a
// human-readable, cookie-free message; empty means success (zero
// torrents is still success).
type SiteResult struct {
	Site     Site      `json:"site"`
	Torrents []Torrent `json:"torrents"`
	Err      string    `json:"error,omitempty"`
}

// MissingFunc reports the episodes a PT subscription still lacks
// (media library + already-pushed accounting lives with the caller,
// e.g. mediaserver). Returning an empty slice means complete. A
// movie subscription may return []int{0} while not yet owned.
type MissingFunc func(ctx context.Context, sub PTSub) ([]int, error)

// Service is the PT module. Store/Settings may be nil for pure
// parsing/search-over-explicit-sites use; DB-backed methods then
// return an error. The zero value is usable with defaults.
type Service struct {
	Store    *store.Store
	Settings *store.Settings

	// HTTPClient for site requests; nil builds a default client
	// (per-site context timeout still applies).
	HTTPClient *http.Client
	// SiteTimeout bounds one site's search request (default 6s).
	SiteTimeout time.Duration
	// CheckinTimeout bounds ONE attendance request (default 15s;
	// a check-in dance is up to 3 requests). Without it a hung
	// site could stall the whole pt-checkin job to its timeout.
	CheckinTimeout time.Duration
	// RequestInterval spaces sequential site requests (check-in,
	// subscription pushes) to stay polite; New sets 1s.
	RequestInterval time.Duration
	// QB receives pushes; nil disables Push execution.
	QB QBAdder
	// Missing supplies missing episodes for subscription checks.
	Missing MissingFunc
	// Now / Location drive check-in dates and scheduling; Location
	// defaults to Asia/Shanghai (fixed UTC+8, no tzdata needed).
	Now      func() time.Time
	Location *time.Location
	Logger   *slog.Logger
}

// New builds a Service wired to the store and settings.
func New(st *store.Store, settings *store.Settings) *Service {
	return &Service{
		Store: st, Settings: settings,
		SiteTimeout:     6 * time.Second,
		CheckinTimeout:  15 * time.Second,
		RequestInterval: time.Second,
	}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) location() *time.Location {
	if s.Location != nil {
		return s.Location
	}
	return time.FixedZone("Asia/Shanghai", 8*3600)
}

func (s *Service) siteTimeout() time.Duration {
	if s.SiteTimeout > 0 {
		return s.SiteTimeout
	}
	return 6 * time.Second
}

func (s *Service) checkinTimeout() time.Duration {
	if s.CheckinTimeout > 0 {
		return s.CheckinTimeout
	}
	return 15 * time.Second
}

func (s *Service) httpClient() *http.Client {
	if s.HTTPClient != nil {
		return s.HTTPClient
	}
	// Per-request ctx timeouts (site/checkin) bound normal
	// calls; this is the backstop so a hung site connection
	// cannot wedge a search/check-in goroutine forever.
	return httpx.NewClient(30 * time.Second)
}

func (s *Service) log() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// Enabled reports the master PT switch (pt_enabled, default on).
// A nil Settings (pure parsing/search tests) counts as enabled.
func (s *Service) Enabled(ctx context.Context) bool {
	if s.Settings == nil {
		return true
	}
	v, err := s.Settings.Get(ctx, KeyEnabled, "1")
	if err != nil {
		// Fail closed: a settings read failure must not resurrect
		// PT while the master switch is off (暂时关闭).
		s.log().Warn("pt: settings read failed, treating PT as disabled", "err", err)
		return false
	}
	// Garbage stored value fails closed too: only an explicit
	// truthy spelling enables PT (unset already defaulted to
	// "1" above, so first-run behaviour is unchanged).
	if !boolx.Parse(v, false) {
		if v != "" && v != "0" {
			s.log().Warn("pt: pt_enabled value not truthy, treating PT as disabled", "value", v)
		}
		return false
	}
	return true
}

// WriteEnabled reports the cloud_write_enabled gate.
// Pass the result to Push/Checkin.
func (s *Service) WriteEnabled(ctx context.Context) bool {
	if s.Settings == nil {
		return false
	}
	v, _ := s.Settings.Get(ctx, KeyWriteEnabled, "0")
	return boolx.Parse(v, false)
}

func (s *Service) cookie(ctx context.Context, siteID int64) string {
	if s.Settings == nil || siteID == 0 {
		return ""
	}
	v, _ := s.Settings.Get(ctx, CookieKey(siteID), "")
	return strings.TrimSpace(v)
}

// NormalizeBaseURL trims and scheme-completes a site base URL,
// mirroring Tesee (bare domain → https).
func NormalizeBaseURL(raw string) string {
	text := strings.TrimRight(strings.TrimSpace(raw), "/")
	if text != "" && !strings.HasPrefix(text, "http://") && !strings.HasPrefix(text, "https://") {
		text = "https://" + text
	}
	return text
}

func (s *Service) sleepInterval(ctx context.Context) {
	if s.RequestInterval <= 0 {
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(s.RequestInterval):
	}
}
