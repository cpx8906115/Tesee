package mediaserver

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Performance guard for the 0.10.63 dashboard regression
// (0.10.64): GET /api/media/items?limit=36&sort=added_desc&
// types=movie,series (ParentID=0, predicate count) timed out
// >110s on a capped NAS because identityGroupMatch OR-ed identity_key
// equality with tmdb_id equality — the sibling probe could
// not use idx_items_identity and bitmap-scanned every
// same-library same-type shell per row (15.3k shells x ~1.9k
// rows). Single-key equality + explicit g.identity_key<>”
// (partial-index predicate proof) probes the identity index
// per shell: count 18.2s -> ~0.15s, page 0.71s -> ~0.05s on
// this seed (15,330 shells / 61k episodes, unthrottled).
//
// The guard asserts both the mechanism (count plan probes
// idx_items_identity, never the library+type scan) and a
// generous wall bound (5s for count+page; pre-fix count
// alone was ~18s here), plus the folded total/page shape.
// Skip without TESEA_TEST_DATABASE_URL (make test-pg).
func TestDashboardListIdentityProbePerf(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pool := st.Pool()
	seed := []string{
		`INSERT INTO libraries(name,type) SELECT 'lib'||g, 'mixed' FROM generate_series(1,4) g`,
		`INSERT INTO library_roots(library_id,path)
		 SELECT l.id, '/root'||l.id||'/'||r FROM libraries l, generate_series(1,2) r`,
		// 7,300 series + 7,300 movies over 4 libraries.
		`INSERT INTO items(library_id,root_id,type,name,sort_name,year,tmdb_id,
		   identity_key,poster_path,backdrop_path,overview,community_rating,
		   genres,countries,path,source_path,is_strm,file_size,added_at,updated_at)
		 SELECT 1+(g%4), 1+2*(g%4)+(g%2), 'series', '剧'||g, '剧'||g, 2020,
		   100000+g, 'tmdb:tv:'||(100000+g), '/p.jpg','/b.jpg','简介',7.5,
		   '["剧情"]'::jsonb,'["CN"]'::jsonb,
		   '/s/'||g, '', false, 0,
		   now() - (g||' minutes')::interval, now()
		 FROM generate_series(1,7300) g`,
		`INSERT INTO items(library_id,root_id,type,name,sort_name,year,tmdb_id,
		   identity_key,poster_path,backdrop_path,overview,community_rating,
		   genres,countries,path,source_path,is_strm,file_size,added_at,updated_at)
		 SELECT 1+(g%4), 1+2*(g%4)+(g%2), 'movie', '片'||g, '片'||g, 2021,
		   200000+g, 'tmdb:movie:'||(200000+g), '/p.jpg','/b.jpg','简介',7.0,
		   '["动作"]'::jsonb,'["US"]'::jsonb,
		   '/m/'||g, 'https://cdn.example.com/'||g||'.mkv', true, 200,
		   now() - (g||' minutes')::interval, now()
		 FROM generate_series(1,7300) g`,
		// Duplicate shells: every 20th work also on the other
		// root of the same library (730 folded copies).
		`INSERT INTO items(library_id,root_id,type,name,sort_name,year,tmdb_id,
		   identity_key,poster_path,path,source_path,is_strm,file_size,added_at,updated_at)
		 SELECT library_id, CASE WHEN root_id%2=0 THEN root_id-1 ELSE root_id+1 END,
		   type, name, sort_name, year, tmdb_id, identity_key, '/p2.jpg',
		   path||'-dup', source_path, is_strm, file_size, added_at, updated_at
		 FROM items WHERE type IN ('series','movie') AND tmdb_id%20=0`,
		// Episodes so series shells are non-empty and rank
		// counts have something to count.
		`INSERT INTO items(library_id,root_id,series_id,parent_id,type,name,sort_name,
		   season_no,episode_no,path,added_at,updated_at)
		 SELECT i.library_id, i.root_id, i.id, i.id, 'episode',
		   'E'||e, 'E'||e, 1, e, i.path||'/E'||e||'.mkv', i.added_at, now()
		 FROM items i, generate_series(1,2) e WHERE i.type='series'`,
		`ANALYZE items`,
	}
	for _, q := range seed {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	zero := int64(0)
	f := ItemFilter{UserID: 1, ParentID: &zero,
		Types: []string{ItemMovie, ItemSeries}, Sort: "added_desc", Limit: 36}
	countSQL, pageSQL, countArgs, pageArgs, err := buildListQueries(f)
	if err != nil {
		t.Fatal(err)
	}

	// Mechanism: the canonical-sibling probe must be an
	// identity-index lookup, not a library+type scan.
	rows, err := pool.Query(ctx, "EXPLAIN "+countSQL, countArgs...)
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line)
		plan.WriteByte('\n')
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), "idx_items_identity") {
		t.Errorf("count plan does not probe idx_items_identity:\n%s", plan.String())
	}
	if strings.Contains(plan.String(), "idx_items_lib_type_added") {
		t.Errorf("count plan scans library+type per shell (0.10.63 regression):\n%s",
			plan.String())
	}

	start := time.Now()
	var total int
	if err := pool.QueryRow(ctx, countSQL, countArgs...).Scan(&total); err != nil {
		t.Fatal(err)
	}
	prows, err := pool.Query(ctx, pageSQL, pageArgs...)
	if err != nil {
		t.Fatal(err)
	}
	page := 0
	seen := map[int64]bool{}
	for prows.Next() {
		it, err := scanItem(prows)
		if err != nil {
			t.Fatal(err)
		}
		if seen[it.ID] {
			t.Errorf("duplicate page row %d", it.ID)
		}
		seen[it.ID] = true
		if strings.HasSuffix(it.Path, "-dup") {
			t.Errorf("folded duplicate shell on page: %d %s", it.ID, it.Path)
		}
		page++
	}
	prows.Close()
	if err := prows.Err(); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	t.Logf("dashboard list count+page: total=%d page=%d elapsed=%v", total, page, elapsed)
	if total != 14600 || page != 36 {
		t.Errorf("total=%d page=%d, want 14600/36 (730 dup shells folded)", total, page)
	}
	if elapsed > 5*time.Second {
		t.Errorf("dashboard list count+page took %v, want <5s (0.10.63 regression was ~19s here)",
			elapsed)
	}
}
