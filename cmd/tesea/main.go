// Command tesea is the Tesea server: a single static binary serving
// the admin/web UI and the Emby-compatible media API.
//
// Usage:
//
//	tesea              run the servers
//	tesea import-tesee preview/import a Tesee SQLite db (see internal/migrate)
//	tesea healthcheck  probe the local admin /healthz (for Docker HEALTHCHECK)
//	tesea version      print version
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/imagex"
	"github.com/cpx8906115/Tesee/core/logx"
	"github.com/cpx8906115/Tesee/core/tmdb"
	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/archiveexec"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/backup"
	"github.com/cpx8906115/Tesee/internal/checkin"
	"github.com/cpx8906115/Tesee/internal/cloudsvc"
	"github.com/cpx8906115/Tesee/internal/config"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/mediaweb"
	"github.com/cpx8906115/Tesee/internal/migrate"
	"github.com/cpx8906115/Tesee/internal/notifyx"
	"github.com/cpx8906115/Tesee/internal/pt"
	"github.com/cpx8906115/Tesee/internal/radar"
	"github.com/cpx8906115/Tesee/internal/scheduler"
	"github.com/cpx8906115/Tesee/internal/server"
	"github.com/cpx8906115/Tesee/internal/settingsapi"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/subs"
	"github.com/cpx8906115/Tesee/internal/tgbot"
	"github.com/cpx8906115/Tesee/internal/tgwatch"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version":
			fmt.Println("Tesea", server.Version)
			return
		case "healthcheck":
			os.Exit(healthcheck())
		case "import-tesee":
			os.Exit(migrate.RunCLI(os.Args[2:], os.Stdout, os.Stderr))
		case "scrape-fix":
			os.Exit(scrapeFix(os.Args[2:]))
		case "notify-test":
			os.Exit(notifyTest(os.Args[2:]))
		}
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "tesea:", err)
		os.Exit(1)
	}
}

// app bundles the wired services run() builds; jobs.go registers
// the scheduler jobs against it.
type app struct {
	st       *store.Store
	settings *store.Settings
	log      *slog.Logger
	sched    *scheduler.Scheduler
	media    *mediaserver.Service
	cloud    *cloudsvc.Service
	subs     *subs.Engine
	radar    *radar.Service
	pt       *pt.Service
	checkin  *checkin.Engine
}

func addJob(sched *scheduler.Scheduler, log *slog.Logger, job scheduler.Job) {
	if err := sched.Add(job); err != nil {
		log.Error("scheduler job register failed", "job", job.Name, "err", err)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log := logx.New(cfg.LogLevel)
	// Packages without an injected logger use slog.Default();
	// point it at the redacting handler so err attributes
	// there are scrubbed too.
	slog.SetDefault(log)

	// PostgreSQL may still be initializing beside us (compose
	// first boot; the wait itself is capped at a minute in
	// storebase). The overall budget is longer because a
	// schema upgrade first takes a verified permanent backup
	// (data/backups/permanent/); if that fails, startup aborts
	// with the schema untouched.
	dbCtx, dbCancel := context.WithTimeout(context.Background(), 10*time.Minute)
	st, err := store.OpenWithHook(dbCtx, cfg.DatabaseURL, cfg.DBMaxConns,
		backup.PermanentBackupHook(cfg.DataDir, server.Version, log))
	dbCancel()
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	defer st.Close()
	log.Info("database connected", "dsn", cfg.RedactedDatabaseURL())

	settings, err := store.NewSettings(st, cfg.SecretKeyB64, cfg.SecretKeyPath())
	if err != nil {
		return fmt.Errorf("settings: %w", err)
	}
	// Fold legacy setting spellings into canonical keys once at
	// startup (idempotent); readers only consult canonical keys.
	if n, err := settingsapi.UnifyLegacyKeys(context.Background(), settings); err != nil {
		log.Warn("legacy settings key unify", "err", err)
	} else if n > 0 {
		log.Info("legacy settings keys unified", "removed", n)
	}
	// 常规设置 (Symedia parity): web-settings HTTP proxy wins
	// over the environment (hot-updated on settings PUT via
	// httpx.SetProxyOverride) and the TMDB image host. Invalid
	// values fall back inside the setters with a warning.
	if v, _ := settings.Get(context.Background(), "http_proxy_url", ""); v != "" {
		if err := httpx.SetProxyOverride(v); err == nil {
			log.Info("http proxy from settings", "proxy", httpx.ProxyOverrideDisplay())
		}
	}
	if v, _ := settings.Get(context.Background(), "tmdb_image_base_url", ""); v != "" {
		if err := imagex.SetTMDBImageBaseURL(v); err == nil {
			log.Info("tmdb image base from settings", "base", v)
		}
	}

	mediaSvc := mediaserver.New(st, settings, log)
	mediaSvc.Version = server.Version
	mediaSvc.CleanupStaleScanRuns(context.Background())
	cloudSvc := cloudsvc.New(st, settings)
	bot := tgbot.New(st, settings)
	// TG 账号监听转发 (tgwatch): group messages -> the same
	// gated link chain as the bot (confirmed=false, paid
	// candidates notify instead of spending). Inert until
	// api_id/api_hash are filled and the account logs in.
	tgWatch := tgwatch.New(tgwatch.Options{
		KV:     settings,
		Logger: log,
		Handle: func(ctx context.Context, link tgbot.Link) (tgbot.LinkResult, error) {
			return bot.LinkService().Handle(ctx, link, false)
		},
		Notify: func(ctx context.Context, text string) error {
			return bot.SendBrief(ctx, text)
		},
	})
	// Drain the 5s notify batch queue on shutdown.
	defer func() {
		fctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = bot.FlushNotifications(fctx)
	}()
	// Post-archive follow-up: debounced local scan of the owning
	// library + rich TG notice (poster photo, text fallback),
	// merged per title/season. Enqueue is non-blocking; the
	// coordinator scans/notifies on its own goroutine. Notices
	// honour tg_notify_enabled (default on, Tesee parity) and
	// degrade to a log line when TG is not configured.
	postArchive := &archiveexec.PostArchive{
		Scanner:  mediaSvc,
		Notifier: bot,
		Logger:   log,
		NotifyEnabled: func(ctx context.Context) bool {
			v, _ := settings.Get(ctx, "tg_notify_enabled", "1")
			return boolx.Parse(v, true)
		},
	}
	archiveexec.SetPostArchiveHook(postArchive.Enqueue)
	defer postArchive.Close()
	brief := func(ctx context.Context, text string) error {
		// 微信/OnePush mirror (settings 通知页): subs-event
		// notices (简报/雷达/签到/掉登录) also go there;
		// failure never blocks the TG send.
		if err := notifyx.New(settings).Send(ctx, notifyx.EventSubs, "Tesea 通知", text); err != nil {
			log.Warn("notifyx subs send", "err", err)
		}
		cfgTG, err := bot.Config(ctx)
		if err != nil || len(cfgTG.AdminIDs) == 0 {
			return fmt.Errorf("tg not configured")
		}
		return bot.SendMessage(ctx, cfgTG.AdminIDs[0], text)
	}
	// Login-expiry TG alert (A-group): 115/光鸭掉登录立刻通知,
	// 6h dedupe inside archiveexec. Both switches default on.
	archiveexec.SetLoginAlertNotifier(func(ctx context.Context, text string) error {
		if v, _ := settings.Get(ctx, "login_alert_enabled", "1"); !boolx.Parse(v, true) {
			return archiveexec.ErrLoginAlertDisabled
		}
		if v, _ := settings.Get(ctx, "tg_notify_enabled", "1"); !boolx.Parse(v, true) {
			return archiveexec.ErrLoginAlertDisabled
		}
		return brief(ctx, text)
	})
	libraryEpisodes := func(ctx context.Context, tmdbID int64, season int) ([]int, error) {
		// Parent-series JOIN, same口径 as gaps: episode rows
		// carry stale/zero tmdb_id (唐朝诡事录之长安 100 eps on
		// the old id), so filtering on the episode's own
		// tmdb_id undercounted入库 and re-searched owned eps.
		rows, err := st.Pool().Query(ctx,
			`SELECT DISTINCT e.episode_no FROM items e
			 JOIN items s ON s.id=e.series_id AND s.type='series'
			 WHERE s.tmdb_id=$1 AND e.season_no=$2 AND e.type='episode'
			   AND e.missing_rounds=0 AND e.episode_no>0`, tmdbID, season)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var eps []int
		for rows.Next() {
			var ep int
			if err := rows.Scan(&ep); err != nil {
				return nil, err
			}
			eps = append(eps, ep)
		}
		if len(eps) == 0 && season == 0 {
			var n int
			_ = st.Pool().QueryRow(ctx,
				`SELECT count(*) FROM items WHERE tmdb_id=$1 AND type='movie' AND missing_rounds=0`, tmdbID).Scan(&n)
			if n > 0 {
				eps = []int{1}
			}
		}
		return eps, rows.Err()
	}
	subsEngine := subs.New(st, settings, subs.Options{
		// TMDB 选片 search: reuse the shared settings client
		// (hot-read per call so a key saved in 设置 works
		// without restart). Was never wired — /api/subs/search
		// always answered "tmdb searcher not configured".
		Searcher: subs.SearcherFunc(func(ctx context.Context, query, mediaType string) ([]subs.TMDBResult, error) {
			client := tmdb.FromSettings(ctx, settings)
			if client == nil {
				return nil, fmt.Errorf("TMDB 未配置：请先在设置里填写 TMDB API Key")
			}
			types := []string{mediaType}
			if mediaType != "movie" && mediaType != "tv" {
				types = []string{"tv", "movie"}
			}
			var out []subs.TMDBResult
			for _, mt := range types {
				hits, err := client.Search(ctx, mt, query, 0)
				if err != nil {
					// The search card shows this verbatim:
					// Chinese, with the upstream cause kept
					// short (bad key / rate limit / outage
					// read very differently to the user).
					msg := err.Error()
					switch {
					case strings.Contains(msg, "status 401"), strings.Contains(msg, "status 403"):
						return nil, fmt.Errorf("TMDB API Key 无效或无权限，请在设置里核对")
					case strings.Contains(msg, "429"), strings.Contains(msg, "rate limited"):
						return nil, fmt.Errorf("TMDB 请求太频繁，请稍后再试")
					case strings.Contains(msg, "server error"):
						return nil, fmt.Errorf("TMDB 服务暂时不可用，请稍后再试")
					default:
						return nil, fmt.Errorf("TMDB 搜索失败，请检查网络后重试")
					}
				}
				for _, h := range hits {
					poster := ""
					if h.PosterPath != "" {
						poster = "/api/subs/hot/poster?w=342&path=" + url.QueryEscape(h.PosterPath)
					}
					date := h.ReleaseDate
					if date == "" {
						date = h.FirstAirDate
					}
					out = append(out, subs.TMDBResult{
						ID: h.ID, Title: h.TitleText(), Year: h.Year(),
						MediaType: mt, Season: map[bool]int{true: 1}[mt == "tv"],
						Poster: poster, Rating: h.VoteAverage,
						VoteCount: h.VoteCount, Overview: h.Overview,
						OriginalTitle: h.OriginalText(), Date: date,
					})
				}
			}
			return out, nil
		}),
		LibraryEpisodes: libraryEpisodes,
		BriefSender:     brief,
		// Radar direct-link candidates execute through the same
		// TG/manual link chain (gate + direct points caps +
		// ledger + transfer records), confirmed=false: a paid
		// HDHaven resource above cap 0 defers for confirmation
		// instead of spending. The cloud_write_enabled gate is
		// checked by the subs wiring before this is called.
		ShareTransfer: func(ctx context.Context, title, link, panType, accessCode string) error {
			res, err := bot.LinkService().Handle(ctx, tgbot.Link{
				Kind: panType, URL: link, Code: accessCode,
			}, false)
			if err != nil {
				return err
			}
			if res.TransferStatus == "pending" {
				return fmt.Errorf("%w: %s", subs.ErrCandidateDeferred, res.Message)
			}
			if res.TransferStatus == "failed" {
				// Unlocked-but-not-transferred must not mark the
				// radar candidate done; a later round retries the
				// transfer reusing the ledger link.
				return fmt.Errorf("radar transfer failed: %s", res.Message)
			}
			switch res.Status {
			case tgbot.StatusTransferred:
				return nil
			case tgbot.StatusUnlocked:
				// Only a completed (or not-applicable) transfer
				// counts; ""/unknown statuses are not success.
				if res.TransferStatus == "ok" {
					return nil
				}
				if res.TransferStatus == "" {
					// Unlocked link of an unsupported pan (magnet/
					// ed2k): nothing executed it, so defer rather
					// than mark the candidate done.
					return fmt.Errorf("%w: unlocked %s link not executed", subs.ErrCandidateDeferred, res.Pan)
				}
				return fmt.Errorf("radar transfer: %s", res.Message)
			case tgbot.StatusNeedsConfirm, tgbot.StatusGateClosed,
				tgbot.StatusGatePaused,
				tgbot.StatusNotConfigured, tgbot.StatusUnsupported:
				// Deferred before any spend: a paid candidate
				// waiting for confirmation / gate must not
				// head-of-line block a free candidate behind it.
				return fmt.Errorf("%w: %s", subs.ErrCandidateDeferredPreSpend, res.Message)
			case tgbot.StatusPending:
				// Ledger/transfer pending: something may already
				// have been spent or be in flight — stop the
				// round (plain deferred), never try the next
				// candidate for the same episodes.
				return fmt.Errorf("%w: %s", subs.ErrCandidateDeferred, res.Message)
			default:
				return fmt.Errorf("radar transfer: %s", res.Message)
			}
		},
		// Magnet links from subscription unlocks go to qB under
		// category tesee; qb-archive then rapid-uploads to 115
		// and writes the cloud STRM (2026-12-12 rule).
		MagnetAdd: func(ctx context.Context, magnet string) error {
			adder := &pt.SettingsQBAdder{Settings: settings}
			err := adder.AddTorrentURL(ctx, magnet, archive.TeseeCategory)
			if errors.Is(err, pt.ErrAlreadyPushed) ||
				errors.Is(err, archive.ErrTorrentExists) {
				return nil
			}
			return err
		},
		// OnCandidate nil: self-wired gated unlock hand-off.
	})
	// TG public-channel radar (t.me/s/ preview scrape): matched
	// posts enter the subs candidate flow; unmatched posts are
	// aggregated into one TG notice per round. Channels without
	// a public preview report unavailable with the reason and
	// are skipped for the rest of the day (no fake health).
	radarSvc := radar.New(radar.Options{
		Settings: settings, Subs: subsEngine, Notify: brief, Logger: log,
		// TMDB alternative titles for alias matching (English /
		// original names in channel posts); radar caches them in
		// settings, so this runs about monthly per subscription.
		AliasFetcher: func(ctx context.Context, mediaType string, tmdbID int64) ([]string, error) {
			client := tmdb.FromSettings(ctx, settings)
			if client == nil {
				return nil, fmt.Errorf("TMDB 未配置")
			}
			return client.AlternativeTitles(ctx, mediaType, tmdbID)
		},
	})
	// Unify legacy radar_* keys into the canonical spellings once
	// at startup (idempotent; housekeeping re-checks daily).
	if _, err := radarSvc.CleanupLegacyKeys(context.Background()); err != nil {
		log.Warn("radar legacy key cleanup", "err", err)
	}
	ptSvc := pt.New(st, settings)
	// qB push/download-add: fresh client from qb_* settings per
	// call (was unwired — Push always failed 未配置).
	ptSvc.QB = &pt.SettingsQBAdder{Settings: settings}
	// PT subscription missing-episode accounting (was unwired: due
	// subs errored every 30m without advancing next_check_at).
	ptSvc.Missing = func(ctx context.Context, sub pt.PTSub) ([]int, error) {
		have, err := libraryEpisodes(ctx, sub.TMDBID, sub.Season)
		if err != nil {
			return nil, err
		}
		present := map[int]bool{}
		for _, ep := range have {
			if ep > 0 {
				present[ep] = true
			}
		}
		if sub.TotalEpisodes <= 0 {
			if len(present) > 0 {
				return []int{}, nil
			}
			return []int{1}, nil
		}
		missing := []int{}
		for ep := 1; ep <= sub.TotalEpisodes; ep++ {
			if !present[ep] {
				missing = append(missing, ep)
			}
		}
		return missing, nil
	}
	checkinEngine := checkin.New(checkin.Options{
		Pool: st.Pool(), Settings: settings, Logger: log,
		Enabled:   cloudSvc.WriteEnabled,
		SendBrief: brief,
	})
	// Scheduler is created before the HTTP deps so the logs page
	// can show per-job last-success/next-run; jobs register below.
	sched := scheduler.New(scheduler.Options{Pool: st.Pool(), Settings: settings, Logger: log})
	authSvc := auth.New(st, cfg.CookieSecure)
	// is_guest on /api/auth/me (guest settings live app-side).
	authSvc.SetGuestChecker(auth.GuestChecker(settings))
	// One failed-login budget across web + Emby + music
	// (Navidrome/Subsonic password) login surfaces.
	mediaSvc.LoginLimiter = authSvc.LoginLimiter()
	// A组：删除令牌化之前存的账号密码 secret（subsonic_pw_*，
	// 可逆加密落库）；音乐客户端需重新登录一次拿令牌。
	if n, err := mediaweb.CleanupLegacySubsonicPasswords(context.Background(), settings); err != nil {
		log.Warn("cleanup legacy subsonic passwords", "err", err)
	} else if n > 0 {
		log.Info("已删除旧版音乐明文密码 secret，音乐客户端需重新登录一次", "count", n)
	}
	deps := server.Deps{
		Store:     st,
		Settings:  settings,
		Auth:      authSvc,
		Media:     mediaSvc,
		Cloud:     cloudSvc,
		Subs:      subsEngine,
		Radar:     radarSvc,
		PT:        ptSvc,
		Checkin:   checkinEngine,
		Scheduler: sched,
		Links:     bot.LinkService(),
		TGWatch:   tgWatch,
		Log:       log,
		DataDir:   cfg.DataDir,
		AdminAddr: cfg.AdminAddr,
		MediaAddr: cfg.MediaAddr,
		WebAddr:   cfg.WebAddr,
		MusicAddr: cfg.MusicAddr,
	}
	admin := server.NewHTTPServer(cfg.AdminAddr, server.AdminHandler(deps))
	media := server.NewHTTPServer(cfg.MediaAddr, server.MediaHandler(deps))
	webDeps := mediaweb.Deps{Version: server.Version, Store: st, Settings: settings, Auth: authSvc, Media: mediaSvc, Log: log, LoginLimiter: authSvc.LoginLimiter()}
	web := server.NewHTTPServer(cfg.WebAddr, mediaweb.WebHandler(webDeps))
	music := server.NewHTTPServer(cfg.MusicAddr, mediaweb.MusicHandler(webDeps))

	errCh := make(chan error, 4)
	for _, srv := range []struct {
		name string
		s    *http.Server
	}{{"admin", admin}, {"media", media}, {"web", web}, {"music", music}} {
		go func(name string, srv *http.Server) {
			log.Info(name+" listening", "addr", srv.Addr, "version", server.Version)
			errCh <- srv.ListenAndServe()
		}(srv.name, srv.s)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	a := &app{st: st, settings: settings, log: log, sched: sched,
		media: mediaSvc, cloud: cloudSvc, subs: subsEngine,
		radar: radarSvc, pt: ptSvc, checkin: checkinEngine}
	a.registerJobs()
	defer sched.Stop()
	// 延时启动 (startup_delay_sec, Symedia parity): HTTP is
	// already serving (healthz up); scheduler jobs, TG polling
	// and the backfills wait out the delay. Default 0 = start
	// now, unchanged. bgCtx cancels on shutdown so a SIGTERM
	// during the delay exits without starting anything.
	bgCtx, bgCancel := context.WithCancel(ctx)
	defer bgCancel()
	startBackground := func() {
		if err := sched.Start(bgCtx); err != nil {
			log.Warn("scheduler start", "err", err)
		}
		// Supervised: starting with tg_poll_enabled=0 (or a lock
		// conflict) must not kill polling until restart.
		logx.Go(log, "tg-poll", func() { bot.PollSupervised(bgCtx) })
		logx.Go(log, "tg-watch", func() { tgWatch.Run(bgCtx) })
		logx.Go(log, "collection-backfill", func() { collectionBackfill(bgCtx, settings, mediaSvc, log) })
		logx.Go(log, "runtime-backfill", func() { runtimeBackfill(bgCtx, mediaSvc, log) })
		logx.Go(log, "people-backfill", func() { peopleBackfill(bgCtx, mediaSvc, log) })
		logx.Go(log, "auto-classify", func() { autoClassify(bgCtx, settings, mediaSvc, log) })
		logx.Go(log, "music-scrape", func() { musicScrape(bgCtx, settings, mediaSvc, log) })
	}
	delayRaw, _ := settings.Get(ctx, "startup_delay_sec", "0")
	if delay := parseStartupDelay(delayRaw); delay > 0 {
		log.Info("background tasks delayed", "startup_delay_sec", int(delay/time.Second))
		logx.Go(log, "startup-delay", func() {
			if waitStartupDelay(bgCtx, delay) {
				log.Info("background tasks starting after delay")
				startBackground()
			}
		})
	} else {
		startBackground()
	}

	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = admin.Shutdown(shutdownCtx)
	_ = media.Shutdown(shutdownCtx)
	_ = web.Shutdown(shutdownCtx)
	_ = music.Shutdown(shutdownCtx)
	return nil
}

// parseStartupDelay reads startup_delay_sec: integer seconds
// clamped to [0, 600]; anything unparseable means no delay.
func parseStartupDelay(raw string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0
	}
	if n > 600 {
		n = 600
	}
	return time.Duration(n) * time.Second
}

// waitStartupDelay blocks for d or until ctx is cancelled
// (SIGTERM during the delay); reports whether to proceed.
func waitStartupDelay(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func healthcheck() int {
	addr := os.Getenv("TESEA_ADMIN_ADDR")
	if addr == "" {
		addr = config.Default().AdminAddr
	}
	port := addr[strings.LastIndex(addr, ":")+1:]
	client := httpx.NewClient(3 * time.Second)
	resp, err := client.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

// collectionBackfill advances TMDB collection auto-generation
// (formerly the separate media app's loop): 200 movies / 5m,
// collection_auto_backfill=0 disables.
func collectionBackfill(ctx context.Context, settings *store.Settings, mediaSvc *mediaserver.Service, log *slog.Logger) {
	timer := time.NewTimer(3 * time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		timer.Reset(5 * time.Minute)
		runCtx, cancel := context.WithTimeout(ctx, 4*time.Minute)
		res, ran, err := mediaSvc.TryAutoGenerateCollections(runCtx, 200)
		cancel()
		if err != nil {
			if !errors.Is(err, mediaserver.ErrTMDBNotConfigured) {
				log.Warn("collection backfill", "err", err)
			}
			continue
		}
		if ran && res != nil {
			log.Info("collection backfill", "checked", res.Checked, "created", res.Created, "collections", res.Collections, "remaining", res.Remaining)
		}
	}
}

// runtimeBackfill advances 时长回填 (runtime=0 stock repair from
// TMDB season-episode/detail runtimes): 25 titles / 10m, paced
// by the TMDB rate limiter inside the batch;
// media_runtime_backfill_enabled=0 disables. The batch is
// single-flight with the post-scan batch and the manual
// POST /api/media/runtime-backfill trigger, and skips cheaply
// once the stock is drained (unfillable titles rotate to a
// weekly recheck instead of being refetched every tick).
func runtimeBackfill(ctx context.Context, mediaSvc *mediaserver.Service, log *slog.Logger) {
	timer := time.NewTimer(90 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		timer.Reset(10 * time.Minute)
		runCtx, cancel := context.WithTimeout(ctx, 8*time.Minute)
		res, ran, err := mediaSvc.TryBackfillRuntimes(runCtx, 25)
		cancel()
		if err != nil {
			if !errors.Is(err, mediaserver.ErrTMDBNotConfigured) {
				log.Warn("runtime backfill", "err", err)
			}
			continue
		}
		if ran && res != nil {
			log.Info("runtime backfill", "checked", res.Checked,
				"filled_episodes", res.FilledEpisodes,
				"filled_series", res.FilledSeries,
				"filled_movies", res.FilledMovies,
				"filled_local", res.FilledLocal,
				"failed", res.Failed, "remaining", res.Remaining)
		}
	}
}

// peopleBackfill advances 演员表回填 (credits + artwork stock
// repair from TMDB details+credits): 200 titles a minute, paced
// by the TMDB rate limiter inside the batch (200 titles at the
// 250ms default ≈ 50s), so the ~14.5k-title stock left by the
// deleted media-images tree drains in about an hour and new
// titles get their cast without waiting for a scan.
// media_people_backfill_enabled=0 disables. Single-flight with
// the manual POST /api/media/people-backfill trigger, and skips
// cheaply once the stock is drained.
func peopleBackfill(ctx context.Context, mediaSvc *mediaserver.Service, log *slog.Logger) {
	timer := time.NewTimer(60 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		timer.Reset(time.Minute)
		runCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		res, ran, err := mediaSvc.TryBackfillPeople(runCtx, 200)
		cancel()
		if err != nil {
			if !errors.Is(err, mediaserver.ErrTMDBNotConfigured) {
				log.Warn("people backfill", "err", err)
			}
			continue
		}
		if ran && res != nil {
			log.Info("people backfill", "checked", res.Checked,
				"posters", res.Posters, "backdrops", res.Backdrops,
				"people", res.People, "links", res.Links,
				"failed", res.Failed, "remaining", res.Remaining)
		}
	}
}

// autoClassify advances 自动归类 (metadata-based physical
// library assignment): first pass 30s after start (stock
// repair), then every 5m so newly scraped titles land in the
// right library without waiting for a rescan.
// media_auto_classify_enabled=0 disables.
func autoClassify(ctx context.Context, settings *store.Settings, mediaSvc *mediaserver.Service, log *slog.Logger) {
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		timer.Reset(5 * time.Minute)
		if v, _ := settings.Get(ctx, "media_auto_classify_enabled", "1"); v == "0" {
			continue
		}
		runCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		res, err := mediaSvc.AutoClassifyLibraries(runCtx)
		cancel()
		if err != nil {
			log.Warn("auto classify", "err", err)
			continue
		}
		if res.MovedTitles > 0 || res.UpdatedRows > 0 {
			log.Info("auto classify", "moved_titles", res.MovedTitles,
				"updated_rows", res.UpdatedRows, "undecided", res.Undecided,
				"moves", res.Moves)
		}
	}
}

// musicScrape backfills music covers/year/duration from
// iTunes Search (60 albums/tracks/lyrics + 60 avatars a minute,
// 4-6 workers per section, per-source pacing inside
// the batch; media_music_scrape_enabled=0 disables).
func musicScrape(ctx context.Context, settings *store.Settings, media *mediaserver.Service, log *slog.Logger) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	rounds, albumHits := 0, 0
	for {
		if v, _ := settings.Get(ctx, "media_music_scrape_enabled", "1"); v != "0" {
			batch := media.MusicSettings(ctx).BatchPerMinute
			if albumHit, n, err := media.MusicScrapeBatch(ctx, batch); err != nil && ctx.Err() == nil {
				log.Warn("music scrape batch", "err", err)
			} else {
				// One summary per 10 rounds instead of a line
				// a minute; album hits broken out so a stuck
				// cover count is visible.
				rounds++
				albumHits += albumHit
				_ = n
				if rounds >= 10 {
					cov, total := media.MusicScrapeCoverage(ctx)
					log.Info("music scrape", "album_hit_10m", albumHits,
						"album_cover", cov, "album_total", total)
					rounds, albumHits = 0, 0
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
