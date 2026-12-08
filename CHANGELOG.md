# Changelog / 更新日志

All notable changes to Tesee are documented in this file. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres
to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

Tesee 的重要变更记录于此文件。格式遵循
[Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，版本遵循
[语义化版本](https://semver.org/lang/zh-CN/)。

## [Unreleased] / 未发布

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
