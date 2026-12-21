package mediaserver

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/cpx8906115/Tesee/core/people"
)

// Scan-time external-subtitle synchronisation and runtime
// backfill (2026-12-18 audit P1-2/P1-3).
//
// item_subtitles rows previously arrived only from the Tesee
// importer: sidecar files beside media were never indexed by
// the scanner, and rows whose files vanished stayed forever
// (105/112 DeliveryUrls pointed at absent files). Each scan
// now reconciles the root:
//   - sidecar subtitle files enumerated in the root are
//     indexed against the item sharing their stem
//     (movie.zh.srt / movie.srt beside movie.mkv or movie.strm);
//   - rows pointing under this root whose file is confirmed
//     absent (not enumerated AND stat says not-exist) are
//     deleted — rows outside the root (cloud logical paths)
//     are never touched by this root's scan, and a merely
//     unreadable file (permission error) is kept;
//   - stored language codes are normalised to ISO 639-2.

var subtitleExts = map[string]bool{
	".srt": true, ".ass": true, ".ssa": true, ".vtt": true, ".sup": true,
}

func isSubtitleFile(name string) bool {
	return subtitleExts[strings.ToLower(filepath.Ext(name))]
}

// sidecarLanguage derives the ISO language from a sidecar file
// name given the media stem it matched: "movie.zh.srt" with
// stem "movie" -> chi; "movie.srt" -> "".
func sidecarLanguage(subPath, mediaStem string) string {
	base := strings.TrimSuffix(filepath.Base(subPath), filepath.Ext(subPath))
	if base == mediaStem {
		return ""
	}
	suffix := strings.TrimPrefix(base, mediaStem+".")
	// First token wins: "zh.forced", "chs&eng" style suffixes.
	for _, sep := range []string{".", "&", "_", "-"} {
		if i := strings.Index(suffix, sep); i > 0 {
			// Keep BCP-47 forms (zh-CN) intact for the
			// normaliser; only split on non-language joins.
			if sep != "-" {
				suffix = suffix[:i]
			}
			break
		}
	}
	switch strings.ToLower(suffix) {
	case "forced", "default", "sdh", "cc":
		return ""
	}
	return people.NormalizeLanguageISO(suffix)
}

// syncSidecarSubtitles reconciles item_subtitles for one root
// against the subtitle files enumerated in it. Best-effort:
// failures log and report partial, never fail the scan.
// allowDelete must be false when enumeration was incomplete
// (walk errors / integrity gate / missing guard): a mount
// anomaly makes every stored subtitle look absent and the
// zombie cleanup would batch-delete live rows.
func (s *Service) syncSidecarSubtitles(ctx context.Context, root Root, subFiles []string, allowDelete bool) bool {
	rootPath := strings.TrimSuffix(root.Path, "/")
	prefix := rootPath + "/"
	// Cheap gate: nothing enumerated and no stored rows under
	// this root means nothing to do (the common case).
	var stored int
	if err := s.pool.QueryRow(ctx, `
SELECT COUNT(*) FROM item_subtitles sub
JOIN items i ON i.id=sub.item_id
WHERE i.root_id=$1 AND starts_with(sub.path, $2)`,
		root.ID, prefix).Scan(&stored); err != nil {
		s.log.Warn("sidecar sync: stored count failed", "root", root.Path, "err", err)
		return false
	}
	if len(subFiles) == 0 && stored == 0 {
		return true
	}
	enumerated := make(map[string]bool, len(subFiles))
	for _, p := range subFiles {
		enumerated[p] = true
	}
	// Zombie cleanup: rows under this root, not enumerated,
	// and confirmed absent on disk. Confirmation matters: an
	// enumeration that silently missed a subtree must not
	// delete live rows (same rule as missing accounting).
	rows, err := s.pool.Query(ctx, `
SELECT sub.id, sub.path, sub.language FROM item_subtitles sub
JOIN items i ON i.id=sub.item_id
WHERE i.root_id=$1 AND starts_with(sub.path, $2)`,
		root.ID, prefix)
	if err != nil {
		s.log.Warn("sidecar sync: stored rows failed", "root", root.Path, "err", err)
		return false
	}
	type storedSub struct {
		id       int64
		path     string
		language string
	}
	var existing []storedSub
	existingPaths := map[string]bool{}
	for rows.Next() {
		var sub storedSub
		if err := rows.Scan(&sub.id, &sub.path, &sub.language); err == nil {
			existing = append(existing, sub)
			existingPaths[sub.path] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		s.log.Warn("sidecar sync: stored rows incomplete", "root", root.Path, "err", err)
		return false
	}
	ok := true
	var zombies []int64
	for _, sub := range existing {
		if enumerated[sub.path] {
			continue
		}
		if _, err := os.Stat(sub.path); os.IsNotExist(err) {
			zombies = append(zombies, sub.id)
		}
		// Present or merely unreadable: keep the row.
	}
	if !allowDelete && len(zombies) > 0 {
		s.log.Warn("sidecar sync: enumeration incomplete, skipping subtitle row deletion",
			"root", root.Path, "would_remove", len(zombies))
		zombies = nil
	}
	// Mass-absence guard: even a clean walk of an empty/broken
	// mount enumerates nothing without errors. Deleting most
	// stored rows in one pass is never a real subtitle cleanup.
	if len(zombies) > 20 && len(existing) > 0 && len(zombies)*2 > len(existing) {
		s.log.Warn("sidecar sync: mass subtitle absence, skipping deletion (mount anomaly?)",
			"root", root.Path, "would_remove", len(zombies), "stored", len(existing))
		zombies = nil
		ok = false
	}
	if len(zombies) > 0 {
		if _, err := s.pool.Exec(ctx,
			`DELETE FROM item_subtitles WHERE id = ANY($1)`, zombies); err != nil {
			s.log.Warn("sidecar sync: zombie delete failed", "root", root.Path, "err", err)
			ok = false
		} else {
			s.log.Info("sidecar sync: removed absent subtitle rows",
				"root", root.Path, "removed", len(zombies))
		}
	}
	// Language normalisation for surviving rows of this root.
	for _, sub := range existing {
		if norm := people.NormalizeLanguageISO(sub.language); norm != sub.language {
			s.execLog(ctx,
				`UPDATE item_subtitles SET language=$2 WHERE id=$1`,
				sub.id, norm)
		}
	}
	if len(subFiles) == 0 {
		return ok
	}
	// Index new sidecars: map media stem (dir + stem) to item.
	// Multi-episode #eN leaves share the file; the base leaf
	// (path without suffix) owns the subtitle.
	irows, err := s.pool.Query(ctx, `
SELECT id, path FROM items
WHERE root_id=$1 AND type IN ('movie','episode','video')
  AND missing_rounds=0 AND path NOT LIKE '%#e%'`, root.ID)
	if err != nil {
		s.log.Warn("sidecar sync: items query failed", "root", root.Path, "err", err)
		return false
	}
	byStem := map[string]int64{}
	for irows.Next() {
		var id int64
		var path string
		if err := irows.Scan(&id, &path); err != nil {
			continue
		}
		stem := strings.TrimSuffix(path, filepath.Ext(path))
		byStem[stem] = id
	}
	irows.Close()
	if err := irows.Err(); err != nil {
		s.log.Warn("sidecar sync: items incomplete", "root", root.Path, "err", err)
		return false
	}
	added := 0
	for _, subPath := range subFiles {
		if existingPaths[subPath] {
			continue
		}
		dir := filepath.Dir(subPath)
		base := strings.TrimSuffix(filepath.Base(subPath), filepath.Ext(subPath))
		// Longest matching media stem wins (movie.zh matches
		// stem "movie", not a hypothetical "movie.zh" media).
		itemID, mediaStem := int64(0), ""
		for stem := base; ; {
			if id, hit := byStem[filepath.Join(dir, stem)]; hit {
				itemID, mediaStem = id, stem
				break
			}
			i := strings.LastIndex(stem, ".")
			if i <= 0 {
				break
			}
			stem = stem[:i]
		}
		if itemID == 0 {
			continue // orphan subtitle, no media item
		}
		codec := strings.TrimPrefix(strings.ToLower(filepath.Ext(subPath)), ".")
		if _, err := s.pool.Exec(ctx, `
INSERT INTO item_subtitles(item_id, path, language, codec, index_no)
VALUES($1,$2,$3,$4,
  COALESCE((SELECT MAX(index_no)+1 FROM item_subtitles WHERE item_id=$1),0))
ON CONFLICT(item_id, path) DO NOTHING`,
			itemID, subPath, sidecarLanguage(subPath, mediaStem), codec); err != nil {
			s.log.Warn("sidecar sync: insert failed", "path", subPath, "err", err)
			ok = false
			continue
		}
		added++
	}
	if added > 0 {
		s.log.Info("sidecar sync: indexed subtitle files",
			"root", root.Path, "added", added)
	}
	return ok
}

// backfillRuntimes repairs runtime=0 stock from data already in
// the library (cheap: both updates only touch zero rows):
//   - a series with no runtime inherits a known episode runtime;
//   - episodes with no runtime inherit their series runtime
//     (merge-group aware, so a sibling shell's scraped runtime
//     fills this root's episodes).
//
// Root-scoped on every scan; rootID=0 is the global pass.
// Series whose runtime is unknown everywhere are filled from
// TMDB season/detail data by the 时长回填 batch
// (runtime_backfill.go, which runs episodesFromSeriesRuntime
// before its TMDB fetches and this full pass after, so a
// single known episode cannot pre-empt exact season data),
// and a client-reported duration backfills at play time
// (UpdateProgressWithDuration).
func (s *Service) backfillRuntimes(ctx context.Context, rootID int64) {
	s.seriesRuntimeFromEpisodes(ctx, rootID)
	s.episodesFromSeriesRuntime(ctx, rootID)
}

// seriesRuntimeFromEpisodes: a series with no runtime inherits
// the median known episode runtime (median, so one long
// special does not become the series runtime).
func (s *Service) seriesRuntimeFromEpisodes(ctx context.Context, rootID int64) {
	s.execLog(ctx, `
UPDATE items sr SET runtime_ticks=(
  SELECT percentile_cont(0.5) WITHIN GROUP
    (ORDER BY e.runtime_ticks)::bigint
  FROM items e
  WHERE e.series_id=sr.id AND e.type='episode'
    AND e.runtime_ticks>0 AND e.missing_rounds=0)
WHERE ($1=0 OR sr.root_id=$1) AND sr.type='series' AND sr.runtime_ticks=0
  AND EXISTS (SELECT 1 FROM items e
    WHERE e.series_id=sr.id AND e.type='episode'
      AND e.runtime_ticks>0 AND e.missing_rounds=0)`, rootID)
}

// episodesFromSeriesRuntime: episodes with no runtime inherit
// their series runtime (merge-group aware).
func (s *Service) episodesFromSeriesRuntime(ctx context.Context, rootID int64) {
	s.execLog(ctx, `
UPDATE items e SET runtime_ticks=src.runtime_ticks
FROM (
  SELECT DISTINCT ON (par.id) par.id AS par_id, g.runtime_ticks
  FROM items par
  JOIN items g ON g.type='series' AND g.runtime_ticks>0 AND (
    g.id=par.id
    OR (par.tmdb_id>0 AND g.tmdb_id=par.tmdb_id
        AND g.library_id=par.library_id))
  WHERE par.type='series'
  ORDER BY par.id, (g.id=par.id) DESC, g.id
) src
WHERE ($1=0 OR e.root_id=$1) AND e.type='episode' AND e.runtime_ticks=0
  AND src.par_id=e.series_id`, rootID)
}
