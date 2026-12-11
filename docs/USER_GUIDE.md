# Tesee User Guide

[English](USER_GUIDE.md) · [简体中文](USER_GUIDE.zh-CN.md) · [README](../README.md) · [Architecture](../DESIGN.md)

This guide covers operating Tesee in depth: deployment, reverse proxy and
HTTPS, everyday workflows, backup and upgrade, settings import/export,
security, and troubleshooting. For a quick overview, start with the
[README](../README.md).

## 1. Deployment in detail

### 1.1 Choosing a host

Tesee runs comfortably on a home server, NAS, or small VPS. It needs:

- Docker with the Compose plugin (recommended), or Python 3.11+ for a
  direct run.
- A persistent directory for its data (database plus encryption key).
  A few hundred megabytes is ample for the database; media files live in
  your own storage and are only mounted, never copied into the data
  directory.
- Network access to the services you configure (TMDB, Emby, cloud drives,
  and so on). Tesee itself makes no other outbound connections.
- Modest CPU and memory. Archiving and hashing are sequential and
  rate-limited by design; the heaviest routine work is directory scanning
  and file hashing for rapid transfer.

### 1.2 Docker Compose deployment

```bash
git clone <repository-url> tesee
cd tesee
docker compose up -d --build
docker compose ps
curl http://localhost:8120/healthz
```

The shipped `docker-compose.yml` defines one service. Review these parts
before the first real run:

| Setting | What to check |
|---|---|
| `ports` | `8120` (administration), `8131` (playback proxy), and `8140` (built-in media server). If either port is taken on your host, change the host side, for example `"18120:8120"`, and use that port in your browser. |
| `volumes` — data | `./data:/data` by default. Point the host side at a backed-up location if you prefer, for example `/srv/tesee/data:/data`. |
| `volumes` — media | Add mounts for every directory Tesee must read or write: watch folders, archive targets, STRM output, media trees for sync, and rapid-transfer sources. Example: `/srv/media:/media`, `/srv/cloud/115:/media/115`. Task paths are container paths (`/media/...`), not host paths. |
| `restart` | `unless-stopped` is recommended so Tesee returns after host reboots. |
| `environment` | `MYMEDIA_DATA_DIR=/data` must match the data mount. Set `TZ` to your timezone (for example `TZ=UTC` or your regional zone) so daily schedules fire when you expect. |
| `cpus` (optional) | You may cap CPU on shared hosts. Tesee's work is sequential and bounded, so a small cap still functions; logins use a thread pool and stay responsive. |

If your media lives on a FUSE/cloud mount, mount the underlying host path
into the container and make sure the mount is up before starting Tesee.
Background schedulers start after a short delay (30 seconds by default)
to give mounts time to settle; the web UI and `/healthz` respond
immediately.

Useful commands:

```bash
docker compose logs -f          # follow logs (secrets are redacted)
docker compose restart          # restart the container
docker compose down             # stop and remove the container (data stays)
docker compose up -d --build    # rebuild and start after an update
```

### 1.3 Direct (non-Docker) deployment

```bash
python3 -m venv .venv
.venv/bin/pip install -r requirements.txt
MYMEDIA_DATA_DIR=/srv/tesee/data .venv/bin/uvicorn app.main:app --host 0.0.0.0 --port 8120
```

Run it under your init system of choice (for example a systemd unit) with
automatic restart. Keep the data directory outside the source tree so
upgrades never touch it.

### 1.4 First-run checklist

1. Open the administration UI and complete `/setup` (username plus a
   password of at least 8 characters). Use a unique password; this is
   the only account.
2. In **Settings → Media services**, set the TMDB API key. Optionally
   add the Emby URL/API key and an AI gateway.
3. In **Settings → Cloud drive accounts**, bind the drives and resource
   sources you use, then run **Test connection** for each.
4. Create one archive task in dry-run mode. Run a manual scan and read
   the preview in History. Only then disable dry-run and enable it.
5. If you use subscriptions, keep unlock gating paused until you have
   watched a few polls (see README Section 8).
6. If you use the playback proxy, add the proxy server entry and test
   one STRM item from an Emby client (see Section 4.4).
7. Take a first backup of the data directory (Section 5).

## 2. Reverse proxy and HTTPS

Tesee serves plain HTTP. For access beyond your own machine or trusted
LAN, put a reverse proxy with HTTPS in front of it. Two listeners means
two proxy routes — typically two hostnames:

| Hostname (example) | Forwards to | Used by |
|---|---|---|
| `tesee.example.com` | `http://127.0.0.1:8120` | Browsers (administration) |
| `play.example.com` | `http://127.0.0.1:8131` | Emby clients (playback) |
| `media.example.com` | `http://127.0.0.1:8140` | Emby clients (built-in media server) |

### 2.1 Caddy example

```caddyfile
tesee.example.com {
    reverse_proxy 127.0.0.1:8120
}

play.example.com {
    reverse_proxy 127.0.0.1:8131
}
```

Caddy obtains and renews certificates automatically. Emby clients then
connect to `https://play.example.com` with no port.

### 2.2 Nginx example

```nginx
server {
    listen 443 ssl;
    server_name tesee.example.com;
    # ssl_certificate / ssl_certificate_key: your certificate paths

    location / {
        proxy_pass http://127.0.0.1:8120;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
    }
}

server {
    listen 443 ssl;
    server_name play.example.com;
    # ssl_certificate / ssl_certificate_key: your certificate paths

    location / {
        proxy_pass http://127.0.0.1:8131;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        # Media streams are long-lived; do not buffer them.
        proxy_buffering off;
        proxy_read_timeout 3600s;
    }
}
```

### 2.3 Guidance

- **Do not expose 8120 or 8131 directly to the internet.** Publish only
  the proxy's 443, and bind Tesee's ports to localhost or your LAN in
  Compose (for example `"127.0.0.1:8120:8120"`) when the proxy runs on
  the same host.
- **Keep the Emby backend private.** Clients should reach Emby only
  through the playback proxy; the Emby port itself does not need to be
  published.
- **Add a second layer for the admin hostname** if it is reachable from
  the internet: your proxy's basic auth, an identity-aware proxy, or a
  VPN-only route. Tesee's login is single-factor.
- **Direct-link redirects leave your proxy.** A 302 sends the client to
  the drive's own HTTPS URL, which is expected; no extra proxy config is
  needed for that leg.
- **WebSockets/long polls:** Tesee's pages poll JSON endpoints; no
  special proxy handling is required. If you add timeouts, keep them
  generous on the playback hostname so proxied fallback streams are not
  cut off.
- After setting up HTTPS, re-test three paths: admin login, an Emby
  client sign-in via the playback hostname, and one STRM playback
  (direct link and, if possible, fallback).

## 3. Configuration reference

The Settings Center (`/settings`) groups everything into eight sections.
This chapter expands on the README table with per-group notes.

### 3.1 Account & security (`#security`)

Change the administrator username and password here. Password changes
require the current password and a new password of at least 8
characters. Changing credentials refreshes your session. There is no
password recovery by email; see Section 7.6 if you are locked out.

### 3.2 Cloud drive accounts (`#pan-accounts`)

- **115:** QR login. The session is shared by rapid transfer,
  subscription transfer, and playback direct links.
- **Guangya:** SMS-code login or QR login. Shared by transfer and
  playback.
- **123:** QR, SMS, or password login. Used by subscription transfer.
- **Points resource site / Juying:** resource-source accounts for subscriptions.
  The points resource site is accessed via its OPENAPI (application key plus account authorisation); Juying
  uses account login.

Each entry shows its login state and offers **Test connection**. A green
state means the stored session answered a live check. If a state turns
to a warning, sign in again from the same group; tasks keep their
configuration.

### 3.3 Media services (`#media`)

- **TMDB API key:** required for recognition, discovery, and
  subscription search. Use a v3 API key from your TMDB account.
- **AI gateway (optional):** base URL, model name, and API key for an
  OpenAI-compatible chat API, for example
  `https://api.example.com/v1` with model `example-model`. Used for
  low-confidence filename parsing and the assistant. Leave empty to
  disable AI features.
- **Emby:** server URL (for example `http://localhost:8096`) and an
  Emby API key created in Emby's dashboard. Used for library refresh,
  episode ownership, missing-episode scans, subtitle scanning, and
  discovery annotations.

### 3.4 Downloader (`#downloader`)

- **qBittorrent:** WebUI URL, username, and password. Tesee lists
  torrents read-only; writes are limited to the `tesee` category.
- **Auto-archive completed downloads:** off by default. When on,
  completed `tesee`-category downloads are hard-linked (or copied) into
  an archive task's pipeline; originals keep seeding. Dry-run archive
  tasks only preview.
- **Subtitle completion:** OpenSubtitles API key (required for search)
  and optional account username/password (required by that service for
  downloads). Preferred languages default to Simplified Chinese, then
  Traditional Chinese, then English. The daily run is off by default
  and has per-day caps; a cap of 0 pauses it.

### 3.5 Notifications (`#notify`)

- **Telegram bot token** (from your bot's registration) and **chat ID**
  (for example `123456789`). Use **Send test** to verify delivery.
- **Allowed user IDs (optional):** restricts who may command the bot.
  If you leave it empty, treat the bot as notify-only and do not rely
  on it for commands.
- **Per-event switches:** archive results, unlocks, transfers, new
  candidates, subtitles, downloads, library scans, playback events, and
  the daily briefing each have a switch. Events without their own
  stored value fall back to the master notification switch.
- **Daily briefing time:** when the subscription summary is sent.

### 3.6 Playback (`#playback`)

- **Link cache lifetime:** how long a resolved direct link is reused.
  Shorter values recover faster from link expiry; longer values reduce
  drive requests.
- **User-agent strategy:** `client` (recommended) fetches links with
  the playback client's UA; `fixed` uses the fixed UA string you
  provide. Choose `fixed` only if your clients' UAs cause link
  failures.
- **Drive request interval:** minimum spacing between drive API calls,
  used to stay polite and avoid rate limits.
- Proxy server entries (backend Emby address, listen port) are managed
  on the Playback page, not here.

### 3.7 Subscriptions (`#subs`)

- **Unlock gating:** `auto_unlock` plus per-run, daily, and per-item
  caps. Remember: per-run or daily cap `0` = paused; per-item cap `0`
  = no per-item limit.
- **Candidate scoring:** weights for resolution, subtitles, and size,
  plus source priority order. Higher score wins when candidates cover
  the same missing episode.
- **Transfer retries:** maximum attempts and backoff base. Retries
  reuse the original unlock.
- **Radar channels:** channel identifiers to watch for new resources.
- **Check-in:** switch and daily time for sources that support it.
- **Intervals:** subscription polling and radar periods.

### 3.8 System (`#system`)

- **Archive poll interval** and **maximum files per run**: together
  they bound how aggressively the watcher drains backlogs.
- **Subscription scheduler master switch:** pauses polling, radar,
  check-in, retries, and briefings without touching archiving or
  playback. Takes effect after restart if the page says so.
- **Log level and retention:** application logs kept in the database
  for the Logs page; container logs are separate (Section 6.3).

## 4. Everyday workflows

### 4.1 Archiving a new folder

1. **Archiving → Tasks → New.** Set the watch folder, target root, and
   STRM output root (container paths). Choose category rules (movies,
   series, anime, and so on) and whether AI assistance is allowed.
2. Leave the task disabled and in dry-run. Save, then **Scan now**.
3. Open **History** and review the preview: recognised titles, target
   paths, and anything unmatched or conflicting.
4. Fix filenames that were unmatched (or use the recognition test page
   to understand why), then disable dry-run and enable the task.
5. From now on the watcher archives new stable files automatically,
   refreshes Emby, and triggers covering STRM syncs.

### 4.2 Adopting an existing STRM tree

1. **Sync → New sync task.** Point the media directory at your media
   tree and the STRM directory at your existing STRM tree.
2. Run in dry-run and read the statistics: reused (already correct),
   created, updated, and orphans.
3. If reuse counts look right, disable dry-run. Orphan cleanup only
   removes STRM files whose referenced source is gone; leave it off
   until you trust the numbers.

### 4.3 Rapid transfer to 115

1. Bind 115 (Section 3.2) and confirm **Test connection** passes.
2. **115 Rapid → Tasks → New.** Choose the source directory and the
   115 target folder. Decide whether misses may fall back to normal
   upload, and whether sources are deleted after success (default:
   keep).
3. Run in dry-run to see the hit rate and per-file outcomes.
4. Disable dry-run and run again. Later runs skip unchanged files.
5. Optionally export rapid codes for the transferred files, or import
   codes you received into a target folder.

### 4.4 Playback through the proxy

1. **Playback → Servers → New.** Backend: your Emby URL. Port: `8131`
   (or your chosen listener port). Save and confirm the listener shows
   as running.
2. In the Emby client, add a server: `http://localhost:8131` on LAN,
   or your HTTPS playback hostname (Section 2). Sign in with Emby
   credentials.
3. Play a STRM item from a bound drive. In Tesee, **Playback →
   Records** shows the attempt and whether a direct link was used.
4. If everything falls back to proxying, check: drive bound, STRM path
   resolvable to that drive, client connected via 8131 (not Emby's own
   port), and UA strategy set to `client`.

### 4.5 Subscriptions from zero to automated

1. Bind drives and resource sources; test each connection.
2. **Subscriptions → New.** Search TMDB and pick the title, or import
   from Emby. Attach or create a rule (quality floor, subtitle
   requirement, episode range, per-episode point cap).
3. With gating still paused, trigger a manual poll. Review candidates
   and their rule explanations on the subscription detail page.
4. Set caps you are comfortable with, then enable `auto_unlock`.
5. Watch the unlock ledger and transfers for the first cycles. Enable
   the daily briefing so a summary arrives without opening the UI.

### 4.6 Subtitles and missing episodes

- **Archiving → Subtitles:** run a scan to list episodes missing your
  preferred language, then complete them individually or in batch.
  Failures record their reason (for example, media directory not
  writable).
- **Subscriptions → Missing-episode scan:** scans Emby series, reports
  gaps per season, exports CSV, and can create a subscription for a
  gapped series with owned episodes pre-filled.

### 4.7 Built-in media server (from v1.3.0)

1. **Connect a client**: point SenPlayer, Infuse, or an Emby client at the media-server address (port `8140` by default, or your reverse-proxy domain for it) and sign in with a media user created under **Settings → Media Server**. No separate Emby server is needed.
2. **Libraries**: create libraries in the same section; each library accepts multiple root paths (one per line), for example a 115 tree and a Guangya tree merged into one library. Use *Scan* for a manual scan; scheduled incremental scans run every 6 hours by default and skip themselves under high load. External tools can trigger scans with an API key created in the same section (`POST /Library/Refresh`, `POST /Library/Media/Updated`).
3. **Metadata and cast**: scraping fills title, synopsis, rating, genres, artwork (stored at display sizes), and cast/crew from TMDB. If a title is misidentified, correct the `{tmdb-…}` marker in its folder name and rescan. Existing libraries backfill cast data in the background; progress shows in the Media Server section.
4. **Migrating from Emby**: the Media Server section includes an importer that copies items, play states, intro markers, and images from an existing Emby `library.db` (point it at a copy of the Emby config directory). Run it once, verify counts and playback, then switch clients over.
5. **No mount required**: 115 and Guangya scanning/archiving run over the drives' APIs with snapshot caches, so a FUSE mount is optional. Downloads organised into the local staging folder are rapid-uploaded to 115 automatically (see *Settings → Drives & Transfers → Download staging*).

### 4.8 PT sites and the RE0 source (from v1.5.0)

1. **Add a PT site**: Subscriptions → PT → Site settings. Enter the site name, base URL and cookie (copied from your logged-in browser; stored encrypted) and use *Test connection* to verify. Site domains are yours to configure; Tesee ships with none baked in.
2. **Search and download**: PT → Search runs all enabled sites in parallel (free-first ranking). *Download* pushes the torrent to qBittorrent under the `tesee` category; completed downloads enter the archive pipeline. A slow or failing site only affects its own results.
3. **PT subscriptions**: create one under PT → Subscriptions. Tesee computes missing episodes from the local library and TMDB totals and picks torrents automatically (free bonus, minimum seeders and per-run caps live in Site settings).
4. **Daily check-in**: PT sites, 115, RE0 and the existing sources are managed together under Subscriptions → Check-ins; runs are automatic and only failures notify over Telegram. Each source also has a manual button.
5. **RE0**: bind your RE0 account in subscription settings to enable it as a fourth subscription source with the same unlock gating and points ledger; RE0 links sent to the Telegram bot or the web transfer page transfer directly.

### 4.9 License activation and status (from v1.1.0)

1. **Where to activate**: while unlicensed, opening the admin UI takes you to the activation page (`/license`); the same actions are available under **Settings → License**. Enter your license key and activate; core features unlock on success.
2. **Checking status**: the *License* section in Settings shows the current state (active / grace period / expired / revoked), plan, expiry, remaining grace days, and this machine's fingerprint (truncated). The activation page shows the same and offers *Re-verify now*.
3. **What the grace banner means**: "license server unreachable, X grace days remaining" means Tesee temporarily cannot reach the license server; everything keeps working and Tesee retries daily. Reconnecting within the 7-day grace window restores normal state automatically. Past expiry plus grace, features lock until renewal or re-activation; data and settings are unaffected.
4. **Unbinding and moving machines**: use *Unbind this machine* in *Settings → License* to release the seat, then activate with the same key on the new machine. If the old machine is gone, contact the author to release the seat server-side.
5. **End-of-life token**: if the license service ever shuts down permanently, the author will publish an end-of-life token file; paste or upload it on the activation page or in *Settings → License* to unlock this install permanently and stop re-verification.
6. **Notifications**: the *Notifications* section gains a *License state* event toggle; state changes (entering grace, expiry, revocation) can be pushed over Telegram.

## 5. Backup, upgrade, and migration

### 5.1 What to back up

Back up the whole data directory. It contains the SQLite database
(settings, tasks, subscriptions, ledgers, caches) and the encryption
key file. Without the key file, stored secrets cannot be decrypted and
must be re-entered; without the database, everything else is gone.
Media files and STRM trees are your own storage and should follow your
normal media backup policy.

### 5.2 Taking a backup

Stop Tesee first for a perfectly consistent copy, or copy while running
and accept that the copy reflects a moment during WAL checkpointing —
stopping is safer and only takes seconds:

```bash
docker compose down
cp -a ./data ./data-backup-YYYYMMDD
docker compose up -d
```

Keep at least one backup from before each upgrade, and test a restore
once so the procedure is proven.

**Built-in backup (since v1.0.0)**: Settings → System exports a
`.tesee-backup` package in one click (a consistent database snapshot
plus a redacted settings export and a manifest). Set a backup
passphrase to encrypt the whole package; without one it stays
plaintext and the page says so. An automatic backup runs daily at
03:30 and keeps the last 7 copies; the dashboard system card shows
the last backup time. Restore from the same place by uploading a
package — the current data is snapshotted automatically first. The
package does not include the encryption key file `secret.key`: when
moving to a new machine, still copy the data directory as in §5.5, or
re-enter your secrets on the new machine.

### 5.3 Restoring

```bash
docker compose down
rm -rf ./data
cp -a ./data-backup-YYYYMMDD ./data
docker compose up -d
curl http://localhost:8120/healthz
```

Then sign in and check: settings show as set, drive states are green
(re-login if a session expired in the meantime), and one manual archive
scan in dry-run behaves as expected.

### 5.4 Upgrading

1. Read the release notes for schema or behaviour changes.
2. Back up the data directory (Section 5.2).
3. Update the code (`git pull` or replace the source tree; never
   overwrite the data directory).
4. Rebuild and restart: `docker compose up -d --build`.
5. Verify `/healthz`, sign in, and skim the dashboard status dots.
   Schema migrations are additive and run at startup.
6. Run one dry-run archive scan and one manual subscription poll
   (gating unchanged) to confirm behaviour before trusting automation.

Rollback is the restore procedure with the pre-upgrade backup and the
previous code version.

### 5.5 Moving to a new host

Copy the data directory to the new host, recreate the same media mounts
(container paths must match what your tasks and STRM files expect), and
start Tesee. If container paths change, update task paths and STRM sync
roots, then run syncs in dry-run to confirm reuse counts before
enabling cleanup. Re-test drive connections and one playback after the
move.

## 6. Settings export, import, and rollback

### 6.1 Exporting

In the Settings Center, **Export settings** produces a JSON document
(`tesee-settings-export` format):

- **Default (redacted):** secret values are replaced with
  `__REDACTED__`. Safe to store or share for support; importing it does
  not change secrets.
- **Passphrase-encrypted:** secrets are encrypted with a passphrase you
  enter at export time. Anyone with the file still needs the
  passphrase. Choose a strong, unique passphrase and store it
  separately from the file.

Exports include a timestamp and format version. They do not include
tasks, subscriptions, history, or drive sessions' raw payloads beyond
the settings themselves — for a full move, back up the data directory.

### 6.2 Importing

1. Choose the export file and, for encrypted exports, enter the
   passphrase.
2. Tesee validates every item against a whitelist of known settings and
   value formats. Unknown or invalid items are reported and skipped;
   valid items are applied.
3. Before applying anything, Tesee takes an automatic snapshot of the
   current settings.
4. Review the per-item report. Redacted secrets in the file leave your
   current secrets untouched.

### 6.3 Rolling back and auditing

- **Rollback** restores the most recent snapshot (taken before the last
  import or rollback). Rolling back first snapshots the current state,
  so a rollback can itself be undone.
- **Change audit:** the Settings Center records who/what changed each
  setting and when. Secret changes are recorded only as “set” or
  “unset”, never with values.
- Snapshots live in the database and are covered by data-directory
  backups.

Recommended practice: export (redacted) before large configuration
changes, keep the export with your backup, and use the snapshot
rollback for quick undo.

## 7. Security guidance

### 7.1 Protect the admin surface

- Use a unique, strong administrator password. Tesee has one account
  and no second factor; treat the password accordingly.
- Do not publish port 8120 to the internet directly. Use HTTPS via a
  reverse proxy (Section 2), and consider an extra access layer
  (proxy auth, identity-aware proxy, or VPN) for the admin hostname.
- Publish the playback proxy over HTTPS as well; Emby credentials and
  session tokens travel over it.

### 7.2 Handle secrets carefully

- Enter API keys, tokens, cookies, and passwords only into Tesee's own
  settings pages, over HTTPS or localhost. Never paste them into chat,
  tickets, screenshots, or shell history.
- Secrets are encrypted at rest and never displayed back, but the data
  directory as a whole is sensitive: the key file plus the database
  together can decrypt everything. Restrict filesystem permissions and
  encrypt backups that leave the host.
- Use per-service credentials where offered (for example a dedicated
  Emby API key for Tesee) so you can revoke one without disturbing
  others.
- Rotate a secret if you suspect exposure: replace it at the provider,
  paste the new value into Settings, and re-run **Test connection**.

### 7.3 Logs and redaction

Tesee redacts secrets from application, HTTP-client, and web-server
logs: sensitive query parameters, bot-token path segments, authorization
and cookie headers, URL-embedded passwords, and sensitive keys in
structured text are masked with `***`, including inside exception
tracebacks. Container logs are rotated by Compose (`10m × 3` by
default). Even so:

- Treat logs as sensitive. Redaction is a safety net, not a guarantee
  that every future message shape is covered.
- Before sharing logs for support, skim them yourself and remove
  hostnames, paths, or identifiers you do not want to disclose.
- The in-app Logs page shows business events (subscription engine
  messages). Keep log retention (System group) as short as your
  troubleshooting needs allow.

### 7.4 Automation safety

- Keep unlock gating paused until candidates and rules have proven
  themselves over several polls. Start with small caps.
- Keep archive tasks in dry-run until previews match expectations, and
  never run two live archivers over the same folder.
- Review the unlock ledger and archive history periodically; automation
  you never look at is automation you cannot trust.
- The AI assistant cannot act without your confirmation on write
  operations, but review confirmation cards before approving them —
  that review is the control.

### 7.5 Network hygiene

- Tesee needs outbound access only to services you configure. If your
  host supports egress rules, allow-listing those services reduces the
  blast radius of any compromise.
- Keep the host and Docker updated; Tesee's own upgrade path is
  Section 5.4.
- Drive sessions are bearer credentials. If a drive account shows
  unexpected activity, revoke its sessions at the provider and sign in
  again from Tesee.

### 7.6 If you are locked out

There is no email password reset. With host access you can recover:
stop Tesee, back up the data directory, and reset the stored
administrator credentials in the database (the `web_username` /
`web_password_hash` settings), then restart and complete `/setup`
again. Because this touches credential storage directly, prefer
restoring from a backup where you know the password; use manual reset
only as a last resort, and change the password immediately after
regaining access.

## 8. Troubleshooting

### 8.1 The UI does not load

- `docker compose ps` — is the container running and healthy?
- `curl http://localhost:8120/healthz` — if this fails, read
  `docker compose logs` for startup errors (most often a data-directory
  permission problem or a port conflict).
- If health is fine locally but not remotely, the issue is your proxy
  or firewall: confirm the proxy forwards to the right port and that
  8120 is not accidentally published/filtered contrary to your intent.

### 8.2 Login loops back to the login page

- Check the browser clock and that cookies are accepted for the site.
- Behind a proxy, confirm the proxy passes the original host and
  scheme headers (Section 2.2) and does not strip `Set-Cookie`.
- If you changed the password recently, sign in with the new one;
  sessions from before a credential change are invalidated.

### 8.3 Archive task finds nothing

- Confirm the watch path is the **container** path and that the mount
  exists (`docker compose exec` into the container and list it).
- Files must be stable across two scans; a file still being copied is
  intentionally skipped until it settles.
- Check the poll interval and per-run cap in System settings, and
  whether the task is enabled (not just saved).

### 8.4 Files are unmatched or matched wrongly

- Use the recognition test page with the exact filename.
- Rename toward the real title, add the year, fix season/episode
  markers, or embed `{tmdb-123456789}`.
- If AI assistance is on, verify the AI gateway settings with a test
  recognition; a misconfigured gateway degrades to rule-only results
  rather than blocking.

### 8.5 STRM sync reports many orphans

- Orphans mean STRM contents point at sources that no longer exist.
  Usually the media tree moved or a mount is down. Fix the mount/path
  first; do not enable cleanup until a dry-run shows sane numbers.
- If you renamed container paths, existing STRM contents still hold
  old absolute paths. Re-run sync in dry-run, confirm the update
  counts, then let it rewrite.

### 8.6 Rapid transfer: low hit rate or upload failures

- Low hit rate is normal for content the drive does not already hold;
  enable upload fallback if you want misses uploaded.
- Confirm the 115 session is green and re-login if it expired.
- For repeated failures, check per-file history for the recorded
  reason, verify the source directory is readable inside the
  container, and try one small file in dry-run then live.

### 8.7 Subscriptions: no candidates, or candidates never unlock

- No candidates: check source connections (Test connection), rule
  strictness (quality floor, subtitle requirement, episode range), and
  whether the subscription is active.
- Candidates but no unlocks: check gating (Section 3.7) and read the
  per-candidate rule explanations. “Already owned” and “points above
  cap” are the most common legitimate blocks.
- Unlocks but no transfers: check the target drive's login state and
  the transfer retry queue; retries reuse the unlock, so points are
  not spent twice.

### 8.8 Playback: buffering, 403s, or no direct links

- 403 after redirect usually means the link is UA-bound and was
  fetched with the wrong UA: set the UA strategy to `client`.
- No direct links: verify the drive binding, that the item is a STRM
  resolving to that drive, and that the client uses the proxy port.
  Playback records give the per-attempt reason.
- Buffering on proxied fallback: the stream passes through Emby and
  Tesee; check host bandwidth and disable proxy buffering on the
  playback hostname (Section 2.2).
- Links expiring mid-playback: shorten the link-cache lifetime so
  stale links are refreshed sooner.

### 8.9 Notifications do not arrive

- Use **Send test** in Notification settings. Confirm the bot token
  and chat ID (`123456789` format for a user chat), and that the bot
  is allowed to message that chat (you must have started a
  conversation with the bot at least once).
- Check the per-event switch for the event you expected, and the
  master switch fallback.

### 8.10 High CPU or slow pages

- Large STRM trees make sync runs long; they are backgrounded, but
  several heavy jobs at once (sync + hashing + scans) contend on
  small hosts. Stagger intervals.
- Discovery pages read from cache; if charts look stale, use the
  manual refresh and check the TMDB key.
- Confirm no second archiver is scanning the same mounts.

### 8.11 Collecting information for support

Before asking for help, gather: Tesee version/build, deployment type
(Docker or direct), the relevant page's error text, and a skimmed,
redacted log excerpt. Never include API keys, tokens, cookies,
passwords, or unredacted settings exports. A redacted settings export
(Section 6.1) is safe to share and usually enough to reproduce
configuration issues.

## 9. Appendix: ports, paths, and defaults

| Item | Default |
|---|---|
| Administration UI | `http://localhost:8120` |
| Health check | `GET /healthz` on 8120 |
| Playback proxy | `http://localhost:8131` |
| First setup | `/setup` (redirected automatically on first visit) |
| Settings Center | `/settings` with anchors `#security`, `#pan-accounts`, `#media`, `#downloader`, `#notify`, `#playback`, `#subs`, `#system` |
| Data directory (container) | `/data` (set by `MYMEDIA_DATA_DIR`) |
| Data directory (Compose default) | `./data` |
| Scheduler startup delay | 30 seconds (`TESEE_STARTUP_DELAY_SEC` to adjust) |
| Status refresh in UI | Every 30 seconds |
| Unlock gating default | Paused (`auto_unlock` off; caps require explicit values) |
| Example identifiers in docs | Chat/user IDs shown as `123456789`; hosts as `example.com` / `localhost` |

For design rationale behind these defaults, see
[DESIGN.md](../DESIGN.md). For the feature tour, see the
[README](../README.md).
