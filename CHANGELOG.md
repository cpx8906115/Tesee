# Changelog / 更新日志

All notable changes to Tesee are documented in this file. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres
to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

Tesee 的重要变更记录于此文件。格式遵循
[Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，版本遵循
[语义化版本](https://semver.org/lang/zh-CN/)。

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
