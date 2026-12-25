package mediaweb

// Shared music query helpers (2026-12-25 B组2/3/5):
//   - searchCond: escaped ILIKE over name + sort_name
//     with the name_chars GIN pre-filter for pure-CJK queries,
//     so "%" searches literally and pinyin/CJK queries do not
//     seq-scan the ~141k-track library. Every Subsonic /
//     Navidrome-native / OpenAPI search path uses it (the 8360
//     web search already had the same guards inline).
//   - TABLESAMPLE SYSTEM random picks: ORDER BY random() over
//     the full library sorts 141k rows per shuffle; sampling a
//     few percent of pages then shuffling the sample is the
//     same distribution for a playlist-sized pick at a
//     fraction of the CPU (container cap is 0.95 core).
import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/internal/mediaserver"
	"github.com/cpx8906115/Tesee/internal/pinyin"
)

// searchCond is mediaserver.SearchCond (shared with OpenAPI).
func searchCond(query string, placeholder int) (string, []any) {
	return mediaserver.SearchCond(query, placeholder)
}

// artistSearchCond is searchCond for the artist aggregation:
// the artist is the "歌手 - 歌名" prefix, and sort_name carries
// its pinyin at the start, so the pinyin arm is a prefix match
// (a title-pinyin hit must not invent an artist). Empty query
// matches everything (full artist list).
func artistSearchCond(query string, placeholder int) (string, []any) {
	cond := fmt.Sprintf(` AND ($%d='' OR split_part(i.name,' - ',1) ILIKE '%%'||$%d||'%%' ESCAPE '\'`+
		` OR i.sort_name ILIKE $%d||'%%' ESCAPE '\')`,
		placeholder, placeholder, placeholder)
	args := []any{mediaserver.EscapeLike(query)}
	if chars, arg, ok := mediaserver.NameCharsCond(query, placeholder+1); ok {
		cond += chars
		args = append(args, arg)
	}
	return cond, args
}

// samplePct picks a TABLESAMPLE SYSTEM percentage expected to
// yield ~30x the wanted rows (page sampling is clustered by
// album, so over-sample), clamped to [0.05, 100].
func samplePct(count, want int) float64 {
	if count <= 0 || want <= 0 {
		return 100
	}
	pct := float64(want*30) / float64(count) * 100
	if pct < 0.05 {
		pct = 0.05
	}
	if pct > 100 {
		pct = 100
	}
	return pct
}

// sampleClause renders the TABLESAMPLE fragment; pct is a
// server-computed float, never user input. 100 = no sampling.
func sampleClause(pct float64) string {
	if pct >= 100 {
		return ""
	}
	return fmt.Sprintf(" TABLESAMPLE SYSTEM (%.4f)", pct)
}

// ---- pinyin initials search ----
// sort_name is a name copy, NOT pinyin (verified on NAS:
// audio sort_name=name for all 141k tracks), so an ASCII
// query like "zjl" cannot SQL-match 周杰伦. The 8320 search
// already solves this with an in-memory initials index
// (pinyinSearch); artists get the same treatment here over
// the ~4k distinct artist names, cached 5 minutes.

var artistCache struct {
	sync.Mutex
	lib int64
	at  time.Time
	all []map[string]any
}

// pinyinArtists returns artist DTOs whose name initials match
// the ASCII query (prefix matches first), or nil for
// non-ASCII queries.
func (d Deps) pinyinArtists(ctx context.Context, sc *subCtx, query string) []map[string]any {
	if !isASCIIletters(query) {
		return nil
	}
	artistCache.Lock()
	if artistCache.all == nil || artistCache.lib != sc.lib ||
		time.Since(artistCache.at) > 5*time.Minute {
		artistCache.all = d.subArtistsSQL(ctx, sc, "", 100000, 0)
		artistCache.lib = sc.lib
		artistCache.at = time.Now()
	}
	all := artistCache.all
	artistCache.Unlock()
	q := strings.ToLower(query)
	var prefix, substr []map[string]any
	for _, a := range all {
		switch pinyin.MatchPositions(pinyin.Positions(a["name"].(string)), q) {
		case 2:
			prefix = append(prefix, a)
		case 1:
			substr = append(substr, a)
		}
	}
	return append(prefix, substr...)
}

func (d Deps) pinyinArtistNames(ctx context.Context, sc *subCtx, query string) []string {
	var names []string
	for _, a := range d.pinyinArtists(ctx, sc, query) {
		names = append(names, a["name"].(string))
		if len(names) >= 50 {
			break
		}
	}
	return names
}
