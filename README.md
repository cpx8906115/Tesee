# Tesee

[English](README.md) · [简体中文](README.zh-CN.md) · [User Guide](docs/USER_GUIDE.md) · [Architecture](DESIGN.md)

## 1. Overview

Tesee is a self-hosted, single-user media automation tool for a personal media library. It brings archiving, STRM synchronisation, cloud-drive transfer, subscription tracking, Emby playback proxying, and a built-in Emby-compatible media server into one web application, so a typical personal workflow — *discover → obtain → archive → generate STRM → play* — can be managed from a single dashboard.

Tesee is designed for a home server, NAS, or small VPS. It stores its data in a local SQLite database, encrypts secrets at rest, and runs as a single container with three HTTP listeners: an administration UI, an Emby playback proxy, and the built-in media server. It is a personal-learning project; see [Section 14](#14-acknowledgements-disclaimer-and-license) for the disclaimer.

> This README contains no screenshots. The interface is described in words in [Section 9](#9-user-interface-tour). For step-by-step operating detail, see the [User Guide](docs/USER_GUIDE.md).

## 2. Features

### 2.1 Archiving

- Watch folders are polled for new video files. A file is only processed after its size and modification time are stable across two scans, so partially written files are not archived early.
- Filenames are parsed by rules (`SxxExx`, `EPxx`, episode markers, year, release-group stripping), then matched against TMDB. A folder or file name that already carries a `{tmdb-123456789}` marker is trusted directly.
- When rule-based matching is not confident enough and AI assistance is enabled for the task, an OpenAI-compatible model is asked to parse the filename into structured fields, and TMDB is searched again.
- Matched files are renamed into a predictable layout such as `Example Title (2024) {tmdb-123456789}/Season 1/Example Title.S01E01.mkv`, and a `.strm` file pointing at the archived file is generated for Emby.
- Conflicts are skipped, never overwritten. Every outcome (success, skip, failure, dry-run, unmatched) is recorded in history, and failed items can be retried.
- New tasks start disabled and in dry-run mode: the first scan only previews recognition results and target paths without moving any file.
- A recognition test page shows the rule result, the AI result, and the TMDB result side by side for any filename you type in.

### 2.2 STRM synchronisation

- A sync task recursively scans a media directory and mirrors it as `.strm` files (each containing the absolute path of the source file), optionally copying metadata such as `.nfo`, images, and subtitles.
- Existing STRM files whose contents already point at the same source file are reused as-is and counted separately; they are not rewritten.
- Orphan cleanup is based on what a `.strm` file points to: a STRM is only removed when the source it references no longer exists. Only `.strm` files are ever deleted by cleanup.
- Sync tasks can run manually, on an interval, or automatically after a successful archive that covers the synced directory. Each run records counts and per-file errors.

### 2.3 115 rapid transfer (instant upload)

- Log in to 115 by QR code; the session is stored encrypted and shared by rapid transfer, subscription transfer, and direct-link playback.
- A rapid-transfer task scans a source directory, computes SHA-1 hashes in a streaming fashion, and checks whether 115 already holds the same content. Hits complete instantly; misses can fall back to a normal chunked upload if you enable it.
- Directory structure is preserved on the 115 side. Unchanged, already-processed files are skipped on later runs. Dry-run mode only reports the hit rate.
- Rapid codes (`filename|size|sha1|preid`, or the `115://` form) can be generated, exported, and batch-imported into a target folder.
- A cleanup task can empty the 115 recycle bin and remove empty folders under a chosen root, with a preview, a per-run deletion cap, and a re-check immediately before each deletion.

### 2.4 Subscription tracking

- Subscribe to a movie or series by searching TMDB and picking a result, by one-click import from your Emby library, or by entering identifiers manually.
- Tesee polls the resource sources you configure, matches candidates against your rules (quality floor, subtitle requirement, episode range, per-episode point cap), and explains for each candidate why it matched or did not.
- Owned and missing episodes are tracked per subscription. Only missing episodes are considered for unlocking and transfer.
- When several candidates cover the same episode, they are ranked by a configurable score (resolution, subtitles, size, source priority).
- Transfers go to the cloud drive you bound (115, Guangya, or 123). Failed transfers retry with exponential backoff up to a configurable limit, without unlocking — and therefore without spending points — a second time.
- Supporting tools include a channel radar, daily check-in where supported, a missing-episode library scan with CSV export, and a daily briefing message.

### 2.5 Emby reverse proxy and direct links

- A second listener acts as a reverse proxy in front of your Emby server. Emby clients connect to Tesee instead of Emby directly.
- For STRM items backed by a supported cloud drive, Tesee resolves a direct link and answers with an HTTP 302 redirect, so the client streams from the drive. If a direct link cannot be obtained, playback falls back to proxying through Emby.
- Direct links are cached for a configurable period. For drives whose links are bound to the requesting user-agent, the proxy can fetch links using the playback client's own user-agent (recommended) or a fixed one.
- Playback records show each attempt, its result, and whether a direct link was used. See [Section 7](#7-emby-reverse-proxy-client-setup) for client setup.

### 2.6 Discovery charts, subtitles, and downloads

- Discovery pages show 17 chart boards (TMDB movies and series, plus Douban boards where available) with roughly 60–100 items each, refreshed in the background every 10 minutes. Items already in your library or already subscribed are marked, and any item can become a subscription in one click. Chart data is cached locally and refreshed in the background, so the page stays responsive.
- Subtitle completion scans your Emby library for episodes missing your preferred subtitle language, searches a configured subtitle source (OpenSubtitles, using your own API key), matches strictly by season and episode, and writes the subtitle next to the media file. A daily automatic run is available and is off by default.
- qBittorrent integration lists your torrents read-only by default. Torrents added by Tesee are tagged with the `tesee` category; only those can be paused, resumed, or deleted from Tesee, after an explicit confirmation. Optionally, completed `tesee` downloads are hard-linked (or copied) into the archiving pipeline while the original keeps seeding.

### 2.7 AI assistant

- An in-app assistant answers questions about your subscriptions, missing episodes, playback records, point balance, and archive history.
- The assistant uses a hard-coded tool allowlist. Read-only tools run directly. Anything that changes state — creating a subscription, triggering a poll, starting subtitle completion — only produces a confirmation card; nothing happens until you confirm it in the page.
- If no AI model is configured, or a model call fails, the assistant falls back to keyword routing for common requests. Conversation history is stored locally.

### 2.8 Built-in media server and cast metadata

- A built-in media server (port 8140) speaks the Emby protocol, so SenPlayer, Infuse, and Emby clients can connect directly without a separate Emby server. It covers authentication, libraries with multiple root paths (for example a 115 tree and a Guangya tree merged into one library), item queries, resume/next-up, images, subtitles, and direct-link 302 playback. A web poster wall with detail and playback pages is included, and an importer migrates an existing Emby library (items, play states, intro markers, images) in one pass.
- Scraping fills title, synopsis, year, rating, genres, poster/backdrop (stored at display sizes), and cast/crew from TMDB: top-billed cast plus directors, writers, creators, and producers. Item details expose Emby-style `People`, episodes inherit their series' people, and person pages list filmographies. Existing libraries backfill in the background.
- Scanning and archiving run over the 115 and Guangya APIs with per-directory snapshot caches, so no FUSE mount is required: unchanged subtrees are skipped with zero requests, downloads organised into a local staging folder are rapid-uploaded automatically, and archive triggering polls the drive APIs. Scheduled incremental scans run every 6 hours by default.
- Archive completion notifications are grouped per series/season or film and sent as a poster photo with a rich caption over Telegram, falling back to plain text if needed. Image maintenance (orphan cleanup, WebP conversion, compact size tier) and log/data cleanup live in the Settings Center.
- The media server has a dedicated admin panel (sidebar "Media server", path `/media-server`): library root editing and one-click scans (per library or all, with live progress), cast backfill progress, playback activity (recent plays, resume), media user and API key management, and image maintenance entry points on one page. Configuration stays in the Settings Center's media-server section, with links both ways. Poster-wall and home responses carry a 30-second cache, detail queries are batched, and images use 7-day cache headers with 304 revalidation, so large libraries browse more responsively.

### 2.9 PT sites and additional sources

- A built-in PT module manages NexusPHP sites you configure (cookies encrypted at rest): multi-site search with free-first ranking, one-click push to qBittorrent under the `tesee` category, PT subscriptions that compute missing episodes against the local library and TMDB totals with greedy episode coverage, and daily automatic check-in per site (only failures notify). No site domains are baked in.
- Subscription sources include RE0 （影巢） alongside the existing points-based sources, sharing the same unlock gating, points ledger, transfer engine and daily check-in. 115 accounts also get an automatic daily points check-in.
- The built-in media server exposes real media streams (imported from an existing Emby library, then lazily probed with ffprobe), merges multi-drive copies of the same episode or movie into one item with selectable sources, and generates a 2×2 poster-montage cover per library. Playback through the media server feeds the dashboard play statistics.

### 2.10 Themes, global search, and keyboard shortcuts

The top bar offers a dark/light theme toggle (the preference is stored in the browser with a cookie fallback and read before first paint to avoid flashing), a global search box (debounced requests with results grouped across subscriptions, archives, tasks, settings, and playback, with keyboard navigation), and keyboard shortcuts (`g d` dashboard, `g s` Settings Center, `g p` playback records, `/` focuses search, `?` opens the shortcut help overlay; shortcuts never fire while typing in inputs).

## 3. Architecture at a glance

Tesee is a single Python application (FastAPI) with background schedulers running in the same process. All state lives in one SQLite database under the data directory; secrets are encrypted with a key file kept beside the database.

```text
Browser / Emby client
        |
        +-- :8120  Administration UI (login, dashboard, settings, tasks)
        |
        +-- :8131  Emby playback proxy (direct-link 302 or proxied fallback)
        |
   Tesee process
        +-- Archiving: watcher -> recognition (rules -> TMDB -> optional AI) -> rename + STRM
        +-- STRM sync engine
        +-- 115 rapid-transfer engine
        +-- Subscription engine (polling, rules, unlock audit, transfer, retry)
        +-- Discovery / subtitles / downloads / assistant
        +-- Schedulers (polling intervals, check-in, briefings)
        |
   SQLite database + encrypted settings (data directory)
        |
   External services you configure: TMDB, Emby, qBittorrent,
   cloud drives (115 / Guangya / 123), resource sources,
   an OpenAI-compatible AI endpoint, Telegram (optional)
```

Key design choices, in brief: dry-run before any destructive action; unlock gating that defaults to paused; secrets that are never echoed back to the page or written to logs in plain text; and caching of status and chart data so routine page loads stay cheap on low-power hardware. The full design is documented in [DESIGN.md](DESIGN.md).

## 4. Quick start

### 4.1 Run with Docker Compose (recommended)

Prerequisites: Docker with the Compose plugin, and a host directory for Tesee's data.

```bash
git clone <repository-url> tesee
cd tesee
docker compose up -d --build
```

Then open `http://localhost:8120` in a browser.

The default Compose file publishes two ports and mounts a data directory:

| Port | Purpose |
|---|---|
| `8120` | Administration UI and API |
| `8131` | Emby playback proxy listener |

| Mount | Purpose |
|---|---|
| `./data:/data` | Database, encryption key, and runtime state. Back this up (see the User Guide). |
| your media paths | Add your own mounts so tasks can see your files, for example `/srv/media:/media` and `/srv/cloud/115:/media/115`. Paths entered in tasks are paths **inside** the container. |

Adjust the volume paths in `docker-compose.yml` to match your host before the first real run. A health check is built in: `GET http://localhost:8120/healthz` should return a healthy response once the container is up. Background schedulers start after a short delay so the web UI and health check come up first.

### 4.2 First-time setup

1. Open `http://localhost:8120`. On first visit you are redirected to `/setup`.
2. Choose an administrator username and a password of at least 8 characters. This creates the single local account; there is no public registration.
3. After signing in, activate your license first (see [Section 13](#13-licensing-from-v110)), then open **Settings** (`/settings`) and complete the configuration checklist shown at the top of the page. At minimum, set a TMDB API key under *Media services*.
4. Bind at least one cloud drive under *Cloud drive accounts* if you plan to use rapid transfer, subscription transfer, or direct-link playback (see [Section 6](#6-cloud-drive-binding)).
5. Create your first archive task in dry-run mode, run a manual scan, and check the preview in History before enabling real archiving.

### 4.3 Run without Docker (development)

```bash
python3 -m venv .venv
.venv/bin/pip install -r requirements.txt
MYMEDIA_DATA_DIR=./data .venv/bin/uvicorn app.main:app --host 0.0.0.0 --port 8120
```

Open `http://127.0.0.1:8120` and follow the same first-time setup. The playback proxy listener (8131) starts with the application when a playback server is configured.

## 镜像拉取 / Pull the prebuilt image (GHCR)

Release images are published to the GitHub Container Registry (GHCR) for `linux/amd64` and `linux/arm64`. Pushing a `v*` tag (for example `v1.0.0`) makes GitHub Actions build and publish them automatically:

```bash
docker pull ghcr.io/cpx8906115/tesee:latest
# or pull a specific version
docker pull ghcr.io/cpx8906115/tesee:v1.5.0
```

With Compose, replace `build: .` with the image reference (ports, volumes, and environment stay the same):

```yaml
services:
  tesee:
    image: ghcr.io/cpx8906115/tesee:latest
    container_name: Tesee
    restart: unless-stopped
    ports:
      - "8120:8120"
      - "8131:8131"
      - "8140:8140"
    volumes:
      - ./data:/data
      - /srv/media:/media
```

The current version is v1.5.0 (shown in the footer and on the dashboard system card; see [CHANGELOG.md](CHANGELOG.md) for changes).

## 5. Configuration: the Settings Center

All configuration lives on one page, `/settings`, organised into eight groups. An anchor bar at the top jumps between groups, a search box filters settings by keyword, and a completion checklist shows what is still missing. Secret fields (API keys, tokens, cookies, passwords) are stored encrypted, are shown only as “set / not set”, and are left unchanged when submitted empty. One copy of each secret is shared by every module that needs it — for example, the TMDB key, the Telegram bot, and the 115 session are configured once and reused everywhere.

| # | Group | Anchor | What you configure |
|---|---|---|---|
| 1 | Account & security | `/settings#security` | Administrator username and password change; login rate limiting (5 failures from one IP locks it for 10 minutes); server-side session list with sign-out (changing the password invalidates other sessions). First-time password setup happens at `/setup`. |
| 2 | Cloud drive accounts | `/settings#pan-accounts` | 115 (QR login), Guangya (SMS or QR login), and 123 (QR, SMS, or password login) sessions; resource-source accounts (a points-based resource site accessed via OPENAPI, and Juying) with a “test connection” action for each. |
| 3 | Media services | `/settings#media` | TMDB API key (required for recognition and discovery); optional AI gateway (base URL, model, API key) using an OpenAI-compatible chat API; Emby server URL and API key. |
| 4 | Downloader | `/settings#downloader` | qBittorrent connection (URL, username, password); whether completed `tesee`-category downloads are archived automatically; subtitle completion (OpenSubtitles API key and optional account credentials, preferred languages, daily-run switch and caps). |
| 5 | Notifications | `/settings#notify` | Telegram bot token and chat ID (for example `123456789`), optional allowlist of Telegram user IDs for bot commands, per-event notification switches (archive, unlock, transfer, new candidate, subtitle, download, library scan, playback), a test-send button, and the daily briefing time. |
| 6 | Playback | `/settings#playback` | Direct-link cache lifetime, user-agent strategy (`client` recommended, or `fixed` with a fixed UA string), the minimum interval between cloud-drive requests, and the playback prefetch switch (after a successful play, the next episode's direct link is prefetched in the background). The playback proxy server entries themselves are managed on the Playback page (`/playback`). |
| 7 | Subscriptions | `/settings#subs` | Unlock gating (`auto_unlock`, per-run cap, daily cap, per-item point cap); candidate scoring weights and source priority; transfer retry limits and backoff; radar channels; check-in switch and time; polling intervals. |
| 8 | System | `/settings#system` | Archive polling interval and maximum files per run; the master switch for subscription schedulers; log level and retention days; data backup (export/restore and daily automatic backups); and the performance panel (requests in the last hour, average latency, slow requests). |

Older bookmarks still work: legacy settings URLs redirect (HTTP 303) to the matching group above, preserving status messages.

Settings can be exported and imported from the Settings Center. Exports redact secrets by default, or encrypt them with a passphrase you choose; imports validate every item, take an automatic snapshot first, and can be rolled back. Details are in the [User Guide](docs/USER_GUIDE.md#6-settings-export-import-and-rollback).

**Backup and restore** (Settings → System): export a `.tesee-backup` package in one click (a consistent database snapshot plus a redacted settings export and a manifest; set a backup passphrase to encrypt the whole package). Restoring takes an automatic snapshot of the current data first, and a daily automatic backup runs at 03:30 keeping the last 7 copies. Backups do not include `secret.key` — keep the data directory safe separately (see the backup chapter of the User Guide).

**Security**: failed logins are rate-limited per IP; sessions are stored server-side and can be reviewed and revoked under Account & security; page responses carry security headers (`X-Content-Type-Options`, `Referrer-Policy`, `X-Frame-Options`, and a tightened CSP).

**Performance panel** (Settings → System): requests slower than 2 seconds are recorded automatically, and the panel shows the request count, average latency, and slowest requests of the last hour; the dashboard system card mirrors the slow-request count, live container CPU/memory usage, and the time of the last backup.

## 6. Cloud drive binding

Bind drives under **Settings → Cloud drive accounts** (`/settings#pan-accounts`). Each drive keeps one session, shared by every feature that uses it. Sessions are stored encrypted; signing in again replaces the previous session.

| Drive | Login methods | Notes |
|---|---|---|
| 115 | QR code | Start the QR login, scan the code with the 115 app, and wait for the page to confirm. The QR flow uses a slot that does not kick out your other 115 sessions. The same session serves rapid transfer, subscription transfer, and direct-link playback. |
| Guangya | SMS code or QR code | For SMS: enter your mobile number, request a code, then enter the code to finish. QR login is also offered. The same session serves transfer and direct-link playback. |
| 123 | QR code, SMS code, or account password | Use whichever method the page offers for your account. The session serves subscription transfer. |

Resource sources used by subscriptions are bound in the same group: a points-based resource site (OPENAPI integration; application key plus account authorisation) and Juying (account login). Use **Test connection** after binding to confirm each account works before enabling any automation.

Practical advice:

- Bind drives and resource sources first, then create tasks. Features that need a missing session report a clear “not signed in” state instead of failing silently.
- If a session expires, the status badges in the top bar and the account group show it. Sign in again from the same place; existing tasks and subscriptions keep their configuration.
- Never paste cookies, tokens, or passwords into chat logs, issues, or screenshots. Enter them only into Tesee's own settings page, over a connection you trust (see the HTTPS guidance in the User Guide).

## 7. Emby reverse-proxy client setup

Tesee's playback proxy lets Emby clients stream cloud-drive-backed STRM items via direct links, with an automatic proxied fallback.

1. In Tesee, open the **Playback** page (`/playback`) and add a proxy server entry: give it a name, set the backend to your Emby server (for example `http://localhost:8096` if Emby runs on the same host, or your Emby LAN address), and keep the default listen port `8131`.
2. Make sure the relevant cloud drive is bound (Section 6) and that your Emby libraries contain STRM items whose paths Tesee can resolve to that drive.
3. In your Emby client, add a server using the Tesee proxy address instead of the Emby address:
   - On the same machine or LAN: `http://localhost:8131` (or `http://<server-lan-address>:8131`).
   - Through your own reverse proxy with HTTPS: `https://tesee.example.com` with no port, if you publish the proxy that way (see the User Guide).
4. Sign in with your normal Emby username and password. Browsing, metadata, and non-STRM playback behave as usual; STRM items on supported drives are redirected to a direct link when one is available.
5. Play something and check **Playback → Records** in Tesee: each attempt shows whether a direct link was used or the proxied fallback served it.

Notes:

- Keep the user-agent strategy on `client` unless you have a specific reason not to: some drives bind a direct link to the user-agent that requested it, and the `client` strategy avoids 403 responses after the redirect.
- Do not point the proxy backend at Tesee itself; the backend must be the real Emby server.
- If clients outside your LAN will use the proxy, publish it over HTTPS and do not expose the Emby backend port directly. See the User Guide for reverse-proxy examples.

## 8. Subscription gating and points safety

Unlocking a resource can spend points on a resource source. Tesee therefore treats unlocking as opt-in, capped, and audited:

- **Paused by default.** Automatic unlocking only happens when `auto_unlock` is on **and** both the per-run cap and the daily cap are greater than zero. A cap of `0` means *paused*, never “unlimited”. The per-item point cap is the one exception: `0` there means “no per-item limit”, while the run and daily caps still apply.
- **Missing episodes only.** Candidates are only unlocked for episodes your library is actually missing, after rule matching (quality, subtitles, episode range, per-episode point cap) and candidate scoring.
- **Audited.** Every unlock records the point balance before and after, the subscription, and the candidate. The unlock ledger page lets you review exactly what was spent and why.
- **No double-spend on retry.** If an unlock succeeds but the transfer fails, retries reuse the existing unlock instead of unlocking again.
- **Manual control.** You can unlock a single candidate by hand from the subscription detail page; manual unlocks obey the same gates and are recorded in the same ledger. Candidates you ignore stay ignored.

Recommended rollout: bind your accounts, create subscriptions with gating still paused, watch a few polling cycles to confirm candidates and rule explanations look right, then enable `auto_unlock` with small caps (for example a daily cap you would be comfortable spending) and raise them later if needed.

## 9. User interface tour

Tesee uses a single layout everywhere. On desktop, a left sidebar groups the pages: Overview (Dashboard), Discovery, Archiving (tasks, history, recognition test, subtitles, downloads), Sync, 115 Rapid (account, tasks, codes, cleanup), Subscriptions (subscriptions, rules, unlock ledger, transfers, check-ins, radar, missing-episode scan, accounts, logs), Playback (proxy servers, records, link cache, settings), Assistant, and Settings. A coloured dot beside each group summarises its health: green for normal, blue for running, yellow for attention, red for a problem. The sidebar can collapse to icons, and the choice is remembered by the browser.

A status bar stays at the top of every page. It shows the current location (group / page), your resource-source point balance, today's playback count and direct-link hit rate, a pending-items counter that highlights when something needs attention, and small badges for each cloud drive's login state. It refreshes itself every 30 seconds without reloading the page.

The dashboard leads with one system card (host load and memory, storage, container state where available, extraction progress where available, proxy connectivity, and Tesee's own runtime summary), followed by compact counters for archiving, sync, rapid transfer, subscriptions, and playback, and a merged timeline of recent archive, unlock, transfer, and playback activity.

The right side of the status bar also carries the theme toggle (dark/light), the global search box, and the shortcuts entry point: search returns grouped results across subscriptions, archives, tasks, settings, and playback records, with `↑`/`↓` to select and `Enter` to jump; `g d` / `g s` / `g p` jump to the dashboard, Settings Center, and playback records, `/` focuses search, and `?` opens the shortcut help overlay (also linked in the footer).

On narrow screens (phones), the sidebar becomes a drawer opened from the status bar, cards stack in a single column, tables remain readable, and touch targets stay comfortably large. The login and first-setup pages are intentionally plain: a centred card with the Tesee wordmark.

## 10. FAQ

**Do I need a TMDB API key?**
Yes for recognition, discovery, and subscriptions. Create a free key in your TMDB account settings and paste it into Settings → Media services.

**Is an AI model required?**
No. AI assistance is optional and only consulted when rule-based recognition is not confident enough, or when you use the assistant's model-backed answers. Any OpenAI-compatible chat endpoint can be configured; without one, everything else still works.

**Why is my new archive task not moving files?**
New tasks start disabled and in dry-run mode. Run a manual scan, check the preview in History, then turn off dry-run and enable the task.

**A file was not recognised. What now?**
Open the recognition test page and paste the filename to see the rule, AI, and TMDB results. Common fixes: rename the file closer to the real title, add a year, or include a `{tmdb-123456789}` marker. Unmatched files are left untouched and can be retried from History.

**Can Tesee and another archiver watch the same folder?**
Not in live mode at the same time — two archivers moving the same files will fight over them. For comparison, keep one of them in dry-run.

**Will STRM sync delete my existing STRM files?**
Only STRM files whose referenced source no longer exists, and only when orphan cleanup is enabled for that task. STRM files that still point at existing sources are kept, and non-STRM files are never deleted by sync.

**Why did a subscription not unlock anything?**
Check the gates first: `auto_unlock` must be on and both caps must be above zero. Then open the subscription detail page: each candidate shows its rule explanation (for example quality below floor, points above cap, or episode already owned).

**Playback works but never uses a direct link. Why?**
Confirm the drive is bound, the item is a STRM that resolves to that drive, and the client is connected through the proxy port (8131), not directly to Emby. The playback records page shows the reason for each attempt.

**I forgot the administrator password.**
There is no email reset. Stop the container, back up the data directory, and follow the recovery note in the User Guide's troubleshooting section.

**Where is my data?**
In the data directory you mounted (default `./data`): the SQLite database plus the encryption key file. Losing the key file means stored secrets must be re-entered, so back up the whole directory.

**Does Tesee phone home or collect telemetry?**
No. Tesee only contacts the services you configure (TMDB, Emby, your drives, your AI endpoint, Telegram if enabled, and so on).

## 11. Development and testing

Requirements: Python 3.11 or newer.

```bash
python3 -m venv .venv
.venv/bin/pip install -r requirements.txt
MYMEDIA_DATA_DIR=./data .venv/bin/uvicorn app.main:app --host 0.0.0.0 --port 8120
```

Run the test suite:

```bash
.venv/bin/python -m pytest -q
```

The tests are fully mocked: they need no network access and no real credentials, and they never contact TMDB, Emby, cloud drives, or Telegram. Please keep it that way — new tests should mock external services, and any test that needs a secret should use an obvious placeholder such as `test-token`.

CI (GitHub Actions) runs the full pytest suite on Python 3.12 for every push and pull request and validates the workflow YAML syntax; pushing a `v*` tag builds `linux/amd64` and `linux/arm64` images and publishes them to GHCR (see “Pull the prebuilt image”). Versions follow Semantic Versioning; see [CHANGELOG.md](CHANGELOG.md).

Useful entry points when reading the code: `app/main.py` (web layer and startup), `app/watcher.py` and `app/recognize.py` (archiving pipeline), `app/syncer.py` (STRM sync), `app/rapid.py` (115 rapid transfer), `app/tesee/` (subscriptions), `app/redia/` (playback proxy), `app/mp/` (discovery, subtitles, downloads, assistant), and `app/settings_center.py` (the eight settings groups). See [DESIGN.md](DESIGN.md) for how these fit together.

## 12. Documentation

- [User Guide (English)](docs/USER_GUIDE.md) — deployment detail, reverse proxy and HTTPS, backup and upgrade, troubleshooting, settings import/export, and security guidance.
- [用户手册（简体中文）](docs/USER_GUIDE.zh-CN.md) — the same guide in Chinese.
- [Architecture (DESIGN.md)](DESIGN.md) — module design, data flow, security model, and caching design.
- [简体中文 README](README.zh-CN.md) — this document in Chinese.
- [Changelog (CHANGELOG.md)](CHANGELOG.md) — release history, bilingual.

## 13. Licensing (from v1.1.0)

From v1.1.0, Tesee's core features (archiving and STRM sync, subscription tracking, the playback proxy, the built-in media server, 115 rapid transfer, and discover/downloads) require activation with a license key. While unlicensed, only the activation page, Settings, and read-only dashboard status are available. Versions up to v1.0.0 are unaffected; after upgrading to v1.1.0 an install starts unlicensed until activated once.

**Activation flow**: on first start (or first opening after upgrade) you land on the activation page (`/license`). Enter your license key and submit. Tesee verifies the key with the license server (set `TESEE_LICENSE_SERVER` to use a self-hosted server) and binds this machine's fingerprint (a hash of the persisted UUID in the data directory; only the hash is sent. Since v1.1.1 the fingerprint no longer mixes in the hostname, so recreating the container does not change it; installs activated under the old fingerprint simply re-activate once with the same key). The server issues an Ed25519-signed token, which Tesee verifies locally, stores encrypted, and re-verifies online once a day with rolling renewal. License state, plan, and expiry are visible in the *License* section of the Settings Center.

**Plans**: trial (14 days / 1 machine), annual (1 year / 1 machine), and perpetual (2 machines), all with every feature enabled. A key can be bound to at most its plan's number of machines at once; re-activating the same machine does not consume another seat.

**No-brick commitment**: if the license server is unreachable (network or server failure), a 7-day grace period keeps everything running, with a banner showing the remaining days; the same 7-day grace applies after a key expires (features keep running with a renewal reminder). Locking happens only when the server explicitly reports revocation, or expiry beyond the grace window; data and settings are preserved and access resumes automatically once the server is reachable again or the key is renewed. If the license service ever shuts down permanently, the author will publish a signed *end-of-life token* file; importing it on the activation page unlocks any Tesee install permanently, so deployed instances never turn into bricks.

**Moving machines**: unbind the old machine in *Settings → License* to release its seat, then activate with the same key on the new machine; if the old machine is no longer reachable, contact the author to release the seat server-side. License state changes (entering grace, expiry, revocation) can be sent over Telegram via the *License state* event toggle in the Settings Center.

## 14. Acknowledgements, disclaimer, and license

Tesee is an independent personal project. It is **not affiliated with, endorsed by, or derived from** any third-party media tool, and it does not reuse third-party code or assets. Emby, TMDB, qBittorrent, Telegram, 115, Guangya, 123, Juying, and OpenSubtitles are trademarks or services of their respective owners; any other platform Tesee connects to through its public API is likewise the property of its owner.

Tesee is provided for **personal learning and private, lawful use only**. You are responsible for complying with the terms of service of every platform you connect to it, and with the laws that apply to you. The software is provided “as is”, without warranty of any kind; the authors are not liable for data loss, account restrictions, point spending, or other consequences arising from its use. Unlocking, transferring, and downloading features act on your accounts at your direction — review the gating defaults in [Section 8](#8-subscription-gating-and-points-safety) before enabling automation.

License: Tesee is released under the MIT License; see the [`LICENSE`](LICENSE) file in this repository. Third-party libraries remain under their own licenses.
