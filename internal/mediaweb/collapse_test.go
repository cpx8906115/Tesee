package mediaweb_test

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// 8320 shelf collapse (2026-12-26 《天使在美国》上下部没合并）:
// library list, search and collections present the marked
// two-part set as one BoxSet card with the Chinese display
// name; the collection page still lists both parts.
func TestWebBoxSetShelfCollapse(t *testing.T) {
	env := newBatch2Env(t)
	admin := env.setupAdmin(t)
	ctx := context.Background()
	part1 := env.insertItem(t, "movie", "天使在美国第一部：千禧年降临", 2017, 444459, `["剧情"]`, 8.5)
	part2 := env.insertItem(t, "movie", "天使在美国第二部：重建", 2017, 444460, `["剧情"]`, 8.5)
	other := env.insertItem(t, "movie", "别的电影", 2020, 999001, `["剧情"]`, 7)
	// identity_key like the scanner stamps it.
	if _, err := env.store.Pool().Exec(ctx, `
UPDATE items SET identity_key='tmdb:movie:' || tmdb_id
WHERE id IN ($1,$2,$3)`, part1, part2, other); err != nil {
		t.Fatal(err)
	}
	var collID int64
	if err := env.store.Pool().QueryRow(ctx, `
INSERT INTO collections(name, source, tmdb_collection_id, collapse_shelf, display_name)
VALUES('National Theatre Live: Angels In America Collection','tmdb',1485296,TRUE,'天使在美国')
RETURNING id`).Scan(&collID); err != nil {
		t.Fatal(err)
	}
	for i, id := range []int64{part1, part2} {
		if _, err := env.store.Pool().Exec(ctx, `
INSERT INTO collection_items(collection_id,item_id,sort) VALUES($1,$2,$3)`,
			collID, id, i); err != nil {
			t.Fatal(err)
		}
	}

	itemsOf := func(data map[string]any) []map[string]any {
		raw, _ := data["items"].([]any)
		out := make([]map[string]any, 0, len(raw))
		for _, v := range raw {
			out = append(out, v.(map[string]any))
		}
		return out
	}
	assertOneCard := func(where string, items []map[string]any) {
		t.Helper()
		var cards int
		for _, it := range items {
			if it["id"] == float64(part1) || it["id"] == float64(part2) {
				t.Fatalf("%s leaked a part card: %v", where, items)
			}
			if it["type"] == "boxset" {
				cards++
				if it["collection_id"] != float64(collID) ||
					it["name"] != "天使在美国" ||
					it["child_count"] != float64(2) ||
					it["poster_url"] == "" || it["poster_url"] == nil {
					t.Fatalf("%s boxset card = %v", where, it)
				}
			}
		}
		if cards != 1 {
			t.Fatalf("%s boxset cards = %d in %v, want 1", where, cards, items)
		}
	}

	// Library poster wall.
	code, body := admin.do(t, "GET",
		fmt.Sprintf("/api/media/items?library_id=%d&types=movie,series,video&limit=60", env.libID), nil)
	if code != 200 {
		t.Fatalf("library items = %d %s", code, body)
	}
	data := batch2Decode(t, body)
	assertOneCard("library", itemsOf(data))
	if data["total"] != float64(2) {
		t.Fatalf("library total = %v, want 2 (boxset + other)", data["total"])
	}

	// Search by Chinese display name and by part title.
	for _, q := range []string{"天使在美国", "千禧年降临"} {
		code, body = admin.do(t, "GET", "/api/search?q="+url.QueryEscape(q), nil)
		if code != 200 {
			t.Fatalf("search %q = %d %s", q, code, body)
		}
		data = batch2Decode(t, body)
		assertOneCard("search "+q, itemsOf(data))
		if data["total"] != float64(1) {
			t.Fatalf("search %q total = %v, want 1", q, data["total"])
		}
	}

	// Home recent/shelves fold too.
	code, body = admin.do(t, "GET", "/api/home", nil)
	if code != 200 {
		t.Fatalf("home = %d %s", code, body)
	}
	if strings.Contains(string(body), "天使在美国第一部") ||
		strings.Contains(string(body), "天使在美国第二部") {
		t.Fatalf("home leaked part cards: %s", body)
	}
	if !strings.Contains(string(body), `"type":"boxset"`) {
		t.Fatalf("home has no boxset card: %s", body)
	}

	// Collections list/detail use the display name; detail
	// lists both parts.
	code, body = admin.do(t, "GET", "/api/collections?limit=60", nil)
	if code != 200 {
		t.Fatalf("collections = %d %s", code, body)
	}
	cols := itemsOf(batch2Decode(t, body))
	if len(cols) != 1 || cols[0]["name"] != "天使在美国" {
		t.Fatalf("collections = %v", cols)
	}
	code, body = admin.do(t, "GET", fmt.Sprintf("/api/collections/%d", collID), nil)
	if code != 200 {
		t.Fatalf("collection detail = %d %s", code, body)
	}
	data = batch2Decode(t, body)
	if data["name"] != "天使在美国" || len(itemsOf(data)) != 2 {
		t.Fatalf("collection detail = %v, want display name + 2 parts", data)
	}
}
