# Changelog / 更新日志

All notable changes to Tesee are documented in this file. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres
to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

Tesee 的重要变更记录于此文件。格式遵循
[Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，版本遵循
[语义化版本](https://semver.org/lang/zh-CN/)。

## [1.7.0] - 2026-12-11

### Removed / 移除

- **Emby playback reverse proxy removed.** The 8131 listener, proxy
  server management (CRUD and UI), and the PlaybackResolver/Emby
  client chain are gone. Playback runs entirely through the built-in
  media server (8140) with cloud-drive direct links. Playback
  records, the direct-link cache, and the `redia_*` tables are kept,
  so dashboard play statistics and history are unaffected. The
  Telegram per-event switches "direct-link failure" and "proxy
  started" are removed. **Upgrade note:** remove any `8131:8131`
  port mapping from your Compose file and point Emby clients at the
  media server (8140) instead of the old proxy address.
- **删除 Emby 播放反代整链。** 8131 监听、反代服务器管理（CRUD
  与 UI）、PlaybackResolver/Emby 客户端链全部移除，播放统一走
  自建媒体服务端（8140）直链解析。播放记录、直链缓存与
  `redia_*` 数据表保留，仪表盘今日播放/命中率不受影响。TG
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

### Changed / 变更

- **Built-in community license — install and go.** The release now
  embeds an offline Ed25519-signed community token (permanent, all
  features, not bound to any machine). Tesee verifies it locally at
  startup and never contacts a license server: no activation key, no
  daily re-verification, no grace countdown. Upgrades from
  v1.1.0–v1.5.0 are covered automatically, including previously
  expired or revoked states. The license page now shows the built-in
  status. The online activation path remains only for builds without
  the bundled token and an explicitly configured
  `TESEE_LICENSE_SERVER`; the license server stays up for older
  installs.
- **内置社区授权，安装即用。** 发布包内嵌离线 Ed25519 签名的社区
  授权令牌（永久、全功能、不绑定机器），启动时本地验签，永远不
  连接授权服务器：无需激活码、无每日复验、无宽限倒计时。从
  v1.1.0–v1.5.0 升级自动覆盖，包括此前已过期或被吊销的状态。
  授权页改为展示内置状态。在线激活路径仅保留给无内置令牌且
  显式配置 `TESEE_LICENSE_SERVER` 的构建；授权服务器保持运行，
  旧版本复验不受影响。

## [1.5.0] - 2026-12-11

### Added / 新增

- **PT site module.** NexusPHP site management (cookie stored
  encrypted), multi-site search with free-first ranking and one-click
  push to qBittorrent, PT subscriptions that compute missing episodes
  against the local library and TMDB totals, and daily automatic
  check-in per site (failures notify via Telegram). Site domains are
  user-configured; none are baked in.
- **PT 站点模块。** NexusPHP 站点管理（Cookie 加密保存）、多站
  搜索（免费优先排序、一键推送 qBittorrent）、PT 订阅（按本地库
  与 TMDB 总集数算缺集）、每日自动签到（失败才通知）。站点域名
  由用户自行配置，代码不写死任何站点。
- **RE0 （影巢） source.** A fourth subscription source with the same
  unlock gating, points ledger and transfer pipeline as the existing
  sources; account binding in subscription settings, daily check-in,
  and Telegram/web direct transfer for RE0 links.
- **影巢 RE0 来源。** 第四条订阅来源，解锁门控、积分台账与转存
  链路与既有来源一致；追更设置中绑定账号，每日自动签到，TG 与
  网页均可直达转存影巢链接。
- **115 daily check-in.** Automatic points check-in for 115 alongside
  the existing site check-ins, with a status card and manual button.
- **115 自动签到。** 与既有站点签到并列的 115 积分签到，含状态
  卡与手动按钮。
- **Real media info.** Media streams (video/audio/subtitle tracks,
  size, bitrate) are imported from an existing Emby library and
  lazily probed with ffprobe for new items; item details and
  playback sources expose the real streams instead of filename
  guesses.
- **真实媒体信息。** 从既有 Emby 库导入媒体流（视频/音频/字幕轨、
  大小、码率），新条目以 ffprobe 懒探测补齐；详情与播放源展示
  真实流信息，不再靠文件名猜测。
- **Multi-version merging.** The same episode or movie from multiple
  drives is merged into one item with multiple selectable media
  sources; progress, resume and search operate on the merged item.
- **多版本合并。** 同集/同片的多个网盘版本合并为一个条目、多个
  可选播放源；进度、继续观看与搜索按合并条目工作。
- **Library covers.** Each library gets a generated 2×2 poster
  montage cover shown on the media home page and via the image API.
- **库封面。** 每库自动生成 2×2 海报拼贴封面，媒体首页与图片
  接口均可取用。

### Changed / 变更

- **Settings consolidation.** Subscription settings move into the
  subscriptions area, PT site settings into the PT area, and media
  management (libraries, users, keys, import, comparison) into the
  media-server panel; the settings center keeps service configuration
  only. The sidebar is slimmed accordingly.
- **设置整合。** 订阅设置归入追更区、PT 站点设置归入 PT 区、
  媒体管理（库/用户/API Key/导入/对照）归入媒体服务端面板；设置
  中心只保留服务配置，侧边栏同步瘦身。
- **Poster walls.** The dashboard shows 36 posters in two
  horizontally scrolling rows; library pages load posters with
  infinite scroll.
- **海报墙。** 仪表盘 36 部双排横向滑动；库页面无限滚动加载。
- **Legacy mount-tool removal.** The old mount webhook receiver
  and its settings are gone; archive triggering is API-listing
  polling plus manual runs only.
- **移除旧挂载工具。** 删除其 webhook 接收端与相关设置；归档
  触发只走 API 列举轮询与手动运行。
- **Performance pass.** Settings reads are bulk-cached, the settings
  page and dashboard assemble off the event loop / in parallel,
  system status uses stale-while-revalidate caching, PT search runs
  sites in parallel with per-site timeouts, and subscription
  in-library checks read the local database instead of a legacy
  external server. Dashboard, settings and health endpoints drop
  from seconds to well under a second on warm requests.
- **性能优化。** 设置读取批量缓存；设置页与仪表盘移出事件循环/
  并行组装；系统状态 stale-while-revalidate 缓存；PT 搜索多站
  并行+单站超时；订阅入库判定改查本地库。热请求下仪表盘、设置
  页与健康检查由秒级降至亚秒级。

### Fixed / 修复

- Cast (`People`) is always included on item/season/episode lists,
  so players that send explicit `Fields` still show cast; duplicate
  season rows are merged.
- 演员表在条目/季/集列表恒带 `People`，带显式 Fields 的播放器
  也能显示演职员；重复季行合并。
- Playback through the built-in media server now records play
  statistics, so dashboard today/ hit-rate counters are correct.
- 内置媒体服务端的播放计入播放统计，仪表盘今日播放/命中率恢复
  正确计数。
- qBittorrent 5.x JSON add-torrent responses are recognised as
  success (409 treated as already pushed).
- 识别 qBittorrent 5.x 添加种子的 JSON 成功响应（409 视为已
  推送）。
- PT search result subtitles no longer leak raw SVG/JS markup, and
  long torrent titles no longer overflow mobile cards.
- PT 搜索副标题不再泄漏 SVG/JS 标记，长标题不再冲出移动端卡片。
- Radar channels without a public preview are marked dead for the
  day and log at most one warning; repeated radar errors are
  deduplicated per day.
- 无公开预览的雷达频道当日标记跳过、至多一条警告；雷达重复
  错误按日去重。
- People backfill treats TMDB 404s as terminal instead of retrying
  the same dead ids every round.
- 演职员回填对 TMDB 404 终局标记，不再每轮重试失效 id。

## [1.4.1] - 2026-12-11

### Added / 新增

- **One-click delete for archive history and playback records.**
  Each row gains a delete button and the page header a "clear all"
  action (record-only deletion with confirmation; playback-record
  clearing respects the active result filter).
- **归档历史与播放记录一键删除。** 每行新增删除按钮，页头新增
  「一键清空」（只删记录、带确认；播放记录清空按当前结果筛选）。

### Changed / 变更

- **Dashboard poster wall.** The "recent activity" card is replaced
  by a media poster wall showing the 12 most recently added movies
  and series, linking into the media library.
- **首页海报墙。** 「最近活动」卡片替换为媒体库海报墙，展示最近
  入库的 12 部电影与剧集，点击进入媒体库详情。
- **Collapsible drawers.** The dashboard's three cards (system
  status, business overview, media library) and the sidebar
  navigation groups (Overview, Archive, Sync, Rapid upload,
  Subscriptions, Playback, Media, Settings) collapse and expand
  by clicking their headers; open state persists across visits,
  and the group containing the current page opens automatically.
- **抽屉式折叠。** 首页三块卡片（系统情况、业务概览、媒体库）
  与侧边栏目录分组（概览、归档、同步、115 秒传、追更、播放、
  媒体、设置）可点击标题折叠/展开，开合状态跨访问保留，当前
  页面所在分组自动展开。
- **Tighter mobile lists.** Archive history, playback records,
  cleanup/rapid history, sync runs, direct-link cache and code
  lists use compact cards on narrow screens.
- **移动端列表收紧。** 归档历史、播放记录、清理/秒传历史、
  同步记录、直链缓存与秒传码列表在窄屏下改用紧凑卡片。

## [1.4.0] - 2026-12-10

### Added / 新增

- **Dedicated media-server panel.** A new admin page
  (`/media-server`, sidebar "Media server") gathers media-server
  operations on one screen: library root-path editing with coverage
  warnings, one-click scans (per library or all) with live progress,
  cast/crew backfill progress with a manual trigger, playback
  activity (recent plays, resume/played/favourite counts), media
  user management (create, change password, delete with last-user
  protection), API key management (plaintext shown once, revoke
  deletes), and image maintenance entry points (directory stats,
  orphan cleanup with manifest, WebP batch conversion). The
  Settings Center media-server section keeps the configuration
  options and links to the panel.
- **媒体服务端单独面板。** 新增管理页（`/media-server`，侧边栏
  「媒体服务端」）：媒体库根目录编辑与覆盖警告、一键扫描
  （单库/全部，带实时进度）、演职员回填进度与手动触发、
  播放活动（最近播放、继续观看/已播/收藏计数）、媒体用户
  管理（新建/改密/删除，删最后一个用户被拦截）、API Key
  管理（明文只显示一次、吊销即删）、图片维护入口（目录
  统计、孤儿清理+manifest、WebP 批量转换）。设置中心
  「媒体服务端」一节保留配置项并与面板互通链接。

### Performance / 性能

- **Poster wall and detail speed.** Poster-wall list and home JSON
  responses carry a 30-second in-memory cache keyed by item
  generation (writes invalidate immediately; cast backfill marks
  use a separate generation so they no longer flush list caches).
  Series detail assembly now batches season/episode queries
  (`ms_children_batch`) and cast inheritance resolves through a
  recursive CTE — a representative detail dropped from 67 queries
  to 5. Pagination totals and panel counters are cached for
  30 seconds, new indexes cover library/type/sort, parent/episode,
  people-fetch and play-state lookups, and library root-coverage
  counting runs as SQL range counts over the path index instead of
  loading every path into memory.
- **Image caching.** Image endpoints (web API and Emby API) now
  send `Cache-Control: public, max-age=604800` with ETag
  revalidation (304), so players and browsers stop refetching
  posters on every view. Scan-status polling reads in-memory state
  plus cached counters, and image-directory statistics refresh in
  a background thread instead of blocking panel requests.
- **海报墙与详情提速。** 海报墙列表与首页 JSON 增加 30 秒
  内存缓存（键含条目代际，写操作立即失效；演职员回填标记
  走独立代际，不再冲掉列表缓存）。剧集详情季集组装改
  批量查询（`ms_children_batch`），演职员继承改递归 CTE，
  代表性详情查询数 67→5。分页总数与面板计数 30 秒缓存，
  补齐库/类型/排序、父级/集号、人物回填与播放状态索引，
  库根覆盖统计改 SQL 区间计数（走路径索引），不再把全库
  路径拉进内存。
- **图片缓存。** 图片端点（网页 API 与 Emby API）统一
  `Cache-Control: public, max-age=604800` + ETag 条件请求
  （304），播放器与浏览器不再每次回源海报。扫描状态轮询
  只读内存状态与缓存计数，图片目录统计后台线程刷新，
  面板请求不阻塞。

## [1.3.1] - 2026-12-10

### Fixed / 修复

- **Playback cold-start latency.** Drive requests now go through a
  playback priority lane: stream resolution preempts batch work
  (scans, backfills) while overall request rates stay capped, so a
  cold start no longer queues behind library scans. Guangya scan
  results now map video files to their `.strm` logical paths and
  record direct-link file IDs, so Guangya playback resolves in one
  request instead of walking directories per play; duplicate
  entries from the old mapping are merged. The Guangya directory
  snapshot reuse window for entries without version signals is now
  24 hours (was 1 hour, shorter than the scan interval, which
  forced full relists every round).
- **Database lock stalls.** SQLite `busy_timeout` raised from 5s to
  30s, and direct-link cache writes are now asynchronous and
  non-blocking (a failed cache read is treated as a miss), so batch
  writers can no longer stall playback resolution.
- **Client IP trust boundary.** Forwarding headers
  (`CF-Connecting-IP`, `X-Forwarded-For`) are now trusted only when
  the direct peer is loopback or a private-network proxy. With
  direct public exposure, spoofed forwarding headers previously
  let callers rotate their apparent IP and bypass the login
  lockout.
- **Settings and dashboard cleanup.** The login-session section is
  removed from the settings centre (changing the password still
  signs out other sessions); revoking an API key now deletes the
  record instead of leaving revoked rows in the list; the obsolete
  Emby extraction card and the tunnel status card are removed from
  the dashboard, and intentionally stopped containers listed in
  `system_known_stopped_containers` no longer count as anomalies
  (the CPU-cap total now sums running containers only).
- **CI test stability.** A timing-sensitive discover-to-subscribe
  test now polls with a wider window, removing an intermittent CI
  failure.

- **播放冷起播延迟。** 网盘请求新增播放优先级通道：播放取链
  优先于扫描、回填等批处理，总量请求率仍封顶，冷起播不再排在
  媒体库扫描后面。光鸭扫描结果现在把视频文件映射为同名 `.strm`
  逻辑路径并记录直链文件 ID，光鸭播放一次请求即可取链，不再
  逐段翻目录；旧映射产生的重复条目已合并。光鸭目录快照对无
  版本信号条目的复用窗口由 1 小时改为 24 小时（原窗口短于扫描
  间隔，导致每轮全量重列）。
- **数据库锁阻塞。** SQLite `busy_timeout` 由 5 秒提高到 30 秒，
  直链缓存写入改为异步非阻塞（缓存读失败按未命中处理），批处理
  写库不再拖慢播放解析。
- **客户端 IP 信任边界。** 转发头（`CF-Connecting-IP`、
  `X-Forwarded-For`）现在仅当直连对端为回环或内网代理时才
  采信。公网直连时伪造转发头此前可轮换表观 IP、绕过登录锁定。
- **设置与仪表盘清理。** 设置中心删除登录会话栏（改密码仍自动
  踢下线其他会话）；吊销 API Key 改为直接删除记录，不再在列表
  留下已吊销行；仪表盘删除已过时的 Emby 提取卡与隧道状态卡，
  `system_known_stopped_containers` 中有意停用的容器不再计入
  异常（CPU 上限合计只统计运行中的容器）。
- **CI 测试稳定性。** 一个时序敏感的发现页订阅测试放宽轮询
  窗口，消除 CI 偶发失败。

## [1.3.0] - 2026-12-10

### Added / 新增

- **Built-in media server (Emby-protocol compatible).** Tesee now ships
  its own media server on port 8140: existing Emby clients (SenPlayer,
  Infuse, Emby apps) can connect directly. It covers authentication,
  libraries and views, item queries with paging/sorting/search,
  seasons/episodes, resume and next-up, images with ETag caching,
  playback info with direct-link 302 streaming, progress reporting,
  played/favourite flags, subtitles, and library refresh
  notifications. Libraries support multiple root paths (for example a
  115 tree and a Guangya tree merged into one library, with the same
  series merged across roots). A web poster wall with detail and
  playback pages is included, plus a one-time importer that migrates
  an existing Emby library (items, play states, intro markers, and
  images) into Tesee. Scheduled incremental scans run every 6 hours
  by default and skip themselves under high system load; external
  tools can trigger scans through API keys. The media server is
  gated by a new `media` license feature bit (existing licenses are
  backfilled automatically).
  **自建媒体服务端（Emby 协议兼容）**。Tesee 新增 8140 端口的自有
  媒体服务端，SenPlayer、Infuse、Emby 客户端可直接连接：覆盖鉴权、
  媒体库与视图、条目查询（分页/排序/搜索）、季/集、继续观看与下一集、
  带 ETag 缓存的图片、播放信息与直链 302 出流、进度上报、已播/收藏、
  字幕与媒体库刷新通知。媒体库支持多根目录（115 与光鸭两棵树并入一库、
  跨根同剧合并）。附网页海报墙（详情与播放页）与 Emby 数据一键迁移
  （条目、播放状态、片头标记、图片）。定时增量扫描默认 6 小时一轮、
  系统负载过高自动跳过；外部工具可用 API Key 触发扫描。媒体服务端
  由新增的 `media` 授权功能位门控（存量授权自动回填）。

- **Cast and crew metadata.** Scraping now also pulls TMDB credits:
  top-billed cast (up to 20) plus directors, writers, creators, and
  producers, with person records deduplicated across titles and
  profile photos cached locally. Item details expose Emby-style
  `People`, episodes inherit their series' people, `/Persons` search
  and person filmographies are available, and the poster wall shows
  a cast strip linking to person pages. Existing libraries are
  backfilled in the background with rate limiting and resumable
  progress shown in the Settings Center.
  **演职员信息**。刮削新增 TMDB credits：演员前 20 位与导演/编剧/
  主创/制片，人物跨作品去重、头像本地缓存。条目详情提供 Emby 风格
  `People`，单集继承所属剧集人物；支持 `/Persons` 搜索与人物作品
  列表；海报墙详情页有演职员横排并可点进人物页。存量库在后台限速
  回填，断点续跑，进度在设置中心可见。

- **API-native cloud operation (no FUSE mount required).** Scanning
  and archiving for 115 and Guangya now run over the drives' APIs
  with per-directory snapshot caches: unchanged subtrees are skipped
  with zero requests, so steady-state scans cost a handful of
  requests per library root. Downloads organised into a local
  staging folder are rapid-uploaded to 115 automatically (stability
  gate, landing verification, space guard), so the whole
  download → archive → scan chain works without a cloud-drive mount.
  Archive triggering polls the drives' APIs directly, with the
  existing webhook receiver kept for compatibility.
  **云盘 API 原生化（无需 FUSE 挂载）**。115 与光鸭的扫描和归档改走
  网盘 API，带逐目录快照缓存：未变化的子树零请求跳过，稳态扫描每库
  根仅个位数请求。下载整理到本地暂存目录后自动秒传上云（稳定性门、
  落盘核实、空间守卫），下载→归档→扫描全链不再依赖云盘挂载。归档
  触发改为 API 轮询，原 webhook 接收保留兼容。

- **Direct transfer from resource-site links and posts.** Paste a
  resource-site resource link, a bare resource slug, or a whole post
  text (with TMDB id and drive hints) into the Telegram bot or the
  web transfer page: Tesee picks the best matching resource, unlocks
  it, transfers it to the bound drive, and triggers archiving.
  Unlocks at or under a configurable point cap run automatically
  (default: free resources only); anything above asks for
  confirmation first, showing the cost and balance. Already-unlocked
  resources are reused without spending points twice.
  **资源站链接直达转存**。把资源站的资源链接、裸 slug 或整段帖子
  文本（含 TMDB id 与网盘提示）发给 TG 机器人或贴到网页转存页：
  Tesee 自动选最优资源、解锁、转存到已绑定网盘并触发归档。解锁积分
  不超过可配置上限时自动执行（默认仅免费资源），超过先报积分与余额
  请确认；已解锁资源复用链接，不重复扣分。

- **Archive notifications with poster images.** Archive completion
  notifications are now grouped per series/season or film and sent
  as a poster photo with a rich caption (title, episode range,
  rating, category, quality, size, storage, TMDB id, elapsed time,
  synopsis, and a 4K hint where applicable), falling back to plain
  text if the photo send fails.
  **归档通知带海报图**。归档完成通知按同剧同季/同片合并，改为海报图
  + 富文本说明（标题、集数范围、评分、归类、质量、大小、存储、
  TMDB ID、用时、简介，4K 内容附提示），发图失败自动回落纯文本。

- **Image maintenance and log cleanup.** A new image-maintenance
  section reports image totals by kind and format, scans for orphan
  images (files no longer referenced by any item), and deletes them
  directly with an on-disk manifest. New downloads can be stored as
  WebP (quality 80, only kept when smaller) with a resumable batch
  conversion for existing images, and a compact size tier
  (w342/w780) joins the existing sized tier. A log-and-data cleanup
  section shows reclaimable rows/bytes per category (app logs,
  archive/transfer/staging history, expired caches) with one-click
  and daily automatic cleanup under a configurable retention period.
  **图片维护与日志清理**。新增图片维护小节：按类型/格式统计图片、
  扫描孤儿图片（无任何条目引用的文件）并直接删除（清单落盘备查）；
  新下载可转 WebP（质量 80，更小才保留），存量可批量转换（断点
  续跑）；新增「省空间」尺寸档（w342/w780）。新增日志与数据清理
  小节：按类别显示可回收行数/字节（应用日志、归档/转存/暂存历史、
  过期缓存），支持一键清理与按保留天数的每日自动清理。

### Changed / 优化

- **Discovery charts upgraded.** 17 boards (TMDB movies ×6, series
  ×5, Douban ×6), roughly 60–100 items per board, a 10-minute cache
  TTL with background refresh, per-board item counts, and a manual
  refresh button.
  **发现页榜单升级**。17 个榜单（TMDB 电影 6、剧集 5、豆瓣 6），
  每榜约 60–100 条，缓存 TTL 10 分钟并后台刷新，显示每榜条数与
  更新时间，可手动刷新。

- **Settings Center streamlined.** The 12 flat sections are grouped
  into 6 top-level groups (Common, Notifications, Media Server,
  Drives & Transfers, Subscriptions & Discovery, System &
  Maintenance) with rarely used options folded into native
  collapsible "Advanced" areas; every existing option remains
  reachable, and settings search auto-expands folded groups.
  **设置中心精简**。原 12 个平级节重组为 6 个顶层分组（常用、通知、
  媒体服务端、网盘与转存、订阅与发现、系统与维护），低频项收进
  原生「高级」折叠区；原有选项全部保留可达，设置搜索命中折叠项时
  自动展开。

- **Playback startup and scan efficiency.** PlaybackInfo
  pre-resolves the current and next episode's direct links;
  Guangya direct-link resolution gains paging early-stop and
  directory caches, and cold resolution tolerates slow large-folder
  lookups. Library scans run as a per-root pipeline so fast roots
  ingest immediately instead of waiting for the slowest root.
  **起播与扫描效率**。PlaybackInfo 预解析本集与下一集直链；光鸭
  直链解析加分页早停与目录缓存，冷解析可容忍大目录慢查；媒体库
  扫描改为逐根流水线，快根先入库，不等最慢的根。

### Fixed / 修复

- Guangya archive moves used a wrong target-field name that the API
  silently ignored (files landed in the drive root); the correct
  field is now used and verified by listing.
  光鸭归档移动用了接口忽略的目标字段名（文件落到网盘根目录），
  已改用正确字段并以列表核实。
- Guangya directory snapshots never hit because the API reports
  zero modification times; snapshot reuse now falls back to entry
  signatures with a one-hour TTL when no version signal exists.
  光鸭目录快照因接口返回的修改时间恒为 0 而永不命中；无版本信号
  时改用条目签名复用 + 1 小时 TTL 兜底。
- A shared cloud-client lock could be bound to the wrong event loop
  when playback and transfer ran concurrently, failing transfers;
  locks are now created per running loop.
  播放与转存并发时共用客户端锁可能绑定到错误的事件循环导致转存
  失败；锁改为按运行循环惰性创建。
- Guangya video files were misclassified as folders, degrading
  playback to proxy streaming; classification now uses the correct
  entry field.
  光鸭视频文件曾被误判为文件夹导致播放退化为代理出流；已按正确
  字段判定。
- Oversized stock images from imports are replaced with sized
  variants (poster w500, backdrop w1280, stills w300) when the
  replacement is smaller.
  导入的超尺寸存量图片会被缩图版本替换（海报 w500、背景 w1280、
  剧照 w300），仅当新图更小时替换。

### Security / 安全

- The environment-variable license bypass (`mode=off` via env)
  has been removed from production code. License mode is decided
  only by constructor parameters (default: enforce); tests inject
  the bypass through a module-level constant instead.
  已移除生产代码中的环境变量授权旁路。
  授权模式仅由构造参数决定（默认 enforce），测试改经模块级常量
  注入旁路。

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

### Fixed / 修复

- Machine fingerprint stability: the license machine fingerprint now
  derives only from the persisted data-volume UUID. Previously it also
  mixed in the hostname and machine-id, so recreating the Docker
  container (new hostname) changed the fingerprint and invalidated
  the activated token. After upgrading, an install activated under
  the old fingerprint shows "token does not match this machine" —
  simply re-activate with the same key; the new fingerprint is
  stable across container recreations. If re-activation reports the
  seat limit, release the stale activation in the license admin
  first.
  机器指纹稳定性：授权机器指纹改为只用数据卷持久化 UUID。此前还
  混入 hostname 与 machine-id，Docker 容器重建（hostname 变化）
  会让指纹漂移、已激活令牌失效。升级后，旧指纹下激活的实例会
  提示「令牌与本机指纹不匹配」，用同一个 key 重新激活即可，新
  指纹在容器重建后保持稳定；若重新激活提示名额已满，先在授权
  后台释放旧的失效激活记录。

## [1.1.0] - 2026-12-09

### Added / 新增

- License activation (client side): Tesee now requires a license key
  verified online by the license server (overridable via
  `TESEE_LICENSE_SERVER`).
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
  （可用环境变量 TESEE_LICENSE_SERVER 覆盖授权服务器地址）。激活绑定机器指纹（持久化 UUID +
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
  subscription tracking (resource-site/Juying polling, unlock-and-transfer audit,
  channel radar, daily check-ins), and an Emby playback reverse proxy with
  cloud-drive direct-link redirects, merged into a single application with a
  sidebar, live status bar, and a dashboard with one system card, business
  metrics, and a merged activity timeline.
  **统一媒体控制台（第一轮）**：归档（监控 → 识别 → 改名并生成 STRM → Emby 刷新
  与 Telegram 推送）、STRM 同步、115 秒传、订阅追更（资源站/聚影轮询、解锁转存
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
