// Package store is Tesea's persistence layer: PostgreSQL via the pgx
// pure-Go driver (no CGO, single static binary preserved), with a
// connection pool and versioned migrations.
//
// Design notes (see docs/PLAN.md): the project chose PostgreSQL over SQLite
// (2026-12-14) — MVCC read/write concurrency for scan ingest vs.
// playback reads, native types (boolean, timestamptz, jsonb, arrays,
// full-text/trigram indexes for later batches), and room for
// multi-user/multi-instance later. The cost is one extra service in
// compose, tuned small for NAS (see docker-compose.example.yml).
// All SQL stays inside this package.
package store

import (
	"context"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cpx8906115/Tesee/core/storebase"
)

// Store wraps the pgx connection pool.
type Store struct {
	pool *pgxpool.Pool
	// schemaVer caches the applied migration version (readyz probes
	// hit it constantly; it only changes at startup migration).
	schemaVer int
	// sessCache is the in-process session cache (see users.go):
	// token-hash -> user snapshot without the password hash.
	sessMu    sync.Mutex
	sessCache map[string]sessionCacheEntry
	// secretCipher is the settings AES-256-GCM cipher, attached
	// by NewSettings; it encrypts users.totp_secret at rest
	// (E2). Nil until NewSettings runs — TOTP writes then fail
	// closed instead of landing plaintext (see users.go).
	secretMu     sync.RWMutex
	secretCipher *storebase.Settings
}

// migrations are applied in order; never edit a shipped migration,
// append a new one. Applied versions are recorded in schema_migrations.
//
// Baseline decision (2026-12-16 B组评估, retained as evidence): the
// v1..v28 list is NOT squashed into a fresh-install baseline.
// Public installs upgrade from intermediate schema versions, so the
// incremental chain must stay anyway; a baseline would duplicate
// ~700 lines of DDL that can only drift from it, in exchange for
// saving a few seconds of DDL on first boot. Squash only becomes
// safe when upgrades from <current versions are explicitly dropped
// (a major-version break), at which point the baseline must be
// generated from a migrated database and equivalence-tested
// against the incremental chain (tables/columns/defaults/indexes/
// constraints/triggers/reloptions) before the chain is deleted.
var migrations = []string{
	// v1: settings KV, users, sessions.
	`
CREATE TABLE settings (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL DEFAULT '',
    secret     BOOLEAN NOT NULL DEFAULT FALSE,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE users (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    username      TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,
    is_admin      BOOLEAN NOT NULL DEFAULT TRUE,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE sessions (
    token_hash TEXT PRIMARY KEY,
    user_id    BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL,
    user_agent TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_sessions_user ON sessions(user_id);
CREATE INDEX idx_sessions_expires ON sessions(expires_at);
`,
	// v2: media core — libraries/roots, items, file-index snapshots,
	// scan runs, play states/records (batch 2).
	`
CREATE TABLE libraries (
    id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name       TEXT NOT NULL,
    type       TEXT NOT NULL DEFAULT 'movies',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE library_roots (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    library_id   BIGINT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    path         TEXT NOT NULL,
    enabled      BOOLEAN NOT NULL DEFAULT TRUE,
    snapshot     JSONB NOT NULL DEFAULT '{}'::jsonb,
    last_scan_at TIMESTAMPTZ,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE(library_id, path)
);
CREATE TABLE items (
    id               BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    library_id       BIGINT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    root_id          BIGINT REFERENCES library_roots(id) ON DELETE CASCADE,
    parent_id        BIGINT REFERENCES items(id) ON DELETE CASCADE,
    series_id        BIGINT REFERENCES items(id) ON DELETE CASCADE,
    type             TEXT NOT NULL,
    name             TEXT NOT NULL DEFAULT '',
    sort_name        TEXT NOT NULL DEFAULT '',
    overview         TEXT NOT NULL DEFAULT '',
    year             INTEGER NOT NULL DEFAULT 0,
    tmdb_id          BIGINT NOT NULL DEFAULT 0,
    tmdb_hint        BIGINT NOT NULL DEFAULT 0,
    season_no        INTEGER NOT NULL DEFAULT 0,
    episode_no       INTEGER NOT NULL DEFAULT 0,
    path             TEXT NOT NULL DEFAULT '',
    source_path      TEXT NOT NULL DEFAULT '',
    is_strm          BOOLEAN NOT NULL DEFAULT FALSE,
    file_size        BIGINT NOT NULL DEFAULT 0,
    runtime_ticks    BIGINT NOT NULL DEFAULT 0,
    community_rating DOUBLE PRECISION NOT NULL DEFAULT 0,
    genres           JSONB NOT NULL DEFAULT '[]'::jsonb,
    poster_path      TEXT NOT NULL DEFAULT '',
    backdrop_path    TEXT NOT NULL DEFAULT '',
    match_confidence DOUBLE PRECISION,
    locked_fields    JSONB NOT NULL DEFAULT '[]'::jsonb,
    scrape_status    TEXT NOT NULL DEFAULT '',
    scraped_at       TIMESTAMPTZ,
    missing_rounds   INTEGER NOT NULL DEFAULT 0,
    last_seen_run    BIGINT NOT NULL DEFAULT 0,
    added_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE(root_id, path)
);
CREATE INDEX idx_items_library_type ON items(library_id, type);
CREATE INDEX idx_items_parent ON items(parent_id);
CREATE INDEX idx_items_series ON items(series_id, season_no, episode_no);
CREATE INDEX idx_items_tmdb ON items(tmdb_id) WHERE tmdb_id > 0;
CREATE INDEX idx_items_added ON items(added_at DESC);
CREATE INDEX idx_items_name ON items(lower(name));
CREATE TABLE file_index (
    root_id    BIGINT NOT NULL REFERENCES library_roots(id) ON DELETE CASCADE,
    path       TEXT NOT NULL,
    size       BIGINT NOT NULL DEFAULT 0,
    mtime_ns   BIGINT NOT NULL DEFAULT 0,
    item_id    BIGINT REFERENCES items(id) ON DELETE SET NULL,
    seen_run   BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY(root_id, path)
);
CREATE TABLE scan_runs (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    library_id  BIGINT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    root_id     BIGINT REFERENCES library_roots(id) ON DELETE SET NULL,
    status      TEXT NOT NULL DEFAULT 'running',
    seen        INTEGER NOT NULL DEFAULT 0,
    added       INTEGER NOT NULL DEFAULT 0,
    updated     INTEGER NOT NULL DEFAULT 0,
    unchanged   INTEGER NOT NULL DEFAULT 0,
    removed     INTEGER NOT NULL DEFAULT 0,
    missing     INTEGER NOT NULL DEFAULT 0,
    scraped     INTEGER NOT NULL DEFAULT 0,
    error       TEXT NOT NULL DEFAULT '',
    started_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at TIMESTAMPTZ
);
CREATE TABLE play_states (
    user_id        BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    item_id        BIGINT NOT NULL REFERENCES items(id) ON DELETE CASCADE,
    position_ticks BIGINT NOT NULL DEFAULT 0,
    played         BOOLEAN NOT NULL DEFAULT FALSE,
    play_count     INTEGER NOT NULL DEFAULT 0,
    favorite       BOOLEAN NOT NULL DEFAULT FALSE,
    last_played_at TIMESTAMPTZ,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY(user_id, item_id)
);
CREATE TABLE play_records (
    id             BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id        BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    item_id        BIGINT NOT NULL REFERENCES items(id) ON DELETE CASCADE,
    event          TEXT NOT NULL DEFAULT 'start',
    position_ticks BIGINT NOT NULL DEFAULT 0,
    client         TEXT NOT NULL DEFAULT '',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_play_records_item ON play_records(item_id, created_at DESC);
CREATE INDEX idx_play_records_user ON play_records(user_id, created_at DESC);
`,
	// v3: cloud drives / unlock / archive (batch 3). Write paths are
	// gated off by default during parallel running (write_enabled
	// setting); ledgers prevent duplicate points spend / transfers.
	`
CREATE TABLE unlock_ledger (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source       TEXT NOT NULL,
    resource_key TEXT NOT NULL,
    title        TEXT NOT NULL DEFAULT '',
    points       INTEGER NOT NULL DEFAULT 0,
    status       TEXT NOT NULL DEFAULT 'pending',
    detail       JSONB NOT NULL DEFAULT '{}'::jsonb,
    hidden       BOOLEAN NOT NULL DEFAULT FALSE,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE(source, resource_key)
);
CREATE TABLE transfer_records (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source       TEXT NOT NULL DEFAULT '',
    drive        TEXT NOT NULL DEFAULT '',
    resource_key TEXT NOT NULL DEFAULT '',
    title        TEXT NOT NULL DEFAULT '',
    target_path  TEXT NOT NULL DEFAULT '',
    status       TEXT NOT NULL DEFAULT 'pending',
    detail       JSONB NOT NULL DEFAULT '{}'::jsonb,
    hidden       BOOLEAN NOT NULL DEFAULT FALSE,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_transfer_resource ON transfer_records(source, resource_key);
CREATE TABLE archive_records (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source       TEXT NOT NULL DEFAULT '',
    drive        TEXT NOT NULL DEFAULT '',
    title        TEXT NOT NULL DEFAULT '',
    target_path  TEXT NOT NULL DEFAULT '',
    strm_path    TEXT NOT NULL DEFAULT '',
    file_count   INTEGER NOT NULL DEFAULT 0,
    total_size   BIGINT NOT NULL DEFAULT 0,
    status       TEXT NOT NULL DEFAULT 'pending',
    detail       JSONB NOT NULL DEFAULT '{}'::jsonb,
    hidden       BOOLEAN NOT NULL DEFAULT FALSE,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE direct_url_cache (
    cache_key  TEXT PRIMARY KEY,
    url        TEXT NOT NULL,
    user_agent TEXT NOT NULL DEFAULT '',
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE qb_archive_state (
    hash         TEXT PRIMARY KEY,
    name         TEXT NOT NULL DEFAULT '',
    status       TEXT NOT NULL DEFAULT 'pending',
    detail       JSONB NOT NULL DEFAULT '{}'::jsonb,
    attempts     INTEGER NOT NULL DEFAULT 0,
    last_attempt TIMESTAMPTZ,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE archive_stability (
    watch_key  TEXT PRIMARY KEY,
    signature  TEXT NOT NULL DEFAULT '',
    seen_count INTEGER NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
`,
	// v4: subscriptions / PT / check-in / scheduler (batch 4).
	// Write paths and TG polling stay off by default during parallel
	// running (cloud_write_enabled / tg_poll_enabled settings).
	`
CREATE TABLE subscriptions (
    id             BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    title          TEXT NOT NULL DEFAULT '',
    tmdb_id        BIGINT NOT NULL DEFAULT 0,
    media_type     TEXT NOT NULL DEFAULT 'tv',
    year           INTEGER NOT NULL DEFAULT 0,
    season         INTEGER NOT NULL DEFAULT 0,
    total_episodes INTEGER NOT NULL DEFAULT 0,
    status         TEXT NOT NULL DEFAULT 'following',
    last_checked_at TIMESTAMPTZ,
    next_check_at  TIMESTAMPTZ,
    fail_streak    INTEGER NOT NULL DEFAULT 0,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE sub_candidates (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    sub_id       BIGINT NOT NULL REFERENCES subscriptions(id) ON DELETE CASCADE,
    source       TEXT NOT NULL DEFAULT '',
    resource_key TEXT NOT NULL DEFAULT '',
    title        TEXT NOT NULL DEFAULT '',
    year         INTEGER NOT NULL DEFAULT 0,
    season       INTEGER NOT NULL DEFAULT 0,
    episode_from INTEGER NOT NULL DEFAULT 0,
    episode_to   INTEGER NOT NULL DEFAULT 0,
    score        DOUBLE PRECISION NOT NULL DEFAULT 0,
    vetoed       BOOLEAN NOT NULL DEFAULT FALSE,
    veto_reason  TEXT NOT NULL DEFAULT '',
    status       TEXT NOT NULL DEFAULT 'pending',
    points       INTEGER NOT NULL DEFAULT 0,
    detail       JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE(sub_id, source, resource_key)
);
CREATE INDEX idx_sub_candidates_sub ON sub_candidates(sub_id, vetoed, score DESC);
CREATE TABLE pt_sites (
    id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name       TEXT NOT NULL DEFAULT '',
    base_url   TEXT NOT NULL DEFAULT '',
    enabled    BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE pt_subs (
    id             BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    title          TEXT NOT NULL DEFAULT '',
    tmdb_id        BIGINT NOT NULL DEFAULT 0,
    season         INTEGER NOT NULL DEFAULT 0,
    total_episodes INTEGER NOT NULL DEFAULT 0,
    status         TEXT NOT NULL DEFAULT 'following',
    last_checked_at TIMESTAMPTZ,
    next_check_at  TIMESTAMPTZ,
    fail_streak    INTEGER NOT NULL DEFAULT 0,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE pt_checkins (
    id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    site_id    BIGINT NOT NULL REFERENCES pt_sites(id) ON DELETE CASCADE,
    date       DATE NOT NULL,
    success    BOOLEAN NOT NULL DEFAULT FALSE,
    detail     TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE(site_id, date)
);
CREATE TABLE checkin_records (
    id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source     TEXT NOT NULL DEFAULT '',
    date       DATE NOT NULL,
    success    BOOLEAN NOT NULL DEFAULT FALSE,
    attempts   INTEGER NOT NULL DEFAULT 0,
    detail     TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE(source, date)
);
CREATE TABLE job_runs (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    job         TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL DEFAULT 'running',
    started_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at TIMESTAMPTZ,
    error       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_job_runs_job ON job_runs(job, started_at DESC);
`,
	// v5: Tesee import identity map (batch 6, internal/migrate).
	// Append-only ledgers (transfer/archive/play records) have no
	// natural unique key in either system, so idempotent re-runs of
	// the importer key off (source_table, source_id) -> target row.
	// Natural-key tables also record their mapping here so later
	// incremental imports resolve parents without guessing.
	`
CREATE TABLE import_id_map (
    source_table TEXT NOT NULL,
    source_id    TEXT NOT NULL,
    target_table TEXT NOT NULL,
    target_id    BIGINT NOT NULL,
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY(source_table, source_id)
);
CREATE INDEX idx_import_id_map_target ON import_id_map(target_table, target_id);
`,
	// v6: performance indexes (2026-12-14 optimization round).
	// Poster wall / Emby Items list by (library, top-level, added
	// desc) previously scanned idx_items_added filtering tens of
	// thousands of episode rows (77ms cold on NAS); ILIKE search
	// was a 47ms seq scan. Trigram GIN covers substring search.
	`
CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE INDEX idx_items_lib_top_added ON items(library_id, added_at DESC, id DESC)
  WHERE parent_id IS NULL;
CREATE INDEX idx_items_lib_type_added ON items(library_id, type, added_at DESC, id DESC);
CREATE INDEX idx_items_name_trgm ON items USING gin (name gin_trgm_ops);
CREATE INDEX idx_items_genres ON items USING gin (genres);
CREATE INDEX idx_items_parent_ep ON items(parent_id, season_no, episode_no, id);
CREATE INDEX idx_play_states_resume ON play_states(user_id, last_played_at DESC)
  WHERE position_ticks > 0 AND NOT played;
CREATE INDEX idx_scan_runs_started ON scan_runs(started_at DESC, id DESC);
CREATE INDEX idx_transfer_created ON transfer_records(created_at DESC, id DESC)
  WHERE NOT hidden;
CREATE INDEX idx_archive_created ON archive_records(created_at DESC, id DESC)
  WHERE NOT hidden;
CREATE INDEX idx_direct_url_expires ON direct_url_cache(expires_at);
CREATE INDEX idx_subs_due ON subscriptions(next_check_at NULLS FIRST, id)
  WHERE status='following';
CREATE INDEX idx_pt_subs_due ON pt_subs(next_check_at NULLS FIRST, id)
  WHERE status='following';
ALTER TABLE items SET (autovacuum_analyze_scale_factor = 0.02,
  autovacuum_vacuum_scale_factor = 0.05);
ALTER TABLE file_index SET (autovacuum_analyze_scale_factor = 0.02,
  autovacuum_vacuum_scale_factor = 0.05);
`,
	// v7: CJK substring search. pg_trgm needs >=3 characters, so
	// two-character Chinese titles (黑镜/龙猫) still seq-scanned
	// (~31ms). A GIN index over per-character arrays lets the
	// search add a containment pre-filter for non-ASCII terms.
	`
ALTER TABLE items ADD COLUMN name_chars TEXT[] NOT NULL DEFAULT '{}';
CREATE FUNCTION items_name_chars() RETURNS trigger AS $$
BEGIN
  NEW.name_chars := ARRAY(
    SELECT substring(NEW.name FROM i FOR 1)
    FROM generate_series(1, length(NEW.name)) AS i);
  RETURN NEW;
END $$ LANGUAGE plpgsql;
CREATE TRIGGER trg_items_name_chars
  BEFORE INSERT OR UPDATE OF name ON items
  FOR EACH ROW EXECUTE FUNCTION items_name_chars();
UPDATE items SET name = name;
CREATE INDEX idx_items_name_chars ON items USING gin (name_chars);
`,
	// v8: B-group optimization indexes (2026-12-14). Sort orders
	// name/year/rating previously top-N sorted the whole top-level
	// set (11-22ms on NAS); favorite/played filters scanned
	// play_states; badge counters need event/status+date indexes.
	`
CREATE INDEX idx_items_lib_top_name ON items(library_id, lower(name), id)
  WHERE parent_id IS NULL;
CREATE INDEX idx_items_top_name ON items(lower(name), id)
  WHERE parent_id IS NULL;
CREATE INDEX idx_items_lib_top_year ON items(library_id, year DESC, lower(name))
  WHERE parent_id IS NULL;
CREATE INDEX idx_items_top_year ON items(year DESC, lower(name))
  WHERE parent_id IS NULL;
CREATE INDEX idx_items_lib_top_rating
  ON items(library_id, community_rating DESC, added_at DESC)
  WHERE parent_id IS NULL;
CREATE INDEX idx_items_top_rating
  ON items(community_rating DESC, added_at DESC)
  WHERE parent_id IS NULL;
CREATE INDEX idx_items_sort_name_trgm ON items USING gin (sort_name gin_trgm_ops);
CREATE INDEX idx_items_type_name_year ON items(type, name, year);
CREATE INDEX idx_items_tmdb_type_ep
  ON items(tmdb_id, type, season_no, episode_no) WHERE tmdb_id > 0;
CREATE INDEX idx_play_states_favorite ON play_states(user_id, item_id)
  WHERE favorite;
CREATE INDEX idx_play_states_played ON play_states(user_id, item_id)
  WHERE played;
CREATE INDEX idx_play_states_last ON play_states(user_id, last_played_at DESC)
  WHERE last_played_at IS NOT NULL;
CREATE INDEX idx_play_records_event_created ON play_records(event, created_at DESC);
CREATE INDEX idx_unlock_created ON unlock_ledger(created_at DESC)
  WHERE status IN ('pending','unlocked');
CREATE INDEX idx_unlock_pending ON unlock_ledger(id)
  WHERE status='pending' AND NOT hidden;
CREATE INDEX idx_transfer_pending ON transfer_records(id)
  WHERE status='pending' AND NOT hidden;
CREATE INDEX idx_archive_failed ON archive_records(id)
  WHERE status='failed' AND NOT hidden;
CREATE INDEX idx_qb_failed ON qb_archive_state(hash) WHERE status='failed';
CREATE INDEX idx_job_runs_started ON job_runs(started_at DESC, id DESC);
CREATE INDEX idx_checkin_updated ON checkin_records(updated_at DESC, id DESC);
CREATE INDEX idx_pt_checkins_created ON pt_checkins(created_at DESC, id DESC);
`,
	// v9: people / item-people links / probed media streams /
	// external subtitles (2026-12-14, import completion round).
	// Tesee stores people as ms_items type='person' rows (library
	// NULL) linked by ms_item_people (313k rows in production);
	// Tesea gives them a dedicated table so items stays library
	// content only and person ids get their own namespace
	// (Emby DTO "person-{id}"). media_streams mirrors
	// ms_media_streams (51,947 rows): one probed stream array per
	// item, Emby-DTO-shaped JSON, probe_failed rows kept so the
	// retry cadence survives migration. item_subtitles mirrors
	// ms_subtitles (external subtitle index). people_fetched_at
	// on items preserves the credits-backfill marker so imported
	// works are not re-fetched from TMDB after cutover.
	`
CREATE TABLE people (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tmdb_id     BIGINT NOT NULL DEFAULT 0,
    name        TEXT NOT NULL DEFAULT '',
    sort_name   TEXT NOT NULL DEFAULT '',
    overview    TEXT NOT NULL DEFAULT '',
    poster_path TEXT NOT NULL DEFAULT '',
    added_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX idx_people_tmdb ON people(tmdb_id) WHERE tmdb_id > 0;
CREATE INDEX idx_people_name ON people(lower(name));
CREATE INDEX idx_people_name_trgm ON people USING gin (name gin_trgm_ops);
CREATE TABLE item_people (
    item_id    BIGINT NOT NULL REFERENCES items(id) ON DELETE CASCADE,
    person_id  BIGINT NOT NULL REFERENCES people(id) ON DELETE CASCADE,
    role       TEXT NOT NULL DEFAULT '',
    kind       TEXT NOT NULL DEFAULT 'Actor',
    sort_order INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(item_id, person_id, kind, role)
);
CREATE INDEX idx_item_people_item ON item_people(item_id, sort_order, kind);
CREATE INDEX idx_item_people_person ON item_people(person_id, item_id);
CREATE TABLE media_streams (
    item_id    BIGINT PRIMARY KEY REFERENCES items(id) ON DELETE CASCADE,
    streams    JSONB NOT NULL DEFAULT '[]'::jsonb,
    size_bytes BIGINT,
    container  TEXT NOT NULL DEFAULT '',
    bitrate    BIGINT,
    probed_at  TIMESTAMPTZ,
    source     TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ
);
CREATE INDEX idx_media_streams_probed ON media_streams(probed_at);
CREATE TABLE item_subtitles (
    id       BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    item_id  BIGINT NOT NULL REFERENCES items(id) ON DELETE CASCADE,
    path     TEXT NOT NULL DEFAULT '',
    language TEXT NOT NULL DEFAULT '',
    codec    TEXT NOT NULL DEFAULT '',
    index_no INTEGER NOT NULL DEFAULT 0,
    UNIQUE(item_id, path)
);
CREATE INDEX idx_item_subtitles_item ON item_subtitles(item_id, index_no, id);
ALTER TABLE items ADD COLUMN people_fetched_at TIMESTAMPTZ;
CREATE INDEX idx_items_people_fetch ON items(type, tmdb_id)
  WHERE people_fetched_at IS NULL AND tmdb_id > 0
    AND type IN ('movie','series');
`,
	// v10: archive watch tasks (2026-12-14, B-group archive
	// executor). Mirrors Tesee's tasks table (watch/target/strm
	// roots, category rules, enabled/dry_run/interval) plus a
	// derived drive column (p115 / guangya / local, from the
	// watch_dir mount prefix at import time; the executor
	// re-derives the mode from prefix + archive_api_enabled
	// every run, so the column is a hint, not the authority).
	// Defaults are the safe ones: a freshly created or imported
	// task is disabled and dry-run until the operator flips it.
	// source_id keeps the Tesee row id for importer idempotency
	// (qb_archive_task_id remapping included); NULL for tasks
	// created natively in Tesea.
	`
CREATE TABLE archive_tasks (
    id                  BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source_id           BIGINT UNIQUE,
    name                TEXT NOT NULL DEFAULT '',
    drive               TEXT NOT NULL DEFAULT 'local',
    watch_dir           TEXT NOT NULL DEFAULT '',
    target_root         TEXT NOT NULL DEFAULT '',
    strm_root           TEXT NOT NULL DEFAULT '',
    category_rules      JSONB NOT NULL DEFAULT '[]'::jsonb,
    enabled             BOOLEAN NOT NULL DEFAULT FALSE,
    use_ai              BOOLEAN NOT NULL DEFAULT TRUE,
    dry_run             BOOLEAN NOT NULL DEFAULT TRUE,
    delete_empty_dir    BOOLEAN NOT NULL DEFAULT TRUE,
    interval_minutes    INTEGER NOT NULL DEFAULT 5,
    last_trigger_at     TIMESTAMPTZ,
    last_trigger_source TEXT NOT NULL DEFAULT '',
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_archive_tasks_enabled ON archive_tasks(enabled, id);
`,
	// v11: subscription rules / subtitle completion records / PT
	// download ledger (2026-12-14, B-group import completion).
	// These mirror Tesee's tesee_sub_rules (~2 rows),
	// mp_subtitle_records and pt_downloads, which the cutover
	// importer previously skipped for lack of target tables; the
	// PT ledger is the anti-duplicate-push record, so dropping it
	// would let Tesea re-push torrents Tesee already pushed.
	// source_id is the Tesee row id and the importer's
	// idempotency key (UNIQUE; NULL for rows Tesea creates
	// natively later). Parent references resolve to Tesea ids
	// where the importer can map them (item_id / sub_id /
	// site_id, SET NULL on delete so history survives), and the
	// raw source reference is kept alongside
	// (source_item_id / source_sub_id / source_site_id) so an
	// unmapped parent never loses the record. No
	// UNIQUE(site_id, torrent_id) on the ledger: two source
	// sites merged into one target site by base_url could then
	// abort the import; source_id uniqueness plus the lookup
	// index carry idempotency and dedupe queries instead.
	`
CREATE TABLE sub_rules (
    id                BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source_id         BIGINT UNIQUE,
    name              TEXT NOT NULL DEFAULT '',
    sort_order        INTEGER NOT NULL DEFAULT 0,
    enabled           BOOLEAN NOT NULL DEFAULT TRUE,
    media_type        TEXT NOT NULL DEFAULT '',
    include_words     TEXT NOT NULL DEFAULT '',
    exclude_words     TEXT NOT NULL DEFAULT '',
    resolution        TEXT NOT NULL DEFAULT '',
    uploader          TEXT NOT NULL DEFAULT '',
    sources           TEXT NOT NULL DEFAULT '',
    min_size          TEXT NOT NULL DEFAULT '',
    max_size          TEXT NOT NULL DEFAULT '',
    max_points        INTEGER NOT NULL DEFAULT 0,
    free_only         BOOLEAN NOT NULL DEFAULT FALSE,
    pans              TEXT NOT NULL DEFAULT 'guangya',
    min_eps           INTEGER NOT NULL DEFAULT 0,
    auto_unlock       BOOLEAN NOT NULL DEFAULT TRUE,
    auto_transfer     BOOLEAN NOT NULL DEFAULT TRUE,
    wait_upgrade      BOOLEAN NOT NULL DEFAULT FALSE,
    target_res        TEXT NOT NULL DEFAULT '',
    ep_min            INTEGER NOT NULL DEFAULT 0,
    ep_max            INTEGER NOT NULL DEFAULT 0,
    min_resolution    TEXT NOT NULL DEFAULT '',
    subtitle_req      TEXT NOT NULL DEFAULT '',
    max_points_per_ep INTEGER NOT NULL DEFAULT 0,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_sub_rules_enabled_sort ON sub_rules(enabled, sort_order, id);
CREATE TABLE subtitle_completion_records (
    id             BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source_id      BIGINT UNIQUE,
    item_id        BIGINT REFERENCES items(id) ON DELETE SET NULL,
    source_item_id TEXT NOT NULL DEFAULT '',
    title          TEXT NOT NULL DEFAULT '',
    season         INTEGER,
    episode        INTEGER,
    language       TEXT NOT NULL DEFAULT '',
    provider       TEXT NOT NULL DEFAULT '',
    status         TEXT NOT NULL DEFAULT '',
    saved_path     TEXT NOT NULL DEFAULT '',
    error          TEXT NOT NULL DEFAULT '',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_subtitle_completion_created
  ON subtitle_completion_records(created_at DESC, id DESC);
CREATE INDEX idx_subtitle_completion_item
  ON subtitle_completion_records(item_id, created_at DESC)
  WHERE item_id IS NOT NULL;
CREATE INDEX idx_subtitle_completion_status_created
  ON subtitle_completion_records(status, created_at DESC);
CREATE TABLE pt_download_ledger (
    id             BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source_id      BIGINT UNIQUE,
    sub_id         BIGINT REFERENCES pt_subs(id) ON DELETE SET NULL,
    source_sub_id  BIGINT,
    site_id        BIGINT REFERENCES pt_sites(id) ON DELETE SET NULL,
    source_site_id BIGINT NOT NULL DEFAULT 0,
    torrent_id     TEXT NOT NULL DEFAULT '',
    title          TEXT NOT NULL DEFAULT '',
    episodes       JSONB NOT NULL DEFAULT '[]'::jsonb,
    size_bytes     BIGINT NOT NULL DEFAULT 0,
    free           BOOLEAN NOT NULL DEFAULT FALSE,
    seeders        INTEGER NOT NULL DEFAULT 0,
    status         TEXT NOT NULL DEFAULT '',
    error          TEXT NOT NULL DEFAULT '',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_pt_download_ledger_site_torrent
  ON pt_download_ledger(site_id, torrent_id);
CREATE INDEX idx_pt_download_ledger_sub
  ON pt_download_ledger(sub_id, status) WHERE sub_id IS NOT NULL;
CREATE INDEX idx_pt_download_ledger_created
  ON pt_download_ledger(created_at DESC, id DESC);
`,
	// v12: 115 rapid-upload (秒传) tasks / runs / per-file history /
	// incremental states (2026-12-14, P2 tools backend). Mirrors
	// Tesee's rapid_tasks/rapid_runs/rapid_history/rapid_states
	// field-for-field so a later importer round can map rows 1:1
	// (source_id = Tesee row id, NULL for native rows). Defaults
	// are the safe ones: a new task is disabled and dry-run, never
	// deletes source files, and does not OSS-upload on a rapid
	// miss unless upload_fallback is flipped on. rapid_states is
	// the incremental-skip ledger: a file whose size+mtime_ns are
	// unchanged and whose last status is a success status
	// (rapid_ok/uploaded/skipped_exists) is skipped next run;
	// failed/need_upload rows are retried.
	`
CREATE TABLE rapid_tasks (
    id               BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source_id        BIGINT UNIQUE,
    name             TEXT NOT NULL DEFAULT '',
    source_dir       TEXT NOT NULL DEFAULT '',
    target_cid       TEXT NOT NULL DEFAULT '0',
    target_path      TEXT NOT NULL DEFAULT '/',
    enabled          BOOLEAN NOT NULL DEFAULT FALSE,
    dry_run          BOOLEAN NOT NULL DEFAULT TRUE,
    delete_source    BOOLEAN NOT NULL DEFAULT FALSE,
    upload_fallback  BOOLEAN NOT NULL DEFAULT FALSE,
    interval_minutes INTEGER NOT NULL DEFAULT 0,
    last_run_at      TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_rapid_tasks_enabled ON rapid_tasks(enabled, id);
CREATE TABLE rapid_runs (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source_id   BIGINT UNIQUE,
    task_id     BIGINT NOT NULL REFERENCES rapid_tasks(id) ON DELETE CASCADE,
    status      TEXT NOT NULL DEFAULT 'running',
    total       INTEGER NOT NULL DEFAULT 0,
    rapid_ok    INTEGER NOT NULL DEFAULT 0,
    uploaded    INTEGER NOT NULL DEFAULT 0,
    skipped     INTEGER NOT NULL DEFAULT 0,
    need_upload INTEGER NOT NULL DEFAULT 0,
    failed      INTEGER NOT NULL DEFAULT 0,
    message     TEXT NOT NULL DEFAULT '',
    started_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at TIMESTAMPTZ
);
CREATE INDEX idx_rapid_runs_task_status ON rapid_runs(task_id, status, id DESC);
CREATE TABLE rapid_history (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source_id   BIGINT UNIQUE,
    run_id      BIGINT REFERENCES rapid_runs(id) ON DELETE SET NULL,
    task_id     BIGINT REFERENCES rapid_tasks(id) ON DELETE SET NULL,
    file_name   TEXT NOT NULL DEFAULT '',
    rel_path    TEXT NOT NULL DEFAULT '',
    size        BIGINT NOT NULL DEFAULT 0,
    sha1        TEXT NOT NULL DEFAULT '',
    preid       TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL DEFAULT '',
    target_path TEXT NOT NULL DEFAULT '',
    pickcode    TEXT NOT NULL DEFAULT '',
    duration_ms BIGINT NOT NULL DEFAULT 0,
    error       TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_rapid_history_task_created
  ON rapid_history(task_id, created_at DESC, id DESC);
CREATE INDEX idx_rapid_history_sha1 ON rapid_history(sha1) WHERE sha1 <> '';
CREATE TABLE rapid_states (
    task_id    BIGINT NOT NULL REFERENCES rapid_tasks(id) ON DELETE CASCADE,
    rel_path   TEXT NOT NULL,
    size       BIGINT NOT NULL DEFAULT 0,
    mtime_ns   BIGINT NOT NULL DEFAULT 0,
    sha1       TEXT NOT NULL DEFAULT '',
    preid      TEXT NOT NULL DEFAULT '',
    status     TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY(task_id, rel_path)
);
CREATE INDEX idx_rapid_states_status ON rapid_states(status);
`,
	// v13: A-group optimization indexes (2026-12-15). Records/logs
	// pages order by created_at per branch; downloads order by
	// qb updated_at; the unlock daily budget now counts by
	// claimed/updated time (re-claimed failed rows count on the
	// day they are re-claimed, not their original creation day);
	// housekeeping retention scans sub_candidates by status+age.
	`
CREATE INDEX idx_unlock_updated_budget ON unlock_ledger(updated_at)
  WHERE status IN ('pending','unlocked');
CREATE INDEX idx_unlock_records_created ON unlock_ledger(created_at DESC, id DESC)
  WHERE NOT hidden;
CREATE INDEX idx_play_records_created ON play_records(created_at DESC, id DESC);
CREATE INDEX idx_job_runs_nonroutine ON job_runs(started_at DESC, id DESC)
  WHERE status NOT IN ('success','skipped');
CREATE INDEX idx_qb_state_updated ON qb_archive_state(updated_at DESC);
CREATE INDEX idx_sub_candidates_status_updated
  ON sub_candidates(status, updated_at);
CREATE INDEX idx_archive_stability_updated ON archive_stability(updated_at);
CREATE INDEX idx_pt_download_ledger_failed
  ON pt_download_ledger(updated_at) WHERE status='failed';
`,
	// v14: write-path safety (2026-12-15, B-group round 2).
	//   - audit_log: append-only operator-action trail for the
	//     manual recovery surfaces below (unlock pending resolve,
	//     archive orphan repair/cleanup). Written in the same
	//     transaction as the action it records.
	//   - transfer_records.idem_key: share-transfer idempotency
	//     anchor (pan + share key). The partial unique index only
	//     constrains keyed rows; imported/legacy rows keep '' and
	//     stay unconstrained. Claim = INSERT ... ON CONFLICT
	//     (idem_key) WHERE idem_key<>'' DO UPDATE ... WHERE
	//     status='failed', mirroring unlock_ledger.
	//   - archive_orphans: archive intent/orphan ledger. A row is
	//     written (status='inflight') BEFORE a cloud/local move;
	//     the success record (archive_records) closes it, a
	//     post-move failure flips it to 'open' with a specific
	//     kind, and a crash anywhere between leaves it visible
	//     for reconciliation instead of silently losing the file.
	//     UNIQUE(kind, source, target, strm) makes re-runs upsert
	//     the same row. Nothing here ever deletes a cloud file:
	//     cleanup is manual and local-only.
	//   - items.missing_since: when the current missing streak
	//     started, so the two-round deletion can require a
	//     minimum interval between counting rounds (back-to-back
	//     scans must not delete). NULL = legacy/imported streak
	//     of unknown age (converges as before).
	//   - library_roots enum baseline + guard state: last
	//     complete enumeration size and a tripped drop-guard's
	//     observed size/time, so a sudden enumeration collapse
	//     (partial mount, cloud listing truncation) pauses
	//     missing accounting until a later complete enumeration
	//     confirms the new size.
	`
CREATE TABLE audit_log (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    actor       TEXT NOT NULL DEFAULT '',
    action      TEXT NOT NULL,
    target_kind TEXT NOT NULL DEFAULT '',
    target_id   TEXT NOT NULL DEFAULT '',
    detail      JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_audit_created ON audit_log(created_at DESC, id DESC);
CREATE INDEX idx_audit_target ON audit_log(target_kind, target_id, created_at DESC);
ALTER TABLE transfer_records ADD COLUMN idem_key TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX idx_transfer_idem ON transfer_records(idem_key)
  WHERE idem_key <> '';
CREATE TABLE archive_orphans (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    kind         TEXT NOT NULL,
    drive        TEXT NOT NULL DEFAULT '',
    task_id      BIGINT NOT NULL DEFAULT 0,
    source_path  TEXT NOT NULL DEFAULT '',
    target_path  TEXT NOT NULL DEFAULT '',
    strm_path    TEXT NOT NULL DEFAULT '',
    file_id      TEXT NOT NULL DEFAULT '',
    size         BIGINT NOT NULL DEFAULT 0,
    status       TEXT NOT NULL DEFAULT 'open',
    detail       JSONB NOT NULL DEFAULT '{}'::jsonb,
    attempts     INTEGER NOT NULL DEFAULT 0,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at  TIMESTAMPTZ,
    resolved_by  TEXT NOT NULL DEFAULT '',
    UNIQUE(kind, source_path, target_path, strm_path)
);
CREATE INDEX idx_archive_orphans_open ON archive_orphans(updated_at DESC, id DESC)
  WHERE status IN ('inflight','open');
ALTER TABLE items ADD COLUMN missing_since TIMESTAMPTZ;
ALTER TABLE library_roots
  ADD COLUMN last_enum_seen INTEGER NOT NULL DEFAULT -1,
  ADD COLUMN last_enum_at TIMESTAMPTZ,
  ADD COLUMN missing_guard_seen INTEGER NOT NULL DEFAULT -1,
  ADD COLUMN missing_guard_at TIMESTAMPTZ;
`,
	// v15: index slimming (2026-12-15, B-group round 3). Indexes
	// audited against every query in the tree; six are strict
	// duplicates or have no remaining query. Each drop saves
	// write amplification on the scan-ingest hot path (items) or
	// ledger inserts. Everything else stays: sort orders
	// (lib/top name/year/rating/added), favorite/played/resume
	// partials, trigram + name_chars + genres GIN, and the
	// housekeeping expiry indexes (sessions/direct_url_cache)
	// all have live queries.
	//
	// - idx_items_library_type(library_id,type): strict prefix of
	//   idx_items_lib_type_added(library_id,type,added_at DESC,
	//   id DESC) from v6.
	// - idx_items_parent(parent_id): strict prefix of
	//   idx_items_parent_ep(parent_id,season_no,episode_no,id)
	//   from v6 (FK cascade + child listing use the prefix).
	// - idx_items_tmdb(tmdb_id) WHERE tmdb_id>0: strict prefix of
	//   idx_items_tmdb_type_ep(tmdb_id,type,season_no,episode_no)
	//   with the identical predicate, from v8.
	// - idx_unlock_created(created_at DESC) WHERE status IN
	//   ('pending','unlocked'): the daily budget moved to
	//   updated_at in v13 (idx_unlock_updated_budget) and the
	//   records page orders by idx_unlock_records_created; no
	//   query filters/orders by created_at+status any more.
	// - idx_import_id_map_target(target_table,target_id): no
	//   reverse lookup exists; the importer full-loads the map by
	//   its (source_table,source_id) PK.
	// - idx_media_streams_probed(probed_at): no query filters or
	//   orders by probed_at; access is by item_id PK only.
	`
DROP INDEX IF EXISTS idx_items_library_type;
DROP INDEX IF EXISTS idx_items_parent;
DROP INDEX IF EXISTS idx_items_tmdb;
DROP INDEX IF EXISTS idx_unlock_created;
DROP INDEX IF EXISTS idx_import_id_map_target;
DROP INDEX IF EXISTS idx_media_streams_probed;
`,
	// v16 (2026-12-15 B组): SSO one-time tokens + sync watermarks.
	// sso_used_tokens claims each token id exactly once
	// (anti-replay; rows swept after expiry). The touch trigger
	// keeps updated_at honest on the synced tables: several app
	// UPDATE paths (missing-round resets, scrape status, ...)
	// never set updated_at, which would make the incremental
	// sync watermark miss them until the daily full merge. The
	// trigger only fills updated_at when the statement left it
	// unchanged, so explicit values — the sync merge writing the
	// source timestamp, play-state LWW — are preserved verbatim.
	// Watermark indexes serve the incremental export predicates.
	`
CREATE TABLE sso_used_tokens (
    jti        TEXT PRIMARY KEY,
    expires_at TIMESTAMPTZ NOT NULL,
    used_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_sso_used_expires ON sso_used_tokens(expires_at);
CREATE OR REPLACE FUNCTION touch_updated_at() RETURNS trigger AS $$
BEGIN
    IF NEW.updated_at IS NOT DISTINCT FROM OLD.updated_at THEN
        NEW.updated_at := now();
    END IF;
    RETURN NEW;
END $$ LANGUAGE plpgsql;
CREATE TRIGGER trg_items_touch BEFORE UPDATE ON items
    FOR EACH ROW EXECUTE FUNCTION touch_updated_at();
CREATE TRIGGER trg_people_touch BEFORE UPDATE ON people
    FOR EACH ROW EXECUTE FUNCTION touch_updated_at();
CREATE TRIGGER trg_libraries_touch BEFORE UPDATE ON libraries
    FOR EACH ROW EXECUTE FUNCTION touch_updated_at();
CREATE TRIGGER trg_media_streams_touch BEFORE UPDATE ON media_streams
    FOR EACH ROW EXECUTE FUNCTION touch_updated_at();
CREATE TRIGGER trg_play_states_touch BEFORE UPDATE ON play_states
    FOR EACH ROW EXECUTE FUNCTION touch_updated_at();
CREATE INDEX idx_items_updated ON items(updated_at);
CREATE INDEX idx_people_updated ON people(updated_at);
CREATE INDEX idx_media_streams_updated ON media_streams(updated_at);
CREATE INDEX idx_play_states_updated ON play_states(updated_at);
`,
	// v17 (2026-12-15 B组清理): drop import_id_map (27MB / 206k
	// rows on NAS) — the one-time Tesee->Tesea cutover import is
	// done and nothing at runtime reads it; the pre-v17 pg_dump
	// retains it if a re-import is ever needed (the migrate CLI
	// recreates the table on demand). Also drop idx_items_people_fetch:
	// no query filters people_fetched_at (idx_scan=0 since DB
	// creation, audited 2026-12-15; people name/trgm and genre
	// indexes stay — their queries exist, stats window ~1 day).
	`
DROP TABLE IF EXISTS import_id_map;
DROP INDEX IF EXISTS idx_items_people_fetch;
`,
	// v18 (2026-12-15 A组): FK indexes. file_index.item_id
	// (ON DELETE SET NULL) and play_states.item_id (PK is
	// user_id-first) had no item-first index, so deleting an
	// item / looking up all viewers of an item seq-scanned
	// both tables. (subtitle_completion_records.item_id and
	// pt_download_ledger sub_id/site_id already have FK
	// indexes from v11 — verified, not duplicated here.)
	`
CREATE INDEX idx_file_index_item ON file_index(item_id)
  WHERE item_id IS NOT NULL;
CREATE INDEX idx_play_states_item ON play_states(item_id);
`,
	// v19 (2026-12-16 剧集补全): TMDB per-series totals cache for
	// the 全库缺集扫描. items carries no total_episodes, so the old
	// scan page could never show a gap. One row per TMDB series:
	// status + per-season episode_count (JSONB map season->count),
	// refreshed in batches from TMDB details.
	`
CREATE TABLE tmdb_tv_totals (
    tmdb_id        BIGINT PRIMARY KEY,
    title          TEXT NOT NULL DEFAULT '',
    status         TEXT NOT NULL DEFAULT '',
    total_episodes INTEGER NOT NULL DEFAULT 0,
    seasons        JSONB NOT NULL DEFAULT '{}'::jsonb,
    fetched_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
`,
	// v20 (2026-12-16 双根剧集合并呈现): group probe index for
	// presentation-layer merging of duplicate series shells
	// (same library+tmdb across roots). Without it every list
	// row scanned the library's series to find siblings.
	`
CREATE INDEX IF NOT EXISTS idx_items_series_group
  ON items(library_id, tmdb_id) WHERE type='series' AND tmdb_id>0;
`,
	// v21 (2026-12-16 Teseo融入Tesea 单应用单库): collections,
	// api_keys and TMDB-collection columns formerly only in the
	// separate media app. Idempotent so a restored dump that
	// already carries them upgrades cleanly.
	`
CREATE TABLE IF NOT EXISTS collections (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name TEXT NOT NULL,
    overview TEXT NOT NULL DEFAULT '',
    source TEXT NOT NULL DEFAULT 'manual',
    tmdb_collection_id BIGINT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS collection_items (
    collection_id BIGINT NOT NULL REFERENCES collections(id) ON DELETE CASCADE,
    item_id BIGINT NOT NULL REFERENCES items(id) ON DELETE CASCADE,
    sort INTEGER NOT NULL DEFAULT 0,
    added_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY(collection_id, item_id)
);
CREATE INDEX IF NOT EXISTS idx_collection_items_item ON collection_items(item_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_collections_tmdb_collection
  ON collections(tmdb_collection_id) WHERE tmdb_collection_id > 0;
CREATE TABLE IF NOT EXISTS api_keys (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    app_name TEXT NOT NULL DEFAULT '',
    token_hash TEXT NOT NULL UNIQUE,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ
);
ALTER TABLE items ADD COLUMN IF NOT EXISTS tmdb_collection_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE items ADD COLUMN IF NOT EXISTS tmdb_collection_name TEXT NOT NULL DEFAULT '';
ALTER TABLE items ADD COLUMN IF NOT EXISTS tmdb_collection_checked_at TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS idx_items_tmdb_collection ON items(tmdb_collection_id)
  WHERE tmdb_collection_id > 0;
CREATE INDEX IF NOT EXISTS idx_items_collection_unchecked ON items(id)
  WHERE type='movie' AND tmdb_id > 0 AND tmdb_collection_checked_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_items_top_type_rating
  ON items(type, community_rating DESC, added_at DESC)
  WHERE parent_id IS NULL;
`,
	// v22 (2026-12-16 B组清理): drop direct_url_cache (nothing has
	// written it since playback moved to the in-memory resolver
	// cache; only migrated rows remained) and sso_used_tokens
	// (SSO removed: one process serves all ports and the session
	// cookie is host-scoped, so cross-port jumps need no token).
	// Also drop the v16 cross-app sync machinery: the four
	// updated_at watermark indexes, the five touch triggers and
	// touch_updated_at() — one process/one database has no sync
	// consumer left (grep-verified; write paths that care set
	// updated_at=now() explicitly). Large zero-scan indexes with
	// live queries stay (stats window only ~2 days). Finally
	// delete 35 dead settings keys (zero code references,
	// including dynamic key construction; the 20 second-tier
	// suspects stay until individually confirmed).
	`
DROP TABLE IF EXISTS direct_url_cache;
DROP TABLE IF EXISTS sso_used_tokens;
DROP INDEX IF EXISTS idx_items_updated;
DROP INDEX IF EXISTS idx_people_updated;
DROP INDEX IF EXISTS idx_media_streams_updated;
DROP INDEX IF EXISTS idx_play_states_updated;
DROP TRIGGER IF EXISTS trg_items_touch ON items;
DROP TRIGGER IF EXISTS trg_people_touch ON people;
DROP TRIGGER IF EXISTS trg_libraries_touch ON libraries;
DROP TRIGGER IF EXISTS trg_media_streams_touch ON media_streams;
DROP TRIGGER IF EXISTS trg_play_states_touch ON play_states;
DROP FUNCTION IF EXISTS touch_updated_at();
DELETE FROM settings WHERE key IN (
    'checkin_hour', 'checkin_minute', 'daily_briefing_sent_date',
    'guangya_device_id', 'guangya_smid', 'guangya_token',
    'guangya_token_expires_at', 'hdhaven_oauth_state',
    'hdhaven_oauth_verifier', 'jying_login_cooldown_until',
    'jying_password', 'jying_session', 'license_last_verified_at',
    'license_last_verify_result', 'maintenance_last_run',
    'maintenance_last_summary', 'media_auto_scan_last_at',
    'media_auto_scan_last_result', 'media_auto_scan_next_at',
    'p115_app_slot', 'p115_check_at', 'p115_check_ok',
    'p115_login_at', 'p115_min_interval_sec',
    'p115_offline_daily_max', 'p115_offline_dir', 'p115_userid',
    'staging_last_result', 'staging_last_run_at',
    'tg_link_bot_last_message_at', 'tg_link_bot_last_poll_at',
    'tg_link_bot_recent', 'transfer_delay_sec',
    'transfer_retry_base_sec', 'transfer_retry_max'
);
`,
	// v23 (2026-12-16 全面优化A): covering partial index for
	// episode group scans (merge counts / dedupe / own-episode
	// ranking all probe episodes by series+season+episode with
	// missing_rounds=0). INCLUDE(id) makes those probes
	// index-only; the partial predicate keeps missing rows and
	// non-episodes out.
	`
CREATE INDEX IF NOT EXISTS idx_items_episode_group_cover
  ON items(series_id, season_no, episode_no) INCLUDE (id)
  WHERE type='episode' AND missing_rounds=0;
`,
	// v24 (2026-12-16 B组其余): drop indexes with no remaining
	// query, audited against every SQL site in the tree (the
	// zero-scan stats window is only ~2 days, so code reference
	// is the criterion: an index stays if any query shape can
	// use it, including FK-cascade and partial-predicate badge
	// counts). Each drop saves write amplification on its
	// table's insert path. Dropped:
	// - idx_transfer_resource(source,resource_key): transfer
	//   rows are claimed/looked up by idem_key (idx_transfer_idem)
	//   and listed by idx_transfer_created / counted by
	//   idx_transfer_pending; no source+resource_key query exists
	//   (that pair is unlock_ledger's UNIQUE anchor, not this).
	// - idx_rapid_history_sha1: rapid_history is write-only
	//   history; no sha1 lookup exists (incremental skip reads
	//   rapid_states by its PK). idx_rapid_history_task_created
	//   stays for the task_id FK cascade.
	// - idx_rapid_states_status: states are read by
	//   (task_id,rel_path) PK only; no status-only query.
	// - idx_archive_stability_updated: stability rows are read
	//   by watch_key PK only; no updated_at scan/retention.
	// - idx_subtitle_completion_created: actual queries are
	//   GROUP BY item_id max(created_at) (idx_..._item) and
	//   status+created range (idx_..._status_created); nothing
	//   orders/filters by created_at alone.
	// - idx_pt_download_ledger_created: dedupe/failed-retry use
	//   idx_..._site_torrent, failed retention uses
	//   idx_..._failed, sub_id FK uses idx_..._sub; nothing
	//   orders/filters by created_at.
	// - idx_unlock_pending(id) WHERE status='pending' AND NOT
	//   hidden: every pending query (badge count, ListPending,
	//   stuck-pending housekeeping) predicates
	//   status IN ('pending','charged_no_link'), which the
	//   partial predicate does not imply, so the planner can
	//   never use it. (idx_transfer_pending / idx_archive_failed
	//   stay: their badge counts match the predicate exactly.)
	// Large indexes with live queries stay, notably the items
	// sort/search set (lib/top name/year/rating/added, type+rating,
	// name/sort_name trigram, name_chars, genres), people
	// name/trigram, item_people both directions, and the
	// play_records item/user/event/created set (dedupe probe,
	// FK cascades, badge range, records page).
	`
DROP INDEX IF EXISTS idx_transfer_resource;
DROP INDEX IF EXISTS idx_rapid_history_sha1;
DROP INDEX IF EXISTS idx_rapid_states_status;
DROP INDEX IF EXISTS idx_archive_stability_updated;
DROP INDEX IF EXISTS idx_subtitle_completion_created;
DROP INDEX IF EXISTS idx_pt_download_ledger_created;
DROP INDEX IF EXISTS idx_unlock_pending;
`,
	// v25 (2026-12-17 热播自动订阅): dedup ledger so a hot
	// title the user deleted (or already owns complete) is not
	// recreated every morning for the same season.
	`
CREATE TABLE hot_auto_subscribe_seen (
    tmdb_id    BIGINT NOT NULL,
    media_type TEXT NOT NULL,
    season     INTEGER NOT NULL DEFAULT 0,
    title      TEXT NOT NULL DEFAULT '',
    action     TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tmdb_id, media_type, season)
);
`,
	// v26 (2026-12-17 审计修复): subscription dedup backstop.
	// Create() deduplicates under an advisory lock; these unique
	// indexes make it structural. Skipped (not failed) when a
	// legacy install already holds duplicates — deleting user
	// subscriptions is an operator decision, not a migration's.
	`
DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM subscriptions WHERE tmdb_id > 0
    GROUP BY tmdb_id, media_type, season HAVING count(*) > 1
  ) THEN
    CREATE UNIQUE INDEX IF NOT EXISTS idx_subs_unique_tmdb
      ON subscriptions(tmdb_id, media_type, season) WHERE tmdb_id > 0;
  END IF;
  IF NOT EXISTS (
    SELECT 1 FROM subscriptions WHERE tmdb_id = 0
    GROUP BY lower(btrim(title)), media_type, season, year HAVING count(*) > 1
  ) THEN
    CREATE UNIQUE INDEX IF NOT EXISTS idx_subs_unique_title
      ON subscriptions(lower(btrim(title)), media_type, season, year)
      WHERE tmdb_id = 0;
  END IF;
END $$;
`,
	// v27 (2026-12-18 时长回填): runtime_checked_at marks when a
	// movie/series title was last checked against TMDB for a
	// runtime=0 backfill (season-episode runtimes / detail
	// runtime). It rotates unfillable titles (TMDB has no
	// runtime at all) to the back of the batch queue instead of
	// head-of-line blocking the ~1459-episode stock forever;
	// they are rechecked after a week. Nullable column + partial
	// index: instant on the production items table.
	`
ALTER TABLE items ADD COLUMN IF NOT EXISTS runtime_checked_at TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS idx_items_runtime_unchecked
  ON items(runtime_checked_at NULLS FIRST, id)
  WHERE tmdb_id > 0 AND type IN ('movie','series');
`,
	// v28 (2026-12-18 A组订阅正则): per-subscription candidate
	// title include/exclude regex rules. Empty = no rule,
	// behaviour unchanged for existing subscriptions.
	`
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS include_regex TEXT NOT NULL DEFAULT '';
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS exclude_regex TEXT NOT NULL DEFAULT '';
`,
	// v29 (2026-12-20 固定映射归档): archive_tasks may pin a
	// watch dir to one TMDB work (fixed_tmdb_id/media_type/season)
	// for sources whose folder/file names carry no readable title
	// (光鸭 TOKEN订阅乱码目录 + 纯数字集号). Recognition then uses
	// the pinned work and only parses the episode number; the
	// garbled name never reaches TMDB search/AI. skip_existing
	// makes an already-in-library episode a terminal skip instead
	// of a different-size conflict retry loop.
	`
ALTER TABLE archive_tasks ADD COLUMN IF NOT EXISTS fixed_tmdb_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE archive_tasks ADD COLUMN IF NOT EXISTS fixed_media_type TEXT NOT NULL DEFAULT '';
ALTER TABLE archive_tasks ADD COLUMN IF NOT EXISTS fixed_season INTEGER NOT NULL DEFAULT 0;
ALTER TABLE archive_tasks ADD COLUMN IF NOT EXISTS skip_existing BOOLEAN NOT NULL DEFAULT FALSE;
`,
	// v30 (2026-12-20 账号与安全): per-user TOTP second factor
	// (RFC 6238). totp_secret holds the base32 secret; pending
	// enrolment is secret set + totp_enabled FALSE, verified
	// setup flips the flag, disable clears both. The guest
	// account needs no schema: it is an ordinary is_admin=FALSE
	// users row reconciled by core/auth EnsureGuest.
	`
ALTER TABLE users ADD COLUMN IF NOT EXISTS totp_secret TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS totp_enabled BOOLEAN NOT NULL DEFAULT FALSE;
`,
	// v31 (2026-12-20 通用配置/搜索设置): persistent TMDB search
	// cache for archive recognition （启用 TMDB 信息持久化 +
	// 缓存有效期）. Only written when search_tmdb_persist=1;
	// rows expire by search_cache_hours and are purged by the
	// search-rules-refresh cron job.
	`
CREATE TABLE IF NOT EXISTS tmdb_search_cache (
    cache_key  TEXT PRIMARY KEY,
    payload    JSONB NOT NULL DEFAULT '[]'::jsonb,
    expires_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_tmdb_search_cache_expires
    ON tmdb_search_cache(expires_at);
`,
	// v32 (2026-12-20 规则动态分库/智能合集，FBZ A组）:
	// rule_libraries are virtual libraries defined by a JSONB
	// rule spec (types/year/rating/genres/path keywords/
	// library ids; see mediaserver.RuleSpec) evaluated live
	// over items — no item rows are copied or moved, and
	// deleting/disabling a rule library never touches the
	// physical libraries. Seeded with three defaults only
	// when the table is empty, so an admin who deletes them
	// all does not get them back on the next upgrade (the
	// migration runs once anyway; the WHERE NOT EXISTS guard
	// also keeps a re-run against a hand-restored schema
	// idempotent). Note: items carry no origin-country
	// field, so 「国产剧」 matches path keywords
	// （国产/华语 folder names), not a scraped country, and
	// excludes animation paths/genres (see v34).
	`
CREATE TABLE IF NOT EXISTS rule_libraries (
    id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name       TEXT NOT NULL,
    type       TEXT NOT NULL DEFAULT 'mixed',
    rules      JSONB NOT NULL DEFAULT '{}'::jsonb,
    enabled    BOOLEAN NOT NULL DEFAULT TRUE,
    sort_order INTEGER NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
INSERT INTO rule_libraries (name, type, rules, sort_order)
SELECT v.name, v.type, v.rules::jsonb, v.sort_order
FROM (VALUES
    ('国产剧', 'tvshows',
     '{"types":["series"],"path_contains_any":["国产","华语"],"path_excludes_any":["国漫","动漫","动画"],"genres_exclude_any":["动画","Animation"]}', 0),
    ('2026新片', 'mixed',
     '{"types":["movie","series"],"year_min":2026}', 1),
    ('高分电影', 'movies',
     '{"types":["movie"],"rating_min":8}', 2)
) AS v(name, type, rules, sort_order)
WHERE NOT EXISTS (SELECT 1 FROM rule_libraries);
`,
	// v33 (2026-12-20 8320 B组账号管理归8220): API keys gain a
	// scope ('read' = safe methods only, 'full' = unrestricted)
	// and an optional expiry. Existing keys grandfather to
	// full / never-expires, exactly their pre-v33 behaviour.
	`
ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS scope TEXT NOT NULL DEFAULT 'full';
ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS expires_at TIMESTAMPTZ;
`,
	// v34 (2026-12-21 国产剧全是国漫）: the v32 seed listed 国漫
	// as a positive path keyword for 「国产剧」, so anime
	// flooded the shelf (33 of 94 raw matches, all the recent
	// ones). Rewrite only the untouched seed spec: 国产/华语
	// paths, animation paths/genres excluded. A hand-edited
	// 国产剧 rule does not match the exact old spec and is
	// left alone.
	`
UPDATE rule_libraries
SET rules = '{"types":["series"],"path_contains_any":["国产","华语"],"path_excludes_any":["国漫","动漫","动画"],"genres_exclude_any":["动画","Animation"]}'::jsonb,
    updated_at = now()
WHERE name = '国产剧'
  AND rules = '{"types":["series"],"path_contains_any":["国产","华语","国漫"]}'::jsonb;
`,
	// v35 (2026-12-21 8320 FBZ A+B核心后端地基）: management
	// returns to :8320 (library admin, rule-library editor,
	// settings, users/API keys), so the schema gains what the
	// FBZ-style surfaces need:
	//   - items.countries (TMDB origin_country ISO codes) +
	//     countries_fetched_at marker: rule libraries can match
	//     华语/港片 by real country instead of folder keywords;
	//     NULL marker = stock title still owed a backfill fetch
	//     (people_backfill rides the same TMDB detail request).
	//   - libraries.home_hidden/sort_order: home-shelf visibility
	//     and order per physical library.
	//   - rule_libraries.owner_id (0 = public/shared, else the
	//     owning user — personal rule libraries) + show_home
	//     (home-shelf visibility).
	//   - user_prefs: per-user JSON prefs (home layout / theme /
	//     recent searches) for the 8320 UI.
	//   - search_terms: search history feeding 热搜/最近搜索.
	//   - chart_memberships: materialised chart membership
	//     （豆瓣Top250 / Netflix / 国内热映） refreshed from TMDB/
	//     Douban, matched onto local items; rule spec chart=
	//     filters by EXISTS over this table.
	`
ALTER TABLE items ADD COLUMN IF NOT EXISTS countries JSONB NOT NULL DEFAULT '[]'::jsonb;
ALTER TABLE items ADD COLUMN IF NOT EXISTS countries_fetched_at TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS idx_items_countries ON items USING GIN (countries);
ALTER TABLE libraries ADD COLUMN IF NOT EXISTS home_hidden BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE libraries ADD COLUMN IF NOT EXISTS sort_order INTEGER NOT NULL DEFAULT 0;
ALTER TABLE rule_libraries ADD COLUMN IF NOT EXISTS owner_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE rule_libraries ADD COLUMN IF NOT EXISTS show_home BOOLEAN NOT NULL DEFAULT TRUE;
CREATE INDEX IF NOT EXISTS idx_rule_libraries_owner ON rule_libraries(owner_id, sort_order, id);
CREATE TABLE IF NOT EXISTS user_prefs (
    user_id    BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    key        TEXT NOT NULL,
    value      JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, key)
);
CREATE TABLE IF NOT EXISTS search_terms (
    id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id    BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    term       TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_search_terms_user_time ON search_terms(user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_search_terms_time ON search_terms(created_at DESC);
CREATE TABLE IF NOT EXISTS chart_memberships (
    chart      TEXT NOT NULL,
    item_id    BIGINT NOT NULL REFERENCES items(id) ON DELETE CASCADE,
    rank       INTEGER NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (chart, item_id)
);
CREATE INDEX IF NOT EXISTS idx_chart_memberships_item ON chart_memberships(item_id);
`,
	// v36 (2026-12-21 自动归类）: items.library_source marks
	// titles whose library was assigned by the metadata
	// auto-classifier (mediaserver.AutoClassifyLibraries)
	// rather than by their scan root. The scanner upsert
	// preserves library_id for 'auto' rows, so a foreign
	// series scanned from the mixed 光鸭「剧集」root stays in
	// 欧美剧 instead of reverting to 国产剧 on every scan.
	// '' = root-assigned (the pre-v36 behaviour for all rows).
	`
ALTER TABLE items ADD COLUMN IF NOT EXISTS library_source TEXT NOT NULL DEFAULT '';
`,
	// v37 (2026-12-21 音乐端口歌词）: lyrics cache per track
	// (LRCLIB synced/plain; empty row = negative cache).
	`
CREATE TABLE IF NOT EXISTS music_lyrics (
    item_id    BIGINT PRIMARY KEY REFERENCES items(id) ON DELETE CASCADE,
    synced     TEXT NOT NULL DEFAULT '',
    plain      TEXT NOT NULL DEFAULT '',
    source     TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
`,
	// v38 (2026-12-21 音乐海报歌词/合辑）: artist avatar cache
	// (Deezer/Wikipedia; empty avatar_url = negative cache).
	`
CREATE TABLE IF NOT EXISTS music_artists (
    name       TEXT PRIMARY KEY,
    avatar_url TEXT NOT NULL DEFAULT '',
    source     TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
`,
	// v39 (2026-12-22 链接同步增量）: per-directory listing
	// fingerprints for link-sync. A run lists the watch root,
	// descends only into new/changed directories and
	// re-verifies a rotating slice of the oldest-checked
	// rows, instead of re-listing the whole tree every run.
	// fingerprint='seed' = seeded from the local STRM tree,
	// not yet verified against the cloud.
	`
CREATE TABLE IF NOT EXISTS link_sync_dirs (
    task_id     BIGINT NOT NULL,
    logical     TEXT NOT NULL,
    dir_id      TEXT NOT NULL DEFAULT '',
    fingerprint TEXT NOT NULL DEFAULT '',
    modified    BIGINT NOT NULL DEFAULT 0,
    checked_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (task_id, logical)
);
CREATE INDEX IF NOT EXISTS idx_link_sync_dirs_checked
    ON link_sync_dirs(task_id, checked_at);
`,
	// v40 (2026-12-23 订阅集数范围）: episode_from/episode_to
	// bound which episodes a TV subscription follows (0 =
	// unbounded), so an in-library show can be subscribed from
	// episode N onward instead of re-following the whole season.
	`
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS episode_from INT NOT NULL DEFAULT 0;
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS episode_to INT NOT NULL DEFAULT 0;
`,
	// v41 (2026-12-25 AI 助手对话持久化）: per-user chat history
	// so reopening /ai restores the conversation instead of
	// forcing a re-ask (history was in-memory only).
	`
CREATE TABLE IF NOT EXISTS ai_chat_history (
    id         BIGSERIAL PRIMARY KEY,
    user_id    BIGINT NOT NULL,
    role       TEXT NOT NULL,
    content    TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_ai_chat_history_user
    ON ai_chat_history(user_id, id);
`,
	// v42 (2026-12-25 B组2/6/7): music artist aggregation index
	// (the 歌手 lists GROUP BY split_part(name,' - ',1) over
	// ~141k tracks; the expression index makes that an
	// index-only scan and serves artist= lookups), parent-audio
	// aggregate index for album songCount/duration/artist
	// LATERAL joins, genre backfill from the iTunes genre the
	// scrape already appended to overview ("歌手 · 流派"),
	// and per-user Emby DisplayPreferences storage.
	`
CREATE INDEX IF NOT EXISTS idx_items_audio_artist
    ON items(library_id, (split_part(name,' - ',1)), parent_id)
    WHERE type='audio' AND missing_rounds=0 AND name LIKE '% - %';
CREATE INDEX IF NOT EXISTS idx_items_parent_audio_agg
    ON items(parent_id) INCLUDE (name, runtime_ticks, missing_rounds)
    WHERE type='audio';
CREATE INDEX IF NOT EXISTS idx_items_lib_type_id
    ON items(library_id, type, id) WHERE missing_rounds=0;
UPDATE items SET genres=jsonb_build_array(split_part(overview,' · ',2))
 WHERE type='album' AND (genres IS NULL OR genres='[]'::jsonb OR genres='null'::jsonb)
   AND overview LIKE '% · %'
   AND split_part(overview,' · ',2) IN (
     '華語流行樂','粵語流行樂','古典音樂','流行樂','古典跨界','華語音樂',
     '日本流行樂','饒舌','兒童音樂','華語另類音樂','爵士樂','電子音樂',
     '音樂劇','演奏曲','R&B/靈魂樂','動畫','搖滾樂','另類音樂','鄉村音樂',
     '藍調','世界音樂','新世紀音樂','宗教音樂','拉丁音樂','韓國流行樂',
     '原聲帶','有聲書','喜劇','假日音樂','健身與運動','舞蹈','嘻哈/饒舌',
     'Pop','Rock','Jazz','Classical','Electronic','Hip-Hop/Rap','R&B/Soul',
     'Country','Blues','Folk','Metal','Punk','Reggae','Latin','World',
     'Soundtrack','Children''s Music','New Age','Alternative','Dance');
CREATE TABLE IF NOT EXISTS display_preferences (
    user_id    BIGINT NOT NULL,
    pref_id    TEXT NOT NULL,
    client     TEXT NOT NULL DEFAULT '',
    prefs      JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY(user_id, pref_id, client)
);
`,
	// v43 (2026-12-25 C组死代码清理): drop hot_auto_subscribe_seen
	// (v25). The hot-list auto-subscribe writer that used it is
	// gone; nothing reads or writes the table (the
	// hot_auto_subscribe_min_rating setting stays — the discover
	// hot list still filters by it). Pre-migration permanent
	// backup (OpenWithHook) covers rollback of its rows.
	`
DROP TABLE IF EXISTS hot_auto_subscribe_seen;
`,
	// v44 (2026-12-25): PT/check-in default off on NEW installs
	// (code/UI defaults flipped). Existing installs (an admin
	// user already exists) that never set these keys relied on
	// the old default-on, so seed explicit '1' to preserve
	// their behaviour; explicit values (e.g. pt_enabled=0) are
	// untouched. Fresh installs have no users yet at migration
	// time, get no seed, and stay off until enabled in settings.
	`
INSERT INTO settings(key,value)
SELECT k,'1' FROM unnest(ARRAY['pt_enabled','checkin_enabled','p115_checkin_enabled']) AS k
WHERE EXISTS (SELECT 1 FROM users)
  AND NOT EXISTS (SELECT 1 FROM settings s WHERE s.key=k);
`,
	// v45 (2026-12-25 B组 B2/B6/B7):
	//   - play_states.favorite_at: real starred time for
	//     Subsonic getStarred2 (was always "now" for artists,
	//     added_at for albums/songs). Stock favorites backfill
	//     from updated_at, the last state change on record.
	//   - subsonic_state: per-user Subsonic playlists / play
	//     queue / ratings / bookmarks / starred artists move
	//     from settings-KV JSON blobs to a real table (atomic
	//     upsert per user+kind, JSONB-validated). Backfilled
	//     from the settings keys, which stay as the rollback
	//     copy (the code dual-writes them).
	//   - idx_people_name_trgm dropped: idx_scan=0 over the
	//     never-reset stats window; the only people query
	//     (Persons list/search, ORDER BY lower(name)) is served
	//     by idx_people_name, planner-verified. Rebuild SQL is
	//     saved on the host before deploy.
	//   - idx_items_top_added_live: cross-library newest-first
	//     lists (8320 home recent / Emby Latest) scanned the
	//     whole top-level set via idx_items_top_type_rating
	//     + top-N sort (57ms); the partial added_at index
	//     walks in order and stops at the page (29ms,
	//     EXPLAIN ANALYZE on production 2026-12-25).
	`
ALTER TABLE play_states ADD COLUMN IF NOT EXISTS favorite_at TIMESTAMPTZ;
UPDATE play_states SET favorite_at = updated_at
 WHERE favorite AND favorite_at IS NULL;
CREATE TABLE IF NOT EXISTS subsonic_state (
    user_id    BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    kind       TEXT NOT NULL,
    payload    JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, kind)
);
DO $$
DECLARE r RECORD;
BEGIN
  FOR r IN
    SELECT key, value FROM settings
    WHERE key ~ '^subsonic_(playlists|playqueue|ratings|bookmarks|star_artists)_[0-9]+$'
  LOOP
    BEGIN
      INSERT INTO subsonic_state (user_id, kind, payload)
      SELECT (regexp_match(r.key, '([0-9]+)$'))[1]::bigint,
             regexp_replace(r.key, '^subsonic_(.*)_[0-9]+$', '\1'),
             r.value::jsonb
      WHERE EXISTS (SELECT 1 FROM users u
                    WHERE u.id = (regexp_match(r.key, '([0-9]+)$'))[1]::bigint)
      ON CONFLICT (user_id, kind) DO NOTHING;
    EXCEPTION WHEN others THEN
      -- A malformed legacy blob must not block the upgrade;
      -- the settings copy remains for manual recovery.
      NULL;
    END;
  END LOOP;
END $$;
DROP INDEX IF EXISTS idx_people_name_trgm;
CREATE INDEX IF NOT EXISTS idx_items_top_added_live
    ON items(added_at DESC, id DESC)
    WHERE parent_id IS NULL AND missing_rounds=0;
`,
	// v46 (2026-12-26): accepted range0 whole-pack reconcile.
	// Snapshot at accept time (missing count when known, library
	// have count when total unknown) so a pack that landed
	// nothing can expire after 12h instead of blocking the
	// subscription for 7 days; cooldown_until keeps an expired
	// pack from being re-picked immediately and re-blocking.
	`
ALTER TABLE sub_candidates
  ADD COLUMN IF NOT EXISTS accepted_missing_count INTEGER NOT NULL DEFAULT -1,
  ADD COLUMN IF NOT EXISTS accepted_have_count INTEGER NOT NULL DEFAULT -1,
  ADD COLUMN IF NOT EXISTS cooldown_until TIMESTAMPTZ;
`,
	// v47 (2026-12-26 缺集中心订阅引擎): episode-level state
	// machine. sub_episodes is the per-episode progress record
	// (missing/inflight/have/abandoned + inflight source and
	// deadline + stuck reason); the engine re-judges and
	// upserts it every check/reconcile round, initialized from
	// the library + missing snapshot, so in-flight accepted
	// packs keep their state across the migration. Candidate
	// fail_count/blacklisted drive inflight-timeout recycling
	// (3 fails = blacklist). Rollback: the table/columns are
	// additive; the previous binary ignores them, and the
	// pre-migration permanent backup covers full restore.
	`
CREATE TABLE IF NOT EXISTS sub_episodes (
    sub_id       BIGINT NOT NULL REFERENCES subscriptions(id) ON DELETE CASCADE,
    episode      INTEGER NOT NULL,
    state        TEXT NOT NULL DEFAULT 'missing',
    source       TEXT NOT NULL DEFAULT '',
    candidate_id BIGINT,
    deadline     TIMESTAMPTZ,
    reason       TEXT NOT NULL DEFAULT '',
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (sub_id, episode)
);
CREATE INDEX IF NOT EXISTS idx_sub_episodes_state
  ON sub_episodes(sub_id, state);
ALTER TABLE sub_candidates
  ADD COLUMN IF NOT EXISTS fail_count INTEGER NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS blacklisted BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE tmdb_tv_totals
  ADD COLUMN IF NOT EXISTS next_air_date TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS next_season_no INTEGER NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS next_episode_no INTEGER NOT NULL DEFAULT 0;
`,
	// v48 (2026-12-26 刮削误配身份不变式): items.identity_key
	// materializes the work identity — 'tmdb:tv:<id>' /
	// 'tmdb:movie:<id>' for hinted/confirmed works,
	// 'local:<type>:<md5(normalized title|year)>' for TMDB-less
	// shells (year required), '' for leaves. Ingest resolves an
	// existing same-identity shell before minting a new one,
	// scrape merges metadata across the group, presentation
	// folds to the canonical shell (locked > episodes >
	// completeness). Backfill mirrors identity.go key derivation
	// (CJK+latin normalization); rows the backfill cannot key
	// stay '' and keep single-shell presentation. Additive:
	// the previous binary ignores the column/index.
	`
ALTER TABLE items ADD COLUMN IF NOT EXISTS identity_key TEXT NOT NULL DEFAULT '';
UPDATE items SET identity_key =
  'tmdb:' || CASE WHEN type='series' THEN 'tv' ELSE 'movie' END
  || ':' || tmdb_id
WHERE type IN ('series','movie') AND tmdb_id > 0 AND identity_key = '';
UPDATE items SET identity_key =
  'tmdb:' || CASE WHEN type='series' THEN 'tv' ELSE 'movie' END
  || ':' || tmdb_hint
WHERE type IN ('series','movie') AND tmdb_id = 0 AND tmdb_hint > 0
  AND identity_key = '';
UPDATE items SET identity_key =
  'local:' || type || ':' || md5(
    regexp_replace(lower(name), '[^a-z0-9\u3400-\u9fff\uf900-\ufaff]', '', 'g')
    || '|' || year)
WHERE type IN ('series','movie') AND tmdb_id = 0 AND tmdb_hint = 0
  AND identity_key = '' AND year > 0
  AND length(regexp_replace(lower(name),
    '[^a-z0-9\u3400-\u9fff\uf900-\ufaff]', '', 'g')) >= 2
  AND name !~ '^Season [0-9]+$';
CREATE INDEX IF NOT EXISTS idx_items_identity
  ON items(library_id, identity_key) WHERE identity_key <> '';
`,
	// v49 (2026-12-26 0.10.64 性能回归修复): identity_key is
	// the ONLY query-time identity (identityGroupMatch dropped
	// its tmdb_id OR branch — the OR defeated idx_items_identity
	// and the dashboard list count bitmap-scanned every
	// same-library same-type shell per row, >110s on a capped NAS).
	// Normalize stock so the single key is always materialized:
	// a confirmed tmdb_id overwrites any stale/local/empty key
	// with its tmdb key (confirmed identity outranks local),
	// then hint/local backfill repeats for keyless shells
	// (direct imports since v48). No new index: the sibling
	// probe is (library_id, identity_key) equality, exactly
	// idx_items_identity. Additive/idempotent; the previous
	// binary reads the same keys.
	`
UPDATE items SET identity_key =
  'tmdb:' || CASE WHEN type='series' THEN 'tv' ELSE 'movie' END
  || ':' || tmdb_id
WHERE type IN ('series','movie') AND tmdb_id > 0
  AND identity_key <>
    'tmdb:' || CASE WHEN type='series' THEN 'tv' ELSE 'movie' END
    || ':' || tmdb_id;
UPDATE items SET identity_key =
  'tmdb:' || CASE WHEN type='series' THEN 'tv' ELSE 'movie' END
  || ':' || tmdb_hint
WHERE type IN ('series','movie') AND tmdb_id = 0 AND tmdb_hint > 0
  AND identity_key = '';
UPDATE items SET identity_key =
  'local:' || type || ':' || md5(
    regexp_replace(lower(name), '[^a-z0-9\u3400-\u9fff\uf900-\ufaff]', '', 'g')
    || '|' || year)
WHERE type IN ('series','movie') AND tmdb_id = 0 AND tmdb_hint = 0
  AND identity_key = '' AND year > 0
  AND length(regexp_replace(lower(name),
    '[^a-z0-9\u3400-\u9fff\uf900-\ufaff]', '', 'g')) >= 2
  AND name !~ '^Season [0-9]+$';
`,
	// v50 (2026-12-26 0.10.66 BoxSet 货架折叠): a work split
	// into 上/下 (or 前/后） parts is one shelf card, not two.
	// collections.collapse_shelf marks the sets whose members
	// fold into a single BoxSet card on shelf/search/Latest
	// lists (Emby + 8320; the collection detail still lists
	// every part); display_name overrides the TMDB collection
	// name for presentation (天使在美国's TMDB name is the
	// English "National Theatre Live: … Collection", which
	// Chinese search could never hit). syncTMDBCollections
	// never rewrites either column, so the marks survive
	// re-syncs. The five marked sets are exactly the
	// two-part works verified on a live library 2026-12-26, keyed by
	// TMDB collection id (portable across installs, unlike
	// the local row id); sets with a third part or a
	// whole-film duplicate （小圆/赛德克/饥饿游戏） stay
	// unmarked. Additive: the previous binary ignores both
	// columns.
	`
ALTER TABLE collections
  ADD COLUMN IF NOT EXISTS collapse_shelf BOOLEAN NOT NULL DEFAULT FALSE,
  ADD COLUMN IF NOT EXISTS display_name TEXT NOT NULL DEFAULT '';
UPDATE collections SET collapse_shelf = TRUE,
  display_name = CASE tmdb_collection_id
    WHEN 1485296 THEN '天使在美国'
    WHEN 968880  THEN '美少女战士Cosmos 剧场版'
    WHEN 248534  THEN '蝙蝠侠：黑暗骑士归来'
    WHEN 96677   THEN '赤壁'
    WHEN 1273939 THEN '败犬'
  END
WHERE tmdb_collection_id IN (1485296, 968880, 248534, 96677, 1273939);
`,
	// v51 (2026-12-26 配置导航优化 B3): tg_watch_enabled default
	// flips on->off so an unactivated watcher no longer displays
	// (or runs) as enabled. Installs that already activated it
	// (api_id filled or a login session stored) relied on the
	// old default-on, so seed explicit '1' for them; explicit
	// values are untouched and fresh/unconfigured installs stay
	// off until the admin logs in (the login flow enables it).
	`
INSERT INTO settings(key,value)
SELECT 'tg_watch_enabled','1'
WHERE NOT EXISTS (SELECT 1 FROM settings WHERE key='tg_watch_enabled')
  AND EXISTS (SELECT 1 FROM settings
              WHERE key IN ('tg_watch_api_id','tg_watch_session')
                AND value <> '');
`,
	// v52 (2026-12-26 设置架构优化 A/B): settings key merge +
	// gate semantics, all value-preserving for existing installs:
	//   A1 media_url dead key deleted (media web address is
	//      always same-host :8320 by construction).
	//   A2 hot_auto_subscribe_min_rating -> discover_hot_min_rating
	//      (it only ever filtered the discover hot list; discover
	//      stays manual-subscribe, never auto).
	//   A4 collection/runtime/people backfill switches merge
	//      into metadata_auto_backfill_enabled = AND of the
	//      three (any explicit off keeps the merged switch off;
	//      no stored rows = default on, nothing materialized).
	//   A5 scan_warm_115/guangya_cache -> scan_warm_cache_enabled
	//      and archive_api_115/guangya -> archive_api_enabled,
	//      same AND merge; per-drive participation is now judged
	//      by login state in the readers.
	//   B1 unlock_max_points_per_item 0 flips from "unlimited"
	//      to "paid paused". Existing installs (users/settings
	//      present) whose cap is unset or 0 relied on unlimited,
	//      so seed unlock_max_points_unlimited='1' for exactly
	//      those — behaviour identical. A finite cap needs no
	//      seed. Fresh installs (no users, no settings yet when
	//      migrations run) get the new safe default: 0 = paused,
	//      unlimited off.
	`
DELETE FROM settings WHERE key='media_url';
INSERT INTO settings(key,value)
SELECT 'discover_hot_min_rating', value FROM settings
WHERE key='hot_auto_subscribe_min_rating'
  AND NOT EXISTS (SELECT 1 FROM settings WHERE key='discover_hot_min_rating');
DELETE FROM settings WHERE key='hot_auto_subscribe_min_rating';
INSERT INTO settings(key,value)
SELECT 'metadata_auto_backfill_enabled',
  CASE WHEN EXISTS (SELECT 1 FROM settings
    WHERE key IN ('collection_auto_backfill',
                  'media_runtime_backfill_enabled',
                  'media_people_backfill_enabled') AND value='0')
  THEN '0' ELSE '1' END
WHERE EXISTS (SELECT 1 FROM settings
    WHERE key IN ('collection_auto_backfill',
                  'media_runtime_backfill_enabled',
                  'media_people_backfill_enabled'))
  AND NOT EXISTS (SELECT 1 FROM settings
    WHERE key='metadata_auto_backfill_enabled');
DELETE FROM settings WHERE key IN ('collection_auto_backfill',
  'media_runtime_backfill_enabled','media_people_backfill_enabled');
INSERT INTO settings(key,value)
SELECT 'scan_warm_cache_enabled',
  CASE WHEN EXISTS (SELECT 1 FROM settings
    WHERE key IN ('scan_warm_115_cache','scan_warm_guangya_cache')
      AND value='0')
  THEN '0' ELSE '1' END
WHERE EXISTS (SELECT 1 FROM settings
    WHERE key IN ('scan_warm_115_cache','scan_warm_guangya_cache'))
  AND NOT EXISTS (SELECT 1 FROM settings
    WHERE key='scan_warm_cache_enabled');
DELETE FROM settings WHERE key IN ('scan_warm_115_cache',
  'scan_warm_guangya_cache');
INSERT INTO settings(key,value)
SELECT 'archive_api_enabled',
  CASE WHEN EXISTS (SELECT 1 FROM settings
    WHERE key IN ('archive_api_115','archive_api_guangya')
      AND value='0')
  THEN '0' ELSE '1' END
WHERE EXISTS (SELECT 1 FROM settings
    WHERE key IN ('archive_api_115','archive_api_guangya'))
  AND NOT EXISTS (SELECT 1 FROM settings
    WHERE key='archive_api_enabled');
DELETE FROM settings WHERE key IN ('archive_api_115',
  'archive_api_guangya');
INSERT INTO settings(key,value)
SELECT 'unlock_max_points_unlimited','1'
WHERE NOT EXISTS (SELECT 1 FROM settings
    WHERE key='unlock_max_points_unlimited')
  AND NOT EXISTS (SELECT 1 FROM settings
    WHERE key='unlock_max_points_per_item'
      AND value ~ '^[0-9]+$' AND value::bigint > 0)
  AND (EXISTS (SELECT 1 FROM users)
       OR EXISTS (SELECT 1 FROM settings));
`,
	// v53 (2026-12-27 复查 E2): TOTP replay guard. The last
	// accepted 30s counter per user; a code whose counter is
	// not strictly greater is a replay and is refused. -1 =
	// nothing claimed yet. (totp_secret encryption itself is
	// app-side AES-GCM via the settings cipher — see
	// users.go; plaintext rows from before this version are
	// re-encrypted at startup by NewSettings and tolerated
	// on read until then, so no SQL transform here.)
	`
ALTER TABLE users ADD COLUMN IF NOT EXISTS totp_last_counter BIGINT NOT NULL DEFAULT -1;
`,
	// v54 (2026-12-27 订阅追更 A+B+C): explicit waiting streak
	// (recordWaiting no longer derives escalation from the
	// previous scheduled interval, which air-date caps could
	// distort) + paid-confirmation notification dedup stamp.
	// Additive; previous binary ignores both columns.
	`
ALTER TABLE subscriptions
  ADD COLUMN IF NOT EXISTS wait_streak INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sub_candidates
  ADD COLUMN IF NOT EXISTS paid_notified_at TIMESTAMPTZ;
`,
	// v55 (2026-12-27 P0 A1+A3+B1+B3): per-subscription last
	// check outcome (code + Chinese detail, surfaced on
	// cards/detail) + per-source search health （逐源结构化
	// 结果落库，源 chips) + per-episode TMDB airdate cache for
	// the subscription calendar + per-task naming templates
	// (B1, JSONB; '{}' = default naming) + archive record
	// provenance (B3: source_path/task_id for exact failure
	// retry; ''/0 = legacy row without provenance).
	// Additive; previous binary ignores all of it.
	`
ALTER TABLE subscriptions
  ADD COLUMN IF NOT EXISTS last_outcome_code TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS last_outcome_detail TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS last_outcome_at TIMESTAMPTZ;
CREATE TABLE IF NOT EXISTS source_search_health (
    source               TEXT PRIMARY KEY,
    status               TEXT NOT NULL DEFAULT '',
    code                 TEXT NOT NULL DEFAULT '',
    detail               TEXT NOT NULL DEFAULT '',
    candidate_count      INTEGER NOT NULL DEFAULT 0,
    consecutive_failures INTEGER NOT NULL DEFAULT 0,
    last_ok_at           TIMESTAMPTZ,
    last_fail_at         TIMESTAMPTZ,
    cooldown_until       TIMESTAMPTZ,
    last_checked_at      TIMESTAMPTZ,
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS tmdb_episode_airdates (
    tmdb_id    BIGINT NOT NULL,
    season     INTEGER NOT NULL,
    episode    INTEGER NOT NULL,
    air_date   TEXT NOT NULL DEFAULT '',
    name       TEXT NOT NULL DEFAULT '',
    fetched_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tmdb_id, season, episode)
);
CREATE INDEX IF NOT EXISTS idx_tmdb_episode_airdates_date
  ON tmdb_episode_airdates(air_date) WHERE air_date <> '';
ALTER TABLE archive_tasks
  ADD COLUMN IF NOT EXISTS naming_templates JSONB NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE archive_records
  ADD COLUMN IF NOT EXISTS source_path TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS task_id BIGINT NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS idx_archive_records_source_path
  ON archive_records(source_path) WHERE source_path <> '';
CREATE INDEX IF NOT EXISTS idx_archive_records_task
  ON archive_records(task_id) WHERE task_id <> 0;
`,
	// v56 (2026-12-27 G 新 IP 登录提醒): per-user seen login
	// IPs for the new-IP TG reminder (internal/loginwatch +
	// store/login_ips.go). alert_accounted/notified_at carry
	// the seed/suppress/cooldown claim accounting. Additive;
	// previous binary ignores the table. Existing users have
	// no history here, so their first login after upgrade
	// seeds silently instead of alerting.
	`
CREATE TABLE IF NOT EXISTS user_login_ips (
    user_id         BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    ip              TEXT NOT NULL,
    first_seen_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_surface    TEXT NOT NULL DEFAULT '',
    login_count     BIGINT NOT NULL DEFAULT 1,
    alert_accounted BOOLEAN NOT NULL DEFAULT FALSE,
    notified_at     TIMESTAMPTZ,
    PRIMARY KEY (user_id, ip)
);
CREATE INDEX IF NOT EXISTS idx_user_login_ips_last_seen
  ON user_login_ips(user_id, last_seen_at DESC);
`,
	// v57 (2026-12-31 全自动追更): subscription origin marker
	// (manual|hot|library) + auto-subscribe seen ledger so a
	// show the user deleted/paused is never auto-recreated the
	// next day. Additive; previous binary ignores both.
	`
ALTER TABLE subscriptions
  ADD COLUMN IF NOT EXISTS origin TEXT NOT NULL DEFAULT 'manual';
CREATE TABLE IF NOT EXISTS hot_auto_subscribe_seen (
    tmdb_id    BIGINT NOT NULL,
    media_type TEXT NOT NULL DEFAULT 'tv',
    season     INTEGER NOT NULL DEFAULT 1,
    title      TEXT NOT NULL DEFAULT '',
    action     TEXT NOT NULL DEFAULT 'subscribed',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tmdb_id, media_type, season)
);
`,
}

// migrationLockKey serializes migrations across instances
// starting at the same time (pg advisory lock). Arbitrary but
// stable (historically shared spelling in both apps).
const migrationLockKey = 0x7465736561 // "tesea"

// Open connects, waits for PostgreSQL, runs pending migrations
// (core/storebase runner; the migration list above is this
// app's schema history and stays here).
func Open(ctx context.Context, dsn string, maxConns int) (*Store, error) {
	return OpenWithHook(ctx, dsn, maxConns, nil)
}

// BeforeMigrateFunc is the pre-migration hook (permanent
// backup); see core/storebase.
type BeforeMigrateFunc = storebase.BeforeMigrateFunc

// OpenWithHook is Open with a hook that runs before pending
// schema migrations of an existing database. Production
// entry points pass the permanent-backup hook so an upgrade
// never migrates without a verified backup on disk; a hook
// failure aborts startup with the schema untouched.
func OpenWithHook(ctx context.Context, dsn string, maxConns int,
	beforeMigrate BeforeMigrateFunc) (*Store, error) {
	pool, ver, err := storebase.OpenPoolWithHook(ctx, "TESEA", dsn, maxConns,
		migrations, migrationLockKey, beforeMigrate)
	if err != nil {
		return nil, err
	}
	return &Store{pool: pool, schemaVer: ver}, nil
}

// MigrationCount is the schema version this binary migrates
// to (len of the migration list).
func MigrationCount() int { return len(migrations) }

// SchemaVersion returns the applied migration version (cached at
// Open; falls back to a query if unset).
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	if s.schemaVer > 0 {
		return s.schemaVer, nil
	}
	v, err := storebase.SchemaVersion(ctx, s.pool)
	if err == nil {
		s.schemaVer = v
	}
	return v, err
}

// Ping checks database reachability for readiness probes.
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// Pool exposes the connection pool for sibling packages' store
// code (keep raw SQL out of handlers).
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// Close releases the pool.
func (s *Store) Close() { s.pool.Close() }
