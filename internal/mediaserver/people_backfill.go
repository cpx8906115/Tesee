package mediaserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/tmdb"
	"github.com/jackc/pgx/v5"
)

// 演员表回填 (credits + artwork stock repair): the people table
// and item_people links were imported from Tesee, but Tesea
// never had a credits fetch pipeline — new titles got no cast,
// and every imported headshot/poster pointed at a local
// media-images/<file> tree that lived in the old Tesee data dir
// (bind-mounted read-only). When that dir was cleaned up on
// 2026-12-20 the files went with it: ~91k people posters, ~47k
// item posters and ~13k backdrops became dead paths (detail
// pages showed letter placeholders (2026-12-21
// 「演职员改成演员表，为啥没有图片」).
//
// Repair: one TMDB details+credits request per movie/series
// title (append_to_response, aggregate_credits for TV) restores
// everything from TMDB-relative paths, which serveImageFile
// already proxies/caches same-origin:
//   - item poster/backdrop: dead local (or empty) -> TMDB path;
//     a live TMDB path is never overwritten;
//   - season posters from the detail payload's seasons[];
//   - episode dead-local posters cleared so artFallback serves
//     the series poster instead of a 404;
//   - people upserted by tmdb_id with profile_path headshots
//     (only dead-local/empty stored paths are replaced);
//   - item_people links replaced wholesale per title when TMDB
//     returns credits (cast + Director/Writer/Creator/Producer),
//     so role names come back too;
//   - people_fetched_at stamped per title (the marker column
//     existed since schema v9 but nothing ever wrote it).
//
// New titles are covered by the same eligibility
// (people_fetched_at IS NULL), so cast keeps populating after
// the stock drains. Titles are processed newest-first (the ones
// on the home shelves heal first), in bounded batches paced by
// the shared TMDB rate limiter (tmdb_rate_ms, default 250ms ≈
// 4 titles/s; the ~14.5k-title stock drains in about an hour of
// background ticks). Each title applies in one small
// transaction after its fetch — no lock is held across the
// network, playback is never queued behind this job. A TMDB 404
// clears the dead paths and marks the title checked; transient
// failures stay unmarked and retry next tick, and a batch stops
// early when failures dominate (TMDB down / key rejected).
//
// Automatic runs are gated by metadata_auto_backfill_enabled
// （设置开关「演员表回填」, default on) and driven by the
// background loop in cmd/tesea; POST /api/media/people-backfill
// is the manual trigger and runs regardless of the switch.

const (
	// PeopleBackfillLabel is the Chinese label for the setting
	// switch and the manual trigger.
	PeopleBackfillLabel = "演员表回填"

	peopleBackfillSetting = "metadata_auto_backfill_enabled"

	// peopleRecheckAfter: a checked title whose linked people
	// still carry dead-local headshots (TMDB had no profile at
	// fetch time, or credits were empty) becomes eligible again
	// after this long.
	peopleRecheckAfter = 7 * 24 * time.Hour
)

// peopleBackfillMu serializes runs (background loop vs manual
// trigger), same pattern as runtimeBackfillMu.
var peopleBackfillMu sync.Mutex

// PeopleBackfillResult is the manual-trigger / status response.
type PeopleBackfillResult struct {
	Label   string `json:"label"`   // 演员表回填
	Enabled bool   `json:"enabled"` // 自动回填开关状态
	// Checked counts titles fully processed and marked
	// people_fetched_at this run (404s included).
	Checked int `json:"checked"`
	// Failed counts titles whose TMDB fetch failed transiently;
	// they stay unmarked and are retried next batch.
	Failed int `json:"failed"`
	// Posters/Backdrops/People count rows whose dead-local or
	// empty image path was replaced with a TMDB path; Links
	// counts item_people rows written.
	Posters   int `json:"posters"`
	Backdrops int `json:"backdrops"`
	People    int `json:"people"`
	Links     int `json:"links"`
	// Remaining is the distinct movie/series titles still
	// eligible for a fetch.
	Remaining int    `json:"remaining"`
	Message   string `json:"message"`
}

func (s *Service) peopleBackfillEnabled(ctx context.Context) bool {
	if s.settings == nil {
		return false
	}
	v, _ := s.settings.Get(ctx, peopleBackfillSetting, "1")
	return v != "0"
}

// BackfillPeople is the manual trigger: one bounded batch
// (limit titles, default 100, max 500), regardless of the
// auto-backfill switch. Synchronous; the TMDB rate limiter
// paces it (100 titles at the 250ms default ≈ half a minute).
func (s *Service) BackfillPeople(ctx context.Context, limit int) (*PeopleBackfillResult, error) {
	peopleBackfillMu.Lock()
	defer peopleBackfillMu.Unlock()
	return s.backfillPeopleBatch(ctx, limit)
}

// TryBackfillPeople is the automatic entry (background loop):
// it skips (ran=false) when the 演员表回填 switch is off, when
// a run is already in progress, or when nothing was left to
// do — so callers can tick cheaply forever.
func (s *Service) TryBackfillPeople(ctx context.Context, limit int) (res *PeopleBackfillResult, ran bool, err error) {
	if !s.peopleBackfillEnabled(ctx) {
		return nil, false, nil
	}
	if !peopleBackfillMu.TryLock() {
		return nil, false, nil
	}
	defer peopleBackfillMu.Unlock()
	res, err = s.backfillPeopleBatch(ctx, limit)
	if err != nil {
		return res, true, err
	}
	return res, res.Checked > 0 || res.Failed > 0, nil
}

// PeopleBackfillStatus reports the switch state and remaining
// stock without writing anything.
func (s *Service) PeopleBackfillStatus(ctx context.Context) (*PeopleBackfillResult, error) {
	res := &PeopleBackfillResult{
		Label:   PeopleBackfillLabel,
		Enabled: s.peopleBackfillEnabled(ctx),
	}
	if err := s.peopleRemaining(ctx, res); err != nil {
		return nil, err
	}
	res.Message = peopleBackfillMessage(res, false)
	return res, nil
}

func peopleBackfillMessage(res *PeopleBackfillResult, ran bool) string {
	if !ran {
		if res.Remaining == 0 {
			return "演员表回填：已无待补的电影/剧集"
		}
		return fmt.Sprintf("演员表回填：还剩 %d 部电影/剧集待补演员表与海报", res.Remaining)
	}
	return fmt.Sprintf("演员表回填：本轮处理 %d 部（海报 %d、背景 %d、演员头像 %d、演员链接 %d），失败 %d，还剩 %d 部",
		res.Checked, res.Posters, res.Backdrops, res.People, res.Links, res.Failed, res.Remaining)
}

// peopleEligible is the shared candidate predicate: a
// movie/series title (identity certain via tmdb_id) that was
// never credits-fetched, still owes its origin countries
// (schema v35 — the same detail fetch carries both, so stock
// titles drain through this job), still carries a dead-local
// poster or
// backdrop, or was checked long ago while linked people still
// carry dead-local headshots.
const peopleEligible = `
i.type IN ('movie','series') AND i.tmdb_id > 0 AND i.missing_rounds = 0
AND (i.people_fetched_at IS NULL
  OR i.countries_fetched_at IS NULL
  OR i.poster_path LIKE 'media-images/%'
  OR i.backdrop_path LIKE 'media-images/%'
  OR (i.people_fetched_at < now() - $RECHECK * interval '1 second'
      AND EXISTS (SELECT 1 FROM item_people ip
                  JOIN people p ON p.id = ip.person_id
                  WHERE ip.item_id = i.id
                    AND p.poster_path LIKE 'media-images/%')))`

func peopleEligibleSQL(recheckParam string) string {
	return strings.Replace(peopleEligible, "$RECHECK", recheckParam, 1)
}

func (s *Service) peopleRemaining(ctx context.Context, res *PeopleBackfillResult) error {
	return s.pool.QueryRow(ctx, `
SELECT count(*) FROM (
  SELECT 1 FROM items i WHERE `+peopleEligibleSQL("$1")+`
  GROUP BY i.type, i.tmdb_id) t`,
		int64(peopleRecheckAfter/time.Second)).Scan(&res.Remaining)
}

type peopleCandidate struct {
	typ    string // movie | series
	tmdbID int64
}

func (s *Service) backfillPeopleBatch(ctx context.Context, limit int) (*PeopleBackfillResult, error) {
	started := time.Now()
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	res := &PeopleBackfillResult{
		Label:   PeopleBackfillLabel,
		Enabled: s.peopleBackfillEnabled(ctx),
	}
	if err := s.peopleRemaining(ctx, res); err != nil {
		return nil, err
	}
	if res.Remaining == 0 {
		res.Message = peopleBackfillMessage(res, true)
		return res, nil
	}
	// Newest titles first: home shelves / recent additions heal
	// before the deep stock. Merge shells of one title share a
	// single fetch (grouped by type+tmdb_id).
	rows, err := s.pool.Query(ctx, `
SELECT i.type, i.tmdb_id FROM items i
WHERE `+peopleEligibleSQL("$2")+`
GROUP BY i.type, i.tmdb_id
ORDER BY max(i.added_at) DESC, i.tmdb_id
LIMIT $1`, limit, int64(peopleRecheckAfter/time.Second))
	if err != nil {
		return nil, err
	}
	var cands []peopleCandidate
	for rows.Next() {
		var c peopleCandidate
		if err := rows.Scan(&c.typ, &c.tmdbID); err != nil {
			rows.Close()
			return nil, err
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(cands) == 0 {
		res.Message = peopleBackfillMessage(res, true)
		return res, nil
	}
	client := s.tmdbFromSettings(ctx)
	if client == nil {
		res.Message = peopleBackfillMessage(res, true)
		return res, ErrTMDBNotConfigured
	}
	for _, c := range cands {
		if err := ctx.Err(); err != nil {
			break
		}
		// TMDB down / key rejected: stop burning the batch on
		// retries; unprocessed titles stay eligible next tick.
		if res.Failed >= 20 && res.Failed > res.Checked {
			break
		}
		checked, err := s.backfillPeopleTitle(ctx, client, c, res)
		if err != nil {
			res.Failed++
			s.log.Warn("people backfill title failed",
				"type", c.typ, "tmdb_id", c.tmdbID, "err", err)
			continue
		}
		if checked {
			res.Checked++
		}
	}
	if err := s.peopleRemaining(ctx, res); err != nil {
		s.log.Warn("people backfill remaining count failed", "err", err)
	}
	res.Message = peopleBackfillMessage(res, true)
	s.log.Info("people backfill done",
		"duration", time.Since(started).Round(time.Millisecond).String(),
		"checked", res.Checked, "failed", res.Failed,
		"posters", res.Posters, "backdrops", res.Backdrops,
		"people", res.People, "links", res.Links,
		"remaining", res.Remaining)
	return res, nil
}

// backfillPeopleTitle fetches and applies one title. checked
// means the title was examined and marked people_fetched_at
// (applied, or TMDB 404 with dead paths cleared); a transient
// error leaves it unmarked for the next batch.
func (s *Service) backfillPeopleTitle(ctx context.Context, client *TMDBClient, c peopleCandidate, res *PeopleBackfillResult) (bool, error) {
	mediaType := "movie"
	if c.typ == ItemSeries {
		mediaType = "tv"
	}
	meta, err := client.DetailsWithCredits(ctx, mediaType, c.tmdbID)
	if errors.Is(err, tmdb.ErrNotFound) {
		// Id deleted/merged upstream: the dead local paths can
		// never heal from TMDB — clear them so placeholders /
		// art fallback take over, and mark checked.
		if err := s.clearDeadArtwork(ctx, c); err != nil {
			return false, err
		}
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if err := s.applyPeopleTitle(ctx, c, meta, res); err != nil {
		return false, err
	}
	return true, nil
}

// titleItemIDs returns every shell row of the title.
func titleItemIDs(ctx context.Context, tx pgx.Tx, c peopleCandidate) ([]int64, error) {
	rows, err := tx.Query(ctx, `
SELECT id FROM items WHERE type=$1 AND tmdb_id=$2`, c.typ, c.tmdbID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Service) clearDeadArtwork(ctx context.Context, c peopleCandidate) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	ids, err := titleItemIDs(ctx, tx, c)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
UPDATE items SET
  poster_path = CASE WHEN poster_path LIKE 'media-images/%' THEN '' ELSE poster_path END,
  backdrop_path = CASE WHEN backdrop_path LIKE 'media-images/%' THEN '' ELSE backdrop_path END,
  people_fetched_at = now(), countries_fetched_at = now(),
  updated_at = now()
WHERE id = ANY($1)`, ids); err != nil {
		return err
	}
	if err := clearChildDeadArtwork(ctx, tx, ids); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// clearChildDeadArtwork clears dead-local season/episode
// posters under the title shells so artFallback serves the
// series poster. Live TMDB paths are untouched.
func clearChildDeadArtwork(ctx context.Context, tx pgx.Tx, seriesIDs []int64) error {
	_, err := tx.Exec(ctx, `
UPDATE items SET poster_path='', updated_at=now()
WHERE type IN ('season','episode')
  AND series_id = ANY($1)
  AND poster_path LIKE 'media-images/%'`, seriesIDs)
	return err
}

func (s *Service) applyPeopleTitle(ctx context.Context, c peopleCandidate, meta *TMDBMeta, res *PeopleBackfillResult) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	ids, err := titleItemIDs(ctx, tx, c)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return tx.Commit(ctx)
	}
	// Title poster/backdrop: replace only dead-local or empty;
	// a live TMDB path (or a manually locked scrape) stays.
	tag, err := tx.Exec(ctx, `
UPDATE items SET poster_path=$2, updated_at=now()
WHERE id = ANY($1) AND $2 <> ''
  AND (poster_path='' OR poster_path LIKE 'media-images/%')`,
		ids, meta.PosterPath)
	if err != nil {
		return err
	}
	res.Posters += int(tag.RowsAffected())
	tag, err = tx.Exec(ctx, `
UPDATE items SET backdrop_path=$2, updated_at=now()
WHERE id = ANY($1) AND $2 <> ''
  AND (backdrop_path='' OR backdrop_path LIKE 'media-images/%')`,
		ids, meta.BackdropPath)
	if err != nil {
		return err
	}
	res.Backdrops += int(tag.RowsAffected())
	// TMDB has no poster/backdrop for this title: clear the
	// dead-local path instead of leaving it — otherwise the
	// eligibility predicate (poster/backdrop LIKE
	// 'media-images/%') re-selects the title every tick
	// forever even though each fetch succeeds.
	if meta.PosterPath == "" {
		if _, err := tx.Exec(ctx, `
UPDATE items SET poster_path='', updated_at=now()
WHERE id = ANY($1) AND poster_path LIKE 'media-images/%'`, ids); err != nil {
			return err
		}
	}
	if meta.BackdropPath == "" {
		if _, err := tx.Exec(ctx, `
UPDATE items SET backdrop_path='', updated_at=now()
WHERE id = ANY($1) AND backdrop_path LIKE 'media-images/%'`, ids); err != nil {
			return err
		}
	}
	// Season posters from the detail payload, then clear any
	// remaining dead-local season/episode art (episode stills
	// included) so the series poster shows through.
	for _, sn := range meta.Seasons {
		if sn.PosterPath == "" {
			continue
		}
		tag, err := tx.Exec(ctx, `
UPDATE items SET poster_path=$3, updated_at=now()
WHERE type='season' AND series_id = ANY($1) AND season_no=$2
  AND (poster_path='' OR poster_path LIKE 'media-images/%')`,
			ids, sn.SeasonNumber, sn.PosterPath)
		if err != nil {
			return err
		}
		res.Posters += int(tag.RowsAffected())
	}
	if err := clearChildDeadArtwork(ctx, tx, ids); err != nil {
		return err
	}
	// People + links. Empty credits (TMDB knows the title but
	// lists nobody) keep the imported links — only headshots
	// stay unhealed, and the recheck clause revisits later.
	if len(meta.Credits) > 0 {
		personIDs, healed, err := upsertPeople(ctx, tx, meta.Credits)
		if err != nil {
			return err
		}
		res.People += healed
		if _, err := tx.Exec(ctx,
			`DELETE FROM item_people WHERE item_id = ANY($1)`, ids); err != nil {
			return err
		}
		links, err := insertPeopleLinks(ctx, tx, ids, meta.Credits, personIDs)
		if err != nil {
			return err
		}
		res.Links += links
	}
	// Origin countries (schema v35) ride the same detail
	// payload: write them to every shell and stamp the marker
	// even when TMDB lists none, so the title leaves the
	// eligibility set for good.
	countries := meta.OriginCountry
	if countries == nil {
		countries = []string{}
	}
	countriesJSON, _ := json.Marshal(countries)
	if _, err := tx.Exec(ctx, `
UPDATE items SET countries=$2, countries_fetched_at=now(),
  people_fetched_at=now(), updated_at=now()
WHERE id = ANY($1)`, ids, countriesJSON); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// upsertPeople inserts/updates credit people by tmdb_id in one
// statement and returns person id by tmdb_id plus how many
// stored headshots were healed (dead-local/empty -> TMDB path).
func upsertPeople(ctx context.Context, tx pgx.Tx, credits []tmdb.Credit) (map[int64]int64, int, error) {
	// One row per person even when credited in two kinds.
	byTmdb := map[int64]tmdb.Credit{}
	var order []int64
	for _, cr := range credits {
		if prev, ok := byTmdb[cr.TmdbID]; ok {
			if prev.ProfilePath == "" && cr.ProfilePath != "" {
				prev.ProfilePath = cr.ProfilePath
				byTmdb[cr.TmdbID] = prev
			}
			continue
		}
		byTmdb[cr.TmdbID] = cr
		order = append(order, cr.TmdbID)
	}
	var sb strings.Builder
	sb.WriteString(`INSERT INTO people(tmdb_id,name,sort_name,poster_path) VALUES `)
	args := make([]any, 0, len(order)*3)
	for i, tmdbID := range order {
		cr := byTmdb[tmdbID]
		if i > 0 {
			sb.WriteString(",")
		}
		fmt.Fprintf(&sb, "($%d,$%d,$%d,$%d)",
			len(args)+1, len(args)+2, len(args)+2, len(args)+3)
		args = append(args, cr.TmdbID, cr.Name, cr.ProfilePath)
	}
	sb.WriteString(`
ON CONFLICT (tmdb_id) WHERE tmdb_id > 0 DO UPDATE SET
  name = CASE WHEN people.name='' THEN EXCLUDED.name ELSE people.name END,
  sort_name = CASE WHEN people.sort_name='' THEN EXCLUDED.sort_name ELSE people.sort_name END,
  poster_path = CASE
    WHEN EXCLUDED.poster_path <> ''
     AND (people.poster_path='' OR people.poster_path LIKE 'media-images/%')
    THEN EXCLUDED.poster_path ELSE people.poster_path END,
  updated_at = now()
RETURNING id, tmdb_id,
  (poster_path <> '' AND poster_path NOT LIKE 'media-images/%') AS healed`)
	rows, err := tx.Query(ctx, sb.String(), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	ids := map[int64]int64{}
	healed := 0
	for rows.Next() {
		var id, tmdbID int64
		var ok bool
		if err := rows.Scan(&id, &tmdbID, &ok); err != nil {
			return nil, 0, err
		}
		ids[tmdbID] = id
		if ok && byTmdb[tmdbID].ProfilePath != "" {
			healed++
		}
	}
	return ids, healed, rows.Err()
}

// dedupeLinkCredits drops credits that would collide on the
// item_people unique key (item_id,person_id,kind,role) within
// one INSERT — Postgres rejects ON CONFLICT DO UPDATE touching
// the same row twice in a single statement. Duplicates arise
// when TMDB lists a person twice under the same kind+role
// (e.g. created_by re-adding a Creator already in crew, or
// aggregate_credits repeating an entry); the first (highest
// billed) entry wins. Distinct roles for one person are kept.
func dedupeLinkCredits(credits []tmdb.Credit) []tmdb.Credit {
	seen := map[string]bool{}
	out := credits[:0:0]
	for _, cr := range credits {
		key := fmt.Sprintf("%d\x00%s\x00%s", cr.TmdbID, cr.Kind, cr.Role)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, cr)
	}
	return out
}

func insertPeopleLinks(ctx context.Context, tx pgx.Tx, itemIDs []int64, credits []tmdb.Credit, personIDs map[int64]int64) (int, error) {
	credits = dedupeLinkCredits(credits)
	var sb strings.Builder
	sb.WriteString(`INSERT INTO item_people(item_id,person_id,role,kind,sort_order) VALUES `)
	var args []any
	n := 0
	for _, itemID := range itemIDs {
		for _, cr := range credits {
			personID, ok := personIDs[cr.TmdbID]
			if !ok {
				continue
			}
			if n > 0 {
				sb.WriteString(",")
			}
			fmt.Fprintf(&sb, "($%d,$%d,$%d,$%d,$%d)",
				len(args)+1, len(args)+2, len(args)+3, len(args)+4, len(args)+5)
			args = append(args, itemID, personID, cr.Role, cr.Kind, cr.Order)
			n++
		}
	}
	if n == 0 {
		return 0, nil
	}
	sb.WriteString(` ON CONFLICT (item_id,person_id,kind,role) DO UPDATE SET sort_order=EXCLUDED.sort_order`)
	tag, err := tx.Exec(ctx, sb.String(), args...)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// registerPeopleBackfillAdmin mounts the 手动触发「演员表回填」
// endpoint and its status read (admin only, like scan/scrape).
func (s *Service) registerPeopleBackfillAdmin(regAdmin routeReg) {
	regAdmin("GET /api/media/people-backfill", func(w http.ResponseWriter, r *http.Request) {
		res, err := s.PeopleBackfillStatus(r.Context())
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		httpx.WriteJSON(w, 200, res)
	})
	regAdmin("POST /api/media/people-backfill", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Limit int `json:"limit"`
		}
		if !httpx.DecodeJSONOptional(w, r, &body) {
			return
		}
		res, err := s.BackfillPeople(r.Context(), body.Limit)
		if errors.Is(err, ErrTMDBNotConfigured) {
			httpx.WriteJSON(w, 400, map[string]any{
				"label":     PeopleBackfillLabel,
				"error":     "未配置 TMDB API Key，演员表回填无法进行",
				"remaining": res.Remaining,
				"message":   res.Message,
			})
			return
		}
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		httpx.WriteJSON(w, 200, res)
	})
}
