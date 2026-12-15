// Package tools is the execution backend for the two admin tool
// pages that were placeholders: subtitle completion (字幕补全,
// OpenSubtitles) and 115 rapid upload (115 秒传). It mirrors the
// Tesee semantics (app/mp/subtitles.py, app/rapid.py) against
// Tesea's own tables: subtitle_completion_records (v11) and
// rapid_tasks/rapid_runs/rapid_history/rapid_states (v12).
//
// Gating: every endpoint sits behind the admin cookie auth
// (RequireAuth, same as the rest of the admin API). Read/scan/list
// endpoints are always available; execution endpoints (subtitle
// fill, rapid run/retry) additionally require
// cloud_write_enabled=1 and refuse with 423 while it is off, so a
// parallel-running instance can never double-execute writes.
// Credentials come from settings secrets (opensubtitles_api_key /
// opensubtitles_password / p115_cookie, encrypted at rest) and are
// never returned or logged; a missing credential is an explicit
// error, never a fabricated success.
package tools

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/internal/boolx"
	"github.com/cpx8906115/Tesee/internal/drives"
	"github.com/cpx8906115/Tesee/internal/httpx"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Setting keys read by this package.
const (
	KeyWriteEnabled        = "cloud_write_enabled"
	KeyOpenSubtitlesAPIKey = "opensubtitles_api_key"
	KeyOpenSubtitlesUser   = "opensubtitles_username"
	KeyOpenSubtitlesPass   = "opensubtitles_password"
	KeySubtitleProvider    = "subtitle_provider"
	KeySubtitleLanguages   = "subtitle_languages"
	KeySubtitleDailyMax    = "subtitle_daily_max"
	KeySubtitleIntervalSec = "subtitle_interval_sec"
	KeyP115Cookie          = "p115_cookie"
)

// MaxSubtitleBatch is the hard per-request subtitle fill cap
// （补全一批最多 20 条）, independent of the daily budget setting.
const MaxSubtitleBatch = 20

// RapidClient is the 115 surface the rapid executor needs. The
// production adapter wraps drives.P115; tests inject a fake.
type RapidClient interface {
	CheckLogin(ctx context.Context) (drives.AccountStatus, error)
	ListDir(ctx context.Context, cid string) ([]drives.Entry, error)
	Mkdir(ctx context.Context, pid, name string) (string, error)
	// UploadFile hashes (or reuses opts.Hashed), rapid-inits with
	// status-7 challenge handling, and OSS-uploads on a miss
	// unless opts.RapidOnly (then Mode=need_upload, no OSS).
	UploadFile(ctx context.Context, path, pid string, opts drives.UploadOptions) (drives.UploadResult, error)
}

type p115Adapter struct{ client *drives.P115 }

func (a p115Adapter) CheckLogin(ctx context.Context) (drives.AccountStatus, error) {
	return a.client.CheckLogin(ctx)
}
func (a p115Adapter) ListDir(ctx context.Context, cid string) ([]drives.Entry, error) {
	return a.client.ListDir(ctx, cid, drives.PriorityBatch)
}
func (a p115Adapter) Mkdir(ctx context.Context, pid, name string) (string, error) {
	return a.client.Mkdir(ctx, pid, name)
}
func (a p115Adapter) UploadFile(ctx context.Context, path, pid string, opts drives.UploadOptions) (drives.UploadResult, error) {
	return a.client.UploadFile(ctx, path, pid, opts)
}

// Options carries test seams; zero values are production defaults.
type Options struct {
	// OpenSubtitlesBaseURL overrides the official API base
	// (tests point it at an httptest server).
	OpenSubtitlesBaseURL string
	// HTTPClient overrides the client used for OpenSubtitles.
	HTTPClient *http.Client
	// RapidClientFactory builds the 115 client from the saved
	// cookie secret; nil uses drives.NewP115. A factory returning
	// (nil, nil) means "115 未登录".
	RapidClientFactory func(cookie string) (RapidClient, error)
	// DataDir is the fallback home for downloaded subtitles whose
	// media directory is not writable ($TESEA_DATA_DIR/subtitles,
	// else ./data/subtitles).
	DataDir string
	// RunRapidSync executes rapid runs inline instead of in a
	// goroutine (tests; production runs async and the client
	// polls task status).
	RunRapidSync bool
}

type Service struct {
	st       *store.Store
	settings *store.Settings
	opts     Options

	// fillMu serializes subtitle fill executions (batch or single):
	// OpenSubtitles quota + record ordering stay sane.
	fillMu sync.Mutex
	// rapidMu guards rapidRunning (task ids executing in-process).
	rapidMu      sync.Mutex
	rapidRunning map[int64]bool
}

func New(st *store.Store, settings *store.Settings, opts Options) *Service {
	if opts.DataDir == "" {
		dir := os.Getenv("TESEA_DATA_DIR")
		if dir == "" {
			dir = "./data"
		}
		opts.DataDir = filepath.Join(dir, "subtitles")
	}
	return &Service{st: st, settings: settings, opts: opts,
		rapidRunning: map[int64]bool{}}
}

// WriteEnabled reports the cloud_write_enabled gate (default off).
func (s *Service) WriteEnabled(ctx context.Context) bool {
	v, _ := s.settings.Get(ctx, KeyWriteEnabled, "0")
	return boolx.Parse(v, false)
}

func (s *Service) setting(ctx context.Context, key, def string) string {
	v, _ := s.settings.Get(ctx, key, def)
	return strings.TrimSpace(v)
}

func (s *Service) settingInt(ctx context.Context, key string, def int) int {
	if n, err := strconv.Atoi(s.setting(ctx, key, "")); err == nil {
		return n
	}
	return def
}

// requireWrite refuses execution while the write gate is closed.
// 423 Locked matches cloudsvc's refusal for write endpoints.
func (s *Service) requireWrite(w http.ResponseWriter, r *http.Request) bool {
	if s.WriteEnabled(r.Context()) {
		return true
	}
	httpx.WriteJSON(w, http.StatusLocked, map[string]any{
		"error":       "写路径未开启（cloud_write_enabled=0），执行被拒绝",
		"cloud_write": false,
	})
	return false
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	httpx.WriteJSON(w, status, map[string]string{"error": msg})
}

func limitParam(r *http.Request, def, max int) int {
	n, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// RegisterAdmin mounts the subtitle + rapid admin APIs. All routes
// go through requireAuth; execution routes also check the write
// gate inside their handlers (so the refusal can carry context).
func (s *Service) RegisterAdmin(mux *http.ServeMux, requireAuth func(http.Handler) http.Handler) {
	reg := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, requireAuth(fn))
	}
	// Subtitles （字幕补全）.
	reg("GET /api/subtitles/status", s.subtitleStatus)
	reg("POST /api/subtitles/scan", s.subtitleScan)
	reg("POST /api/subtitles/fill", s.subtitleFill)
	reg("POST /api/subtitles/fill-batch", s.subtitleFillBatch)
	reg("GET /api/subtitles/records", s.subtitleRecords)
	// 115 rapid upload （秒传）.
	reg("GET /api/rapid/tasks", s.rapidListTasks)
	reg("POST /api/rapid/tasks", s.rapidCreateTask)
	reg("GET /api/rapid/tasks/{id}", s.rapidGetTask)
	reg("POST /api/rapid/tasks/{id}/run", s.rapidRunTask)
	reg("POST /api/rapid/tasks/{id}/retry", s.rapidRetryTask)
	reg("GET /api/rapid/tasks/{id}/runs", s.rapidListRuns)
	reg("GET /api/rapid/tasks/{id}/history", s.rapidListHistory)
}

// rapidClient builds the 115 client from the cookie secret. A
// missing cookie is an explicit error, never a silent skip.
func (s *Service) rapidClient(ctx context.Context) (RapidClient, error) {
	cookie := s.setting(ctx, KeyP115Cookie, "")
	if s.opts.RapidClientFactory != nil {
		return s.opts.RapidClientFactory(cookie)
	}
	if cookie == "" {
		return nil, errP115NotLoggedIn
	}
	return p115Adapter{client: drives.NewP115(drives.P115Config{Cookie: cookie})}, nil
}

var errP115NotLoggedIn = &toolsError{msg: "115 未登录（p115_cookie 未配置）"}

type toolsError struct{ msg string }

func (e *toolsError) Error() string { return e.msg }

// todayStartShanghai is the local-day boundary for filled-today
// accounting (Asia/Shanghai, matching the rest of Tesea).
func todayStartShanghai() time.Time {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.Local
	}
	now := time.Now().In(loc)
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
}
