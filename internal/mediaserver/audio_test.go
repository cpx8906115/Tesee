package mediaserver

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func audioWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAudioLibraryAndItemTypes(t *testing.T) {
	for _, typ := range []string{LibraryMusic, LibraryAudiobooks,
		LibraryMovies, LibraryTVShows, LibraryHomeVideos, LibraryMixed} {
		if !validLibraryType(typ) {
			t.Errorf("validLibraryType(%q) = false", typ)
		}
	}
	if validLibraryType("books") || validLibraryType("") {
		t.Error("validLibraryType accepted an unknown type")
	}
	if !(&Item{Type: ItemAudio}).Playable() {
		t.Error("audio leaf must be playable")
	}
	for _, typ := range []string{ItemAlbum, ItemAudiobook} {
		it := &Item{Type: typ}
		if !it.IsFolder() || it.Playable() {
			t.Errorf("%s: IsFolder=%v Playable=%v, want folder/non-playable",
				typ, it.IsFolder(), it.Playable())
		}
	}
}

// Enumeration per library type: music/audiobooks take audio +
// STRM only, mixed takes everything, movies/tvshows never take
// audio files.
func TestAudioEnumerationByLibraryType(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{
		"专辑/01. 晴天.flac", "专辑/02. 稻香.mp3", "专辑/cover.jpg",
		"书/第01章.m4b", "云曲.strm", "电影.mkv", "剧集 S01E01.strm",
	} {
		audioWriteFile(t, filepath.Join(root, rel), "x")
	}
	collect := func(libType string) []string {
		files, _, walkErrs, _, err := enumerateRootMode(root, libType, true)
		if err != nil || walkErrs != 0 {
			t.Fatalf("enumerate %s: errs=%d err=%v", libType, walkErrs, err)
		}
		var names []string
		for _, f := range files {
			rel, _ := filepath.Rel(root, f.path)
			names = append(names, rel)
		}
		sort.Strings(names)
		return names
	}
	cases := map[string][]string{
		LibraryMusic:      {"云曲.strm", "专辑/01. 晴天.flac", "专辑/02. 稻香.mp3", "书/第01章.m4b", "剧集 S01E01.strm"},
		LibraryAudiobooks: {"云曲.strm", "专辑/01. 晴天.flac", "专辑/02. 稻香.mp3", "书/第01章.m4b", "剧集 S01E01.strm"},
		LibraryMixed:      {"云曲.strm", "专辑/01. 晴天.flac", "专辑/02. 稻香.mp3", "书/第01章.m4b", "电影.mkv", "剧集 S01E01.strm"},
		LibraryMovies:     {"云曲.strm", "电影.mkv", "剧集 S01E01.strm"},
		LibraryTVShows:    {"云曲.strm", "电影.mkv", "剧集 S01E01.strm"},
		LibraryHomeVideos: {"云曲.strm", "电影.mkv", "剧集 S01E01.strm"},
	}
	for libType, want := range cases {
		sort.Strings(want)
		got := collect(libType)
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("enumerate %s = %v, want %v", libType, got, want)
		}
	}
	// STRM meaning per library: audio leaf only in
	// music/audiobooks; mixed STRM keeps video semantics.
	strm := fileEntry{path: filepath.Join(root, "云曲.strm"), isStrm: true}
	if !isAudioLeaf(LibraryMusic, strm) || !isAudioLeaf(LibraryAudiobooks, strm) {
		t.Error("music/audiobooks STRM must plan as audio leaf")
	}
	if isAudioLeaf(LibraryMixed, strm) || isAudioLeaf(LibraryMovies, strm) {
		t.Error("mixed/movies STRM must keep video semantics")
	}
	mp3 := fileEntry{path: filepath.Join(root, "专辑/02. 稻香.mp3")}
	if !isAudioLeaf(LibraryMixed, mp3) || isAudioLeaf(LibraryMovies, mp3) {
		t.Error("mixed audio file is an audio leaf; movies never collects it")
	}
	// Audio never spawns multi-episode extra leaves.
	if got := extraLeafPaths(LibraryMusic, filepath.Join(root, "x S01E01E02.strm")); got != nil {
		t.Errorf("extraLeafPaths music = %v, want nil", got)
	}
	if got := extraLeafPaths(LibraryMixed, filepath.Join(root, "x S01E01E02.mp3")); got != nil {
		t.Errorf("extraLeafPaths mixed audio = %v, want nil", got)
	}
}

// Grouping + track/chapter parsing + cover art.
func TestPlanAudioIngestGrouping(t *testing.T) {
	root := t.TempDir()
	albumDir := filepath.Join(root, "叶惠美")
	audioWriteFile(t, filepath.Join(albumDir, "cover.jpg"), "img")
	audioWriteFile(t, filepath.Join(albumDir, "03. 晴天.flac"), "x")
	lib := &Library{ID: 1, Type: LibraryMusic}
	r := Root{ID: 2, Path: root}
	f := fileEntry{path: filepath.Join(albumDir, "03. 晴天.flac"), size: 10}
	parent, leaf := planAudioIngest(lib, r, f, 7, f.path)
	if parent == nil || parent.typ != ItemAlbum || parent.name != "叶惠美" ||
		parent.path != albumDir {
		t.Fatalf("album parent = %+v", parent)
	}
	if parent.posterPath != filepath.Join(albumDir, "cover.jpg") {
		t.Errorf("album poster = %q, want cover.jpg", parent.posterPath)
	}
	if leaf.typ != ItemAudio || leaf.name != "晴天" || leaf.episodeNo != 3 ||
		leaf.seasonNo != 0 || leaf.isStrm {
		t.Errorf("leaf = %+v, want audio 晴天 track 3", leaf)
	}

	// Audiobook chapters: 第01章 keeps its marker as title,
	// 第1集 + title strips the marker.
	bookDir := filepath.Join(root, "三体")
	audioWriteFile(t, filepath.Join(bookDir, "folder.png"), "img")
	blib := &Library{ID: 1, Type: LibraryAudiobooks}
	for _, c := range []struct {
		file string
		no   int
		name string
	}{
		{"第01章.m4b", 1, "第01章"},
		{"第1集 序章.mp3", 1, "序章"},
		{"第十二回.mp3", 12, "第十二回"},
		{"02-第二章.mp3", 2, "第二章"},
	} {
		bf := fileEntry{path: filepath.Join(bookDir, c.file)}
		bp, bl := planAudioIngest(blib, r, bf, 7, bf.path)
		if bp == nil || bp.typ != ItemAudiobook || bp.name != "三体" {
			t.Fatalf("audiobook parent = %+v", bp)
		}
		if bp.posterPath != filepath.Join(bookDir, "folder.png") {
			t.Errorf("audiobook poster = %q, want folder.png", bp.posterPath)
		}
		if bl.episodeNo != c.no || bl.name != c.name {
			t.Errorf("plan %q = no %d name %q, want %d/%q",
				c.file, bl.episodeNo, bl.name, c.no, c.name)
		}
	}

	// Root single: no parent, root cover is its poster.
	audioWriteFile(t, filepath.Join(root, "poster.png"), "img")
	sf := fileEntry{path: filepath.Join(root, "01-单曲.mp3")}
	sp, sl := planAudioIngest(lib, r, sf, 7, sf.path)
	if sp != nil {
		t.Errorf("root single parent = %+v, want nil", sp)
	}
	if sl.episodeNo != 1 || sl.name != "单曲" ||
		sl.posterPath != filepath.Join(root, "poster.png") {
		t.Errorf("root single leaf = %+v", sl)
	}

	// Disc directories flatten into the album, disc number in
	// season_no.
	discDir := filepath.Join(albumDir, "CD2")
	df := fileEntry{path: filepath.Join(discDir, "01. 开场.flac")}
	dp, dl := planAudioIngest(lib, r, df, 7, df.path)
	if dp == nil || dp.path != albumDir || dl.seasonNo != 2 || dl.episodeNo != 1 {
		t.Errorf("disc plan parent=%+v leaf=%+v", dp, dl)
	}
}

// planIngest on a root-single STRM in a music library: audio
// leaf, source from the pointer file, never scraped. (No DB:
// a root single resolves no parent.)
func TestPlanIngestMusicStrmSingle(t *testing.T) {
	root := t.TempDir()
	strmPath := filepath.Join(root, "01. 云端曲.strm")
	audioWriteFile(t, strmPath, "/CloudNAS/115open/音乐/01. 云端曲.flac\n")
	s := &Service{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	plan, err := s.planIngest(context.Background(),
		&Library{ID: 1, Type: LibraryMusic}, Root{ID: 2, Path: root},
		fileEntry{path: strmPath, isStrm: true, size: 42}, 7,
		map[string]parentEntry{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.leaf.typ != ItemAudio || !plan.leaf.isStrm ||
		plan.leaf.episodeNo != 1 || plan.leaf.name != "云端曲" ||
		plan.leaf.parentID != 0 {
		t.Errorf("leaf = %+v", plan.leaf)
	}
	if plan.source != "/CloudNAS/115open/音乐/01. 云端曲.flac" ||
		plan.leaf.source != plan.source {
		t.Errorf("source = %q leaf.source = %q", plan.source, plan.leaf.source)
	}
	if plan.scrapeLeaf || plan.scrapeSeriesID != 0 {
		t.Error("audio must never enter TMDB scraping")
	}
}

// Emby DTO shape for the audio family.
func TestAudioEmbyDTO(t *testing.T) {
	s := &Service{}
	r := httptest.NewRequest("GET", "/emby/Users/u/Items", nil)

	album := &Item{ID: 10, LibraryID: 1, Type: ItemAlbum,
		Name: "叶惠美", ChildCount: 11, PosterPath: "/m/叶惠美/cover.jpg"}
	dto := s.itemDTO(r, album, "sid")
	if dto["Type"] != "MusicAlbum" || dto["IsFolder"] != true ||
		dto["ChildCount"] != 11 || dto["MediaType"] != "Audio" ||
		dto["RecursiveItemCount"] != 11 {
		t.Errorf("album dto = %v", dto)
	}
	book := &Item{ID: 11, LibraryID: 1, Type: ItemAudiobook,
		Name: "三体", ChildCount: 30}
	dto = s.itemDTO(r, book, "sid")
	if dto["Type"] != "AudioBook" || dto["IsFolder"] != true ||
		dto["ChildCount"] != 30 || dto["MediaType"] != "Audio" {
		t.Errorf("audiobook dto = %v", dto)
	}

	track := &Item{ID: 12, LibraryID: 1, ParentID: 10, Type: ItemAudio,
		Name: "晴天", EpisodeNo: 3, Path: "/m/叶惠美/03. 晴天.flac",
		SourcePath: "/m/叶惠美/03. 晴天.flac", FileSize: 100}
	dto = s.itemDTODetail(r, track, "sid", true)
	if dto["Type"] != "Audio" || dto["IsFolder"] != false ||
		dto["MediaType"] != "Audio" || dto["IndexNumber"] != 3 ||
		dto["AlbumId"] != "10" {
		t.Errorf("track dto = %v", dto)
	}
	if _, ok := dto["VideoType"]; ok {
		t.Error("audio dto must not carry VideoType")
	}
	sources, _ := dto["MediaSources"].([]any)
	if len(sources) != 1 {
		t.Fatalf("track MediaSources = %v", dto["MediaSources"])
	}
	src, _ := sources[0].(map[string]any)
	if src["Container"] != "flac" ||
		!strings.HasSuffix(src["DirectStreamUrl"].(string), "/stream.flac") {
		t.Errorf("track source = %v", src)
	}
	streams, _ := dto["MediaStreams"].([]any)
	if len(streams) != 1 {
		t.Fatalf("track MediaStreams = %v", dto["MediaStreams"])
	}
	if st, _ := streams[0].(map[string]any); st["Type"] != "Audio" ||
		st["Codec"] != "flac" {
		t.Errorf("track stream = %v", st)
	}

	// STRM audio: container from the cloud source extension.
	cloud := &Item{ID: 13, LibraryID: 1, ParentID: 11, Type: ItemAudio,
		Name: "第01章", EpisodeNo: 1, IsStrm: true,
		Path: "/m/三体/第01章.strm", SourcePath: "/CloudNAS/光鸭云盘/三体/第01章.m4b"}
	dto = s.itemDTODetail(r, cloud, "sid", true)
	sources, _ = dto["MediaSources"].([]any)
	src, _ = sources[0].(map[string]any)
	if src["Container"] != "m4b" || src["IsRemote"] != true {
		t.Errorf("cloud chapter source = %v", src)
	}

	// IncludeItemTypes round-trip + IndexNumber sort.
	req := httptest.NewRequest("GET",
		"/emby/Users/u/Items?IncludeItemTypes=MusicAlbum,AudioBook,Audio&SortBy=IndexNumber", nil)
	types, _, present, ok := parseIncludeTypes(req)
	if !present || !ok || strings.Join(types, ",") != "album,audiobook,audio" {
		t.Errorf("parseIncludeTypes = %v present=%v ok=%v", types, present, ok)
	}
	if got := embySort(req); got != "episode" {
		t.Errorf("embySort(IndexNumber) = %q, want episode", got)
	}
	for _, ext := range []string{"mp3", "flac", "m4a", "m4b", "aac",
		"ogg", "opus", "wav", "ape", "wma"} {
		if got := normalizeContainer(ext); got != ext {
			t.Errorf("normalizeContainer(%q) = %q", ext, got)
		}
		if got := containerFromSource("/x/y." + ext); got != ext {
			t.Errorf("containerFromSource(.%s) = %q", ext, got)
		}
	}
}

// End-to-end scan of music + audiobooks libraries against a
// real database (skips without TESEA_TEST_DATABASE_URL):
// grouping, cover poster, parent guard on re-ingest,
// ListLibraries item_count and Stats.
func TestAudioLibraryScanDB(t *testing.T) {
	f := newMissingFixture(t)
	ctx := context.Background()
	dir := t.TempDir()
	musicRoot := filepath.Join(dir, "music")
	audioWriteFile(t, filepath.Join(musicRoot, "叶惠美", "cover.jpg"), "img")
	audioWriteFile(t, filepath.Join(musicRoot, "叶惠美", "01. 以父之名.flac"), "x")
	audioWriteFile(t, filepath.Join(musicRoot, "叶惠美", "03. 晴天.flac"), "x")
	audioWriteFile(t, filepath.Join(musicRoot, "单曲.mp3"), "x")
	audioWriteFile(t, filepath.Join(musicRoot, "叶惠美", "02. 懦夫.strm"),
		"/CloudNAS/115open/音乐/叶惠美/02. 懦夫.flac\n")
	audioWriteFile(t, filepath.Join(musicRoot, "误入的电影.mkv"), "x")

	lib, err := f.svc.CreateLibrary(ctx, "音乐", LibraryMusic)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.AddRoot(ctx, lib.ID, musicRoot); err != nil {
		t.Fatal(err)
	}
	runs, err := f.svc.ScanLibrary(ctx, lib.ID, ScanOptions{Scrape: true})
	if err != nil || len(runs) != 1 || runs[0].Status != "done" {
		t.Fatalf("music scan runs=%+v err=%v", runs, err)
	}
	if runs[0].Error != "" {
		t.Fatalf("music scan note = %q, want clean (integrity gate must use the music predicate)", runs[0].Error)
	}
	if runs[0].Seen != 4 || runs[0].Scraped != 0 {
		t.Fatalf("music scan seen=%d scraped=%d, want 4/0 (mkv excluded, no TMDB)",
			runs[0].Seen, runs[0].Scraped)
	}

	type row struct {
		typ, name, poster string
		parentID          int64
		episodeNo         int
		isStrm            bool
	}
	rows := map[string]row{}
	qrows, err := f.st.Pool().Query(ctx, `
SELECT type,name,poster_path,COALESCE(parent_id,0),episode_no,is_strm,path
FROM items WHERE library_id=$1`, lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	for qrows.Next() {
		var r row
		var path string
		if err := qrows.Scan(&r.typ, &r.name, &r.poster, &r.parentID,
			&r.episodeNo, &r.isStrm, &path); err != nil {
			t.Fatal(err)
		}
		rows[path] = r
	}
	qrows.Close()
	if err := qrows.Err(); err != nil {
		t.Fatal(err)
	}
	album := rows[filepath.Join(musicRoot, "叶惠美")]
	if album.typ != ItemAlbum || album.name != "叶惠美" ||
		album.poster != filepath.Join(musicRoot, "叶惠美", "cover.jpg") {
		t.Fatalf("album row = %+v (all rows %v)", album, rows)
	}
	var albumID int64
	if err := f.st.Pool().QueryRow(ctx,
		`SELECT id FROM items WHERE library_id=$1 AND type='album'`,
		lib.ID).Scan(&albumID); err != nil {
		t.Fatal(err)
	}
	track := rows[filepath.Join(musicRoot, "叶惠美", "03. 晴天.flac")]
	if track.typ != ItemAudio || track.parentID != albumID ||
		track.episodeNo != 3 || track.name != "晴天" {
		t.Errorf("track row = %+v, want audio under album %d", track, albumID)
	}
	cloud := rows[filepath.Join(musicRoot, "叶惠美", "02. 懦夫.strm")]
	if cloud.typ != ItemAudio || !cloud.isStrm || cloud.parentID != albumID {
		t.Errorf("strm track row = %+v", cloud)
	}
	single := rows[filepath.Join(musicRoot, "单曲.mp3")]
	if single.typ != ItemAudio || single.parentID != 0 {
		t.Errorf("root single row = %+v, want parent-less audio", single)
	}
	if _, ok := rows[filepath.Join(musicRoot, "误入的电影.mkv")]; ok {
		t.Error("music library must not ingest video files")
	}

	// Album detail: ChildCount + children in track order.
	albumItem, err := f.svc.GetItem(ctx, albumID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if albumItem.ChildCount != 3 || !albumItem.IsFolder() {
		t.Errorf("album item child_count=%d folder=%v", albumItem.ChildCount, albumItem.IsFolder())
	}
	children, total, err := f.svc.ListItems(ctx, ItemFilter{
		LibraryID: lib.ID, ParentID: &albumID, Sort: "episode", Limit: 10})
	if err != nil || total != 3 || len(children) != 3 {
		t.Fatalf("album children total=%d len=%d err=%v", total, len(children), err)
	}
	for i, want := range []int{1, 2, 3} {
		if children[i].EpisodeNo != want {
			t.Errorf("child %d episode_no=%d want %d", i, children[i].EpisodeNo, want)
		}
	}
	// Leaf borrows the album cover through art fallback.
	if children[0].PosterPath != album.poster {
		t.Errorf("track poster = %q, want album cover %q",
			children[0].PosterPath, album.poster)
	}

	// item_count counts the album parent + the root single.
	libs, err := f.svc.ListLibraries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range libs {
		if l.ID == lib.ID && l.ItemCount != 2 {
			t.Errorf("music item_count = %d, want 2 (album + single)", l.ItemCount)
		}
	}
	stats, err := f.svc.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats[ItemAlbum] != 1 || stats[ItemAudio] != 4 {
		t.Errorf("stats album=%d audio=%d, want 1/4",
			stats[ItemAlbum], stats[ItemAudio])
	}

	// Re-ingest after a track changes: the upsert parent
	// guard must keep the album parent link (not NULL it).
	audioWriteFile(t, filepath.Join(musicRoot, "叶惠美", "03. 晴天.flac"), "xx")
	if _, err := f.svc.ScanLibrary(ctx, lib.ID, ScanOptions{}); err != nil {
		t.Fatal(err)
	}
	var parentID int64
	if err := f.st.Pool().QueryRow(ctx, `
SELECT COALESCE(parent_id,0) FROM items
WHERE library_id=$1 AND path=$2`, lib.ID,
		filepath.Join(musicRoot, "叶惠美", "03. 晴天.flac")).Scan(&parentID); err != nil {
		t.Fatal(err)
	}
	if parentID != albumID {
		t.Errorf("after re-ingest parent_id=%d, want album %d", parentID, albumID)
	}

	// Audiobooks library: chapters under an audiobook parent.
	bookRoot := filepath.Join(dir, "books")
	audioWriteFile(t, filepath.Join(bookRoot, "三体", "front.png"), "img")
	audioWriteFile(t, filepath.Join(bookRoot, "三体", "第01章.m4b"), "x")
	audioWriteFile(t, filepath.Join(bookRoot, "三体", "第02章.m4b"), "x")
	audioWriteFile(t, filepath.Join(bookRoot, "根目录单章.mp3"), "x")
	blib, err := f.svc.CreateLibrary(ctx, "有声书", LibraryAudiobooks)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.AddRoot(ctx, blib.ID, bookRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ScanLibrary(ctx, blib.ID, ScanOptions{}); err != nil {
		t.Fatal(err)
	}
	var bookType, bookPoster string
	var chapters int
	if err := f.st.Pool().QueryRow(ctx, `
SELECT type,poster_path FROM items WHERE library_id=$1 AND type='audiobook'`,
		blib.ID).Scan(&bookType, &bookPoster); err != nil {
		t.Fatal(err)
	}
	if bookPoster != filepath.Join(bookRoot, "三体", "front.png") {
		t.Errorf("audiobook poster = %q, want front.png", bookPoster)
	}
	if err := f.st.Pool().QueryRow(ctx, `
SELECT count(*) FROM items WHERE library_id=$1 AND type='audio'
  AND parent_id IS NOT NULL`, blib.ID).Scan(&chapters); err != nil {
		t.Fatal(err)
	}
	if chapters != 2 {
		t.Errorf("audiobook chapters = %d, want 2", chapters)
	}

	// Missing convergence: removing the whole book directory
	// deletes chapters and then the audiobook parent over the
	// usual two rounds (guards zeroed by the fixture); the
	// root single keeps the enumeration non-empty.
	if err := os.RemoveAll(filepath.Join(bookRoot, "三体")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := f.svc.ScanLibrary(ctx, blib.ID, ScanOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	var remaining int
	if err := f.st.Pool().QueryRow(ctx, `
SELECT count(*) FROM items WHERE library_id=$1
  AND (type='audiobook' OR path LIKE $2)`, blib.ID,
		filepath.Join(bookRoot, "三体")+"%").Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Errorf("after book removal %d rows remain, want 0", remaining)
	}
}
