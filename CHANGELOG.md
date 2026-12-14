# Changelog / 更新日志

All notable changes to Tesee are documented in this file. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres
to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

Tesee 的重要变更记录于此文件。格式遵循
[Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，版本遵循
[语义化版本](https://semver.org/lang/zh-CN/)。

## [1.8.5] - 2026-12-14

### Added / 新增

- **Media library expansion.** Home-video libraries, collections
  (BoxSet), tags, similar titles, home carousel, person details,
  genre filter, cover upload, pending-confirmation queue, manual
  merge/split/primary version, field locking, rematch, local
  NFO/image priority with atomic NFO write-back (cloud roots mirror
  only), partial scans, task pause/resume/retry, per-library scan
  schedules, local-root file watching, and image policies.
- **媒体库扩展。** 家庭视频库、合集、标签、相似推荐、首页轮播、
  人物资料、流派筛选、封面上传、待确认队列、手动合并/拆分/
  主版本、字段锁定、重新匹配、本地 NFO/图片优先与原子写回
  （云盘根仅镜像）、局部扫描、任务暂停/恢复/重试、按库计划、
  本地根实时监听、图像策略。
- **Web player.** Version picker, audio-track switching, embedded
  subtitle extraction with offset, chapter skip, autoplay next,
  status panel, codec pre-check and MSE fallback attempt. No
  transcoding; STRM stays direct-link only.
- **网页播放器。** 版本选择、音轨切换、内嵌字幕抽取与偏移、
  章节跳过、自动连播、状态面板、编码预判与 MSE 降级尝试。
  无转码，STRM 严守直连。

### Fixed / 修复

- **Reliability.** Poster-wall cards no longer collapse; unknown
  upstream errors are retryable instead of terminal "link invalid";
  side-effecting calls run once (signature pre-check); per-job
  scheduler mutex; daily briefing dedupe; TMDB failures no longer
  overwrite good metadata; match confidence persisted.
- **可靠性。** 海报墙不再压卡；未知上游错误可重试而非终态
  「链接失效」；有副作用调用只执行一次；调度 per-job 互斥；
  每日简报去重；TMDB 失败不覆盖好元数据；置信度落库。

### Changed / 变更

- **Performance & cleanup.** Read connection pool, pure-ASGI
  middleware, cache/SWR tuning, backfill yielding to playback,
  Emby response caps, progressive PT search, compact dashboard
  system card; dead endpoints, STRM sync subsystem and migration
  scripts retired; 90-day retention for audit/task tables.
- **性能与清理。** 读连接池、纯 ASGI 中间件、缓存/SWR 调优、
  回填让行播放、Emby 响应封顶、PT 搜索渐进返回、仪表盘系统卡
  紧凑化；死端点、STRM 同步子系统与迁移脚本退役；审计/任务表
  90 天保留。

## [1.8.4] - 2026-12-13

### Added / 新增

- **Record deletion.** Transfer records and unlock records can be
  deleted individually or cleared in one click (with count and
  confirmation). Deletion is soft: the anti-duplicate ledger is
  retained, so a deleted unlock never causes a second points charge
  and a deleted transfer is not re-transferred.
- **记录删除。** 转存记录与解锁记录可单条删除或一键清理
  （带计数与确认）。删除为软删，防重复台账保留：删过的解锁
  不会重复扣分，删过的转存不会重复转存。
- **Storage auto-discovery.** The dashboard discovers all storage
  volumes (vol1, vol2, ...) from host mounts and lists each one,
  instead of assuming a single /vol1; with no host mount it falls
  back to the container filesystem instead of showing unavailable.
- **存储自动识别。** 仪表盘自动发现全部存储卷（vol1、vol2
  等）逐卷显示，不再写死 /vol1；无宿主机挂载时回退容器
  文件系统，不再显示不可用。

### Fixed / 修复

- **HDHaven link parsing.** Hyphenless UUID slugs are normalized
  and equivalent slug forms are re-checked before a link is
  reported invalid; parse failures are reported separately from
  confirmed-invalid links, so unlockable links are no longer
  misreported as expired.
- **HDHaven 链接解析。** 无连字符 UUID slug 自动规范化，
  报告失效前先以等价形式核实；解析失败与确认失效分开
  报告，可解锁链接不再被误报失效。

### Changed / 优化

- Removed stale third-party brand mentions from comments and
  test names.
- 清理注释与测试名中的旧第三方品牌提及。

## [1.8.3] - 2026-12-12

### Fixed / 修复

- **Reliability.** The scheduled media scan is no longer starved by
  restarts (it resumes from the persisted next-run time and catches
  up when overdue); internal heartbeat keys no longer flood the
  settings audit table; an overdue daily backup runs on startup and
  failures notify via Telegram.
- **可靠性。** 定时媒体扫描不再被重启饿死（按持久化的下次
  运行时间恢复，逾期补跑）；内部心跳键不再写爆设置审计表；
  每日备份逾期启动补跑，失败经 TG 告警。
- **Global logs.** Slow-request entries are hidden from the default
  view (still available under the System category or a toggle), so
  business records are no longer buried.
- **全局日志。** 慢请求默认隐藏（系统分类或开关下仍可查），
  业务记录不再被刷屏淹没。

### Changed / 优化

- **Performance.** Discover enrichment only loads this page's
  titles, the media-server status endpoint uses stale-while-
  revalidate caching, and Guangya cold playback resolves paths via
  a persistent cache.
- **性能。** 发现页只查本页条目，媒体服务端状态接口改为
  SWR 缓存，光鸭冷起播走持久化路径缓存。
- **Telegram noise.** One episode update now sends a single merged
  notification, and budget/points/unlock failures are deduplicated
  per day/candidate across restarts.
- **TG 降噪。** 一集更新合并为一条通知；预算/积分/解锁失败
  按日/候选持久去重，重启不重复。
- **Cleanup.** Dead code and duplicated helpers removed (about
  1,600 lines net), `log_level` wired up, export exclusion list
  expanded, and the 1.3.0–1.6.0 changelog entries backfilled.
- **清理。** 删除死代码与重复实现（净约 1600 行），log_level
  接线生效，导出排除表扩充，CHANGELOG 补齐 1.3.0–1.6.0。

## [1.8.2] - 2026-12-12

### Changed / 优化

- **Global logs.** The follow-up log page was replaced by a global
  log (Tools → Global Logs) aggregating application, follow-up,
  archive, download, check-in, PT, rapid-sync, subtitle, playback
  and system records in one time-ordered list with category, level
  and keyword filters. The old URL redirects to the new page;
  one-click clearing still only clears application logs.
- **全局日志。** 追更日志页改为全局日志（工具 → 全局日志），
  聚合应用、追更、归档、下载、签到、PT、秒传同步、字幕、
  播放与系统记录，统一时间倒序，支持分类/级别/关键词筛选；
  旧地址自动跳转，一键清理仍只清应用日志。
- **Download archive uploads first.** Completed qBittorrent
  downloads are now rapid-uploaded to 115 and verified before the
  cloud STRM is written, so no local archive copy is kept; the qB
  source stays for seeding, and upload failures fall back to a
  local archive with automatic retry.
- **下载先上云再归档。** qB 下载完成后先秒传上云 115 并核实
  落盘，再写云端 STRM 入库，不再保留本地归档副本；qB 原件
  保留做种，上云失败回退本地归档并自动重试。

- **Check-in brief once a day.** The daily check-in brief is sent
  at most once per day; restarts no longer re-send it.
- **签到简报每天只发一次，重启不重复。**

## [1.8.1] - 2026-12-12

### Changed / 优化

- **Redundancy cleanup.** Removed explanatory panel copy and dead
  code (orphan templates, unreferenced functions, stale settings
  keys), merged duplicated helper implementations into shared
  modules, and rewrote the README/DESIGN docs to match the current
  navigation and feature set — about 1,900 lines net removed with
  no behavior change. Sidebar navigation was consolidated,
  downloads gained status filters and one-click cleanup of
  completed tasks, logs and TG transfer records gained one-click
  clearing, and login gained a 30-day "remember me".
- **冗余清理。** 删除面板说明文案与死代码（孤儿模板、零引用
  函数、失效设置键），重复实现合并为公共模块，README/DESIGN
  按现导航与功能重写——净删约 1900 行，行为不变。侧栏导航
  整合，下载页新增状态分类与已完成一键清理，日志与 TG 转存
  记录新增一键清理，登录新增 30 天「记住我」。

## [1.8.0] - 2026-12-11

### Changed / 优化

- **Player API and page speed.** Emby-compatible endpoints used by
  players (items, search, resume, next-up, playback info) dropped
  from seconds to roughly 100–200 ms hot (batched cast queries,
  DTO/JSON fragment caching, grouping decoupled from play-state
  writes). Dashboard and media-home first hits after a restart are
  now under 500 ms (parallel warm-up plus a cross-restart warm
  snapshot). Search runs on an in-memory index with pinyin-initial
  matching (e.g. `dxsmr` finds the show), answering in 3–15 ms hot.
- **播放器接口与页面提速。** 播放器使用的 Emby 兼容接口（条目、
  搜索、继续观看、下一集、播放信息）热请求从秒级降到约
  100–200 毫秒（演职员批量查询、DTO/JSON 片段缓存、分组与
  播放状态解耦）。重启后仪表盘与媒体首页首击均在 500 毫秒内
  （并行预热+跨重启预热快照）。搜索改内存索引，支持拼音首字母
  （如 `dxsmr`），热请求 3–15 毫秒。
- **Direct-link cache hit rate.** The cache TTL cap rose to 24 h so
  long-lived 115 links are no longer truncated, Guangya cache keys
  no longer vary by user-agent, next-episode prefetch keeps links
  alive during playback, and play records now note cache hits.
- **直链缓存命中率。** 缓存 TTL 上限提至 24 小时（长效 115 链
  不再被截断），光鸭缓存键不再随 UA 变化，连播时下一集预取
  持续续命，播放记录新增缓存命中标记。
- **Subscription request volume.** Candidate matching now hard-vetoes
  year and sequel-number mismatches (a 2012 prequel can no longer
  be mistaken for its sequel). Search backs off exponentially when
  the missing-episode set is unchanged (steady-state search
  requests down from ~288/day to ~24–36/day) and returns to the
  fast cadence when new episodes or candidates appear. A failing
  RE0 fallback search no longer aborts the whole check round.
- **订阅请求量与匹配。** 候选匹配新增硬否决（年份不一致、续作
  序号缺失直接拒绝，前作不会再误配续作）。缺集集合未变时搜索
  指数退避（稳态请求约 288 次/天降到 24–36 次/天），有新集或
  新候选自动恢复快节奏。影巢回退搜索失败不再拖垮整轮检查。
- **Image governance.** Poster endpoints serve responsive WebP
  variants (`?w=185|342|780`) with `srcset`, cutting first-screen
  image weight by roughly 15×. Orphan images are pruned with a
  manifest, and the variant cache is capped at 2 GiB with daily
  LRU eviction.
- **图片治理。** 海报端点支持响应式 WebP 变体
  （`?w=185|342|780`）与 `srcset`，首屏图片体积约降 15 倍。
  孤儿图片带清单清理，变体缓存上限 2 GiB、每日 LRU 淘汰。

### Fixed / 修复

- **Daily check-in idempotency.** "Already checked in" replies
  (notably from RE0) are now treated as success instead of being
  retried all day. Once a site succeeds, it is not retried that
  day; genuine failures retry at most 3 times daily. Check-in
  times are customizable on the check-in page itself — cloud-drive
  sources (default 06:13) and PT sites (default 07:30) each have
  their own control with a next-run readout, no settings detour.
  The check-in page shows one status card per site; the history
  section is removed (records are still kept internally).
- **每日签到幂等。**「已经签到过了」类回复（影巢）改为按成功
  处理，不再整日重试；当日成功后不再重复签到，真失败每日最多
  重试 3 次。签到时间可在签到页直接自定义——云盘源（默认
  06:13）与 PT 站点（默认 07:30）各一个控件并回显下次运行
  时间，不再跳转设置。签到页每站只留一张今日状态卡，历史栏
  已删除（后端记录仍保留）。
- **Guangya scan freshness.** Directory snapshots expire after 1 h
  (was effectively 24 h) and archive events invalidate the affected
  show's snapshot, so newly archived episodes no longer wait for
  the next full scan to appear.
- **光鸭扫描新鲜度。** 目录快照有效期收紧为 1 小时（此前实际
  24 小时），归档事件会失效对应剧集的快照，新归档单集不再
  等下一轮全量扫描才出现。

### Changed / 变更

- **Playback module renamed.** The playback package is now
  `app/playback/`; the playback-record and direct-link-cache tables
  are renamed to `play_records` / `url_cache` (automatic in-place
  migration on startup, all data kept), and the empty legacy
  proxy-server table is dropped. No user-visible behavior changes.
- **播放模块改名清理。** 播放包改为 `app/playback/`；播放记录与
  直链缓存表改名为 `play_records` / `url_cache`（启动时自动
  原地迁移，数据全保留），空置的旧反代服务器表删除。用户可见
  行为无变化。

## [1.7.0] - 2026-12-11

### Removed / 移除

- **Emby playback reverse proxy removed.** The 8131 listener, proxy
  server management (CRUD and UI), and the PlaybackResolver/Emby
  client chain are gone. Playback runs entirely through the built-in
  media server (8140) with cloud-drive direct links. Playback
  records, the direct-link cache, and their tables are kept,
  so dashboard play statistics and history are unaffected. The
  Telegram per-event switches "direct-link failure" and "proxy
  started" are removed. **Upgrade note:** remove any `8131:8131`
  port mapping from your Compose file and point Emby clients at the
  media server (8140) instead of the old proxy address.
- **删除 Emby 播放反代整链。** 8131 监听、反代服务器管理（CRUD
  与 UI）、PlaybackResolver/Emby 客户端链全部移除，播放统一走
  自建媒体服务端（8140）直链解析。播放记录、直链缓存与
  其数据表保留，仪表盘今日播放/命中率不受影响。TG
  分事件开关移除「直链失败」「反代启动」两项。**升级提示：**
  请从 Compose 中删除 `8131:8131` 端口映射，并把 Emby 客户端
  改连媒体服务端（8140），不再使用旧反代地址。

### Fixed / 修复

- **Subscription check "missing query parameter".** Movie
  subscriptions could fail every poll when one source's fallback
  search dropped the title keyword. The fallback now sends an
  encrypted query payload, a single failing source no longer aborts
  the whole round, and an unreleased movie correctly reports
  "waiting for resources".
- **订阅检查「缺少查询参数」。** 电影订阅在某来源回退搜索丢弃
  标题关键词时整轮报错。回退搜索改用加密查询载荷，单源失败不
  再拖垮整轮，未上映电影正确显示「等待资源」。

### Changed / 优化

- **Media home speed and layout.** The poster-wall home went from
  ~23.5s to ~12ms hot (grouped-query optimisation plus a generation
  cache). "Recently added" now aggregates episodes per series — one
  card per show labelled with the latest episode — and loads more
  as you scroll; the poster grid is more compact (9 columns on
  desktop, 4 on mobile). Discovery pages dropped from ~6.5–11s to
  ~0.3–0.9s via local library annotation and cache-first rendering.
  Cold playback start improved to ~1.3s on both drives. About 300
  lines of dead code were removed.
- **Sidebar settings entry renamed.** The lone "Settings Center" item under the Settings group is now simply "Settings", and the page title matches.
- **侧栏设置入口改名。** 「设置」组下唯一的「设置中心」一项改为「设置」，页面标题同步。
- **媒体首页速度与版式。** 海报墙首页从约 23.5 秒降到热请求
  约 12 毫秒（分组查询优化+代际缓存）。「最近添加」按剧聚合
  ——一部剧一张卡并标注最新集——下滑无限加载；海报网格更紧凑
  （桌面 9 列、移动端 4 列）。发现页从约 6.5–11 秒降到约
  0.3–0.9 秒（本地库标注+缓存先行）。双网盘冷起播均约 1.3
  秒。另清理约 300 行死代码。


## [1.6.0] - 2026-12-11

### Changed / 优化

- **Built-in community license.** New installs are ready to use
  immediately: an offline signed license token is bundled with the
  release — permanent, full-featured, not machine-bound, no
  activation code and no online re-verification (the license server
  is never contacted, so it works fully offline). Upgrading from
  v1.1.0–v1.5.0 takes over automatically, including expired or
  revoked keys, without locking. The license page shows
  “社区授权已内置 · 永久 · 全功能”; the license server stays up so
  older versions' online verification is unaffected.
- **社区授权内置。** 安装即用：离线签名授权随包内置，永久、
  全功能、不绑机器，无需激活码、不再联网复核（永不联系授权
  服务器，离线可用）。v1.1.0–v1.5.0 升级自动接管，含已过期/
  已吊销的旧授权，不会锁死；授权页显示「社区授权已内置 ·
  永久 · 全功能」。授权服务器继续运行，旧版本在线校验不受
  影响。

## [1.5.0] - 2026-12-11

### Added / 新增

- **PT site module.** NexusPHP site management (encrypted cookies),
  multi-site search with free-first ranking, one-click push to
  qBittorrent, PT subscriptions that chase missing episodes, and
  daily automatic check-in.
- **PT 站点模块。** NexusPHP 站点管理（cookie 加密存储）、
  多站搜索（免费优先排序）、一键推送 qBittorrent、按缺集
  追更的 PT 订阅、每日自动签到。
- **RE0 source and 115 check-in.** RE0 （影巢） search, unlock and
  transfer, check-in and Telegram direct access join the candidate
  sources; 115 automatic check-in added.
- **影巢来源与 115 签到。** 影巢搜索/解锁转存/签到与 TG 直达
  接入候选源；新增 115 自动签到。
- **Real media info and multi-version merging.** Media streams are
  imported from Emby and lazily probed with ffprobe, so players
  show real resolution/codec/audio tracks. The same episode from
  two sources merges into one item with multiple versions. Library
  covers are generated as poster montages.
- **真实媒体信息与多版本合并。** 媒体流自 Emby 导入并以
  ffprobe 懒探测补齐，播放器显示真实分辨率/编码/音轨；同一集
  双来源合并为一条目多版本；媒体库封面为海报拼图生成。

### Changed / 优化

- Settings consolidated into a five-group center with separate
  subscription-settings and PT-settings pages and a slimmer
  sidebar; dashboard poster wall scrolls horizontally in two rows
  and library grids load infinitely. Settings, dashboard and PT
  search are much faster; `healthz` answers in milliseconds.
- 设置整合为五组设置中心，订阅设置与 PT 设置独立成页，侧栏
  更精简；仪表盘海报墙双行横滑、媒体库无限滚动。设置页/
  仪表盘/PT 搜索大幅提速，`healthz` 毫秒级响应。

### Fixed / 修复

- Cast display, playback statistics, PT search garbled text and
  long-title overflow, qBittorrent 5.x completion detection, dead
  radar channels; subscription in-library checks now use the local
  database.
- 演职员显示、播放统计、PT 搜索乱码与长标题溢出、
  qBittorrent 5.x 完成判定、失效雷达频道；订阅入库判定改查
  本地库。

### Removed / 移除

- CloudDrive2 integration removed; archiving now polls the cloud
  APIs directly.
- 移除 CloudDrive2 集成，归档改走网盘 API 轮询。

## [1.4.1] - 2026-12-11

### Added / 新增

- One-click delete for archive history and playback records
  (per-row delete and clear-all, records only, with confirmation).
- 归档历史与播放记录一键删除（逐行删/清空，仅删记录，
  带确认）。

### Changed / 优化

- Dashboard poster wall of the 12 most recently added movies/series
  replaces the recent-activity card; dashboard cards and sidebar
  groups collapse into drawers with persisted state; mobile list
  cards are tighter.
- 仪表盘以最近添加 12 部影视海报墙替代最近动态卡；仪表盘
  卡片与侧栏分组可折叠且记忆状态；移动端列表卡更紧凑。

## [1.4.0] - 2026-12-11

### Added / 新增

- Dedicated media-server panel at `/media-server`: library
  management and root-directory editing, one-click scanning with
  progress, cast/crew backfill progress, media-user and API-key
  management, playback activity, and image maintenance.
- 媒体服务端专属面板（`/media-server`）：媒体库管理与根目录
  编辑、一键扫描与进度、演职员补全进度、媒体用户与 API
  密钥管理、播放动态、图片维护。

### Changed / 优化

- Poster wall and home page cached for 30 seconds, series-detail
  queries batched, images cached for seven days with 304 support,
  indexes and count caching completed.
- 海报墙与首页 30 秒缓存，剧集详情批量查询，图片 7 天长缓存
  +304，索引与计数缓存补齐。

## [1.3.1] - 2026-12-10

### Fixed / 修复

- Playback priority lane and cold-start fixes (115 cold start
  14.2s → 1.7s, Guangya 0.5–1.5s); Guangya scan `.strm` mapping
  and snapshot TTL fixes; CI test-stability fixes.
- 播放优先通道与冷启动修复（115 冷起播 14.2 秒→1.7 秒、
  光鸭 0.5–1.5 秒）；光鸭扫描 `.strm` 映射与快照 TTL 修复；
  CI 测试稳定性修复。
- Security fix for the `client_ip` forwarded-header trust boundary.
- `client_ip` 转发头信任边界安全修复。

### Changed / 优化

- Settings center cleaned up (login-sessions panel removed, revoked
  API keys deleted immediately); dashboard tunnel card removed;
  known-stopped containers no longer counted as anomalies.
- 设置中心清理（移除登录会话面板，吊销的 API 密钥立即
  删除）；仪表盘移除隧道卡；已知停止的容器不再计异常。

## [1.3.0] - 2026-12-10

### Added / 新增

- Built-in Emby-compatible media server on port 8140 with
  multi-root libraries, TMDB cast/crew metadata and an Emby
  importer; API-native 115/Guangya scanning and archiving with
  snapshot caches (no FUSE mount required).
- 内置 Emby 协议兼容媒体服务端（8140 端口）：多根目录
  媒体库、TMDB 演职员元数据、Emby 导入器；115/光鸭扫描与
  归档走原生 API + 快照缓存，无需 FUSE 挂载。
- Direct unlock-and-transfer from resource-site links/posts via
  Telegram bot or web UI; grouped archive notifications with
  poster images; image maintenance (orphan cleanup, WebP, compact
  sizes) and log cleanup; 17 discovery boards.
- 资源站链接/帖子经 TG 机器人或网页直达解锁转存；归档通知
  分组带海报图；图片维护（孤儿清理/WebP/紧凑尺寸）与日志
  清理；17 个发现榜单。

### Changed / 优化

- Settings streamlined into a six-group Settings Center.
- 设置整合为六组设置中心。

### Removed / 移除

- License environment-variable bypass removed.
- 移除授权环境变量旁路。

## [1.2.0] - 2026-12-10

### Added / 新增

- Built-in media server (Emby-protocol compatible) so Tesee can replace a
  standalone Emby container: a dedicated listener on port 8140 (configurable
  in Settings → 媒体服务端（自建）, restart to apply), media libraries over
  the existing STRM library with TMDB scraping, direct-link playback
  (115/Guangya, no transcoding), resume/next-up, images, and a new `media`
  license feature bit (existing licenses are backfilled server-side).
  Docker deployments must map the new port (`8140:8140` in compose).
  内置媒体服务端（Emby 协议兼容），可替代独立 Emby 容器：独立监听
  8140 端口（设置中心「媒体服务端（自建）」可改，重启生效），媒体库
  复用现有 STRM 库与 TMDB 刮削，播放走 115/光鸭直链（无转码），
  支持断点续播/下一集/图片，并新增授权功能位 `media`（存量授权由
  服务器回填）。Docker 部署需在 compose 中同步映射 `8140:8140`。
- Media web UI: library home with continue-watching and recently-added
  poster walls, library grids with search and pagination, item detail
  pages (genres, rating, season/episode lists with played markers), and an
  HTML5 web player with resume seeking, periodic progress reporting, and
  subtitle tracks (SRT/ASS converted to WebVTT on the fly, served
  same-origin under `/media/subtitles/...`). Settings gain media library
  and media user management plus per-library scan triggers.
  媒体网页端：媒体库首页（继续观看/最近添加海报墙）、媒体库海报
  网格（搜索+分页）、条目详情（流派/评分/季集列表与已播标记）、
  HTML5 网页播放器（断点续播、周期进度上报、字幕轨，SRT/ASS
  即时转 WebVTT 并经 `/media/subtitles/...` 同源下发）。设置中心
  新增媒体库与媒体用户管理及逐库扫描。
- Emby data migration importer: dry-run preflight report (per-library
  item counts, play-state counts, image hit rate, unmapped items,
  warnings) and a background formal import from an Emby `library.db`
  plus optional `metadata` directory, mapping play states onto an
  existing media user or auto-creating users by Emby username.
  Emby 数据迁移导入器：dry-run 预检报告（各库条目数、播放状态数、
  图片命中率、无法映射清单、警告）与后台正式导入，数据源为 Emby
  的 `library.db` 与可选 `metadata` 目录，播放状态可归入现有媒体
  用户或按 Emby 用户名自动建用户。

## [1.1.1] - 2026-12-09

### Changed / 优化

- Round 4 optimization: task list pages (archive/sync/rapid/clean,
  dashboard) now fetch each task's latest run in one batched query
  (`latest_runs_by_task`) instead of one query per task; the
  dashboard's "today archived" count is a single SQL `COUNT` instead
  of scanning 1000 history rows in memory; subscription detail and
  transfer pages filter unlock/transfer records in SQL
  (`sub_id` / `unlock_ids` / `pan`) instead of loading 300 rows and
  filtering in Python. Status polling is staggered: `/api/status`
  fires immediately and `/api/system-status` 5 seconds later on the
  same shared 30-second timer, with an in-flight guard so slow
  networks never stack requests. Poster images: the first row loads
  eagerly with `fetchpriority="high"`, the rest stay lazy with
  `decoding="async"`. CSS cleanup: merged duplicate `.poster` /
  `.pager` / `.field-error` rules and removed unreferenced
  `.plain-list` / `.skeleton-poster-row`.
  第四轮优化：任务列表页（归档/同步/秒传/清理与仪表盘）改用一次
  批量查询取全部任务最新运行记录（`latest_runs_by_task`），不再逐
  任务查询；仪表盘「今日归档成功」改单次 SQL COUNT 聚合，不再拉
  1000 条历史内存计数；订阅详情与转存页的解锁/转存记录改 SQL 层
  过滤（`sub_id` / `unlock_ids` / `pan`），不再拉 300 条再内存筛。
  状态轮询错峰：共享 30 秒定时器内 `/api/status` 立即发、
  `/api/system-status` 延迟 5 秒发，并加在途守卫，慢网络不叠加
  请求。海报图：首行 eager + `fetchpriority="high"`，其余保持
  lazy + `decoding="async"`。CSS 清理：合并重复的 `.poster` /
  `.pager` / `.field-error` 规则，删除无引用的 `.plain-list` /
  `.skeleton-poster-row`。

### Added / 美化

- Round 4 polish: design tokens (`--space-*`, `--radius-*`,
  `--shadow-*`, `--transition-*`) unify spacing, corners, shadows
  and motion across both themes; entry cards get a soft shadow and
  a 1px hover lift; badges gain matching borders; buttons, inputs
  and links get unified hover/active/disabled/focus-visible states.
  Empty lists (subscriptions, archive history, tasks, transfers,
  unlocks, playback records and more) now share one empty-state
  style: icon, one-line explanation and an action button where one
  exists. Motion stays restrained: an 180ms page fade-in, a ringed
  running-dot pulse and the existing skeleton shimmer, all disabled
  under `prefers-reduced-motion`. The dashboard system card gains
  per-section icons, a level-colored left bar, larger headline
  numbers and a bigger overall badge. The login page adds a
  gradient top bar and a feature list; the license page gains a
  hero header with a key icon and a short "how licensing works"
  list. Mobile: safe-area padding on sticky action bars, unified
  card gaps, and a saturated frosted top bar.
  第四轮美化：新增设计令牌（`--space-*`、`--radius-*`、
  `--shadow-*`、`--transition-*`），双主题统一间距、圆角、阴影与
  动效；条目卡片柔和阴影 + hover 微升 1px；徽标补同色边框；
  按钮/输入框/链接补齐 hover、active、disabled、focus-visible
  状态。订阅、归档历史、任务、转存、解锁、播放记录等空列表统一
  空状态样式（图标 + 一句话 + 行动按钮）。动效克制：180ms 页面
  淡入、运行状态点呼吸光圈、骨架屏 shimmer，`prefers-reduced-motion`
  下全部关闭。仪表盘系统卡：分区小图标、状态色左边条、大数字
  层级与更醒目的总状态徽标。登录页加渐变顶条与功能列表；授权页
  加品牌头（钥匙图标 + 授权说明列表）。移动端：粘性操作栏底部
  安全区、卡片间距统一、顶栏饱和毛玻璃。

## [1.1.0] - 2026-12-09

### Added / 新增

- License activation (client side): Tesee now requires a license key
  verified online by the license server (default
  `https://license.899215.xyz`, overridable via `TESEE_LICENSE_SERVER`).
  Activation binds a machine fingerprint (persisted UUID plus hostname
  and machine-id hash); the server issues an Ed25519-signed token that
  Tesee verifies locally and re-verifies daily. Core features (archive
  and STRM sync, subscriptions, playback proxy, 115 rapid transfer,
  discover/downloads) are gated per feature flag in middleware,
  schedulers and the playback proxy. If the license server is
  unreachable, a 7-day grace period keeps everything running with a
  banner; explicit revocation or expiry locks immediately. A signed
  end-of-life token can be imported to unlock permanently if the
  license service ever shuts down. Existing installs start unlicensed
  after upgrading and activate from the new activation page or the
  License section in Settings. License state changes can notify via
  Telegram (new "license" event toggle).
  新增授权激活（客户端）：Tesee 核心功能需授权 key 联网验证后使用
  （默认授权服务器 https://license.899215.xyz，可用环境变量
  TESEE_LICENSE_SERVER 覆盖）。激活绑定机器指纹（持久化 UUID +
  hostname 与 machine-id 哈希），服务器签发 Ed25519 签名令牌，本地
  验签、每日复验；归档与 STRM 同步、订阅追更、播放反代、115 秒传、
  发现与下载联动按功能位在中间件、调度器与播放反代三层门控。
  授权服务器连不上时有 7 天宽限期（功能照常 + 横幅提示），明确吊销
  或过期则立即锁定；可导入终局令牌在授权服务关停时永久解锁。老用户
  升级后默认未激活，在新增的激活页或设置中心「授权」分组完成激活。
  授权状态变化可经 Telegram 通知（新增「授权状态」事件开关）。

- Archive history now supports renaming successfully archived files:
  correct the title, year, TMDB id, media type, season or episode,
  preview the recomputed target and STRM paths, then execute the move.
  The media file and STRM move together, STRM content is rewritten to
  the new target, existing destinations are never overwritten, empty
  old directories are cleaned up, history is updated, and Emby is
  refreshed. Changing the TMDB id or media type backfills genre/origin
  fields from TMDB detail when an API key is configured so category
  rules keep working.
  归档历史新增成功记录重命名：可修正标题、年份、TMDB ID、媒体类型、
  季与集，先预览按任务规则重算的目标与 STRM 路径，再执行移动。媒体
  文件与 STRM 一起移动，STRM 内容同步改写新目标，已有目标不覆盖，
  旧空目录自动清理，历史记录回写并刷新 Emby；改 TMDB ID 或媒体类型
  时，若已配置 TMDB 密钥，会补查详情的类型/地区字段以保证分类规则正确。

### Fixed / 修复

- Movie subscriptions no longer stay stuck on a stale transfer failure:
  completion now combines successful transfers with an Emby movie lookup
  by TMDB id (backfilling `emby_item_id`), owned counts merge Emby and
  transfer inference, and `state_reason` is recomputed from the latest
  facts every refresh for both movies and series, so an old `failed`
  disappears once a transfer succeeds. Completed movies no longer unlock
  duplicate copies.
  电影订阅不再粘滞旧转存失败：完成判定综合成功转存与 Emby 按 TMDB
  查电影（回填 emby_item_id），已入库合并 Emby 实查与转存推算，
  state_reason 每轮按最新事实重算（电影与剧集一致），成功后旧失败
  即清除；已入库电影不再重复解锁副本。

### Changed / 变更

- All follow-up (追更) subpages — subscriptions, subscription detail
  (candidates, ledger, unlocks, transfers), unlock records, transfers
  and retry queue, rules, check-ins and radar — now use compact record
  cards: title with status pills on one line (poster left of the title
  on subscription cards), 2–3 compact meta lines with empty values
  omitted, actions on one bottom row with delete de-emphasized. Unlock
  records show Chinese status labels and intuitive points changes
  (e.g. `337 → 337（0 积分）`, `-5`).
  追更全部子页（订阅、订阅详情含候选/台账/解锁/转存、解锁记录、
  转存与重试队列、规则、签到、雷达）改用紧凑记录卡：标题与状态
  小徽标同行（订阅卡海报在标题左侧）、元信息 2–3 行紧凑排列且空值
  不占行、操作按钮底部一行且删除弱化；解锁记录状态显示中文，
  积分变化直观呈现（如「337 → 337（0 积分）」「-5」）。

### Fixed / 修复

- 115 login status no longer falsely reports "expired" for wechatmini-slot
  cookies: `check/sso` returns `state=0` with a `user_id` for those
  sessions, so login validity is now judged by errno 99 (expired) and
  the presence of `user_id`/`userid`, not `state` alone.
  115 登录状态不再对 wechatmini 槽位 cookie 误报「已过期」：该槽位在
  check/sso 返回 state=0 但带 user_id，现按 errno 99 与 user_id 判定登录有效性。

### Changed / 变更

- Task list pages (STRM sync, archive, rapid transfer, cleanup) now use
  compact task cards instead of the generic table-to-card layout: task name
  with small status pills (enabled/dry-run/real), a single-line truncated
  path row, a compact meta line (schedule, last run — "未运行" instead of a
  lone placeholder dash), and an action row with the primary action first
  and delete de-emphasized as a small ghost button. Status pills are now a
  shared `.pill` style, and badges inside mobile table cells no longer
  stretch to full-width bars.
  任务列表页（STRM 同步、归档、秒传、清理）改用紧凑任务卡：卡头任务名
  加状态小徽标（启用/演练/真实）、路径单行截断、元信息紧凑一行（定时、
  上次运行，未运行不再显示孤立占位「—」）、操作行主按钮在前、删除弱化
  为小号幽灵按钮；徽标抽为通用 `.pill` 样式，移动端表格内徽标也不再
  被拉成整行色条。

### Fixed / 修复

- 115 QR login no longer fails on WAF TLS handshake stalls: QR token/status/
  login requests retry transport-layer failures up to 3 attempts (1s/2s
  backoff), discarding the pooled httpx connection before each retry; HTTP
  and business errors are not retried. Status polling treats transient
  failures as "keep waiting" (preserving the scanned state) and only errors
  after 5 consecutive failures, prompting a QR refresh; QR start errors are
  sanitized into friendly messages instead of raw exceptions.
  115 二维码登录不再因 WAF 的 TLS 握手卡死而失败：二维码取码/查状态/
  换登录态请求对传输层失败自动重试（共 3 次，间隔 1s/2s），重试前丢弃
  连接池中的坏连接；HTTP 与业务错误不重试。状态轮询把瞬时失败视为继续
  等待（保留已扫码状态），连续失败 5 次才报错并提示刷新二维码；生成
  二维码失败时只展示友好文案，不再回显原始异常。
- Subscription anti-pollution hardening: TMDB season episode count is now
  stored (and backfilled on poll) as a hard cap — `candidate_max_ep` can no
  longer exceed it, so resources from a different show bleeding in through
  keyword search cannot fabricate phantom missing episodes. Candidates whose
  TMDB id mismatches the subscription, or whose title does not credibly match
  the subscription title, are recorded as skipped with the reason and take no
  part in missing-episode accounting. Completion now requires the TMDB status
  Ended/Canceled (or a complete-set candidate); polluted stored values are
  clamped and recomputed automatically on the next refresh.
  订阅追更防污染：TMDB 季集数落库并在轮询时回填，作为集数上限的硬钳制，
  关键词串扰的异名资源再也抬不出幻影缺集；TMDB id 与订阅不一致或标题
  明显不匹配的候选落库标记跳过并记录原因，不参与缺集口径；完结判定需
  TMDB 状态 Ended/Canceled（或完结候选）；存量被污染的集数上限在下一次
  刷新时自动钳制重算。
- Transfer dead loop on dead share links: when a transfer ends in a terminal
  status (`invalid_link` / `needs_manual`), the candidate is now marked
  `invalid` (terminal, with the reason recorded) and its unlock log is marked
  with the same status, so later polling rounds no longer re-transfer the
  dead link or re-notify. Ordinary failures still keep the candidate
  `unlocked` for idempotent retry. Transfer-failure Telegram notices are
  deduplicated per link + pan + status via the transfer ledger.
  死链转存死循环修复：转存以终态（`invalid_link`/`needs_manual`）失败时，
  候选置 `invalid` 终态并记录原因、解锁记录同步标记，后续轮询不再重复
  转存死链接或重复通知；普通失败仍保持 `unlocked` 幂等重试。转存失败
  TG 通知按链接+网盘+状态经转存台账去重，同一死链接只通知一次。

### Changed / 变更

- Discover rankings now use a responsive poster-card grid (2 columns on
  mobile, 4–5 on desktop) with status badges overlaid on posters,
  expandable overviews, Shanghai-local cache timestamps, and a clear
  “暂无评分” label for unreleased or unrated titles.
  发现页榜单改为响应式海报卡片网格（移动端 2 列、桌面端 4–5 列），
  状态徽标叠在海报上，简介可展开，缓存时间按 Asia/Shanghai 显示，
  未上映或无评分条目显示「暂无评分」。

## [1.0.0] - 2026-12-08

### Added / 新增

- **Unified media console (round 1)**: archiving (watch → recognize → rename +
  STRM → Emby refresh + Telegram push), STRM sync, 115 rapid transfer,
  subscription tracking (HDHaven/Juying polling, unlock-and-transfer audit,
  channel radar, daily check-ins), and an Emby playback reverse proxy with
  cloud-drive direct-link redirects, merged into a single application with a
  sidebar, live status bar, and a dashboard with one system card, business
  metrics, and a merged activity timeline.
  **统一媒体控制台（第一轮）**：归档（监控 → 识别 → 改名并生成 STRM → Emby 刷新
  与 Telegram 推送）、STRM 同步、115 秒传、订阅追更（积分资源站/聚影轮询、解锁转存
  审计、频道雷达、每日签到）与 Emby 播放反代（网盘直链 302）合并为单一应用，
  带侧边栏、实时状态栏，以及系统单卡 + 业务指标 + 合并活动时间线的仪表盘。
- **Performance & settings round (round 2)**: status API ETag/304 caching,
  TMDB result caching (7 days), Emby item cache (60 s), SQLite tuning, a
  slim multi-stage Docker image with healthcheck and log rotation, and a
  shared HTTP connection pool; settings search with highlight, a
  configuration completeness checklist, redacted/encrypted settings
  export-import with snapshot rollback, change auditing, and collapsible
  sections; skeleton screens, unified toasts, duplicate-submit protection,
  server-side pagination (50 per page), lazy poster loading, accessibility
  focus/labels, and a PWA offline page.
  **性能与设置轮（第二轮）**：状态接口 ETag/304 缓存、TMDB 搜索落库缓存
  （7 天）、Emby 条目 60 秒缓存、SQLite 调优、多阶段瘦身 Docker 镜像
  （healthcheck、日志轮转）与共享 HTTP 连接池；设置搜索高亮、配置完成度
  清单、脱敏/加密的设置导出导入（快照回滚）、变更审计与分组折叠；骨架屏、
  统一 toast、防重复提交、服务端分页（每页 50）、海报懒加载、无障碍
  焦点/标签与 PWA 离线页。
- **Themes, global search, shortcuts & CI (round 3)**: dark/light themes with
  full CSS-variable coverage (persisted in `localStorage` plus a cookie
  fallback read before first paint), a top-bar global search with 250 ms
  debounce, grouped results, and keyboard navigation, keyboard shortcuts
  (`g d` / `g s` / `g p`, `/`, `?` help overlay), a visible `Tesee v1.0.0`
  version in the footer and system card, GitHub Actions CI (pytest on
  Python 3.12 with workflow YAML validation), and multi-architecture
  (amd64/arm64) Docker images published to GHCR on `v*` tags.
  **主题、全局搜索、快捷键与 CI（第三轮）**：深色/浅色双主题（CSS 变量全覆盖，
  偏好存 `localStorage` 并以 cookie 兜底、首屏前读取防闪烁）、顶栏全局搜索
  （250ms 防抖、分组结果、键盘导航）、键盘快捷键（`g d` / `g s` / `g p`、
  `/`、`?` 说明浮层）、页脚与系统卡显示 `Tesee v1.0.0`、GitHub Actions CI
  （Python 3.12 跑 pytest 并校验 workflow YAML），以及 `v*` 标签触发的
  amd64/arm64 多架构 Docker 镜像发布到 GHCR。

### Changed / 变更

- All settings consolidated into one settings center (`/settings`) with
  eight anchored sections; legacy settings URLs redirect (303) to the
  matching section so old bookmarks keep working.
  全部设置收敛到 `/settings` 设置中心单页（八个锚点分组）；旧设置入口
  303 跳转到对应分组，旧书签不断。
- Unlock automation is paused by default: `auto_unlock` off, or a per-run /
  daily cap of 0, means paused; caps must be confirmed before enabling.
  解锁自动化默认暂停：`auto_unlock` 关闭或单轮/每日上限为 0 即暂停，
  启用前需确认积分预算。

### Security / 安全

- Secrets are stored encrypted, never echoed in pages or logs; all log
  output passes through a redaction filter that masks tokens, keys,
  cookies, and authorization headers.
  密钥加密存储、页面与日志不回显明文；全部日志经脱敏过滤器打码
  token、密钥、Cookie 与 Authorization 头。

[1.0.0]: https://github.com/cpx8906115/Tesee/releases/tag/v1.0.0
