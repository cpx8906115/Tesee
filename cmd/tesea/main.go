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
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/logx"
	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/archiveexec"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/checkin"
	"github.com/cpx8906115/Tesee/internal/cloudsvc"
	"github.com/cpx8906115/Tesee/internal/config"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/mediaweb"
	"github.com/cpx8906115/Tesee/internal/migrate"
	"github.com/cpx8906115/Tesee/internal/pt"
	"github.com/cpx8906115/Tesee/internal/radar"
	"github.com/cpx8906115/Tesee/internal/scheduler"
	"github.com/cpx8906115/Tesee/internal/server"
	"github.com/cpx8906115/Tesee/internal/settingsapi"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/subs"
	"github.com/cpx8906115/Tesee/internal/tgbot"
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

	// PostgreSQL may still be initializing beside us (compose first
	// boot); give it up to a minute before giving up.
	dbCtx, dbCancel := context.WithTimeout(context.Background(), time.Minute)
	st, err := store.Open(dbCtx, cfg.DatabaseURL, cfg.DBMaxConns)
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

	mediaSvc := mediaserver.New(st, settings, log)
	mediaSvc.Version = server.Version
	mediaSvc.CleanupStaleScanRuns(context.Background())
	cloudSvc := cloudsvc.New(st, settings)
	bot := tgbot.New(st, settings)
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
		cfgTG, err := bot.Config(ctx)
		if err != nil || len(cfgTG.AdminIDs) == 0 {
			return fmt.Errorf("tg not configured")
		}
		return bot.SendMessage(ctx, cfgTG.AdminIDs[0], text)
	}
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
	// One failed-login budget across web + Emby login surfaces.
	mediaSvc.LoginLimiter = authSvc.LoginLimiter()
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
		Log:       log,
	}
	admin := server.NewHTTPServer(cfg.AdminAddr, server.AdminHandler(deps))
	media := server.NewHTTPServer(cfg.MediaAddr, server.MediaHandler(deps))
	webDeps := mediaweb.Deps{Version: server.Version, Store: st, Settings: settings, Auth: authSvc, Media: mediaSvc, Log: log}
	web := server.NewHTTPServer(cfg.WebAddr, mediaweb.WebHandler(webDeps))
	media2 := server.NewHTTPServer(cfg.Media2Addr, mediaweb.MediaHandler(webDeps))

	errCh := make(chan error, 4)
	for _, srv := range []struct {
		name string
		s    *http.Server
	}{{"admin", admin}, {"media", media}, {"web", web}, {"media2", media2}} {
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
	if err := sched.Start(ctx); err != nil {
		log.Warn("scheduler start", "err", err)
	}
	defer sched.Stop()
	// Supervised: starting with tg_poll_enabled=0 (or a lock
	// conflict) must not kill polling until restart.
	logx.Go(log, "tg-poll", func() { bot.PollSupervised(ctx) })
	logx.Go(log, "collection-backfill", func() { collectionBackfill(ctx, settings, mediaSvc, log) })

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
	_ = media2.Shutdown(shutdownCtx)
	return nil
}

func healthcheck() int {
	addr := os.Getenv("TESEA_ADMIN_ADDR")
	if addr == "" {
		addr = config.Default().AdminAddr
	}
	port := addr[strings.LastIndex(addr, ":")+1:]
	client := &http.Client{Timeout: 3 * time.Second}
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
