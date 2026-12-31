package settingsapi

// C组 (2026-12-26 设置架构优化): extension status cards.
// GET /api/settings/ext-status aggregates every external
// service the settings page manages — HDHaven/聚影/TMDB/AI/
// qB/TG/OpenSubtitles plus the two drives — judged by real
// probes (profile/login calls), not credential presence:
//
//   - state: ok（已登录）/ expired（已过期）/ unconfigured（未设置）
//     / unknown（待确认）
//   - last_ok_at / consecutive_failures / last_error per row
//   - HDHaven/聚影 balance + points spent today (unlock ledger)
//   - OpenSubtitles fills today vs subtitle_daily_max
//   - drive space usage when the probe reports it （光鸭 assets;
//     115 has no verified space endpoint — reported unknown,
//     never guessed)
//
// Probes are cached with backoff (probeCache below): success
// is trusted 5m, failures back off 1m doubling to 30m, so
// opening the settings page never hammers upstream （风控）.
// Past the TTL the handler is stale-while-revalidate: it
// returns the last judgement immediately and refreshes in the
// background (singleflight per kind), because a cold probe
// round costs ~6s on the NAS （聚影 key+profile are two serial
// 6s-paced requests) and must never block the settings page
// (2026-12-27 「设置打开很慢」: ext-status 6.2s in the access
// log, first paint waited on it). Only a kind never probed
// since boot probes synchronously. The manual
// 测试 buttons (POST /api/settings/probe) force a fresh probe
// and refresh the same cache.

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/unlock"
)

// DriveHealth is the drive row input supplied by cloudsvc
// (probe-judged drive_health; settingsapi cannot import
// cloudsvc without a cycle, so server.go adapts it).
type DriveHealth struct {
	State               string
	Message             string
	ConsecutiveFailures int
	LastOKAt            string
	UsedBytes           int64
	TotalBytes          int64
}

// DriveHealthFunc returns probe-judged health for p115/guangya.
type DriveHealthFunc func(ctx context.Context) map[string]DriveHealth

type extRow struct {
	Kind                string `json:"kind"`
	Name                string `json:"name"`
	State               string `json:"state"` // ok|expired|unconfigured|unknown
	Message             string `json:"message"`
	LastOKAt            string `json:"last_ok_at,omitempty"`
	ConsecutiveFailures int    `json:"consecutive_failures,omitempty"`
	LastError           string `json:"last_error,omitempty"`
	Balance             *int   `json:"balance,omitempty"`
	SpentToday          *int   `json:"spent_today,omitempty"`
	UsageToday          *int   `json:"usage_today,omitempty"`
	UsageMax            *int   `json:"usage_max,omitempty"`
	UsedBytes           int64  `json:"used_bytes,omitempty"`
	TotalBytes          int64  `json:"total_bytes,omitempty"`
	Anchor              string `json:"anchor"` // settings group slug for 去配置/重新登录
	// Cached/CheckedAt mark probe-cache rows and when the
	// judgement was actually probed (stale-while-revalidate
	// rows keep their honest probe time).
	Cached    bool   `json:"cached,omitempty"`
	CheckedAt string `json:"checked_at,omitempty"`
}

// --- probe cache with backoff -------------------------------------

type probeCacheEntry struct {
	res      probeResult
	at       time.Time
	failures int
	lastOK   time.Time
}

var extProbeCache = struct {
	mu         sync.Mutex
	m          map[string]*probeCacheEntry
	refreshing map[string]bool // SWR background refresh in flight
}{m: map[string]*probeCacheEntry{}, refreshing: map[string]bool{}}

// probeTTL: success 5m; failure backoff 1m,2m,4m... cap 30m.
func probeTTL(e *probeCacheEntry) time.Duration {
	if e.res.State == "ok" {
		return 5 * time.Minute
	}
	d := time.Minute << min(e.failures, 5)
	if d > 30*time.Minute {
		d = 30 * time.Minute
	}
	return d
}

// cachedProbe runs run() unless a fresh cached result exists
// (force bypasses). It maintains failure streaks/lastOK.
func cachedProbe(kind string, force bool, run func() probeResult) probeResult {
	extProbeCache.mu.Lock()
	e := extProbeCache.m[kind]
	extProbeCache.mu.Unlock()
	if !force && e != nil && time.Since(e.at) < probeTTL(e) {
		return e.res
	}
	res := run()
	extProbeCache.mu.Lock()
	defer extProbeCache.mu.Unlock()
	e = extProbeCache.m[kind]
	if e == nil {
		e = &probeCacheEntry{}
		extProbeCache.m[kind] = e
	}
	e.res = res
	e.at = time.Now()
	if res.State == "ok" {
		e.failures = 0
		e.lastOK = e.at
	} else if res.State != "unconfigured" {
		e.failures++
	}
	res.LastOKAt = ""
	if !e.lastOK.IsZero() {
		res.LastOKAt = e.lastOK.Format(time.RFC3339)
	}
	res.ConsecutiveFailures = e.failures
	e.res = res
	return res
}

// probeSWR is the ext-status read path: fresh cache and
// stale cache both answer immediately (stale kicks off one
// background refresh per kind); only a cold cache probes
// synchronously. Returns the result and when it was
// actually probed, so CheckedAt stays honest for stale rows.
func probeSWR(ctx context.Context, kind string,
	run func(context.Context) probeResult) (probeResult, time.Time) {
	extProbeCache.mu.Lock()
	e := extProbeCache.m[kind]
	if e != nil {
		res, at := e.res, e.at
		stale := time.Since(at) >= probeTTL(e)
		start := stale && !extProbeCache.refreshing[kind]
		if start {
			extProbeCache.refreshing[kind] = true
		}
		extProbeCache.mu.Unlock()
		if start {
			go func() {
				defer func() {
					extProbeCache.mu.Lock()
					delete(extProbeCache.refreshing, kind)
					extProbeCache.mu.Unlock()
				}()
				bg, cancel := context.WithTimeout(
					context.Background(), 30*time.Second)
				defer cancel()
				cachedProbe(kind, true, func() probeResult {
					return run(bg)
				})
			}()
		}
		return res, at
	}
	extProbeCache.mu.Unlock()
	res := cachedProbe(kind, false, func() probeResult { return run(ctx) })
	extProbeCache.mu.Lock()
	at := time.Now()
	if e := extProbeCache.m[kind]; e != nil {
		at = e.at
	}
	extProbeCache.mu.Unlock()
	return res, at
}

func probeCacheSnapshot(kind string) (failures int, lastOK string) {
	extProbeCache.mu.Lock()
	defer extProbeCache.mu.Unlock()
	if e := extProbeCache.m[kind]; e != nil {
		if !e.lastOK.IsZero() {
			lastOK = e.lastOK.Format(time.RFC3339)
		}
		return e.failures, lastOK
	}
	return 0, ""
}

// --- real HDHaven/聚影 profile probes --------------------------------

func probeHDHavenProfile(ctx context.Context, get func(string) string) probeResult {
	appKey, token := get("hdhaven_app_key"), get("hdhaven_access_token")
	if appKey == "" || token == "" {
		return probeResult{State: "unconfigured", Message: "HDHaven 未设置（需应用密钥+访问令牌）"}
	}
	client := unlock.NewHDHaven(appKey, token)
	if base := get("hdhaven_api_base"); base != "" {
		client.BaseURL = base
	}
	prof, err := client.Profile(ctx)
	if err != nil {
		return profileErrResult("HDHaven", err)
	}
	bal := prof.Points
	name := prof.Nickname
	if name == "" {
		name = "已登录"
	}
	return probeResult{OK: true, State: "ok", Balance: &bal,
		Message: "HDHaven 已登录（" + name + "），余额 " + strconv.Itoa(bal) + " 分"}
}

func probeJyingProfile(ctx context.Context, settings *store.Settings, get func(string) string) probeResult {
	token, apiKey := get("jying_token"), get("jying_api_key")
	if token == "" && apiKey == "" {
		return probeResult{State: "unconfigured", Message: "聚影未设置"}
	}
	client := unlock.NewJying(token)
	client.APIKey = apiKey
	if host := get("jying_host"); host != "" {
		client.BaseURL = host
	}
	if settings != nil {
		client.OnTokenRefresh = func(tok string) {
			bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := settings.SetSecret(bg, "jying_token", tok); err != nil {
				slog.Default().Warn("jying token rotation: 落盘失败，令牌将在过期后失效", "err", err)
			}
		}
	}
	// Judge the personal API Key on its compliant read endpoint
	// first: the key does not authenticate /api/app/profile/, and
	// an expired login token must not mark the whole service
	// expired while query/check-in via the key still work
	// (2026-12-27: key search ok, profile 401, card showed 已过期）.
	var keyErr error
	keyOK := false
	if apiKey != "" {
		keyErr = client.ProbeAPIKey(ctx)
		keyOK = keyErr == nil
		if keyErr != nil && unlock.AsError(keyErr).Kind == unlock.KindThrottle {
			return profileErrResult("聚影", keyErr)
		}
	}
	if token == "" {
		if keyOK {
			return probeResult{OK: true, State: "ok",
				Message: "聚影个人 API Key 正常（可查询/签到）；未设置登录令牌，解锁需登录"}
		}
		return profileErrResult("聚影", keyErr)
	}
	prof, err := client.Profile(ctx)
	if err != nil {
		if keyOK {
			// Query/check-in work; only unlock (token surface)
			// is dead. Unknown, not expired — no need to
			// re-login just to search.
			return probeResult{State: "unknown",
				Message: "聚影个人 API Key 正常（可查询/签到）；登录令牌已失效，解锁前需重新登录"}
		}
		return profileErrResult("聚影", err)
	}
	bal := prof.Points
	name := prof.Nickname
	if name == "" {
		name = "已登录"
	}
	msg := "聚影已登录（" + name + "），余额 " + strconv.Itoa(bal) + " 分"
	if apiKey != "" && !keyOK {
		msg += "；个人 API Key 异常（" + unlock.AsError(keyErr).Message + "）"
	}
	return probeResult{OK: true, State: "ok", Balance: &bal, Message: msg}
}

// profileErrResult judges a probe failure: only an explicit
// auth error （明确 401/auth code) is expired; throttle/429/
// suspension and network failures are unknown — never make the
// operator re-login for a rate limit. The upstream message rides
// along so the card shows the actual reason.
func profileErrResult(name string, err error) probeResult {
	e := unlock.AsError(err)
	detail := e.Message
	if e.Code != "" {
		detail += "（" + e.Code + "）"
	}
	switch e.Kind {
	case unlock.KindAuth, unlock.KindNotConfigured:
		return probeResult{State: "expired",
			Message: name + " 登录已过期，请重新登录：" + detail}
	case unlock.KindThrottle:
		msg := name + " 接口限流/暂停，稍后再试：" + detail
		if !e.CooldownUntil.IsZero() {
			msg += "（恢复 " + e.CooldownUntil.Format("01-02 15:04:05") + "）"
		}
		return probeResult{State: "unknown", Message: msg}
	default:
		return probeResult{State: "unknown",
			Message: name + " 状态待确认（接口异常）：" + detail}
	}
}

// --- ext-status handler ----------------------------------------------

func todayStartShanghai() time.Time {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.Local
	}
	now := time.Now().In(loc)
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
}

// ExtStatusHandler serves GET /api/settings/ext-status.
// pool may be nil (ledger/usage rows then omit numbers);
// driveHealth may be nil (drive rows report unknown).
// Reads go through probeSWR (stale-while-revalidate), so
// the settings page never waits on upstream probing.
func ExtStatusHandler(settings *store.Settings, pool *pgxpool.Pool,
	driveHealth DriveHealthFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		getFor := func(c context.Context) func(string) string {
			return func(key string) string {
				if settings == nil {
					return ""
				}
				v, _ := settings.Get(c, key, "")
				return strings.TrimSpace(v)
			}
		}
		get := getFor(ctx)
		var rows []extRow
		var mu sync.Mutex
		var wg sync.WaitGroup
		add := func(row extRow) {
			mu.Lock()
			rows = append(rows, row)
			mu.Unlock()
		}
		probeRow := func(kind, name, anchor string,
			run func(context.Context) probeResult) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, at := probeSWR(ctx, kind, run)
				row := extRow{Kind: kind, Name: name, State: res.State,
					Message: res.Message, Anchor: anchor, Balance: res.Balance,
					LastOKAt: res.LastOKAt, ConsecutiveFailures: res.ConsecutiveFailures,
					Cached: true, CheckedAt: at.Format(time.RFC3339)}
				if res.State != "ok" && res.State != "unconfigured" {
					row.LastError = res.Message
				}
				add(row)
			}()
		}
		probeRow("hdhaven", "HDHaven", "sources", func(c context.Context) probeResult {
			return probeHDHavenProfile(c, getFor(c))
		})
		probeRow("jying", "聚影", "sources", func(c context.Context) probeResult {
			return probeJyingProfile(c, settings, getFor(c))
		})
		probeRow("tmdb", "TMDB", "media", func(c context.Context) probeResult {
			return probeTMDB(c, getFor(c))
		})
		probeRow("ai", "AI 助手", "media", func(c context.Context) probeResult {
			return probeAI(c, getFor(c))
		})
		probeRow("qb", "qBittorrent", "cloud", func(c context.Context) probeResult {
			return probeQB(c, getFor(c))
		})
		probeRow("tg", "Telegram 机器人", "notify", func(c context.Context) probeResult {
			return probeTG(c, getFor(c))
		})
		// Drive health in parallel with the service probes
		// (it used to run after wg.Wait, serialising ~1.4s of
		// drive probing behind the slowest service probe).
		healthCh := make(chan map[string]DriveHealth, 1)
		if driveHealth != nil {
			go func() { healthCh <- driveHealth(ctx) }()
		}
		wg.Wait()

		// Drives from cloudsvc probe-judged health.
		if driveHealth != nil {
			health := <-healthCh
			for _, d := range []struct{ kind, name string }{
				{"p115", "115 网盘"}, {"guangya", "光鸭云盘"}} {
				h, ok := health[d.kind]
				row := extRow{Kind: d.kind, Name: d.name, Anchor: "general",
					State: "unknown", Message: d.name + " 状态待确认"}
				if ok {
					row.State = mapDriveState(h.State)
					row.Message = h.Message
					row.ConsecutiveFailures = h.ConsecutiveFailures
					row.LastOKAt = h.LastOKAt
					row.UsedBytes, row.TotalBytes = h.UsedBytes, h.TotalBytes
					if row.State != "ok" && row.State != "unconfigured" {
						row.LastError = h.Message
					}
				}
				rows = append(rows, row)
			}
		}
		// OpenSubtitles: no verified login probe; usage is real.
		osRow := extRow{Kind: "opensubtitles", Name: "OpenSubtitles",
			Anchor: "media", State: "unconfigured",
			Message: "OpenSubtitles 下载未配置（试搜免登录）"}
		if get("opensubtitles_api_key") != "" ||
			(get("opensubtitles_username") != "" && get("opensubtitles_password") != "") {
			osRow.State = "unknown"
			osRow.Message = "OpenSubtitles 已设置·待确认（无登录探活接口，下载时判定）"
		}
		rows = append(rows, osRow)

		// Ledger spent-today + subtitle usage (local DB, cached
		// by being one indexed query each; no upstream).
		if pool != nil {
			spent := map[string]int{}
			if qrows, err := pool.Query(ctx, `
SELECT source, COALESCE(SUM(points),0) FROM unlock_ledger
WHERE updated_at >= $1 AND status IN ('pending','unlocked','charged_no_link')
GROUP BY source`, todayStartShanghai()); err == nil {
				for qrows.Next() {
					var src string
					var pts int
					if qrows.Scan(&src, &pts) == nil {
						spent[src] = pts
					}
				}
				qrows.Close()
			}
			var subToday int
			_ = pool.QueryRow(ctx, `
SELECT count(*) FROM subtitle_completion_records
WHERE status='ok' AND created_at >= $1`, todayStartShanghai()).Scan(&subToday)
			subMax := 15
			if n, err := strconv.Atoi(get("subtitle_daily_max")); err == nil {
				subMax = n
			}
			for i := range rows {
				switch rows[i].Kind {
				case "hdhaven", "jying":
					v := spent[rows[i].Kind]
					rows[i].SpentToday = &v
				case "opensubtitles":
					rows[i].UsageToday = &subToday
					rows[i].UsageMax = &subMax
				}
			}
		}
		// Stable order: abnormal first (C4), then fixed service
		// order within each band.
		order := map[string]int{"p115": 0, "guangya": 1, "hdhaven": 2,
			"jying": 3, "tmdb": 4, "ai": 5, "qb": 6, "tg": 7, "opensubtitles": 8}
		sortRows(rows, order)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"rows": rows})
	}
}

func mapDriveState(s string) string {
	switch s {
	case "ok":
		return "ok"
	case "expired":
		return "expired"
	case "unconfigured":
		return "unconfigured"
	default:
		return "unknown"
	}
}

func sortRows(rows []extRow, order map[string]int) {
	rank := func(r extRow) int {
		// Abnormal (expired/unknown) first, unconfigured next,
		// ok last (folded summary in UI).
		switch r.State {
		case "expired":
			return 0
		case "unknown":
			return 1
		case "unconfigured":
			return 2
		default:
			return 3
		}
	}
	for i := 1; i < len(rows); i++ {
		for j := i; j > 0; j-- {
			a, b := rows[j-1], rows[j]
			if rank(a) < rank(b) ||
				(rank(a) == rank(b) && order[a.Kind] <= order[b.Kind]) {
				break
			}
			rows[j-1], rows[j] = b, a
		}
	}
}
