# Tesee Architecture

This document describes the public architecture of Tesee: its modules, data
flow, security model, and caching design. It intentionally contains no
deployment-specific information. For installation and operation, see
[README.md](README.md) and the [User Guide](docs/USER_GUIDE.md).

## 1. Goals and non-goals

Goals:

- One self-hosted, single-user application covering the personal media
  workflow: discover, obtain, archive, generate STRM files, track missing
  episodes, and play through Emby.
- Safe defaults: every destructive or spending action is previewable
  (dry-run), gated, or confirmed before it happens.
- Low operational weight: one process, one SQLite database, no external
  queue or cache service, comfortable on low-power hardware.
- Secrets encrypted at rest, never echoed to pages, and redacted from logs.

Non-goals:

- Multi-user accounts, public registration, or hosted operation.
- Scraping or metadata authoring (Emby owns library metadata).
- Media transcoding (Emby owns playback transcoding; Tesee only proxies or
  redirects).
- A plugin marketplace or arbitrary code execution. Extensibility is by
  configuration, not by loading third-party code.

## 2. System overview

Tesee is a Python application built on FastAPI. A single process serves two
HTTP listeners and runs all background schedulers:

| Listener | Role |
|---|---|
| Administration (`8120` by default) | Login, dashboard, settings, task management, JSON status APIs, health check. |
| Media server (`8140` by default) | Built-in Emby-protocol-compatible media server: libraries, items, images, playback info with direct-link streaming, progress, and refresh notifications for Emby clients. |

All durable state lives in one data directory: a SQLite database plus a
key file used to encrypt stored secrets. Everything else — tasks,
subscriptions, history, caches, settings — is a table in that database, so
backup and restore are a directory copy (see the User Guide).

External systems are only ever contacted because the user configured them:
TMDB for metadata and charts, Emby for library queries and refresh,
qBittorrent for downloads, cloud drives (115, Guangya, 123) for transfer
and direct links, resource sources for subscription candidates, an
OpenAI-compatible endpoint for optional AI features, OpenSubtitles for
subtitle search, and Telegram for optional notifications.

## 3. Module map

The codebase is organised by feature area. Each area owns its routes,
templates, and background work, and shares the database, settings store,
and notification helpers.

| Area | Responsibility |
|---|---|
| Web shell (`app/main.py`, templates, static assets) | Application startup, authentication guard, page rendering, the shared layout (sidebar, status bar), error pages, and the health endpoint. |
| Settings (`app/config.py`, `app/settings_center.py`) | The settings store (plain and encrypted values), the six-group Settings (advanced options folded), validation, export/import with snapshots and rollback, and the change-audit trail. |
| Archiving (`app/parser.py`, `app/tmdb.py`, `app/ai.py`, `app/recognize.py`, `app/archiver.py`, `app/watcher.py`) | Filename parsing, TMDB matching, optional AI parsing, the recognition pipeline, target-path generation and file moves, STRM generation, directory watching, and per-file history. |
| STRM sync (`app/syncer.py`) | Recursive media scans, STRM mirroring and reuse, metadata copying, orphan detection, run records, and scheduling (manual, interval, archive-triggered). |
| 115 rapid transfer (`app/rapid.py`, `app/clients/`, hashing and code helpers) | QR login session, streaming hash computation, rapid-upload checks, chunked-upload fallback, rapid-code import/export, recycle-bin and empty-folder cleanup. |
| Subscriptions (`app/tesee/`) | Subscription and rule models, episode tracking, candidate scoring, source clients (resource sources, drives, radar, messaging), the unlock/transfer/check-in engines, retry handling, briefings, and its scheduler. |
| Direct-link playback (`app/playback/`) | Drive direct-link drivers, link caching (`url_cache`), user-agent strategy, next-episode prefetch with keep-alive, and playback records (`play_records`, consumed by the media server). |
| Discovery and assistance (`app/mp/`) | Discovery charts and their cache, subtitle completion, qBittorrent integration and download archiving, missing-episode library scans, and the AI assistant with its tool allowlist. |
| Media server (`app/mediaserver/`) | The Emby-protocol API and web poster wall, the multi-root library scanner (mount and drive-API roots with per-directory snapshot caches), TMDB metadata and cast scraping, image sizing/WebP maintenance, the Emby importer, and scheduled incremental scans. |
| Drive-API archiving (`app/archive_trigger.py`, `app/p115_archive.py`, `app/guangya_archive.py`, `app/staging_uploader.py`, `app/hdhaven_direct.py`) | Archive triggering (webhook receiver plus API polling), API-native 115/Guangya archiving, staging-folder rapid upload, and resource-site direct unlock-and-transfer. |
| Maintenance (`app/maintenance.py`) | Daily log rotation, retention-based history/cache cleanup, and image-statistics cache refresh. |
| Status and system views (`app/status.py`, `app/system_status.py`) | The aggregated per-group status behind the status bar and sidebar dots, and the dashboard system card (host, storage, containers where available). |
| Cross-cutting (`app/db.py`, `app/crypto.py`, `app/notify.py`, `app/logredact.py`, `app/http_pool.py`, cache helpers) | Schema and queries, secret encryption, Emby refresh and Telegram notification, log redaction, shared HTTP connection pooling, and small in-process caches. |

## 4. Data flow

### 4.1 Archiving

```text
watch folder scan
  -> stability check (size + mtime unchanged across two scans)
  -> recognition
       1. filename rules (season/episode, year, title cleanup)
       2. TMDB search and scoring (title similarity, year, media type)
       3. if below threshold and AI is enabled: AI parses the filename,
          then TMDB is searched again
       (a {tmdb-<id>} marker in the name short-circuits to step 2's target)
  -> target path generation and safety checks
  -> rename/move + STRM generation (skipped in dry-run)
  -> history record
  -> Emby library refresh + optional Telegram notice
  -> trigger any STRM sync task covering the archived path
```

Recognition is deliberately conservative: below the confidence threshold a
file is recorded as unmatched and left in place. Conflicting targets are
skipped rather than overwritten. Each run processes a bounded number of
files, sequentially, so a large backlog drains predictably instead of
spiking disk and CPU use.

### 4.2 STRM synchronisation

A sync run scans the media tree and, for each media file, decides between
four outcomes for its mirror STRM: create, update, reuse (content already
points at the same source), or skip (excluded). Reuse is decided by STRM
*content*, not by filename, which makes sync idempotent over STRM trees
produced by other tools. Orphan detection also reads content: a STRM is an
orphan only when the source it references no longer exists; unreadable or
URL-valued STRM files are conservatively kept. Only `.strm` files are
eligible for deletion. Runs execute in a background thread with progress
persisted incrementally, and a per-task lock prevents overlapping runs.

### 4.3 Rapid transfer

```text
scan source directory
  -> compare against the drive listing (same name + size = already present)
  -> stream-hash each remaining file (full hash + leading-block hash)
  -> ask the drive whether the content already exists (rapid hit)
       hit  -> register the file in the target folder, done
       miss -> chunked upload if the task allows it, else record "needs upload"
  -> record per-file history; remember processed files for incremental runs
```

Dry-run performs hashing and hit checks only. Cleanup tasks preview their
deletion set, cap deletions per run, and re-verify each empty folder
immediately before deleting it; the chosen root itself and non-empty
folders are never deleted.

### 4.4 Subscriptions

```text
scheduler poll
  -> for each active subscription: query configured sources for candidates
  -> normalise candidates (episodes, quality, subtitles, point cost)
  -> rule matching (episode range, quality floor, subtitle requirement,
     per-episode point cap) with a human-readable explanation
  -> drop candidates for episodes already owned; score the rest
  -> gating check (auto-unlock switch + per-run and daily caps)
  -> unlock (points recorded before/after) -> transfer to the bound drive
  -> on transfer failure: schedule a backoff retry reusing the same unlock
  -> update episode tracking; mark subscriptions caught-up or completed
  -> notifications (new candidates, unlocks, transfers, daily briefing)
```

Episode ownership comes from Emby when it is configured, otherwise from
successful transfer records. Candidate identity is stable across polls, so
ignored candidates stay ignored and re-polled candidates update in place
instead of duplicating.

### 4.5 Direct-link playback

```text
Emby client -> media server (8140) (browsing, metadata)
playback request for a STRM item
  -> resolve the item and its media source in the local library
  -> map the STRM path to a drive driver
  -> look up the direct-link cache
       hit  -> 302 redirect to the cached link
       miss -> request a fresh link (user-agent per strategy),
               cache it, then 302
  -> record the attempt and its outcome
```

Playback never fabricates a stream: if a direct link cannot be produced,
the attempt is recorded as failed and the client sees the error. Link
fetching is rate-limited per drive, and requests for the same item are
coalesced so a burst of clients does not multiply drive requests. After a
successful play, the next episode's link can be prefetched in the
background.

### 4.6 Discovery, subtitles, downloads, assistant

Discovery charts are read from a local cache and refreshed in the
background; library/subscription annotations are computed locally against
Emby and the subscription tables. Subtitle completion scans Emby media
streams and sidecar files for missing preferred-language subtitles,
searches the configured provider by TMDB id plus season/episode, rejects
episode mismatches outright, and writes the chosen subtitle beside the
media file (resolving STRM paths first). Download integration treats
qBittorrent as read-only except for the `tesee` category, and archives
completed downloads by hard-linking (or copying) them into the same
archiving pipeline used by the watcher, leaving originals seeding.

The AI assistant dispatches through a hard-coded tool registry. Read-only
tools (subscription status, missing episodes, playback records, point
balance, archive history) execute immediately. Write tools (create
subscription, trigger a poll, start subtitle completion) create a pending
action that only runs after explicit confirmation in the page, and the
outcome is recorded. There is no dynamic tool loading and no shell or
file-execution tool.

## 5. Storage design

- **One SQLite database** holds settings, tasks, history, subscriptions,
  candidates, unlock and transfer ledgers, playback records, caches, and
  audit rows. The database runs in WAL mode with a busy timeout, so the
  web layer and background threads share it safely.
- **Schema evolution is additive.** New tables and columns are added with
  idempotent migrations at startup; existing data is never rewritten in
  place by an upgrade.
- **Indexes follow the queries.** Status aggregation, history filtering,
  retry scheduling, unlock de-duplication, and playback statistics each
  have supporting indexes, verified with query-plan checks in tests.
- **Ledgers are append-only.** Unlock, transfer, archive, and playback
  history rows are records of what happened; corrections happen by adding
  new rows (for example a retry updates status fields but keeps the
  original unlock linkage), preserving an audit trail.
- **Settings have two tiers.** Plain settings are stored as text; secret
  settings are encrypted before storage (Section 6) and the store exposes
  only “is set” checks to the presentation layer.

## 6. Security design

### 6.1 Authentication

Tesee is single-user. The first visit creates the administrator account at
`/setup`; afterwards every page and API except the health check, login,
and setup requires a signed session cookie. Passwords are hashed with
Argon2id at the OWASP minimum recommended parameters (19 MiB memory, 2
iterations, parallelism 1, 16-byte salt, 32-byte hash). Hashing and
verification run in a thread pool so logins never block the event loop,
and older hashes are transparently re-hashed at current parameters after
a successful login.

### 6.2 Secret storage

Secrets (API keys, bot tokens, drive cookies/tokens, passwords) are
encrypted with Fernet (AES-128-CBC with HMAC) using a key file stored in
the data directory with owner-only permissions. Pages render secret
fields as “set / not set” and treat an empty submission as “unchanged”,
so a secret is never sent back to the browser. One stored secret is
shared by all modules that need it, avoiding divergent copies. Settings
export redacts secrets by default; an optional passphrase-encrypted
export derives its key with PBKDF2 and encrypts the secret payload.

### 6.3 Log redaction

All log output passes through a redaction filter installed on the root,
HTTP-client, and web-server loggers. It masks, among other things:
sensitive query parameters (`token`, `api_key`, `password`, `secret`,
session and signature values, drive link signatures), Telegram bot-token
path segments and bare bot tokens, `Authorization` and API-key header
values, cookie headers, passwords embedded in URLs, and sensitive keys in
JSON/dict-shaped text. Exception tracebacks are redacted too, because
HTTP client exceptions commonly embed full URLs. Redaction replaces
values with `***` while keeping key names and structure, and it is
idempotent. Error pages shown to users contain only a status code and
friendly text — never stack traces or internals.

### 6.4 Filesystem and action safety

- Archive targets are resolved and checked to stay inside the task's
  target root before any move; source cleanup only removes empty
  directories and never the watch root itself.
- STRM sync validates that media and STRM roots differ and are not nested,
  and that every write/delete lands inside the STRM root.
- Drive cleanup deletes only recycle-bin contents and empty folders under
  the chosen root, with previews, caps, and pre-delete re-checks.
- Subscription unlocking is gated and capped (see README Section 8), and
  every spend is ledgered with before/after balances.
- qBittorrent writes are limited to the `tesee` category and require
  confirmation; the service layer rejects writes to other categories even
  if the UI is bypassed.
- The AI assistant's tool allowlist is hard-coded; write tools require
  confirmation cards; there is no command-execution path.

### 6.5 Network posture

Tesee itself speaks plain HTTP and expects to sit behind your own
reverse proxy or on a trusted LAN for anything beyond local use. The
administration listener should not be exposed to the internet without
HTTPS and, ideally, an additional access control layer. The User Guide
covers reverse-proxy and HTTPS setups. Outbound requests go only to
user-configured services, with per-service rate limiting and bounded
retries with backoff.

## 7. Caching and performance design

Tesee targets modest hardware, so repeated work is moved out of the
request path:

- **Status aggregation cache.** The per-group status behind the status
  bar and sidebar is aggregated from many small queries, then cached in
  process for a few seconds with request coalescing, so the 30-second UI
  poll and first-page renders share one computation. Responses carry a
  strong ETag and support `304` replies.
- **Chart cache.** Discovery charts persist in SQLite with a success TTL
  and a short failure TTL that keeps stale entries visible while a
  background refresh retries. Page loads never wait on chart sources.
- **Metadata caches.** TMDB search results are cached in the database
  (positive results for days, empty results briefly, failures not at
  all). Emby item lookups use a short in-memory cache shared by playback
  resolution and annotations, with concurrent-request coalescing.
- **Direct-link cache.** Playback links are cached per item/drive until
  their configured expiry (capped at 24 h; Guangya keys are
  user-agent-independent); expired entries are pruned by index.
  Next-episode prefetch refreshes links before they expire during
  playback, and play records note cache hits.
- **Search index.** Media search runs on an in-memory index built in
  the background at startup (title prefix/substring plus pinyin
  initials), so hot searches answer in milliseconds; the first
  search after startup waits briefly for the initial build.
- **Static assets.** Versioned URLs with immutable year-long cache
  headers; HTML and JSON are never long-cached. Text responses are
  gzip-compressed above a small size threshold. Playback media streams
  bypass compression.
- **Connection reuse.** A shared HTTP client pool keeps connections to
  TMDB, Emby, and chart sources warm; long-lived media streams are
  deliberately kept outside that pool.
- **Startup staggering.** The web listener and health check start first;
  background schedulers begin after a configurable delay (30 seconds by
  default), avoiding a boot-time burst of scans before mounts and
  services are ready. Shutdown cancels pending delayed starts cleanly.
- **Bounded work.** Archive runs cap files per pass, sync and scan jobs
  persist progress incrementally, and list pages paginate on the server,
  keeping memory and latency predictable at large library sizes.

## 8. Scheduling design

Background work runs on in-process schedulers started by the application
lifespan:

| Job | Default rhythm | Notes |
|---|---|---|
| Archive watcher | Configurable poll interval | Stability-gated; bounded per run. |
| STRM sync | Per-task interval (0 = manual only) | Also triggered by covering archives. |
| Rapid transfer / cleanup | Per-task interval / daily time | Incremental; dry-run aware. |
| Subscription poll | Configurable (tens of minutes) | Manual trigger available. |
| Channel radar | Configurable (tens of minutes) | Feeds candidates into subscriptions. |
| Check-in | Daily at a configured time | Per source, recorded. |
| Transfer retries | Every minute for due retries | Exponential backoff, capped attempts. |
| Daily briefing | Daily at a configured time | Optional Telegram message. |
| Download completion watch | Configurable interval | Only `tesee`-category torrents. |
| Subtitle completion | Daily, off by default | Capped per day, rate-limited. |

A master switch can pause the subscription scheduler family without
affecting archiving or playback. Manual triggers go through the same code
paths as scheduled runs, so behaviour is identical and equally audited.

## 9. Failure handling

- **Per-item isolation.** A single bad file, candidate, or subtitle never
  aborts a whole run; failures are recorded with reasons and the run
  continues.
- **Degrade, don't break.** If a chart source, Emby, or a drive is
  unreachable, the affected card or feature shows its unavailable state
  while the rest of the application keeps working. Status polling keeps
  the last good values on transient errors.
- **Restart safety.** Runs left in a “running” state by a process exit
  are detected and marked failed on next start; incremental state (file
  stability, rapid-transfer progress, transfer retries) survives restarts
  because it lives in the database.
- **Retries with backoff.** Network calls retry a bounded number of times
  with increasing delay; transfer retries persist their schedule, so a
  restart does not lose or duplicate them.
- **Idempotency where it matters.** STRM reuse, candidate upserts,
  unlock de-duplication, and transfer idempotency keys are all designed
  so re-running a step converges instead of duplicating effects.

## 10. Testing design

The test suite is fully mocked: external services are replaced with fake
transports and fixture payloads, so tests run offline with placeholder
credentials. Coverage follows the risk areas: filename parsing and
recognition scoring, archive path safety, STRM reuse/orphan rules,
rapid-transfer hashing and code round-trips, subscription gating
semantics (including “0 means paused”), candidate scoring and retry
behaviour, playback redirect/fallback decisions, settings
export/import/rollback, log-redaction patterns, and UI structure
guarantees (navigation groups, status bindings, branding). Protocol-level
helpers are locked with known-answer vectors computed independently in
the tests.

## 11. Known limitations

- Recognition quality depends on filename quality; very obscure titles
  can remain unmatched until renamed or annotated with a TMDB marker.
- STRM sync is a full scan (no incremental index), so very large STRM
  trees take minutes per run on slow mounts; runs are backgrounded and
  coalesced, but they are not instant.
- Subtitle completion can only write where the media directory is
  writable; read-only mounts record failures instead.
- Missing-episode expectations come from TMDB, so unaired episodes of
  ongoing series appear as missing until they air.
- Cloud-drive and resource-source integrations depend on those services'
  behaviour; session expiry and upstream changes surface as “not signed
  in” or failed-connection states that need a fresh login or a code
  update.
- Direct-link playback accelerates STRM items on supported drives;
  other items play from local files through the media server.

## 12. Round 3: observability, security, backup, themes, and CI

Round 3 (v1.0.0) added production-hardening features without changing the
core pipelines:

- **Connection pooling**: the playback proxy's upstream requests go
  through the shared HTTP pool (`app/http_pool.py`, streaming via
  `aiter_bytes`); the synchronous 115 client reuses one session and is
  normalised onto `to_thread`; AI, notifications, subtitles, and the
  assistant share the same pool.
- **Slow-request observability** (`app/perf.py`): an ASGI middleware
  times every request; requests slower than 2 s are recorded in the
  `slow_requests` table (query strings are never stored).
  `GET /api/perf-summary` reports the last hour's request count, average
  latency, and slowest paths; the dashboard system card shows the
  slow-request count, and Settings → System carries a performance panel.
- **Live container resources**: Docker stats are merged into the system
  card (15-second cache) with per-container CPU/memory percentages;
  memory above 90 % counts as abnormal. Without a Docker socket the
  section degrades away silently.
- **Playback prefetch**: after a successful play, the next episode's
  direct link is prefetched into the link cache in the background
  (`prefetch_next_episode`, on by default); playback records mark
  `prefetch_hit` so the effect is measurable.
- **Login rate limiting and server sessions** (`app/security.py`): five
  failed logins from one IP lock it for 10 minutes (persisted in
  `login_attempts`, audited; the client IP prefers
  `CF-Connecting-IP`, then `X-Forwarded-For`). Sessions are stored in
  the `sessions` table with a 30-second validation cache; the security
  settings list sessions and can revoke them, and changing the password
  invalidates other sessions. Cookies issued before this change carry
  no session id and require one fresh login.
- **Security headers**: page responses send `X-Content-Type-Options:
  nosniff`, `Referrer-Policy`, `X-Frame-Options`, and a tightened CSP
  (`script-src` still allows inline scripts for the existing inline
  snippets; everything else is locked down).
- **Backup and restore** (`app/backup.py`): a `.tesee-backup` package
  bundles a consistent SQLite snapshot, a redacted settings export, and
  a manifest; with a backup passphrase set, the whole package is
  encrypted (PBKDF2 + Fernet). Restoring snapshots the current data
  first. An automatic backup runs daily at 03:30 and keeps the last 7
  copies; without a passphrase the package is plaintext and the UI says
  so. The system card shows the last backup time.
- **Global search** (`app/search.py`): `GET /api/search` returns grouped
  results across subscriptions, archive history, tasks, settings, and
  playback records; the top-bar search box debounces input and supports
  keyboard navigation.
- **Themes and shortcuts**: dark/light themes cover the whole UI via
  CSS variables (a test asserts no hard-coded colours remain); the
  preference lives in `localStorage` plus a cookie read before first
  paint, and syncs through `GET/POST /api/prefs/theme`. Shortcuts:
  `g d` / `g s` / `g p`, `/`, and `?` for the help overlay; they never
  fire while typing in form fields.
- **Versioning and CI**: `__version__` is `1.0.0` (shown in the footer
  and system card); `CHANGELOG.md` is bilingual and follows Keep a
  Changelog with Semantic Versioning. GitHub Actions runs the full
  pytest suite on Python 3.12 (`.github/workflows/ci.yml`, including
  workflow-YAML validation) and, on `v*` tags, builds and publishes
  `linux/amd64` + `linux/arm64` images to GHCR
  (`.github/workflows/docker.yml`).

## 13. Media server and API-native operation (v1.3.0)

The media server (`app/mediaserver/`) is a self-contained Emby-protocol
implementation. Items live in `ms_*` tables; persons reuse the item table
with `type='person'` and link through `ms_item_people`, so Emby `People`
arrays, `/Persons` search, and person filmographies share one model.
Libraries carry a JSON list of root paths; the scanner runs a per-root
pipeline (list → upsert) and finalises deletions only after all roots,
so cross-root series merge correctly and a failed root never deletes
stock. Drive-API roots (115, Guangya) list through the drives' APIs
with per-directory snapshot caches: a directory whose version signal
(or, when the API reports no signal, entry signature) is unchanged is
reused with zero requests; snapshots force a re-list after 30 days,
and no-signal directories re-list after one hour. API roots require
two consecutive absences before an item is deleted.

Playback reuses the proxy's direct-link drivers: `PlaybackInfo`
pre-resolves the current and next episode into the link cache, and the
stream endpoint answers 302 to the drive CDN, so video bytes never
transit the NAS. Archiving mirrors the same API-native design: the
115/Guangya archive paths list, move, rename, and verify through the
drives' APIs (writing the STRM locally first and rolling it back on
failure), the staging uploader rapid-uploads organised downloads from
a local folder, and the archive trigger polls drive APIs for changes
when no mount exists. Resource-site direct transfer resolves a link,
slug, or post text to a candidate, gates unlocking on a configurable
point cap, and reuses the transfer engine and archive trigger.

Image handling stores TMDB artwork at display sizes (poster w500,
backdrop w1280, stills w300; a compact w342/w780 tier is available),
optionally converts to WebP when smaller, and can scan for and delete
orphan image files with an on-disk manifest. The license gate gains a
`media` feature bit; license mode is decided only by constructor
parameters — the former environment-variable bypass was removed.
