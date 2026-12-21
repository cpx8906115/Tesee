package main

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/imagex"
	"github.com/cpx8906115/Tesee/internal/backup"
	"github.com/cpx8906115/Tesee/internal/config"
	"github.com/cpx8906115/Tesee/internal/server"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/tgbot"
)

// notifyTest resends the most recent successful archive record
// as a single poster notice, so the operator can verify the
// archive-notification template on demand:
//
//	tesea notify-test
func notifyTest(args []string) int {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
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
	if v, _ := settings.Get(ctx, "tmdb_image_base_url", ""); v != "" {
		_ = imagex.SetTMDBImageBaseURL(v)
	}
	var targetPath, drive string
	var fileCount int
	var totalSize int64
	err = st.Pool().QueryRow(ctx, `
SELECT target_path, drive, file_count, total_size
FROM archive_records
WHERE status='success' AND target_path LIKE '%{tmdb-%'
ORDER BY created_at DESC LIMIT 1`).Scan(&targetPath, &drive, &fileCount, &totalSize)
	if err != nil {
		fmt.Fprintln(os.Stderr, "no successful archive record:", err)
		return 1
	}
	m := regexp.MustCompile(`\{tmdb-(\d+)\}`).FindStringSubmatch(targetPath)
	tmdbID, _ := strconv.ParseInt(m[1], 10, 64)
	var name, poster, overview string
	var year int
	var rating float64
	err = st.Pool().QueryRow(ctx, `
SELECT name, year, poster_path, overview, community_rating
FROM items WHERE tmdb_id=$1 AND type IN ('movie','series')
ORDER BY id LIMIT 1`, tmdbID).Scan(&name, &year, &poster, &overview, &rating)
	if err != nil {
		fmt.Fprintln(os.Stderr, "item lookup:", err)
		return 1
	}
	notice := tgbot.ArchiveNotice{
		Title: name, Year: year, Rating: rating,
		FileCount: fileCount, TotalSize: totalSize,
		TMDBID: tmdbID, Synopsis: overview,
		Ingest: "通知测试（重发最近一条归档）",
	}
	if strings.HasPrefix(poster, "/") {
		notice.PosterURL = imagex.TMDBImageURL("w500", poster)
	}
	switch {
	case strings.Contains(targetPath, "115open"):
		notice.Storage = "115"
	case strings.Contains(targetPath, "光鸭"):
		notice.Storage = "光鸭"
	}
	if strings.Contains(targetPath, "/电影/") {
		notice.Category = "电影"
		notice.MediaType = "movie"
	} else {
		notice.Category = "电视剧"
		notice.MediaType = "tv"
	}
	bot := tgbot.New(st, settings)
	if err := bot.NotifyArchive(ctx, notice); err != nil {
		fmt.Fprintln(os.Stderr, "notify:", err)
		return 1
	}
	fmt.Printf("sent single poster notice: %s (%d) tmdb-%d\n", name, year, tmdbID)
	return 0
}
