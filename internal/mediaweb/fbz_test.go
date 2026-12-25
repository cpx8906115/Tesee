package mediaweb_test

// FBZ A+B核心 :8320 backend integration: home shelves/stats,
// prefs (guest read-only), history, missing巡检， search
// hot/recent, logs merge, library-page filters, detail
// extras (countries/directors/writers/version_info).

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestFBZHomePrefsHistoryMissingSearchLogs(t *testing.T) {
	env := newBatch2Env(t)
	ctx := context.Background()
	admin := env.setupAdmin(t)
	viewerID := env.createUser(t, "viewer", "viewer-password", false)
	viewer := env.login(t, "viewer", "viewer-password")
	_ = env.settings.Set(ctx, "guest_enabled", "1")
	_ = env.settings.Set(ctx, "guest_username", "guest")
	env.createUser(t, "guest", "guest-password", false)
	guest := env.login(t, "guest", "guest-password")

	movieID := env.insertItem(t, "movie", "目标片", 2024, 555, `["剧情"]`, 9.0)
	otherID := env.insertItem(t, "movie", "另一部", 1995, 556, `["喜剧"]`, 7.0)
	seriesID := env.insertItem(t, "series", "缺集剧", 2023, 557, `["剧情"]`, 8.5)
	for _, ep := range []int{1, 2, 4} {
		if _, err := env.store.Pool().Exec(ctx, `
INSERT INTO items(library_id, root_id, parent_id, series_id, type,
  name, sort_name, season_no, episode_no, path)
VALUES($1,$2,$3,$3,'episode',$4,$4,1,$5,$6)`,
			env.libID, env.rootID, seriesID,
			fmt.Sprintf("E%d", ep), ep,
			fmt.Sprintf("/movies/缺集剧 S01E%02d.mkv", ep)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := env.store.Pool().Exec(ctx,
		`UPDATE items SET countries='["CN"]'::jsonb WHERE id=$1`,
		movieID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Pool().Exec(ctx, `
INSERT INTO play_states(user_id, item_id, played, play_count, last_played_at)
VALUES($1,$2,TRUE,1,now())`, viewerID, movieID); err != nil {
		t.Fatal(err)
	}

	// Home shelves + stats (original fields retained).
	code, body := viewer.do(t, "GET", "/api/home", nil)
	if code != 200 {
		t.Fatalf("home = %d %s", code, body)
	}
	var home struct {
		Libraries []map[string]any `json:"libraries"`
		Shelves   []struct {
			Key       string           `json:"key"`
			Kind      string           `json:"kind"`
			Title     string           `json:"title"`
			ItemCount int              `json:"item_count"`
			Items     []map[string]any `json:"items"`
		} `json:"shelves"`
		Stats struct {
			TotalLibraries int `json:"total_libraries"`
			TotalItems     int `json:"total_items"`
			Libraries      []struct {
				ID        int64   `json:"id"`
				ItemCount int     `json:"item_count"`
				Share     float64 `json:"share"`
			} `json:"libraries"`
		} `json:"stats"`
	}
	if err := json.Unmarshal(body, &home); err != nil {
		t.Fatal(err)
	}
	if len(home.Libraries) == 0 || home.Stats.TotalLibraries != 1 ||
		home.Stats.TotalItems != 3 {
		t.Fatalf("home stats = %+v libs=%d", home.Stats, len(home.Libraries))
	}
	var libShelf, ruleShelf bool
	for _, sh := range home.Shelves {
		if sh.Kind == "library" && sh.Key == fmt.Sprintf("lib-%d", env.libID) {
			libShelf = true
			if sh.ItemCount != 3 || len(sh.Items) != 3 {
				t.Fatalf("lib shelf = %+v", sh)
			}
		}
		if sh.Kind == "rule" {
			ruleShelf = true
		}
	}
	if !libShelf || !ruleShelf {
		t.Fatalf("shelves = %+v, want library + rule shelves", home.Shelves)
	}
	// GET /api/stats mirrors the home block.
	code, body = viewer.do(t, "GET", "/api/stats", nil)
	if code != 200 || !strings.Contains(string(body), `"total_items":3`) {
		t.Fatalf("stats = %d %s", code, body)
	}
	// home_hidden removes the shelf (admin PUT), stats stay.
	if code, body := admin.do(t, "PUT",
		fmt.Sprintf("/api/libraries/%d", env.libID),
		map[string]any{"home_hidden": true}); code != 200 {
		t.Fatalf("hide library = %d %s", code, body)
	}
	_, body = viewer.do(t, "GET", "/api/home", nil)
	if strings.Contains(string(body), fmt.Sprintf(`"key":"lib-%d"`, env.libID)) {
		t.Fatalf("hidden library still shelved: %s", body)
	}
	if code, _ := admin.do(t, "PUT",
		fmt.Sprintf("/api/libraries/%d", env.libID),
		map[string]any{"home_hidden": false, "sort_order": 5}); code != 200 {
		t.Fatalf("unhide library = %d", code)
	}

	// Prefs: viewer round-trip, guest 403, unknown key 400.
	code, body = viewer.do(t, "PUT", "/api/prefs", map[string]any{
		"home":  map[string]any{"order": []string{"lib-1"}, "style": "grid"},
		"theme": map[string]any{"mode": "dark", "brand": "amber"},
	})
	if code != 200 {
		t.Fatalf("put prefs = %d %s", code, body)
	}
	code, body = viewer.do(t, "GET", "/api/prefs", nil)
	if code != 200 || !strings.Contains(string(body), `"style":"grid"`) ||
		!strings.Contains(string(body), `"recent_searches":[]`) {
		t.Fatalf("get prefs = %d %s", code, body)
	}
	if code, _ := guest.do(t, "PUT", "/api/prefs",
		map[string]any{"theme": map[string]any{"mode": "light"}}); code != 403 {
		t.Fatalf("guest put prefs = %d, want 403", code)
	}
	if code, _ := viewer.do(t, "PUT", "/api/prefs",
		map[string]any{"bogus": map[string]any{}}); code != 400 {
		t.Fatalf("bogus prefs key = %d, want 400", code)
	}

	// History: the played movie, newest first.
	code, body = viewer.do(t, "GET", "/api/history?limit=10", nil)
	if code != 200 || !strings.Contains(string(body), `"total":1`) ||
		!strings.Contains(string(body), "目标片") {
		t.Fatalf("history = %d %s", code, body)
	}
	// History is film/TV only (0.10.52): audio-family items
	// and anything in a music/audiobooks library stay out of
	// both the page and the total, even when played more
	// recently. Play rows themselves are not deleted.
	for _, typ := range []string{"audio", "album", "audiobook"} {
		id := env.insertItem(t, typ, "历史音乐"+typ, 2024, 0, `[]`, 0)
		if _, err := env.store.Pool().Exec(ctx, `
INSERT INTO play_states(user_id, item_id, played, play_count, last_played_at)
VALUES($1,$2,TRUE,1,now()+interval '1 hour')`, viewerID, id); err != nil {
			t.Fatal(err)
		}
	}
	var musicLibID, musicItemID int64
	if err := env.store.Pool().QueryRow(ctx, `
INSERT INTO libraries(name, type) VALUES('音乐','music') RETURNING id`).
		Scan(&musicLibID); err != nil {
		t.Fatal(err)
	}
	if err := env.store.Pool().QueryRow(ctx, `
INSERT INTO items(library_id, type, name, sort_name, path)
VALUES($1,'movie','音乐库里的片','音乐库里的片','/music/x.mkv')
RETURNING id`, musicLibID).Scan(&musicItemID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Pool().Exec(ctx, `
INSERT INTO play_states(user_id, item_id, played, play_count, last_played_at)
VALUES($1,$2,TRUE,1,now()+interval '2 hours')`, viewerID, musicItemID); err != nil {
		t.Fatal(err)
	}
	code, body = viewer.do(t, "GET", "/api/history?limit=10", nil)
	if code != 200 || !strings.Contains(string(body), `"total":1`) ||
		!strings.Contains(string(body), "目标片") ||
		strings.Contains(string(body), "历史音乐") ||
		strings.Contains(string(body), "音乐库里的片") {
		t.Fatalf("history with music plays = %d %s, want film/TV only total 1", code, body)
	}

	// Missing: 缺集剧 S1 missing E3.
	code, body = viewer.do(t, "GET", "/api/missing", nil)
	if code != 200 || !strings.Contains(string(body), "缺集剧") ||
		!strings.Contains(string(body), `"missing":[3]`) ||
		!strings.Contains(string(body), `"total":1`) {
		t.Fatalf("missing = %d %s", code, body)
	}

	// Library-page filters: country / year range / unplayed.
	itemsTotal := func(path string) int {
		code, body := viewer.do(t, "GET", path, nil)
		if code != 200 {
			t.Fatalf("GET %s = %d %s", path, code, body)
		}
		return int(batch2Decode(t, body)["total"].(float64))
	}
	if n := itemsTotal("/api/media/items?country=CN"); n != 1 {
		t.Errorf("country=CN total = %d, want 1", n)
	}
	if n := itemsTotal("/api/media/items?year_min=1990&year_max=1999"); n != 1 {
		t.Errorf("year range total = %d, want 1 （另一部）", n)
	}
	// Unplayed top-level: 另一部 + 缺集剧 (目标片 played).
	if n := itemsTotal("/api/media/items?unplayed=1"); n != 2 {
		t.Errorf("unplayed total = %d, want 2", n)
	}
	_ = otherID

	// History dedupe (0.10.53): one card per media, latest
	// play wins. 缺集剧 E1/E2/E4 all played -> only E4 (the
	// most recent); a second version of 目标片 (same TMDB)
	// played later replaces the first. Total counts media,
	// not plays. Favorites hide the music family the same
	// way history does.
	epRows, err := env.store.Pool().Query(ctx, `
SELECT id, episode_no FROM items
WHERE series_id=$1 AND type='episode' ORDER BY episode_no`, seriesID)
	if err != nil {
		t.Fatal(err)
	}
	epIDs := map[int]int64{}
	for epRows.Next() {
		var id int64
		var no int
		if err := epRows.Scan(&id, &no); err != nil {
			t.Fatal(err)
		}
		epIDs[no] = id
	}
	epRows.Close()
	for i, no := range []int{1, 2, 4} {
		if _, err := env.store.Pool().Exec(ctx, fmt.Sprintf(`
INSERT INTO play_states(user_id, item_id, played, play_count, last_played_at)
VALUES($1,$2,TRUE,1,now()+interval '%d hours')`, 3+i),
			viewerID, epIDs[no]); err != nil {
			t.Fatal(err)
		}
	}
	dupMovieID := env.insertItem(t, "movie", "目标片4K版", 2024, 555, `["剧情"]`, 9.0)
	if _, err := env.store.Pool().Exec(ctx, `
INSERT INTO play_states(user_id, item_id, played, play_count, last_played_at)
VALUES($1,$2,TRUE,1,now()+interval '6 hours')`, viewerID, dupMovieID); err != nil {
		t.Fatal(err)
	}
	code, body = viewer.do(t, "GET", "/api/history?limit=10", nil)
	var hist struct {
		Total int `json:"total"`
		Items []struct {
			ID        int64  `json:"id"`
			Name      string `json:"name"`
			Type      string `json:"type"`
			EpisodeNo int    `json:"episode_no"`
		} `json:"items"`
	}
	if code != 200 || json.Unmarshal(body, &hist) != nil {
		t.Fatalf("history dedupe = %d %s", code, body)
	}
	if hist.Total != 2 || len(hist.Items) != 2 ||
		hist.Items[0].ID != dupMovieID ||
		hist.Items[1].ID != epIDs[4] || hist.Items[1].EpisodeNo != 4 {
		t.Fatalf("history dedupe = %+v, want [目标片4K版 E4] total 2", hist)
	}
	// Page 2 of size 1 is the episode, no repeats/holes.
	code, body = viewer.do(t, "GET", "/api/history?limit=1&offset=1", nil)
	if code != 200 || json.Unmarshal(body, &hist) != nil ||
		hist.Total != 2 || len(hist.Items) != 1 ||
		hist.Items[0].ID != epIDs[4] {
		t.Fatalf("history page2 = %d %s", code, body)
	}
	// Favorites: movie + audio-family + music-library item
	// all favorited, only the movie surfaces on 8320.
	if _, err := env.store.Pool().Exec(ctx, `
UPDATE play_states SET favorite=TRUE
WHERE user_id=$1 AND item_id IN ($2,$3)`,
		viewerID, movieID, musicItemID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Pool().Exec(ctx, `
UPDATE play_states ps SET favorite=TRUE FROM items i
WHERE ps.item_id=i.id AND ps.user_id=$1
  AND i.type IN ('audio','album','audiobook')`, viewerID); err != nil {
		t.Fatal(err)
	}
	code, body = viewer.do(t, "GET", "/api/favorites?limit=10", nil)
	if code != 200 || !strings.Contains(string(body), `"total":1`) ||
		!strings.Contains(string(body), "目标片") ||
		strings.Contains(string(body), "历史音乐") ||
		strings.Contains(string(body), "音乐库里的片") {
		t.Fatalf("favorites with music = %d %s, want film/TV only total 1", code, body)
	}

	// Search records the term; hot/recent surface it (async
	// write: poll briefly).
	if code, _ := viewer.do(t, "GET", "/api/search?q=目标片", nil); code != 200 {
		t.Fatalf("search = %d", code)
	}
	found := false
	for i := 0; i < 40 && !found; i++ {
		code, body = viewer.do(t, "GET", "/api/search/hot", nil)
		if code == 200 && strings.Contains(string(body), "目标片") {
			found = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !found {
		t.Fatalf("search/hot never showed 目标片： %s", body)
	}

	// Logs merge: admin only, job row present.
	if _, err := env.store.Pool().Exec(ctx, `
INSERT INTO job_runs(job, status, error) VALUES('test-job','failed','boom')`); err != nil {
		t.Fatal(err)
	}
	code, body = admin.do(t, "GET", "/api/logs", nil)
	if code != 200 || !strings.Contains(string(body), `"kind":"job"`) ||
		!strings.Contains(string(body), "test-job") {
		t.Fatalf("logs = %d %s", code, body)
	}
	if code, _ := viewer.do(t, "GET", "/api/logs", nil); code != 403 {
		t.Fatalf("viewer logs = %d, want 403", code)
	}

	// Detail extras: countries + directors/writers + version.
	var directorID, writerID int64
	if err := env.store.Pool().QueryRow(ctx, `
INSERT INTO people(name, sort_name) VALUES('导演甲','导演甲') RETURNING id`).
		Scan(&directorID); err != nil {
		t.Fatal(err)
	}
	if err := env.store.Pool().QueryRow(ctx, `
INSERT INTO people(name, sort_name) VALUES('编剧乙','编剧乙') RETURNING id`).
		Scan(&writerID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Pool().Exec(ctx, `
INSERT INTO item_people(item_id, person_id, role, kind, sort_order)
VALUES($1,$2,'','Director',0),($1,$3,'','Writer',1)`,
		movieID, directorID, writerID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Pool().Exec(ctx, `
INSERT INTO media_streams(item_id, streams, size_bytes, container)
VALUES($1, $2::jsonb, 123456789, 'mkv')`, movieID,
		`[{"Type":"Video","Codec":"hevc","Width":3840,"Height":2160,
		   "VideoRange":"HDR10"},
		  {"Type":"Audio","Codec":"eac3","DisplayTitle":"DD+ Atmos"}]`); err != nil {
		t.Fatal(err)
	}
	code, body = viewer.do(t, "GET",
		fmt.Sprintf("/api/media/items/%d", movieID), nil)
	if code != 200 {
		t.Fatalf("detail = %d %s", code, body)
	}
	detail := batch2Decode(t, body)
	if fmt.Sprint(detail["countries"]) != "[CN]" {
		t.Errorf("detail countries = %v", detail["countries"])
	}
	if fmt.Sprint(detail["directors"]) != "[导演甲]" ||
		fmt.Sprint(detail["writers"]) != "[编剧乙]" {
		t.Errorf("detail directors/writers = %v / %v",
			detail["directors"], detail["writers"])
	}
	vi, _ := detail["version_info"].(map[string]any)
	if vi["resolution"] != "4K" || vi["codec"] != "hevc" ||
		vi["audio"] != "DD+ Atmos" || vi["container"] != "mkv" ||
		vi["size_bytes"] != float64(123456789) {
		t.Errorf("version_info = %v", vi)
	}
}
