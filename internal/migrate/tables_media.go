package migrate

import (
	"encoding/json"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
)

// --- settings --------------------------------------------------------

// Keys never imported: session/login material (incompatible hash),
// license state (Tesea ships community license), and the write-path
// gates — importing must not enable writes or TG polling.
var settingsSkip = map[string]string{
	"session_secret":       "会话密钥不迁移",
	"web_password_hash":    "管理员密码哈希格式不兼容（argon2/pbkdf2 vs bcrypt），切换后在 Tesea 重设",
	"cloud_write_enabled":  "写路径门控不导入（保持关闭，切换后手动开启）",
	"tg_poll_enabled":      "TG 轮询门控不导入（保持关闭，避免与 Tesee 双轮询）",
	"license_token":        "授权状态不迁移",
	"license_eol_token":    "授权状态不迁移",
	"license_machine_id":   "授权状态不迁移",
	"license_activated_at": "授权状态不迁移",
}

// sensitiveHints mirrors app/config.py SENSITIVE_HINTS.
var sensitiveHints = []string{
	"token", "password", "cookie", "secret", "key", "session",
	"credential", "hash",
}

func isSensitiveKey(key string) bool {
	lower := strings.ToLower(key)
	for _, h := range sensitiveHints {
		if strings.Contains(lower, h) {
			return true
		}
	}
	return false
}

type existingSetting struct {
	value  string
	secret bool
}

// decryptSource resolves a raw source settings value to plaintext.
// Returns ok=false when it is enc: ciphertext we cannot decrypt.
func (e *engine) decryptSource(raw string) (string, bool) {
	if !strings.HasPrefix(raw, "enc:") {
		return raw, true
	}
	if e.fernet == nil {
		return "", false
	}
	plain, err := e.fernet.Decrypt(raw)
	if err != nil {
		return "", false
	}
	e.report.SecretsOK++
	return plain, true
}

// writeSetting upserts one setting, re-encrypting secrets with the
// Tesea key, and counts insert/merge/overwrite into rep.
func (e *engine) writeSetting(rep *TableReport, existing map[string]existingSetting,
	key, plain string, secret bool) error {
	stored := plain
	if secret {
		enc, err := e.settings.EncryptValue(plain)
		if err != nil {
			return err
		}
		stored = enc
	}
	if old, ok := existing[key]; ok {
		oldPlain := old.value
		if old.secret {
			dec, err := e.settings.DecryptValue(old.value)
			if err != nil {
				oldPlain = "\x00undecryptable"
			} else {
				oldPlain = dec
			}
		}
		if oldPlain == plain && old.secret == secret {
			rep.Merge++
			return nil
		}
		rep.Overwrite++
		if !e.dry {
			_, err := e.tx.Exec(e.ctx,
				"UPDATE settings SET value=$2, secret=$3, updated_at=now() WHERE key=$1",
				key, stored, secret)
			if err != nil {
				return err
			}
		}
	} else {
		rep.Insert++
		if !e.dry {
			_, err := e.tx.Exec(e.ctx,
				"INSERT INTO settings(key, value, secret) VALUES($1,$2,$3)",
				key, stored, secret)
			if err != nil {
				return err
			}
		}
	}
	existing[key] = existingSetting{value: stored, secret: secret}
	return nil
}

func (e *engine) loadExistingSettings() (map[string]existingSetting, error) {
	out := map[string]existingSetting{}
	rows, err := e.tx.Query(e.ctx, "SELECT key, value, secret FROM settings")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var es existingSetting
		if err := rows.Scan(&k, &es.value, &es.secret); err != nil {
			return nil, err
		}
		out[k] = es
	}
	return out, rows.Err()
}

func (e *engine) importSettings() error {
	rep := e.rep("settings", "settings")
	// settings is the one table materialised whole: it is small
	// (hundreds of keys) and must be sorted by key before mapping
	// so tg_admin_id/tg_admin_ids precedence is deterministic.
	// Table() does not cache; t/rows are dropped on return.
	t, err := e.src.Table("settings")
	if err != nil {
		return err
	}
	if t == nil {
		e.warn("源库无 settings 表，跳过")
		return nil
	}
	rep.SourceRows = len(t.Rows)
	existing, err := e.loadExistingSettings()
	if err != nil {
		return err
	}
	e.settingsExisting = existing

	rows := t.Rows
	sort.Slice(rows, func(i, j int) bool {
		return sStr(rows[i], "key") < sStr(rows[j], "key")
	})
	hasAdminIDs := false
	for _, r := range rows {
		if sStr(r, "key") == "tg_admin_ids" && sStr(r, "value") != "" {
			hasAdminIDs = true
		}
	}
	for _, r := range rows {
		key := sStr(r, "key")
		raw := sStr(r, "value")
		if key == "" || raw == "" {
			rep.Skip++ // empty source value never overwrites target
			continue
		}
		if reason, skip := settingsSkip[key]; skip {
			rep.Skip++
			e.warn("settings.%s 跳过：%s", key, reason)
			continue
		}
		if strings.HasPrefix(key, "pt_site_cookie_") {
			// Remapped to the new site id in importPTSites.
			if oldID, err := strconv.ParseInt(strings.TrimPrefix(key, "pt_site_cookie_"), 10, 64); err == nil {
				e.ptCookies[oldID] = raw
				continue // counted there, under pt_sites
			}
		}
		plain, ok := e.decryptSource(raw)
		if !ok {
			rep.Skip++
			e.report.SecretsFailed++
			e.warn("settings.%s 无法解密（源 secret.key 不匹配或缺失），已跳过", key)
			continue
		}
		targetKey := key
		if key == "tg_admin_ids" {
			targetKey = "tg_admin_id" // Tesea key name (csv tolerated)
		}
		secret := strings.HasPrefix(raw, "enc:") || isSensitiveKey(key)
		if err := e.writeSetting(rep, existing, targetKey, plain, secret); err != nil {
			return err
		}
		// tg_chat_id doubles as the notify target; when no admin ids
		// were configured, seed tg_admin_id from it so briefs work.
		if key == "tg_chat_id" && !hasAdminIDs {
			if err := e.writeSetting(rep, existing, "tg_admin_id", plain, false); err != nil {
				return err
			}
			e.warn("settings.tg_admin_id 由 tg_chat_id 填充（源无 tg_admin_ids）")
		}
	}
	return nil
}

// --- users -----------------------------------------------------------

func (e *engine) importUsers() error {
	rep := e.rep("ms_users", "users")
	_, present, err := e.scanTable(rep, "ms_users", func(r Row) error {
		name := strings.TrimSpace(sStr(r, "name"))
		if name == "" {
			rep.Skip++
			return nil
		}
		isAdmin := sBool(r, "is_admin")
		hash := sStr(r, "password_hash")
		if !strings.HasPrefix(hash, "$2") { // not bcrypt
			if hash != "" {
				e.warn("用户 %s 的密码哈希非 bcrypt，未迁移（需在 Tesea 重设密码）", name)
			}
			hash = ""
		}
		id, err := e.ensureUser(rep, name, hash, isAdmin, true)
		if err != nil {
			return err
		}
		if err := e.recordMap("ms_users", r.RowID, "users", id); err != nil {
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

// ensureUser finds or creates a user by name. Existing users keep
// their password hash (never overwritten by import); is_admin only
// ever upgrades. count=false for placeholder users created from
// play-record user names (warned about in aggregate instead).
func (e *engine) ensureUser(rep *TableReport, name, hash string, isAdmin, count bool) (int64, error) {
	if id, ok := e.userByName[name]; ok {
		if count {
			rep.Merge++
		}
		return id, nil
	}
	var id int64
	var oldAdmin bool
	err := e.tx.QueryRow(e.ctx,
		"SELECT id, is_admin FROM users WHERE username=$1", name).Scan(&id, &oldAdmin)
	if err == nil {
		e.userByName[name] = id
		if isAdmin && !oldAdmin {
			if count {
				rep.Overwrite++
			}
			if !e.dry {
				_, err = e.tx.Exec(e.ctx,
					"UPDATE users SET is_admin=TRUE WHERE id=$1", id)
			}
		} else if count {
			rep.Merge++
		}
		return id, err
	}
	id, err = e.insertRow("users",
		[]string{"username", "password_hash", "is_admin"},
		[]any{name, hash, isAdmin})
	if err != nil {
		return 0, err
	}
	e.userByName[name] = id
	if count {
		rep.Insert++
	} else {
		e.placeholderUsers++
	}
	return id, nil
}

// --- libraries & roots ----------------------------------------------

func (e *engine) importLibraries() error {
	rep := e.rep("ms_libraries", "libraries+library_roots")
	now := time.Now().UTC()
	_, present, err := e.scanTable(rep, "ms_libraries", func(r Row) error {
		name := sStr(r, "name")
		libType := strings.ToLower(sStr(r, "lib_type"))
		if libType == "" {
			libType = "mixed"
		}
		cols := []string{"name", "type", "created_at", "updated_at"}
		vals := []any{name, libType,
			timeOr(sTime(r, "created_at"), now),
			timeOr(sTime(r, "updated_at"), now)}
		existing, _ := e.lookupMap("ms_libraries", r.RowID)
		if existing == 0 {
			if id, ok := e.libByKey[name+"\x00"+libType]; ok {
				existing = id
			} else if id, found, err := e.findID(
				"SELECT id FROM libraries WHERE name=$1 AND type=$2 ORDER BY id LIMIT 1",
				name, libType); err != nil {
				return err
			} else if found {
				existing = id
			}
		}
		libID, err := e.upsertByID(rep, "libraries", existing, cols, vals,
			[]string{"name", "type"})
		if err != nil {
			return err
		}
		e.libByKey[name+"\x00"+libType] = libID
		if err := e.recordMap("ms_libraries", r.RowID, "libraries", libID); err != nil {
			return err
		}
		// Roots: root_paths JSON, plus the legacy single path.
		var roots []string
		var parsed []string
		if json.Unmarshal([]byte(sStr(r, "root_paths")), &parsed) == nil {
			roots = append(roots, parsed...)
		}
		if p := sStr(r, "path"); p != "" {
			found := false
			for _, x := range roots {
				if x == p {
					found = true
				}
			}
			if !found {
				roots = append(roots, p)
			}
		}
		for _, rootPath := range roots {
			if rootPath == "" {
				continue
			}
			rootID, err := e.ensureRoot(libID, rootPath)
			if err != nil {
				return err
			}
			e.rootPaths[libID] = append(e.rootPaths[libID], rootRef{rootID, rootPath})
		}
		if notEmptyJSON(r, "image_policy_json") ||
			sStr(r, "scan_schedule") != "" {
			e.warn("媒体库 %s 的 image_policy/scan_schedule 目标无对应字段，未导入", name)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !present {
		e.warn("源库无 ms_libraries 表，跳过媒体库导入")
		return nil
	}
	return nil
}

func notEmptyJSON(r Row, col string) bool {
	v := strings.TrimSpace(sStr(r, col))
	return v != "" && v != "{}" && v != "[]"
}

func (e *engine) ensureRoot(libID int64, rootPath string) (int64, error) {
	key := strconv.FormatInt(libID, 10) + "\x00" + rootPath
	if id, ok := e.rootByKey[key]; ok {
		return id, nil
	}
	if libID > 0 {
		if id, found, err := e.findID(
			"SELECT id FROM library_roots WHERE library_id=$1 AND path=$2",
			libID, rootPath); err != nil {
			return 0, err
		} else if found {
			e.rootByKey[key] = id
			return id, nil
		}
	}
	id, err := e.insertRow("library_roots",
		[]string{"library_id", "path"}, []any{libID, rootPath})
	if err != nil {
		return 0, err
	}
	e.rootByKey[key] = id
	return id, nil
}

// rootFor picks the longest root path prefixing itemPath; falls back
// to the library's first root, creating one from the item's parent
// directory when the library has none.
func (e *engine) rootFor(libID int64, itemPath string) (int64, error) {
	best := rootRef{}
	for _, rr := range e.rootPaths[libID] {
		if itemPath == rr.path || strings.HasPrefix(itemPath, strings.TrimSuffix(rr.path, "/")+"/") {
			if len(rr.path) > len(best.path) {
				best = rr
			}
		}
	}
	if best.id != 0 {
		return best.id, nil
	}
	if roots := e.rootPaths[libID]; len(roots) > 0 {
		return roots[0].id, nil
	}
	dir := path.Dir(itemPath)
	id, err := e.ensureRoot(libID, dir)
	if err != nil {
		return 0, err
	}
	e.rootPaths[libID] = append(e.rootPaths[libID], rootRef{id, dir})
	e.warn("媒体库 %d 无根目录，已按条目路径推导根 %s", libID, dir)
	return id, nil
}

// --- items -----------------------------------------------------------

var itemCols = []string{
	"library_id", "root_id", "parent_id", "series_id", "type", "name",
	"sort_name", "overview", "year", "tmdb_id", "season_no",
	"episode_no", "path", "source_path", "is_strm", "file_size",
	"runtime_ticks", "community_rating", "genres", "poster_path",
	"backdrop_path", "match_confidence", "locked_fields",
	"missing_rounds", "added_at", "updated_at", "people_fetched_at",
}

var itemCompare = []string{
	"library_id", "root_id", "type", "name", "sort_name", "overview",
	"year", "tmdb_id", "season_no", "episode_no", "path",
	"source_path", "is_strm", "file_size", "runtime_ticks",
	"community_rating", "genres", "poster_path", "backdrop_path",
	"locked_fields", "missing_rounds", "people_fetched_at",
}

func (e *engine) importItems() error {
	rep := e.rep("ms_items", "items")
	// Person rows ride this same pass into people (schema v9),
	// counted on their own line; rep.SourceRows is reduced by
	// the person count below so totals count each source row once.
	repPeople := e.rep("ms_items(person)", "people")
	personRows := 0
	if !e.src.HasTable("ms_items") {
		return nil
	}
	now := time.Now().UTC()
	// ms_items is the production giant (~207k rows): it is streamed
	// twice from the file and never materialised. Between passes
	// only ID mappings are retained — the engine idMap (needed by
	// later steps), a compact parent-link map for the series walk,
	// and, during pass 1 only, a root+path dedupe map. The previous
	// implementation kept every Row (a map per row) in bySourceID
	// plus a pending slice for the whole import.
	type itemLink struct {
		parent int64
		series bool
	}
	var links map[int64]itemLink
	if !e.dry {
		links = map[int64]itemLink{}
	}
	type itemKey struct {
		rootID int64
		path   string
	}
	itemByKey := map[itemKey]int64{}
	dropped := map[string]bool{}

	// Pass 1: insert/update without parent/series (parents may have
	// higher source ids than children after Emby import).
	_, _, err := e.scanTable(rep, "ms_items", func(r Row) error {
		if links != nil {
			// All rows, including skipped ones: the pass-2 ancestor
			// walk traverses through them exactly as it did through
			// the old bySourceID map.
			links[r.RowID] = itemLink{
				parent: sInt(r, "parent_id"),
				series: sStr(r, "type") == "series",
			}
		}
		typ := sStr(r, "type")
		if e.onlyPeople && typ != "person" {
			rep.Skip++
			return nil
		}
		if typ == "person" {
			repPeople.SourceRows++
			personRows++
			return e.importPerson(repPeople, r, now)
		}
		srcLib := sInt(r, "library_id")
		libID, ok := e.lookupMap("ms_libraries", srcLib)
		if srcLib == 0 || !ok {
			rep.Skip++
			return nil
		}
		itemPath := sStr(r, "path")
		rootID, err := e.rootFor(libID, itemPath)
		if err != nil {
			return err
		}
		var matchConf any
		if v := r.Col("match_confidence"); v != nil {
			matchConf = sFloat(r, "match_confidence")
		}
		vals := []any{
			libID, rootID, nil, nil, typ, sStr(r, "name"),
			sStr(r, "sort_name"), sStr(r, "overview"),
			sInt(r, "year"), sInt(r, "tmdb_id"),
			sInt(r, "season_no"), sInt(r, "episode_no"),
			itemPath, sStr(r, "source_path"),
			strings.HasSuffix(strings.ToLower(itemPath), ".strm"),
			sInt(r, "file_size"), sInt(r, "runtime_ticks"),
			sFloat(r, "community_rating"), sJSONList(r, "genres_json"),
			sStr(r, "poster_path"), sStr(r, "backdrop_path"),
			matchConf, sJSONList(r, "locked_fields_json"),
			sInt(r, "missing_rounds"),
			timeOr(sTime(r, "added_at"), now),
			timeOr(sTime(r, "updated_at"), now),
			sTime(r, "people_fetched_at"),
		}
		existing, _ := e.lookupMap("ms_items", r.RowID)
		if existing == 0 {
			if id, ok := itemByKey[itemKey{rootID, itemPath}]; ok {
				existing = id
			} else if rootID > 0 && itemPath != "" {
				id, found, err := e.findID(
					"SELECT id FROM items WHERE root_id=$1 AND path=$2",
					rootID, itemPath)
				if err != nil {
					return err
				}
				if found {
					existing = id
				}
			}
		}
		targetID, err := e.upsertItem(rep, existing, vals)
		if err != nil {
			return err
		}
		itemByKey[itemKey{rootID, itemPath}] = targetID
		if err := e.recordMap("ms_items", r.RowID, "items", targetID); err != nil {
			return err
		}
		for _, col := range []string{"logo_path", "thumb_path",
			"collection_name", "custom_tags_json", "keywords_json",
			"official_rating", "manual_group_key"} {
			if v := sStr(r, col); v != "" && v != "[]" {
				dropped[col] = true
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	rep.SourceRows -= personRows
	// Release the dedupe map (it retains every item path string)
	// before pass 2; run()'s FreeOSMemory returns the heap.
	itemByKey = nil
	if len(dropped) > 0 {
		cols := make([]string, 0, len(dropped))
		for c := range dropped {
			cols = append(cols, c)
		}
		sort.Strings(cols)
		e.warn("ms_items 字段 %s 目标无对应列，未导入", strings.Join(cols, "/"))
	}
	// Pass 2: parent_id / series_id wiring, re-scanned from the
	// file. Dry-run skips it entirely (synthetic ids have nothing
	// to wire), as before.
	if e.dry || e.onlyPeople {
		return nil
	}
	_, _, err = e.scanTable(&TableReport{}, "ms_items", func(r Row) error {
		// Re-apply the pass-1 skip predicate: only rows imported in
		// pass 1 are wired. A skipped row may still carry a stale
		// idMap entry from a previous import and must stay untouched
		// (the old pending slice held imported rows only).
		if sStr(r, "type") == "person" || sInt(r, "library_id") == 0 {
			return nil
		}
		if _, ok := e.lookupMap("ms_libraries", sInt(r, "library_id")); !ok {
			return nil
		}
		targetID, ok := e.lookupMap("ms_items", r.RowID)
		if !ok {
			return nil
		}
		var parentID, seriesID any
		if srcParent := sInt(r, "parent_id"); srcParent != 0 {
			if id, ok := e.lookupMap("ms_items", srcParent); ok {
				parentID = id
			}
			// Walk up to the series ancestor.
			cur := srcParent
			for depth := 0; depth < 8 && cur != 0; depth++ {
				anc, ok := links[cur]
				if !ok {
					break
				}
				if anc.series {
					if id, ok := e.lookupMap("ms_items", cur); ok {
						seriesID = id
					}
					break
				}
				cur = anc.parent
			}
		}
		if sStr(r, "type") == "series" {
			seriesID = nil
		}
		_, err := e.tx.Exec(e.ctx,
			"UPDATE items SET parent_id=$2, series_id=$3 WHERE id=$1",
			targetID, parentID, seriesID)
		return err
	})
	return err
}

// upsertItem is upsertByID without touching parent/series on update
// (pass 2 owns them; resetting to NULL in pass 1 would also break
// the classify compare on re-runs).
func (e *engine) upsertItem(rep *TableReport, existing int64, vals []any) (int64, error) {
	if existing == 0 {
		id, err := e.insertRow("items", itemCols, vals)
		if err != nil {
			return 0, err
		}
		rep.Insert++
		return id, nil
	}
	overwrite, err := e.classify("items", existing, itemCols, vals, itemCompare)
	if err != nil {
		return 0, err
	}
	// Update all columns except parent_id/series_id (indexes 2,3).
	cols := append(append([]string{}, itemCols[:2]...), itemCols[4:]...)
	uv := append(append([]any{}, vals[:2]...), vals[4:]...)
	if err := e.updateRow("items", cols, uv, existing); err != nil {
		return 0, err
	}
	if overwrite {
		rep.Overwrite++
	} else {
		rep.Merge++
	}
	return existing, nil
}

// --- play states & records ------------------------------------------

func (e *engine) importPlayStates() error {
	rep := e.rep("ms_playstate", "play_states")
	_, present, err := e.scanTable(rep, "ms_playstate", func(r Row) error {
		userID, okU := e.lookupMap("ms_users", sInt(r, "user_id"))
		itemID, okI := e.lookupMap("ms_items", sInt(r, "item_id"))
		if !okU || !okI {
			rep.Skip++
			return nil
		}
		vals := []any{userID, itemID, sInt(r, "position_ticks"),
			sBool(r, "played"), sInt(r, "play_count"),
			sBool(r, "favorite"), sTime(r, "last_played_at")}
		// Merge semantics: never lose progress — play_count takes
		// the max, favorite is sticky, played is sticky.
		existing := false
		if userID > 0 && itemID > 0 {
			var n int
			err := e.tx.QueryRow(e.ctx,
				"SELECT count(*) FROM play_states WHERE user_id=$1 AND item_id=$2",
				userID, itemID).Scan(&n)
			if err != nil {
				return err
			}
			existing = n > 0
		}
		if !existing {
			rep.Insert++
			if !e.dry {
				if err := e.insertExec("play_states",
					[]string{"user_id", "item_id", "position_ticks",
						"played", "play_count", "favorite", "last_played_at"},
					vals); err != nil {
					return err
				}
			}
			return nil
		}
		rep.Merge++
		if !e.dry {
			_, err := e.tx.Exec(e.ctx, `
UPDATE play_states SET
  position_ticks=$3,
  played=played OR $4,
  play_count=GREATEST(play_count, $5),
  favorite=favorite OR $6,
  last_played_at=GREATEST(last_played_at, $7),
  updated_at=now()
WHERE user_id=$1 AND item_id=$2`, vals...)
			if err != nil {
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
	return nil
}

func (e *engine) importPlayRecords() error {
	rep := e.rep("play_records", "play_records")
	now := time.Now().UTC()
	_, present, err := e.scanTable(rep, "play_records", func(r Row) error {
		if _, done := e.lookupMap("play_records", r.RowID); done {
			rep.Merge++
			return nil
		}
		srcItem, err := strconv.ParseInt(strings.TrimSpace(sStr(r, "item_id")), 10, 64)
		if err != nil {
			rep.Skip++
			return nil
		}
		itemID, ok := e.lookupMap("ms_items", srcItem)
		if !ok {
			rep.Skip++ // item deleted since; target FK is NOT NULL
			return nil
		}
		userName := strings.TrimSpace(sStr(r, "user_name"))
		if userName == "" {
			userName = "admin"
		}
		userID, err := e.ensureUser(rep, userName, "", false, false)
		if err != nil {
			return err
		}
		event := sStr(r, "result")
		if event == "" {
			event = "start"
		}
		cols := []string{"user_id", "item_id", "event",
			"position_ticks", "client", "created_at"}
		vals := []any{userID, itemID, event, int64(0),
			sStr(r, "client"), timeOr(sTime(r, "created"), now)}
		id, err := e.insertRow("play_records", cols, vals)
		if err != nil {
			return err
		}
		rep.Insert++
		if err := e.recordMap("play_records", r.RowID, "play_records", id); err != nil {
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
	if e.placeholderUsers > 0 {
		e.warn("为 play_records 的 user_name 创建了 %d 个占位用户（无密码）",
			e.placeholderUsers)
	}
	return nil
}
