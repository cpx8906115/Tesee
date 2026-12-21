package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/logx"
	"github.com/cpx8906115/Tesee/internal/backup"
	"github.com/cpx8906115/Tesee/internal/config"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/server"
	"github.com/cpx8906115/Tesee/internal/store"
)

// scrapeFix is the operator CLI for stock mis-scrape repair
// (2026-12-19 存量刮错纠正): show prints TMDB details for
// candidate ids (read-only, for judging which entry a file
// really is), apply re-identifies one item through the exact
// manual-scrape path the admin UI uses (force-overwrite +
// locked fields + tmdb_hint pin), and apply-batch does the
// same for stdin lines "item_id tmdb_id movie|tv". Every
// apply writes an audit_log row with before/after identity.
// It never touches play records and prints no secrets.
//
// Usage:
//
//	tesea scrape-fix show <movie|tv> <tmdb_id>...
//	tesea scrape-fix apply <item_id> <tmdb_id> <movie|tv>
//	tesea scrape-fix apply-batch < fixes.txt
func scrapeFix(args []string) int {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: tesea scrape-fix show <movie|tv> <tmdb_id>... | apply <item_id> <tmdb_id> <movie|tv> | apply-batch")
		return 2
	}
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	st, err := store.OpenWithHook(ctx, cfg.DatabaseURL, 2,
		backup.PermanentBackupHook(cfg.DataDir, server.Version, nil))
	if err != nil {
		fmt.Fprintln(os.Stderr, "store:", err)
		return 1
	}
	defer st.Close()
	settings, err := store.NewSettings(st, cfg.SecretKeyB64, cfg.SecretKeyPath())
	if err != nil {
		fmt.Fprintln(os.Stderr, "settings:", err)
		return 1
	}
	media := mediaserver.New(st, settings, logx.New(cfg.LogLevel))

	switch args[0] {
	case "show":
		if len(args) < 3 || (args[1] != "movie" && args[1] != "tv") {
			fmt.Fprintln(os.Stderr, "usage: tesea scrape-fix show <movie|tv> <tmdb_id>...")
			return 2
		}
		rc := 0
		for _, a := range args[2:] {
			id, err := strconv.ParseInt(a, 10, 64)
			if err != nil || id <= 0 {
				fmt.Printf("tmdb %s: bad id\n", a)
				rc = 1
				continue
			}
			meta, err := media.TMDBDetails(ctx, args[1], id)
			if err != nil {
				fmt.Printf("tmdb %s %d: ERROR %v\n", args[1], id, err)
				rc = 1
				continue
			}
			ov := strings.ReplaceAll(meta.Overview, "\n", " ")
			if r := []rune(ov); len(r) > 80 {
				ov = string(r[:80])
			}
			fmt.Printf("tmdb %s %d: title=%q original=%q year=%d runtime_min=%d rating=%.2f poster=%v seasons=%d episodes=%d overview=%q\n",
				args[1], id, meta.Title, meta.OriginalName, meta.Year,
				meta.RuntimeMin, meta.Rating, meta.PosterPath != "",
				meta.TotalSeasons, meta.TotalEpisodes, ov)
		}
		return rc
	case "apply":
		if len(args) != 4 {
			fmt.Fprintln(os.Stderr, "usage: tesea scrape-fix apply <item_id> <tmdb_id> <movie|tv>")
			return 2
		}
		itemID, err1 := strconv.ParseInt(args[1], 10, 64)
		tmdbID, err2 := strconv.ParseInt(args[2], 10, 64)
		if err1 != nil || err2 != nil {
			fmt.Fprintln(os.Stderr, "bad id")
			return 2
		}
		if err := scrapeFixApply(ctx, st, media, itemID, tmdbID, args[3]); err != nil {
			fmt.Printf("item %d -> tmdb %d: ERROR %v\n", itemID, tmdbID, err)
			return 1
		}
		return 0
	case "apply-batch":
		rc := 0
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			f := strings.Fields(line)
			if len(f) != 3 {
				fmt.Printf("bad line %q\n", line)
				rc = 1
				continue
			}
			itemID, err1 := strconv.ParseInt(f[0], 10, 64)
			tmdbID, err2 := strconv.ParseInt(f[1], 10, 64)
			if err1 != nil || err2 != nil {
				fmt.Printf("bad line %q\n", line)
				rc = 1
				continue
			}
			if err := scrapeFixApply(ctx, st, media, itemID, tmdbID, f[2]); err != nil {
				fmt.Printf("item %d -> tmdb %d: ERROR %v\n", itemID, tmdbID, err)
				rc = 1
			}
		}
		return rc
	default:
		fmt.Fprintln(os.Stderr, "usage: tesea scrape-fix show|apply|apply-batch ...")
		return 2
	}
}

func scrapeFixApply(ctx context.Context, st *store.Store, media *mediaserver.Service, itemID, tmdbID int64, mediaType string) error {
	var beforeName, beforeType, beforeStatus string
	var beforeYear int
	var beforeTmdb, beforeHint int64
	err := st.Pool().QueryRow(ctx, `
SELECT type,name,year,tmdb_id,tmdb_hint,COALESCE(scrape_status,'')
FROM items WHERE id=$1`, itemID).Scan(
		&beforeType, &beforeName, &beforeYear, &beforeTmdb, &beforeHint, &beforeStatus)
	if err != nil {
		return fmt.Errorf("read item: %w", err)
	}
	after, err := media.ApplyManualScrape(ctx, itemID, tmdbID, mediaType)
	if err != nil {
		return err
	}
	if err := store.WriteAudit(ctx, st.Pool(), "operator-cli", "scrape_fix_apply",
		"item", strconv.FormatInt(itemID, 10), map[string]any{
			"before_name": beforeName, "before_year": beforeYear,
			"before_tmdb_id": beforeTmdb, "before_tmdb_hint": beforeHint,
			"before_scrape_status": beforeStatus,
			"after_name":           after.Name, "after_year": after.Year,
			"after_tmdb_id": after.TmdbID, "media_type": mediaType,
		}); err != nil {
		return fmt.Errorf("audit: %w", err)
	}
	fmt.Printf("item %d (%s): %q (%d) tmdb=%d -> %q (%d) tmdb=%d poster=%v locked=%v\n",
		itemID, beforeType, beforeName, beforeYear, beforeTmdb,
		after.Name, after.Year, after.TmdbID, after.PosterPath != "",
		after.LockedFields)
	return nil
}
