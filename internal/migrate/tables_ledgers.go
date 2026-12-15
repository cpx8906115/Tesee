package migrate

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// --- subscriptions & candidates -------------------------------------

func (e *engine) importSubs() error {
	rep := e.rep("tesee_subs", "subscriptions")
	now := time.Now().UTC()
	cols := []string{"title", "tmdb_id", "media_type", "year",
		"season", "total_episodes", "status", "last_checked_at",
		"next_check_at", "fail_streak", "created_at", "updated_at"}
	compare := []string{"title", "tmdb_id", "media_type", "year",
		"season", "total_episodes", "status", "fail_streak"}
	count, present, err := e.scanTable(rep, "tesee_subs", func(r Row) error {
		status := sStr(r, "state")
		if status == "" {
			status = "following"
		}
		if !sBool(r, "enabled") && status == "following" {
			status = "paused"
		}
		vals := []any{sStr(r, "title"), sInt(r, "tmdb_id"),
			mediaTypeOr(sStr(r, "media_type")), sInt(r, "year"),
			sInt(r, "season"), sInt(r, "total_eps"), status,
			sTime(r, "last_check"), sTime(r, "next_search_at"),
			sInt(r, "search_backoff_streak"),
			timeOr(sTime(r, "created"), now), now}
		existing, _ := e.lookupMap("tesee_subs", r.RowID)
		if existing == 0 && sInt(r, "tmdb_id") > 0 {
			id, found, err := e.findID(`
SELECT id FROM subscriptions
WHERE tmdb_id=$1 AND media_type=$2 AND season=$3 ORDER BY id LIMIT 1`,
				sInt(r, "tmdb_id"), mediaTypeOr(sStr(r, "media_type")),
				sInt(r, "season"))
			if err != nil {
				return err
			}
			if found {
				existing = id
			}
		}
		id, err := e.upsertByID(rep, "subscriptions", existing, cols, vals, compare)
		if err != nil {
			return err
		}
		if err := e.recordMap("tesee_subs", r.RowID, "subscriptions", id); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	if count > 0 {
		e.warn("tesee_subs 的 rule_id/pan_pref/missing_eps 等字段目标无对应列，未导入（缺集由 Tesea 重算）")
	}
	return nil
}

func mediaTypeOr(s string) string {
	if s == "" {
		return "tv"
	}
	return s
}

func (e *engine) importCandidates() error {
	rep := e.rep("tesee_candidates", "sub_candidates")
	now := time.Now().UTC()
	cols := []string{"sub_id", "source", "resource_key", "title",
		"year", "season", "episode_from", "episode_to", "score",
		"vetoed", "veto_reason", "status", "points", "detail",
		"created_at", "updated_at"}
	compare := []string{"title", "season", "episode_from",
		"episode_to", "score", "vetoed", "status", "points", "detail"}
	_, present, err := e.scanTable(rep, "tesee_candidates", func(r Row) error {
		subID, ok := e.lookupMap("tesee_subs", sInt(r, "sub_id"))
		if !ok {
			rep.Skip++
			return nil
		}
		key := sStr(r, "slug")
		if key == "" {
			key = sStr(r, "link_hash")
		}
		if key == "" {
			key = sStr(r, "resource_id")
		}
		if key == "" {
			key = "tesee-candidate-" + strconv.FormatInt(r.RowID, 10)
		}
		epFrom, epTo := episodeRange(sStr(r, "episodes_json"))
		status := sStr(r, "status")
		vetoed := status == "vetoed" || status == "rejected"
		switch status {
		case "pending", "accepted", "rejected", "done":
		case "vetoed":
			status = "rejected"
		case "unlocked", "transferred", "archived":
			status = "done"
		default:
			status = "pending"
		}
		detail := detailJSON(map[string]any{
			"link": sStr(r, "link"), "access_code": sStr(r, "access_code"),
			"pan_type": sStr(r, "pan_type"), "res": sStr(r, "res"),
			"size_text": sStr(r, "size_text"), "size_bytes": sInt(r, "size_bytes"),
			"needs_unlock":     sBool(r, "needs_unlock"),
			"episode_range":    sStr(r, "episode_range"),
			"rule_explanation": sStr(r, "rule_explanation"),
			"tmdb_id":          sStr(r, "tmdb_id"),
		})
		vals := []any{subID, sStr(r, "source"), key, sStr(r, "title"),
			int64(0), sInt(r, "season"), epFrom, epTo,
			sFloat(r, "score"), vetoed, sStr(r, "rule_explanation"),
			status, sInt(r, "points"), detail,
			timeOr(sTime(r, "first_seen"), now),
			timeOr(sTime(r, "last_seen"), now)}
		existing, _ := e.lookupMap("tesee_candidates", r.RowID)
		if existing == 0 && subID > 0 {
			id, found, err := e.findID(
				"SELECT id FROM sub_candidates WHERE sub_id=$1 AND source=$2 AND resource_key=$3",
				subID, sStr(r, "source"), key)
			if err != nil {
				return err
			}
			if found {
				existing = id
			}
		}
		id, err := e.upsertByID(rep, "sub_candidates", existing, cols, vals, compare)
		if err != nil {
			return err
		}
		if err := e.recordMap("tesee_candidates", r.RowID, "sub_candidates", id); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	return nil
}

func episodeRange(raw string) (int64, int64) {
	var eps []int64
	if json.Unmarshal([]byte(raw), &eps) != nil || len(eps) == 0 {
		return 0, 0
	}
	lo, hi := eps[0], eps[0]
	for _, ep := range eps {
		if ep < lo {
			lo = ep
		}
		if ep > hi {
			hi = ep
		}
	}
	return lo, hi
}

// --- unlock / transfer / archive ledgers -----------------------------
// These are the anti-duplicate-spend records: importing them is what
// stops Tesea re-unlocking (and re-paying for) resources Tesee
// already unlocked. Statuses are normalised to the target vocabulary
// (pending|unlocked|failed); unknown values keep their raw form in
// detail and land as their lower-cased selves only if recognised.

func unlockStatus(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case s == "":
		return "pending"
	case strings.Contains(s, "fail") || strings.Contains(s, "error"):
		return "failed"
	case strings.Contains(s, "success") || strings.Contains(s, "ok") ||
		strings.Contains(s, "unlock") || strings.Contains(s, "done"):
		return "unlocked"
	default:
		return s
	}
}

func (e *engine) importUnlockLog() error {
	rep := e.rep("tesee_unlock_log", "unlock_ledger")
	now := time.Now().UTC()
	cols := []string{"source", "resource_key", "title", "points",
		"status", "detail", "hidden", "created_at", "updated_at"}
	compare := []string{"title", "points", "status", "detail", "hidden"}
	_, present, err := e.scanTable(rep, "tesee_unlock_log", func(r Row) error {
		key := sStr(r, "slug")
		if key == "" {
			key = "tesee-unlock-" + strconv.FormatInt(r.RowID, 10)
		}
		points := int64(0)
		if r.Col("points_before") != nil && r.Col("points_after") != nil {
			points = sInt(r, "points_before") - sInt(r, "points_after")
			if points < 0 {
				points = 0
			}
		}
		detail := detailJSON(map[string]any{
			"link": sStr(r, "link"), "pan_type": sStr(r, "pan_type"),
			"episode_range": sStr(r, "episode_range"),
			"size_text":     sStr(r, "size_text"), "res": sStr(r, "res"),
			"error": sStr(r, "error"), "raw_status": sStr(r, "status"),
			"points_before": sInt(r, "points_before"),
			"points_after":  sInt(r, "points_after"),
		})
		ts := timeOr(sTime(r, "ts"), now)
		vals := []any{sStr(r, "source"), key, sStr(r, "title"),
			points, unlockStatus(sStr(r, "status")), detail,
			sBool(r, "hidden"), ts, ts}
		existing, _ := e.lookupMap("tesee_unlock_log", r.RowID)
		if existing == 0 {
			id, found, err := e.findID(
				"SELECT id FROM unlock_ledger WHERE source=$1 AND resource_key=$2",
				sStr(r, "source"), key)
			if err != nil {
				return err
			}
			if found {
				existing = id
			}
		}
		id, err := e.upsertByID(rep, "unlock_ledger", existing, cols, vals, compare)
		if err != nil {
			return err
		}
		if err := e.recordMap("tesee_unlock_log", r.RowID, "unlock_ledger", id); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	return nil
}

func (e *engine) importTransfers() error {
	rep := e.rep("tesee_transfers", "transfer_records")
	if !e.src.HasTable("tesee_transfers") {
		return nil
	}
	now := time.Now().UTC()
	cols := []string{"source", "drive", "resource_key", "title",
		"target_path", "status", "detail", "hidden",
		"created_at", "updated_at"}
	compare := []string{"drive", "resource_key", "target_path",
		"status", "detail", "hidden"}
	// Unlock slug lookup for resource_key continuity. The unlock
	// table was already streamed by importUnlockLog and dropped;
	// re-scan it here keeping only id->slug, then drop that too
	// when this step returns. Only non-empty slugs are kept (an
	// empty slug falls back to share_url below, as before).
	slugByUnlock := map[int64]string{}
	if _, _, err := e.src.Scan("tesee_unlock_log", func(r Row) error {
		if slug := sStr(r, "slug"); slug != "" {
			slugByUnlock[r.RowID] = slug
		}
		return nil
	}); err != nil {
		return err
	}
	_, _, err := e.scanTable(rep, "tesee_transfers", func(r Row) error {
		key := slugByUnlock[sInt(r, "unlock_id")]
		if key == "" {
			key = sStr(r, "share_url")
		}
		detail := detailJSON(map[string]any{
			"share_url": sStr(r, "share_url"), "error": sStr(r, "error"),
			"detail": sStr(r, "detail"), "retry_count": sInt(r, "retry_count"),
		})
		ts := timeOr(sTime(r, "ts"), now)
		vals := []any{"", sStr(r, "pan"), key, "",
			sStr(r, "target_dir"), statusOr(sStr(r, "status"), "pending"),
			detail, sBool(r, "hidden"), ts, ts}
		existing, _ := e.lookupMap("tesee_transfers", r.RowID)
		id, err := e.upsertByID(rep, "transfer_records", existing, cols, vals, compare)
		if err != nil {
			return err
		}
		if err := e.recordMap("tesee_transfers", r.RowID, "transfer_records", id); err != nil {
			return err
		}
		return nil
	})
	return err
}

func statusOr(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func (e *engine) importArchiveHistory() error {
	rep := e.rep("history", "archive_records")
	now := time.Now().UTC()
	cols := []string{"source", "drive", "title", "target_path",
		"strm_path", "file_count", "total_size", "status", "detail",
		"hidden", "created_at", "updated_at"}
	compare := []string{"title", "target_path", "strm_path", "status", "detail"}
	_, present, err := e.scanTable(rep, "history", func(r Row) error {
		detail := detailJSON(map[string]any{
			"source_path": sStr(r, "source_path"),
			"file_name":   sStr(r, "file_name"),
			"tmdb_id":     sInt(r, "tmdb_id"),
			"season":      sInt(r, "season"),
			"episode":     sInt(r, "episode"),
			"error":       sStr(r, "error"),
		})
		ts := timeOr(sTime(r, "created"), now)
		vals := []any{"history", "", sStr(r, "title"),
			sStr(r, "target_path"), sStr(r, "strm_path"),
			int64(0), int64(0), statusOr(sStr(r, "status"), "pending"),
			detail, false, ts, ts}
		existing, _ := e.lookupMap("history", r.RowID)
		id, err := e.upsertByID(rep, "archive_records", existing, cols, vals, compare)
		if err != nil {
			return err
		}
		if err := e.recordMap("history", r.RowID, "archive_records", id); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	return nil
}

func (e *engine) importQBArchive() error {
	rep := e.rep("mp_download_archive_log", "qb_archive_state")
	now := time.Now().UTC()
	_, present, err := e.scanTable(rep, "mp_download_archive_log", func(r Row) error {
		hash := sStr(r, "hash")
		if hash == "" {
			rep.Skip++
			return nil
		}
		detail := detailJSON(map[string]any{
			"category":     sStr(r, "category"),
			"content_path": sStr(r, "content_path"),
			"detail":       sStr(r, "detail"),
		})
		status := statusOr(sStr(r, "status"), "pending")
		existing := false
		var oldStatus, oldDetail string
		err := e.tx.QueryRow(e.ctx,
			"SELECT status, detail::text FROM qb_archive_state WHERE hash=$1",
			hash).Scan(&oldStatus, &oldDetail)
		if err == nil {
			existing = true
		}
		if !existing {
			rep.Insert++
			if !e.dry {
				_, err = e.tx.Exec(e.ctx, `
INSERT INTO qb_archive_state(hash, name, status, detail, attempts,
  last_attempt, created_at, updated_at)
VALUES($1,$2,$3,$4::jsonb,$5,$6,$7,$8)`,
					hash, sStr(r, "name"), status, detail,
					sInt(r, "attempts"), sTime(r, "updated"),
					timeOr(sTime(r, "created"), now),
					timeOr(sTime(r, "updated"), now))
				if err != nil {
					return err
				}
			}
			return nil
		}
		if oldStatus == status && valuesEqual(oldDetail, detail) {
			rep.Merge++
		} else {
			rep.Overwrite++
			if !e.dry {
				_, err = e.tx.Exec(e.ctx, `
UPDATE qb_archive_state SET name=$2, status=$3, detail=$4::jsonb,
  attempts=$5, updated_at=now() WHERE hash=$1`,
					hash, sStr(r, "name"), status, detail, sInt(r, "attempts"))
				if err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	return nil
}

// --- PT --------------------------------------------------------------

func (e *engine) importPTSites() error {
	rep := e.rep("pt_sites", "pt_sites")
	now := time.Now().UTC()
	cols := []string{"name", "base_url", "enabled",
		"created_at", "updated_at"}
	compare := []string{"name", "base_url", "enabled"}
	dropped := false
	_, present, err := e.scanTable(rep, "pt_sites", func(r Row) error {
		vals := []any{sStr(r, "name"), sStr(r, "base_url"),
			sBool(r, "enabled"),
			timeOr(sTime(r, "created"), now),
			timeOr(sTime(r, "updated"), now)}
		existing, _ := e.lookupMap("pt_sites", r.RowID)
		if existing == 0 && sStr(r, "base_url") != "" {
			id, found, err := e.findID(
				"SELECT id FROM pt_sites WHERE base_url=$1 ORDER BY id LIMIT 1",
				sStr(r, "base_url"))
			if err != nil {
				return err
			}
			if found {
				existing = id
			}
		}
		id, err := e.upsertByID(rep, "pt_sites", existing, cols, vals, compare)
		if err != nil {
			return err
		}
		if err := e.recordMap("pt_sites", r.RowID, "pt_sites", id); err != nil {
			return err
		}
		if sStr(r, "category") != "" || sStr(r, "cat_movie") != "" ||
			notEmptyJSON(r, "last_stats_json") {
			dropped = true
		}
		// Cookie: settings.pt_site_cookie_{old} -> pt_site_cookie_{new},
		// decrypted with the old key, re-encrypted with the new.
		if raw, ok := e.ptCookies[r.RowID]; ok {
			plain, ok := e.decryptSource(raw)
			if !ok {
				e.report.SecretsFailed++
				e.warn("PT 站点 %s 的 cookie 无法解密，已跳过", sStr(r, "name"))
				return nil
			}
			key := "pt_site_cookie_" + strconv.FormatInt(id, 10)
			if id < 0 {
				// Dry-run: target id unknown yet; count as insert
				// under settings without touching the map.
				srep := e.rep("settings", "settings")
				srep.Insert++
				return nil
			}
			srep := e.rep("settings", "settings")
			if err := e.writeSetting(srep, e.settingsExisting, key, plain, true); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	if dropped {
		e.warn("pt_sites 的 category/cat_movie/cat_tv/last_stats 目标无对应列，未导入")
	}
	// Cookies whose site row is gone.
	for oldID := range e.ptCookies {
		if _, ok := e.lookupMap("pt_sites", oldID); !ok {
			e.rep("settings", "settings").Skip++
			e.warn("settings.pt_site_cookie_%d 无对应 PT 站点，已跳过", oldID)
		}
	}
	// Cookies and the existing-settings snapshot are consumed;
	// release them before the remaining steps.
	e.ptCookies = nil
	e.settingsExisting = nil
	return nil
}

func (e *engine) importPTSubs() error {
	rep := e.rep("pt_subs", "pt_subs")
	now := time.Now().UTC()
	cols := []string{"title", "tmdb_id", "season", "total_episodes",
		"status", "last_checked_at", "next_check_at", "fail_streak",
		"created_at", "updated_at"}
	compare := []string{"title", "tmdb_id", "season",
		"total_episodes", "status", "fail_streak"}
	count, present, err := e.scanTable(rep, "pt_subs", func(r Row) error {
		status := sStr(r, "state")
		if status == "" {
			status = "following"
		}
		if !sBool(r, "enabled") && status == "following" {
			status = "paused"
		}
		vals := []any{sStr(r, "title"), sInt(r, "tmdb_id"),
			sInt(r, "season"), sInt(r, "total_eps"), status,
			sTime(r, "last_check"), sTime(r, "next_search_at"),
			sInt(r, "search_backoff_streak"),
			timeOr(sTime(r, "created"), now),
			timeOr(sTime(r, "updated"), now)}
		existing, _ := e.lookupMap("pt_subs", r.RowID)
		if existing == 0 && sInt(r, "tmdb_id") > 0 {
			id, found, err := e.findID(`
SELECT id FROM pt_subs WHERE tmdb_id=$1 AND season=$2 ORDER BY id LIMIT 1`,
				sInt(r, "tmdb_id"), sInt(r, "season"))
			if err != nil {
				return err
			}
			if found {
				existing = id
			}
		}
		id, err := e.upsertByID(rep, "pt_subs", existing, cols, vals, compare)
		if err != nil {
			return err
		}
		if err := e.recordMap("pt_subs", r.RowID, "pt_subs", id); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	if count > 0 {
		e.warn("pt_subs 的 keywords/site_ids/min_seeders 等字段目标无对应列，未导入")
	}
	return nil
}

func (e *engine) importPTCheckins() error {
	rep := e.rep("pt_checkins", "pt_checkins")
	cols := []string{"site_id", "date", "success", "detail", "created_at"}
	compare := []string{"success", "detail"}
	now := time.Now().UTC()
	_, present, err := e.scanTable(rep, "pt_checkins", func(r Row) error {
		siteID, ok := e.lookupMap("pt_sites", sInt(r, "site_id"))
		date := strings.TrimSpace(sStr(r, "date"))
		if !ok || date == "" {
			rep.Skip++
			return nil
		}
		success := unlockStatus(sStr(r, "status")) == "unlocked" ||
			strings.Contains(strings.ToLower(sStr(r, "status")), "success")
		detail := sStr(r, "message")
		if b := sStr(r, "bonus"); b != "" {
			if detail != "" {
				detail += " "
			}
			detail += "bonus=" + b
		}
		vals := []any{siteID, date, success, detail,
			timeOr(sTime(r, "checked_at"), now)}
		existing, _ := e.lookupMap("pt_checkins", r.RowID)
		if existing == 0 && siteID > 0 {
			id, found, err := e.findID(
				"SELECT id FROM pt_checkins WHERE site_id=$1 AND date=$2::date",
				siteID, date)
			if err != nil {
				return err
			}
			if found {
				existing = id
			}
		}
		id, err := e.upsertByID(rep, "pt_checkins", existing, cols, vals, compare)
		if err != nil {
			return err
		}
		if err := e.recordMap("pt_checkins", r.RowID, "pt_checkins", id); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	return nil
}

// --- check-in / url cache / tasks ------------------------------------

func (e *engine) importCheckins() error {
	rep := e.rep("tesee_checkin_log", "checkin_records")
	// Source may hold several attempts per (site, day); target is
	// unique per (source, date): fold them.
	type agg struct {
		success  bool
		attempts int
		detail   string
		latest   *time.Time
	}
	folded := map[string]*agg{}
	var order []string
	_, present, err := e.scanTable(rep, "tesee_checkin_log", func(r Row) error {
		site, day := sStr(r, "site"), strings.TrimSpace(sStr(r, "day"))
		if site == "" || day == "" {
			rep.Skip++
			return nil
		}
		key := site + "\x00" + day
		a, ok := folded[key]
		if !ok {
			a = &agg{}
			folded[key] = a
			order = append(order, key)
		}
		a.attempts++
		if sBool(r, "ok") {
			a.success = true
		}
		if msg := sStr(r, "message"); msg != "" {
			a.detail = msg
		}
		if ts := sTime(r, "ts"); ts != nil {
			a.latest = ts
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	now := time.Now().UTC()
	for _, key := range order {
		parts := strings.SplitN(key, "\x00", 2)
		site, day := parts[0], parts[1]
		a := folded[key]
		var oldSuccess bool
		var oldDetail string
		err := e.tx.QueryRow(e.ctx,
			"SELECT success, detail FROM checkin_records WHERE source=$1 AND date=$2::date",
			site, day).Scan(&oldSuccess, &oldDetail)
		if err != nil { // no row
			rep.Insert++
			if !e.dry {
				_, err = e.tx.Exec(e.ctx, `
INSERT INTO checkin_records(source, date, success, attempts, detail,
  created_at, updated_at) VALUES($1,$2::date,$3,$4,$5,$6,$6)`,
					site, day, a.success, a.attempts, a.detail,
					timeOr(a.latest, now))
				if err != nil {
					return err
				}
			}
			continue
		}
		// Merge: success is sticky (already-signed = done).
		newSuccess := oldSuccess || a.success
		if newSuccess == oldSuccess && oldDetail == a.detail {
			rep.Merge++
			continue
		}
		rep.Overwrite++
		if !e.dry {
			_, err = e.tx.Exec(e.ctx, `
UPDATE checkin_records SET success=$3, attempts=GREATEST(attempts,$4),
  detail=$5, updated_at=now() WHERE source=$1 AND date=$2::date`,
				site, day, newSuccess, a.attempts, a.detail)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *engine) importURLCache() error {
	rep := e.rep("url_cache", "direct_url_cache")
	now := time.Now().UTC()
	_, present, err := e.scanTable(rep, "url_cache", func(r Row) error {
		key, url := sStr(r, "cache_key"), sStr(r, "url")
		expires := sTime(r, "expires_at")
		if key == "" || url == "" || expires == nil || expires.Before(now) {
			rep.Skip++ // expired direct links are worthless
			return nil
		}
		var oldURL string
		err := e.tx.QueryRow(e.ctx,
			"SELECT url FROM direct_url_cache WHERE cache_key=$1", key).Scan(&oldURL)
		if err != nil {
			rep.Insert++
			if !e.dry {
				_, err = e.tx.Exec(e.ctx, `
INSERT INTO direct_url_cache(cache_key, url, user_agent, expires_at, created_at)
VALUES($1,$2,$3,$4,$5)`, key, url, sStr(r, "ua"), expires,
					timeOr(sTime(r, "created"), now))
				if err != nil {
					return err
				}
			}
			return nil
		}
		if oldURL == url {
			rep.Merge++
		} else {
			rep.Overwrite++
			if !e.dry {
				_, err = e.tx.Exec(e.ctx, `
UPDATE direct_url_cache SET url=$2, user_agent=$3, expires_at=$4
WHERE cache_key=$1`, key, url, sStr(r, "ua"), expires)
				if err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	return nil
}

func (e *engine) importTasks() error {
	rep := e.rep("tesee_tasks", "job_runs")
	now := time.Now().UTC()
	cols := []string{"job", "status", "started_at", "finished_at", "error"}
	compare := []string{"job", "status", "error"}
	_, present, err := e.scanTable(rep, "tesee_tasks", func(r Row) error {
		status := "success"
		if !sBool(r, "ok") {
			status = "failed"
		}
		started := timeOr(sTime(r, "last_run"), now)
		vals := []any{sStr(r, "name"), status, started, started,
			sStr(r, "message")}
		existing, _ := e.lookupMap("tesee_tasks", r.RowID)
		// tesee_tasks PK is name (text); RowID still unique per row
		// in the b-tree, so the identity map works, but a renamed
		// task would duplicate — acceptable for run history.
		id, err := e.upsertByID(rep, "job_runs", existing, cols, vals, compare)
		if err != nil {
			return err
		}
		if err := e.recordMap("tesee_tasks", r.RowID, "job_runs", id); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	return nil
}
