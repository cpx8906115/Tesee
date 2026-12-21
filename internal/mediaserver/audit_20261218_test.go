package mediaserver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

// 2026-12-18 media-server audit regressions (P1-1..P3).

func auditDTO(t *testing.T, f *fixture, path string) map[string]any {
	t.Helper()
	code, body, _ := f.get(t, path)
	if code != 200 {
		t.Fatalf("GET %s = %d %s", path, code, body)
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("GET %s decode: %v (%s)", path, err, body)
	}
	return out
}

func auditItems(t *testing.T, f *fixture, path string) []map[string]any {
	t.Helper()
	dto := auditDTO(t, f, path)
	raw, _ := dto["Items"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, v := range raw {
		out = append(out, v.(map[string]any))
	}
	return out
}

// P1-1: duplicate copies rank by probed size_bytes, never by
// STRM pointer-text length; empty-source copies rank last.
func TestDuplicateCopyRealSizeRanking(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	pool := f.store.Pool()
	libID := f.series.LibraryID
	root, err := f.svc.AddRoot(ctx, libID, "/rank-root")
	if err != nil {
		t.Fatal(err)
	}
	const tmdb = 424242
	series := insertMergeItem(t, f, libID, root.ID, 0, 0, "series", "排名剧", tmdb, 0, 0, "/r/排名剧", 0)
	season := insertMergeItem(t, f, libID, root.ID, series, series, "season", "第 1 季", tmdb, 1, 0, "/r/排名剧/S1", 0)
	mkEp := func(ep int, name, source string, strmLen, sizeBytes int64) int64 {
		id := insertMergeItem(t, f, libID, root.ID, season, series, "episode",
			name, tmdb, 1, ep, fmt.Sprintf("/r/排名剧/%s.strm", name), strmLen)
		if _, err := pool.Exec(ctx,
			`UPDATE items SET is_strm=TRUE, source_path=$2 WHERE id=$1`,
			id, source); err != nil {
			t.Fatal(err)
		}
		if sizeBytes > 0 {
			if _, err := pool.Exec(ctx, `
INSERT INTO media_streams(item_id,streams,size_bytes,container,source)
VALUES($1,'[]'::jsonb,$2,'mkv','ffprobe')`, id, sizeBytes); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	ep0 := mkEp(0, "E0", "/CloudNAS/115open/e0.mkv", 10, 100)
	// A: longest STRM text, small media. B: short text, big
	// media. C: empty source, biggest probed size.
	mkEp(1, "E1A", "/CloudNAS/115open/a-very-long-cloud-path-name.mkv", 9999, 100)
	big := mkEp(1, "E1B", "/c/b.mkv", 10, 5000)
	empty := mkEp(1, "E1C", "", 99999, 999999)

	items, total, err := f.svc.ListItems(ctx, mediaserver.ItemFilter{
		ParentID: &season, Types: []string{mediaserver.ItemEpisode},
		UserID: f.userID, Sort: "episode", Limit: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 || len(items) != 2 || items[1].ID != big {
		t.Fatalf("dedupe = total %d %+v, want big copy %d", total, items, big)
	}

	// NextEpisode picks the same best copy.
	ep0Item, err := f.svc.GetItem(ctx, ep0, 0)
	if err != nil {
		t.Fatal(err)
	}
	next, err := f.svc.NextEpisode(ctx, ep0Item)
	if err != nil || next.ID != big {
		t.Fatalf("next = %+v err=%v, want %d", next, err, big)
	}

	// Versions: self first, then real-size order, empty last;
	// sizes are real bytes and paths are basenames only.
	bigItem, err := f.svc.GetItem(ctx, big, 0)
	if err != nil {
		t.Fatal(err)
	}
	versions, err := f.svc.Versions(ctx, bigItem)
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 3 || versions[0].ID != big ||
		versions[0].FileSize != 5000 ||
		versions[2].ID != empty {
		t.Fatalf("versions = %+v, want [big(5000) A empty]", versions)
	}
	for _, v := range versions {
		if strings.Contains(v.Path, "/") || v.SourcePath != "" {
			t.Fatalf("version path leaked: %+v", v)
		}
	}

	// Empty-source copy: PlaybackInfo 404, no MediaSources.
	code, _, _ := f.get(t, fmt.Sprintf("/Items/%d/PlaybackInfo", empty))
	if code != 404 {
		t.Fatalf("empty-source PlaybackInfo = %d, want 404", code)
	}
	dto := auditDTO(t, f, fmt.Sprintf("/Users/%d/Items/%d", f.userID, empty))
	if _, ok := dto["MediaSources"]; ok {
		t.Fatalf("empty-source DTO advertises MediaSources: %v", dto)
	}
}

// P1-2: series scrape writes episode runtime; client duration
// backfills and crosses played for runtime=0 items.
func TestRuntimeBackfillAndClientDuration(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// Fixture series scraped with episode_run_time=[45].
	ep, err := f.svc.GetItem(ctx, f.ep1.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if ep.RuntimeTicks != 45*60*10_000_000 {
		t.Fatalf("episode runtime = %d, want 45min from TMDB", ep.RuntimeTicks)
	}
	series, err := f.svc.GetItem(ctx, f.series.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if series.RuntimeTicks != 45*60*10_000_000 {
		t.Fatalf("series runtime = %d, want 45min", series.RuntimeTicks)
	}

	// Runtime=0 item + client duration: played crossing works
	// and the duration persists.
	if _, err := f.store.Pool().Exec(ctx,
		`UPDATE items SET runtime_ticks=0 WHERE id=$1`, f.ep1.ID); err != nil {
		t.Fatal(err)
	}
	ep.RuntimeTicks = 0
	dur := int64(20 * 60 * 10_000_000)
	if err := f.svc.UpdateProgressWithDuration(ctx, f.userID, ep,
		dur*95/100, dur, "stop", "test"); err != nil {
		t.Fatal(err)
	}
	after, err := f.svc.GetItem(ctx, f.ep1.ID, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	if !after.Played || after.RuntimeTicks != dur {
		t.Fatalf("after duration report played=%v runtime=%d, want true/%d",
			after.Played, after.RuntimeTicks, dur)
	}
}

// P1-3/P1-4/P2-11: subtitle existence filter, language
// normalisation, list MediaSources gating, container honesty.
func TestSubtitleFilterListGatingContainer(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	pool := f.store.Pool()
	subPath := filepath.Join(f.root, "movies", "第一滴血3.zh.srt")
	writeFile(t, subPath, "1\n00:00:01,000 --> 00:00:02,000\n你好\n")
	if _, err := pool.Exec(ctx, `
INSERT INTO item_subtitles(item_id,path,language,codec,index_no) VALUES
($1,$2,'zh-CN','srt',0),
($1,'/CloudNAS/115open/gone.zh.srt','chi','srt',1)`,
		f.movie.ID, subPath); err != nil {
		t.Fatal(err)
	}
	// Probed streams: container disagrees with .mkv extension;
	// an external subtitle stream whose file is gone.
	streams := `[
	  {"Type":"Video","Codec":"hevc","Index":0,"IsDefault":true},
	  {"Type":"Subtitle","Codec":"srt","Index":1,"Language":"en","IsExternal":true,"Path":"/CloudNAS/gone.en.srt"}
	]`
	if _, err := pool.Exec(ctx, `
INSERT INTO media_streams(item_id,streams,size_bytes,container,bitrate,source)
VALUES($1,$2::jsonb,123456,'mp4',1000,'ffprobe')
ON CONFLICT(item_id) DO UPDATE SET streams=EXCLUDED.streams,
  size_bytes=EXCLUDED.size_bytes, container=EXCLUDED.container`,
		f.movie.ID, streams); err != nil {
		t.Fatal(err)
	}

	// List without Fields: no MediaSources/MediaStreams.
	items := auditItems(t, f, fmt.Sprintf("/Users/%d/Items?Ids=%d", f.userID, f.movie.ID))
	if len(items) != 1 {
		t.Fatalf("ids list = %v", items)
	}
	if _, ok := items[0]["MediaSources"]; ok {
		t.Fatalf("list row carries MediaSources without Fields")
	}
	if _, ok := items[0]["MediaStreams"]; ok {
		t.Fatalf("list row carries MediaStreams without Fields")
	}
	// Ids dedupe.
	items = auditItems(t, f, fmt.Sprintf("/Users/%d/Items?Ids=%d,%d,%d",
		f.userID, f.movie.ID, f.movie.ID, f.movie.ID))
	if len(items) != 1 {
		t.Fatalf("duplicate Ids returned %d rows", len(items))
	}
	// With Fields: real streams only (gone external dropped,
	// surviving subtitle language normalised zh-CN -> chi).
	items = auditItems(t, f, fmt.Sprintf(
		"/Users/%d/Items?Ids=%d&Fields=MediaStreams,MediaSources",
		f.userID, f.movie.ID))
	ms, _ := items[0]["MediaStreams"].([]any)
	if len(ms) != 2 {
		t.Fatalf("MediaStreams = %v, want video+surviving subtitle", ms)
	}
	sub := ms[1].(map[string]any)
	if sub["Language"] != "chi" || sub["DeliveryUrl"] == nil {
		t.Fatalf("subtitle stream = %v, want chi + DeliveryUrl", sub)
	}
	src := items[0]["MediaSources"].([]any)[0].(map[string]any)
	if src["Container"] != "mp4" ||
		!strings.Contains(src["DirectStreamUrl"].(string), "/stream.mp4") ||
		src["Size"] != float64(123456) {
		t.Fatalf("media source = %v, want mp4 container/url/size", src)
	}

	// Unknown container is reported as unknown, not mkv.
	var strmID int64
	if err := pool.QueryRow(ctx, `
SELECT id FROM items WHERE is_strm AND type='movie' LIMIT 1`).Scan(&strmID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE items SET source_path='https://cdn.example.com/watch?id=9' WHERE id=$1`,
		strmID); err != nil {
		t.Fatal(err)
	}
	dto := auditDTO(t, f, fmt.Sprintf("/Users/%d/Items/%d", f.userID, strmID))
	src = dto["MediaSources"].([]any)[0].(map[string]any)
	if _, ok := src["Container"]; ok {
		t.Fatalf("unknown container reported as %v", src["Container"])
	}
	if strings.Contains(src["DirectStreamUrl"].(string), "stream.") {
		t.Fatalf("DirectStreamUrl invents extension: %v", src["DirectStreamUrl"])
	}
	if _, ok := src["Size"]; ok {
		t.Fatalf("unprobed STRM size reported: %v", src["Size"])
	}
	// No h264 placeholder for the unprobed STRM.
	if ms, _ := dto["MediaStreams"].([]any); len(ms) != 0 {
		t.Fatalf("unprobed MediaStreams = %v, want empty", ms)
	}
}

// P2-5: credits on a sibling shell surface on the canonical
// series and its episodes; detail ids canonicalize.
func TestPeopleMergeGroupAndDetailCanonical(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	m := buildMergeShells(t, f)
	pool := f.store.Pool()
	var personID int64
	if err := pool.QueryRow(ctx, `
INSERT INTO people(tmdb_id,name,sort_name,poster_path)
VALUES(777,'组演员','组演员','') RETURNING id`).Scan(&personID); err != nil {
		t.Fatal(err)
	}
	// Credit only on the non-canonical shell.
	if _, err := pool.Exec(ctx, `
INSERT INTO item_people(item_id,person_id,role,kind,sort_order)
VALUES($1,$2,'主演','Actor',0)`, m.b, personID); err != nil {
		t.Fatal(err)
	}
	dto := auditDTO(t, f, fmt.Sprintf("/Users/%d/Items/%d", f.userID, m.a))
	people, _ := dto["People"].([]any)
	if len(people) != 1 || people[0].(map[string]any)["Name"] != "组演员" {
		t.Fatalf("canonical People = %v, want sibling credit", dto["People"])
	}
	// Episode on shell b: People inherited via group, ids
	// canonicalized to shell a / its season.
	dto = auditDTO(t, f, fmt.Sprintf("/Users/%d/Items/%d", f.userID, m.epB4))
	if dto["SeriesId"] != fmt.Sprint(m.a) ||
		dto["ParentId"] != fmt.Sprint(m.aSeason1) ||
		dto["SeasonId"] != fmt.Sprint(m.aSeason1) {
		t.Fatalf("episode detail ids not canonical: %v", dto)
	}
	if people, _ := dto["People"].([]any); len(people) != 1 {
		t.Fatalf("episode People = %v", dto["People"])
	}
}

// P2-6: BoxSet list/members/count agree.
func TestBoxSetEndpoints(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	pool := f.store.Pool()
	var collID int64
	if err := pool.QueryRow(ctx, `
INSERT INTO collections(name,source) VALUES('测试合集','manual')
RETURNING id`).Scan(&collID); err != nil {
		t.Fatal(err)
	}
	for i, itemID := range []int64{f.movie.ID, f.series.ID} {
		if _, err := pool.Exec(ctx, `
INSERT INTO collection_items(collection_id,item_id,sort) VALUES($1,$2,$3)`,
			collID, itemID, i); err != nil {
			t.Fatal(err)
		}
	}
	counts := auditDTO(t, f, "/Items/Counts")
	if counts["BoxSetCount"] != float64(1) {
		t.Fatalf("BoxSetCount = %v, want 1", counts["BoxSetCount"])
	}
	items := auditItems(t, f, fmt.Sprintf(
		"/Users/%d/Items?IncludeItemTypes=BoxSet", f.userID))
	if len(items) != 1 || items[0]["Type"] != "BoxSet" ||
		items[0]["Id"] != fmt.Sprintf("collection-%d", collID) ||
		items[0]["ChildCount"] != float64(2) {
		t.Fatalf("boxset list = %v", items)
	}
	items = auditItems(t, f, "/Collections")
	if len(items) != 1 {
		t.Fatalf("/Collections = %v", items)
	}
	members := auditItems(t, f, fmt.Sprintf("/Collections/collection-%d/Items", collID))
	if len(members) != 2 || members[0]["Id"] != fmt.Sprint(f.movie.ID) {
		t.Fatalf("collection members = %v", members)
	}
	members = auditItems(t, f, fmt.Sprintf(
		"/Users/%d/Items?ParentId=collection-%d", f.userID, collID))
	if len(members) != 2 {
		t.Fatalf("ParentId boxset members = %v", members)
	}
	detail := auditDTO(t, f, fmt.Sprintf("/Collections/%d", collID))
	if detail["Type"] != "BoxSet" {
		t.Fatalf("collection detail = %v", detail)
	}
	code, _, _ := f.get(t, "/Collections/999999/Items")
	if code != 404 {
		t.Fatalf("missing collection items = %d, want 404", code)
	}
}

// P2-7: Items parameters actually filter/sort.
func TestItemsParamsFilterSort(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	base := fmt.Sprintf("/Users/%d/Items?Recursive=true", f.userID)
	// Genre: fixture movie is 动作 (scraped), series 剧情.
	items := auditItems(t, f, base+"&IncludeItemTypes=Movie,Series&Genre=动作")
	if len(items) != 1 || items[0]["Id"] != fmt.Sprint(f.movie.ID) {
		t.Fatalf("Genre filter = %v", items)
	}
	items = auditItems(t, f, base+"&IncludeItemTypes=Movie,Series&Genres=剧情,动作")
	if len(items) != 2 { // remote movie has no genres
		t.Fatalf("Genres any-of = %v", items)
	}
	// Years.
	items = auditItems(t, f, base+"&IncludeItemTypes=Movie&Years=1988")
	if len(items) != 1 {
		t.Fatalf("Years=1988 = %v", items)
	}
	items = auditItems(t, f, base+"&IncludeItemTypes=Movie&Years=1900")
	if len(items) != 0 {
		t.Fatalf("Years=1900 = %v, want empty", items)
	}
	// PersonIds.
	var personID int64
	if err := f.store.Pool().QueryRow(ctx, `
INSERT INTO people(tmdb_id,name,sort_name) VALUES(888,'参数演员','参数演员')
RETURNING id`).Scan(&personID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Pool().Exec(ctx, `
INSERT INTO item_people(item_id,person_id,role,kind,sort_order)
VALUES($1,$2,'主演','Actor',0)`, f.series.ID, personID); err != nil {
		t.Fatal(err)
	}
	items = auditItems(t, f, base+fmt.Sprintf(
		"&IncludeItemTypes=Movie,Series&PersonIds=person-%d", personID))
	if len(items) != 1 || items[0]["Id"] != fmt.Sprint(f.series.ID) {
		t.Fatalf("PersonIds filter = %v", items)
	}
	// IsPlayed / IsFavorite standalone params.
	if err := f.svc.SetPlayed(ctx, f.userID, f.movie.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.SetFavorite(ctx, f.userID, f.series.ID, true); err != nil {
		t.Fatal(err)
	}
	items = auditItems(t, f, base+"&IncludeItemTypes=Movie,Series&IsPlayed=true")
	if len(items) != 1 || items[0]["Id"] != fmt.Sprint(f.movie.ID) {
		t.Fatalf("IsPlayed=true = %v", items)
	}
	items = auditItems(t, f, base+"&IncludeItemTypes=Movie,Series&IsPlayed=false")
	// Series + the unplayed remote STRM movie; not the played one.
	if len(items) != 2 {
		t.Fatalf("IsPlayed=false = %v", items)
	}
	for _, it := range items {
		if it["Id"] == fmt.Sprint(f.movie.ID) {
			t.Fatalf("IsPlayed=false contains played movie: %v", items)
		}
	}
	items = auditItems(t, f, base+"&IncludeItemTypes=Movie,Series&IsFavorite=true")
	if len(items) != 1 || items[0]["Id"] != fmt.Sprint(f.series.ID) {
		t.Fatalf("IsFavorite=true = %v", items)
	}
	items = auditItems(t, f, base+"&IncludeItemTypes=Movie,Series&IsFavorite=false")
	if len(items) != 2 {
		t.Fatalf("IsFavorite=false = %v", items)
	}
	for _, it := range items {
		if it["Id"] == fmt.Sprint(f.series.ID) {
			t.Fatalf("IsFavorite=false contains favorite series: %v", items)
		}
	}
	// SortBy multi-value takes the first; SortOrder applies.
	items = auditItems(t, f, base+
		"&IncludeItemTypes=Movie,Series&SortBy=SortName,DateCreated&SortOrder=Descending")
	if len(items) != 3 || items[0]["Name"] != "金关" {
		t.Fatalf("SortName desc = %v", items)
	}
	items = auditItems(t, f, base+
		"&IncludeItemTypes=Movie,Series&SortBy=ProductionYear&SortOrder=Ascending")
	if len(items) != 3 || items[0]["ProductionYear"] != float64(1988) {
		t.Fatalf("year asc = %v", items)
	}
	// Random / PlayCount / DateLastContentAdded are accepted
	// and return the set.
	for _, sortBy := range []string{"Random", "PlayCount", "DateLastContentAdded"} {
		items = auditItems(t, f, base+"&IncludeItemTypes=Movie,Series&SortBy="+sortBy)
		if len(items) != 3 {
			t.Fatalf("SortBy=%s = %v", sortBy, items)
		}
	}
}

// P2-10: played stamp + DatePlayed + invalid id 404.
func TestMarkPlayedStampAndInvalidID(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	post := func(method, path string) int {
		req, _ := http.NewRequest(method, f.admin.URL+path, nil)
		req.Header.Set("X-Emby-Token", f.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := post("POST", fmt.Sprintf(
		"/Users/%d/PlayedItems/%d?DatePlayed=2020-01-02T03:04:05Z",
		f.userID, f.movie.ID)); code != 200 {
		t.Fatalf("mark played = %d", code)
	}
	it, err := f.svc.GetItem(ctx, f.movie.ID, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	if !it.Played || it.LastPlayedAt == nil ||
		it.LastPlayedAt.Year() != 2020 {
		t.Fatalf("played stamp = %+v", it)
	}
	if code := post("POST", fmt.Sprintf(
		"/Users/%d/PlayedItems/99999999", f.userID)); code != 404 {
		t.Fatalf("mark played invalid id = %d, want 404", code)
	}
	if code := post("POST", fmt.Sprintf(
		"/Users/%d/FavoriteItems/99999999", f.userID)); code != 404 {
		t.Fatalf("mark favorite invalid id = %d, want 404", code)
	}
	if code := post("POST", fmt.Sprintf(
		"/Users/%d/PlayedItems/%d?DatePlayed=bogus",
		f.userID, f.movie.ID)); code != 400 {
		t.Fatalf("bad DatePlayed = %d, want 400", code)
	}
}

// P2-12: failed playback does not count; concurrent successful
// starts count once.
func TestPlayCountOnlyOnSuccess(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// Unplayable local path: stream 404s, no play counted.
	if _, err := f.store.Pool().Exec(ctx, `
UPDATE items SET source_path='/nonexistent-dir-xyz/movie.mkv',
  path='/nonexistent-dir-xyz/movie.mkv' WHERE id=$1`, f.movie.ID); err != nil {
		t.Fatal(err)
	}
	code, _, _ := f.get(t, fmt.Sprintf("/Videos/%d/stream.mkv", f.movie.ID))
	if code != 404 {
		t.Fatalf("missing file stream = %d, want 404", code)
	}
	it, err := f.svc.GetItem(ctx, f.movie.ID, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	if it.PlayCount != 0 {
		t.Fatalf("failed play counted: play_count=%d", it.PlayCount)
	}
	// Restore the real file; concurrent GETs count once.
	realPath := filepath.Join(f.root, "movies", "第一滴血3 (1988).mkv")
	if _, err := f.store.Pool().Exec(ctx,
		`UPDATE items SET source_path=$2, path=$2 WHERE id=$1`,
		f.movie.ID, realPath); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest("GET",
				fmt.Sprintf("%s/Videos/%d/stream.mkv", f.admin.URL, f.movie.ID), nil)
			req.Header.Set("X-Emby-Token", f.token)
			req.Header.Set("Range", "bytes=0-99")
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				resp.Body.Close()
			}
		}()
	}
	wg.Wait()
	// RecordPlayStart is async after serve; poll briefly.
	for i := 0; i < 50; i++ {
		it, err = f.svc.GetItem(ctx, f.movie.ID, f.userID)
		if err == nil && it.PlayCount > 0 {
			break
		}
	}
	if it.PlayCount != 1 {
		t.Fatalf("concurrent starts play_count=%d, want 1", it.PlayCount)
	}
}

// P3: Latest/Resume honour IncludeItemTypes.
func TestLatestResumeIncludeTypes(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// Latest episodes (not top-level) must not be emptied by
	// the parent restriction.
	code, body, _ := f.get(t, fmt.Sprintf(
		"/Users/%d/Items/Latest?IncludeItemTypes=Episode&Limit=10", f.userID))
	if code != 200 {
		t.Fatalf("latest episodes = %d %s", code, body)
	}
	var latest []map[string]any
	if err := json.Unmarshal(body, &latest); err != nil {
		t.Fatal(err)
	}
	if len(latest) != 2 {
		t.Fatalf("latest episodes = %v, want 2", latest)
	}
	code, body, _ = f.get(t, fmt.Sprintf(
		"/Users/%d/Items/Latest?IncludeItemTypes=Movie&Limit=10", f.userID))
	if code != 200 {
		t.Fatalf("latest movies = %d %s", code, body)
	}
	latest = nil
	if err := json.Unmarshal(body, &latest); err != nil {
		t.Fatal(err)
	}
	for _, it := range latest {
		if it["Type"] != "Movie" {
			t.Fatalf("latest movies contains %v", it)
		}
	}
	// Resume type filter.
	ep, err := f.svc.GetItem(ctx, f.ep1.ID, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.UpdateProgress(ctx, f.userID, ep, 1000, "progress", "test"); err != nil {
		t.Fatal(err)
	}
	items := auditItems(t, f, fmt.Sprintf(
		"/Users/%d/Items/Resume?IncludeItemTypes=Movie", f.userID))
	if len(items) != 0 {
		t.Fatalf("resume movies = %v, want empty", items)
	}
	items = auditItems(t, f, fmt.Sprintf(
		"/Users/%d/Items/Resume?IncludeItemTypes=Episode", f.userID))
	if len(items) != 1 {
		t.Fatalf("resume episodes = %v, want 1", items)
	}
}
