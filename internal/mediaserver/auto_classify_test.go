package mediaserver

// 自动归类： foreign series in 国产剧 moves to 欧美剧 (children
// follow, library_source='auto'), CN/HK/TW stays, animation
// to 国漫， documentary to 纪录片， unknown stays, idempotent.

import (
	"context"
	"testing"
)

func TestAutoClassifyLibraries(t *testing.T) {
	f := newRuleFixture(t)
	ctx := context.Background()
	libMovie := f.insertLibrary(t, "电影", LibraryMovies)
	libCN := f.insertLibrary(t, "国产剧", LibraryTVShows)
	libAnim := f.insertLibrary(t, "国漫", LibraryTVShows)
	libDoc := f.insertLibrary(t, "纪录片", LibraryTVShows)
	libForeign := f.insertLibrary(t, "欧美剧", LibraryTVShows)

	mk := func(lib int64, typ, name, genres, countries string) int64 {
		id := f.insertItem(t, lib, typ, name, 2024, 8, genres, "/media/剧集/"+name)
		if _, err := f.store.Pool().Exec(ctx,
			`UPDATE items SET countries=$2::jsonb WHERE id=$1`, id, countries); err != nil {
			t.Fatal(err)
		}
		return id
	}
	kr := mk(libCN, ItemSeries, "韩剧", `["剧情"]`, `["KR"]`)
	cn := mk(libCN, ItemSeries, "国产剧A", `["剧情"]`, `["CN"]`)
	hkInForeign := mk(libForeign, ItemSeries, "港剧", `["剧情"]`, `["HK"]`)
	anim := mk(libCN, ItemSeries, "日漫", `["动画"]`, `["JP"]`)
	doc := mk(libCN, ItemSeries, "纪录剧", `["纪录"]`, `["US"]`)
	unknown := mk(libCN, ItemSeries, "无名剧", `[]`, `[]`)
	docMovie := mk(libMovie, ItemMovie, "纪录电影", `["纪录"]`, `["US"]`)
	movie := mk(libMovie, ItemMovie, "普通电影", `["剧情"]`, `["US"]`)

	res, err := f.svc.AutoClassifyLibraries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// kr->欧美， hk->国产， anim->国漫， doc->纪录， docMovie->纪录 = 5
	if res.MovedTitles != 5 {
		t.Fatalf("moved=%d moves=%+v, want 5", res.MovedTitles, res.Moves)
	}
	if res.Undecided != 1 {
		t.Fatalf("undecided=%d, want 1", res.Undecided)
	}
	libOf := func(id int64) (int64, string) {
		var lib int64
		var src string
		if err := f.store.Pool().QueryRow(ctx,
			`SELECT library_id, library_source FROM items WHERE id=$1`, id).
			Scan(&lib, &src); err != nil {
			t.Fatal(err)
		}
		return lib, src
	}
	for id, want := range map[int64]int64{
		kr: libForeign, cn: libCN, hkInForeign: libCN,
		anim: libAnim, doc: libDoc, unknown: libCN,
		docMovie: libDoc, movie: libMovie,
	} {
		if lib, _ := libOf(id); lib != want {
			t.Errorf("item %d library=%d want %d", id, lib, want)
		}
	}
	if _, src := libOf(kr); src != "auto" {
		t.Errorf("moved series library_source=%q want auto", src)
	}
	// Episode child followed the series.
	var epLib int64
	if err := f.store.Pool().QueryRow(ctx,
		`SELECT library_id FROM items WHERE series_id=$1 AND type='episode'`, kr).
		Scan(&epLib); err != nil {
		t.Fatal(err)
	}
	if epLib != libForeign {
		t.Errorf("episode library=%d want %d", epLib, libForeign)
	}
	// Idempotent.
	res2, err := f.svc.AutoClassifyLibraries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res2.MovedTitles != 0 {
		t.Fatalf("second pass moved=%d, want 0 (%+v)", res2.MovedTitles, res2.Moves)
	}
}
