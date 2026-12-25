//go:build ignore

// Command gyclassmove is a one-off operator tool (2026-12-21):
// physically move Guangya title folders to match Tesea's
// auto-classified libraries — series to media/电视剧/<分类>,
// documentary titles (movie+series) to media/纪录片 — and sync
// the local STRM tree + items paths. Move-only, never deletes
// cloud files; name collisions are skipped and recorded.
// Idempotent: re-running with the same plan reconciles cloud /
// STRM / DB state per title and skips finished ones.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/internal/config"
	"github.com/cpx8906115/Tesee/internal/store"
)

type planEntry struct {
	ID         int64  `json:"id"`
	Lib        string `json:"lib"`
	Type       string `json:"type"`
	Name       string `json:"name"`
	OldDir     string `json:"old_dir"`
	NewDir     string `json:"new_dir"`
	OldCloud   string `json:"old_cloud"`
	NewCloud   string `json:"new_cloud"`
	TargetRoot string `json:"target_root"`
	Order      int    `json:"order"`
}

type progress struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"` // moved|skip-collision|done-already|error
	Detail string `json:"detail,omitempty"`
	Rows   int64  `json:"db_rows,omitempty"`
	At     string `json:"at"`
}

func main() {
	planPath := flag.String("plan", "/tmp/gy-plan.json", "plan json")
	progPath := flag.String("progress", "/tmp/gy-progress.jsonl", "progress jsonl")
	limit := flag.Int("limit", 0, "max entries to process (0=all)")
	batchSize := flag.Int("batch", 100, "batch size")
	dry := flag.Bool("dry", false, "inventory only, no moves")
	listID := flag.String("listid", "", "list cloud dir by raw id and exit")
	pageID := flag.String("pageid", "", "raw page listing of dir id")
	rawPath := flag.String("rawpath", "", "raw POST path")
	rawBody := flag.String("rawbody", "{}", "raw POST json body")
	flag.Parse()

	raw, err := os.ReadFile(*planPath)
	if err != nil {
		fatal("plan", err)
	}
	var plan []planEntry
	if err := json.Unmarshal(raw, &plan); err != nil {
		fatal("plan json", err)
	}
	ctx := context.Background()
	cfg, err := config.Load()
	if err != nil {
		fatal("config", err)
	}
	st, err := store.Open(ctx, cfg.DatabaseURL, 2)
	if err != nil {
		fatal("store", err)
	}
	defer st.Close()
	settings, err := store.NewSettings(st, cfg.SecretKeyB64, cfg.SecretKeyPath())
	if err != nil {
		fatal("settings", err)
	}
	get := func(k string) string {
		v, _ := settings.Get(ctx, k, "")
		return strings.TrimSpace(v)
	}
	access, refresh := get("guangya_access_token"), get("guangya_refresh_token")
	if access == "" && refresh == "" {
		var s struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
		}
		_ = json.Unmarshal([]byte(get("guangya_session")), &s)
		access, refresh = s.AccessToken, s.RefreshToken
	}
	if access == "" && refresh == "" {
		fatal("guangya", fmt.Errorf("no token configured"))
	}
	minInterval := drives.ParseMinInterval(get("drive_min_interval_sec"))
	if minInterval < 350*time.Millisecond {
		minInterval = 350 * time.Millisecond
	}
	client := drives.NewGuangya(drives.GuangyaConfig{
		Config:       drives.Config{MinInterval: minInterval},
		AccessToken:  access,
		RefreshToken: refresh,
		OnTokens:     drives.PersistGuangyaTokens(settings, refresh),
	})
	pool := st.Pool()

	if *rawPath != "" {
		var body map[string]any
		if err := json.Unmarshal([]byte(*rawBody), &body); err != nil {
			fatal("rawbody", err)
		}
		out, err := client.RawPostDebug(ctx, *rawPath, body)
		if err != nil {
			fmt.Println("ERR:", err)
			return
		}
		if len(out) > 3000 {
			out = out[:3000]
		}
		fmt.Println(out)
		return
	}
	if *pageID != "" {
		for page := 0; page < 6; page++ {
			entries, total, err := client.ListDirPage(ctx, *pageID, page, 1000, drives.PriorityBatch)
			if err != nil {
				fatal("pageid", err)
			}
			fmt.Printf("page=%d entries=%d total=%d first=%v\n", page, len(entries), total,
				func() string {
					if len(entries) > 0 {
						return entries[0].Name
					}
					return ""
				}())
			if len(entries) == 0 {
				break
			}
		}
		return
	}
	if *listID != "" {
		entries, err := client.ListDir(ctx, *listID, drives.PriorityBatch)
		if err != nil {
			fatal("listid", err)
		}
		fmt.Printf("id=%s entries=%d\n", *listID, len(entries))
		for _, e := range entries {
			fmt.Printf("  %s dir=%v id=%s parent=%s\n", e.Name, e.IsDir, e.ID, e.ParentID)
		}
		return
	}
	// --- cloud inventory: list each relevant dir exactly once ---
	list := func(parentID, label string) []drives.Entry {
		entries, err := client.ListDir(ctx, parentID, drives.PriorityBatch)
		if err != nil {
			fatal("list "+label, err)
		}
		fmt.Printf("cloud list %-24s entries=%d\n", label, len(entries))
		return entries
	}
	byName := func(entries []drives.Entry) map[string]drives.Entry {
		m := make(map[string]drives.Entry, len(entries))
		for _, e := range entries {
			m[e.Name] = e
		}
		return m
	}
	rootEntries := list("", "root")
	mediaEntry, ok := byName(rootEntries)["media"]
	if !ok {
		fatal("cloud", fmt.Errorf("media dir not found at guangya root"))
	}
	mediaEntries := list(mediaEntry.ID, "media")
	mediaByName := byName(mediaEntries)
	for _, e := range mediaEntries {
		fmt.Printf("  media/%s dir=%v\n", e.Name, e.IsDir)
	}
	// dirIDs / dirNames keyed by cloud path relative to media/
	dirIDs := map[string]string{"": mediaEntry.ID}
	dirNames := map[string]map[string]drives.Entry{}
	needDirs := []string{"剧集", "动漫", "纪录片", "电影", "电视剧"}
	for _, d := range needDirs {
		e, ok := mediaByName[d]
		if !ok || !e.IsDir {
			fmt.Printf("  media/%s MISSING\n", d)
			dirNames[d] = map[string]drives.Entry{}
			continue
		}
		dirIDs[d] = e.ID
		entries := list(e.ID, "media/"+d)
		if len(entries) <= 30 {
			for _, en := range entries {
				fmt.Printf("  media/%s/%s dir=%v id=%s parent=%s\n", d, en.Name, en.IsDir, en.ID, en.ParentID)
			}
		}
		dirNames[d] = byName(entries)
	}
	tvByName := dirNames["电视剧"]
	for _, d := range []string{"国产剧", "欧美剧", "国漫"} {
		e, ok := tvByName[d]
		if !ok || !e.IsDir {
			// create missing category dir under 电视剧
			if *dry {
				fmt.Printf("  media/电视剧/%s MISSING (would create)\n", d)
				dirNames["电视剧/"+d] = map[string]drives.Entry{}
				continue
			}
			created, err := client.EnsureDir(ctx, d, dirIDs["电视剧"])
			if err != nil {
				fatal("ensure 电视剧/"+d, err)
			}
			e = created
			fmt.Printf("  created media/电视剧/%s\n", d)
		}
		dirIDs["电视剧/"+d] = e.ID
		entries := list(e.ID, "media/电视剧/"+d)
		for _, en := range entries {
			fmt.Printf("  media/电视剧/%s/%s dir=%v\n", d, en.Name, en.IsDir)
		}
		dirNames["电视剧/"+d] = byName(entries)
	}

	// classify plan against cloud state
	type classified struct {
		e      planEntry
		status string // move|collision|missing-source|already-cloud
	}
	var items []classified
	counts := map[string]int{}
	for _, p := range plan {
		srcDir := path.Dir(strings.TrimPrefix(p.OldCloud, "media/"))
		dstDir := path.Dir(strings.TrimPrefix(p.NewCloud, "media/"))
		if _, ok := dirNames[srcDir]; !ok {
			fatal("plan", fmt.Errorf("unknown source dir %q for %s", srcDir, p.Name))
		}
		if _, ok := dirNames[dstDir]; !ok {
			fatal("plan", fmt.Errorf("unknown target dir %q for %s", dstDir, p.Name))
		}
		base := path.Base(p.OldCloud)
		_, inSrc := dirNames[srcDir][base]
		_, inDst := dirNames[dstDir][base]
		st := "move"
		switch {
		case inSrc && inDst:
			st = "collision"
		case !inSrc && inDst:
			st = "already-cloud"
		case !inSrc && !inDst:
			st = "missing-source"
		}
		counts[st]++
		items = append(items, classified{p, st})
		if st != "move" {
			fmt.Printf("  %-14s %s  %s -> %s\n", st, p.Name, p.OldCloud, p.NewCloud)
		}
	}
	fmt.Printf("plan=%d move=%d collision=%d already-cloud=%d missing-source=%d\n",
		len(plan), counts["move"], counts["collision"], counts["already-cloud"], counts["missing-source"])
	if *dry {
		return
	}

	// --- ensure library roots for target dirs ---
	rootIDByPath := map[string]int64{}
	rows, err := pool.Query(ctx, `SELECT id,path FROM library_roots`)
	if err != nil {
		fatal("roots", err)
	}
	for rows.Next() {
		var id int64
		var p string
		if err := rows.Scan(&id, &p); err == nil {
			rootIDByPath[p] = id
		}
	}
	rows.Close()
	libID := map[string]int64{}
	lrows, err := pool.Query(ctx, `SELECT id,name FROM libraries`)
	if err != nil {
		fatal("libraries", err)
	}
	for lrows.Next() {
		var id int64
		var n string
		if err := lrows.Scan(&id, &n); err == nil {
			libID[n] = id
		}
	}
	lrows.Close()
	for _, p := range plan {
		if _, ok := rootIDByPath[p.TargetRoot]; ok {
			continue
		}
		var id int64
		err := pool.QueryRow(ctx,
			`INSERT INTO library_roots(library_id,path) VALUES($1,$2)
			 ON CONFLICT(library_id,path) DO UPDATE SET enabled=TRUE RETURNING id`,
			libID[p.Lib], p.TargetRoot).Scan(&id)
		if err != nil {
			fatal("insert root "+p.TargetRoot, err)
		}
		rootIDByPath[p.TargetRoot] = id
		fmt.Printf("library root added: %s (lib %s) id=%d\n", p.TargetRoot, p.Lib, id)
		if err := os.MkdirAll(p.TargetRoot, 0o755); err != nil {
			fatal("mkdir "+p.TargetRoot, err)
		}
	}

	prog, err := os.OpenFile(*progPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fatal("progress", err)
	}
	defer prog.Close()
	record := func(pr progress) {
		pr.At = time.Now().Format(time.RFC3339)
		b, _ := json.Marshal(pr)
		_, _ = prog.Write(append(b, '\n'))
		_ = prog.Sync()
	}

	processed, moved, skipped, already := 0, 0, 0, 0
	for batchStart := 0; batchStart < len(items); batchStart += *batchSize {
		if *limit > 0 && processed >= *limit {
			break
		}
		end := batchStart + *batchSize
		if end > len(items) {
			end = len(items)
		}
		if *limit > 0 && batchStart+*limit-processed < end {
			end = batchStart + (*limit - processed)
		}
		batch := items[batchStart:end]
		touchedTargets := map[string][]string{} // dstDir -> names moved this batch
		batchMoved := 0
		for _, it := range batch {
			p := it.e
			processed++
			if it.status == "collision" || it.status == "missing-source" {
				skipped++
				record(progress{ID: p.ID, Name: p.Name, Status: "skip-" + it.status,
					Detail: p.OldCloud + " -> " + p.NewCloud})
				continue
			}
			// DB already at new location?
			var curPath string
			err := pool.QueryRow(ctx, `SELECT path FROM items WHERE id=$1`, p.ID).Scan(&curPath)
			if err != nil {
				record(progress{ID: p.ID, Name: p.Name, Status: "error", Detail: "db lookup: " + err.Error()})
				fatal("db lookup", err)
			}
			dbDone := strings.HasPrefix(curPath, p.NewDir+"/") || curPath == p.NewDir
			srcDir := path.Dir(strings.TrimPrefix(p.OldCloud, "media/"))
			dstDir := path.Dir(strings.TrimPrefix(p.NewCloud, "media/"))
			base := path.Base(p.OldCloud)

			if it.status == "move" {
				entry := dirNames[srcDir][base]
				if err := client.MoveFile(ctx, entry.ID, dirIDs[dstDir]); err != nil {
					record(progress{ID: p.ID, Name: p.Name, Status: "error",
						Detail: "cloud move: " + err.Error()})
					fmt.Printf("STOP batch at %s: cloud move error: %v\n", p.Name, err)
					fmt.Printf("processed=%d moved=%d skipped=%d already=%d\n", processed, moved, skipped, already)
					os.Exit(3)
				}
				// incremental name-set maintenance
				delete(dirNames[srcDir], base)
				dirNames[dstDir][base] = entry
				touchedTargets[dstDir] = append(touchedTargets[dstDir], base)
				time.Sleep(500 * time.Millisecond)
			}
			// STRM dir rename + content rewrite
			if _, err := os.Stat(p.OldDir); err == nil {
				if _, err := os.Stat(p.NewDir); err == nil {
					record(progress{ID: p.ID, Name: p.Name, Status: "skip-strm-collision",
						Detail: p.OldDir + " -> " + p.NewDir})
					skipped++
					continue
				}
				if err := os.MkdirAll(filepath.Dir(p.NewDir), 0o755); err != nil {
					fatal("mkdir target", err)
				}
				if err := os.Rename(p.OldDir, p.NewDir); err != nil {
					record(progress{ID: p.ID, Name: p.Name, Status: "error", Detail: "strm rename: " + err.Error()})
					fatal("strm rename "+p.Name, err)
				}
			}
			if err := rewriteStrm(p); err != nil {
				record(progress{ID: p.ID, Name: p.Name, Status: "error", Detail: "strm rewrite: " + err.Error()})
				fatal("strm rewrite "+p.Name, err)
			}
			// DB path sync
			var affected int64
			if !dbDone {
				oldSrc := "/CloudNAS/光鸭云盘/" + p.OldCloud
				newSrc := "/CloudNAS/光鸭云盘/" + p.NewCloud
				tag, err := pool.Exec(ctx, `
UPDATE items SET
  path = $2 || substr(path, length($1)+1),
  source_path = CASE WHEN starts_with(source_path,$3)
                     THEN $4 || substr(source_path, length($3)+1)
                     ELSE source_path END,
  root_id = $5, updated_at = now()
WHERE path = $1 OR starts_with(path, $1 || '/')`,
					p.OldDir, p.NewDir, oldSrc, newSrc, rootIDByPath[p.TargetRoot])
				if err != nil {
					record(progress{ID: p.ID, Name: p.Name, Status: "error", Detail: "db update: " + err.Error()})
					fatal("db update "+p.Name, err)
				}
				affected = tag.RowsAffected()
				// drop stale path-cache rows under old cloud prefix
				_, _ = pool.Exec(ctx, `DELETE FROM guangya_path_cache
					WHERE drive='guangya' AND (path=$1 OR starts_with(path,$1||'/'))`, p.OldCloud)
			}
			if it.status == "already-cloud" && dbDone {
				already++
				record(progress{ID: p.ID, Name: p.Name, Status: "done-already"})
			} else {
				moved++
				batchMoved++
				record(progress{ID: p.ID, Name: p.Name, Status: "moved", Rows: affected,
					Detail: p.OldCloud + " -> " + p.NewCloud})
			}
		}
		// batch verification: list each touched target once
		for dstDir, names := range touchedTargets {
			entries, err := client.ListDir(ctx, dirIDs[dstDir], drives.PriorityBatch)
			if err != nil {
				fatal("verify list "+dstDir, err)
			}
			present := byName(entries)
			missing := 0
			for _, n := range names {
				if _, ok := present[n]; !ok {
					missing++
					fmt.Printf("  VERIFY MISSING in media/%s: %s\n", dstDir, n)
				}
			}
			fmt.Printf("batch verify media/%s: listed=%d moved-in-batch=%d missing=%d\n",
				dstDir, len(entries), len(names), missing)
			if missing > 0 {
				fmt.Println("STOP: batch verification failed")
				os.Exit(4)
			}
			// refresh incremental set from authoritative listing
			dirNames[dstDir] = present
		}
		fmt.Printf("batch %d-%d done: moved=%d processed=%d/%d total-moved=%d skipped=%d already=%d\n",
			batchStart, end, batchMoved, processed, len(items), moved, skipped, already)
		time.Sleep(2 * time.Second)
	}
	fmt.Printf("DONE processed=%d moved=%d skipped=%d already=%d\n", processed, moved, skipped, already)
}

func rewriteStrm(p planEntry) error {
	oldPrefix := "/CloudNAS/光鸭云盘/" + p.OldCloud + "/"
	newPrefix := "/CloudNAS/光鸭云盘/" + p.NewCloud + "/"
	return filepath.Walk(p.NewDir, func(fp string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(strings.ToLower(info.Name()), ".strm") {
			return err
		}
		b, err := os.ReadFile(fp)
		if err != nil {
			return err
		}
		s := string(b)
		if strings.Contains(s, oldPrefix) {
			s = strings.ReplaceAll(s, oldPrefix, newPrefix)
			return os.WriteFile(fp, []byte(s), 0o644)
		}
		return nil
	})
}

func fatal(what string, err error) {
	fmt.Fprintf(os.Stderr, "FATAL %s: %v\n", what, err)
	os.Exit(1)
}
