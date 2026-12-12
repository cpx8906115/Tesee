# Tesee

> 中文说明：[README.zh-CN.md](README.zh-CN.md) · Design doc: [DESIGN.md](DESIGN.md) · Changelog: [CHANGELOG.md](CHANGELOG.md)

Tesee is a self-hosted personal media automation tool. A single container runs the whole pipeline: discover charts → subscriptions / PT downloads → cloud-drive transfer → archive & rename + STRM generation → built-in media server (Emby protocol) with direct-link playback. Current version: **v1.8.3**.

**License**: a built-in community license — an offline Ed25519-signed token ships with the program. It is permanent, full-featured, and not bound to any machine. No activation, and Tesee never contacts a license server. The Settings → License section only shows the built-in license status.

## Features

- **Discover**: TMDB charts plus Douban hot/new/top-rated boards, annotated with in-library / already-subscribed state, one-click subscription.
- **Subscriptions**: four sources polled in priority order (HDHaven, RE0, JYing, Telegram channel radar), candidates matched against missing episodes and ranked by score. Point unlocks are gated (see below); after unlocking, transfers run automatically — 115 transfers always land in the root-level `sylink` folder, Guangya transfers feed into the archive pipeline. Includes rules, missing-episode scan, transfer retries, a daily briefing, and Telegram notifications / forwarded-link transfers.
- **PT**: NexusPHP site management (cookies stored encrypted), multi-site search (free-first ranking), one-click push to qBittorrent, PT subscriptions (greedy missing-episode coverage, free-leech bonus, minimum seeders), and daily auto check-in.
- **Daily check-in**: cloud-drive sources and PT sites have separate schedules, both customizable on the check-in page itself (defaults 06:13 for cloud sources, 07:30 for PT; changes take effect within ~30 seconds, no restart). "Already checked in" replies count as success; a site that succeeded today is not retried, and genuine failures retry at most 3 times a day. One status card per site.
- **Archive**: watch folder → filename recognition (SxxExx / EPxx / episode markers / year, TMDB matching, AI assist on low confidence) → rename into the library and generate STRM files → refresh notification + Telegram push. Category rules, dry-run preview, history with retry, and a recognition test page (rule / AI / TMDB side by side). Both 115 and Guangya support API-mode archiving.
- **STRM sync**: recursive mirroring into STRM files, metadata copy (nfo/images/subtitles), orphan STRM cleanup. Existing STRM files that already point at the same source are reused untouched; orphan detection is based on whether the source a STRM points to still exists. Manual runs, interval scheduling, and auto-trigger after successful archiving.
- **115 rapid transfer (秒传)**: QR-code login (WeChat mini-program slot, does not kick other sessions; cookie stored encrypted); rapid tasks (streaming SHA1/preid hit check, optional chunked upload on miss, incremental skip, dry-run hit-rate only); rapid-code export/import (`filename|size|sha1|preid` or `115://` form); cleanup tasks (recycle-bin emptying + empty-folder cleanup, preview counts first, per-run delete cap, re-check before deleting). Four in-page tabs: tasks / codes / cleanup / 115 account.
- **Downloads**: qBittorrent tasks filtered by status category; tasks added by Tesee carry the `tesee` category. One-click cleanup of completed tasks (removes the qB task record only, files are kept). Completed downloads can be archived automatically.
- **Subtitle completion**: scans for missing subtitles and fills them via OpenSubtitles with exact tmdb_id + season/episode matching (your own Api-Key required; downloads need an account). Optional daily auto-completion.
- **Built-in media server**: Emby-protocol compatible, listens on port 8140, playback via 115/Guangya direct links (302), no transcoding. Multi-version merging (the same episode/movie from two sources appears once, with all versions listed as MediaSources); real media-stream info (imported / ffprobe-probed, filename parsing as fallback); responsive WebP poster tiers (`?w=185|342|780`) and orphan-image governance; web library browsing with an HTML5 player (resume, subtitles); Emby data migration supported (see below).
- **Play records / direct-link cache**: play records note cache hits; direct-link cache TTL is capped at 24 h, and next-episode prefetch keeps links alive during binge playback.
- **Assistant**: AI chat (OpenAI-compatible API) with a hard-coded tool whitelist — read-only tools run directly, write tools produce a confirmation card and only run after you confirm on the page. Falls back to keyword routing when no AI is configured.
- **UI & security**: single-user login (argon2) with 30-day "remember me"; secrets encrypted at rest and never echoed in pages or logs (a log-redaction filter is the safety net); dark/light themes, global search, keyboard shortcuts, mobile drawer navigation, PWA offline page; a global-log page aggregating every subsystem's records with one-click application-log cleanup plus retention-based auto-cleanup, and backup/restore (daily auto-backups, 7 kept, optional passphrase encryption).

### Unlock gate semantics

- Main gate: if `auto_unlock` is off, or either `unlock_daily_max` / `unlock_max_per_run` is 0, unlocking is paused (0 means paused, never unlimited). Manual unlocks obey the same gate. It is off by default — set a point budget before enabling.
- Direct unlock (one-tap unlock-and-transfer from Telegram/web): HDHaven and RE0 each have a per-item point cap (`hdhaven_direct_max_points` / `re0_direct_max_points`). The default 0 means only free candidates unlock automatically; anything above the cap needs manual confirmation.

## Navigation

Five sidebar groups plus a standalone Settings entry:

| Group | Pages |
|---|---|
| Overview | Dashboard / Discover / Library |
| Tracking | Subscriptions / PT / Check-in / Records |
| Archive | Archive tasks / History / Downloads / Subtitles / Recognition test |
| Playback | Play records / Direct-link cache / Media server |
| Tools | STRM sync / 115 rapid / Global logs / Assistant |
| (standalone) | Settings |

In-page tabs: 115 rapid (tasks / codes / cleanup / 115 account); Subscriptions (subscriptions / rules / missing-episode scan / radar / tracking settings); PT (search / subscriptions / site settings); Records (transfers / unlock log); global logs live under Tools → Global Logs (`/logs`), aggregating app, tracking, archive, download, check-in, PT, rapid/sync, subtitle, playback and system/slow-request records (one-click clear only clears application logs). The sidebar collapses to an icon rail on desktop and becomes a drawer on mobile (≤860px). The top bar shows live status badges (points, today's plays and direct-link hit rate, pending count, drive login state), refreshed every 30 seconds.

## Settings

The main settings page `/settings` is grouped by anchors: Common (drive accounts, media server) / Notifications / Media server (TMDB, AI, playback) / Drives & transfer (archive triggers, staging, downloader) / System & maintenance (account & security, license, system). Subscription settings live in the Subscriptions tab (`/tesee/subs/settings`), PT site settings in the PT tab (`/pt/settings`), and check-in times on the check-in page. Legacy settings URLs redirect, so old bookmarks keep working.

Secret fields (API keys, bot tokens, drive cookies/tokens, passwords) are always stored encrypted, shown only as "set", and left unchanged when submitted empty. Each secret is stored once and shared across archive / tracking / playback (TMDB, Telegram, the 115 session, …).

## Run locally

```bash
python3 -m venv .venv && .venv/bin/pip install -r requirements.txt
MYMEDIA_DATA_DIR=./data .venv/bin/uvicorn app.main:app --host 0.0.0.0 --port 8120
```

Open http://127.0.0.1:8120 — first visit goes to /setup to set the admin password, then fill in the TMDB API key (required), AI gateway (optional), and Telegram (optional) in Settings. The media server listens on 8140 by default.

## Docker

```bash
docker compose up -d --build
```

Default ports: 8120 (admin) + 8140 (media server); data lives in ./data. On a NAS, mount your media paths into the container, e.g.:

```yaml
volumes:
  - ./data:/data
  - /path/to/cloudnas:/CloudNAS
  - /path/to/media:/media
```

Task directories (watch / target / STRM) are container-internal paths.

## 镜像拉取 (Image pull)

Release images are published to GitHub Container Registry (GHCR) for `linux/amd64` and `linux/arm64`, built automatically on `v*` tags:

```bash
docker pull ghcr.io/cpx8906115/tesee:latest
# or a pinned version
docker pull ghcr.io/cpx8906115/tesee:v1.8.3
```

In compose, replace `build: .` with the image reference; ports, volumes, and environment stay the same:

```yaml
services:
  mymedia:
    image: ghcr.io/cpx8906115/tesee:latest
    container_name: Tesee
    restart: unless-stopped
    ports:
      - "8120:8120"
      - "8140:8140"
    volumes:
      - ./data:/data
      - /path/to/cloudnas:/CloudNAS
      - /path/to/media:/media
```

## Workflow

1. In Settings, fill in the TMDB API key; add the AI gateway if you want AI assist / the assistant; bind drive and source accounts (115 QR login, Guangya, HDHaven/JYing/RE0, PT site cookies).
2. Archive: create a task with watch/target/STRM folders (new tasks start disabled + dry-run), run "scan now" and check the preview on the History page, then turn dry-run off and enable. Use the recognition test page for misidentified names; failed records can be retried from History.
3. STRM sync: create a sync task with media and STRM folders, rehearse first and check the stats (reused/created/updated/orphans), then enable for real. Interval is in minutes (0 = manual only); successful archiving auto-triggers covering sync tasks.
4. Subscriptions: one-click from Discover, or search TMDB on the Subscriptions page. The unlock gate is off by default — set your point budget in tracking settings before enabling `auto_unlock` with per-run/daily caps. Check-in times are set on the check-in page.
5. PT: add sites (URL + cookie) in PT site settings, search across sites and push to qB, or create PT subscriptions to fill missing episodes automatically.
6. 115 rapid: log in via QR on the account tab; run a new rapid task in dry-run first to see the hit rate, then switch to real runs. Export/import rapid codes on the codes tab; preview cleanup counts before enabling daily cleanup.
7. Media server: add a library pointing at your STRM tree in Settings and scan it, create a media user, then point your player (SenPlayer, Infuse, or any Emby-protocol client) at `http://<host>:8140` and log in as the media user — or just play from the web Library page.

### Migrating from Emby

1. Stop Emby (or at least make sure its database is not being written), copy Emby's `config/data/library.db` to `emby-import/library.db` in the Tesee data directory (`/data/emby-import/library.db` in the container). For artwork, also copy Emby's `metadata` folder to `emby-import/metadata` (or mount it read-only and enter the real path in the form).
2. In Settings → Media server → Emby migration, run "preflight (dry-run)" first and review the report (items per library, play states, image hit rate, unmapped list, warnings). Preflight writes nothing.
3. Run the real import (background job, progress refreshes on the page). Imported users have no password — set one under Media users. For items missing artwork, run one library scan to backfill TMDB images.
4. Point players at port 8140; once verified, retire the old Emby.

## Themes, global search, shortcuts

- **Themes**: toggle dark (default) / light from the top bar; the preference is stored in `localStorage` (`tesee-theme`) and mirrored to a cookie, read before first paint to avoid flashing.
- **Global search**: typing in the top bar debounces 250 ms, then queries `GET /api/search?q=`; results are grouped (subscriptions / archive / tasks / settings / playback) in a dropdown — `↑`/`↓` to select, `Enter` to jump, `Esc` to close; collapses to an icon on mobile. Library search also matches pinyin initials (e.g. `dxsmr`).
- **Shortcuts**: `g` then `d` dashboard, `g` then `s` settings, `g` then `p` play records, `/` focus search, `?` shortcut help. Shortcuts do not fire while typing in inputs/textareas.

## Tests & CI

```bash
.venv/bin/python -m pytest -q
```

Tests are fully mocked — no network, no real credentials. GitHub Actions: push/PR runs CI (full pytest on Python 3.12 + workflow YAML check); `v*` tags build multi-arch images and push them to GHCR.

## Notes

- Never run two archiving tools against the same folder at the same time (they will fight over files); preview new tasks with dry-run before enabling.
- The data directory contains `secret.key` — keep it with your backups (losing it means re-entering stored secrets). Backup packages without a passphrase are plaintext snapshots and are labeled as such in Settings.
- The media server does no transcoding: your player must direct-play the source codecs. Direct links come from 115/Guangya, so drive throttling can affect startup (mitigated by the direct-link cache and next-episode prefetch).
