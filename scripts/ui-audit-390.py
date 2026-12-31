#!/usr/bin/env python3
"""Tesea 390px 三端 UI 审计（A组第1项 2026-12-20；C5 2026-12-30 扩 8320/8360+跨端链接断言）。

本地 mock 隔离实例：直接 serve 源码静态资源
(internal/web/static + templates/shell.html) + 种子 API，
Playwright 390x844 逐页截图并检查：
  横向溢出 / JS pageerror+console error / HTTP>=400 /
  undefined / NaN / [object Object] / ISO 时间戳原串 /
  未命名设置 / 死链 / 空页面。
另含交互态（抽屉、设置各 tab+搜索、发现详情、仪表盘切换）
与空态二轮（列表 API 全空）。不碰生产、不使用真实账号、
不打上游（全部请求落本地 mock；未知 API 记录为 mock 缺口）。

页面与脚本清单运行时从 internal/web/web.go 自动发现
（pages map + jsAssets），并行改动增删页面后审计自动跟随；
tab 变体为下方 VARIANTS  curated 清单，基页不存在时跳过。

用法:
  ~/.venv-tesee/bin/python scripts/ui-audit-390.py [--out DIR]
      [--repo DIR] [--only substr] [--no-empty] [--keep-going]
退出码: 0=全过, 1=有失败项, 2=环境问题（无 Playwright 等）。
报告: <out>/report.json + report.txt + *.png 截图。
默认 out: ~/workspace/ui-audit-go（覆盖上一轮）。
"""
import argparse
import asyncio
import json
import os
import re
import sys
import threading
from datetime import datetime, timedelta, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import parse_qs, quote, unquote, urlparse

# Playwright lives in ~/.venv-tesee on the dev VM; re-exec there
# when the current interpreter cannot import it.
try:
    import playwright  # noqa: F401
except ImportError:
    _venv_py = Path.home() / ".venv-tesee/bin/python"
    if _venv_py.exists() and Path(sys.executable) != _venv_py:
        os.execv(str(_venv_py), [str(_venv_py), __file__, *sys.argv[1:]])
    print("ui-audit: playwright not importable; use ~/.venv-tesee/bin/python",
          file=sys.stderr)
    sys.exit(2)

CST = timezone(timedelta(hours=8))
NOW_DT = datetime.now(CST)
def iso(dt): return dt.isoformat()
NOW = iso(NOW_DT)
def days(n, h=9): return iso((NOW_DT + timedelta(days=n)).replace(hour=h, minute=30, second=0))

# ---------------------------------------------------------------- repo
def discover(repo: Path):
    """Pages + JS assets + version, parsed from source so the audit
    follows parallel changes instead of a frozen list."""
    web_go = (repo / "internal/web/web.go").read_text()
    pages = {}
    m = re.search(r"var pages = map\[string\]string\{(.*?)\n\}", web_go, re.S)
    if m:
        pages = dict(re.findall(r'"(/[^"]*)":\s*"([^"]*)"', m.group(1)))
    scripts = []
    m = re.search(r"var jsAssets = \[\]string\{(.*?)\}", web_go, re.S)
    if m:
        scripts = re.findall(r'"([^"]+\.js)"', m.group(1))
    version = "audit"
    mk = repo / "Makefile"
    if mk.exists():
        vm = re.search(r"^VERSION \?= (\S+)", mk.read_text(), re.M)
        if vm:
            version = vm.group(1)
    if not pages or not scripts:
        print(f"ui-audit: cannot discover pages/scripts in {repo}", file=sys.stderr)
        sys.exit(2)
    return pages, scripts, version

# ---------------------------------------------------------------- seeds
def poster(title, hue): return f"/poster.svg?t={quote(title[:2])}&h={hue}"
def backdrop(title, hue): return f"/backdrop.svg?t={quote(title)}&h={hue}"

LIB_TITLES = [("封神第二部：战火西岐", "movie", 0), ("大夏守墓人", "series", 23),
              ("诛仙 最终季", "series", 18), ("金关", "series", 25), ("疾风劲草", "movie", 0),
              ("自由之声", "movie", 0), ("牧神记", "series", 40), ("遮天", "series", 90),
              ("完美世界", "series", 120), ("塔尔萨之王", "series", 29), ("云初令", "series", 24),
              ("诡秘之主", "series", 13)]
ITEMS = [{"id": i + 1, "name": n, "year": 2026 - (i % 3), "type": t, "episode_count": ec,
          "season_count": 1 if t == "series" else 0,
          "community_rating": round(8.6 - i * 0.1, 1), "poster_url": poster(n, 210 + i * 12),
          "backdrop_url": backdrop(n, 210 + i * 12),
          "overview": "种子简介：用于检查仪表盘轮播与详情排版的示例文本，长度足够触发多行截断与展开逻辑。",
          "genres": ["剧情", "动作"], "added_at": days(-i),
          "path": f"/media/115open/媒体/{n} (2026)/{n}.strm",
          "played": i == 0, "play_count": 1 if i == 0 else 0,
          "runtime_min": 128, "tmdb_id": 1000 + i}
         for i, (n, t, ec) in enumerate(LIB_TITLES)]
# 专辑种子置顶：仪表盘 types=movie,series 应把它排除（hero/海报墙
# 只显示影视），媒体墙等未过滤页面仍可见，验证过滤真生效。
ITEMS.insert(0, {"id": 900, "name": "第3季 051-100", "year": 2026,
                 "type": "album", "child_count": 50, "episode_count": 0,
                 "community_rating": 0, "poster_url": "", "backdrop_url": "",
                 "overview": "", "genres": [], "added_at": days(0),
                 "path": "/media/music/第3季 051-100", "played": False,
                 "play_count": 0, "runtime_min": 0, "tmdb_id": 0})
SEASONS = [{"id": 101, "name": "Season 1", "type": "season", "season_no": 1,
            "episode_count": 23, "poster_url": poster("大夏", 220), "year": 2026}]
EPISODES = [{"id": 201 + i, "name": f"第 {i+1} 集", "type": "episode",
             "season_no": 1, "episode_no": i + 1, "year": 2026,
             "poster_url": poster("大夏", 220), "community_rating": 8.1,
             "overview": "种子集简介。", "runtime_min": 24,
             "path": f"/media/115open/媒体/电视剧/大夏守墓人/Season 1/大夏守墓人.S01E{i+1:02d}.strm"}
            for i in range(6)]

SUBS = [
    {"id": 1, "title": "大夏守墓人", "media_type": "tv", "season": 1, "year": 2026,
     "status": "following", "have_count": 23, "total_episodes": 59, "missing_count": 36,
     "next_check_at": days(0, 11), "updated_at": days(0, 8), "poster": poster("大夏守墓人", 220)},
    {"id": 2, "title": "牧神记", "media_type": "tv", "season": 1, "year": 2025,
     "status": "following", "have_count": 40, "total_episodes": 52, "missing_count": 12,
     "next_check_at": days(1), "updated_at": days(-1), "poster": poster("牧神记", 150)},
    {"id": 3, "title": "一个非常非常长的电视剧标题用来测试海报卡换行与溢出情况", "media_type": "tv",
     "season": 2, "year": 2026, "status": "following", "have_count": 0, "total_episodes": 0,
     "missing_count": 0, "next_check_at": days(2), "updated_at": days(-4), "poster": ""},
    {"id": 4, "title": "封神第二部：战火西岐", "media_type": "movie", "season": 0, "year": 2026,
     "status": "paused", "have_count": 0, "total_episodes": 0, "missing_count": 0,
     "next_check_at": days(3), "updated_at": days(-6), "poster": poster("封神", 20)},
    {"id": 5, "title": "金关", "media_type": "tv", "season": 1, "year": 2026,
     "status": "done", "have_count": 25, "total_episodes": 25, "missing_count": 0,
     "next_check_at": days(4), "updated_at": days(0, 7), "poster": poster("金关", 45)},
    {"id": 6, "title": "疾风劲草", "media_type": "movie", "season": 0, "year": 2025,
     "status": "done", "have_count": 1, "total_episodes": 0, "missing_count": 0,
     "next_check_at": days(5), "updated_at": days(-2), "poster": poster("疾风", 90)}]

def disc_items(kind):
    names = (["封神第二部：战火西岐", "疾风劲草", "自由之声", "金关", "云初令", "诡秘之主", "牧神记", "遮天"]
             if kind == "movie" else
             ["大夏守墓人", "牧神记", "遮天", "金关", "云初令", "诡秘之主", "完美世界", "塔尔萨之王"])
    return [{"tmdb_id": 1000 + i, "douban_id": str(36000000 + i), "title": n,
             "media_type": kind, "year": 2026 - (i % 4),
             "rating": round(8.9 - i * 0.2, 1), "poster": poster(n, 200 + i * 15),
             "overview": "种子榜单简介。", "subscribed": i == 0, "in_library": i == 1, "favorite": i == 2}
            for i, n in enumerate(names)]

LOGS = [
    {"id": 9, "kind": "job", "type": "error", "title": "archive-poll", "status": "failed",
     "detail": "归档失败：不能移动至相同目录（/media/电视剧/国漫/金关/Season 1/金关.S01E25.strm），已排队重试",
     "created_at": NOW},
    {"id": 8, "kind": "job", "type": "global", "title": "subs-run", "status": "success",
     "detail": "检查 20 季，候选 714，解锁 1", "created_at": days(0, 9)},
    {"id": 7, "kind": "checkin", "type": "global", "title": "p115", "status": "success",
     "detail": "签到成功 +5 枫叶", "created_at": days(0, 6)},
    {"id": 6, "kind": "job", "type": "error", "title": "qb-archive", "status": "partial",
     "detail": "3 个完成，1 个上云失败待重试", "created_at": days(-1, 22)},
    {"id": 5, "kind": "scan", "type": "global", "title": "电视剧", "status": "success",
     "detail": "发现 55718 · 新增 12 · 缺失 0", "created_at": days(-1, 20)},
    {"id": 4, "kind": "system", "type": "global", "title": "服务启动", "status": "ok",
     "detail": "Tesea 审计种子", "created_at": days(-2, 8)}]

CHANNELS = [
    {"name": "oneonefivewpfx", "label": "115网盘资源分享频道（聚合）", "enabled": True,
     "group": "multi", "status": "ok", "reason": "", "checked_at": NOW,
     "last_posts": 12, "last_id": 8841},
    {"name": "guangya_hdhive", "label": "", "enabled": True, "group": "multi",
     "status": "ok", "reason": "", "checked_at": NOW, "last_posts": 5, "last_id": 2210},
    {"name": "p115_movie_share_very_long_channel_name_example",
     "label": "115电影电视剧4K原盘REMUX资源分享与转存频道", "enabled": True,
     "group": "115", "status": "failed", "reason": "抓取超时，已排队重试（风控冷却中）",
     "checked_at": NOW, "last_posts": 0, "last_id": 991},
    {"name": "guangya_share", "label": "光鸭云盘分享", "enabled": False,
     "group": "guangya", "status": "", "reason": "", "checked_at": "",
     "last_posts": 0, "last_id": 0}]
RADAR_HITS = {"hits": [
    {"title": "封神第二部：战火西岐 (2025) 2160p WEB-DL HDR 杜比视界 中字",
     "channel": "oneonefivewpfx", "group": "multi", "date": NOW, "links": 3,
     "url": "https://t.me/oneonefivewpfx/8841"},
    {"title": "大夏守墓人 S01E24 2160p", "channel": "guangya_hdhive",
     "group": "multi", "date": NOW, "links": 1, "url": "https://t.me/x/1"}],
    "errors": []}

ARCHIVE_TASKS = [
    {"id": 1, "name": "115open", "drive": "p115", "enabled": True, "dry_run": False,
     "watch_dir": "/CloudNAS/115open/sylink", "target_root": "/CloudNAS/115open/媒体",
     "strm_root": "/media/115open", "interval_minutes": 5, "use_ai": True,
     "delete_empty_dir": True, "skip_existing": False, "fixed_tmdb_id": 0,
     "fixed_media_type": "", "fixed_season": 0, "category_rules": []},
    {"id": 5, "name": "115最近接收→sylink", "drive": "p115", "enabled": True,
     "dry_run": False, "watch_dir": "/CloudNAS/115open/最近接收",
     "target_root": "/CloudNAS/115open/sylink", "strm_root": "",
     "interval_minutes": 5, "use_ai": True, "delete_empty_dir": True,
     "skip_existing": False, "fixed_tmdb_id": 0, "fixed_media_type": "",
     "fixed_season": 0, "category_rules": []},
    {"id": 7, "name": "大夏守墓人追更（固定映射）", "drive": "guangya", "enabled": True,
     "dry_run": False, "watch_dir": "/CloudNAS/光鸭云盘/来自：TOKEN订阅/乱码目录示例",
     "target_root": "/media/光鸭云盘", "strm_root": "/media/光鸭云盘",
     "interval_minutes": 30, "use_ai": False, "delete_empty_dir": True,
     "skip_existing": True, "fixed_tmdb_id": 297924, "fixed_media_type": "tv",
     "fixed_season": 1, "category_rules": []},
    {"id": 9, "name": "停用预演任务", "drive": "local", "enabled": False, "dry_run": True,
     "watch_dir": "/downloads", "target_root": "/media/本地",
     "strm_root": "", "interval_minutes": 60, "use_ai": True,
     "delete_empty_dir": False, "skip_existing": False, "fixed_tmdb_id": 0,
     "fixed_media_type": "", "fixed_season": 0, "category_rules": []}]

RECORDS = {
    "archive": [
        {"kind": "archive", "title": "大夏守墓人 S01E23", "status": "success",
         "detail": "/media/电视剧/国漫/大夏守墓人/Season 1/大夏守墓人.S01E23.strm",
         "created_at": NOW},
        {"kind": "archive", "title": "金关 S01E25", "status": "failed",
         "detail": "不能移动至相同目录", "created_at": days(0, 8)},
        {"kind": "archive", "title": "示例剧 S01E01", "status": "staged",
         "detail": "已识别重命名并转移到 sylink，30-60 秒后触发归档",
         "created_at": days(0, 7)}],
    "play": [
        {"kind": "play", "title": "诛仙 最终季 S04E01", "status": "ok",
         "detail": "光鸭 302 直链", "created_at": NOW},
        {"kind": "play", "title": "封神第二部", "status": "failed",
         "detail": "直链解析超时", "created_at": days(0, 8)}],
    "transfer": [
        {"kind": "transfer", "title": "牧神记 S01E41", "status": "pending",
         "detail": "待转存（光鸭）", "created_at": NOW}],
    "unlock": [
        {"kind": "unlock", "title": "大夏守墓人 S01E24", "status": "success",
         "detail": "HDHaven 解锁 3 积分", "created_at": NOW}]}

def settings_seed(static: Path):
    """Mirror GET /api/settings: every registry key ships its
    server default (default_value/is_default), audit overrides
    count as stored values. Registry parsed from
    internal/settingsapi/defaults.go (single source, B3)."""
    src = (static / "app-settings.js").read_text()
    keys = []
    if "FIELD_LABELS={" in src:
        seg = src.split("FIELD_LABELS={", 1)[1].split("\n};", 1)[0]
        keys = sorted(set(re.findall(r"([a-z0-9_]+):\[", seg)))
    registry = {}
    defaults_go = static.parents[1] / "settingsapi" / "defaults.go"
    if defaults_go.exists():
        registry = dict(re.findall(r'"([a-z0-9_]+)":\s*"([^"]*)"',
                                   defaults_go.read_text()))
    extra = ["media_auto_scan_hours", "tmdb_base_url", "tmdb_language", "qb_url",
             "qb_username", "p115_cookie", "hdhaven_access_token",
             "guangya_session", "tg_bot_token", "tg_admin_ids"]
    stored = {"candidate_score_weight_resolution": "40",
                "candidate_score_weight_subtitle": "20",
                "candidate_score_weight_size": "15",
                "candidate_score_weight_source": "25",
                "candidate_source_priority": "hdhaven,jying,radar",
                "media_auto_scan_hours": "24", "cloud_write_enabled": "1",
                "archive_api_enabled": "1", "scan_warm_cache_enabled": "1",
                "metadata_auto_backfill_enabled": "1", "unlock_max_points_unlimited": "1",
                "archive_confidence_threshold": "0.8", "qb_archive_enabled": "1",
                "qb_poll_interval_sec": "60", "qb_archive_retry_max": "3",
                "qb_download_dir": "/downloads", "guangya_target_dir": "来自：分享",
                "p115_target_dir": "sylink", "ai_model": "audit-model",
                "server_name": "Tesea", "media_missing_min_interval_minutes": "60",
                "media_missing_delete_paused": "0", "media_missing_integrity_gate": "1",
                "pt_enabled": "0", "auto_unlock": "1", "unlock_daily_max": "2",
                "unlock_max_per_run": "1",
                "hdhaven_direct_max_points": "0", "checkin_enabled": "1",
                "p115_checkin_enabled": "1",
                "tg_notify_enabled": "1", "tg_notify_daily_briefing": "1",
                "tg_poll_enabled": "1", "tg_watch_keywords": "国漫\n4K", "daily_briefing_time": "09:00",
                "checkin_time": "06:30", "pt_checkin_time": "07:30",
                "subs_poll_interval_sec": "1800", "backup_keep": "7",
                "log_retention_days": "30", "qb_url": "http://127.0.0.1:8080",
                "qb_username": "audit", "tmdb_language": "zh-CN",
                "subtitle_languages": "zh,en", "subtitle_daily_max": "20",
                "subtitle_interval_sec": "60", "url_cache_expire": "259200",
                "drive_min_interval_sec": "0.35", "ui_theme": "dark"}
    secret = ("password", "token", "cookie", "secret", "api_key", "session")
    no_value = {"opensubtitles_api_key", "opensubtitles_password"}
    out = []
    for k in sorted(set(keys + extra + list(registry) + list(stored))):
        dv = registry.get(k, "")
        has = k in stored or (k in registry and k not in no_value)
        out.append({"key": k,
                    "value": stored.get(k, dv if k not in no_value else ""),
                    "has_value": k in stored,
                    "secret": k != "search_tokenized" and any(x in k for x in secret),
                    "default_value": dv,
                    "is_default": k not in stored})
    return out

def build_api(static: Path, version: str):
    return {
        "/api/auth/me": {"username": "audit-temp", "is_admin": True},
        "/api/auth/status": {"setup_done": True, "authenticated": True,
                             "username": "audit-temp", "is_admin": True},
        "/api/system-status": {"version": version, "server_time": NOW, "load1": 0.42,
            "cpus": 6, "mem_used": 5_000_000_000, "mem_total": 13_000_000_000,
            "disk_used": 26_000_000_000, "disk_total": 73_000_000_000,
            "uptime_sec": 90061, "net_up_bps": 2_400_000, "net_down_bps": 18_500_000,
            "items": {"movie": 3200, "series": 1374, "episode": 51038},
            "subs_following": 3, "subs_total": 6, "pt_sites": 3,
            "unlocks_today": 1, "today_play": 3, "pending_total": 3,
            "cloud_write": True},
        # envCheckReport 真实形状（envcheck.go）：version/checked_at/
        # overall/counts/items[{id,name,status,detail,hint,extra}]。
        "/api/system/env-check": {"version": version, "checked_at": NOW,
            "overall": "warn", "counts": {"ok": 3, "warn": 1, "error": 0},
            "items": [
            {"id": "database", "name": "数据库连通", "status": "ok",
             "detail": "连接正常，schema v54", "extra": {"schema": 54}},
            {"id": "library_roots", "name": "媒体库根可读", "status": "ok",
             "detail": "2 个目录正常：/media/115open、/media/光鸭云盘"},
            {"id": "drive_p115", "name": "115 登录", "status": "warn",
             "detail": "种子：登录状态待确认（尚未探活）",
             "hint": "打开设置页查看，或点测试连接确认",
             "extra": {"state": "degraded", "consecutive_failures": 0}},
            {"id": "drive_guangya", "name": "光鸭登录", "status": "ok",
             "detail": "种子：光鸭已登录",
             "extra": {"state": "ok", "consecutive_failures": 0}}]},
        # P0 D2 健康总览异常态种子：4 条异常验仪表盘卡 ≤3 条+
        # 「还有 N 项」；counts 与 env/ext/scheduler 分段自洽，
        # 未配置/待探活各 1（不拉黄）。空态见 EMPTYABLE 分支。
        "/api/system/health-overview": {"version": version,
            "checked_at": NOW, "stale": False, "cache_age_sec": 0,
            "overall": "error", "anomaly_total": 4,
            "counts": {"ok": 9, "warn": 4, "error": 1,
                       "unconfigured": 1, "unprobed": 1, "total": 16},
            "anomalies": [
            {"id": "jying", "name": "聚影", "status": "error",
             "detail": "聚影登录已过期，请重新登录（种子）",
             "source": "ext", "href": "/settings#settings-group-sources"},
            {"id": "drive_p115", "name": "115 登录", "status": "warn",
             "detail": "种子：登录状态待确认（尚未探活）",
             "hint": "打开设置页查看，或点测试连接确认",
             "source": "env", "href": "/settings#settings-group-general"},
            {"id": "disk", "name": "磁盘余量", "status": "warn",
             "detail": "/data 可用 4.2 GiB（6%）（种子）",
             "hint": "清理旧备份/日志/镜像，或扩容数据卷",
             "source": "env", "href": "/settings#settings-group-system"},
            {"id": "scheduler", "name": "定时任务", "status": "warn",
             "detail": "archive-poll（failed）：种子失败原因",
             "hint": "在日志页查看任务最近一次运行记录",
             "source": "scheduler", "href": "/logs"}],
            "env": {"overall": "warn",
                    "counts": {"ok": 6, "warn": 2, "error": 0,
                               "unconfigured": 1, "unprobed": 0, "total": 9},
                    "items": [
                    {"id": "database", "name": "数据库连通", "status": "ok",
                     "detail": "连接正常，schema v54"}]},
            "ext": {"overall": "error",
                    "counts": {"ok": 3, "warn": 1, "error": 1,
                               "unconfigured": 0, "unprobed": 1, "total": 6},
                    "rows": [
                    {"kind": "jying", "name": "聚影", "state": "expired",
                     "message": "聚影登录已过期，请重新登录（种子）",
                     "anchor": "sources", "cached": True,
                     "checked_at": NOW, "last_ok_at": days(-1),
                     "consecutive_failures": 3},
                    {"kind": "tg", "name": "Telegram 机器人",
                     "state": "unknown", "anchor": "notify",
                     "message": "Telegram 机器人 尚未探活（点手动刷新探活或打开设置页后显示）"}]},
            "scheduler": {"status": "warn", "total": 12, "running": 2,
                          "failed": 1, "failed_jobs": [
                          {"name": "archive-poll",
                           "last_status": "failed",
                           "last_error": "种子失败原因",
                           "last_run": NOW}]}},
        "/api/settings": settings_seed(static),
        "/api/users": [
            {"id": 1, "username": "admin", "is_admin": True,
             "created_at": days(-30)},
            {"id": 2, "username": "guest", "is_admin": False,
             "created_at": days(-2)}],
        "/api/api-keys": [
            {"id": 1, "app_name": "SenPlayer", "scope": "full",
             "created_at": days(-10), "last_used_at": NOW},
            {"id": 2, "app_name": "只读工具", "scope": "read",
             "created_at": days(-1), "expires_at": days(364)}],
        "/api/media/rule-libraries": [
            {"id": 1, "name": "高分电影", "enabled": True, "item_count": 128,
             "rules": {"types": ["movie"], "rating_min": 8}}],
        "/api/subs": SUBS,
        "/api/subs/search": [
            {"id": 224839, "title": "遮天", "year": 2023,
             "media_type": "tv", "season": 1, "date": "2023-05-03",
             "rating": 8.6, "vote_count": 1234,
             "original_title": "遮天",
             "poster": poster("遮天", 210),
             "overview": "种子简介：九龙拉棺，星空古路。叶凡与同学们被带到北斗星域，踏上修行之路。" * 3},
            {"id": 196270, "title": "素手遮天", "year": 2018,
             "media_type": "tv", "season": 1, "date": "2018-01-01",
             "rating": 6.1, "vote_count": 88, "poster": "",
             "overview": ""}],
        "/api/subs/from-tmdb": {"id": 99, "title": "遮天"},
        "/api/subs/gaps": {"summary": {"series": 2, "missing_seasons": 3,
                                       "missing_episodes": 48},
                           "rows": [
                               {"title": "大夏守墓人", "season": 1, "have": 23,
                                "total": 59, "missing": 36},
                               {"title": "牧神记", "season": 1, "have": 40,
                                "total": 52, "missing": 12}]},
        # P0 A1 源健康（subs/outcome.go SourceHealth）：knownSources
        # 恒两行；与 ext-status 种子自洽（HDHaven 正常/聚影登录失效
        # 连败 3），omitempty 字段（code/cooldown_until 等）缺省不发。
        "/api/subs/sources": {"sources": [
            {"source": "hdhaven", "label": "HDHaven", "configured": True,
             "status": "ok", "message": "HDHaven 正常", "candidate_count": 12,
             "consecutive_failures": 0, "last_ok_at": NOW,
             "last_checked_at": NOW},
            {"source": "jying", "label": "聚影", "configured": True,
             "status": "auth_expired",
             "message": "聚影登录已过期，请重新登录", "candidate_count": 0,
             "consecutive_failures": 3, "last_ok_at": days(-1),
             "last_fail_at": NOW, "last_checked_at": NOW}]},
        # P0 A3 订阅日历（subs/calendar.go CalendarEvent）：air/check/
        # done 三类，date 为本地 YYYY-MM-DD；与 SUBS 种子对齐
        # （大夏今日播出+检查、金关今日完成、牧神记明日播出+检查），
        # 电影 done 无 season（omitempty）。
        "/api/subs/calendar": {"events": [
            {"date": NOW_DT.strftime("%Y-%m-%d"), "kind": "air",
             "kind_label": "播出", "sub_id": 1, "title": "大夏守墓人",
             "media_type": "tv", "season": 1, "episode": 24,
             "episode_name": "第二十四集", "poster": poster("大夏守墓人", 220),
             "status": "following", "missing_count": 36,
             "next_season_no": 1, "next_episode_no": 24,
             "next_air_date": NOW_DT.strftime("%Y-%m-%d"),
             "detail": "S1E24 播出"},
            {"date": NOW_DT.strftime("%Y-%m-%d"), "kind": "check",
             "kind_label": "下次检查", "sub_id": 1, "title": "大夏守墓人",
             "media_type": "tv", "season": 1,
             "poster": poster("大夏守墓人", 220), "status": "following",
             "missing_count": 36, "next_season_no": 1, "next_episode_no": 24,
             "next_air_date": NOW_DT.strftime("%Y-%m-%d"),
             "detail": f"下次检查 {NOW_DT.strftime('%m-%d')} 11:30"},
            {"date": NOW_DT.strftime("%Y-%m-%d"), "kind": "done",
             "kind_label": "已完成", "sub_id": 5, "title": "金关",
             "media_type": "tv", "season": 1, "poster": poster("金关", 45),
             "status": "done", "detail": "已完成入库"},
            {"date": (NOW_DT + timedelta(days=1)).strftime("%Y-%m-%d"),
             "kind": "air", "kind_label": "播出", "sub_id": 2,
             "title": "牧神记", "media_type": "tv", "season": 1,
             "episode": 41, "poster": poster("牧神记", 150),
             "status": "following", "missing_count": 12,
             "next_season_no": 1, "next_episode_no": 41,
             "next_air_date": (NOW_DT + timedelta(days=1)).strftime("%Y-%m-%d"),
             "detail": "S1E41 播出"},
            {"date": (NOW_DT + timedelta(days=1)).strftime("%Y-%m-%d"),
             "kind": "check", "kind_label": "下次检查", "sub_id": 2,
             "title": "牧神记", "media_type": "tv", "season": 1,
             "poster": poster("牧神记", 150), "status": "following",
             "missing_count": 12, "next_season_no": 1, "next_episode_no": 41,
             "next_air_date": (NOW_DT + timedelta(days=1)).strftime("%Y-%m-%d"),
             "detail": f"下次检查 {(NOW_DT + timedelta(days=1)).strftime('%m-%d')} 09:30"},
            {"date": (NOW_DT - timedelta(days=2)).strftime("%Y-%m-%d"),
             "kind": "done", "kind_label": "已完成", "sub_id": 6,
             "title": "疾风劲草", "media_type": "movie",
             "poster": poster("疾风", 90), "status": "done",
             "detail": "已完成入库"}]},
        "/api/logs": LOGS,
        "/api/libraries": [
            {"id": 1, "name": "电影", "type": "movies", "item_count": 3200,
             "roots": [{"id": 1, "path": "/media/115open/电影", "enabled": True}]},
            {"id": 2, "name": "电视剧", "type": "tvshows", "item_count": 1374,
             "roots": [{"id": 2, "path": "/media/115open/电视剧", "enabled": True},
                       {"id": 3, "path": "/media/光鸭云盘/电视剧", "enabled": True}]}],
        "/api/scan-runs": [{"library_id": 2, "library_name": "电视剧",
                            "status": "success", "seen": 55718, "added": 12,
                            "removed": 0, "missing": 0, "started_at": NOW,
                            "finished_at": NOW, "error": ""}],
        "/api/archive/orphans": [
            {"id": 1, "kind": "moved_strm_missing", "drive": "p115",
             "source_path": "/CloudNAS/115open/sylink/示例剧 S01E09.mkv",
             "target_path": "/CloudNAS/115open/媒体/电视剧/示例剧/Season 1/示例剧.S01E09.mkv",
             "strm_path": "/media/115open/电视剧/示例剧/Season 1/示例剧.S01E09.strm",
             "detail": "种子孤儿记录", "created_at": NOW}],
        # P0 B3 归档失败收件箱（archiveexec/ops.go archiveFailures）：
        # total/shown/truncated + by_reason/by_kind 计数与 items
        # 自洽，record/orphan/stability/qb 四类各一，key 为精确
        # 重试键，reason 按 classifyFailureReason 分桶，最新在前。
        "/api/archive/failures": {"total": 4, "shown": 4,
            "truncated": False,
            "by_reason": {"其他失败": 1, "STRM 写入": 1,
                          "识别未命中": 1, "网络异常": 1},
            "by_kind": {"record": 1, "orphan": 1, "stability": 1, "qb": 1},
            "items": [
            {"key": "record:2", "kind": "record", "title": "金关 S01E25",
             "status": "failed", "reason": "其他失败",
             "detail": "不能移动至相同目录", "drive": "p115",
             "target_path": "/CloudNAS/115open/媒体/电视剧/国漫/金关/Season 1/金关.S01E25.mkv",
             "retryable": True,
             "retry_note": "按记录的源路径精确重试（解除该文件节流）",
             "updated_at": NOW,
             "source_path": "/CloudNAS/115open/sylink/金关 (2026) {tmdb-1003}/Season 1/金关.S01E25.mkv",
             "task_id": 1},
            {"key": "orphan:1", "kind": "orphan",
             "title": "示例剧.S01E09.mkv", "status": "open",
             "reason": "STRM 写入", "detail": "种子孤儿记录：STRM 未补齐",
             "drive": "p115",
             "target_path": "/CloudNAS/115open/媒体/电视剧/示例剧/Season 1/示例剧.S01E09.mkv",
             "attempts": 1, "retryable": True,
             "retry_note": "孤儿对账修复（核实落点后补齐重命名/STRM/记录）",
             "updated_at": days(0, 8),
             "source_path": "/CloudNAS/115open/sylink/示例剧 S01E09.mkv",
             "task_id": 1},
            {"key": "stability:/CloudNAS/115open/sylink/未知剧集.S01E01.2160p.WEB-DL.mkv",
             "kind": "stability", "title": "未知剧集.S01E01.2160p.WEB-DL.mkv",
             "status": "failed", "reason": "识别未命中",
             "detail": "未识别到匹配条目（置信度不足）", "attempts": 3,
             "retryable": True,
             "retry_note": "解除该文件的失败节流，下轮轮询立即重试",
             "updated_at": days(0, 7),
             "source_path": "/CloudNAS/115open/sylink/未知剧集.S01E01.2160p.WEB-DL.mkv"},
            {"key": "qb:h3", "kind": "qb",
             "title": "[国语].诛仙 最终季.Jade.Dynasty.4.S04.2026.2160p.WEB-DL.H.265.AAC2.0-CSWEB",
             "status": "failed", "reason": "网络异常",
             "detail": "上云失败待重试：网络超时", "drive": "qb",
             "attempts": 3, "retryable": True,
             "retry_note": "重置该种子的重试计数与节流，下轮 qB 轮询重试",
             "updated_at": days(-1)}]},
        "/api/archive/tasks": ARCHIVE_TASKS,
        "/api/archive-tasks": [
            {"kind": "transfer", "title": "牧神记 S01E41", "status": "pending",
             "detail": "待转存（光鸭）", "created_at": NOW},
            {"kind": "archive", "title": "金关 S01E25", "status": "failed",
             "detail": "不能移动至相同目录", "created_at": days(0, 8)},
            {"kind": "archive", "title": "遮天 S01E90", "status": "success",
             "detail": "已归档入库", "created_at": days(-1)}],
        "/api/playback/cache": {"total": 128, "valid": 120, "rows": [
            {"key": "guangya|/media/电视剧/国漫/诛仙/Season 4/诛仙.S04E01.2160p.WEB-DL.mkv|abc123",
             "valid": True, "stale": False, "negative": False,
             "prefetched": True, "expires_at": days(3)},
            {"key": "p115|/media/电影/封神第二部 (2026)/封神第二部.2160p.mkv|def456",
             "valid": False, "stale": True, "negative": False,
             "prefetched": False, "expires_at": days(0, 8)}]},
        "/api/files": {"path": "", "parent": "", "entries": [
            {"name": "电影", "is_dir": True, "path": "/media/电影", "ext": "",
             "size": 0, "mod_time": NOW},
            {"name": "电视剧", "is_dir": True, "path": "/media/电视剧", "ext": "",
             "size": 0, "mod_time": NOW},
            {"name": "封神第二部.2160p.WEB-DL.H265.mkv", "is_dir": False,
             "path": "/media/电影/封神第二部.2160p.WEB-DL.H265.mkv", "ext": "mkv",
             "size": 8_500_000_000, "mod_time": NOW}]},
        "/api/cloud/status": {
            "login_state_present": {"p115_cookie": True, "guangya_session": True,
                "hdhaven": True, "jying": True, "qb": True,
                "tg": True, "tmdb": True, "opensubtitles": False, "ai": True},
            "login_health": {
                "p115": {"state": "ok", "label": "已登录"},
                "guangya": {"state": "ok", "label": "已登录"}},
            "gates": {"hdhaven_direct_max_points": 0,
                      "unlock_paused": False, "unlock_daily_max": 2,
                      "unlock_max_per_run": 1, "write_enabled": True},
            "unlocks_today": 1,
            "drive_health": {
                "p115": {"state": "ok", "message": "115 已登录",
                         "consecutive_failures": 0, "last_ok_at": NOW},
                "guangya": {"state": "ok", "message": "光鸭已登录",
                            "consecutive_failures": 0, "last_ok_at": NOW,
                            "used_bytes": 107374182400,
                            "total_bytes": 214748364800}}},
        "/api/settings/discover": {
            "origin": "http://127.0.0.1:8220",
            "public_url": "http://127.0.0.1:8220",
            "defaults": {"media_p115_mount_prefix": "/media/115open",
                         "media_guangya_mount_prefix": "/media/光鸭云盘",
                         "file_manager_root": "/media",
                         "hdhaven_api_base": "https://hdhaven.com/api/openapi/v1",
                         "jying_host": "https://www.jying.top",
                         "tmdb_base_url": "https://api.themoviedb.org/3"},
            "overridden": {"public_url": False, "qb_url": True}},
        "/api/settings/ext-status": {"rows": [
            {"kind": "jying", "name": "聚影", "state": "expired",
             "message": "聚影登录已过期，请重新登录", "anchor": "sources",
             "consecutive_failures": 3, "last_error": "聚影登录已过期",
             "last_ok_at": days(-1), "spent_today": 0},
            {"kind": "opensubtitles", "name": "OpenSubtitles",
             "state": "unconfigured", "anchor": "media",
             "message": "OpenSubtitles 下载未配置（试搜免登录）",
             "usage_today": 2, "usage_max": 15},
            {"kind": "p115", "name": "115 网盘", "state": "ok",
             "message": "115 已登录", "anchor": "general",
             "last_ok_at": NOW},
            {"kind": "guangya", "name": "光鸭云盘", "state": "ok",
             "message": "光鸭已登录", "anchor": "general",
             "last_ok_at": NOW, "used_bytes": 107374182400,
             "total_bytes": 214748364800},
            {"kind": "hdhaven", "name": "HDHaven", "state": "ok",
             "message": "HDHaven 已登录，余额 128 分", "anchor": "sources",
             "balance": 128, "spent_today": 3, "last_ok_at": NOW},
            {"kind": "tmdb", "name": "TMDB", "state": "ok",
             "message": "TMDB API Key 可用", "anchor": "media",
             "last_ok_at": NOW},
            {"kind": "ai", "name": "AI 助手", "state": "ok",
             "message": "AI 接口可用", "anchor": "media",
             "last_ok_at": NOW},
            {"kind": "qb", "name": "qBittorrent", "state": "ok",
             "message": "qBittorrent v5.0.0 登录正常", "anchor": "cloud",
             "last_ok_at": NOW},
            {"kind": "tg", "name": "Telegram 机器人", "state": "ok",
             "message": "机器人可用", "anchor": "notify",
             "last_ok_at": NOW}]},
        "/api/downloads": [
            {"hash": "h1", "name": "大夏守墓人.S01E24.2160p.WEB-DL.H.265.mkv",
             "status": "archiving", "attempts": 1, "updated_at": NOW},
            {"hash": "h2", "name": "金关 (2026) S01E25 2160p",
             "status": "archived", "attempts": 1, "updated_at": days(0, 8)},
            {"hash": "h3", "name": "[国语].诛仙 最终季.Jade.Dynasty.4.S04.2026.2160p.WEB-DL.H.265.AAC2.0-CSWEB",
             "status": "failed", "attempts": 3, "updated_at": days(-1)}],
        "/api/unlock/pending": [
            {"id": 1, "title": "大夏守墓人 S01E24", "source": "jying", "points": 3,
             "status": "pending", "detail": "解锁结果待确认（种子）",
             "resource_key": "jying:seed-1", "created_at": NOW,
             "updated_at": NOW}],
        "/api/subtitles/status": {"configured": False, "cloud_write": True,
            "movies": 3200, "episodes": 51038, "filled_today": 0,
            "daily_max": 20, "records": 0},
        "/api/backups": [
            {"name": "tesea-backup-20261219-0430.dump", "size": 52_000_000,
             "created_at": days(-1, 4)},
            {"name": "tesea-backup-20261218-0430.dump", "size": 51_000_000,
             "created_at": days(-2, 4)}],
        "/api/ai/status": {"configured": True, "model": "audit-model",
                           "provider": "ollama"},
        "/api/tgwatch/status": {
            "enabled": True, "configured": True, "api_id_set": True,
            "api_hash_set": True, "state": "logged_in",
            "account": {"id": 1, "name": "审计账号", "username": "audit",
                        "phone": "+86****00"},
            "groups": [{"id": 111, "kind": "channel", "title": "光鸭资源群",
                        "username": "guangya_res", "joined": True,
                        "added_at": 1766700000}],
            "group_count": 1, "last_message_at": 1766700000,
            "counters": {"messages_seen": 42, "links_found": 7,
                         "handled": 5, "deduped": 2, "rate_limited": 0,
                         "dropped": 0, "keyword_filtered": 3},
            "keywords": ["国漫", "4K"]},
        "/api/rapid/tasks": {"tasks": [
            {"id": 1, "name": "封神第二部.2160p.mkv", "status": "success",
             "detail": "秒传完成", "created_at": NOW},
            {"id": 2, "name": "示例电影.2160p.mkv", "status": "failed",
             "detail": "秒传失败：源文件不存在", "created_at": days(0, 8)}]},
        "/api/pt/sites": [
            {"id": 1, "name": "库飞", "base_url": "https://kufei.org",
             "enabled": True, "has_cookie": True, "checkin_enabled": True},
            {"id": 2, "name": "红豆饭", "base_url": "https://hdfans.org",
             "enabled": True, "has_cookie": True, "checkin_enabled": True},
            {"id": 3, "name": "财神", "base_url": "https://cspt.top",
             "enabled": False, "has_cookie": False, "checkin_enabled": False}],
        "/api/pt/subs": [
            {"id": 1, "title": "大夏守墓人", "keyword": "大夏守墓人",
             "enabled": True, "status": "following", "updated_at": NOW}],
        "/api/pt/checkins": [
            {"site_id": 1, "site_name": "库飞", "status": "ok", "bonus": "120",
             "streak_days": 5, "message": "签到成功", "created_at": days(0, 7)}],
        "/api/checkin/records": [
            {"source": "p115", "date": NOW_DT.strftime("%Y-%m-%d"),
             "success": True, "attempts": 1, "detail": "签到成功 +5 枫叶",
             "created_at": days(0, 6), "updated_at": days(0, 6)},
            {"source": "jying", "date": NOW_DT.strftime("%Y-%m-%d"),
             "success": False, "attempts": 1,
             "detail": "[风控今日停试] 操作行为异常，今日不再重试",
             "created_at": days(0, 6), "updated_at": days(0, 6)}],
        "/api/radar": {"channels": CHANNELS},
        "/api/radar/search": RADAR_HITS,
        "/api/scheduler": [
            # C5 任务条种子：一个运行中慢任务，截图可见
            {"name": "media-scan", "label": "媒体库扫描",
             "running": True, "lane": "slow", "stage": "运行中",
             "elapsed_sec": 754, "last_status": "success"},
            {"name": "archive-poll", "label": "归档轮询",
             "running": True, "lane": "slow", "stage": "排队等待",
             "elapsed_sec": 95, "last_status": "success"},
            {"name": "subs-brief", "label": "订阅简报",
             "running": False, "lane": "fast",
             "last_status": "success"}],
        "/api/pending": {"total": 3, "items": [
            {"type": "unlock_pending", "title": "大夏守墓人 S01E24",
             "detail": "解锁结果待确认（种子）", "link": "/records?kind=unlock",
             "at": NOW},
            {"type": "archive_failed", "title": "金关 S01E25",
             "detail": "不能移动至相同目录", "link": "/records?kind=archive",
             "at": days(0, 8)},
            {"type": "transfer_pending", "title": "牧神记 S01E41",
             "detail": "待转存（光鸭）", "link": "/records?kind=transfer",
             "at": days(0, 7)}]},
        "/api/auth/totp": {"enabled": False},
        "/api/auth/guest": {"enabled": False},
    }

# List-ish endpoints emptied in the empty-state pass.
EMPTYABLE = {"/api/subs", "/api/logs", "/api/libraries", "/api/scan-runs",
             "/api/archive/orphans", "/api/archive/tasks", "/api/archive-tasks",
             "/api/downloads", "/api/unlock/pending", "/api/backups",
             "/api/pt/sites", "/api/pt/subs", "/api/pt/checkins",
             "/api/checkin/records", "/api/files", "/api/playback/cache",
             "/api/rapid/tasks", "/api/radar", "/api/radar/search",
             "/api/subs/gaps", "/api/media/items", "/api/discover",
             "/api/pending", "/api/system/health-overview",
             "/api/archive/failures", "/api/subs/calendar",
             "/api/discover/douban", "/api/records"}

# ---------------------------------------------------------------- server
class AuditServer:
    def __init__(self, repo, pages, scripts, version):
        self.static = repo / "internal/web/static"
        self.shell_tpl = (repo / "internal/web/templates/shell.html").read_text()
        self.pages, self.scripts, self.version = pages, scripts, version
        self.api = build_api(self.static, version)
        self.unknown = []
        self.empty = False
        outer = self

        class H(BaseHTTPRequestHandler):
            def log_message(self, *a): pass
            def _send(self, code, body, ctype="application/json"):
                if isinstance(body, (dict, list)):
                    body = json.dumps(body, ensure_ascii=False).encode()
                elif isinstance(body, str):
                    body = body.encode()
                self.send_response(code)
                self.send_header("Content-Type", ctype)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
            def do_GET(self): outer.handle(self)
            do_POST = do_GET
            do_PUT = do_GET
            do_DELETE = do_GET

        self.httpd = ThreadingHTTPServer(("127.0.0.1", 0), H)
        self.port = self.httpd.server_address[1]
        threading.Thread(target=self.httpd.serve_forever, daemon=True).start()

    def shell_html(self, path):
        html = self.shell_tpl.replace("{{.Title}}", self.pages.get(path, "Tesea"))
        html = html.replace("{{.Page}}", path.strip("/"))
        html = html.replace("{{.Version}}", self.version)
        html = html.replace("{{.AssetV}}", "audit390")
        scripts = "\n".join(
            f'<script src="/static/{s}?v=audit390"></script>' for s in self.scripts)
        return re.sub(r"\{\{range \.Scripts\}\}.*?\{\{end\}\}", scripts,
                      html, flags=re.S)

    def handle(self, h):
        u = urlparse(h.path); p = u.path; q = parse_qs(u.query)
        send = h._send
        if p.startswith("/static/"):
            f = self.static / p[len("/static/"):]
            if f.is_file() and self.static in f.resolve().parents:
                ct = ("text/css" if p.endswith(".css") else
                      "image/png" if p.endswith(".png") else
                      "application/manifest+json" if p.endswith(".webmanifest")
                      else "text/javascript")
                return send(200, f.read_bytes(), ct)
            return send(404, {"error": "not found"})
        if p in ("/poster.svg", "/backdrop.svg"):
            t = unquote(q.get("t", [""])[0]); hue = q.get("h", ["220"])[0]
            w, hh = (400, 600) if p == "/poster.svg" else (960, 540)
            svg = (f'<svg xmlns="http://www.w3.org/2000/svg" width="{w}" height="{hh}">'
                   f'<defs><linearGradient id="g" x1="0" y1="0" x2="1" y2="1">'
                   f'<stop offset="0" stop-color="hsl({hue},55%,32%)"/>'
                   f'<stop offset="1" stop-color="hsl({int(hue)+40},60%,14%)"/>'
                   f'</linearGradient></defs>'
                   f'<rect width="100%" height="100%" fill="url(#g)"/>'
                   f'<text x="50%" y="52%" font-size="{w//6}" fill="#ffffffcc" '
                   f'text-anchor="middle" font-family="sans-serif">{t}</text></svg>')
            return send(200, svg, "image/svg+xml")
        if p == "/sw.js":
            return send(200, b"self.addEventListener('fetch',()=>{})",
                        "text/javascript")
        if p == "/manifest.webmanifest":
            return send(200, b"{}", "application/manifest+json")
        if p.startswith("/api/"):
            return self.handle_api(h, p, q)
        return send(200, self.shell_html(p), "text/html; charset=utf-8")

    def handle_api(self, h, p, q):
        send = h._send
        empty = self.empty
        if p == "/api/media/items":
            if empty:
                return send(200, {"items": [], "total": 0, "next_cursor": ""})
            parent = q.get("parent_id", [""])[0]
            if parent == "101":
                items = EPISODES
            elif parent:
                items = SEASONS
            else:
                items = ITEMS
                types = q.get("types", [""])[0] or q.get("type", [""])[0]
                if types:
                    want = {t.strip() for t in types.split(",") if t.strip()}
                    items = [x for x in items if x["type"] in want]
            return send(200, {"items": items, "total": len(items),
                              "next_cursor": ""})
        m = re.fullmatch(r"/api/media/items/(\d+)(/.*)?", p)
        if m:
            sub = m.group(2) or ""
            it = next((x for x in ITEMS + SEASONS + EPISODES
                       if x["id"] == int(m.group(1))), ITEMS[1])
            if sub == "/next":
                return send(200, EPISODES[1])
            if sub == "/versions":
                return send(200, {"versions": [
                    {"path": it.get("path", ""), "drive": "p115",
                     "size": 2_000_000_000, "quality": "2160p"}]})
            if sub == "/stream":
                # Never a real stream: play page must not autoplay
                # against anything but this mock.
                return send(200, {"url": "", "error": "审计 mock：不提供播放流"})
            if sub.startswith("/scrape"):
                return send(200, {"candidates": [], "ok": True})
            return send(200, it)
        if p == "/api/discover":
            kind = q.get("type", ["movie"])[0]
            items = [] if empty else disc_items(kind)
            return send(200, {"configured": True, "items": items})
        if p == "/api/discover/detail":
            kind = q.get("type", ["movie"])[0]
            it = disc_items(kind)[1]
            return send(200, {"configured": True, **it, "media_type": kind,
                "genres": ["剧情", "动作", "悬疑"],
                "runtime_min": 128 if kind == "movie" else 0,
                "tagline": "种子标语：山海之间，自有回响。",
                "backdrop": backdrop(it["title"], 230),
                "total_seasons": 1 if kind == "tv" else 0,
                "total_episodes": 52 if kind == "tv" else 0,
                "overview": "种子详情简介：" + "这是一段足够长的简介文本，用来检查发现详情页的简介截断与展开按钮、海报居中排版、星级与元信息行在 390px 下是否溢出或重叠。" * 3})
        if p == "/api/discover/douban":
            kind = q.get("type", ["movie"])[0]
            items = [] if empty else disc_items(kind)
            return send(200, {"configured": True, "items": items,
                              "source": q.get("source", ["hot"])[0]})
        if p == "/api/discover/douban/search":
            items = [] if empty else [
                {"douban_id": "35639782", "title": "遮天 年番1",
                 "media_type": "tv", "year": 2023, "rating": 6.0,
                 "rating_count": 11756, "poster": poster("遮天", 210),
                 "overview": "中国大陆 / 动画 奇幻 冒险",
                 "in_library": True, "subscribed": False},
                {"douban_id": "26787146", "title": "遮天",
                 "media_type": "tv", "year": 2026, "rating": 0,
                 "poster": "", "overview": "中国大陆 / 剧情",
                 "in_library": False, "subscribed": False}]
            return send(200, {"configured": True, "total": len(items),
                              "items": items})
        if p == "/api/discover/douban/detail":
            kind = q.get("type", ["movie"])[0]
            it = disc_items(kind)[1]
            return send(200, {"configured": True, **it, "media_type": kind,
                              "genres": ["剧情"], "runtime_min": 128,
                              "backdrop": backdrop(it["title"], 230),
                              "overview": "种子豆瓣详情简介。" * 8})
        if p == "/api/discover/favorite":
            return send(200, {"favorite": True, "count": 1})
        if p == "/api/discover/douban/resolve":
            return send(200, {"tmdb_id": 1001, "media_type": "movie"})
        if p == "/api/records":
            kind = q.get("kind", ["transfer"])[0]
            return send(200, [] if empty else RECORDS.get(kind, []))
        if p == "/api/logs":
            if empty:
                return send(200, [])
            typ = q.get("type", [""])[0]
            rows = [r for r in LOGS if not typ or typ == "global"
                    or r.get("type") == typ or r.get("kind") == typ]
            return send(200, rows)
        if p in self.api:
            if empty and p in EMPTYABLE:
                v = self.api[p]
                if isinstance(v, list):
                    return send(200, [])
                if p == "/api/files":
                    return send(200, {"path": "", "parent": "", "entries": []})
                if p == "/api/playback/cache":
                    return send(200, {"total": 0, "valid": 0, "rows": []})
                if p == "/api/rapid/tasks":
                    return send(200, {"tasks": []})
                if p == "/api/radar":
                    return send(200, {"channels": []})
                if p == "/api/radar/search":
                    return send(200, {"hits": [], "errors": []})
                if p == "/api/subs/gaps":
                    return send(200, {"summary": {}, "rows": []})
                if p == "/api/archive/failures":
                    return send(200, {"total": 0, "shown": 0,
                                      "truncated": False, "by_reason": {},
                                      "by_kind": {}, "items": []})
                if p == "/api/subs/calendar":
                    return send(200, {"events": []})
                if p == "/api/pending":
                    return send(200, {"total": 0, "items": []})
                if p == "/api/system/health-overview":
                    # 健康总览空态：同形状全零，卡片显示暂无数据。
                    zero = {"ok": 0, "warn": 0, "error": 0,
                            "unconfigured": 0, "unprobed": 0, "total": 0}
                    return send(200, {
                        "version": self.version, "checked_at": NOW,
                        "stale": False, "cache_age_sec": 0,
                        "overall": "ok", "counts": zero,
                        "anomaly_total": 0, "anomalies": [],
                        "env": {"overall": "ok", "counts": zero,
                                "items": []},
                        "ext": {"overall": "ok", "counts": zero,
                                "rows": []},
                        "scheduler": {"status": "unknown", "total": 0,
                                      "running": 0, "failed": 0,
                                      "failed_jobs": []}})
            return send(200, self.api[p])
        if p.startswith("/api/media/items/"):
            return send(404, {"error": "条目不存在"})
        # Unknown API: record as mock gap, answer {} so the page
        # can render; the report separates these from page bugs.
        self.unknown.append(f"{h.command} {p}")
        return send(200, {})


# ---------------------------------------------------------------- C5 三端
# 8320/8360 mock 隔离实例（同 8220 原则：源码静态资源+种子 API，
# 不碰生产/真实账号/上游）。跨端断言：端切换胶囊四端口齐全、
# 当前端高亮、href 同 hostname 换端口、无新标签、点击同页落到
# 目标端口（route stub 落点）；PWA 断言：manifest/apple 图标
# 链接在场且图标 ?v=<Version> 三端统一（真实 handler 由
# mediaweb c_round_test 覆盖，这里验前端引用与渲染）。
class SurfaceServer:
    """One mock surface: shell + static + seeded API dict."""

    def __init__(self, repo, version, shell_rel, static_rel, api,
                 manifest_name, manifest_desc):
        self.repo, self.version = repo, version
        self.shell = (repo / shell_rel).read_text()
        self.static = repo / static_rel
        self.api = api
        self.unknown = []
        self.manifest_name, self.manifest_desc = manifest_name, manifest_desc
        outer = self

        class H(BaseHTTPRequestHandler):
            def log_message(self, *a): pass
            def _send(self, code, body, ctype="application/json"):
                if isinstance(body, (dict, list)):
                    body = json.dumps(body, ensure_ascii=False).encode()
                elif isinstance(body, str):
                    body = body.encode()
                self.send_response(code)
                self.send_header("Content-Type", ctype)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
            def do_GET(self): outer.handle(self)
            do_POST = do_GET
            do_PUT = do_GET
            do_DELETE = do_GET

        self.httpd = ThreadingHTTPServer(("127.0.0.1", 0), H)
        self.port = self.httpd.server_address[1]
        threading.Thread(target=self.httpd.serve_forever, daemon=True).start()

    def shell_html(self):
        html = self.shell.replace("/*__TESEA_THEME__*/",
            'window.__teseaTheme={mode:"dark",darkStyle:"deepblack",'
            'colorStyle:"amber"};window.__teseaAdminURL="";')
        return html.replace("__TESEA_VERSION__", self.version)

    def handle(self, h):
        u = urlparse(h.path); p = u.path; send = h._send
        if p == "/manifest.webmanifest":
            icon = lambda f, s, pur: {
                "src": f"/static/icons/{f}?v={self.version}",
                "sizes": s, "type": "image/png", "purpose": pur}
            return send(200, {
                "name": self.manifest_name, "short_name": self.manifest_name,
                "description": self.manifest_desc, "lang": "zh-CN",
                "start_url": "/", "scope": "/", "display": "standalone",
                "background_color": "#0a0c10", "theme_color": "#0a0c10",
                "icons": [icon("icon-192.png", "192x192", "any"),
                          icon("icon-512.png", "512x512", "any"),
                          icon("icon-maskable-512.png", "512x512", "maskable")]},
                "application/manifest+json")
        if p.startswith("/static/"):
            f = self.static / p[len("/static/"):]
            if f.is_file() and self.static in f.resolve().parents:
                ct = ("text/css" if p.endswith(".css") else
                      "image/png" if p.endswith(".png") else
                      "text/javascript")
                return send(200, f.read_bytes(), ct)
            return send(404, {"error": "not found"})
        if p in ("/poster.svg", "/backdrop.svg"):
            return send(200, '<svg xmlns="http://www.w3.org/2000/svg" '
                        'width="400" height="600"><rect width="100%" '
                        'height="100%" fill="#345"/></svg>', "image/svg+xml")
        if p.startswith("/api/"):
            if p in self.api:
                v = self.api[p]
                return send(200, v() if callable(v) else v)
            for prefix, v in self.api.items():
                if prefix.endswith("*") and p.startswith(prefix[:-1]):
                    return send(200, v() if callable(v) else v)
            self.unknown.append(f"{h.command} {p}")
            return send(200, {})
        return send(200, self.shell_html(), "text/html; charset=utf-8")


def media_api():
    libs = [{"id": 1, "name": "电影", "type": "movie", "item_count": 12},
            {"id": 2, "name": "剧集", "type": "tvshows", "item_count": 5}]
    return {
        "/api/theme": {"mode": "dark", "darkStyle": "deepblack",
                       "colorStyle": "amber"},
        "/api/auth/me": {"username": "audit-temp", "is_admin": True},
        "/api/auth/status": {"setup_required": False,
                             "authenticated": True,
                             "username": "audit-temp", "is_admin": True},
        "/api/prefs": {},
        "/api/libraries": libs,
        "/api/home": {"libraries": libs, "hero": ITEMS[:2],
                      "resume": [], "recent": ITEMS[:8],
                      "recent_audio": [], "shelves": []},
        "/api/collections": {"items": [], "total": 0},
        "/api/media/items": {"items": ITEMS, "total": len(ITEMS)},
        "/api/favorites": {"items": ITEMS[:3], "total": 3},
        "/api/history": {"items": ITEMS[:3], "total": 3},
        "/api/search/hot": {"recent": [], "hot": ["遮天", "完美世界"]},
        "/api/search": {"items": ITEMS[:4], "total": 4, "people": []},
        "/api/missing": {"total": 0, "items": []},
        "/api/media/rule-libraries": [],
        "/api/media/rule-templates": {"items": []},
        "/api/logs": [],
        "/api/scan-runs": [],
        "/api/users": {"items": [{"id": 1, "username": "audit-temp",
                                  "is_admin": True}]},
        "/api/api-keys": {"items": []},
    }


def music_api():
    albums = [{"id": i + 1, "name": f"审计专辑{i+1}", "child_count": 10,
               "poster_url": "", "added_at": days(-i), "compilation": False}
              for i in range(6)]
    tracks = [{"id": 100 + i, "name": f"审计单曲{i+1}",
               "album_name": "审计专辑1", "album_id": 1,
               "favorite": i == 0, "added_at": days(-i)} for i in range(8)]
    scrape = {"album_cover": 5, "album_total": 6, "track_duration": 8,
              "track_total": 8, "lyrics_cached": 6, "lyrics_hit": 4,
              "artist_avatar": 2, "artist_total": 3,
              "compilation_albums": 0}
    return {
        "/api/theme": {"mode": "dark", "darkStyle": "deepblack",
                       "colorStyle": "amber"},
        "/api/auth/me": {"username": "audit-temp", "is_admin": True},
        "/api/music/overview": {"albums": 6, "tracks": 8, "artists": 3,
                                "scrape": scrape, "recent_albums": albums},
        "/api/music/albums": {"items": albums, "total": len(albums)},
        "/api/music/albums/1": {"album": albums[0], "tracks": tracks,
                                "total": len(tracks)},
        "/api/music/artists": {"items": [
            {"name": "审计歌手", "count": 8, "avatar_url": "",
             "compilation": False}], "total": 1},
        "/api/music/tracks": {"items": tracks, "total": len(tracks)},
        "/api/music/settings": {
            "scrape": scrape,
            "stats": {"albums": 6, "tracks": 8, "artists": 3,
                      "compilations": 0, "favorites": 1,
                      "duration_hours": 2, "year_covered": 6,
                      "track_covered": 8, "missing_albums": 0,
                      "missing_tracks": 0, "cover_pending": 1,
                      "cover_miss": 0, "cover_miss2": 0,
                      "lyrics_miss": 2, "search_cache": 0,
                      "avatar_miss": 1, "lyrics_hit": 4,
                      "avatar_hit": 2},
            "log": [], "run": None},
    }


# (name, path) per surface; hash routes ride the shell at /.
MEDIA_VISITS = [
    ("media8320-home", "/"), ("media8320-favorites", "/#/favorites"),
    ("media8320-history", "/#/history"),
    ("media8320-collections", "/#/collections"),
    ("media8320-search", "/#/search"),
    ("media8320-settings", "/#/settings"),
    ("media8320-missing", "/#/missing"),
    ("media8320-rules", "/#/rules"),
    ("media8320-admin-settings", "/#/admin/settings"),
]
MUSIC_VISITS = [
    ("music8360-home", "/"), ("music8360-albums", "/?tab=albums"),
    ("music8360-artists", "/?tab=artists"),
    ("music8360-tracks", "/?tab=tracks"),
    ("music8360-fav", "/?tab=fav"),
    ("music8360-settings", "/?tab=settings"),
    ("music8360-album", "/?album=1"),
]

CROSS_END_JS = r"""() => {
  const pills = [...document.querySelectorAll('.end-pill')];
  const byPort = {};
  for (const a of pills) {
    let port = '';
    try { port = new URL(a.href).port; } catch (e) {}
    if (port && !(port in byPort)) byPort[port] = {
      href: a.href, active: a.classList.contains('is-active'),
      target: a.getAttribute('target') || '',
      text: a.innerText.trim().replace(/\s+/g, '')};
  }
  const head = {
    manifest: (document.querySelector('link[rel="manifest"]') || {}).href || '',
    icon: (document.querySelector('link[rel="icon"]') || {}).href || '',
    apple: (document.querySelector('link[rel="apple-touch-icon"]') || {}).href || '',
    theme: (document.querySelector('meta[name="theme-color"]') || {}).content || '',
  };
  const visible = pills.filter(a => {
    const r = a.getBoundingClientRect();
    return r.width > 0 && r.height > 0 && a.offsetParent !== null;
  }).length;
  return {pills: byPort, head, visiblePills: visible,
          loginWall: document.body.innerText.includes('登录后继续观看')};
}"""


def cross_end_failures(surface, own_port, version, info):
    fails = []
    pills = info.get("pills") or {}
    for port in ("8220", "8320", "8360", "8420"):
        p = pills.get(port)
        if not p:
            fails.append(f"{surface} 端切换缺 {port} 胶囊")
            continue
        if p["target"] == "_blank":
            fails.append(f"{surface} {port} 胶囊新标签打开（须同页）")
        if port not in p["text"]:
            fails.append(f"{surface} {port} 胶囊未标端口: {p['text']}")
    own = pills.get(str(own_port))
    if own and not own["active"]:
        fails.append(f"{surface} 当前端 {own_port} 未高亮")
    for port, p in pills.items():
        if port != str(own_port) and p["active"]:
            fails.append(f"{surface} 非当前端 {port} 误高亮")
    if info.get("loginWall"):
        fails.append(f"{surface} 停在登录页，未进应用（mock 种子缺失）")
    if (info.get("visiblePills") or 0) < 4:
        fails.append(f"{surface} 可见端切换胶囊 "
                     f"{info.get('visiblePills')} < 4")
    head = info.get("head") or {}
    if "/manifest.webmanifest" not in head.get("manifest", ""):
        fails.append(f"{surface} 缺 manifest 链接")
    for k in ("icon", "apple"):
        if f"?v={version}" not in head.get(k, ""):
            fails.append(f"{surface} {k} 图标版本未统一 ?v={version}: "
                         f"{head.get(k)}")
    return fails

# ---------------------------------------------------------------- audit
# Tab/query variants worth a screenshot each (base page must exist).
VARIANTS = [
    ("subs-discover-movie", "/subs?tab=discover&dtab=movie"),
    ("subs-discover-tv", "/subs?tab=discover&dtab=tv"),
    ("subs-calendar", "/subs?tab=calendar"),
    ("subs-radar", "/subs?tab=radar"),
    ("subs-radar-channels", "/subs?tab=radar&ctab=channels"),
    ("subs-rules", "/subs?tab=rules"),
    ("subs-scan", "/subs?tab=scan"),
    ("subs-settings", "/subs?tab=settings"),
    ("libraries-sync", "/libraries?mode=sync"),
    ("libraries-add", "/libraries?mode=add"),
    ("records-archive", "/records?kind=archive"),
    ("records-play", "/records?kind=play"),
    ("records-transfer", "/records?kind=transfer"),
    ("records-unlock", "/records?kind=unlock"),
    ("logs-pending", "/logs?view=pending"),
    ("pt-subs", "/pt?tab=subs"),
    ("pt-settings", "/pt?tab=settings"),
    ("settings-pan-p115", "/settings?pan=p115"),
    ("settings-pan-guangya", "/settings?pan=guangya"),
    ("settings-deeplink-notify", "/settings#settings-group-notify"),
    ("settings-deeplink-extensions", "/settings#settings-extensions"),
    ("settings-deeplink-danger", "/settings#settings-danger"),
    ("rapid-account", "/rapid?tab=account"),
    ("item-series", "/item?id=2"),
    ("item-season", "/item?id=101"),
    ("item-episode", "/item?id=201"),
    ("play-episode", "/play?id=201"),
]
# Pages also shot full-page (long content).
FULL = {"/", "/settings", "/subs", "/logs", "/tasks", "/archive-settings"}
# Empty-state pass subset.
EMPTY_PAGES = ["/", "/subs", "/subs?tab=radar", "/records?kind=archive",
               "/logs", "/downloads", "/tasks", "/libraries", "/media",
               "/pt", "/checkin", "/cache", "/files", "/backup", "/rapid"]

METRICS = """() => {
  const de = document.documentElement;
  const text = document.body.innerText || '';
  const wide = [...document.querySelectorAll('body *')]
    .filter(e => { const r = e.getBoundingClientRect();
      return r.right > 391.5 && r.left >= -1 && r.width > 0
        && getComputedStyle(e).overflowX === 'visible'
        && !e.closest('.tabbar') && !e.closest('#sidebar')
        && e.offsetParent !== null; })
    .slice(0, 6).map(e => (String(e.className).slice(0, 40) || e.tagName)
      + '@right=' + Math.round(e.getBoundingClientRect().right));
  const links = [...document.querySelectorAll('a[href]')]
    .map(a => [a.innerText.trim().replace(/\\s+/g, ' ').slice(0, 24),
               a.getAttribute('href')]);
  return {
    title: document.title,
    url: location.pathname + location.search,
    scrollW: de.scrollWidth, clientW: de.clientWidth,
    overflow: de.scrollWidth > de.clientWidth + 1,
    wide,
    undef: (text.match(/undefined/g) || []).length,
    nan: (text.match(/\\bNaN\\b/g) || []).length,
    objObj: (text.match(/\\[object Object\\]/g) || []).length,
    iso: (text.match(/\\d{4}-\\d{2}-\\d{2}T\\d{2}:\\d{2}/g) || []).length,
    unnamed: (text.match(/未命名设置/g) || []).length,
    h1: (document.querySelector('h1') || {}).innerText || '',
    textLen: text.trim().length,
    textStart: text.slice(0, 140).replace(/\\n/g, ' | '),
    deadLinks: links.filter(([, h]) => !h || h === '#'
      || h.startsWith('javascript:')),
    links: links.length,
  };
}"""

def page_failures(info):
    fails = []
    if info.get("overflow"):
        fails.append(f"横向溢出 scrollW={info['scrollW']} wide={info.get('wide')}")
    if info.get("undef"):
        fails.append(f"undefined×{info['undef']}")
    if info.get("nan"):
        fails.append(f"NaN×{info['nan']}")
    if info.get("objObj"):
        fails.append(f"[object Object]×{info['objObj']}")
    if info.get("iso"):
        fails.append(f"ISO时间戳原串×{info['iso']}")
    if info.get("unnamed"):
        fails.append(f"未命名设置×{info['unnamed']}")
    if info.get("deadLinks"):
        fails.append(f"死链 {info['deadLinks'][:3]}")
    if info.get("errors"):
        fails.append(f"JS错误 {info['errors'][:2]}")
    if info.get("bad"):
        fails.append(f"HTTP错误 {info['bad'][:2]}")
    if info.get("textLen", 0) < 10:
        fails.append(f"页面近乎空白 textLen={info.get('textLen')}")
    if info.get("exception"):
        fails.append(f"审计异常 {info['exception']}")
    return fails

async def run_audit(args):
    from playwright.async_api import async_playwright
    repo = Path(args.repo).expanduser().resolve()
    pages, scripts, version = discover(repo)
    out = Path(args.out).expanduser() if args.out else \
        Path.home() / "workspace/ui-audit-go"
    out.mkdir(parents=True, exist_ok=True)
    srv = AuditServer(repo, pages, scripts, version)
    base = f"http://127.0.0.1:{srv.port}"

    # Visit list: every discovered page + variants whose base exists.
    visits = []
    for path in sorted(pages, key=lambda p: (p != "/", p)):
        name = "dashboard" if path == "/" else path.strip("/").replace("/", "-")
        visits.append((name, path, path in FULL))
    seen_paths = {v[1] for v in visits}
    for name, path in VARIANTS:
        if path.split("?")[0].split("#")[0] in pages and path not in seen_paths:
            visits.append((name, path, False))
            seen_paths.add(path)
    if args.only:
        visits = [v for v in visits if args.only in v[0] or args.only in v[1]]

    results = []

    async with async_playwright() as pw:
        browser = await pw.chromium.launch()
        ctx = await browser.new_context(
            viewport={"width": 390, "height": 844},
            device_scale_factor=2, is_mobile=True, has_touch=True)
        page = await ctx.new_page()
        # /media same-page jumps to the media web UI on :8320;
        # stub it locally so the audit never leaves the mock.
        for _port in (8220, 8320, 8360, 8420):
            await page.route(f"**://127.0.0.1:{_port}/**",
                lambda route, _port=_port: route.fulfill(
                    status=200, content_type="text/html; charset=utf-8",
                    body='<meta name="viewport" content="width=device-width,'
                         f' initial-scale=1"><h1>{_port} 端</h1>'
                         f'<p>{_port}（审计 mock 跨端落点）</p>'))

        async def visit(name, path, full=False, action=None, shot=True,
                        base_override=None):
            errors, bad = [], []
            h1 = lambda e: errors.append(str(e)[:200])
            h2 = lambda m: errors.append(m.text[:200]) if m.type == "error" else None
            h3 = lambda r: bad.append(f"{r.status} {urlparse(r.url).path}") \
                if r.status >= 400 else None
            page.on("pageerror", h1); page.on("console", h2)
            page.on("response", h3)
            info = {"name": name, "path": path}
            try:
                try:
                    await page.goto((base_override or base) + path,
                                    wait_until="networkidle",
                                    timeout=12000)
                except Exception:
                    # Polling pages may never go idle; measure what
                    # rendered instead of failing the visit.
                    await page.wait_for_timeout(800)
                await page.wait_for_timeout(500)
                if action:
                    await action()
                info.update(await page.evaluate(METRICS))
                if shot:
                    await page.screenshot(path=str(out / f"{name}.png"))
                    if full:
                        await page.screenshot(
                            path=str(out / f"{name}-full.png"), full_page=True)
            except Exception as e:  # noqa: BLE001 - report, keep going
                info["exception"] = str(e)[:200]
            info["errors"] = errors[:4]
            info["bad"] = bad[:4]
            info["failures"] = page_failures(info)
            if path in ("/item", "/play") and info.get("textLen", 0) >= 10:
                info["expected_error"] = True
                info["failures"] = [f for f in info["failures"]
                                     if not f.startswith("HTTP错误")
                                     and not (f.startswith("JS错误")
                                              and "404" in f)]
            results.append(info)
            mark = "FAIL" if info["failures"] else "ok  "
            print(f"{mark} {name:28s} {path:42s} scrollW={info.get('scrollW')} "
                  f"undef={info.get('undef')} nan={info.get('nan')} "
                  f"errors={len(errors)}"
                  + (f" :: {'; '.join(info['failures'])}" if info["failures"] else ""))
            page.remove_listener("pageerror", h1)
            page.remove_listener("console", h2)
            page.remove_listener("response", h3)
            return info

        for name, path, full in visits:
            await visit(name, path, full=full)

        # ---- interactions (only when the base page exists) ----
        if "/" in pages and not args.only:
            async def drawer():
                tabs = page.locator(".tabbar .tab-item")
                if await tabs.count():
                    await tabs.last.click()
                    await page.wait_for_timeout(500)
            await visit("interact-drawer", "/", action=drawer)

            async def dash_seg():
                btn = page.locator(".dash-seg-btn", has_text="任务")
                if await btn.count():
                    await btn.first.click()
                    await page.wait_for_timeout(400)
            await visit("interact-dashboard-task", "/", action=dash_seg)
        if "/subs" in pages and not args.only:
            async def open_detail():
                card = page.locator(".disc-card")
                if await card.count() > 1:
                    await card.nth(1).click()
                    await page.wait_for_timeout(700)
            await visit("interact-discover-detail",
                        "/subs?tab=discover&dtab=movie",
                        full=True, action=open_detail)
            await visit("interact-discover-detail-tv",
                        "/subs?tab=discover&dtab=tv",
                        full=True, action=open_detail)
            async def subs_search_subscribe():
                await page.locator("#q").fill("遮天")
                await page.locator("#go").click()
                await page.wait_for_selector(".tmdb-hit", timeout=5000)
                await page.locator(".tmdb-hit .ops .btn").first.click()
                await page.wait_for_timeout(700)
            await visit("interact-subs-search", "/subs",
                        full=True, action=subs_search_subscribe)
        if "/settings" in pages and not args.only:
            # Each settings tab + cross-group search.
            await page.goto(base + "/settings", wait_until="networkidle")
            await page.wait_for_timeout(700)
            tab_names = await page.evaluate(
                "() => [...document.querySelectorAll('.settings-list-row')]"
                ".map(a => a.querySelector('.settings-row-name').innerText.trim())")
            for i, tab in enumerate(tab_names):
                async def click_tab(i=i):
                    await page.evaluate(
                        f"() => document.querySelectorAll("
                        f"'.settings-list-row')[{i}]?.click()")
                    await page.wait_for_timeout(350)
                await visit(f"interact-settings-tab{i}-{tab}", "/settings",
                            action=click_tab, shot=(i == 0))
            async def settings_search():
                box = page.locator("#settings-search")
                if await box.count():
                    await box.fill("tmdb")
                    await page.wait_for_timeout(450)
            await visit("interact-settings-search-tmdb", "/settings",
                        action=settings_search)

        # ---- empty-state pass ----
        if not args.no_empty and not args.only:
            srv.empty = True
            try:
                for path in EMPTY_PAGES:
                    if path.split("?")[0] not in pages:
                        continue
                    name = "empty-" + (path.strip("/").replace("/", "-")
                                       .replace("?", "-").replace("=", "-")
                                       .replace("&", "-") or "dashboard")
                    await visit(name, path)
            finally:
                srv.empty = False
        # ---- C5: 8320/8360 surfaces + cross-end assertions ----
        if not args.only or any(k in args.only for k in
                                ("8320", "8360", "media", "music",
                                 "cross", "pwa")):
            media_srv = SurfaceServer(
                repo, version, "internal/mediaweb/static/index.html",
                "internal/mediaweb/static", media_api(),
                "Tesea 媒体", "电影、剧集与合集观看")
            music_srv = SurfaceServer(
                repo, version, "internal/mediaweb/static/music.html",
                "internal/mediaweb/static", music_api(),
                "Tesea 音乐", "专辑、歌手与单曲播放")
            media_base = f"http://127.0.0.1:{media_srv.port}"
            music_base = f"http://127.0.0.1:{music_srv.port}"
            for name, path in MEDIA_VISITS:
                await visit(name, path, base_override=media_base)
            for name, path in MUSIC_VISITS:
                await visit(name, path, base_override=music_base)
            # Cross-end + PWA assertions on each surface home.
            for surface, own, url in (
                    ("admin8220", 8220, base + "/"),
                    ("media8320", 8320, media_base + "/"),
                    ("music8360", 8360, music_base + "/")):
                info = {"name": f"cross-{surface}", "path": url}
                try:
                    await page.goto(url, wait_until="networkidle",
                                    timeout=12000)
                except Exception:
                    await page.wait_for_timeout(800)
                await page.wait_for_timeout(500)
                try:
                    got = await page.evaluate(CROSS_END_JS)
                    info.update(got)
                    fails = cross_end_failures(surface, own, version, got)
                    # Click a non-active pill: must land same-page
                    # on that port (stub), never a new tab.
                    target = 8360 if own != 8360 else 8320
                    pages_before = len(ctx.pages)
                    await page.evaluate(
                        """(port) => {
                          const a = [...document.querySelectorAll('.end-pill')]
                            .find(x => { try {
                              return new URL(x.href).port === String(port);
                            } catch (e) { return false; } });
                          if (a) a.click();
                        }""", target)
                    await page.wait_for_timeout(700)
                    landed = urlparse(page.url).port
                    if landed != target:
                        fails.append(
                            f"{surface} 点 {target} 胶囊落点端口={landed}")
                    if len(ctx.pages) != pages_before:
                        fails.append(f"{surface} 跨端跳转开了新标签")
                    info["landed_port"] = landed
                except Exception as e:  # noqa: BLE001
                    fails = [f"跨端断言异常 {str(e)[:160]}"]
                info["failures"] = fails
                info["errors"] = []
                info["bad"] = []
                results.append(info)
                mark = "FAIL" if fails else "ok  "
                print(f"{mark} cross-{surface:22s} own={own} "
                      f"pills={sorted((info.get('pills') or {}).keys())}"
                      + (f" :: {'; '.join(fails)}" if fails else ""))
            srv.unknown += media_srv.unknown + music_srv.unknown

        await browser.close()

    unknown = sorted(set(srv.unknown))
    failed = [r for r in results if r["failures"]]
    report = {
        "version": version, "repo": str(repo), "generated_at": NOW,
        "viewport": "390x844", "pages_discovered": sorted(pages),
        "scripts": scripts, "visited": len(results),
        "failed": len(failed), "unknown_api": unknown,
        "results": results,
    }
    (out / "report.json").write_text(
        json.dumps(report, ensure_ascii=False, indent=1))
    lines = [f"Tesea {version} 390px UI 审计 {NOW}",
             f"发现页面 {len(pages)} · 访问 {len(results)} · 失败 {len(failed)}"
             f" · 未知API(mock缺口) {len(unknown)}", ""]
    for r in results:
        lines.append(f"{'FAIL' if r['failures'] else 'ok  '} {r['name']} "
                     f"{r['path']} scrollW={r.get('scrollW')} "
                     f"undef={r.get('undef')} nan={r.get('nan')} "
                     f"errors={len(r.get('errors', []))}")
        for f in r["failures"]:
            lines.append(f"     - {f}")
    if unknown:
        lines += ["", "未知 API（mock 未种子，需补种子或确认前端多余调用）:"]
        lines += [f"  {u}" for u in unknown]
    (out / "report.txt").write_text("\n".join(lines) + "\n")
    print(f"\n访问 {len(results)} 页/态 · 失败 {len(failed)} · "
          f"未知API {len(unknown)}")
    if unknown:
        print("未知API:", ", ".join(unknown))
    print(f"报告: {out}/report.txt  截图: {out}/*.png")
    return 1 if failed else 0

def main():
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--out", help="输出目录（默认 ~/workspace/ui-audit-go）")
    ap.add_argument("--repo", default=str(Path(__file__).resolve().parent.parent),
                    help="tesea 仓库根（默认脚本上级目录）")
    ap.add_argument("--only", help="只跑名称/路径含此子串的页（跳过交互/空态）")
    ap.add_argument("--no-empty", action="store_true", help="跳过空态二轮")
    args = ap.parse_args()
    sys.exit(asyncio.run(run_audit(args)))

if __name__ == "__main__":
    main()
