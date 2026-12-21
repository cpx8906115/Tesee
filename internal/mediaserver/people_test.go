package mediaserver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// Schema v9 read side: People (with episode->series inheritance),
// probed MediaStreams merged with external subtitles, subtitle
// delivery, and the Persons endpoints.
func TestPeopleStreamsSubtitlesDTO(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	pool := f.store.Pool()

	var personID int64
	if err := pool.QueryRow(ctx, `
INSERT INTO people(tmdb_id,name,sort_name,overview,poster_path)
VALUES(3003,'某演员','某演员','演员简介','/actor.jpg') RETURNING id`).
		Scan(&personID); err != nil {
		t.Fatal(err)
	}
	// Movie credit + series credit (episode inherits the series one).
	for _, q := range []struct {
		item int64
		role string
		kind string
	}{
		{f.movie.ID, "主角", "Actor"},
		{f.series.ID, "导演", "Director"},
	} {
		if _, err := pool.Exec(ctx, `
INSERT INTO item_people(item_id,person_id,role,kind,sort_order)
VALUES($1,$2,$3,$4,0)`, q.item, personID, q.role, q.kind); err != nil {
			t.Fatal(err)
		}
	}
	subPath := filepath.Join(f.root, "movies", "第一滴血3.zh.srt")
	writeFile(t, subPath, "1\n00:00:01,000 --> 00:00:02,000\n你好\n")
	// Both subtitle files must exist: attach filters rows
	// whose file is absent (no dead DeliveryUrls).
	writeFile(t, filepath.Join(f.root, "movies", "第一滴血3.en.ass"),
		"[Script Info]\nTitle: en\n")
	streams := fmt.Sprintf(`[
	  {"Type":"Video","Codec":"HEVC","Index":0,"Width":3840,"Height":2160,"IsDefault":true},
	  {"Type":"Audio","Codec":"eac3","Index":1,"Channels":6,"Language":"chi"},
	  {"Type":"Subtitle","Codec":"srt","Index":2,"Language":"chi","IsExternal":true,"Path":%q}
	]`, subPath)
	if _, err := pool.Exec(ctx, `
INSERT INTO media_streams(item_id,streams,size_bytes,container,bitrate,source,probed_at)
VALUES($1,$2::jsonb,987654321,'mkv',20000000,'ffprobe',now())`,
		f.movie.ID, streams); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO item_subtitles(item_id,path,language,codec,index_no)
VALUES($1,$2,'chi','srt',2),($1,$3,'eng','ass',3)`,
		f.movie.ID, subPath,
		filepath.Join(f.root, "movies", "第一滴血3.en.ass")); err != nil {
		t.Fatal(err)
	}

	decode := func(path string) map[string]any {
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

	// Detail: People + real streams, external subtitle merged
	// (same-path probed stream reused, second subtitle appended).
	dto := decode(fmt.Sprintf("/Users/%d/Items/%d", f.userID, f.movie.ID))
	people, _ := dto["People"].([]any)
	if len(people) != 1 {
		t.Fatalf("People = %v", dto["People"])
	}
	p0, _ := people[0].(map[string]any)
	if p0["Name"] != "某演员" || p0["Role"] != "主角" || p0["Type"] != "Actor" ||
		p0["Id"] != fmt.Sprintf("person-%d", personID) ||
		p0["PrimaryImageTag"] == nil {
		t.Fatalf("person dto = %v", p0)
	}
	ms, _ := dto["MediaStreams"].([]any)
	if len(ms) != 4 {
		t.Fatalf("MediaStreams = %v, want video+audio+2 subtitles", ms)
	}
	video, _ := ms[0].(map[string]any)
	if video["Codec"] != "hevc" || video["Width"] != float64(3840) {
		t.Fatalf("video stream = %v", video)
	}
	subStream, _ := ms[2].(map[string]any)
	delivery, _ := subStream["DeliveryUrl"].(string)
	if subStream["IsExternal"] != true ||
		!strings.Contains(delivery, "/Subtitles/2/Stream.srt") {
		t.Fatalf("external subtitle stream = %v", subStream)
	}
	assStream, _ := ms[3].(map[string]any)
	if assStream["Codec"] != "ass" || assStream["Index"] != float64(3) {
		t.Fatalf("appended subtitle stream = %v", assStream)
	}
	sources, _ := dto["MediaSources"].([]any)
	src0, _ := sources[0].(map[string]any)
	// Bitrate is intentionally not exposed (media-stream
	// field whitelist, 2026-12-16).
	if src0["Container"] != "mkv" || src0["Size"] != float64(987654321) {
		t.Fatalf("media source = %v", src0)
	}

	// Episode inherits series credits.
	epDTO := decode(fmt.Sprintf("/Users/%d/Items/%d", f.userID, f.ep1.ID))
	epPeople, _ := epDTO["People"].([]any)
	if len(epPeople) != 1 ||
		epPeople[0].(map[string]any)["Type"] != "Director" {
		t.Fatalf("episode People = %v, want inherited Director", epDTO["People"])
	}

	// List without Fields stays lean; with Fields=People it attaches.
	list := decode(fmt.Sprintf("/Users/%d/Items?Ids=%d", f.userID, f.movie.ID))
	item0 := list["Items"].([]any)[0].(map[string]any)
	if _, ok := item0["People"]; ok {
		t.Fatalf("People attached without Fields: %v", item0["People"])
	}
	list = decode(fmt.Sprintf("/Users/%d/Items?Ids=%d&Fields=People,MediaStreams",
		f.userID, f.movie.ID))
	item0 = list["Items"].([]any)[0].(map[string]any)
	if len(item0["People"].([]any)) != 1 ||
		len(item0["MediaStreams"].([]any)) != 4 {
		t.Fatalf("Fields list item people/streams = %v / %v",
			item0["People"], item0["MediaStreams"])
	}

	// PlaybackInfo carries the same real streams.
	pb := decode(fmt.Sprintf("/Items/%d/PlaybackInfo", f.movie.ID))
	pbSrc := pb["MediaSources"].([]any)[0].(map[string]any)
	if len(pbSrc["MediaStreams"].([]any)) != 4 {
		t.Fatalf("playback streams = %v", pbSrc["MediaStreams"])
	}

	// Subtitle delivery serves the local file.
	code, body, _ := f.get(t, delivery)
	if code != 200 || !strings.Contains(string(body), "你好") {
		t.Fatalf("subtitle delivery = %d %s", code, body)
	}
	code, _, _ = f.get(t, fmt.Sprintf(
		"/Videos/%d/%d/Subtitles/99/Stream.srt", f.movie.ID, f.movie.ID))
	if code != 404 {
		t.Fatalf("unknown subtitle index = %d, want 404", code)
	}

	// Persons list/detail/image.
	persons := decode("/Persons?SearchTerm=某演员")
	if persons["TotalRecordCount"] != float64(1) {
		t.Fatalf("Persons = %v", persons)
	}
	person := decode(fmt.Sprintf("/Persons/person-%d", personID))
	if person["Type"] != "Person" || person["Overview"] != "演员简介" {
		t.Fatalf("person detail = %v", person)
	}
	viaItem := decode(fmt.Sprintf("/Users/%d/Items/person-%d", f.userID, personID))
	if viaItem["Type"] != "Person" {
		t.Fatalf("person via Items = %v", viaItem)
	}
	code, _, header := f.get(t, fmt.Sprintf(
		"/Items/person-%d/Images/Primary", personID))
	if code != 302 ||
		!strings.Contains(header.Get("Location"), "image.tmdb.org") {
		t.Fatalf("person image = %d %q", code, header.Get("Location"))
	}
}
