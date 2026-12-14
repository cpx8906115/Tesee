"""SQLite 存储层：settings / tasks / history / file_states。

设计（沿用 MyHaven 的模式）：
- WAL 模式、外键开启、行以 dict 返回。
- 写路径复用单条长连接并用一把锁串行化；只读路径走有界 RO 连接池
  （WAL 下多读并行，不占写锁），保证调度循环 + Web 请求多线程下安全；
  连接调优：cache_size=-64000（64MB 页缓存）、synchronous=NORMAL、
  busy_timeout=5000、temp_store=MEMORY。
- 建表全部 ``IF NOT EXISTS``，幂等。

``history.status`` 取值：``success`` / ``skipped_conflict`` / ``failed`` /
``dry_run`` / ``unmatched``。
"""

from __future__ import annotations

import json
import queue
import re
import sqlite3
import threading
import time
from contextlib import contextmanager
from datetime import datetime, timedelta, timezone
from functools import lru_cache
from pathlib import Path
from typing import Any, Iterator, Sequence


RAPID_HISTORY_STATUSES = (
    "rapid_ok",
    "uploaded",
    "skipped_exists",
    "need_upload",
    "failed",
    "dry_hit",
    "dry_miss",
    "dry_exists",
)

#: 增量跳过只对这些「已完成」状态生效；failed/need_upload 下次仍重试。
RAPID_SUCCESS_STATUSES = ("rapid_ok", "uploaded", "skipped_exists")

# 子系统建表 SQL 单一事实来源：mp/pt/perf/staging 的 ensure_* 直接
# 引用这里的常量（此前各模块各存一份与 _SCHEMA 重复的 DDL）。
STAGING_SCHEMA = """
CREATE TABLE IF NOT EXISTS staging_uploads (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    path           TEXT NOT NULL UNIQUE,
    rel_path       TEXT NOT NULL DEFAULT '',
    name           TEXT NOT NULL DEFAULT '',
    size           INTEGER NOT NULL DEFAULT 0,
    sha1           TEXT NOT NULL DEFAULT '',
    status         TEXT NOT NULL DEFAULT 'pending',
    attempts       INTEGER NOT NULL DEFAULT 0,
    last_error     TEXT NOT NULL DEFAULT '',
    next_retry_at  REAL NOT NULL DEFAULT 0,
    first_seen_at  REAL NOT NULL DEFAULT 0,
    last_size      INTEGER NOT NULL DEFAULT -1,
    last_mtime     REAL NOT NULL DEFAULT 0,
    cloud_name     TEXT NOT NULL DEFAULT '',
    pickcode       TEXT NOT NULL DEFAULT '',
    notified       INTEGER NOT NULL DEFAULT 0,
    created_at     TEXT NOT NULL DEFAULT '',
    updated_at     TEXT NOT NULL DEFAULT ''
);

"""

MP_SCHEMA = """
CREATE TABLE IF NOT EXISTS mp_library_scan (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    scanned_at TEXT NOT NULL DEFAULT '',
    series_count INTEGER NOT NULL DEFAULT 0,
    missing_series_count INTEGER NOT NULL DEFAULT 0,
    missing_episodes_count INTEGER NOT NULL DEFAULT 0,
    report_json TEXT NOT NULL DEFAULT '{}',
    status TEXT NOT NULL DEFAULT 'done',
    error TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS mp_subtitle_missing (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    item_id TEXT NOT NULL UNIQUE,
    item_type TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    series_title TEXT NOT NULL DEFAULT '',
    season INTEGER,
    episode INTEGER,
    tmdb_id TEXT NOT NULL DEFAULT '',
    media_path TEXT NOT NULL DEFAULT '',
    missing_langs TEXT NOT NULL DEFAULT '',
    present_langs TEXT NOT NULL DEFAULT '',
    has_sidecar INTEGER NOT NULL DEFAULT 0,
    scanned_at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS mp_subtitle_records (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    item_id TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    season INTEGER,
    episode INTEGER,
    language TEXT NOT NULL DEFAULT '',
    provider TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT '',
    saved_path TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    created TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS mp_download_archive_log (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    hash TEXT NOT NULL UNIQUE,
    name TEXT NOT NULL DEFAULT '',
    category TEXT NOT NULL DEFAULT '',
    content_path TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL DEFAULT 0,
    created TEXT NOT NULL DEFAULT '',
    updated TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS mp_chat_history (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    role TEXT NOT NULL DEFAULT '',
    content TEXT NOT NULL DEFAULT '',
    tool_name TEXT NOT NULL DEFAULT '',
    created TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS mp_pending_actions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    tool TEXT NOT NULL DEFAULT '',
    args_json TEXT NOT NULL DEFAULT '{}',
    summary TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'pending',
    result TEXT NOT NULL DEFAULT '',
    created TEXT NOT NULL DEFAULT '',
    decided_at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS mp_discover_cache (
    cache_key TEXT PRIMARY KEY,
    source TEXT NOT NULL DEFAULT '',
    media_type TEXT NOT NULL DEFAULT '',
    board TEXT NOT NULL DEFAULT '',
    payload_json TEXT NOT NULL DEFAULT '[]',
    status TEXT NOT NULL DEFAULT 'empty',
    error TEXT NOT NULL DEFAULT '',
    fetched_at TEXT NOT NULL DEFAULT '',
    attempted_at TEXT NOT NULL DEFAULT '',
    expires_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_mp_library_scan_at ON mp_library_scan(scanned_at);
CREATE INDEX IF NOT EXISTS idx_mp_subtitle_records_created ON mp_subtitle_records(created);
CREATE INDEX IF NOT EXISTS idx_mp_chat_created ON mp_chat_history(created);
CREATE INDEX IF NOT EXISTS idx_mp_pending_status ON mp_pending_actions(status);
"""

PT_SCHEMA = """
CREATE TABLE IF NOT EXISTS pt_sites (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL DEFAULT '',
    base_url TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1,
    priority INTEGER NOT NULL DEFAULT 100,
    category TEXT NOT NULL DEFAULT 'tesee',
    cat_movie TEXT NOT NULL DEFAULT '',
    cat_tv TEXT NOT NULL DEFAULT '',
    last_check_at TEXT NOT NULL DEFAULT '',
    last_check_ok INTEGER NOT NULL DEFAULT 0,
    last_check_msg TEXT NOT NULL DEFAULT '',
    last_stats_json TEXT NOT NULL DEFAULT '{}',
    created TEXT NOT NULL DEFAULT '',
    updated TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS pt_subs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    title TEXT NOT NULL DEFAULT '',
    media_type TEXT NOT NULL DEFAULT 'tv',
    tmdb_id TEXT NOT NULL DEFAULT '',
    year TEXT NOT NULL DEFAULT '',
    season INTEGER NOT NULL DEFAULT 1,
    total_eps INTEGER NOT NULL DEFAULT 0,
    keywords TEXT NOT NULL DEFAULT '',
    target_res TEXT NOT NULL DEFAULT '',
    min_seeders INTEGER NOT NULL DEFAULT 0,
    site_ids TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1,
    state TEXT NOT NULL DEFAULT 'following',
    state_reason TEXT NOT NULL DEFAULT '',
    missing_eps_json TEXT NOT NULL DEFAULT '[]',
    owned_eps_json TEXT NOT NULL DEFAULT '[]',
    last_check TEXT NOT NULL DEFAULT '',
    search_backoff_streak INTEGER NOT NULL DEFAULT 0,
    next_search_at TEXT NOT NULL DEFAULT '',
    last_search_sig TEXT NOT NULL DEFAULT '',
    last_search_at TEXT NOT NULL DEFAULT '',
    tmdb_checked_at TEXT NOT NULL DEFAULT '',
    created TEXT NOT NULL DEFAULT '',
    updated TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS pt_downloads (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    sub_id INTEGER REFERENCES pt_subs(id) ON DELETE SET NULL,
    site_id INTEGER NOT NULL DEFAULT 0,
    torrent_id TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    episodes_json TEXT NOT NULL DEFAULT '[]',
    size_bytes INTEGER NOT NULL DEFAULT 0,
    free INTEGER NOT NULL DEFAULT 0,
    seeders INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    created TEXT NOT NULL DEFAULT '',
    updated TEXT NOT NULL DEFAULT '',
    UNIQUE(site_id, torrent_id)
);
CREATE INDEX IF NOT EXISTS idx_pt_subs_enabled ON pt_subs(enabled);
CREATE INDEX IF NOT EXISTS idx_pt_downloads_sub ON pt_downloads(sub_id);
CREATE TABLE IF NOT EXISTS pt_checkins (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    site_id INTEGER NOT NULL DEFAULT 0,
    date TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT '',
    bonus TEXT NOT NULL DEFAULT '',
    bonus_value REAL,
    streak_days INTEGER,
    message TEXT NOT NULL DEFAULT '',
    checked_at TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL DEFAULT 0,
    created TEXT NOT NULL DEFAULT '',
    updated TEXT NOT NULL DEFAULT '',
    UNIQUE(site_id, date)
);
CREATE INDEX IF NOT EXISTS idx_pt_checkins_site_date ON pt_checkins(site_id, date);
"""

SLOW_REQUESTS_SCHEMA = """
CREATE TABLE IF NOT EXISTS slow_requests (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    method TEXT,
    path TEXT,
    duration_ms REAL,
    status_code INTEGER,
    created TEXT
);
CREATE INDEX IF NOT EXISTS idx_slow_requests_created ON slow_requests(created);
CREATE INDEX IF NOT EXISTS idx_slow_requests_path ON slow_requests(path);
"""

_SCHEMA = """
CREATE TABLE IF NOT EXISTS settings (
    key     TEXT PRIMARY KEY,
    value   TEXT,
    updated TEXT
);

CREATE TABLE IF NOT EXISTS tasks (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    name             TEXT,
    watch_dir        TEXT,
    target_root      TEXT,
    strm_root        TEXT,
    category_rules   TEXT,
    enabled          INTEGER DEFAULT 0,
    use_ai           INTEGER DEFAULT 1,
    dry_run          INTEGER DEFAULT 1,
    delete_empty_dir INTEGER DEFAULT 1,
    interval_minutes INTEGER DEFAULT 5,
    last_trigger_at  TEXT,
    last_trigger_source TEXT,
    created          TEXT,
    updated          TEXT
);

CREATE TABLE IF NOT EXISTS history (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id          INTEGER,
    source_path      TEXT,
    file_name        TEXT,
    status           TEXT,
    recognition_json TEXT,
    tmdb_id          INTEGER,
    title            TEXT,
    season           INTEGER,
    episode          INTEGER,
    target_path      TEXT,
    strm_path        TEXT,
    used_ai          INTEGER DEFAULT 0,
    error            TEXT,
    created          TEXT
);

CREATE TABLE IF NOT EXISTS file_states (
    path         TEXT PRIMARY KEY,
    size         INTEGER,
    mtime        REAL,
    stable_count INTEGER DEFAULT 0,
    processed    INTEGER DEFAULT 0
);

-- STRM 同步子系统已退役：sync_tasks/sync_runs 仅留表（存量数据
-- 按保留期清理），不再有引擎/端点/CRUD。
CREATE TABLE IF NOT EXISTS sync_tasks (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    name             TEXT,
    media_dir        TEXT,
    strm_dir         TEXT,
    strm_exts        TEXT,
    metadata_exts    TEXT,
    exclude_words    TEXT,
    enabled          INTEGER DEFAULT 0,
    dry_run          INTEGER DEFAULT 1,
    remove_orphans   INTEGER DEFAULT 1,
    copy_metadata    INTEGER DEFAULT 1,
    interval_minutes INTEGER DEFAULT 0,
    last_run_at      TEXT,
    last_stats_json  TEXT,
    created          TEXT,
    updated          TEXT
);

CREATE TABLE IF NOT EXISTS sync_runs (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id     INTEGER,
    started_at  TEXT,
    finished_at TEXT,
    status      TEXT,
    stats_json  TEXT,
    error       TEXT
);

CREATE TABLE IF NOT EXISTS rapid_tasks (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    name             TEXT,
    source_dir       TEXT,
    target_cid       TEXT,
    target_path      TEXT,
    enabled          INTEGER DEFAULT 1,
    dry_run          INTEGER DEFAULT 1,
    delete_source    INTEGER DEFAULT 0,
    upload_fallback  INTEGER DEFAULT 1,
    interval_minutes INTEGER DEFAULT 60,
    last_run_at      TEXT,
    created_at       TEXT,
    updated_at       TEXT
);

CREATE TABLE IF NOT EXISTS rapid_runs (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id     INTEGER,
    started_at  TEXT,
    finished_at TEXT,
    status      TEXT,
    total       INTEGER DEFAULT 0,
    rapid_ok    INTEGER DEFAULT 0,
    uploaded    INTEGER DEFAULT 0,
    skipped     INTEGER DEFAULT 0,
    need_upload INTEGER DEFAULT 0,
    failed      INTEGER DEFAULT 0,
    message     TEXT
);

CREATE TABLE IF NOT EXISTS rapid_history (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id      INTEGER,
    task_id     INTEGER,
    file_name   TEXT,
    rel_path    TEXT,
    size        INTEGER,
    sha1        TEXT,
    preid       TEXT,
    status      TEXT,
    target_path TEXT,
    pickcode    TEXT,
    duration_ms INTEGER,
    error       TEXT,
    created_at  TEXT
);

CREATE TABLE IF NOT EXISTS rapid_states (
    task_id    INTEGER,
    rel_path   TEXT,
    size       INTEGER,
    mtime_ns   INTEGER,
    sha1       TEXT,
    preid      TEXT,
    status     TEXT,
    updated_at TEXT,
    PRIMARY KEY (task_id, rel_path)
);

CREATE TABLE IF NOT EXISTS clean_tasks (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    name             TEXT,
    root_cid         TEXT,
    root_path        TEXT,
    clean_recycle    INTEGER DEFAULT 1,
    clean_empty_dirs INTEGER DEFAULT 1,
    enabled          INTEGER DEFAULT 0,
    daily_time       TEXT DEFAULT '04:00',
    max_delete       INTEGER DEFAULT 200,
    last_run_date    TEXT,
    created_at       TEXT,
    updated_at       TEXT
);

CREATE TABLE IF NOT EXISTS clean_runs (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id             INTEGER,
    started_at          TEXT,
    finished_at         TEXT,
    status              TEXT,
    dry_run             INTEGER DEFAULT 0,
    recycle_count       INTEGER DEFAULT 0,
    recycle_cleaned     INTEGER DEFAULT 0,
    empty_dirs_found    INTEGER DEFAULT 0,
    empty_dirs_deleted  INTEGER DEFAULT 0,
    message             TEXT
);

-- 播放子系统：播放记录与直链缓存（旧表名 redia_* 已于 2026-12-11 改名迁移）
CREATE TABLE IF NOT EXISTS play_records (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    server_id    INTEGER,
    item_id      TEXT,
    item_name    TEXT,
    user_name    TEXT,
    client       TEXT,
    result       TEXT,
    drive        TEXT,
    cloud_path   TEXT,
    duration_ms  INTEGER,
    error        TEXT,
    prefetch_hit INTEGER DEFAULT 0,
    cache_hit    INTEGER DEFAULT 0,
    created      TEXT
);

CREATE TABLE IF NOT EXISTS url_cache (
    cache_key   TEXT PRIMARY KEY,
    drive       TEXT,
    cloud_path  TEXT,
    url         TEXT,
    ua          TEXT,
    created     TEXT,
    expires_at  REAL
);

-- 光鸭 path -> file_id 持久缓存（A2 优化）：含中间目录前缀，
-- 冷起播（重启/内存缓存失效）免逐段 list_dir 解析（原 2.5-4.6s），
-- 全路径命中只剩一次取链；同目录下一集靠父目录前缀命中只列一层。
CREATE TABLE IF NOT EXISTS guangya_path_cache (
    path       TEXT PRIMARY KEY,
    file_id    TEXT NOT NULL,
    name       TEXT NOT NULL DEFAULT '',
    size       INTEGER NOT NULL DEFAULT 0,
    is_dir     INTEGER NOT NULL DEFAULT 0,
    updated_at REAL NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_guangya_path_updated
    ON guangya_path_cache(updated_at);

CREATE INDEX IF NOT EXISTS idx_play_records_result ON play_records(result);

CREATE INDEX IF NOT EXISTS idx_history_created ON history(created);
CREATE INDEX IF NOT EXISTS idx_tasks_enabled ON tasks(enabled);

-- Tesee 融入：订阅追更相关表（字段与 Tesee 原表对齐，便于迁移脚本逐行搬运）
CREATE TABLE IF NOT EXISTS tesee_sub_rules (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    name          TEXT NOT NULL,
    sort          INTEGER NOT NULL DEFAULT 0,
    enabled       INTEGER NOT NULL DEFAULT 1,
    media_type    TEXT NOT NULL DEFAULT '',
    include_words TEXT NOT NULL DEFAULT '',
    exclude_words TEXT NOT NULL DEFAULT '',
    resolution    TEXT NOT NULL DEFAULT '',
    uploader      TEXT NOT NULL DEFAULT '',
    sources       TEXT NOT NULL DEFAULT '',
    min_size      TEXT NOT NULL DEFAULT '',
    max_size      TEXT NOT NULL DEFAULT '',
    max_points    INTEGER NOT NULL DEFAULT 0,
    free_only     INTEGER NOT NULL DEFAULT 0,
    pans          TEXT NOT NULL DEFAULT 'guangya',
    min_eps       INTEGER NOT NULL DEFAULT 0,
    auto_unlock   INTEGER NOT NULL DEFAULT 1,
    auto_transfer INTEGER NOT NULL DEFAULT 1,
    wait_upgrade  INTEGER NOT NULL DEFAULT 0,
    target_res    TEXT NOT NULL DEFAULT '',
    ep_min        INTEGER NOT NULL DEFAULT 0,
    ep_max        INTEGER NOT NULL DEFAULT 0,
    min_resolution TEXT NOT NULL DEFAULT '',
    subtitle_req  TEXT NOT NULL DEFAULT '',
    max_points_per_ep INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS tesee_subs (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    media_type   TEXT NOT NULL DEFAULT 'tv',
    tmdb_id      TEXT NOT NULL DEFAULT '',
    title        TEXT NOT NULL,
    year         TEXT NOT NULL DEFAULT '',
    poster_path  TEXT NOT NULL DEFAULT '',
    enabled      INTEGER NOT NULL DEFAULT 1,
    rule_id      INTEGER REFERENCES tesee_sub_rules(id) ON DELETE SET NULL,
    pan_pref     TEXT NOT NULL DEFAULT 'guangya',
    wait_upgrade INTEGER NOT NULL DEFAULT 0,
    target_res   TEXT NOT NULL DEFAULT '',
    state        TEXT NOT NULL DEFAULT 'following',
    state_reason TEXT NOT NULL DEFAULT '',
    last_check   TEXT NOT NULL DEFAULT '',
    created      TEXT NOT NULL DEFAULT '',
    owned_eps_count INTEGER NOT NULL DEFAULT 0,
    owned_eps_json TEXT NOT NULL DEFAULT '[]',
    candidate_max_ep INTEGER NOT NULL DEFAULT 0,
    missing_eps_json TEXT NOT NULL DEFAULT '[]',
    completed    INTEGER NOT NULL DEFAULT 0,
    completed_at TEXT NOT NULL DEFAULT '',
    total_eps    INTEGER NOT NULL DEFAULT 0,
    tmdb_status  TEXT NOT NULL DEFAULT '',
    season       INTEGER NOT NULL DEFAULT 1,
    emby_item_id TEXT NOT NULL DEFAULT '',
    search_backoff_streak INTEGER NOT NULL DEFAULT 0,
    next_search_at TEXT NOT NULL DEFAULT '',
    last_search_sig TEXT NOT NULL DEFAULT '',
    last_search_at TEXT NOT NULL DEFAULT '',
    tmdb_checked_at TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS tesee_sub_seen (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    sub_id        INTEGER NOT NULL REFERENCES tesee_subs(id) ON DELETE CASCADE,
    source        TEXT NOT NULL DEFAULT '',
    slug          TEXT NOT NULL DEFAULT '',
    episode_range TEXT NOT NULL DEFAULT '',
    res           TEXT NOT NULL DEFAULT '',
    size_text     TEXT NOT NULL DEFAULT '',
    link_hash     TEXT NOT NULL DEFAULT '',
    ts            TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS tesee_unlock_log (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    ts            TEXT NOT NULL DEFAULT '',
    source        TEXT NOT NULL DEFAULT '',
    sub_id        INTEGER REFERENCES tesee_subs(id) ON DELETE SET NULL,
    title         TEXT NOT NULL DEFAULT '',
    slug          TEXT NOT NULL DEFAULT '',
    pan_type      TEXT NOT NULL DEFAULT '',
    points_before INTEGER,
    points_after  INTEGER,
    link          TEXT NOT NULL DEFAULT '',
    episode_range TEXT NOT NULL DEFAULT '',
    size_text     TEXT NOT NULL DEFAULT '',
    res           TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL DEFAULT '',
    error         TEXT NOT NULL DEFAULT '',
    hidden        INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS tesee_transfers (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    ts         TEXT NOT NULL DEFAULT '',
    unlock_id  INTEGER REFERENCES tesee_unlock_log(id) ON DELETE SET NULL,
    pan        TEXT NOT NULL DEFAULT '',
    share_url  TEXT NOT NULL DEFAULT '',
    target_dir TEXT NOT NULL DEFAULT '',
    status     TEXT NOT NULL DEFAULT '',
    error      TEXT NOT NULL DEFAULT '',
    detail     TEXT NOT NULL DEFAULT '',
    retry_count INTEGER NOT NULL DEFAULT 0,
    next_retry_at TEXT NOT NULL DEFAULT '',
    hidden      INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS tesee_candidates (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    sub_id        INTEGER NOT NULL REFERENCES tesee_subs(id) ON DELETE CASCADE,
    source        TEXT NOT NULL DEFAULT '',
    slug          TEXT NOT NULL DEFAULT '',
    resource_id   TEXT NOT NULL DEFAULT '',
    ticket        TEXT NOT NULL DEFAULT '',
    tmdb_id       TEXT NOT NULL DEFAULT '',
    title         TEXT NOT NULL DEFAULT '',
    episode_range TEXT NOT NULL DEFAULT '',
    episodes_json TEXT NOT NULL DEFAULT '[]',
    season        INTEGER NOT NULL DEFAULT 1,
    res           TEXT NOT NULL DEFAULT '',
    size_text     TEXT NOT NULL DEFAULT '',
    size_bytes    INTEGER NOT NULL DEFAULT 0,
    points        INTEGER NOT NULL DEFAULT 0,
    pan_type      TEXT NOT NULL DEFAULT '',
    needs_unlock  INTEGER NOT NULL DEFAULT 0,
    link          TEXT NOT NULL DEFAULT '',
    access_code   TEXT NOT NULL DEFAULT '',
    link_hash     TEXT NOT NULL DEFAULT '',
    score         REAL NOT NULL DEFAULT 0,
    rule_id       INTEGER,
    rule_matched  INTEGER NOT NULL DEFAULT 0,
    rule_explanation TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL DEFAULT 'pending',
    unlock_id     INTEGER REFERENCES tesee_unlock_log(id) ON DELETE SET NULL,
    first_seen    TEXT NOT NULL DEFAULT '',
    last_seen     TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS tesee_checkin_log (
    id      INTEGER PRIMARY KEY AUTOINCREMENT,
    site    TEXT NOT NULL,
    day     TEXT NOT NULL DEFAULT '',
    ts      TEXT NOT NULL DEFAULT '',
    ok      INTEGER NOT NULL DEFAULT 0,
    points  INTEGER NOT NULL DEFAULT 0,
    message TEXT NOT NULL DEFAULT '',
    total   INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS tesee_radar_state (
    channel TEXT PRIMARY KEY,
    last_id INTEGER NOT NULL DEFAULT 0,
    updated TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS tesee_tg_state (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS tesee_tasks (
    name     TEXT PRIMARY KEY,
    last_run TEXT NOT NULL DEFAULT '',
    next_run TEXT NOT NULL DEFAULT '',
    ok       INTEGER NOT NULL DEFAULT 1,
    message  TEXT NOT NULL DEFAULT ''
);

""" + STAGING_SCHEMA + """
CREATE TABLE IF NOT EXISTS tesee_app_logs (
    id      INTEGER PRIMARY KEY AUTOINCREMENT,
    ts      TEXT NOT NULL DEFAULT '',
    level   TEXT NOT NULL DEFAULT 'INFO',
    source  TEXT NOT NULL DEFAULT '',
    message TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_tesee_subs_enabled ON tesee_subs(enabled);
CREATE INDEX IF NOT EXISTS idx_tesee_sub_seen_sub ON tesee_sub_seen(sub_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_tesee_sub_seen_hash
    ON tesee_sub_seen(sub_id, link_hash) WHERE link_hash <> '';
CREATE INDEX IF NOT EXISTS idx_tesee_unlock_ts ON tesee_unlock_log(ts);
CREATE INDEX IF NOT EXISTS idx_tesee_transfers_ts ON tesee_transfers(ts);
CREATE INDEX IF NOT EXISTS idx_tesee_candidates_sub ON tesee_candidates(sub_id, status);
CREATE UNIQUE INDEX IF NOT EXISTS idx_tesee_candidates_slug
    ON tesee_candidates(sub_id, source, slug) WHERE slug <> '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_tesee_candidates_hash
    ON tesee_candidates(sub_id, link_hash) WHERE link_hash <> '';
CREATE INDEX IF NOT EXISTS idx_tesee_candidates_first_seen ON tesee_candidates(first_seen);
CREATE INDEX IF NOT EXISTS idx_tesee_checkin_site_day ON tesee_checkin_log(site, day);
CREATE INDEX IF NOT EXISTS idx_tesee_app_logs_ts ON tesee_app_logs(ts);
CREATE INDEX IF NOT EXISTS idx_rapid_tasks_enabled ON rapid_tasks(enabled);
CREATE INDEX IF NOT EXISTS idx_rapid_runs_status ON rapid_runs(status);
CREATE INDEX IF NOT EXISTS idx_rapid_history_created ON rapid_history(created_at);
CREATE INDEX IF NOT EXISTS idx_rapid_history_sha1 ON rapid_history(sha1);
CREATE INDEX IF NOT EXISTS idx_clean_tasks_enabled ON clean_tasks(enabled);
CREATE INDEX IF NOT EXISTS idx_clean_runs_task ON clean_runs(task_id);
CREATE INDEX IF NOT EXISTS idx_clean_runs_status ON clean_runs(status);

-- 下载整理工具 同类功能（app/mp）：缺集扫描缓存 / 字幕 / 下载归档日志 / 助手
""" + MP_SCHEMA + """
""" + PT_SCHEMA + """

-- 常用查询列补索引（2026-12-08 复核）：全部 IF NOT EXISTS 幂等，
-- 已有库在下次 init 时自动补齐，不改表结构与业务语义。
-- history：按任务+时间、按状态+时间（状态接口近 24h 失败计数、助手按状态查）
CREATE INDEX IF NOT EXISTS idx_history_task_created ON history(task_id, created);
CREATE INDEX IF NOT EXISTS idx_history_status_created ON history(status, created);
-- play_records：按条目查播放、按时间段分组计数（play_counts）
CREATE INDEX IF NOT EXISTS idx_play_records_item_created ON play_records(item_id, created);
CREATE INDEX IF NOT EXISTS idx_play_records_created_result ON play_records(created, result);
-- url_cache：过期清理与按过期时间列出
CREATE INDEX IF NOT EXISTS idx_url_cache_expires ON url_cache(expires_at);
-- tesee_unlock_log：按状态+时间统计（简报/统计）、按 slug+状态+订阅去重核对
CREATE INDEX IF NOT EXISTS idx_tesee_unlock_status_ts ON tesee_unlock_log(status, ts);
CREATE INDEX IF NOT EXISTS idx_tesee_unlock_slug_status ON tesee_unlock_log(slug, status, sub_id);
-- tesee_transfers：按状态+时间统计、到期重试队列（status+next_retry_at）、
-- 按解锁记录关联、按分享链接+网盘幂等核对
CREATE INDEX IF NOT EXISTS idx_tesee_transfers_status_ts ON tesee_transfers(status, ts);
CREATE INDEX IF NOT EXISTS idx_tesee_transfers_retry ON tesee_transfers(status, next_retry_at);
CREATE INDEX IF NOT EXISTS idx_tesee_transfers_unlock ON tesee_transfers(unlock_id);
CREATE INDEX IF NOT EXISTS idx_tesee_transfers_share ON tesee_transfers(share_url, pan, status);
-- tesee_candidates：按状态计数/筛选（待处理候选）
CREATE INDEX IF NOT EXISTS idx_tesee_candidates_status ON tesee_candidates(status);
-- tesee_subs：按状态计数（following/done）、按 tmdb_id 去重查找
CREATE INDEX IF NOT EXISTS idx_tesee_subs_state ON tesee_subs(state);
CREATE INDEX IF NOT EXISTS idx_tesee_subs_tmdb ON tesee_subs(tmdb_id, media_type);
-- tesee_checkin_log：积分最近已知值（site+ok 取最新）
CREATE INDEX IF NOT EXISTS idx_tesee_checkin_site_ok ON tesee_checkin_log(site, ok);
-- tesee_app_logs：按级别+时间筛选日志页
CREATE INDEX IF NOT EXISTS idx_tesee_app_logs_level_ts ON tesee_app_logs(level, ts);
-- rapid_runs：按任务查运行中记录（task_id+status）
CREATE INDEX IF NOT EXISTS idx_rapid_runs_task_status ON rapid_runs(task_id, status);
-- rapid_history：按任务+状态筛选、按状态+日期统计
CREATE INDEX IF NOT EXISTS idx_rapid_history_task_status ON rapid_history(task_id, status);
CREATE INDEX IF NOT EXISTS idx_rapid_history_status_created ON rapid_history(status, created_at);
-- rapid_states：待上传计数（status='need_upload'）
CREATE INDEX IF NOT EXISTS idx_rapid_states_status ON rapid_states(status);
-- mp_discover_cache：按过期时间判新鲜度/清理、按来源+类型+榜单列出
CREATE INDEX IF NOT EXISTS idx_mp_discover_expires ON mp_discover_cache(expires_at);
CREATE INDEX IF NOT EXISTS idx_mp_discover_source_board ON mp_discover_cache(source, media_type, board);
-- mp_subtitle_missing：按剧名/季集排序列出缺字幕
CREATE INDEX IF NOT EXISTS idx_mp_subtitle_missing_series ON mp_subtitle_missing(series_title, season, episode);
-- mp_download_archive_log：按状态+时间查归档结果
CREATE INDEX IF NOT EXISTS idx_mp_download_status_created ON mp_download_archive_log(status, created);
-- history：按状态查最近记录（助手 history 查询 status + ORDER BY id DESC），
-- (status, id) 使过滤与排序同走索引，免 TEMP B-TREE（2026-12-08 EXPLAIN 抽查）
CREATE INDEX IF NOT EXISTS idx_history_status_id ON history(status, id);

-- TMDB 搜索结果缓存（归档识别链路）：键=媒体类型|规范化标题|年份，
-- payload 为 TMDBMatch 列表 JSON；negative=1 表示「成功但无结果」的
-- 短 TTL 负缓存；网络/HTTP 失败不落库。expires_at/created_at 为 epoch 秒。
CREATE TABLE IF NOT EXISTS tmdb_search_cache (
    cache_key    TEXT PRIMARY KEY,
    media_type   TEXT NOT NULL DEFAULT '',
    query_norm   TEXT NOT NULL DEFAULT '',
    year         INTEGER,
    payload_json TEXT NOT NULL DEFAULT '[]',
    negative     INTEGER NOT NULL DEFAULT 0,
    expires_at   REAL NOT NULL DEFAULT 0,
    created_at   REAL NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_tmdb_search_cache_expires ON tmdb_search_cache(expires_at);

-- 设置中心第二轮：变更审计与导入快照（审计不记敏感值；快照存 settings 原始行，
-- 敏感行保持 enc: 密文形态，与 settings 表同等保护）
CREATE TABLE IF NOT EXISTS settings_audit (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    ts          TEXT NOT NULL DEFAULT '',
    key         TEXT NOT NULL DEFAULT '',
    source      TEXT NOT NULL DEFAULT '',
    sensitive   INTEGER NOT NULL DEFAULT 0,
    old_summary TEXT NOT NULL DEFAULT '',
    new_summary TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS settings_snapshots (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    ts           TEXT NOT NULL DEFAULT '',
    source       TEXT NOT NULL DEFAULT '',
    payload_json TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_settings_audit_ts ON settings_audit(ts);
CREATE INDEX IF NOT EXISTS idx_settings_audit_key ON settings_audit(key, ts);
CREATE INDEX IF NOT EXISTS idx_settings_snapshots_ts ON settings_snapshots(ts);

-- 后端优化：慢请求观测 / 登录限流 / 服务端会话（app.perf / app.security）
""" + SLOW_REQUESTS_SCHEMA + """
CREATE TABLE IF NOT EXISTS login_attempts (
    ip TEXT PRIMARY KEY,
    fail_count INTEGER NOT NULL DEFAULT 0,
    locked_until REAL NOT NULL DEFAULT 0,
    last_attempt_at TEXT,
    updated_at TEXT
);
CREATE TABLE IF NOT EXISTS sessions (
    id TEXT PRIMARY KEY,
    username TEXT,
    created_at TEXT,
    ip TEXT,
    ua TEXT,
    last_seen TEXT
);
CREATE INDEX IF NOT EXISTS idx_sessions_username ON sessions(username);

-- 媒体服务端（Emby 协议兼容，app.mediaserver）：媒体库 / 条目 / 用户 /
-- 令牌 / 播放状态 / 外挂字幕。ms_items.path 为库内唯一键（文件或目录路径，
-- 剧集/季为目录路径）；parent_id 构成 series->season->episode 层级，
-- 顶层条目 parent_id 为 NULL。genres_json 为 JSON 数组字符串。
CREATE TABLE IF NOT EXISTS ms_libraries (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    name       TEXT NOT NULL DEFAULT '',
    path       TEXT NOT NULL DEFAULT '',
    root_paths TEXT NOT NULL DEFAULT '[]',
    lib_type   TEXT NOT NULL DEFAULT 'mixed',
    image_policy_json TEXT NOT NULL DEFAULT '{}',
    scan_schedule TEXT NOT NULL DEFAULT '',
    watch_enabled INTEGER NOT NULL DEFAULT 0,
    scan_next_at TEXT NOT NULL DEFAULT '',
    scan_last_at TEXT NOT NULL DEFAULT '',
    created_at TEXT,
    updated_at TEXT
);
CREATE TABLE IF NOT EXISTS ms_items (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    library_id          INTEGER,
    parent_id           INTEGER,
    type                TEXT NOT NULL DEFAULT 'movie',
    name                TEXT NOT NULL DEFAULT '',
    sort_name           TEXT NOT NULL DEFAULT '',
    year                INTEGER,
    tmdb_id             INTEGER,
    overview            TEXT NOT NULL DEFAULT '',
    poster_path         TEXT NOT NULL DEFAULT '',
    backdrop_path       TEXT NOT NULL DEFAULT '',
    logo_path           TEXT NOT NULL DEFAULT '',
    thumb_path          TEXT NOT NULL DEFAULT '',
    path                TEXT NOT NULL DEFAULT '',
    source_path         TEXT NOT NULL DEFAULT '',
    season_no           INTEGER,
    episode_no          INTEGER,
    runtime_ticks       INTEGER NOT NULL DEFAULT 0,
    added_at            TEXT,
    updated_at          TEXT,
    genres_json         TEXT NOT NULL DEFAULT '[]',
    community_rating    REAL,
    official_rating     TEXT NOT NULL DEFAULT '',
    intro_start_ticks   INTEGER,
    intro_end_ticks     INTEGER,
    credits_start_ticks INTEGER,
    runtime_probed_at   TEXT,
    emby_id             TEXT NOT NULL DEFAULT '',
    cloud_file_id       TEXT NOT NULL DEFAULT '',
    file_size           INTEGER,
    file_mtime          REAL,
    missing_rounds      INTEGER NOT NULL DEFAULT 0,
    people_fetched_at   TEXT,
    match_confidence    REAL,
    locked_fields_json  TEXT NOT NULL DEFAULT '[]',
    manual_group_key    TEXT NOT NULL DEFAULT '',
    primary_version     INTEGER NOT NULL DEFAULT 0,
    match_confirmed     INTEGER NOT NULL DEFAULT 0,
    collection_tmdb_id  INTEGER,
    collection_name     TEXT NOT NULL DEFAULT '',
    keywords_json       TEXT NOT NULL DEFAULT '[]',
    custom_tags_json    TEXT NOT NULL DEFAULT '[]',
    vote_count          INTEGER,
    metadata_backfilled_at TEXT,
    person_birthday     TEXT NOT NULL DEFAULT '',
    person_deathday     TEXT NOT NULL DEFAULT '',
    person_place_of_birth TEXT NOT NULL DEFAULT '',
    person_department   TEXT NOT NULL DEFAULT '',
    person_meta_fetched_at TEXT
);
-- 演职员：人物条目复用 ms_items（type='person'，library_id 为 NULL，
-- tmdb_id 为 TMDB 人物 id，poster_path 为本地头像缓存相对路径）；
-- 本表为作品<->人物链接（kind 为 Emby 风格 Actor/Director/Writer/
-- Creator/Producer，role 为角色名/职务说明）。
CREATE TABLE IF NOT EXISTS ms_item_people (
    item_id    INTEGER NOT NULL,
    person_id  INTEGER NOT NULL,
    role       TEXT NOT NULL DEFAULT '',
    kind       TEXT NOT NULL DEFAULT 'Actor',
    sort_order INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (item_id, person_id, kind, role)
);
CREATE INDEX IF NOT EXISTS idx_ms_item_people_item
    ON ms_item_people(item_id, sort_order);
CREATE INDEX IF NOT EXISTS idx_ms_item_people_person
    ON ms_item_people(person_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_ms_items_lib_path ON ms_items(library_id, path);
-- 冗余索引已退役（旧库由 _migrate_ms_columns DROP）：parent /
-- library_type / type 分别是 parent_type_ep / lib_type_sort /
-- type_added_id 的前缀；type_added 被 type_added_id 反向扫描覆盖；
-- sort 为 BINARY 排序，全部查询 ORDER BY sort_name COLLATE NOCASE
-- 用不上（EXPLAIN 仍走 TEMP B-TREE）。
CREATE INDEX IF NOT EXISTS idx_ms_items_tmdb ON ms_items(tmdb_id, type);
CREATE INDEX IF NOT EXISTS idx_ms_items_added ON ms_items(added_at);
CREATE INDEX IF NOT EXISTS idx_ms_items_emby ON ms_items(emby_id);
CREATE INDEX IF NOT EXISTS idx_ms_items_lib_parent_sort
    ON ms_items(library_id, parent_id, sort_name);
CREATE INDEX IF NOT EXISTS idx_ms_items_type_added_id ON ms_items(type, added_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_ms_items_lib_type_sort
    ON ms_items(library_id, type, sort_name);
CREATE INDEX IF NOT EXISTS idx_ms_items_parent_type_ep
    ON ms_items(parent_id, type, season_no, episode_no);
CREATE INDEX IF NOT EXISTS idx_ms_items_people_fetch
    ON ms_items(type, tmdb_id, people_fetched_at);
CREATE TABLE IF NOT EXISTS ms_users (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    name          TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL DEFAULT '',
    is_admin      INTEGER NOT NULL DEFAULT 0,
    created_at    TEXT,
    updated_at    TEXT
);
CREATE TABLE IF NOT EXISTS ms_tokens (
    token_hash TEXT PRIMARY KEY,
    user_id    INTEGER NOT NULL,
    created_at TEXT,
    last_seen  TEXT
);
CREATE INDEX IF NOT EXISTS idx_ms_tokens_user ON ms_tokens(user_id);
CREATE INDEX IF NOT EXISTS idx_ms_tokens_user_seen
    ON ms_tokens(user_id, last_seen);
CREATE TABLE IF NOT EXISTS ms_playstate (
    user_id        INTEGER NOT NULL,
    item_id        INTEGER NOT NULL,
    position_ticks INTEGER NOT NULL DEFAULT 0,
    play_count     INTEGER NOT NULL DEFAULT 0,
    played         INTEGER NOT NULL DEFAULT 0,
    favorite       INTEGER NOT NULL DEFAULT 0,
    last_played_at TEXT,
    PRIMARY KEY (user_id, item_id)
);
CREATE INDEX IF NOT EXISTS idx_ms_playstate_item ON ms_playstate(item_id);
CREATE INDEX IF NOT EXISTS idx_ms_playstate_user_played ON ms_playstate(user_id, played);
CREATE INDEX IF NOT EXISTS idx_ms_playstate_last_played
    ON ms_playstate(last_played_at);
CREATE TABLE IF NOT EXISTS ms_subtitles (
    id       INTEGER PRIMARY KEY AUTOINCREMENT,
    item_id  INTEGER NOT NULL,
    path     TEXT NOT NULL DEFAULT '',
    language TEXT NOT NULL DEFAULT '',
    codec    TEXT NOT NULL DEFAULT '',
    index_no INTEGER NOT NULL DEFAULT 0,
    UNIQUE (item_id, path)
);
CREATE INDEX IF NOT EXISTS idx_ms_subtitles_item ON ms_subtitles(item_id);
-- 真实媒体流（Emby MediaStreams2 导入或 ffprobe 探测）：streams_json 为
-- Emby DTO 风格流数组；source=emby/ffprobe/probe_failed（失败标记，
-- streams_json 为 []，probed_at 供 7 天重试间隔判定）。
CREATE TABLE IF NOT EXISTS ms_media_streams (
    item_id      INTEGER PRIMARY KEY,
    streams_json TEXT NOT NULL DEFAULT '[]',
    size_bytes   INTEGER,
    container    TEXT NOT NULL DEFAULT '',
    bitrate      INTEGER,
    probed_at    TEXT,
    source       TEXT NOT NULL DEFAULT '',
    updated_at   TEXT
);
CREATE INDEX IF NOT EXISTS idx_ms_media_streams_probed
    ON ms_media_streams(probed_at);
CREATE TABLE IF NOT EXISTS ms_api_keys (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    name         TEXT NOT NULL DEFAULT '',
    key_hash     TEXT NOT NULL UNIQUE,
    created_at   TEXT,
    last_used_at TEXT,
    revoked      INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_ms_api_keys_hash ON ms_api_keys(key_hash);
"""

_TASK_FIELDS = (
    "name",
    "watch_dir",
    "target_root",
    "strm_root",
    "category_rules",
    "enabled",
    "use_ai",
    "dry_run",
    "delete_empty_dir",
    "interval_minutes",
)

_HISTORY_FIELDS = (
    "task_id",
    "source_path",
    "file_name",
    "status",
    "recognition_json",
    "tmdb_id",
    "title",
    "season",
    "episode",
    "target_path",
    "strm_path",
    "used_ai",
    "error",
    "created",
)


_RAPID_TASK_FIELDS = (
    "name",
    "source_dir",
    "target_cid",
    "target_path",
    "enabled",
    "dry_run",
    "delete_source",
    "upload_fallback",
    "interval_minutes",
    "last_run_at",
)

_RAPID_TASK_FLAG_FIELDS = ("enabled", "dry_run", "delete_source", "upload_fallback")

_RAPID_RUN_FIELDS = (
    "task_id",
    "started_at",
    "finished_at",
    "status",
    "total",
    "rapid_ok",
    "uploaded",
    "skipped",
    "need_upload",
    "failed",
    "message",
)

_RAPID_RUN_INT_FIELDS = ("total", "rapid_ok", "uploaded", "skipped", "need_upload", "failed")

_RAPID_HISTORY_FIELDS = (
    "run_id",
    "task_id",
    "file_name",
    "rel_path",
    "size",
    "sha1",
    "preid",
    "status",
    "target_path",
    "pickcode",
    "duration_ms",
    "error",
    "created_at",
)

_CLEAN_TASK_FIELDS = (
    "name",
    "root_cid",
    "root_path",
    "clean_recycle",
    "clean_empty_dirs",
    "enabled",
    "daily_time",
    "max_delete",
    "last_run_date",
)

_CLEAN_TASK_FLAG_FIELDS = ("clean_recycle", "clean_empty_dirs", "enabled")

_CLEAN_RUN_FIELDS = (
    "task_id",
    "started_at",
    "finished_at",
    "status",
    "dry_run",
    "recycle_count",
    "recycle_cleaned",
    "empty_dirs_found",
    "empty_dirs_deleted",
    "message",
)

_CLEAN_RUN_INT_FIELDS = (
    "recycle_count",
    "recycle_cleaned",
    "empty_dirs_found",
    "empty_dirs_deleted",
)

PLAY_RESULTS = ("redirect", "proxy", "failed", "error")

_PLAY_RECORD_FIELDS = (
    "server_id",
    "item_id",
    "item_name",
    "user_name",
    "client",
    "result",
    "drive",
    "cloud_path",
    "duration_ms",
    "error",
    "prefetch_hit",
    "cache_hit",
)



_PINYIN_TIER_FN: Any = None


def _pinyin_tier_fn() -> Any:
    """拼音首字母匹配函数（懒加载单例，避免逐条目 import 开销）。"""
    global _PINYIN_TIER_FN
    if _PINYIN_TIER_FN is None:
        from .mediaserver.pinyin_data import initials_match_tier

        _PINYIN_TIER_FN = initials_match_tier
    return _PINYIN_TIER_FN


def now_iso() -> str:
    """当前 UTC 时间的 ISO 字符串（秒精度），全库统一时间格式。"""
    return datetime.now(timezone.utc).isoformat(timespec="seconds")


def today_str() -> str:
    """今天的日期字符串 ``YYYY-MM-DD``（UTC；与 UTC ts 的 substr 统计对齐用）。"""
    return datetime.now(timezone.utc).date().isoformat()


def local_today_str(now: datetime | None = None) -> str:
    """本地日期字符串 ``YYYY-MM-DD``（服务器时区，部署为 Asia/Shanghai）。

    签到「当日」口径：调度按本地时刻运行（如 06:30）、站点按本地日界
    重置、签到页按本地日期展示，故签到去重必须用本地日期。用 UTC
    日期会在本地 00:00–08:00 窗口把昨日成功误判为今日已签，导致
    当日漏签（2026-12-12 实测：06:30 运行被昨日 UTC 成功挡下）。
    """
    current = now or datetime.now().astimezone()
    return current.astimezone().date().isoformat()


def _to_int_flag(value: Any) -> int:
    if isinstance(value, bool):
        return 1 if value else 0
    if isinstance(value, (int, float)):
        return 1 if value else 0
    if isinstance(value, str):
        return 1 if value.strip().lower() in {"1", "true", "yes", "on", "y"} else 0
    return 1 if value else 0


def _normalize_task_data(data: dict[str, Any]) -> dict[str, Any]:
    out: dict[str, Any] = {}
    for key in _TASK_FIELDS:
        if key not in data or data[key] is None and key not in ("category_rules",):
            # category_rules 允许显式 None（表示用默认规则，存 NULL）
            if key not in data:
                continue
        value = data.get(key)
        if key == "category_rules":
            if isinstance(value, (list, dict)):
                out[key] = json.dumps(value, ensure_ascii=False)
            elif value is None:
                out[key] = None
            else:
                out[key] = str(value)
        elif key in ("enabled", "use_ai", "dry_run", "delete_empty_dir"):
            if value is None:
                continue
            out[key] = _to_int_flag(value)
        elif key == "interval_minutes":
            if value is None or value == "":
                continue
            try:
                out[key] = max(0, min(int(float(value)), 1440))
            except (TypeError, ValueError):
                continue
        else:
            out[key] = "" if value is None else str(value)
    return out


def _normalize_history_data(data: dict[str, Any]) -> dict[str, Any]:
    out: dict[str, Any] = {}
    for key in _HISTORY_FIELDS:
        if key not in data:
            continue
        value = data[key]
        if key == "recognition_json":
            if isinstance(value, (dict, list)):
                out[key] = json.dumps(value, ensure_ascii=False, default=str)
            elif value is None:
                out[key] = None
            else:
                out[key] = str(value)
        elif key in ("task_id", "tmdb_id", "season", "episode"):
            out[key] = None if value is None or value == "" else int(value)
        elif key == "used_ai":
            out[key] = _to_int_flag(value)
        elif key == "status":
            out[key] = str(value) if value else "failed"
        else:
            out[key] = None if value is None else str(value)
    out.setdefault("status", "failed")
    out.setdefault("created", now_iso())
    if not out.get("created"):
        out["created"] = now_iso()
    return out


def _to_int_value(value: Any, default: int = 0, min_value: int | None = None) -> int:
    if value is None or value == "":
        result = default
    elif isinstance(value, bool):
        result = int(value)
    elif isinstance(value, int):
        result = value  # 直接保留，避免 mtime_ns 等大整数经 float 丢精度
    else:
        try:
            result = int(value)
        except (TypeError, ValueError):
            try:
                result = int(float(value))
            except (TypeError, ValueError):
                result = default
    if min_value is not None:
        result = max(min_value, result)
    return result


def _normalize_rapid_task_data(data: dict[str, Any]) -> dict[str, Any]:
    out: dict[str, Any] = {}
    for key in _RAPID_TASK_FIELDS:
        if key not in data:
            continue
        value = data[key]
        if key in _RAPID_TASK_FLAG_FIELDS:
            if value is None:
                continue
            out[key] = _to_int_flag(value)
        elif key == "interval_minutes":
            out[key] = _to_int_value(value, default=0, min_value=0)
        elif key == "last_run_at":
            out[key] = None if value is None else str(value)
        else:
            out[key] = "" if value is None else str(value)
    return out


def _normalize_rapid_run_data(data: dict[str, Any]) -> dict[str, Any]:
    out: dict[str, Any] = {}
    for key in _RAPID_RUN_FIELDS:
        if key not in data:
            continue
        value = data[key]
        if key == "task_id":
            out[key] = None if value is None or value == "" else int(value)
        elif key in _RAPID_RUN_INT_FIELDS:
            out[key] = _to_int_value(value, default=0, min_value=0)
        elif key == "status":
            out[key] = str(value) if value else "running"
        else:
            out[key] = None if value is None else str(value)
    return out


def _normalize_rapid_history_data(data: dict[str, Any]) -> dict[str, Any]:
    out: dict[str, Any] = {}
    for key in _RAPID_HISTORY_FIELDS:
        if key not in data:
            continue
        value = data[key]
        if key in ("run_id", "task_id"):
            out[key] = None if value is None or value == "" else int(value)
        elif key in ("size", "duration_ms"):
            out[key] = _to_int_value(value, default=0, min_value=0)
        elif key == "status":
            out[key] = str(value) if value else "failed"
        else:
            out[key] = None if value is None else str(value)
    out.setdefault("status", "failed")
    out.setdefault("created_at", now_iso())
    if not out.get("created_at"):
        out["created_at"] = now_iso()
    return out


def _normalize_clean_task_data(data: dict[str, Any]) -> dict[str, Any]:
    out: dict[str, Any] = {}
    for key in _CLEAN_TASK_FIELDS:
        if key not in data:
            continue
        value = data[key]
        if key in _CLEAN_TASK_FLAG_FIELDS:
            if value is None:
                continue
            out[key] = _to_int_flag(value)
        elif key == "max_delete":
            out[key] = _to_int_value(value, default=200, min_value=0)
        elif key == "last_run_date":
            out[key] = None if value is None else str(value)
        else:
            out[key] = "" if value is None else str(value)
    return out


def _normalize_clean_run_data(data: dict[str, Any]) -> dict[str, Any]:
    out: dict[str, Any] = {}
    for key in _CLEAN_RUN_FIELDS:
        if key not in data:
            continue
        value = data[key]
        if key == "task_id":
            out[key] = None if value is None or value == "" else int(value)
        elif key == "dry_run":
            out[key] = _to_int_flag(value)
        elif key in _CLEAN_RUN_INT_FIELDS:
            out[key] = _to_int_value(value, default=0, min_value=0)
        elif key == "status":
            out[key] = str(value) if value else "running"
        else:
            out[key] = None if value is None else str(value)
    return out


class Database:
    """SQLite 数据库封装。``path`` 可为文件路径或 ``":memory:"``。

    构造时即建表（IF NOT EXISTS）。CRUD 辅助函数既有模块级版本
    （``list_tasks(db)`` 等），也有本类方法（``db.list_tasks()``），二者等价。
    """

    #: 只读连接池上限（文件库）；池满时短暂等待，超时走一次性溢出
    #: 连接（用完即关），避免嵌套借用把自己等死。
    RO_POOL_SIZE = 4
    RO_POOL_WAIT_SEC = 5.0
    #: 代际 bump 合并窗口（秒）：窗口内多次同域 bump 只即时生效
    #: 一次，余下合并为窗口末尾的一次尾随 bump（见 _ms_bump_generation）。
    MS_BUMP_COALESCE_SEC = 0.5

    def __init__(self, path: str | Path) -> None:
        self.path = str(path)
        self._memory = self.path == ":memory:"
        self._lock = threading.RLock()
        self._shared: sqlite3.Connection | None = None
        # 只读连接池（B 组）：WAL 下多读并行，写路径仍走共享长连接
        # + _lock 不变。池上限 4（0.4 核容器下足够，防连接/页缓存
        # 无界增长）；_local 记录本线程是否已在写连接上下文内，
        # 嵌套纯读须回共享连接才能看到未提交写（read-your-write）。
        self._ro_pool: queue.Queue[sqlite3.Connection] = queue.Queue(
            maxsize=self.RO_POOL_SIZE)
        self._ro_created = 0
        self._ro_lock = threading.Lock()
        self._local = threading.local()
        # 代际 bump 合并去抖状态（见 _ms_bump_generation）。
        self._ms_bump_lock = threading.RLock()
        self._ms_bump_last: dict[str, float] = {}
        self._ms_bump_timers: dict[str, threading.Timer] = {}
        if not self._memory:
            Path(self.path).parent.mkdir(parents=True, exist_ok=True)
        self.init()
        if not self._memory:
            # 注册为 TMDB 搜索缓存的默认后端：watcher/下载归档等处
            # 以 TMDBClient(api_key) 构造的客户端自动获得落库缓存，
            # 无需改各调用方签名。后建的文件库覆盖先前注册。
            try:
                from .tmdb import set_default_tmdb_cache

                set_default_tmdb_cache(self)
            except Exception:
                pass

    # -- 连接 ----------------------------------------------------------
    def _new_connection(self) -> sqlite3.Connection:
        conn = sqlite3.connect(self.path, timeout=30.0, check_same_thread=False)
        conn.row_factory = sqlite3.Row
        conn.execute("PRAGMA foreign_keys=ON")
        conn.execute("PRAGMA busy_timeout=30000")
        # 页缓存 64MB（负数=KB，A2 优化 8→64MB）：52k 条目库的索引/
        # 分组热点页常驻内存，冷查询少落盘读；按需增长不预分配。
        # 临时表/B-TREE 放内存，减少 /tmp 落盘（容器 /tmp 为 tmpfs 亦受益）。
        conn.execute("PRAGMA cache_size=-64000")
        conn.execute("PRAGMA temp_store=MEMORY")
        if not self._memory:
            conn.execute("PRAGMA journal_mode=WAL")
            conn.execute("PRAGMA synchronous=NORMAL")
        return conn

    def _get_shared_connection(self) -> sqlite3.Connection:
        """复用单条长连接（文件库与内存库一致）。

        全部访问经 ``self._lock`` 串行化，共享连接安全；复用省去每次
        操作的建连 + PRAGMA 开销（状态聚合一次数十次查询）。连接被
        关闭（如 close() 后复用）时自动重建。
        """
        conn = self._shared
        if conn is not None:
            try:
                conn.execute("SELECT 1")
                return conn
            except sqlite3.Error:
                self._shared = None
        self._shared = self._new_connection()
        return self._shared

    @contextmanager
    def connection(self) -> Iterator[sqlite3.Connection]:
        """连接上下文：正常退出提交，异常回滚；复用共享长连接。

        写路径不变（共享连接 + _lock 串行化）。进入时标记本线程
        深度，嵌套的 query_one/query_all 纯读据此回共享连接，
        保证能看到本事务未提交的写。
        """
        with self._lock:
            conn = self._get_shared_connection()
            depth = int(getattr(self._local, "write_depth", 0))
            self._local.write_depth = depth + 1
            try:
                yield conn
                # 只读/无变更不 commit：避免每查询一次 WAL 写事务
                if conn.in_transaction:
                    conn.commit()
            except BaseException:
                conn.rollback()
                raise
            finally:
                self._local.write_depth = depth

    # -- 只读连接池 ----------------------------------------------------
    def _new_ro_connection(self) -> sqlite3.Connection:
        from urllib.parse import quote

        conn = sqlite3.connect(
            f"file:{quote(self.path)}?mode=ro", uri=True,
            timeout=30.0, check_same_thread=False)
        conn.row_factory = sqlite3.Row
        conn.execute("PRAGMA busy_timeout=30000")
        conn.execute("PRAGMA cache_size=-64000")
        conn.execute("PRAGMA temp_store=MEMORY")
        # 只读连接不写 WAL：query_only 兜底防误写借错连接
        conn.execute("PRAGMA query_only=ON")
        return conn

    def _checkout_ro(self) -> tuple[sqlite3.Connection, bool]:
        """借一条 RO 连接，返回 (连接, 是否池内连接)。

        池内有空闲直接复用；未达上限新建入池计数；池满等待
        RO_POOL_WAIT_SEC，超时给一次性溢出连接（不入池），
        嵌套借用/长读占满时不死锁、也不无界建连。
        """
        try:
            return self._ro_pool.get_nowait(), True
        except queue.Empty:
            pass
        with self._ro_lock:
            if self._ro_created < self.RO_POOL_SIZE:
                self._ro_created += 1
                try:
                    return self._new_ro_connection(), True
                except BaseException:
                    self._ro_created -= 1
                    raise
        try:
            return self._ro_pool.get(timeout=self.RO_POOL_WAIT_SEC), True
        except queue.Empty:
            return self._new_ro_connection(), False

    def _checkin_ro(self, conn: sqlite3.Connection, pooled: bool) -> None:
        """归还 RO 连接：先回滚结束读事务（释放 WAL 快照，下次
        借出看到最新已提交数据），坏连接关闭并释放池名额。"""
        try:
            if conn.in_transaction:
                conn.rollback()
            conn.execute("SELECT 1")
        except sqlite3.Error:
            try:
                conn.close()
            except sqlite3.Error:
                pass
            if pooled:
                with self._ro_lock:
                    self._ro_created = max(0, self._ro_created - 1)
            return
        if not pooled:
            conn.close()
            return
        try:
            self._ro_pool.put_nowait(conn)
        except queue.Full:  # close() 排空后归还等竞态：直接关
            conn.close()
            with self._ro_lock:
                self._ro_created = max(0, self._ro_created - 1)

    @contextmanager
    def read_connection(self) -> Iterator[sqlite3.Connection]:
        """只读连接：文件库从 RO 连接池借用，不占用共享连接锁。

        长读（搜索索引构建、分组/聚合冷建的整表取数）与普通纯读
        走此连接：WAL 下多名 RO 读者与共享连接的读写互不阻塞，
        预热长步骤不再让首击渲染路径的查询在 ``self._lock`` 上
        排队。内存库无第二连接可用，回退共享连接（测试小库无此
        竞争问题）。借出连接禁止写（mode=ro + query_only）。
        """
        if self._memory:
            with self.connection() as conn:
                yield conn
            return
        conn, pooled = self._checkout_ro()
        try:
            yield conn
        finally:
            self._checkin_ro(conn, pooled)

    def query_one_ro(self, sql: str, params: Sequence[Any] = ()) -> dict | None:
        """只读单行查询（独立 RO 连接，不占共享连接锁）。"""
        with self.read_connection() as conn:
            row = conn.execute(sql, tuple(params)).fetchone()
            return dict(row) if row is not None else None

    def query_all_ro(self, sql: str, params: Sequence[Any] = ()) -> list[dict]:
        """只读多行查询（独立 RO 连接，不占共享连接锁）。"""
        with self.read_connection() as conn:
            rows = conn.execute(sql, tuple(params)).fetchall()
            return [dict(r) for r in rows]

    def query_all_ro_batched(
            self, sql: str, params: Sequence[Any] = (),
            batch: int = 2000) -> list[dict]:
        """只读分批取数：fetchmany 逐批回 Python 并短暂让步。

        整库 fetchall 是单次 C 层长突发（GIL 不放），前台线程
        在低 CPU 配额下被饿数百毫秒；分批后每批至多约
        batch 行的转换成本，批间让步给前台请求。
        """
        import time as _time

        rows: list[dict] = []
        with self.read_connection() as conn:
            cursor = conn.execute(sql, tuple(params))
            while True:
                chunk = cursor.fetchmany(batch)
                if not chunk:
                    break
                rows.extend(dict(r) for r in chunk)
                if len(chunk) < batch:
                    break
                _time.sleep(0.001)
        return rows

    # -- 初始化 --------------------------------------------------------
    def init(self) -> None:
        """建表（IF NOT EXISTS），幂等；旧库缺列时 ALTER 幂等加列。

        先迁移后建表：旧表先补齐新列，_SCHEMA 中的索引才不会因缺列失败；
        全新库迁移时表不存在直接跳过，随后由 _SCHEMA 建全。
        """
        self._migrate_playback_table_names()
        self._migrate_tesee_columns()
        self.executescript(_SCHEMA)
        self._migrate_ms_columns()

    def _migrate_playback_table_names(self) -> None:
        """播放表改名迁移（2026-12-11，幂等）：旧表名改新名并删空置表。

        - ``redia_play_records`` -> ``play_records``、
          ``redia_url_cache`` -> ``url_cache``：ALTER TABLE RENAME
          保留全部数据；新旧表并存时（异常中间态）旧表行并入新表后
          删旧表。
        - 旧索引随表改名保留旧名：逐个 DROP，_SCHEMA 随后以新名重建。
        - ``redia_servers``（反代服务器表，功能已删、仅种子行）：DROP。
        全新库无旧表时全部跳过，_SCHEMA 直接建新表。
        """
        renames = (
            ("redia_play_records", "play_records"),
            ("redia_url_cache", "url_cache"),
        )
        old_indexes = (
            "idx_redia_play_created",
            "idx_redia_play_result",
            "idx_redia_play_item_created",
            "idx_redia_play_created_result",
            "idx_redia_url_cache_expires",
            "idx_redia_servers_enabled",
        )
        with self.connection() as conn:
            tables = {
                str(row[0])
                for row in conn.execute(
                    "SELECT name FROM sqlite_master WHERE type='table'"
                ).fetchall()
            }
            for old, new in renames:
                if old not in tables:
                    continue
                if new not in tables:
                    conn.execute(f"ALTER TABLE {old} RENAME TO {new}")
                else:
                    cols = [
                        str(row[1])
                        for row in conn.execute(
                            f"PRAGMA table_info({old})").fetchall()
                    ]
                    new_cols = {
                        str(row[1])
                        for row in conn.execute(
                            f"PRAGMA table_info({new})").fetchall()
                    }
                    shared = [c for c in cols if c in new_cols]
                    if shared:
                        collist = ", ".join(shared)
                        conn.execute(
                            f"INSERT OR IGNORE INTO {new} ({collist}) "
                            f"SELECT {collist} FROM {old}")
                    conn.execute(f"DROP TABLE {old}")
            for index in old_indexes:
                conn.execute(f"DROP INDEX IF EXISTS {index}")
            if "redia_servers" in tables:
                conn.execute("DROP TABLE redia_servers")

    def _migrate_tesee_columns(self) -> None:
        """订阅追更完善（集数跟踪/候选/重试/规则增强）的幂等加列迁移。

        新库的 CREATE TABLE 已含这些列；旧库逐列检查 PRAGMA table_info，
        缺失才 ALTER TABLE ADD COLUMN，可重复执行。
        """
        additions: dict[str, dict[str, str]] = {
            "tesee_subs": {
                "owned_eps_count": "INTEGER NOT NULL DEFAULT 0",
                "owned_eps_json": "TEXT NOT NULL DEFAULT '[]'",
                "candidate_max_ep": "INTEGER NOT NULL DEFAULT 0",
                "missing_eps_json": "TEXT NOT NULL DEFAULT '[]'",
                "completed": "INTEGER NOT NULL DEFAULT 0",
                "completed_at": "TEXT NOT NULL DEFAULT ''",
                "total_eps": "INTEGER NOT NULL DEFAULT 0",
                "tmdb_status": "TEXT NOT NULL DEFAULT ''",
                "season": "INTEGER NOT NULL DEFAULT 1",
                "emby_item_id": "TEXT NOT NULL DEFAULT ''",
                # 订阅请求量治理：搜索退避状态与 TMDB 回填时刻
                "search_backoff_streak": "INTEGER NOT NULL DEFAULT 0",
                "next_search_at": "TEXT NOT NULL DEFAULT ''",
                "last_search_sig": "TEXT NOT NULL DEFAULT ''",
                "last_search_at": "TEXT NOT NULL DEFAULT ''",
                "tmdb_checked_at": "TEXT NOT NULL DEFAULT ''",
            },
            "pt_subs": {
                "search_backoff_streak": "INTEGER NOT NULL DEFAULT 0",
                "next_search_at": "TEXT NOT NULL DEFAULT ''",
                "last_search_sig": "TEXT NOT NULL DEFAULT ''",
                "last_search_at": "TEXT NOT NULL DEFAULT ''",
                "tmdb_checked_at": "TEXT NOT NULL DEFAULT ''",
            },
            "tesee_candidates": {
                "tmdb_id": "TEXT NOT NULL DEFAULT ''",
            },
            "tesee_sub_rules": {
                "ep_min": "INTEGER NOT NULL DEFAULT 0",
                "ep_max": "INTEGER NOT NULL DEFAULT 0",
                "min_resolution": "TEXT NOT NULL DEFAULT ''",
                "subtitle_req": "TEXT NOT NULL DEFAULT ''",
                "max_points_per_ep": "INTEGER NOT NULL DEFAULT 0",
            },
            "tesee_transfers": {
                "retry_count": "INTEGER NOT NULL DEFAULT 0",
                "next_retry_at": "TEXT NOT NULL DEFAULT ''",
                "hidden": "INTEGER NOT NULL DEFAULT 0",
            },
            "tesee_unlock_log": {
                "hidden": "INTEGER NOT NULL DEFAULT 0",
            },
            "play_records": {
                "prefetch_hit": "INTEGER DEFAULT 0",
                "cache_hit": "INTEGER DEFAULT 0",
            },
            "tasks": {
                "interval_minutes": "INTEGER DEFAULT 5",
                "last_trigger_at": "TEXT",
                "last_trigger_source": "TEXT",
            },
        }
        with self.connection() as conn:
            for table, columns in additions.items():
                existing = {
                    str(row[1])
                    for row in conn.execute(f"PRAGMA table_info({table})").fetchall()
                }
                if not existing:
                    continue  # 表不存在（异常库），跳过
                for column, ddl in columns.items():
                    if column not in existing:
                        conn.execute(f"ALTER TABLE {table} ADD COLUMN {column} {ddl}")

    def _migrate_ms_columns(self) -> None:
        """媒体服务端增列迁移（幂等）：旧版 ms_items 缺列时逐列 ALTER 补齐。

        新库的 CREATE TABLE 已含全部列；此迁移只兜底早期开发库与
        集成阶段先建表的情形，重复执行无副作用。
        """
        additions = {
            "genres_json": "TEXT NOT NULL DEFAULT '[]'",
            "community_rating": "REAL",
            "official_rating": "TEXT NOT NULL DEFAULT ''",
            "intro_start_ticks": "INTEGER",
            "intro_end_ticks": "INTEGER",
            "credits_start_ticks": "INTEGER",
            "runtime_probed_at": "TEXT",
            "emby_id": "TEXT NOT NULL DEFAULT ''",
            "cloud_file_id": "TEXT NOT NULL DEFAULT ''",
            "file_size": "INTEGER",
            "file_mtime": "REAL",
            "missing_rounds": "INTEGER NOT NULL DEFAULT 0",
            "people_fetched_at": "TEXT",
            "match_confidence": "REAL",
            "logo_path": "TEXT NOT NULL DEFAULT ''",
            "thumb_path": "TEXT NOT NULL DEFAULT ''",
            "locked_fields_json": "TEXT NOT NULL DEFAULT '[]'",
            "manual_group_key": "TEXT NOT NULL DEFAULT ''",
            "primary_version": "INTEGER NOT NULL DEFAULT 0",
            "match_confirmed": "INTEGER NOT NULL DEFAULT 0",
            # 第 4 批：合集/关键词/自定义标签/评分人数/回填标记/
            # 人物资料（生日等）
            "collection_tmdb_id": "INTEGER",
            "collection_name": "TEXT NOT NULL DEFAULT ''",
            "keywords_json": "TEXT NOT NULL DEFAULT '[]'",
            "custom_tags_json": "TEXT NOT NULL DEFAULT '[]'",
            "vote_count": "INTEGER",
            "metadata_backfilled_at": "TEXT",
            "person_birthday": "TEXT NOT NULL DEFAULT ''",
            "person_deathday": "TEXT NOT NULL DEFAULT ''",
            "person_place_of_birth": "TEXT NOT NULL DEFAULT ''",
            "person_department": "TEXT NOT NULL DEFAULT ''",
            "person_meta_fetched_at": "TEXT",
        }
        with self.connection() as conn:
            existing = {
                str(row[1])
                for row in conn.execute("PRAGMA table_info(ms_items)").fetchall()
            }
            if not existing:
                return
            for column, ddl in additions.items():
                if column not in existing:
                    conn.execute(f"ALTER TABLE ms_items ADD COLUMN {column} {ddl}")
            lib_existing = {
                str(row[1])
                for row in conn.execute(
                    "PRAGMA table_info(ms_libraries)").fetchall()
            }
            if lib_existing and "root_paths" not in lib_existing:
                conn.execute(
                    "ALTER TABLE ms_libraries ADD COLUMN root_paths "
                    "TEXT NOT NULL DEFAULT '[]'")
            if lib_existing and "image_policy_json" not in lib_existing:
                conn.execute(
                    "ALTER TABLE ms_libraries ADD COLUMN "
                    "image_policy_json TEXT NOT NULL DEFAULT '{}'")
            # 按库扫描计划/本地监听（第 3 批）：scan_schedule
            # ''=跟随全局、'off'、'Nh'/'Nm' 间隔或 'HH:MM' 每日；
            # scan_next_at/scan_last_at 持久化调度时刻（重启不饿死）。
            for column, ddl in (
                    ("scan_schedule", "TEXT NOT NULL DEFAULT ''"),
                    ("watch_enabled", "INTEGER NOT NULL DEFAULT 0"),
                    ("scan_next_at", "TEXT NOT NULL DEFAULT ''"),
                    ("scan_last_at", "TEXT NOT NULL DEFAULT ''")):
                if lib_existing and column not in lib_existing:
                    conn.execute(
                        f"ALTER TABLE ms_libraries ADD COLUMN "
                        f"{column} {ddl}")
            # 第 4 批索引（补列后建，旧库不因缺列失败）
            conn.execute(
                "CREATE INDEX IF NOT EXISTS idx_ms_items_collection "
                "ON ms_items(collection_tmdb_id, type)")
            conn.execute(
                "CREATE INDEX IF NOT EXISTS idx_ms_items_backfill "
                "ON ms_items(type, tmdb_id, metadata_backfilled_at)")
            # 冗余索引退役（理由见 _SCHEMA 处注释）：旧库逐个 DROP，
            # 新库无此索引时 IF EXISTS 无副作用，可重复执行。
            for redundant in (
                    "idx_ms_items_parent", "idx_ms_items_library_type",
                    "idx_ms_items_type", "idx_ms_items_sort",
                    "idx_ms_items_type_added"):
                conn.execute(f"DROP INDEX IF EXISTS {redundant}")
        # 多根回填：旧库 root_paths 为空时按条目路径推导（幂等）
        try:
            self.ms_backfill_library_roots()
        except Exception:
            pass

    # -- 通用操作 --------------------------------------------------------
    def execute(self, sql: str, params: Sequence[Any] = ()) -> int:
        """执行一条写语句；INSERT 返回新行 id，其余返回受影响行数。"""
        with self.connection() as conn:
            cur = conn.execute(sql, tuple(params))
            if sql.lstrip()[:6].upper() == "INSERT":
                return int(cur.lastrowid or 0)
            return int(cur.rowcount)

    def executescript(self, script: str) -> None:
        """执行一段多语句 SQL 脚本。"""
        with self.connection() as conn:
            conn.executescript(script)

    def executemany(self, sql: str, seq: Sequence[Sequence[Any]]) -> int:
        """批量执行，返回总受影响行数。"""
        with self.connection() as conn:
            cur = conn.executemany(sql, [tuple(p) for p in seq])
            return int(cur.rowcount)

    def insert(self, table: str, data: dict[str, Any]) -> int:
        """向 ``table`` 插入一行（列名来自代码内的固定字典），返回新 id。"""
        if not data:
            raise ValueError("insert 需要至少一个字段")
        cols = list(data.keys())
        sql = (
            f"INSERT INTO {table} ({', '.join(cols)}) "
            f"VALUES ({', '.join('?' for _ in cols)})"
        )
        return self.execute(sql, [data[c] for c in cols])

    _READ_SQL_RE = re.compile(
        r"^\s*(?:SELECT|WITH)\b", re.IGNORECASE)
    _WRITE_SQL_RE = re.compile(
        r"\b(?:INSERT|UPDATE|DELETE|REPLACE|CREATE|DROP|ALTER|"
        r"VACUUM|REINDEX|ATTACH|DETACH)\b", re.IGNORECASE)

    def _use_ro_pool(self, sql: str) -> bool:
        """纯读语句走 RO 池：文件库、SELECT/WITH 开头且不含写
        关键词（WITH...INSERT 等回写路径）、本线程不在写连接
        上下文内（否则看不到未提交写）。其余保持原共享连接。"""
        if self._memory or int(getattr(self._local, "write_depth", 0)):
            return False
        return bool(self._READ_SQL_RE.match(sql or "")) and \
            not self._WRITE_SQL_RE.search(sql or "")

    def query_one(self, sql: str, params: Sequence[Any] = ()) -> dict | None:
        """查询单行，返回 dict 或 ``None``（纯读走 RO 连接池）。"""
        if self._use_ro_pool(sql):
            return self.query_one_ro(sql, params)
        with self.connection() as conn:
            row = conn.execute(sql, tuple(params)).fetchone()
            return dict(row) if row is not None else None

    def query_all(self, sql: str, params: Sequence[Any] = ()) -> list[dict]:
        """查询多行，返回 dict 列表（纯读走 RO 连接池）。"""
        if self._use_ro_pool(sql):
            return self.query_all_ro(sql, params)
        with self.connection() as conn:
            rows = conn.execute(sql, tuple(params)).fetchall()
            return [dict(r) for r in rows]

    def close(self) -> None:
        """关闭共享长连接与池内空闲 RO 连接（后续操作自动重建）。"""
        with self._lock:
            if self._shared is not None:
                self._shared.close()
                self._shared = None
        drained = 0
        while True:
            try:
                conn = self._ro_pool.get_nowait()
            except queue.Empty:
                break
            drained += 1
            try:
                conn.close()
            except sqlite3.Error:
                pass
        if drained:
            with self._ro_lock:
                self._ro_created = max(0, self._ro_created - drained)

    # -- 设置审计 / 快照（方法版，委托模块级函数） ------------------------
    def add_settings_audit(self, key: str, source: str, sensitive: bool,
                           old_summary: str, new_summary: str) -> int:
        return add_settings_audit(self, key, source, sensitive, old_summary, new_summary)

    def list_settings_audit(self, limit: int = 20) -> list[dict]:
        return list_settings_audit(self, limit=limit)

    def create_settings_snapshot(self, source: str, payload_json: str) -> int:
        return create_settings_snapshot(self, source, payload_json)

    def latest_settings_snapshot(self) -> dict | None:
        return latest_settings_snapshot(self)


    # -- tasks / history CRUD（方法版，委托模块级函数） ------------------
    def list_tasks(self) -> list[dict]:
        return list_tasks(self)

    def get_task(self, task_id: int) -> dict | None:
        return get_task(self, task_id)

    def create_task(self, data: dict | None = None, **kwargs: Any) -> int:
        return create_task(self, data, **kwargs)

    def update_task(self, task_id: int, data: dict | None = None, **kwargs: Any) -> bool:
        return update_task(self, task_id, data, **kwargs)

    def delete_task(self, task_id: int) -> bool:
        return delete_task(self, task_id)

    def set_task_trigger_info(
        self, task_id: int, source: str, at: str | None = None
    ) -> bool:
        """记录归档任务最近一次触发时间与来源（webhook/poll/manual）。"""
        return self.execute(
            "UPDATE tasks SET last_trigger_at=?, last_trigger_source=? "
            "WHERE id=?",
            (at or now_iso(), str(source or ""), int(task_id))) > 0

    def unprocessed_file_state_count(self, path_prefix: str) -> int:
        """watch_dir 前缀下未处理文件数（轮询签名门控用）。"""
        prefix = str(path_prefix or "")
        if not prefix:
            return 0
        row = self.query_one(
            "SELECT COUNT(*) AS c FROM file_states "
            "WHERE processed=0 AND path LIKE ? ESCAPE '\\'",
            (prefix.replace("\\", "\\\\").replace("%", "\\%")
             .replace("_", "\\_") + "%",))
        return int((row or {}).get("c") or 0)

    def unstable_file_state_count(self, path_prefix: str) -> int:
        """watch_dir 前缀下已登记但未达稳定门槛（stable_count<1）的文件数。

        归档触发两遍扫描用：首遍登记后仍有未稳定文件时，短延迟补跑一遍
        取候选（签名变化者 stable_count 会被重置，不会误取传输中文件）。
        """
        prefix = str(path_prefix or "")
        if not prefix:
            return 0
        row = self.query_one(
            "SELECT COUNT(*) AS c FROM file_states "
            "WHERE processed=0 AND stable_count<1 AND path LIKE ? ESCAPE '\\'",
            (prefix.replace("\\", "\\\\").replace("%", "\\%")
             .replace("_", "\\_") + "%",))
        return int((row or {}).get("c") or 0)

    def add_history(self, data: dict | None = None, **kwargs: Any) -> int:
        return add_history(self, data, **kwargs)

    def list_history(self, limit: int = 100, task_id: int | None = None,
                     offset: int = 0) -> list[dict]:
        return list_history(self, limit=limit, task_id=task_id, offset=offset)

    def count_history(self, task_id: int | None = None) -> int:
        return count_history(self, task_id=task_id)

    def get_history(self, history_id: int) -> dict | None:
        return get_history(self, history_id)

    def delete_history(self, history_id: int) -> bool:
        return delete_history(self, history_id)

    def clear_history(self) -> int:
        return clear_history(self)

    def latest_runs_by_task(self, table: str, task_ids: Sequence[int]) -> dict[int, dict]:
        return latest_runs_by_task(self, table, task_ids)

    # -- rapid / clean CRUD（方法版，委托模块级函数） ---------------------
    def list_rapid_tasks(self) -> list[dict]:
        return list_rapid_tasks(self)

    def get_rapid_task(self, task_id: int) -> dict | None:
        return get_rapid_task(self, task_id)

    def create_rapid_task(self, data: dict | None = None, **kwargs: Any) -> int:
        return create_rapid_task(self, data, **kwargs)

    def update_rapid_task(self, task_id: int, data: dict | None = None, **kwargs: Any) -> bool:
        return update_rapid_task(self, task_id, data, **kwargs)

    def delete_rapid_task(self, task_id: int) -> bool:
        return delete_rapid_task(self, task_id)

    def create_rapid_run(self, task_id: int) -> int:
        return create_rapid_run(self, task_id)

    def update_rapid_run(self, run_id: int, data: dict | None = None, **kwargs: Any) -> bool:
        return update_rapid_run(self, run_id, data, **kwargs)

    def get_rapid_run(self, run_id: int) -> dict | None:
        return get_rapid_run(self, run_id)

    def list_rapid_runs(self, task_id: int, limit: int = 20) -> list[dict]:
        return list_rapid_runs(self, task_id, limit=limit)

    def get_running_rapid_run(self, task_id: int) -> dict | None:
        return get_running_rapid_run(self, task_id)

    def add_rapid_history(self, data: dict | None = None, **kwargs: Any) -> int:
        return add_rapid_history(self, data, **kwargs)

    def list_rapid_history(
        self,
        limit: int = 100,
        offset: int = 0,
        task_id: int | None = None,
        status: str | None = None,
    ) -> list[dict]:
        return list_rapid_history(
            self, limit=limit, offset=offset, task_id=task_id, status=status
        )



    def get_rapid_state(self, task_id: int, rel_path: str) -> dict | None:
        return get_rapid_state(self, task_id, rel_path)

    def upsert_rapid_state(self, task_id: int, rel_path: str, **kwargs: Any) -> None:
        return upsert_rapid_state(self, task_id, rel_path, **kwargs)


    def list_rapid_exportable(
        self, task_id: int | None = None, limit: int = 500
    ) -> list[dict]:
        return list_rapid_exportable(self, task_id=task_id, limit=limit)

    def get_rapid_stats(self, today: str | None = None) -> dict:
        return get_rapid_stats(self, today=today)

    def list_clean_tasks(self) -> list[dict]:
        return list_clean_tasks(self)

    def get_clean_task(self, task_id: int) -> dict | None:
        return get_clean_task(self, task_id)

    def create_clean_task(self, data: dict | None = None, **kwargs: Any) -> int:
        return create_clean_task(self, data, **kwargs)

    def update_clean_task(self, task_id: int, data: dict | None = None, **kwargs: Any) -> bool:
        return update_clean_task(self, task_id, data, **kwargs)

    def delete_clean_task(self, task_id: int) -> bool:
        return delete_clean_task(self, task_id)

    def create_clean_run(self, task_id: int, dry_run: int = 0) -> int:
        return create_clean_run(self, task_id, dry_run=dry_run)

    def update_clean_run(self, run_id: int, data: dict | None = None, **kwargs: Any) -> bool:
        return update_clean_run(self, run_id, data, **kwargs)

    def get_clean_run(self, run_id: int) -> dict | None:
        return get_clean_run(self, run_id)

    def list_clean_runs(self, task_id: int, limit: int = 20) -> list[dict]:
        return list_clean_runs(self, task_id, limit=limit)

    def get_running_clean_run(self, task_id: int) -> dict | None:
        return get_running_clean_run(self, task_id)

    # -- play_records / url_cache（播放记录与直链缓存） --
    def add_play_record(self, data: dict | None = None, **kwargs: Any) -> int:
        merged = dict(data or {})
        merged.update(kwargs)
        values: dict[str, Any] = {}
        for key in _PLAY_RECORD_FIELDS:
            if key not in merged:
                continue
            value = merged[key]
            if key in ("server_id", "duration_ms", "prefetch_hit", "cache_hit"):
                values[key] = None if value is None or value == "" else int(value)
            else:
                values[key] = None if value is None else str(value)
        if values.get("result") not in PLAY_RESULTS:
            values["result"] = "error"
        values["created"] = now_iso()
        cols = ", ".join(values.keys())
        marks = ", ".join("?" for _ in values)
        return self.execute(
            f"INSERT INTO play_records ({cols}) VALUES ({marks})",
            tuple(values.values()))

    def list_play_records(
        self, limit: int = 100, result: str | None = None, offset: int = 0
    ) -> list[dict]:
        limit = max(1, min(int(limit or 100), 1000))
        offset = max(0, int(offset or 0))
        if result:
            return self.query_all(
                "SELECT * FROM play_records WHERE result=? "
                "ORDER BY id DESC LIMIT ? OFFSET ?",
                (str(result), limit, offset))
        return self.query_all(
            "SELECT * FROM play_records ORDER BY id DESC LIMIT ? OFFSET ?",
            (limit, offset))

    def count_play_records(self, result: str | None = None) -> int:
        """播放记录总数（分页总页数计算用）；可按 result 过滤。"""
        if result:
            row = self.query_one(
                "SELECT COUNT(*) AS c FROM play_records WHERE result=?",
                (str(result),))
        else:
            row = self.query_one("SELECT COUNT(*) AS c FROM play_records")
        return int((row or {}).get("c") or 0)

    def delete_play_record(self, record_id: int) -> bool:
        """删除单条播放记录（只删记录）；不存在返回 False。"""
        if self.query_one("SELECT id FROM play_records WHERE id=?",
                          (int(record_id),)) is None:
            return False
        self.execute("DELETE FROM play_records WHERE id=?", (int(record_id),))
        return True

    def clear_play_records(self, result: str | None = None) -> int:
        """清空播放记录（可按 result 过滤）；返回删除条数。"""
        count = self.count_play_records(result=result)
        if result:
            self.execute("DELETE FROM play_records WHERE result=?", (str(result),))
        else:
            self.execute("DELETE FROM play_records")
        return count

    def list_tesee_unlock_logs(
        self, limit: int = 50, offset: int = 0
    ) -> list[dict]:
        """解锁台账分页查询（id 降序）；返回原始行 dict。"""
        limit = max(1, min(int(limit or 50), 1000))
        offset = max(0, int(offset or 0))
        return self.query_all(
            "SELECT * FROM tesee_unlock_log WHERE hidden=0 ORDER BY id DESC LIMIT ? OFFSET ?",
            (limit, offset))

    def count_tesee_unlock_logs(self) -> int:
        """解锁台账总数（分页总页数计算用）。"""
        row = self.query_one("SELECT COUNT(*) AS c FROM tesee_unlock_log WHERE hidden=0")
        return int((row or {}).get("c") or 0)

    def play_counts(self, since_iso: str) -> dict[str, int]:
        """自 ``since_iso``（UTC ISO）起的播放计数：总数/直链/代理/失败/错误。"""
        # INDEXED BY：默认计划会全扫 (result) 索引保 GROUP BY 免排序，
        # 播放记录量大时远慢于按 (created, result) 覆盖索引做时间范围扫
        # （2026-12-08 EXPLAIN 抽查：6 万行种子数据约 3.7 倍差距）。
        rows = self.query_all(
            "SELECT result, COUNT(*) AS n FROM play_records "
            "INDEXED BY idx_play_records_created_result "
            "WHERE created>=? GROUP BY result",
            (since_iso,))
        counts = {"total": 0, "redirect": 0, "proxy": 0, "failed": 0, "error": 0}
        for row in rows:
            n = int(row.get("n") or 0)
            counts["total"] += n
            if row.get("result") in counts:
                counts[str(row["result"])] = n
        return counts

    def url_cache_get(self, cache_key: str) -> dict | None:
        return self.query_one(
            "SELECT * FROM url_cache WHERE cache_key=?", (cache_key,))

    def url_cache_set(
        self, cache_key: str, drive: str, cloud_path: str, url: str, ua: str,
        expires_at: float,
    ) -> None:
        self.execute(
            "INSERT INTO url_cache "
            "(cache_key, drive, cloud_path, url, ua, created, expires_at) "
            "VALUES (?, ?, ?, ?, ?, ?, ?) "
            "ON CONFLICT(cache_key) DO UPDATE SET drive=excluded.drive, "
            "cloud_path=excluded.cloud_path, url=excluded.url, ua=excluded.ua, "
            "created=excluded.created, expires_at=excluded.expires_at",
            (cache_key, drive, cloud_path, url, ua, now_iso(), float(expires_at)))

    def url_cache_list(self, limit: int = 200) -> list[dict]:
        return self.query_all(
            "SELECT * FROM url_cache ORDER BY expires_at DESC LIMIT ?",
            (max(1, min(int(limit or 200), 1000)),))

    def url_cache_delete(self, cache_key: str) -> bool:
        return self.execute(
            "DELETE FROM url_cache WHERE cache_key=?", (cache_key,)) > 0

    def url_cache_clear(self) -> int:
        return self.execute("DELETE FROM url_cache")

    def url_cache_prune_expired(self, now_ts: float) -> int:
        return self.execute(
            "DELETE FROM url_cache WHERE expires_at<=?", (float(now_ts),))

    # -- 光鸭 path -> file_id 持久缓存（guangya_path_cache） --
    def guangya_path_get_many(self, paths: Sequence[str]) -> dict[str, dict]:
        """按云盘路径批量取缓存行，返回 {path: row}（缺失不含）。"""
        clean = [str(p) for p in paths or [] if str(p)]
        if not clean:
            return {}
        marks = ", ".join("?" for _ in clean)
        rows = self.query_all(
            f"SELECT * FROM guangya_path_cache WHERE path IN ({marks})",
            tuple(clean))
        return {str(r["path"]): r for r in rows}

    def guangya_path_set_many(
            self, entries: Sequence[tuple[str, str, str, int, bool]],
            now_ts: float) -> None:
        """批量 upsert (path, file_id, name, size, is_dir)。"""
        rows = [(str(p), str(fid), str(name or ""), int(size or 0),
                 1 if is_dir else 0, float(now_ts))
                for p, fid, name, size, is_dir in entries or []
                if str(p) and str(fid)]
        if not rows:
            return
        with self.connection() as conn:
            conn.executemany(
                "INSERT INTO guangya_path_cache "
                "(path, file_id, name, size, is_dir, updated_at) "
                "VALUES (?, ?, ?, ?, ?, ?) "
                "ON CONFLICT(path) DO UPDATE SET "
                "file_id=excluded.file_id, name=excluded.name, "
                "size=excluded.size, is_dir=excluded.is_dir, "
                "updated_at=excluded.updated_at", rows)

    def guangya_path_delete(self, path: str) -> bool:
        return self.execute(
            "DELETE FROM guangya_path_cache WHERE path=?",
            (str(path or ""),)) > 0

    def guangya_path_prune(self, older_than_ts: float) -> int:
        return self.execute(
            "DELETE FROM guangya_path_cache WHERE updated_at<?",
            (float(older_than_ts),))

    # -- 媒体服务端 ms_*（app.mediaserver） --------------------------------
    # 约定：条目 type 取 movie/series/season/episode；列表查询一律 SQL
    # 分页（LIMIT/OFFSET + COUNT），不全表加载。ms_query_items 在传入
    # user_id 时 LEFT JOIN 播放状态并附带 child_count / recursive_item_count
    # 与季/剧关联字段，供 Emby DTO 直接组装。
    _MS_LIB_TYPES = ("movies", "tvshows", "mixed", "homevideos")
    _MS_ITEM_TYPES = ("movie", "series", "season", "episode", "person",
                      "folder", "video", "boxset")
    _MS_ITEM_FIELDS = (
        "library_id", "parent_id", "type", "name", "sort_name", "year",
        "tmdb_id", "overview", "poster_path", "backdrop_path",
        "logo_path", "thumb_path", "path",
        "source_path", "season_no", "episode_no", "runtime_ticks",
        "genres_json", "community_rating", "official_rating",
        "intro_start_ticks", "intro_end_ticks", "credits_start_ticks",
        "runtime_probed_at", "emby_id",
        "cloud_file_id", "file_size", "file_mtime", "people_fetched_at",
        "locked_fields_json", "manual_group_key",
        "primary_version", "match_confirmed",
        "collection_tmdb_id", "collection_name", "keywords_json",
        "custom_tags_json", "vote_count", "metadata_backfilled_at",
        "person_birthday", "person_deathday", "person_place_of_birth",
        "person_department", "person_meta_fetched_at",
    )

    # -- ms_libraries ------------------------------------------------------
    def ms_list_libraries(self) -> list[dict]:
        return self.query_all("SELECT * FROM ms_libraries ORDER BY id")

    def ms_get_library(self, library_id: int) -> dict | None:
        return self.query_one(
            "SELECT * FROM ms_libraries WHERE id=?", (int(library_id),))

    @staticmethod
    def ms_default_image_policy() -> dict:
        """按库图像策略默认值（四类全开、来源 both）。"""
        from .mediaserver.metadata import default_image_policy

        return default_image_policy()

    def ms_library_image_policy(
            self, library: dict | int | None) -> dict:
        """读库图像策略（传库行或库 id），返回归一化完整策略。

        结构见 metadata.default_image_policy；旧库无列/空值时
        返回默认值。库不存在（传 id）同样返回默认值。
        """
        from .mediaserver.metadata import normalize_image_policy

        row = library
        if isinstance(library, int) or (
                isinstance(library, str) and library.isdigit()):
            row = self.ms_get_library(int(library))
        if not isinstance(row, dict):
            return normalize_image_policy(None)
        return normalize_image_policy(
            row.get("image_policy_json", row.get("image_policy")))

    def ms_set_library_image_policy(
            self, library_id: int, policy: Any) -> dict:
        """写库图像策略（归一化后落 image_policy_json），返回策略。"""
        from .mediaserver.metadata import normalize_image_policy

        normalized = normalize_image_policy(policy)
        self.ms_update_library(
            int(library_id), {"image_policy": normalized})
        return normalized

    # -- 多根回填与覆盖 ----------------------------------------------------
    @staticmethod
    def _derive_root_from_paths(paths: list[str]) -> str:
        """由一组同驱动条目路径推导库根：目录段最长公共前缀，深度
        按条目层级钳制（电影类文件深度≤5 -> 根深 3：
        /media/<驱动>/<分类>；剧集类更深 -> 根深 4：
        /media/<驱动>/<分类>/<子分类>，与 Emby 原根深度一致）。"""
        dir_segments: list[list[str]] = []
        max_depth = 0
        for path in paths:
            parts = [p for p in str(path or "").split("/") if p]
            if len(parts) >= 2:
                dir_segments.append(parts[:-1])
                max_depth = max(max_depth, len(parts))
        if not dir_segments:
            return ""
        common: list[str] = []
        for group in zip(*dir_segments):
            if len(set(group)) == 1:
                common.append(group[0])
            else:
                break
        if not common:
            return ""
        target_depth = 4 if max_depth >= 6 else 3
        if len(common) > target_depth:
            common = common[:target_depth]
        return "/" + "/".join(common)

    @staticmethod
    def _path_under_roots(path: str, roots: list[str]) -> bool:
        text = str(path or "")
        return any(text == root or text.startswith(root + "/")
                   for root in roots)

    def ms_backfill_library_roots(self) -> dict:
        """为 root_paths 为空的库按条目路径推导多根（幂等）。

        旧 path 列（导入时存的 115 根）保留为首根；其余驱动组
        （/media/光鸭云盘 等）按条目目录公共前缀推导根。返回
        {library_id: {roots, uncovered, other_groups}} 报告。
        """
        report: dict[int, dict] = {}
        try:
            libraries = self.ms_list_libraries()
        except Exception:
            return report
        for library in libraries:
            library_id = int(library.get("id") or 0)
            existing = self._parse_root_paths(library.get("root_paths"))
            path = str(library.get("path") or "").strip().rstrip("/")
            roots: list[str] = []
            if path:
                roots.append(path)
            for root in existing:
                if root not in roots:
                    roots.append(root)
            rows = self.query_all(
                "SELECT path FROM ms_items WHERE library_id=? "
                "AND type IN ('movie', 'episode', 'series')",
                (library_id,))
            item_paths = [str(r.get("path") or "") for r in rows
                          if str(r.get("path") or "").startswith("/")]
            uncovered_paths = [
                p for p in item_paths
                if not self._path_under_roots(p, roots)]
            other_groups: dict[str, int] = {}
            if uncovered_paths:
                groups: dict[str, list[str]] = {}
                for item_path in uncovered_paths:
                    parts = [p for p in item_path.split("/") if p]
                    drive_key = "/".join(parts[:2]) if len(parts) >= 2 \
                        else (parts[0] if parts else "")
                    groups.setdefault(drive_key, []).append(item_path)
                for drive_key, group_paths in sorted(groups.items()):
                    root = self._derive_root_from_paths(group_paths)
                    if root and root not in roots:
                        roots.append(root)
                    if drive_key not in ("media/115open", "media/光鸭云盘"):
                        other_groups[drive_key] = len(group_paths)
            still_uncovered = [
                p for p in item_paths
                if not self._path_under_roots(p, roots)]
            if roots and roots != existing:
                self.ms_update_library(library_id, {"root_paths": roots})
            report[library_id] = {
                "name": str(library.get("name") or ""),
                "roots": roots,
                "uncovered": len(still_uncovered),
                "uncovered_samples": still_uncovered[:5],
                "other_groups": other_groups,
            }
        return report

    def ms_library_root_coverage(self, library_id: int) -> dict:
        """库内条目落在全部 roots 之外的计数（设置页/面板警告用）。

        SQL 前缀区间计数（走 (library_id, path) 索引），不把全库
        路径拉进内存逐条比对（大库 3 万行时旧实现明显拖慢面板）。
        """
        library = self.ms_get_library(int(library_id))
        roots = self.ms_library_roots(library)
        total_row = self.query_one(
            "SELECT COUNT(*) AS c FROM ms_items WHERE library_id=?",
            (int(library_id),))
        total = int((total_row or {}).get("c") or 0)
        if not roots:
            uncovered = total
            samples = [
                str(r.get("path") or "") for r in self.query_all(
                    "SELECT path FROM ms_items WHERE library_id=? "
                    "AND path LIKE '/%' ORDER BY id LIMIT 5",
                    (int(library_id),))]
            return {"roots": roots, "total": total,
                    "uncovered": uncovered, "uncovered_samples": samples}
        # path 落在某根之下 <=> path=root 或 root+'/' <= path < root+'0'
        # 根互不重叠时按根区间计数求和（各区间走 (library_id,path)
        # 索引）；重叠时回落 NOT 形式避免重复计数。
        def _overlaps(a: str, b: str) -> bool:
            return a == b or a.startswith(b + "/") or b.startswith(a + "/")

        overlapped = any(
            _overlaps(roots[i], roots[j])
            for i in range(len(roots)) for j in range(i + 1, len(roots)))
        if not overlapped:
            slash_row = self.query_one(
                "SELECT COUNT(*) AS c FROM ms_items "
                "WHERE library_id=? AND path>='/' AND path<'0'",
                (int(library_id),))
            slash_total = int((slash_row or {}).get("c") or 0)
            covered = 0
            for root in roots:
                row = self.query_one(
                    "SELECT COUNT(*) AS c FROM ms_items "
                    "WHERE library_id=? AND (path=? "
                    "OR (path>=? AND path<?))",
                    (int(library_id), root, root + "/", root + "0"))
                covered += int((row or {}).get("c") or 0)
            uncovered = max(slash_total - covered, 0)
            samples = []
            if uncovered:
                conditions = []
                params = [int(library_id)]
                for root in roots:
                    conditions.append("(path=? OR (path>=? AND path<?))")
                    params.extend([root, root + "/", root + "0"])
                samples = [
                    str(r.get("path") or "") for r in self.query_all(
                        "SELECT path FROM ms_items WHERE library_id=? "
                        "AND path LIKE '/%' AND NOT ("
                        + " OR ".join(conditions)
                        + ") ORDER BY id LIMIT 5", tuple(params))]
            return {"roots": roots, "total": total,
                    "uncovered": uncovered, "uncovered_samples": samples}
        conditions = []
        params: list[Any] = [int(library_id)]
        for root in roots:
            conditions.append(
                "(path=? OR (path>=? AND path<?))")
            params.extend([root, root + "/", root + "0"])
        where = ("library_id=? AND path LIKE '/%' AND NOT ("
                 + " OR ".join(conditions) + ")")
        row = self.query_one(
            f"SELECT COUNT(*) AS c FROM ms_items WHERE {where}",
            tuple(params))
        uncovered = int((row or {}).get("c") or 0)
        samples = []
        if uncovered:
            samples = [
                str(r.get("path") or "") for r in self.query_all(
                    f"SELECT path FROM ms_items WHERE {where} "
                    "ORDER BY id LIMIT 5", tuple(params))]
        return {
            "roots": roots,
            "total": total,
            "uncovered": uncovered,
            "uncovered_samples": samples,
        }

    def ms_find_series(
        self, library_id: int, tmdb_id: int | None = None,
        name: str = "", year: int | None = None,
    ) -> dict | None:
        """按 tmdb_id 或（名称+年份）找库内已有剧（跨根合并用）。"""
        if tmdb_id:
            row = self.query_one(
                "SELECT * FROM ms_items WHERE library_id=? AND type='series' "
                "AND tmdb_id=? ORDER BY id LIMIT 1",
                (int(library_id), int(tmdb_id)))
            if row is not None:
                return row
        if name:
            if year:
                return self.query_one(
                    "SELECT * FROM ms_items WHERE library_id=? "
                    "AND type='series' AND name=? AND year=? "
                    "ORDER BY id LIMIT 1",
                    (int(library_id), str(name), int(year)))
            return self.query_one(
                "SELECT * FROM ms_items WHERE library_id=? "
                "AND type='series' AND name=? ORDER BY id LIMIT 1",
                (int(library_id), str(name)))
        return None

    def ms_find_season(
        self, series_id: int, season_no: int,
    ) -> dict | None:
        return self.query_one(
            "SELECT * FROM ms_items WHERE parent_id=? AND type='season' "
            "AND season_no=? ORDER BY id LIMIT 1",
            (int(series_id), int(season_no)))

    def ms_find_library(self, name: str, path: str) -> dict | None:
        return self.query_one(
            "SELECT * FROM ms_libraries WHERE name=? AND path=?",
            (str(name or ""), str(path or "")))

    @staticmethod
    def _parse_root_paths(raw: Any) -> list[str]:
        """root_paths 入参归一：JSON 数组/列表/多行文本 -> 去重根列表。"""
        roots: list[str] = []
        items: list[Any] = []
        if isinstance(raw, (list, tuple)):
            items = list(raw)
        elif isinstance(raw, str) and raw.strip():
            text = raw.strip()
            if text.startswith("["):
                try:
                    parsed = json.loads(text)
                    items = parsed if isinstance(parsed, list) else []
                except (TypeError, ValueError):
                    items = []
            else:
                items = text.splitlines()
        for item in items:
            root = str(item or "").strip().rstrip("/")
            if root and root not in roots:
                roots.append(root)
        return roots

    @staticmethod
    def ms_library_roots(library: dict | None) -> list[str]:
        """库的全部根路径（root_paths 优先，旧 path 兜底兼容）。"""
        if not library:
            return []
        roots = Database._parse_root_paths(library.get("root_paths"))
        path = str(library.get("path") or "").strip().rstrip("/")
        if path and path not in roots:
            roots.insert(0, path)
        return roots

    def _ms_library_values(self, data: dict[str, Any]) -> dict[str, Any]:
        values: dict[str, Any] = {}
        if "name" in data:
            values["name"] = str(data.get("name") or "")
        roots = self._parse_root_paths(
            data.get("root_paths", data.get("paths")))
        if roots:
            values["root_paths"] = json.dumps(roots, ensure_ascii=False)
            values["path"] = roots[0]
        elif "path" in data:
            path = str(data.get("path") or "").strip().rstrip("/")
            values["path"] = path
            if path:
                values["root_paths"] = json.dumps(
                    [path], ensure_ascii=False)
        if "lib_type" in data or "type" in data:
            lib_type = str(data.get("lib_type", data.get("type")) or "mixed").lower()
            values["lib_type"] = lib_type if lib_type in self._MS_LIB_TYPES else "mixed"
        if "image_policy" in data or "image_policy_json" in data:
            from .mediaserver.metadata import normalize_image_policy

            values["image_policy_json"] = json.dumps(
                normalize_image_policy(
                    data.get("image_policy", data.get("image_policy_json"))),
                ensure_ascii=False)
        # 按库扫描计划/监听：格式校验与 next_at 计算在 runtime 层，
        # db 层只落归一化后的原始值（旧库缺列时由迁移/懒加列兜底，
        # 调用方须先确保列存在，见 scanner.ensure_library_scan_columns）。
        if "scan_schedule" in data:
            values["scan_schedule"] = str(
                data.get("scan_schedule") or "").strip()
        if "watch_enabled" in data:
            values["watch_enabled"] = _to_int_flag(
                data.get("watch_enabled"))
        for key in ("scan_next_at", "scan_last_at"):
            if key in data:
                values[key] = str(data.get(key) or "")
        return values

    def ms_create_library(self, data: dict | None = None, **kwargs: Any) -> int:
        merged = dict(data or {})
        merged.update(kwargs)
        values = self._ms_library_values(merged)
        values.setdefault("name", "")
        values.setdefault("path", "")
        values.setdefault("root_paths", "[]")
        values.setdefault("lib_type", "mixed")
        values.setdefault("image_policy_json", "{}")
        values["created_at"] = now_iso()
        values["updated_at"] = now_iso()
        cols = ", ".join(values.keys())
        marks = ", ".join("?" for _ in values)
        new_id = self.execute(
            f"INSERT INTO ms_libraries ({cols}) VALUES ({marks})",
            tuple(values.values()))
        self._ms_bump_generation()
        return new_id

    def ms_update_library(
        self, library_id: int, data: dict | None = None, **kwargs: Any
    ) -> bool:
        merged = dict(data or {})
        merged.update(kwargs)
        values = self._ms_library_values(merged)
        if not values:
            return False
        values["updated_at"] = now_iso()
        assignments = ", ".join(f"{k}=?" for k in values)
        ok = self.execute(
            f"UPDATE ms_libraries SET {assignments} WHERE id=?",
            (*values.values(), int(library_id))) > 0
        if ok:
            self._ms_bump_generation()
        return ok

    def ms_delete_library(self, library_id: int) -> bool:
        library_id = int(library_id)
        with self.connection() as conn:
            item_ids = [int(r[0]) for r in conn.execute(
                "SELECT id FROM ms_items WHERE library_id=?",
                (library_id,)).fetchall()]
            for start in range(0, len(item_ids), 500):
                chunk = item_ids[start:start + 500]
                marks = ", ".join("?" for _ in chunk)
                conn.execute(
                    f"DELETE FROM ms_playstate WHERE item_id IN ({marks})", chunk)
                conn.execute(
                    f"DELETE FROM ms_subtitles WHERE item_id IN ({marks})", chunk)
            conn.execute(
                "DELETE FROM ms_items WHERE library_id=?", (library_id,))
            cur = conn.execute(
                "DELETE FROM ms_libraries WHERE id=?", (library_id,))
            deleted = int(cur.rowcount) > 0
        if deleted:
            self._ms_bump_generation()
        return deleted

    # -- ms_users / ms_tokens ---------------------------------------------
    def ms_list_users(self) -> list[dict]:
        return self.query_all("SELECT * FROM ms_users ORDER BY id")

    def ms_get_user(self, user_id: int) -> dict | None:
        return self.query_one(
            "SELECT * FROM ms_users WHERE id=?", (int(user_id),))

    def ms_get_user_by_name(self, name: str) -> dict | None:
        row = self.query_one(
            "SELECT * FROM ms_users WHERE name=?", (str(name or ""),))
        if row is None:
            row = self.query_one(
                "SELECT * FROM ms_users WHERE name=? COLLATE NOCASE",
                (str(name or ""),))
        return row

    def _ms_user_values(self, data: dict[str, Any]) -> dict[str, Any]:
        values: dict[str, Any] = {}
        if "name" in data:
            values["name"] = str(data.get("name") or "").strip()
        if "password_hash" in data:
            values["password_hash"] = str(data.get("password_hash") or "")
        elif "password" in data:
            password = str(data.get("password") or "")
            if password:
                from .settings_center import hash_password

                values["password_hash"] = hash_password(password)
            else:
                values["password_hash"] = ""
        if "is_admin" in data:
            values["is_admin"] = _to_int_flag(data.get("is_admin"))
        return values

    def ms_create_user(self, data: dict | None = None, **kwargs: Any) -> int:
        merged = dict(data or {})
        merged.update(kwargs)
        values = self._ms_user_values(merged)
        if not values.get("name"):
            raise ValueError("媒体用户名不能为空")
        if self.ms_get_user_by_name(values["name"]) is not None:
            raise ValueError(f"媒体用户已存在：{values['name']}")
        values.setdefault("password_hash", "")
        values.setdefault("is_admin", 0)
        values["created_at"] = now_iso()
        values["updated_at"] = now_iso()
        cols = ", ".join(values.keys())
        marks = ", ".join("?" for _ in values)
        return self.execute(
            f"INSERT INTO ms_users ({cols}) VALUES ({marks})",
            tuple(values.values()))

    def ms_update_user(
        self, user_id: int, data: dict | None = None, **kwargs: Any
    ) -> bool:
        merged = dict(data or {})
        merged.update(kwargs)
        values = self._ms_user_values(merged)
        if not values:
            return False
        values["updated_at"] = now_iso()
        assignments = ", ".join(f"{k}=?" for k in values)
        return self.execute(
            f"UPDATE ms_users SET {assignments} WHERE id=?",
            (*values.values(), int(user_id))) > 0

    def ms_delete_user(self, user_id: int) -> bool:
        user_id = int(user_id)
        with self.connection() as conn:
            conn.execute("DELETE FROM ms_tokens WHERE user_id=?", (user_id,))
            conn.execute("DELETE FROM ms_playstate WHERE user_id=?", (user_id,))
            cur = conn.execute("DELETE FROM ms_users WHERE id=?", (user_id,))
            deleted = int(cur.rowcount) > 0
        if deleted:
            # 该用户播放状态已级联删除：失效 ps 依赖缓存
            self._ms_bump_generation("playstate")
        return deleted

    @staticmethod
    def _ms_token_hash(raw_token: str) -> str:
        import hashlib

        return hashlib.sha256(str(raw_token or "").encode("utf-8")).hexdigest()

    def ms_create_token(self, user_id: int) -> str:
        """签发访问令牌：返回明文令牌，库中只存 sha256 哈希。"""
        import secrets

        raw = secrets.token_urlsafe(32)
        self.execute(
            "INSERT INTO ms_tokens (token_hash, user_id, created_at, last_seen) "
            "VALUES (?, ?, ?, ?)",
            (self._ms_token_hash(raw), int(user_id), now_iso(), now_iso()))
        return raw


    def ms_user_by_token(self, raw_token: str) -> dict | None:
        if not raw_token:
            return None
        token_hash = self._ms_token_hash(raw_token)
        row = self.query_one(
            "SELECT u.*, t.last_seen AS _token_last_seen FROM ms_tokens t "
            "JOIN ms_users u ON u.id=t.user_id WHERE t.token_hash=?",
            (token_hash,))
        if row is None:
            return None
        # last_seen 节流更新：60 秒内不重复写库，避免每请求一次写事务。
        last_seen = str(row.pop("_token_last_seen", "") or "")
        try:
            from datetime import datetime as _dt

            stale = True
            if last_seen:
                seen_dt = _dt.fromisoformat(last_seen)
                stale = (datetime.now(timezone.utc) - seen_dt).total_seconds() > 60
        except Exception:
            stale = True
        if stale:
            try:
                self.execute(
                    "UPDATE ms_tokens SET last_seen=? WHERE token_hash=?",
                    (now_iso(), token_hash))
            except Exception:
                pass
        return row


    # -- ms_api_keys（供外部系统调用刷新接口） ------
    def ms_create_api_key(self, name: str) -> tuple[int, str]:
        """生成 API Key：返回 (id, 明文)；库中只存 sha256 哈希，明文仅此一次。"""
        import secrets

        raw = secrets.token_urlsafe(32)
        key_id = self.execute(
            "INSERT INTO ms_api_keys (name, key_hash, created_at) "
            "VALUES (?, ?, ?)",
            (str(name or "").strip(), self._ms_token_hash(raw), now_iso()))
        return int(key_id), raw

    def ms_list_api_keys(self) -> list[dict]:
        """API Key 列表（不含哈希与明文；只列有效 Key，已吊销不展示）。"""
        return self.query_all(
            "SELECT id, name, created_at, last_used_at, revoked "
            "FROM ms_api_keys WHERE revoked=0 ORDER BY id")

    def ms_revoke_api_key(self, key_id: int) -> bool:
        # 吊销即删除记录，避免已吊销 Key 在设置页堆积。
        return self.execute(
            "DELETE FROM ms_api_keys WHERE id=?",
            (int(key_id),)) > 0

    def ms_api_key_valid(self, raw_key: str) -> dict | None:
        """校验 API Key：命中未吊销 key 时更新 last_used_at 并返回该行。"""
        if not raw_key:
            return None
        key_hash = self._ms_token_hash(raw_key)
        row = self.query_one(
            "SELECT id, name, created_at, last_used_at, revoked "
            "FROM ms_api_keys WHERE key_hash=? AND revoked=0",
            (key_hash,))
        if row is None:
            return None
        # last_used_at 节流更新：60 秒内不重复写库（同 ms_tokens 策略）。
        last_used = str(row.get("last_used_at") or "")
        stale = True
        if last_used:
            try:
                seen_dt = datetime.fromisoformat(last_used)
                stale = (datetime.now(timezone.utc)
                         - seen_dt).total_seconds() > 60
            except Exception:
                stale = True
        if stale:
            try:
                self.execute(
                    "UPDATE ms_api_keys SET last_used_at=? WHERE id=?",
                    (now_iso(), int(row["id"])))
                row["last_used_at"] = now_iso()
            except Exception:
                pass
        return row

    # -- ms_items ----------------------------------------------------------
    def _ms_item_values(self, data: dict[str, Any]) -> dict[str, Any]:
        values: dict[str, Any] = {}
        int_fields = ("library_id", "parent_id", "year", "tmdb_id",
                      "season_no", "episode_no", "runtime_ticks",
                      "intro_start_ticks", "intro_end_ticks",
                      "credits_start_ticks", "file_size", "primary_version",
                      "match_confirmed", "collection_tmdb_id",
                      "vote_count")
        for key in self._MS_ITEM_FIELDS:
            if key in ("genres_json", "keywords_json",
                       "custom_tags_json"):
                continue
            if key not in data:
                continue
            value = data.get(key)
            if key in int_fields:
                values[key] = None if value is None or value == "" else int(value)
            elif key in ("community_rating", "file_mtime"):
                values[key] = None if value is None or value == "" else float(value)
            elif key == "type":
                item_type = str(value or "movie").lower()
                values[key] = item_type if item_type in self._MS_ITEM_TYPES else "movie"
            else:
                values[key] = "" if value is None else str(value)
        if "genres" in data or "genres_json" in data:
            genres = data.get("genres", data.get("genres_json"))
            if isinstance(genres, (list, tuple)):
                values["genres_json"] = json.dumps(
                    [str(g) for g in genres if str(g)], ensure_ascii=False)
            elif isinstance(genres, str) and genres.strip():
                values["genres_json"] = genres
            else:
                values["genres_json"] = "[]"
        for json_key, alias in (("keywords_json", "keywords"),
                                ("custom_tags_json", "custom_tags")):
            if alias in data or json_key in data:
                raw = data.get(alias, data.get(json_key))
                if isinstance(raw, (list, tuple)):
                    values[json_key] = json.dumps(
                        [str(v) for v in raw if str(v).strip()],
                        ensure_ascii=False)
                elif isinstance(raw, str) and raw.strip():
                    values[json_key] = raw
                else:
                    values[json_key] = "[]"
        if values.get("runtime_ticks") is None and "runtime_ticks" in values:
            values["runtime_ticks"] = 0
        if "name" in values and not values.get("sort_name"):
            values["sort_name"] = values["name"]
        return values

    # -- 条目变更代际与计数缓存（列表/面板性能优化） --------------------
    # 代际分域（第四轮 A 续修：分组结构与播放状态解耦）：
    # - structure：分组结构（组主键/成员顺序/总数）只依赖条目与
    #   媒体流（流评分决定主版本排序），仅条目增删改、库写、流写
    #   递增；播放进度每约 10 秒上报一次，若冲掉结构缓存，分组
    #   将恒冷重建（38k 单集瘦身取数+分组在 0.4 CPU 上 1.5s+）。
    # - playstate：播放状态写递增；ps 依赖缓存（组级 ps 过滤、
    #   DatePlayed 排序、播放统计）以 (structure, playstate)
    #   组合代际判定，单独 SWR 重建，不阻塞默认列表。
    # - items（对外口径）：条目/播放状态写均递增，供列表响应
    #   短时缓存、海报墙、预热快照、库封面等外部缓存失效判定，
    #   语义保持不变（进度写后网页列表仍立即失效重组）。
    # - people：演职员写只失效演职员统计——回填逐条标记若冲掉
    #   列表缓存，海报墙缓存将永不命中。
    # - search：仅条目/人物名称相关写递增，播放状态写不触发
    #   20 万级搜索索引重建。
    def ms_items_generation(self) -> int:
        """条目数据代际号（对外口径）：条目/播放状态写操作递增。

        供网页列表响应缓存、海报墙、预热快照等外部缓存失效判定；
        分组结构缓存不用此代际（见 ms_structure_generation），
        否则播放进度上报将反复冲掉结构缓存。
        """
        self._ms_flush_pending_bumps()
        return int(getattr(self, "_ms_items_generation", 0))

    def ms_structure_generation(self) -> int:
        """分组结构代际：条目增删改、库写、媒体流写递增。

        媒体流写入影响主版本评分（真实流/分辨率），成员顺序随之
        变化，故流写必须失效结构；播放状态写不递增。
        """
        self._ms_flush_pending_bumps()
        return int(getattr(self, "_ms_structure_generation", 0))

    def ms_playstate_generation(self) -> int:
        """播放状态代际：播放状态写递增（ps 依赖缓存与结构代际组合判定）。"""
        self._ms_flush_pending_bumps()
        return int(getattr(self, "_ms_playstate_generation", 0))

    def ms_people_generation(self) -> int:
        self._ms_flush_pending_bumps()
        return int(getattr(self, "_ms_people_generation", 0))

    def ms_search_generation(self) -> int:
        """搜索索引代际：仅条目/人物名称相关写操作递增。

        播放状态写不递增（搜索索引内容与播放状态无关），避免
        播放进度上报频繁触发 20 万级索引重建。
        """
        self._ms_flush_pending_bumps()
        return int(getattr(self, "_ms_search_generation", 0))

    def _ms_flush_pending_bumps(self) -> None:
        """读代际前先落盘合并中的尾随 bump（无待落盘时零锁快路）。

        合并只省「无人观察期间」的重复递增：缓存失效判定读到
        代际时，窗口内全部写必须已反映在代际上，否则缓存会按
        新代际记账却装旧数据。读时 flush 使可观察语义与逐次
        bump 完全一致，合并收益保留在扫描/回填突发写之间
        无读者的时段（有效递增次数被读频率封顶）。
        """
        timers = getattr(self, "_ms_bump_timers", None)
        if not timers:
            return
        with self._ms_bump_lock:
            pending = list(self._ms_bump_timers.items())
            if not pending:
                return
            self._ms_bump_timers.clear()
            now = time.monotonic()
            for scope, timer in pending:
                timer.cancel()
                self._ms_bump_last[scope] = now
                self._ms_bump_generation_now(scope)

    def _ms_bump_generation_now(self, scope: str) -> None:
        """实际递增代际（调用方须持 _ms_bump_lock）。"""
        if scope == "people":
            self._ms_people_generation = self.ms_people_generation() + 1
        elif scope == "search":
            self._ms_search_generation = self.ms_search_generation() + 1
        elif scope == "playstate":
            # 播放状态写：只失效 ps 依赖缓存与对外条目代际，
            # 不动分组结构与搜索索引（进度上报不再冲掉结构缓存）
            self._ms_playstate_generation = (
                self.ms_playstate_generation() + 1)
            self._ms_items_generation = self.ms_items_generation() + 1
        elif scope == "structure":
            # 仅结构相关写（媒体流影响主版本评分、人物行增删改）：
            # 只失效分组结构，不动搜索索引与对外条目代际
            # （DTO 靠内容指纹失效，搜索索引另有 search 域）
            self._ms_structure_generation = (
                self.ms_structure_generation() + 1)
        else:
            # 条目写：结构、对外条目代际与搜索索引一并失效
            self._ms_structure_generation = (
                self.ms_structure_generation() + 1)
            self._ms_items_generation = self.ms_items_generation() + 1
            self._ms_search_generation = self.ms_search_generation() + 1

    def _ms_bump_generation(self, scope: str = "items") -> None:
        # 只递增代际号，不再清缓存：旧条目由 _ms_count_cached 以
        # stale-while-revalidate 方式先行返回并后台重建，避免
        # 数据变更后首个请求同步承担数秒的分组冷建。
        #
        # 合并去抖（B 组）：扫描/回填逐条写会在短窗口内同域 bump
        # 数十次，每次都让 SWR 缓存判定失效并触发后台重建判定。
        # 窗口内首次立即 bump，其余合并为一次尾随 bump；代际
        # getter 读前 flush 尾随（见 _ms_flush_pending_bumps），
        # 写后读的失效语义与逐次 bump 一致，不会出现「合并掉
        # 后缓存按新代际记账却装旧数据」。计数器读-改-写全程
        # 持锁，多线程 bump 不丢增量。
        window = float(getattr(self, "MS_BUMP_COALESCE_SEC", 0.5) or 0.0)
        lock = getattr(self, "_ms_bump_lock", None)
        if lock is None:  # __new__ 构造的替身对象兜底
            lock = self._ms_bump_lock = threading.RLock()
            self._ms_bump_last = {}
            self._ms_bump_timers = {}
        now = time.monotonic()
        with lock:
            last = self._ms_bump_last.get(scope)
            if window <= 0 or last is None or now - last >= window:
                timer = self._ms_bump_timers.pop(scope, None)
                if timer is not None:
                    timer.cancel()
                self._ms_bump_last[scope] = now
                self._ms_bump_generation_now(scope)
                return
            if scope in self._ms_bump_timers:
                return  # 已有尾随 bump 排队，本次并入
            delay = max(0.0, last + window - now)

            def _trailing(scope: str = scope) -> None:
                with lock:
                    self._ms_bump_timers.pop(scope, None)
                    self._ms_bump_last[scope] = time.monotonic()
                    self._ms_bump_generation_now(scope)

            timer = threading.Timer(delay, _trailing)
            timer.daemon = True
            self._ms_bump_timers[scope] = timer
            timer.start()

    def _ms_generation_for(self, scope: str) -> Any:
        if scope == "people":
            return self.ms_people_generation()
        if scope == "search":
            return self.ms_search_generation()
        if scope == "playstate":
            # ps 依赖缓存同时受结构与播放状态影响：组合代际
            return (self.ms_structure_generation(),
                    self.ms_playstate_generation())
        # "items" 域缓存（分组结构/计数/最近聚合）只依赖条目与
        # 媒体流，按结构代际判定，播放进度写不再使其失效
        return self.ms_structure_generation()

    def _ms_count_cached(self, key: Any, compute: Any,
                         scope: str = "items", swr: bool = False,
                         fresh_ttl: float = 30.0,
                         swr_ttl: float = 300.0) -> Any:
        """30 秒缓存；swr=True 时 stale-while-revalidate。

        条目记录 (写入时刻, 代际, 值)：同代际且 fresh_ttl 内
        直接命中。swr 条目（分组/聚合等重计算）在代际变化或
        超时后立即返回旧值并后台单飞重建（同键 10 秒内至多
        一次），旧值年龄超过 swr_ttl 才同步重算；非 swr 条目
        保持原语义（代际变化即同步重算，计数类数据不容滞后）。

        fresh_ttl/swr_ttl 可放宽：输入全部由代际覆盖的条目
        （分组结构/最近聚合序）无变更时不必每 30 秒重建一次
        与前台抢 CPU，代际变化仍立即走 SWR 重建路径。
        """
        import threading as _threading
        import time as _time

        cache = getattr(self, "_ms_count_cache", None)
        if not isinstance(cache, dict):
            cache = {}
            self._ms_count_cache = cache
        full_key = (scope, key)
        generation = self._ms_generation_for(scope)
        now = _time.monotonic()
        hit = cache.get(full_key)
        if hit is not None:
            hit_ts, hit_gen, hit_value = hit
            if hit_gen == generation and now - hit_ts < fresh_ttl:
                return hit_value
            if swr and now - hit_ts < swr_ttl:
                event = self._ms_schedule_cache_refresh(
                    full_key, compute, scope, now)
                # 有界等待：小库重建数毫秒内完成则直接给新值，
                # 大库重建数秒则超时返回旧值（不阻塞首击）。
                if event is not None and event.wait(0.05):
                    fresh = cache.get(full_key)
                    if fresh is not None and fresh[1] == generation:
                        return fresh[2]
                return hit_value
        # 冷计算单飞：同键并发冷算只跑一份，其余线程等在建结果
        # （预热后台构建与首搜/首击撞车时不再重复全量计算、双倍
        # 抢 CPU 与 DB 锁）。构建者异常时等待者接力成为构建者。
        builds = getattr(self, "_ms_cold_builds", None)
        if not isinstance(builds, dict):
            builds = {}
            self._ms_cold_builds = builds
        build_lock = getattr(self, "_ms_cold_build_lock", None)
        if build_lock is None:
            build_lock = _threading.Lock()
            self._ms_cold_build_lock = build_lock
        for _attempt in range(3):
            with build_lock:
                event = builds.get(full_key)
                if event is None:
                    event = _threading.Event()
                    builds[full_key] = event
                    builder = True
                else:
                    builder = False
            if builder:
                try:
                    value = compute()
                    if len(cache) > 256:
                        cache.clear()
                    cache[full_key] = (_time.monotonic(), generation, value)
                    return value
                finally:
                    with build_lock:
                        builds.pop(full_key, None)
                    event.set()
            if not event.wait(timeout=120.0):
                break  # 构建异常久未完成：兜底自建（旧行为）
            if cache.get(full_key) is not None:
                # 已有在建结果：回主路径按新鲜/SWR 语义取用
                return self._ms_count_cached(
                    key, compute, scope=scope, swr=swr,
                    fresh_ttl=fresh_ttl, swr_ttl=swr_ttl)
        value = compute()
        if len(cache) > 256:
            cache.clear()
        cache[full_key] = (_time.monotonic(), generation, value)
        return value

    def _ms_schedule_cache_refresh(
            self, full_key: Any, compute: Any, scope: str,
            now: float) -> Any:
        """后台单飞重建缓存条目（同键 10 秒节流），返回完成事件。"""
        import threading as _threading
        import time as _time

        refreshing = getattr(self, "_ms_cache_refreshing", None)
        if not isinstance(refreshing, dict):
            refreshing = {}
            self._ms_cache_refreshing = refreshing
        lock = getattr(self, "_ms_cache_refresh_lock", None)
        if lock is None:
            lock = _threading.Lock()
            self._ms_cache_refresh_lock = lock
        with lock:
            last, event = refreshing.get(full_key, (0.0, None))
            if now - last < 10.0:
                return event
            event = _threading.Event()
            refreshing[full_key] = (now, event)

        def _run() -> None:
            try:
                value = compute()
                cache = getattr(self, "_ms_count_cache", None)
                if isinstance(cache, dict):
                    cache[full_key] = (
                        _time.monotonic(),
                        self._ms_generation_for(scope), value)
            except Exception:
                pass
            finally:
                event.set()

        _threading.Thread(
            target=_run, name="ms-cache-refresh", daemon=True).start()
        return event

    def ms_item_counts(self) -> dict[str, int]:
        """按 type 统计媒体条目数（Emby Items/Counts 用）。"""
        def _compute() -> dict[str, int]:
            with self.connection() as conn:
                rows = conn.execute(
                    "SELECT type, COUNT(*) AS n FROM ms_items GROUP BY type"
                ).fetchall()
            return {str(r["type"]): int(r["n"]) for r in rows}

        return dict(self._ms_count_cached("item_counts", _compute))

    def ms_get_item(self, item_id: int) -> dict | None:
        return self.query_one(
            "SELECT * FROM ms_items WHERE id=?", (int(item_id),))

    def ms_find_item_by_path(self, library_id: int, path: str) -> dict | None:
        return self.query_one(
            "SELECT * FROM ms_items WHERE library_id=? AND path=?",
            (int(library_id), str(path or "")))

    def ms_find_item_by_tmdb(
        self, library_id: int, tmdb_id: int, item_type: str,
        season_no: int | None = None, episode_no: int | None = None,
    ) -> dict | None:
        sql = ("SELECT * FROM ms_items WHERE library_id=? AND tmdb_id=? "
               "AND type=?")
        params: list[Any] = [int(library_id), int(tmdb_id), str(item_type)]
        if season_no is not None:
            sql += " AND season_no=?"
            params.append(int(season_no))
        if episode_no is not None:
            sql += " AND episode_no=?"
            params.append(int(episode_no))
        return self.query_one(sql + " ORDER BY id LIMIT 1", tuple(params))

    @staticmethod
    def _ms_strip_locked(existing: dict | None, updates: dict) -> dict:
        """字段锁定：扫描/upsert 不得覆盖锁定字段（编辑端点绕过）。"""
        if not existing:
            return updates
        from .mediaserver.metadata import locked_columns

        locked = locked_columns(existing.get("locked_fields_json"))
        if not locked:
            return updates
        return {k: v for k, v in updates.items() if k not in locked}

    def ms_upsert_item(self, data: dict | None = None, **kwargs: Any) -> int:
        """按 (library_id, path) 唯一键 upsert 单个条目，返回条目 id。

        更新时保留 added_at；path 为空时退化为直接插入（调用方应保证
        可播放条目与剧/季条目都有路径）。
        """
        merged = dict(data or {})
        merged.update(kwargs)
        bypass_locks = bool(merged.pop("_bypass_locks", False))
        values = self._ms_item_values(merged)
        values.setdefault("library_id", None)
        values.setdefault("type", "movie")
        values.setdefault("path", "")
        existing = None
        if values.get("path"):
            existing = self.ms_find_item_by_path(
                int(values.get("library_id") or 0), str(values["path"]))
        if existing is None:
            values["added_at"] = str(merged.get("added_at") or now_iso())
            values["updated_at"] = now_iso()
            cols = ", ".join(values.keys())
            marks = ", ".join("?" for _ in values)
            new_id = self.execute(
                f"INSERT INTO ms_items ({cols}) VALUES ({marks})",
                tuple(values.values()))
            self._ms_bump_generation()
            return new_id
        item_id = int(existing["id"])
        updates = {k: v for k, v in values.items()
                   if k not in ("library_id", "path")}
        if not bypass_locks:
            updates = self._ms_strip_locked(existing, updates)
        if updates:
            updates["updated_at"] = now_iso()
            assignments = ", ".join(f"{k}=?" for k in updates)
            self.execute(
                f"UPDATE ms_items SET {assignments} WHERE id=?",
                (*updates.values(), item_id))
            self._ms_bump_generation()
        return item_id

    def ms_upsert_items_batch(self, items: list[dict]) -> list[int]:
        """批量 upsert（单事务）：返回与输入等长的 id 列表。

        先按 (library_id, path) 批量查存量，字段无变化的行不写库
        （增量扫描快路径），新增走 executemany 插入、变化走批量更新，
        避免逐条事务的 O(n) 次提交。
        """
        if not items:
            return []
        prepared = [self._ms_item_values(dict(item)) for item in items]
        result: list[int] = [0] * len(prepared)
        with self.connection() as conn:
            # 按库分组批量查存量
            by_library: dict[int, list[int]] = {}
            for idx, values in enumerate(prepared):
                by_library.setdefault(int(values.get("library_id") or 0), []).append(idx)
            existing_by_key: dict[tuple[int, str], dict] = {}
            for library_id, idxs in by_library.items():
                paths = [str(prepared[i].get("path") or "") for i in idxs
                         if prepared[i].get("path")]
                for start in range(0, len(paths), 400):
                    chunk = paths[start:start + 400]
                    marks = ", ".join("?" for _ in chunk)
                    rows = conn.execute(
                        f"SELECT * FROM ms_items WHERE library_id=? "
                        f"AND path IN ({marks})",
                        (library_id, *chunk)).fetchall()
                    for row in rows:
                        existing_by_key[(library_id, str(row["path"]))] = dict(row)
            inserts: list[tuple[int, dict]] = []
            updates: list[tuple[int, dict]] = []
            tmdb_changed_ids: list[int] = []
            aliases: dict[int, int] = {}
            pending_keys: dict[tuple[int, str], int] = {}
            for idx, values in enumerate(prepared):
                key = (int(values.get("library_id") or 0),
                       str(values.get("path") or ""))
                existing = existing_by_key.get(key) if key[1] else None
                if existing is None:
                    if key[1] and key in pending_keys:
                        # 同批重复 path：复用先行插入的 id
                        aliases[idx] = pending_keys[key]
                        continue
                    if key[1]:
                        pending_keys[key] = idx
                    inserts.append((idx, values))
                    continue
                result[idx] = int(existing["id"])
                changed = {
                    k: v for k, v in values.items()
                    if k not in ("library_id", "path")
                    and existing.get(k) != v
                }
                changed = self._ms_strip_locked(existing, changed)
                if "tmdb_id" in changed:
                    # tmdb 识别变化：旧演职员链接失效，待重拉 credits
                    changed["people_fetched_at"] = None
                    tmdb_changed_ids.append(int(existing["id"]))
                if changed:
                    updates.append((int(existing["id"]), changed))
            now = now_iso()
            for idx, values in inserts:
                row = dict(values)
                row.setdefault("added_at", now)
                row["updated_at"] = now
                cols = ", ".join(row.keys())
                marks = ", ".join("?" for _ in row)
                cur = conn.execute(
                    f"INSERT INTO ms_items ({cols}) VALUES ({marks})",
                    tuple(row.values()))
                result[idx] = int(cur.lastrowid or 0)
                # 同批重复 path：后续同键条目复用刚插入的 id
                key = (int(values.get("library_id") or 0),
                       str(values.get("path") or ""))
                if key[1]:
                    existing_by_key[key] = {"id": result[idx], **row}
            for item_id, changed in updates:
                changed = dict(changed)
                changed["updated_at"] = now
                assignments = ", ".join(f"{k}=?" for k in changed)
                conn.execute(
                    f"UPDATE ms_items SET {assignments} WHERE id=?",
                    (*changed.values(), item_id))
            if tmdb_changed_ids:
                marks = ", ".join("?" for _ in tmdb_changed_ids)
                conn.execute(
                    f"DELETE FROM ms_item_people WHERE item_id IN ({marks})",
                    tuple(tmdb_changed_ids))
            for alias_idx, first_idx in aliases.items():
                result[alias_idx] = result[first_idx]
        if inserts or updates:
            self._ms_bump_generation()
        return result

    def ms_update_item(
        self, item_id: int, data: dict | None = None, **kwargs: Any
    ) -> bool:
        merged = dict(data or {})
        merged.update(kwargs)
        values = self._ms_item_values(merged)
        if not values:
            return False
        values["updated_at"] = now_iso()
        assignments = ", ".join(f"{k}=?" for k in values)
        ok = self.execute(
            f"UPDATE ms_items SET {assignments} WHERE id=?",
            (*values.values(), int(item_id))) > 0
        if ok:
            self._ms_bump_generation()
        return ok

    def ms_update_item_runtime(
        self, item_id: int, runtime_ticks: int, probed_at: str | None = None
    ) -> bool:
        return self.execute(
            "UPDATE ms_items SET runtime_ticks=?, runtime_probed_at=?, "
            "updated_at=? WHERE id=?",
            (int(runtime_ticks or 0), probed_at or now_iso(), now_iso(),
             int(item_id))) > 0

    # -- ms people（演职员） -------------------------------------------------
    _MS_PERSON_KINDS = ("Actor", "Director", "Writer", "Creator", "Producer")

    def ms_upsert_person(
        self, tmdb_id: int, name: str, poster_path: str = "",
        overview: str = "",
    ) -> int:
        """按 TMDB 人物 id upsert 人物条目（type='person'），返回条目 id。

        同一 TMDB 人物跨作品共用一行；poster_path/overview 非空时
        才覆盖（避免无头像的后到作品清掉已有头像）。
        """
        tmdb_id = int(tmdb_id or 0)
        existing = None
        if tmdb_id:
            existing = self.query_one(
                "SELECT * FROM ms_items WHERE type='person' AND tmdb_id=? "
                "ORDER BY id LIMIT 1", (tmdb_id,))
        now = now_iso()
        if existing is None:
            new_id = self.execute(
                "INSERT INTO ms_items (library_id, parent_id, type, name, "
                "sort_name, tmdb_id, overview, poster_path, path, "
                "added_at, updated_at) VALUES (NULL, NULL, 'person', "
                "?, ?, ?, ?, ?, ?, ?, ?)",
                (str(name or ""), str(name or ""), tmdb_id or None,
                 str(overview or ""), str(poster_path or ""),
                 f"tmdb-person-{tmdb_id}" if tmdb_id else "", now, now))
            self._ms_bump_generation("people")
            self._ms_bump_generation("search")
            # 人物行同为 ms_items 行：分组结构（含人物列表）随之失效
            self._ms_bump_generation("structure")
            return new_id
        person_id = int(existing["id"])
        updates: dict[str, Any] = {"updated_at": now}
        if name and str(existing.get("name") or "") != str(name):
            updates["name"] = str(name)
            updates["sort_name"] = str(name)
        if poster_path and str(existing.get("poster_path") or "") != str(
                poster_path):
            updates["poster_path"] = str(poster_path)
        if overview and str(existing.get("overview") or "") != str(overview):
            updates["overview"] = str(overview)
        if len(updates) > 1:
            assignments = ", ".join(f"{k}=?" for k in updates)
            self.execute(
                f"UPDATE ms_items SET {assignments} WHERE id=?",
                (*updates.values(), person_id))
            self._ms_bump_generation("people")
            self._ms_bump_generation("search")
            self._ms_bump_generation("structure")
        return person_id

    def ms_set_item_people(
        self, item_id: int, people: Sequence[dict[str, Any]]
    ) -> int:
        """整体替换条目的演职员链接（重扫/tmdb 变化时刷新），返回链接数。

        people 元素：{person_id, role, kind, sort_order}。空列表
        表示清空（credits 成功但无人时）。
        """
        item_id = int(item_id)
        rows: list[tuple[int, int, str, str, int]] = []
        seen: set[tuple[int, str, str]] = set()
        for entry in people or []:
            person_id = int(entry.get("person_id") or 0)
            if not person_id:
                continue
            kind = str(entry.get("kind") or "Actor")
            if kind not in self._MS_PERSON_KINDS:
                kind = "Actor"
            role = str(entry.get("role") or "")
            key = (person_id, kind, role)
            if key in seen:
                continue
            seen.add(key)
            rows.append((item_id, person_id, role, kind,
                         int(entry.get("sort_order") or 0)))
        with self.connection() as conn:
            conn.execute(
                "DELETE FROM ms_item_people WHERE item_id=?", (item_id,))
            if rows:
                conn.executemany(
                    "INSERT OR IGNORE INTO ms_item_people "
                    "(item_id, person_id, role, kind, sort_order) "
                    "VALUES (?, ?, ?, ?, ?)", rows)
        self._ms_bump_generation("people")
        return len(rows)

    # 演职员查询必须以链接表 item_id 索引驱动：无统计信息时
    # SQLite 规划器会改以 ms_items type 索引扫描全部人物
    # （15 万级）逐个探链接表，单查约 100ms；INDEXED BY +
    # CROSS JOIN 钉死驱动顺序后约 0.3ms。
    _MS_PEOPLE_SELECT = (
        "SELECT p.id AS person_id, p.name AS name, "
        "p.tmdb_id AS tmdb_id, p.poster_path AS poster_path, "
        "p.updated_at AS person_updated_at, "
        "l.role AS role, l.kind AS kind, l.sort_order AS sort_order "
        "FROM ms_item_people l INDEXED BY idx_ms_item_people_item "
        "CROSS JOIN ms_items p ON p.id=l.person_id ")

    def ms_get_item_people(self, item_id: int) -> list[dict]:
        """条目自身演职员（按 sort_order），含人物姓名/头像/tmdb_id。"""
        return self.query_all(
            self._MS_PEOPLE_SELECT
            + "WHERE l.item_id=? AND p.type='person' "
            "ORDER BY l.sort_order, l.kind, p.name",
            (int(item_id),))

    def ms_get_item_people_batch(
        self, item_ids: Sequence[int]
    ) -> dict[int, list[dict]]:
        """多条目演职员一次查回：{item_id: people}（口径同单查）。"""
        clean = sorted({int(i) for i in item_ids or [] if i})
        result: dict[int, list[dict]] = {i: [] for i in clean}
        if not clean:
            return result
        for start in range(0, len(clean), 500):
            chunk = clean[start:start + 500]
            marks = ", ".join("?" for _ in chunk)
            rows = self.query_all(
                "SELECT l.item_id AS owner_id, p.id AS person_id, "
                "p.name AS name, p.tmdb_id AS tmdb_id, "
                "p.poster_path AS poster_path, "
                "p.updated_at AS person_updated_at, "
                "l.role AS role, l.kind AS kind, "
                "l.sort_order AS sort_order "
                "FROM ms_item_people l INDEXED BY idx_ms_item_people_item "
                "CROSS JOIN ms_items p ON p.id=l.person_id "
                f"WHERE l.item_id IN ({marks}) AND p.type='person' "
                "ORDER BY l.item_id, l.sort_order, l.kind, p.name",
                tuple(chunk))
            for row in rows:
                owner = int(row.pop("owner_id"))
                if owner in result:
                    result[owner].append(row)
        return result

    def ms_effective_people_batch(
        self, items: Sequence[dict]
    ) -> dict[int, list[dict]]:
        """批量有效演职员（与 ms_get_item_people_effective 同口径）。

        items 为含 id/parent_id/type 的行；单集/季无自身链接时
        继承最近祖先（季->剧集）。全程 3 次查询：父级链瘦身
        查询、链接存在性、演职员批量查询，同剧多集只查一次
        剧集演职员。返回 {item_id: people}，仅含可带 People
        的类型（movie/series/season/episode）。
        """
        targets = [
            it for it in items or []
            if str(it.get("type")) in ("movie", "series", "season",
                                       "episode")]
        if not targets:
            return {}
        known: dict[int, dict] = {
            int(it["id"]): it for it in targets}
        frontier = dict(known)
        for _depth in range(3):
            parent_ids = {
                int(it["parent_id"]) for it in frontier.values()
                if it.get("parent_id")
                and str(it.get("type")) in ("episode", "season")}
            parent_ids -= set(known)
            if not parent_ids:
                break
            marks = ", ".join("?" for _ in parent_ids)
            rows = self.query_all(
                "SELECT id, parent_id, type FROM ms_items "
                f"WHERE id IN ({marks})", tuple(sorted(parent_ids)))
            frontier = {int(r["id"]): r for r in rows}
            known.update(frontier)
        chain: dict[int, list[int]] = {}
        for it in targets:
            ids = [int(it["id"])]
            current = it
            for _depth in range(3):
                pid = current.get("parent_id")
                if not pid or str(current.get("type")) not in (
                        "episode", "season"):
                    break
                ids.append(int(pid))
                parent = known.get(int(pid))
                if parent is None:
                    break
                current = parent
            chain[int(it["id"])] = ids
        all_ids = sorted({i for ids in chain.values() for i in ids})
        marks = ", ".join("?" for _ in all_ids)
        linked = {
            int(r["item_id"]) for r in self.query_all(
                "SELECT DISTINCT item_id FROM ms_item_people "
                f"WHERE item_id IN ({marks})", tuple(all_ids))}
        owners = {
            item_id: next((i for i in ids if i in linked), None)
            for item_id, ids in chain.items()}
        owner_people = self.ms_get_item_people_batch(
            sorted({o for o in owners.values() if o is not None}))
        return {
            item_id: (owner_people.get(owner, [])
                      if owner is not None else [])
            for item_id, owner in owners.items()}

    def ms_get_item_people_effective(self, item_id: int) -> list[dict]:
        """条目有效演职员：单集/季无自身链接时继承所属剧集。

        继承链 episode -> season -> series。递归 CTE 一次求出
        祖先链，再取最近一个有链接的祖先的人物（共 2 次查询，
        旧实现逐级查人物+父级最多 8 次）。
        """
        row = self.query_one(
            "WITH RECURSIVE chain(id, parent_id, depth) AS ("
            "SELECT id, parent_id, 0 FROM ms_items WHERE id=? "
            "UNION ALL SELECT i.id, i.parent_id, c.depth+1 "
            "FROM ms_items i JOIN chain c ON i.id=c.parent_id "
            "WHERE c.depth < 3) "
            "SELECT c.id AS owner_id FROM chain c "
            "WHERE EXISTS (SELECT 1 FROM ms_item_people l "
            "WHERE l.item_id=c.id) "
            "ORDER BY c.depth LIMIT 1",
            (int(item_id),))
        if row is None:
            return []
        return self.ms_get_item_people(int(row["owner_id"]))

    def ms_query_people(
        self, search: str | None = None, start: int = 0,
        limit: int | None = 100,
    ) -> tuple[list[dict], int]:
        """人物分页查询（/Persons 用），返回 (rows, total)。

        带搜索词时走内存搜索索引（相关性排序，含拼音首字母），
        避免对 15 万人物行做 LIKE 全表扫描。
        """
        if search:
            page_limit = 10000 if limit is None else max(0, int(limit))
            page_start = max(0, int(start or 0))
            ids, total = self._ms_search_top_ids(
                str(search), types=["person"],
                need=page_start + page_limit)
            page_ids = ids[page_start:page_start + page_limit]
            if not page_ids:
                return [], total
            marks = ", ".join("?" for _ in page_ids)
            rows = self.query_all(
                f"SELECT * FROM ms_items WHERE id IN ({marks})",
                tuple(page_ids))
            by_id = {int(r["id"]): r for r in rows}
            return [by_id[i] for i in page_ids if i in by_id], total
        where = ["type='person'"]
        params: list[Any] = []
        where_sql = " WHERE " + " AND ".join(where)
        total_row = self.query_one(
            "SELECT COUNT(*) AS c FROM ms_items" + where_sql, tuple(params))
        total = int((total_row or {}).get("c") or 0)
        page_limit = 10000 if limit is None else max(0, int(limit))
        rows = self.query_all(
            "SELECT * FROM ms_items" + where_sql
            + " ORDER BY sort_name COLLATE NOCASE, id LIMIT ? OFFSET ?",
            (*params, page_limit, max(0, int(start or 0))))
        return rows, total

    def ms_person_items(self, person_id: int) -> list[dict]:
        """人物参演/参与的作品条目（电影/剧集，去重按名排序）。"""
        # 以链接表 person_id 索引驱动（防规划器改扫作品表）
        return self.query_all(
            "SELECT i.*, "
            "GROUP_CONCAT(DISTINCT NULLIF(l.role, '')) AS person_role, "
            "GROUP_CONCAT(DISTINCT l.kind) AS person_kind "
            "FROM ms_item_people l "
            "INDEXED BY idx_ms_item_people_person "
            "CROSS JOIN ms_items i ON i.id=l.item_id "
            "WHERE l.person_id=? "
            "AND i.type IN ('movie', 'series') "
            "GROUP BY i.id ORDER BY i.sort_name COLLATE NOCASE, i.id",
            (int(person_id),))

    def ms_people_backfill_candidates(
        self, limit: int = 50, after_id: int = 0
    ) -> list[dict]:
        """待回填演职员的电影/剧集条目（有 tmdb_id 且未标记已拉取）。"""
        return self.query_all(
            "SELECT id, type, tmdb_id, name FROM ms_items "
            "WHERE type IN ('movie', 'series') AND tmdb_id IS NOT NULL "
            "AND tmdb_id > 0 AND (people_fetched_at IS NULL "
            "OR people_fetched_at='') AND id > ? "
            "ORDER BY id LIMIT ?",
            (int(after_id or 0), max(1, int(limit or 50))))

    def ms_mark_people_fetched(
        self, item_id: int, fetched_at: str | None = None
    ) -> bool:
        ok = self.execute(
            "UPDATE ms_items SET people_fetched_at=?, updated_at=? "
            "WHERE id=?",
            (fetched_at or now_iso(), now_iso(), int(item_id))) > 0
        if ok:
            self._ms_bump_generation("people")
        return ok

    def ms_people_stats(self) -> dict[str, int]:
        """演职员回填进度统计：作品总数/已拉取/待拉取/人物数/链接数。

        30 秒缓存：面板轮询与状态接口高频调用，全表 SUM 只算一次。
        """
        # 30 秒缓存随 people 代际失效：分项 COUNT 走索引，
        # 回填期间每轮轮询至多重算一次（毫秒级）。
        return dict(self._ms_count_cached(
            "people_stats", self._ms_people_stats_compute,
            scope="people"))

    def _ms_people_stats_compute(self) -> dict[str, int]:
        # 分项 COUNT 走 type/tmdb 索引，避免全表 SUM(CASE) 扫描
        def _count(sql: str) -> int:
            row = self.query_one(sql) or {}
            return int(row.get("c") or 0)

        works = _count(
            "SELECT COUNT(*) AS c FROM ms_items "
            "WHERE type IN ('movie','series') AND tmdb_id > 0")
        fetched = _count(
            "SELECT COUNT(*) AS c FROM ms_items "
            "WHERE type IN ('movie','series') AND tmdb_id > 0 "
            "AND people_fetched_at IS NOT NULL AND people_fetched_at != ''")
        return {
            "works": works,
            "fetched": fetched,
            "pending": max(works - fetched, 0),
            "people": _count(
                "SELECT COUNT(*) AS c FROM ms_items WHERE type='person'"),
            "links": _count("SELECT COUNT(*) AS c FROM ms_item_people"),
        }

    # -- 合集 / 回填 / 人物资料 / 自定义标签（第 4 批） --------------------
    def ms_upsert_collection(
        self, tmdb_id: int, name: str, overview: str = "",
        poster_path: str = "", backdrop_path: str = "",
    ) -> int:
        """按 TMDB 合集 id upsert 合集条目（type='boxset'），返回 id。

        与人物同理复用 ms_items（library_id 为 NULL）；非空字段
        才覆盖，避免后到成员清掉已有海报/简介。
        """
        tmdb_id = int(tmdb_id or 0)
        if not tmdb_id:
            return 0
        existing = self.query_one(
            "SELECT * FROM ms_items WHERE type='boxset' AND tmdb_id=? "
            "ORDER BY id LIMIT 1", (tmdb_id,))
        now = now_iso()
        if existing is None:
            new_id = self.execute(
                "INSERT INTO ms_items (library_id, parent_id, type, name, "
                "sort_name, tmdb_id, overview, poster_path, "
                "backdrop_path, path, added_at, updated_at) VALUES "
                "(NULL, NULL, 'boxset', ?, ?, ?, ?, ?, ?, ?, ?, ?)",
                (str(name or ""), str(name or ""), tmdb_id,
                 str(overview or ""), str(poster_path or ""),
                 str(backdrop_path or ""),
                 f"tmdb-collection-{tmdb_id}", now, now))
            self._ms_bump_generation()
            return new_id
        boxset_id = int(existing["id"])
        updates: dict[str, Any] = {}
        for key, value in (("name", name), ("overview", overview),
                           ("poster_path", poster_path),
                           ("backdrop_path", backdrop_path)):
            if value and str(existing.get(key) or "") != str(value):
                updates[key] = str(value)
        if "name" in updates:
            updates["sort_name"] = updates["name"]
        if updates:
            updates["updated_at"] = now
            assignments = ", ".join(f"{k}=?" for k in updates)
            self.execute(
                f"UPDATE ms_items SET {assignments} WHERE id=?",
                (*updates.values(), boxset_id))
            self._ms_bump_generation()
        return boxset_id

    def ms_get_boxset_by_tmdb(
            self, collection_tmdb_id: int) -> dict | None:
        """按 TMDB 合集 id 直查 boxset 行（type+tmdb_id 索引命中）。"""
        return self.query_one(
            "SELECT * FROM ms_items WHERE type='boxset' AND tmdb_id=? "
            "ORDER BY id LIMIT 1", (int(collection_tmdb_id),))

    def ms_list_collections(
        self, start: int = 0, limit: int | None = 200,
    ) -> tuple[list[dict], int]:
        """合集列表（含成员计数）：只列至少有一部本地成员的合集。

        member_count 按不同 tmdb_id 计（多版本同片只算一部），
        item_count 为成员行数。按名称排序分页。
        """
        rows = self.query_all(
            "SELECT b.*, "
            "COUNT(DISTINCT m.tmdb_id) AS member_count, "
            "COUNT(m.id) AS item_count, "
            "MIN(m.year) AS first_year, MAX(m.year) AS last_year "
            "FROM ms_items b "
            "JOIN ms_items m ON m.collection_tmdb_id=b.tmdb_id "
            "AND m.type='movie' "
            "WHERE b.type='boxset' "
            "GROUP BY b.id HAVING member_count > 0 "
            "ORDER BY b.sort_name COLLATE NOCASE, b.id")
        total = len(rows)
        page_limit = 10000 if limit is None else max(0, int(limit))
        return rows[max(0, int(start or 0)):
                    max(0, int(start or 0)) + page_limit], total

    def ms_collection_items(
        self, collection_tmdb_id: int,
    ) -> list[dict]:
        """合集成员电影行（按年份/名称；多版本分组由调用方做）。"""
        return self.query_all(
            "SELECT * FROM ms_items WHERE collection_tmdb_id=? "
            "AND type='movie' "
            "ORDER BY COALESCE(year, 9999), sort_name COLLATE NOCASE, id",
            (int(collection_tmdb_id),))

    def ms_metadata_backfill_candidates(
        self, limit: int = 50, after_id: int = 0
    ) -> list[dict]:
        """待一趟回填的电影/剧集（有 tmdb_id 且未标记回填）。"""
        return self.query_all(
            "SELECT id, type, tmdb_id, name, people_fetched_at "
            "FROM ms_items "
            "WHERE type IN ('movie', 'series') AND tmdb_id IS NOT NULL "
            "AND tmdb_id > 0 AND (metadata_backfilled_at IS NULL "
            "OR metadata_backfilled_at='') AND id > ? "
            # 电影优先：合集只来自电影，先出合集再补剧集
            "ORDER BY (type='series'), id LIMIT ?",
            (int(after_id or 0), max(1, int(limit or 50))))

    def ms_mark_metadata_backfilled(
        self, item_id: int, fetched_at: str | None = None
    ) -> bool:
        return self.execute(
            "UPDATE ms_items SET metadata_backfilled_at=?, "
            "updated_at=? WHERE id=?",
            (fetched_at or now_iso(), now_iso(), int(item_id))) > 0

    def ms_metadata_backfill_stats(self) -> dict[str, int]:
        def _count(sql: str) -> int:
            row = self.query_one(sql) or {}
            return int(row.get("c") or 0)

        works = _count(
            "SELECT COUNT(*) AS c FROM ms_items "
            "WHERE type IN ('movie','series') AND tmdb_id > 0")
        done = _count(
            "SELECT COUNT(*) AS c FROM ms_items "
            "WHERE type IN ('movie','series') AND tmdb_id > 0 "
            "AND metadata_backfilled_at IS NOT NULL "
            "AND metadata_backfilled_at != ''")
        return {
            "works": works, "done": done,
            "pending": max(works - done, 0),
            "collections": _count(
                "SELECT COUNT(*) AS c FROM ms_items "
                "WHERE type='boxset'"),
            "in_collection": _count(
                "SELECT COUNT(*) AS c FROM ms_items "
                "WHERE type='movie' AND collection_tmdb_id > 0"),
            "people_pending": _count(
                "SELECT COUNT(*) AS c FROM ms_items "
                "WHERE type='person' AND tmdb_id > 0 AND "
                "(person_meta_fetched_at IS NULL "
                "OR person_meta_fetched_at='')"),
        }

    def ms_person_detail_candidates(
        self, limit: int = 50, after_id: int = 0,
        avatar_retry_before: str = "",
    ) -> list[dict]:
        """待补人物资料/头像重试的人物行。

        未拉过资料的优先；已拉过但仍无头像且上次拉取早于
        avatar_retry_before（ISO）时重试头像（TMDB 后补头像）。
        """
        return self.query_all(
            "SELECT id, tmdb_id, name, poster_path, overview, "
            "person_meta_fetched_at FROM ms_items "
            "WHERE type='person' AND tmdb_id IS NOT NULL "
            "AND tmdb_id > 0 AND id > ? AND ("
            "person_meta_fetched_at IS NULL "
            "OR person_meta_fetched_at='' "
            "OR ((poster_path IS NULL OR poster_path='') "
            "AND person_meta_fetched_at < ?)) "
            "ORDER BY id LIMIT ?",
            (int(after_id or 0), str(avatar_retry_before or ""),
             max(1, int(limit or 50))))

    def ms_update_person_detail(
        self, person_id: int, *, overview: str = "",
        poster_path: str = "", birthday: str = "",
        deathday: str = "", place_of_birth: str = "",
        department: str = "", fetched_at: str | None = None,
    ) -> bool:
        """写人物资料并标记拉取时刻；非空字段才覆盖存量。"""
        existing = self.ms_get_item(int(person_id))
        if existing is None:
            return False
        updates: dict[str, Any] = {
            "person_meta_fetched_at": fetched_at or now_iso(),
            "updated_at": now_iso(),
        }
        for key, value in (
                ("overview", overview), ("poster_path", poster_path),
                ("person_birthday", birthday),
                ("person_deathday", deathday),
                ("person_place_of_birth", place_of_birth),
                ("person_department", department)):
            if value and str(existing.get(key) or "") != str(value):
                updates[key] = str(value)
        assignments = ", ".join(f"{k}=?" for k in updates)
        ok = self.execute(
            f"UPDATE ms_items SET {assignments} WHERE id=?",
            (*updates.values(), int(person_id))) > 0
        if ok:
            self._ms_bump_generation("people")
        return ok

    def ms_set_custom_tags(
        self, item_id: int, tags: Sequence[str]
    ) -> list[str] | None:
        """整体替换条目自定义标签（去重/截断），返回落库标签。"""
        clean: list[str] = []
        for tag in tags or []:
            text = str(tag or "").strip()[:32]
            if text and text not in clean:
                clean.append(text)
            if len(clean) >= 20:
                break
        ok = self.execute(
            "UPDATE ms_items SET custom_tags_json=?, updated_at=? "
            "WHERE id=?",
            (json.dumps(clean, ensure_ascii=False), now_iso(),
             int(item_id))) > 0
        if not ok:
            return None
        self._ms_bump_generation()
        return clean

    def ms_home_carousel_pool(
        self, limit: int = 300, user_id: int | None = None
    ) -> list[dict]:
        """首页轮播候选池：有背景图的电影/剧集，按评分取前 N。

        只取顶层条目并带播放状态（冷却判定）；日种子挑选在
        网页层做，池子稳定排序保证同日结果可复现。
        """
        return self.query_all(
            "SELECT i.*, ps.played AS ps_played, "
            "ps.last_played_at AS ps_last_played_at, "
            "ps.position_ticks AS ps_position_ticks "
            "FROM ms_items i "
            "LEFT JOIN ms_playstate ps ON ps.item_id=i.id "
            "AND ps.user_id=? "
            "WHERE i.type IN ('movie', 'series') "
            "AND i.parent_id IS NULL "
            "AND i.backdrop_path IS NOT NULL AND i.backdrop_path != '' "
            "ORDER BY COALESCE(i.community_rating, 0) DESC, "
            "COALESCE(i.vote_count, 0) DESC, i.id "
            "LIMIT ?",
            (int(user_id) if user_id is not None else -1,
             max(1, int(limit or 300))))

    def ms_count_items(
        self, library_id: int | None = None, item_type: str | None = None
    ) -> int:
        def _compute() -> int:
            sql = "SELECT COUNT(*) AS c FROM ms_items WHERE 1=1"
            params: list[Any] = []
            if library_id is not None:
                sql += " AND library_id=?"
                params.append(int(library_id))
            if item_type:
                sql += " AND type=?"
                params.append(str(item_type))
            row = self.query_one(sql, tuple(params))
            return int((row or {}).get("c") or 0)

        return int(self._ms_count_cached(
            ("count_items", library_id, item_type), _compute))

    def ms_library_top_count(self, library_id: int) -> int:
        """库顶层条目数（parent_id IS NULL 且非人物，与
        ms_query_items(library_id) 非递归口径一致），30 秒+代际缓存。"""
        def _compute() -> int:
            row = self.query_one(
                "SELECT COUNT(*) AS c FROM ms_items "
                "WHERE library_id=? AND parent_id IS NULL "
                "AND type != 'person'", (int(library_id),))
            return int((row or {}).get("c") or 0)

        return int(self._ms_count_cached(
            ("library_top_count", int(library_id)), _compute))

    # 基础行查询（无逐行计数子查询）：child_count/
    # recursive_item_count 由 _ms_attach_counts 两条聚合查询
    # 批量补齐，避免每行 2 次相关子查询。
    _MS_ITEM_SELECT_BASE = (
        "SELECT i.*, "
        "season.name AS season_name, season.poster_path AS season_poster_path, "
        "season.season_no AS season_no_fb, "
        "series.id AS series_id, series.name AS series_name, "
        "series.poster_path AS series_poster_path, "
        "series.backdrop_path AS series_backdrop_path, "
        "series.updated_at AS series_updated_at "
        "FROM ms_items i "
        "LEFT JOIN ms_items season ON season.id=i.parent_id AND i.type='episode' "
        "LEFT JOIN ms_items series ON series.id=season.parent_id "
    )
    _MS_ITEM_SELECT_BASE_PS = (
        "SELECT i.*, "
        "season.name AS season_name, season.poster_path AS season_poster_path, "
        "season.season_no AS season_no_fb, "
        "series.id AS series_id, series.name AS series_name, "
        "series.poster_path AS series_poster_path, "
        "series.backdrop_path AS series_backdrop_path, "
        "series.updated_at AS series_updated_at, "
        "COALESCE(ps.position_ticks, 0) AS ps_position_ticks, "
        "COALESCE(ps.play_count, 0) AS ps_play_count, "
        "COALESCE(ps.played, 0) AS ps_played, "
        "COALESCE(ps.favorite, 0) AS ps_favorite, "
        "ps.last_played_at AS ps_last_played_at "
        "FROM ms_items i "
        "LEFT JOIN ms_items season ON season.id=i.parent_id AND i.type='episode' "
        "LEFT JOIN ms_items series ON series.id=season.parent_id "
        "LEFT JOIN ms_playstate ps ON ps.item_id=i.id AND ps.user_id=? "
    )
    _MS_ITEM_SELECT = (
        "SELECT i.*, "
        "(SELECT COUNT(*) FROM ms_items c WHERE c.parent_id=i.id) "
        "AS child_count, "
        "CASE WHEN i.type='series' THEN "
        "(SELECT COUNT(*) FROM ms_items e JOIN ms_items s ON e.parent_id=s.id "
        "WHERE s.parent_id=i.id) "
        "WHEN i.type='season' THEN "
        "(SELECT COUNT(*) FROM ms_items c2 WHERE c2.parent_id=i.id) "
        "ELSE 0 END AS recursive_item_count, "
        "season.name AS season_name, season.poster_path AS season_poster_path, "
        "season.season_no AS season_no_fb, "
        "series.id AS series_id, series.name AS series_name, "
        "series.poster_path AS series_poster_path, "
        "series.backdrop_path AS series_backdrop_path, "
        "series.updated_at AS series_updated_at "
        "FROM ms_items i "
        "LEFT JOIN ms_items season ON season.id=i.parent_id AND i.type='episode' "
        "LEFT JOIN ms_items series ON series.id=season.parent_id "
    )
    _MS_ITEM_SELECT_WITH_PS = (
        "SELECT i.*, "
        "(SELECT COUNT(*) FROM ms_items c WHERE c.parent_id=i.id) "
        "AS child_count, "
        "CASE WHEN i.type='series' THEN "
        "(SELECT COUNT(*) FROM ms_items e JOIN ms_items s ON e.parent_id=s.id "
        "WHERE s.parent_id=i.id) "
        "WHEN i.type='season' THEN "
        "(SELECT COUNT(*) FROM ms_items c2 WHERE c2.parent_id=i.id) "
        "ELSE 0 END AS recursive_item_count, "
        "season.name AS season_name, season.poster_path AS season_poster_path, "
        "season.season_no AS season_no_fb, "
        "series.id AS series_id, series.name AS series_name, "
        "series.poster_path AS series_poster_path, "
        "series.backdrop_path AS series_backdrop_path, "
        "series.updated_at AS series_updated_at, "
        "COALESCE(ps.position_ticks, 0) AS ps_position_ticks, "
        "COALESCE(ps.play_count, 0) AS ps_play_count, "
        "COALESCE(ps.played, 0) AS ps_played, "
        "COALESCE(ps.favorite, 0) AS ps_favorite, "
        "ps.last_played_at AS ps_last_played_at "
        "FROM ms_items i "
        "LEFT JOIN ms_items season ON season.id=i.parent_id AND i.type='episode' "
        "LEFT JOIN ms_items series ON series.id=season.parent_id "
        "LEFT JOIN ms_playstate ps ON ps.item_id=i.id AND ps.user_id=? "
    )

    def _ms_attach_counts(self, rows: list[dict]) -> list[dict]:
        """为基础行批量补 child_count/recursive_item_count。

        口径与旧逐行子查询一致：child_count 为直接子级数；
        recursive_item_count 剧集为其各季子级总数、季为
        child_count、家庭视频文件夹为全部后代数、其余 0。
        GROUP BY 聚合替代每行相关子查询。
        """
        if not rows:
            return rows
        ids = [int(r["id"]) for r in rows]
        child_counts: dict[int, int] = {}
        for start in range(0, len(ids), 500):
            chunk = ids[start:start + 500]
            marks = ", ".join("?" for _ in chunk)
            for r in self.query_all(
                    "SELECT parent_id, COUNT(*) AS c FROM ms_items "
                    f"WHERE parent_id IN ({marks}) GROUP BY parent_id",
                    tuple(chunk)):
                child_counts[int(r["parent_id"])] = int(r["c"] or 0)
        series_ids = [
            int(r["id"]) for r in rows if str(r.get("type")) == "series"]
        recursive_counts: dict[int, int] = {}
        for start in range(0, len(series_ids), 500):
            chunk = series_ids[start:start + 500]
            marks = ", ".join("?" for _ in chunk)
            for r in self.query_all(
                    "SELECT s.parent_id AS sid, COUNT(*) AS c "
                    "FROM ms_items e JOIN ms_items s ON e.parent_id=s.id "
                    f"WHERE s.parent_id IN ({marks}) GROUP BY s.parent_id",
                    tuple(chunk)):
                recursive_counts[int(r["sid"])] = int(r["c"] or 0)
        folder_ids = [
            int(r["id"]) for r in rows if str(r.get("type")) == "folder"]
        for start in range(0, len(folder_ids), 500):
            chunk = folder_ids[start:start + 500]
            marks = ", ".join("?" for _ in chunk)
            for r in self.query_all(
                    "WITH RECURSIVE sub(root, id) AS ("
                    "SELECT parent_id, id FROM ms_items "
                    f"WHERE parent_id IN ({marks}) "
                    "UNION ALL SELECT sub.root, c.id FROM ms_items c "
                    "JOIN sub ON c.parent_id=sub.id) "
                    "SELECT root AS sid, COUNT(*) AS c FROM sub "
                    "GROUP BY root", tuple(chunk)):
                recursive_counts[int(r["sid"])] = int(r["c"] or 0)
        for r in rows:
            item_id = int(r["id"])
            child_count = child_counts.get(item_id, 0)
            r["child_count"] = child_count
            item_type = str(r.get("type"))
            if item_type in ("series", "folder"):
                r["recursive_item_count"] = recursive_counts.get(
                    item_id, 0)
            elif item_type == "season":
                r["recursive_item_count"] = child_count
            else:
                r["recursive_item_count"] = 0
        return rows

    def ms_get_item_full(
        self, item_id: int, user_id: int | None = None
    ) -> dict | None:
        """单条目完整行（关联季/剧字段+计数+可选播放状态）。

        一次 PK 查询 + 计数聚合，替代 ms_query_items(ids=...)
        的 COUNT+id 页+完整行三段式（详情/图片等单查路径）。
        """
        if user_id is not None:
            rows = self.query_all(
                self._MS_ITEM_SELECT_BASE_PS + "WHERE i.id=?",
                (int(user_id), int(item_id)))
        else:
            rows = self.query_all(
                self._MS_ITEM_SELECT_BASE + "WHERE i.id=?",
                (int(item_id),))
        if not rows:
            return None
        self._ms_attach_counts(rows)
        return rows[0]

    @staticmethod
    def _ms_escape_like(term: str) -> str:
        return (term.replace("\\", "\\\\").replace("%", "\\%")
                .replace("_", "\\_"))

    def ms_query_items(
        self, *, library_id: int | None = None, parent_id: int | None = None,
        recursive: bool = False, types: Sequence[str] | None = None,
        search: str | None = None, sort: str = "SortName",
        sort_order: str = "Ascending", start: int = 0,
        limit: int | None = 100, user_id: int | None = None,
        played: bool | None = None, favorite: bool | None = None,
        resumable: bool | None = None, ids: Sequence[int] | None = None,
    ) -> tuple[list[dict], int]:
        """条目分页查询，返回 (items, total)。

        - ``parent_id`` 给定时查其子条目（recursive 时含全部后代）；
          未给且非 recursive、非搜索、非 ids 时查顶层条目。
        - ``library_id`` 限定媒体库；``types`` 限定条目类型。
        - ``played``/``favorite``/``resumable`` 需配合 ``user_id``。
        - ``sort`` 取 SortName/DateCreated/ProductionYear/PremiereDate/
          DatePlayed（大小写不敏感），``sort_order`` 取
          Ascending/Descending。
        """
        if search and not ids:
            # 搜索走内存索引（相关性排序），避免 LIKE 全表扫描
            return self._ms_search_query_items(
                library_id=library_id, parent_id=parent_id,
                recursive=recursive, types=types, search=search,
                sort=sort, sort_order=sort_order, start=start,
                limit=limit, user_id=user_id, played=played,
                favorite=favorite, resumable=resumable)
        where_sql, params, order = self._ms_items_where(
            library_id=library_id, parent_id=parent_id,
            recursive=recursive, types=types, search=search,
            sort=sort, sort_order=sort_order, user_id=user_id,
            played=played, favorite=favorite, resumable=resumable,
            ids=ids)
        if where_sql is None:
            return [], 0
        count_sql = (
            "SELECT COUNT(*) AS c FROM ms_items i "
            "LEFT JOIN ms_playstate ps ON ps.item_id=i.id AND ps.user_id=? "
            + where_sql)
        count_params = [int(user_id) if user_id is not None else -1, *params]
        # 总数 30 秒缓存（键含完整过滤条件）：翻页/重复列表请求
        # 不再每次 COUNT 全表；条目写操作 bump 结构代际即失效。
        # 带 played/favorite/resumable 过滤的总数依赖播放状态，
        # 该类键改按 playstate 组合代际判定（进度写即失效）；
        # 无 ps 过滤的总数与播放状态无关，进度写不冲缓存。
        ps_scoped = user_id is not None and (
            played is not None or favorite is not None
            or resumable is not None)
        total = int(self._ms_count_cached(
            ("query_total", count_sql, tuple(count_params)),
            lambda: int((self.query_one(
                count_sql, tuple(count_params)) or {}).get("c") or 0),
            scope="playstate" if ps_scoped else "items"))
        page_limit = 10000 if limit is None else max(0, int(limit))
        page_start = max(0, int(start or 0))
        # 两阶段分页：先只查 id 页（走索引排序+LIMIT），再对页内 id
        # 取完整行（含 child_count 等相关子查询），使子查询成本只与
        # 页大小相关，避免全表逐行计算。
        id_rows = self.query_all(
            "SELECT i.id AS id FROM ms_items i "
            "LEFT JOIN ms_playstate ps ON ps.item_id=i.id AND ps.user_id=? "
            + where_sql + f" ORDER BY {order} LIMIT ? OFFSET ?",
            tuple([*count_params, page_limit, page_start]))
        page_ids = [int(r["id"]) for r in id_rows]
        if not page_ids:
            return [], total
        by_id = self._ms_fetch_full_rows(page_ids, user_id=user_id)
        return [by_id[i] for i in page_ids if i in by_id], total

    def _ms_items_where(
        self, *, library_id: int | None = None,
        parent_id: int | None = None, recursive: bool = False,
        types: Sequence[str] | None = None, search: str | None = None,
        sort: str = "SortName", sort_order: str = "Ascending",
        user_id: int | None = None, played: bool | None = None,
        favorite: bool | None = None, resumable: bool | None = None,
        ids: Sequence[int] | None = None,
        include_ps_filters: bool = True,
    ) -> tuple[str | None, list[Any], str]:
        """条目查询 WHERE/ORDER 构建（行级与分组查询共用）。

        返回 (where_sql, params, order)；ids 给出但无有效 id 时
        where_sql 为 None（调用方直接返回空）。include_ps_filters
        为 False 时不拼 played/favorite/resumable 条件（分组查询
        在组级合并播放状态后过滤）。
        """
        where: list[str] = []
        params: list[Any] = []
        if ids:
            clean_ids = [int(i) for i in ids if str(i).isdigit() or isinstance(i, int)]
            if not clean_ids:
                return None, [], ""
            marks = ", ".join("?" for _ in clean_ids)
            where.append(f"i.id IN ({marks})")
            params.extend(clean_ids)
        elif parent_id is not None:
            if recursive:
                where.append(
                    "i.id IN (WITH RECURSIVE sub(id) AS ("
                    "SELECT id FROM ms_items WHERE parent_id=? "
                    "UNION ALL SELECT c.id FROM ms_items c "
                    "JOIN sub ON c.parent_id=sub.id) SELECT id FROM sub)")
                params.append(int(parent_id))
            else:
                where.append("i.parent_id=?")
                params.append(int(parent_id))
        elif not recursive and not search:
            where.append("i.parent_id IS NULL")
        if library_id is not None:
            where.append("i.library_id=?")
            params.append(int(library_id))
        if types:
            clean_types = [str(t).lower() for t in types
                           if str(t).lower() in self._MS_ITEM_TYPES]
            if clean_types:
                marks = ", ".join("?" for _ in clean_types)
                where.append(f"i.type IN ({marks})")
                params.extend(clean_types)
        elif not ids:
            # 未限定类型时人物/合集条目不混入媒体列表（人物走
            # /Persons、合集走显式 IncludeItemTypes=BoxSet）；
            # 按 Ids 查不受影响。
            where.append("i.type NOT IN ('person', 'boxset')")
        if search:
            pattern = f"%{self._ms_escape_like(str(search))}%"
            where.append(
                "(i.name LIKE ? ESCAPE '\\' COLLATE NOCASE "
                "OR i.sort_name LIKE ? ESCAPE '\\' COLLATE NOCASE)")
            params.extend([pattern, pattern])
        if include_ps_filters and user_id is not None:
            if played is not None:
                where.append("COALESCE(ps.played, 0)=?")
                params.append(1 if played else 0)
            if favorite is not None:
                where.append("COALESCE(ps.favorite, 0)=?")
                params.append(1 if favorite else 0)
            if resumable is not None:
                if resumable:
                    where.append(
                        "COALESCE(ps.position_ticks, 0)>0 "
                        "AND COALESCE(ps.played, 0)=0")
                else:
                    where.append(
                        "(COALESCE(ps.position_ticks, 0)=0 "
                        "OR COALESCE(ps.played, 0)=1)")
        sort_key = str(sort or "SortName").strip().lower()
        descending = str(sort_order or "").strip().lower().startswith("desc")
        direction = "DESC" if descending else "ASC"
        if sort_key in ("datecreated", "date_created", "added"):
            order = f"i.added_at {direction}, i.id {direction}"
        elif sort_key in ("productionyear", "premiereDate".lower(), "year"):
            order = (f"COALESCE(i.year, 0) {direction}, "
                     f"i.sort_name COLLATE NOCASE {direction}, i.id {direction}")
        elif sort_key in ("dateplayed", "lastplayed") and user_id is not None:
            order = (f"COALESCE(ps.last_played_at, '') {direction}, "
                     f"i.id {direction}")
        else:  # SortName 及其余兜底
            order = (f"i.sort_name COLLATE NOCASE {direction}, "
                     f"COALESCE(i.season_no, 0) {direction}, "
                     f"COALESCE(i.episode_no, 0) {direction}, i.id {direction}")
        where_sql = (" WHERE " + " AND ".join(where)) if where else ""
        return where_sql, params, order

    # -- 搜索（内存索引 + 相关性排序） -----------------------------------
    # 索引条目为定长元组（下标见 _ms_search_index_build）：
    # 0 id, 1 type, 2 library_id, 3 parent_id, 4 season_no,
    # 5 episode_no, 6 series_id, 7 season_no_fb, 8 tmdb_id,
    # 9 year, 10 added_at, 11 path, 12 source_path, 13 poster_path,
    # 14 name_cf, 15 sort_cf, 16 initials, 17 initials_alts,
    # 18 initials_charset, 19 series_cf, 20 series_initials,
    # 21 series_alts, 22 series_charset, 23 manual_group_key,
    # 24 primary_version
    def _ms_search_index(self) -> list[tuple]:
        """搜索索引条目表（搜索代际 + SWR 缓存）：条目写后后台重建。

        冷构建经 _ms_count_cached 单飞：预热后台预建进行中时
        首搜等同一份构建结果，不再重复全量构建。
        """
        return self._ms_search_shards()["entries"]

    def ms_search_index_ready(self) -> bool:
        """搜索索引是否已有缓存条目（新鲜或 SWR 旧值均算可用）。"""
        cache = getattr(self, "_ms_count_cache", None)
        return isinstance(cache, dict) and (
            ("search", "search_shards") in cache
            or ("search", "search_index") in cache)

    def _ms_search_shards(self) -> dict[str, Any]:
        """分片搜索索引（搜索代际 + SWR 缓存）。

        在条目表之上按类型预分片（movie/series/season/episode/
        person 各一分片），每片预建 name/sort/拼音首字母排序
        数组（二分定位前缀层）与 uni/bi-gram 倒排（子串层候选），
        使热搜索只触及候选集而非全量扫描 20 万条目。
        """
        return self._ms_count_cached(
            "search_shards", self._ms_search_shards_build,
            scope="search", swr=True)

    @staticmethod
    def _ms_search_initial_expansions(
        primary: str, alts: dict[int, str] | None, cap: int = 64,
    ) -> list[str] | None:
        """多音字首字母串的全部展开（主读音串在内）。

        无多音字返回 []；展开组合数超过 cap 返回 None（该条目
        进 overflow 名单，ASCII 查询时恒为候选并逐条验档，
        保证候选集恒为真实命中的超集）。
        """
        if not alts:
            return []
        positions = sorted(alts)
        total = 1
        for pos in positions:
            total *= len(alts[pos])
            if total > cap:
                return None
        expansions = [primary]
        for pos in positions:
            expansions = [
                text[:pos] + ch + text[pos + 1:]
                for text in expansions for ch in alts[pos]]
        return expansions

    def _ms_search_shards_build(self) -> dict[str, Any]:
        import time as _time
        from array import array

        entries = self._ms_search_index_build()
        type_rank = {"movie": 0, "series": 0, "video": 0, "folder": 1,
                     "season": 1, "episode": 2, "person": 3}
        tails: dict[int, tuple] = {}
        blobs: list[tuple[str, str]] = []
        shards: dict[str, dict[str, Any]] = {}
        cur_type: Any = None
        cur: dict[str, Any] = {}
        name_list: list = []
        sort_list: list = []
        init_list: list = []
        overflow_list: list = []
        uni_text: dict = {}
        bi_text: dict = {}
        uni_init: dict = {}
        bi_init: dict = {}

        def add_grams(uni: dict, bi: dict, joined: str, gidx: int) -> None:
            # 字段以 \x00 连接后一次取 gram：跨界 gram 只会扩大候选
            # 集（验档兜底），不影响命中等价性；短串免去重集合
            if len(joined) <= 12:
                unigrams: Any = joined
                bigrams: Any = [joined[i:i + 2]
                                for i in range(len(joined) - 1)]
            else:
                unigrams = set(joined)
                bigrams = {a + b for a, b in zip(joined, joined[1:])}
            for gram in unigrams:
                try:
                    uni[gram].append(gidx)
                except KeyError:
                    uni[gram] = array("I", [gidx])
            for gram in bigrams:
                try:
                    bi[gram].append(gidx)
                except KeyError:
                    bi[gram] = array("I", [gidx])

        for gidx, entry in enumerate(entries):
            if gidx and gidx % 2000 == 0:
                _time.sleep(0.001)  # CPU 让步：前台请求优先
            tails[int(entry[0])] = (
                type_rank.get(entry[1], 4), int(entry[9] or 0),
                int(entry[4] or 0), int(entry[5] or 0),
                entry[15], int(entry[0]), entry[10])
            if entry[1] != cur_type:
                cur_type = entry[1]
                cur = shards.get(cur_type)
                if cur is None:
                    cur = shards[cur_type] = {
                        "name": [], "sort": [], "init": [], "overflow": [],
                        "uni_text": {}, "bi_text": {},
                        "uni_init": {}, "bi_init": {}}
                name_list = cur["name"]
                sort_list = cur["sort"]
                init_list = cur["init"]
                overflow_list = cur["overflow"]
                uni_text = cur["uni_text"]
                bi_text = cur["bi_text"]
                uni_init = cur["uni_init"]
                bi_init = cur["bi_init"]
            name_list.append((entry[14], gidx))
            sort_list.append((entry[15], gidx))
            expansions: list[str] | None = []
            series_expansions: list[str] | None = []
            if entry[17] is not None:
                expansions = self._ms_search_initial_expansions(
                    entry[16], entry[17])
            if entry[21] is not None:
                series_expansions = self._ms_search_initial_expansions(
                    entry[20], entry[21])
            if expansions is None or series_expansions is None:
                overflow_list.append(gidx)
                if entry[16]:
                    init_list.append((entry[16], gidx))
            elif expansions:
                for text_value in expansions:
                    init_list.append((text_value, gidx))
            elif entry[16]:
                init_list.append((entry[16], gidx))
            # 倒排分两域：文本（名称/sort/剧名）与拼音首字母
            # （主串+多音字展开），避免跨域 gram 拼凑出假候选；
            # 连接串同时留作 blob 供命中快判
            text_joined = entry[14]
            if entry[15] is not entry[14]:
                text_joined += "\x00" + entry[15]
            if entry[19]:
                text_joined += "\x00" + entry[19]
            add_grams(uni_text, bi_text, text_joined, gidx)
            init_joined = entry[16]
            if entry[20]:
                init_joined += "\x00" + entry[20]
            if expansions:
                init_joined += "\x00" + "\x00".join(expansions)
            if series_expansions:
                init_joined += "\x00" + "\x00".join(series_expansions)
            if init_joined:
                add_grams(uni_init, bi_init, init_joined, gidx)
            blobs.append((text_joined, init_joined))
        for shard in shards.values():
            for key in ("name", "sort", "init"):
                pairs = shard.pop(key)
                keys = [pair[0] for pair in pairs]
                if len(keys) > 20000:
                    # 分片排序+归并：整表 sorted() 是单次 C 层长
                    # 突发（十万级约百毫秒不放 GIL），低 CPU 配额
                    # 下会饿前台请求；分片后每片至多约两万条。
                    # 归并按下标序稳定，结果与整表排序逐项一致。
                    import heapq

                    slices = []
                    for start in range(0, len(keys), 20000):
                        slices.append(sorted(
                            range(start, min(start + 20000, len(keys))),
                            key=keys.__getitem__))
                        _time.sleep(0.001)
                    order = list(heapq.merge(
                        *slices, key=keys.__getitem__))
                else:
                    order = sorted(range(len(keys)), key=keys.__getitem__)
                shard[key + "_keys"] = [keys[i] for i in order]
                shard[key + "_idx"] = array(
                    "I", [pairs[i][1] for i in order])
        return {
            "entries": entries, "shards": shards, "tails": tails,
            "blobs": blobs,
            "stamp": (_time.monotonic(), self.ms_search_generation())}

    @staticmethod
    def _ms_search_prefix_range(
        keys: list[str], token: str,
    ) -> tuple[int, int]:
        """排序数组中以 token 为前缀的区间 [lo, hi)（二分定位）。"""
        import bisect

        lo = bisect.bisect_left(keys, token)
        hi = bisect.bisect_left(keys, token + "\U0010ffff", lo)
        return lo, hi

    @classmethod
    def _ms_search_shard_prefix_candidates(
        cls, shard: dict[str, Any], token: str, out: set[int],
    ) -> None:
        """前缀层候选：名称/sort/首字母排序数组的二分区间并集。"""
        for key in ("name", "sort", "init"):
            lo, hi = cls._ms_search_prefix_range(
                shard[key + "_keys"], token)
            out.update(shard[key + "_idx"][lo:hi])

    @staticmethod
    def _ms_search_shard_ngram_candidates(
        shard: dict[str, Any], token: str, out: set[int],
    ) -> None:
        """子串层候选：文本域与拼音域倒排分别求交后并集。

        单字走 unigram、多字走 bigram 交集；拼音域仅 ASCII
        字母数字 token 参与（首字母匹配的适用条件）。
        """
        ascii_token = token.isascii() and token.isalnum()
        if len(token) == 1:
            posting = shard["uni_text"].get(token)
            if posting:
                out.update(posting)
            if ascii_token:
                posting = shard["uni_init"].get(token)
                if posting:
                    out.update(posting)
            return
        grams = {token[i:i + 2] for i in range(len(token) - 1)}
        domains = [shard["bi_text"]]
        if ascii_token:
            domains.append(shard["bi_init"])
        for domain in domains:
            postings = []
            for gram in grams:
                posting = domain.get(gram)
                if not posting:
                    postings = None
                    break
                postings.append(posting)
            if not postings:
                continue
            postings.sort(key=len)
            result = set(postings[0])
            for posting in postings[1:]:
                result.intersection_update(posting)
                if not result:
                    break
            out.update(result)

    @staticmethod
    def _ms_search_token_matches(token: str, entry: tuple) -> bool:
        """单 token 是否命中条目（与 _ms_search_token_tier 非 None 等价）。

        提前退出后的计数遍只判命中不算档位，比逐档计算便宜。
        """
        if token in entry[14] or token in entry[15] \
                or token in entry[19]:
            return True
        if token.isascii() and token.isalnum():
            tier_fn = _pinyin_tier_fn()
            if tier_fn(token, entry[16], entry[17], entry[18]) >= 0:
                return True
            if entry[19] and tier_fn(
                    token, entry[20], entry[21], entry[22]) >= 0:
                return True
        return False

    def _ms_search_index_build(self) -> list[tuple]:
        import time as _time

        from .mediaserver.pinyin_data import text_initials

        # 独立只读连接分块取数：不占用共享连接锁，构建期间首击
        # 渲染/播放进度等共享连接操作不排队（WAL 读者互不阻塞）。
        # 块间短暂让步：低 CPU 配额容器下把配额让给前台线程，
        # 后台构建慢一点无妨，首屏不被拖住。
        raw: list[tuple] = []
        last_id = 0
        with self.read_connection() as conn:
            cursor = conn.cursor()
            cursor.row_factory = None  # 元组行，省 Row 对象开销
            while True:
                chunk = cursor.execute(
                    "SELECT id, type, library_id, parent_id, season_no, "
                    "episode_no, tmdb_id, year, added_at, name, sort_name, "
                    "path, source_path, poster_path, manual_group_key, "
                    "primary_version FROM ms_items "
                    "WHERE id > ? ORDER BY id LIMIT 2000",
                    (last_id,)).fetchall()
                if not chunk:
                    break
                raw.extend(chunk)
                last_id = int(chunk[-1][0])
                if len(chunk) < 2000:
                    break
                _time.sleep(0.001)
        seasons: dict[int, tuple[Any, Any]] = {}
        series_names: dict[int, str] = {}
        for r in raw:
            if r[1] == "season":
                seasons[int(r[0])] = (r[3], r[4])
            elif r[1] == "series":
                series_names[int(r[0])] = str(r[9] or "")
        # 剧名搜索字段按剧预计算一次（单集逐集复用）
        series_fields: dict[int, tuple[str, str, Any, str]] = {}
        for sid, sname in series_names.items():
            if sname:
                s_initials, s_alts, s_charset = text_initials(sname)
                series_fields[sid] = (
                    sname.casefold(), s_initials, s_alts, s_charset)
        entries: list[tuple] = []
        for idx, r in enumerate(raw):
            if idx and idx % 2000 == 0:
                _time.sleep(0.001)  # CPU 让步：前台请求优先
            item_type = str(r[1] or "")
            name = str(r[9] or "")
            sort_name = str(r[10] or "")
            name_cf = name.casefold()
            sort_cf = name_cf if sort_name == name else sort_name.casefold()
            initials, alts, charset = text_initials(name)
            series_id: Any = None
            season_no_fb: Any = None
            parent_id = r[3]
            if item_type == "episode" and parent_id:
                season = seasons.get(int(parent_id))
                if season is not None:
                    series_id, season_no_fb = season
                elif int(parent_id) in series_names:
                    series_id = int(parent_id)
            elif item_type == "season" and parent_id:
                series_id = int(parent_id)
            series_cf, s_initials, s_alts, s_charset = series_fields.get(
                int(series_id or 0), ("", "", None, ""))
            entries.append((
                int(r[0]), item_type, r[2], r[3], r[4], r[5],
                series_id, season_no_fb, r[6], r[7], str(r[8] or ""),
                str(r[11] or ""), str(r[12] or ""), str(r[13] or ""),
                name_cf, sort_cf, initials, alts, charset,
                series_cf, s_initials, s_alts, s_charset,
                str(r[14] or ""), int(r[15] or 0)))
        return entries

    @staticmethod
    def _ms_search_token_tier(token: str, entry: tuple) -> int | None:
        """单 token 对条目的匹配档位（越小越相关）；不匹配返回 None。

        0 名称全等 / 1 名称前缀 / 2 sort 前缀 / 3 拼音首字母全等 /
        4 首字母前缀 / 5 名称子串 / 6 sort 子串 / 7 首字母子串 /
        8-11 所属剧名（全等/前缀/子串/首字母，单集与季用）。
        每字段以一次 find 定位同时判定全等/前缀/子串。
        """
        initials_match_tier = _pinyin_tier_fn()
        name_cf = entry[14]
        pos = name_cf.find(token)
        if pos == 0:
            return 0 if len(name_cf) == len(token) else 1
        sort_cf = entry[15]
        sort_pos = sort_cf.find(token)
        if sort_pos == 0:
            return 2
        best = 99
        if pos > 0:
            best = 5
        elif sort_pos > 0:
            best = 6
        if token.isascii() and token.isalnum():
            tier = initials_match_tier(
                token, entry[16], entry[17], entry[18])
            if tier == 0:
                best = min(best, 3)
            elif tier == 1:
                best = min(best, 4)
            elif tier == 2:
                best = min(best, 7)
        series_cf = entry[19]
        if series_cf:
            series_pos = series_cf.find(token)
            if series_pos == 0:
                best = min(
                    best, 8 if len(series_cf) == len(token) else 9)
            elif series_pos > 0:
                best = min(best, 10)
            elif token.isascii() and token.isalnum():
                if initials_match_tier(
                        token, entry[20], entry[21], entry[22]) >= 0:
                    best = min(best, 11)
        return best if best < 99 else None

    def _ms_search_matches(
        self, search: str, *, types: Sequence[str] | None = None,
        library_id: int | None = None, parent_id: int | None = None,
        recursive: bool = False, sort: str = "SortName",
        sort_order: str = "Ascending",
    ) -> list[tuple[tuple[int, int], tuple]]:
        """索引搜索命中（搜索代际 + SWR 缓存，重复搜索免全量扫描）。"""
        return self._ms_count_cached(
            ("search_matches", str(search or "").strip().casefold(),
             tuple(sorted(str(t).lower() for t in (types or ()))),
             library_id, parent_id, recursive, str(sort),
             str(sort_order)),
            lambda: self._ms_search_matches_compute(
                search, types=types, library_id=library_id,
                parent_id=parent_id, recursive=recursive, sort=sort,
                sort_order=sort_order),
            scope="search", swr=True)

    @staticmethod
    def _ms_search_sort_matches(
        matches: list[tuple[tuple[int, int], tuple]],
        sort: str, sort_order: str,
        tails: dict[int, tuple] | None = None,
    ) -> list[tuple[tuple[int, int], tuple]]:
        """相关性排序：档位 > 类型 > 年份 > 季/集号 > sort 名 > id。

        tails 为索引预计算的排序尾键（类型序/年份/季/集/sort/
        id/入库时间），避免排序时逐条 int() 转换。
        """
        sort_key = str(sort or "SortName").strip().lower()
        descending = str(sort_order or "").strip().lower().startswith(
            "desc")
        if tails is None:
            type_rank = {"movie": 0, "series": 0, "season": 1,
                         "episode": 2, "person": 3}
            tails = {
                int(m[1][0]): (
                    type_rank.get(m[1][1], 4), int(m[1][9] or 0),
                    int(m[1][4] or 0), int(m[1][5] or 0),
                    m[1][15], int(m[1][0]), m[1][10])
                for m in matches}
        if sort_key in ("datecreated", "date_created", "added"):
            # 日期字符串无法取负：稳定分段（集号/sort 名 -> 日期 -> 档位）
            matches.sort(key=lambda m: (
                tails[m[1][0]][2], tails[m[1][0]][3],
                tails[m[1][0]][4], tails[m[1][0]][5]))
            matches.sort(key=lambda m: tails[m[1][0]][6],
                         reverse=descending)
            matches.sort(key=lambda m: (
                m[0][0], m[0][1], tails[m[1][0]][0]))
            return matches
        # 单次复合键排序：档位 > 类型 > 年份 > 季/集号 > sort 名
        if sort_key in ("productionyear", "premieredate", "year"):
            year_sign = -1 if descending else 1
        else:
            year_sign = -1  # 默认年份新者先（辅助排序）

        def _key(m: tuple[tuple[int, int], tuple]) -> tuple:
            tail = tails[m[1][0]]
            return (m[0][0], m[0][1], tail[0], year_sign * tail[1],
                    tail[2], tail[3], tail[4], tail[5])

        matches.sort(key=_key)
        return matches

    def _ms_search_run(
        self, search: str, *, types: Sequence[str] | None = None,
        library_id: int | None = None, parent_id: int | None = None,
        recursive: bool = False, sort: str = "SortName",
        sort_order: str = "Ascending", need: int | None = None,
        shards: dict[str, Any] | None = None,
    ) -> tuple[list[tuple[tuple[int, int], tuple]], int]:
        """分片索引搜索：返回 (相关性序命中, 总数)。

        分层候选 + 逐条验档（档位/排序语义与全量扫描版一致）：
        前缀层（名称全等/前缀、sort 前缀、拼音全等/前缀，档位
        ≤4）由排序数组二分定位；子串层（档位 ≥5）由 n-gram
        倒排给候选。need 给定时若前缀层命中已够 need，子串层
        只做命中计数（总数仍精确）而不再逐条算档排序。
        多 token 为 AND，档位取各 token 最大/和。
        """
        term = str(search or "").strip().casefold()
        if not term:
            return [], 0
        if need is not None:
            need = max(0, int(need))
        tokens = term.split() or [term]
        # types 给定但清洗后为空时与 _ms_items_where 一致：不加类型过滤
        type_set = (
            {str(t).lower() for t in types
             if str(t).lower() in self._MS_ITEM_TYPES}
            if types else None)
        if type_set is not None and not type_set:
            type_set = set()
        descendant_ids: set[int] | None = None
        if parent_id is not None and recursive:
            descendant_ids = {
                int(r["id"]) for r in self.query_all(
                    "WITH RECURSIVE sub(id) AS ("
                    "SELECT id FROM ms_items WHERE parent_id=? "
                    "UNION ALL SELECT c.id FROM ms_items c "
                    "JOIN sub ON c.parent_id=sub.id) SELECT id FROM sub",
                    (int(parent_id),))}
        if shards is None:
            shards = self._ms_search_shards()
        entries = shards["entries"]
        shard_map = shards["shards"]
        # 分片选择：Items 搜索默认只扫影视分片，人物分片仅显式
        # Person 类型（或类型清洗后为空的全放行口径）时参与
        if type_set:
            shard_types = [t for t in type_set if t in shard_map]
        elif type_set is None:
            shard_types = [t for t in shard_map if t != "person"]
        else:
            shard_types = list(shard_map)
        shards_list = [shard_map[t] for t in shard_types]
        self._ms_search_compute_count = (
            int(getattr(self, "_ms_search_compute_count", 0)) + 1)

        # 分片选择已保证类型口径（types 给定只选对应分片、未给
        # 排除人物分片、清洗后为空全选），此处只剩库/父级过滤
        lib_id = int(library_id) if library_id is not None else None
        par_id = int(parent_id) if parent_id is not None else None

        def token_candidates(token: str, phase: str) -> set[int]:
            out: set[int] = set()
            ascii_token = token.isascii() and token.isalnum()
            for shard in shards_list:
                if phase == "prefix":
                    self._ms_search_shard_prefix_candidates(
                        shard, token, out)
                else:
                    self._ms_search_shard_ngram_candidates(
                        shard, token, out)
                if ascii_token:
                    # 多音字展开溢出条目恒为候选，逐条验档兜底
                    out.update(shard["overflow"])
            return out

        def intersect_candidates(phase: str) -> set[int]:
            result: set[int] | None = None
            for token in tokens:
                candidates = token_candidates(token, phase)
                if result is None:
                    result = candidates
                else:
                    result.intersection_update(candidates)
                if not result:
                    break
            return result or set()

        blobs = shards["blobs"]
        overflow_set: set[int] = set()
        for shard in shards_list:
            overflow_set.update(shard["overflow"])
        token_flags = [
            (token, token.isascii() and token.isalnum())
            for token in tokens]
        nul_token = any("\x00" in token for token in tokens)
        tier_of = self._ms_search_token_tier

        def verify(candidates: set[int]) -> list:
            verified: list[tuple[tuple[int, int], tuple]] = []
            append = verified.append
            if len(tokens) == 1:
                token = tokens[0]
                for gidx in sorted(candidates):
                    entry = entries[gidx]
                    if lib_id is not None and entry[2] != lib_id:
                        continue
                    if par_id is not None:
                        if recursive:
                            if entry[0] not in (descendant_ids or set()):
                                continue
                        elif entry[3] != par_id:
                            continue
                    tier = tier_of(token, entry)
                    if tier is not None:
                        append(((tier, tier), entry))
                return verified
            for gidx in sorted(candidates):
                entry = entries[gidx]
                if lib_id is not None and entry[2] != lib_id:
                    continue
                if par_id is not None:
                    if recursive:
                        if entry[0] not in (descendant_ids or set()):
                            continue
                    elif entry[3] != par_id:
                        continue
                if gidx not in overflow_set:
                    # blob 快拒：任一 token 不在文本/拼音连接串中
                    # 即不可能命中（overflow 条目展开不全，跳过快拒）
                    text_blob, init_blob = blobs[gidx]
                    possible = True
                    for token, is_ascii in token_flags:
                        if token in text_blob:
                            continue
                        if is_ascii and token in init_blob:
                            continue
                        possible = False
                        break
                    if not possible:
                        continue
                tiers = []
                for token in tokens:
                    tier = tier_of(token, entry)
                    if tier is None:
                        tiers = None
                        break
                    tiers.append(tier)
                if tiers is not None:
                    append(((max(tiers), sum(tiers)), entry))
            return verified

        def count_matches(candidates: set[int]) -> int:
            """子串层命中计数（只判命中不算档位，保总数精确）。"""
            extra = 0
            if len(tokens) == 1:
                token, is_ascii = token_flags[0]
                for gidx in candidates:
                    entry = entries[gidx]
                    if lib_id is not None and entry[2] != lib_id:
                        continue
                    if par_id is not None:
                        if recursive:
                            if entry[0] not in (descendant_ids or set()):
                                continue
                        elif entry[3] != par_id:
                            continue
                    if nul_token or gidx in overflow_set:
                        if self._ms_search_token_matches(token, entry):
                            extra += 1
                    else:
                        text_blob, init_blob = blobs[gidx]
                        if token in text_blob or (
                                is_ascii and token in init_blob):
                            extra += 1
                return extra
            for gidx in candidates:
                entry = entries[gidx]
                if lib_id is not None and entry[2] != lib_id:
                    continue
                if par_id is not None:
                    if recursive:
                        if entry[0] not in (descendant_ids or set()):
                            continue
                    elif entry[3] != par_id:
                        continue
                if nul_token or gidx in overflow_set:
                    if all(self._ms_search_token_matches(token, entry)
                           for token in tokens):
                        extra += 1
                    continue
                text_blob, init_blob = blobs[gidx]
                possible = True
                for token, is_ascii in token_flags:
                    if token in text_blob:
                        continue
                    if is_ascii and token in init_blob:
                        continue
                    possible = False
                    break
                if possible:
                    extra += 1
            return extra

        # 前缀层：候选内每 token 必有 ≤4 档位路径（overflow 条目
        # 例外，其真实档位以验档为准，低档子集单独判定短路）
        cand_prefix = intersect_candidates("prefix")
        matches_prefix = verify(cand_prefix)
        low_prefix = [m for m in matches_prefix if m[0][0] <= 4]
        cand_sub = intersect_candidates("ngram") - cand_prefix
        stats: dict[str, Any] = {
            "index": len(entries), "need": need,
            "cand_prefix": len(cand_prefix), "cand_sub": len(cand_sub),
            "matches_prefix": len(matches_prefix), "early_exit": False}
        self._ms_search_last_stats = stats
        if need is not None and len(low_prefix) >= need:
            # 子串层命中档位必 ≥5，不可能挤进前 need；只计数保总数
            extra = count_matches(cand_sub)
            stats["early_exit"] = True
            stats["matches_sub"] = extra
            ordered = self._ms_search_sort_matches(
                low_prefix, sort, sort_order, tails=shards["tails"])
            return ordered[:need], len(matches_prefix) + extra
        matches = matches_prefix + verify(cand_sub)
        stats["matches_sub"] = len(matches) - len(matches_prefix)
        ordered = self._ms_search_sort_matches(
            matches, sort, sort_order, tails=shards["tails"])
        total = len(ordered)
        if need is not None:
            ordered = ordered[:need]
        return ordered, total

    def _ms_search_matches_compute(
        self, search: str, *, types: Sequence[str] | None = None,
        library_id: int | None = None, parent_id: int | None = None,
        recursive: bool = False, sort: str = "SortName",
        sort_order: str = "Ascending",
    ) -> list[tuple[tuple[int, int], tuple]]:
        """索引搜索全量命中（已按相关性排序），语义同 _ms_search_run。"""
        matches, _total = self._ms_search_run(
            search, types=types, library_id=library_id,
            parent_id=parent_id, recursive=recursive, sort=sort,
            sort_order=sort_order)
        return matches

    def _ms_search_top_ids(
        self, search: str, *, types: Sequence[str] | None = None,
        library_id: int | None = None, parent_id: int | None = None,
        recursive: bool = False, sort: str = "SortName",
        sort_order: str = "Ascending", need: int | None = None,
        user_id: int | None = None,
    ) -> tuple[list[int], int]:
        """搜索结果 id 列表（相关性序前 need 条）+ 精确总数。

        结果缓存：键含规范化词条、类型过滤、库/父级、排序、
        need、用户与搜索代际（索引重建 stamp 变化亦失效），
        TTL 60 秒；重复搜索免候选计算。need=None 时缓存全量
        id 列表并可供任意 need 切片复用。
        """
        import time as _time

        term = str(search or "").strip().casefold()
        if not term:
            return [], 0
        if need is not None:
            need = max(0, int(need))
        shards = self._ms_search_shards()
        types_key = tuple(sorted(
            str(t).lower() for t in (types or ())))
        base_key = (
            term, types_key, library_id, parent_id, recursive,
            str(sort), str(sort_order), user_id,
            self.ms_search_generation(), shards["stamp"])
        cache = getattr(self, "_ms_search_result_cache", None)
        if not isinstance(cache, dict):
            cache = {}
            self._ms_search_result_cache = cache
        now = _time.monotonic()
        full = cache.get(base_key + (None,))
        if full is not None and now - full[0] < 60.0:
            ids = list(full[1])
            return (ids[:need] if need is not None else ids), full[2]
        hit = cache.get(base_key + (need,))
        if hit is not None and now - hit[0] < 60.0:
            return list(hit[1]), hit[2]
        matches, total = self._ms_search_run(
            search, types=types, library_id=library_id,
            parent_id=parent_id, recursive=recursive, sort=sort,
            sort_order=sort_order, need=need, shards=shards)
        ids = tuple(int(entry[0]) for _tier, entry in matches)
        if len(cache) > 512:
            cache.clear()
        cache[base_key + (need,)] = (now, ids, total)
        return list(ids), total

    def _ms_search_ps_map(
        self, item_ids: Sequence[int], user_id: int | None
    ) -> dict[int, dict]:
        """搜索命中条目的播放状态批量取数（无记录者缺省零值）。"""
        if user_id is None or not item_ids:
            return {}
        result: dict[int, dict] = {}
        clean = [int(i) for i in item_ids]
        for start in range(0, len(clean), 500):
            chunk = clean[start:start + 500]
            marks = ", ".join("?" for _ in chunk)
            for r in self.query_all(
                    "SELECT item_id, position_ticks, play_count, "
                    "played, favorite, last_played_at FROM ms_playstate "
                    f"WHERE user_id=? AND item_id IN ({marks})",
                    tuple([int(user_id), *chunk])):
                result[int(r["item_id"])] = {
                    "ps_position_ticks": int(r["position_ticks"] or 0),
                    "ps_play_count": int(r["play_count"] or 0),
                    "ps_played": int(r["played"] or 0),
                    "ps_favorite": int(r["favorite"] or 0),
                    "ps_last_played_at": r["last_played_at"],
                }
        return result

    @staticmethod
    def _ms_search_entry_row(entry: tuple) -> dict:
        """索引条目 -> 分组用瘦身行（group_key/评分所需字段）。"""
        return {
            "id": entry[0], "type": entry[1], "library_id": entry[2],
            "parent_id": entry[3], "season_no": entry[4],
            "episode_no": entry[5], "series_id": entry[6],
            "season_no_fb": entry[7], "tmdb_id": entry[8],
            "path": entry[11], "source_path": entry[12],
            "poster_path": entry[13],
            "manual_group_key": entry[23] if len(entry) > 23 else "",
            "primary_version": entry[24] if len(entry) > 24 else 0,
        }

    def _ms_search_grouped_structure_compute(
        self, *, search: str, types: Sequence[str] | None,
        library_id: int | None, parent_id: int | None,
        recursive: bool, sort: str, sort_order: str,
    ) -> tuple[int, list[tuple[int, list[int]]]]:
        """搜索分组结构：相关性序分组（组主键+成员顺序），不含播放状态。

        结构只依赖搜索索引命中与版本评分（媒体流），按结构代际
        缓存；组级 ps 过滤与 merged_ps 叠加在结构之上另行计算
        （见 _ms_grouped_ps_filter_compute 与 ms_query_items_grouped
        的本页叠加），播放进度写不触发本结构重建。
        """
        from .mediaserver.versions import group_key, order_versions

        self._ms_grouped_structure_builds = int(
            getattr(self, "_ms_grouped_structure_builds", 0)) + 1
        matches = self._ms_search_matches(
            search, types=types, library_id=library_id,
            parent_id=parent_id, recursive=recursive,
            sort=sort, sort_order=sort_order)
        if not matches:
            return 0, []
        groups: list[tuple[Any, list[dict]]] = []
        index: dict[Any, int] = {}
        for _tier, entry in matches:
            row = self._ms_search_entry_row(entry)
            key = group_key(row)
            if key is None:
                key = ("single", int(entry[0]))
            if key in index:
                groups[index[key]][1].append(row)
            else:
                index[key] = len(groups)
                groups.append((key, [row]))
        multi_ids = [
            int(r["id"]) for _key, members in groups if len(members) > 1
            for r in members]
        scores = (
            self.ms_media_version_scores(multi_ids) if multi_ids else {})
        grouped: list[tuple[int, list[int]]] = []
        for _key, members in groups:
            ordered = (
                members if len(members) == 1
                else order_versions(members, scores=scores))
            grouped.append((
                int(ordered[0]["id"]),
                [int(r["id"]) for r in ordered]))
        return len(grouped), grouped

    def _ms_search_query_items(
        self, *, library_id: int | None, parent_id: int | None,
        recursive: bool, types: Sequence[str] | None, search: str,
        sort: str, sort_order: str, start: int, limit: int | None,
        user_id: int | None, played: bool | None,
        favorite: bool | None, resumable: bool | None,
    ) -> tuple[list[dict], int]:
        """ms_query_items 的搜索路径：索引命中 -> 相关性分页。

        无播放状态过滤时只取本页所需的 top-(start+limit) 命中
        （总数仍精确）；有过滤时取全量 id 过滤后再分页。两路
        均经结果缓存，重复搜索免候选计算。
        """
        page_start = max(0, int(start or 0))
        page_limit = 10000 if limit is None else max(0, int(limit))
        ps_filtered = user_id is not None and (
            played is not None or favorite is not None
            or resumable is not None)
        ids, total = self._ms_search_top_ids(
            search, types=types, library_id=library_id,
            parent_id=parent_id, recursive=recursive,
            sort=sort, sort_order=sort_order,
            need=None if ps_filtered else page_start + page_limit,
            user_id=user_id)
        if ps_filtered:
            ps_map = self._ms_search_ps_map(ids, user_id)
            filtered = []
            for item_id in ids:
                ps = ps_map.get(item_id, {})
                if played is not None and bool(
                        ps.get("ps_played")) != played:
                    continue
                if favorite is not None and bool(
                        ps.get("ps_favorite")) != favorite:
                    continue
                if resumable is not None:
                    is_resumable = (
                        int(ps.get("ps_position_ticks") or 0) > 0
                        and not ps.get("ps_played"))
                    if is_resumable != resumable:
                        continue
                filtered.append(item_id)
            ids = filtered
            total = len(ids)
        page_ids = ids[page_start:page_start + page_limit]
        if not page_ids:
            return [], total
        by_id = self._ms_fetch_full_rows(page_ids, user_id=user_id)
        return [by_id[i] for i in page_ids if i in by_id], total

    # -- 多版本分组（双源同集/同片合并） --------------------------------
    @staticmethod
    def _ms_merged_ps(member_rows: Sequence[dict]) -> dict[str, Any]:
        """组内播放状态合并：已看/收藏取或，进度取最近活动者。

        写入统一落主条目后主条目即最近活动者；历史遗留副版本
        进度以 last_played_at 最近者为准，避免进度丢失。
        """
        def _ps(row: dict) -> dict[str, Any]:
            return {
                "position": int(row.get("ps_position_ticks") or 0),
                "count": int(row.get("ps_play_count") or 0),
                "played": bool(row.get("ps_played")),
                "favorite": bool(row.get("ps_favorite")),
                "last": str(row.get("ps_last_played_at") or ""),
            }

        if len(member_rows) == 1:
            # 单成员快路径（分组冷建时绝大多数为单成员组）
            state = _ps(member_rows[0])
            return {
                "ps_position_ticks": (
                    0 if state["played"] else state["position"]),
                "ps_play_count": state["count"],
                "ps_played": 1 if state["played"] else 0,
                "ps_favorite": 1 if state["favorite"] else 0,
                "ps_last_played_at": state["last"] or None,
            }
        states = [_ps(r) for r in member_rows]
        if not states:
            return {
                "ps_position_ticks": 0, "ps_play_count": 0,
                "ps_played": 0, "ps_favorite": 0,
                "ps_last_played_at": None}
        latest = max(states, key=lambda s: (s["last"], s["position"]))
        played = any(s["played"] for s in states)
        return {
            "ps_position_ticks": 0 if played else latest["position"],
            "ps_play_count": max(s["count"] for s in states),
            "ps_played": 1 if played else 0,
            "ps_favorite": 1 if any(s["favorite"] for s in states) else 0,
            "ps_last_played_at": latest["last"] or None,
        }

    @staticmethod
    def _ms_ps_filter_match(
        merged_ps: dict[str, Any], played: bool | None,
        favorite: bool | None, resumable: bool | None,
    ) -> bool:
        """组级合并播放状态是否命中 played/favorite/resumable 过滤。"""
        if played is not None and bool(
                merged_ps["ps_played"]) != played:
            return False
        if favorite is not None and bool(
                merged_ps["ps_favorite"]) != favorite:
            return False
        if resumable is not None:
            is_resumable = (
                merged_ps["ps_position_ticks"] > 0
                and not merged_ps["ps_played"])
            if is_resumable != resumable:
                return False
        return True

    def _ms_grouped_ps_filter_compute(
        self, structure: tuple[int, list[tuple[int, list[int]]]],
        user_id: int, played: bool | None, favorite: bool | None,
        resumable: bool | None,
    ) -> tuple[int, list[tuple[int, list[int]]]]:
        """在分组结构上按组级合并播放状态过滤（ps 过滤路径专用）。

        只取该用户全部播放状态一行一查（user_id 索引驱动），
        逐组算 merged_ps 判定去留；结果只含结构（组主键+成员
        顺序），本页 merged_ps 仍由完整行现算叠加，保证进度
        写入后 UserData 立即反映新值。调用方以 playstate 组合
        代际 + SWR 缓存本结果：进度写后旧过滤结果先行、后台
        重建，不阻塞默认列表。
        """
        _total, groups = structure
        if not groups:
            return 0, []
        ps_map: dict[int, dict[str, Any]] = {}
        for r in self.query_all_ro(
                "SELECT item_id, position_ticks, play_count, played, "
                "favorite, last_played_at FROM ms_playstate "
                "WHERE user_id=?", (int(user_id),)):
            ps_map[int(r["item_id"])] = {
                "ps_position_ticks": int(r["position_ticks"] or 0),
                "ps_play_count": int(r["play_count"] or 0),
                "ps_played": int(r["played"] or 0),
                "ps_favorite": int(r["favorite"] or 0),
                "ps_last_played_at": r["last_played_at"],
            }
        empty_ps: dict[str, Any] = {
            "ps_position_ticks": 0, "ps_play_count": 0,
            "ps_played": 0, "ps_favorite": 0, "ps_last_played_at": None}
        filtered: list[tuple[int, list[int]]] = []
        for pid, ordered_ids in groups:
            # 无播放记录的成员对合并结果无贡献（全零状态），只
            # 对有记录成员合并；整组无记录即零状态快路径（绝大
            # 多数组），避免全组逐成员构造合并字典
            states = [ps_map[mid] for mid in ordered_ids
                      if mid in ps_map]
            merged_ps = (
                self._ms_merged_ps(states) if states else empty_ps)
            if self._ms_ps_filter_match(
                    merged_ps, played, favorite, resumable):
                filtered.append((pid, ordered_ids))
        return len(filtered), filtered

    def _ms_grouped_structure_compute(
        self, where_sql: str, params: Sequence[Any], order: str,
        ps_order_user: int | None = None,
    ) -> tuple[int, list[tuple[int, list[int]]]]:
        """分组结构冷建：(组总数, [(主条目 id, [成员 id...]), ...])。

        结构（组序/主版本/成员顺序）只依赖条目数据与版本评分
        （媒体流），不含播放状态：默认不 JOIN playstate。仅
        DatePlayed 排序的组序依赖该用户 last_played_at，此时
        ps_order_user 给定并 JOIN 排序，调用方须以 playstate
        组合代际缓存。瘦身行只取分组/评分所需列；单集的
        series_id/season_no_fb 按父级集合一次批量解析（冷建省
        约 40%）；只读连接分批取数，冷建不占共享连接锁。
        """
        from .mediaserver.versions import group_key, order_versions

        self._ms_grouped_structure_builds = int(
            getattr(self, "_ms_grouped_structure_builds", 0)) + 1
        slim_sql = (
            "SELECT i.id, i.type, i.library_id, i.tmdb_id, i.parent_id, "
            "i.season_no, i.episode_no, i.path, i.source_path, "
            "i.poster_path, i.manual_group_key, i.primary_version "
            "FROM ms_items i ")
        if ps_order_user is not None:
            slim = self.query_all_ro_batched(
                slim_sql
                + "LEFT JOIN ms_playstate ps ON ps.item_id=i.id "
                  "AND ps.user_id=? "
                + where_sql + f" ORDER BY {order}",
                tuple([int(ps_order_user), *params]))
        else:
            slim = self.query_all_ro_batched(
                slim_sql + where_sql + f" ORDER BY {order}",
                tuple(params))
        if not slim:
            return 0, []
        ep_parents = sorted({
            int(r["parent_id"]) for r in slim
            if str(r.get("type")) == "episode" and r.get("parent_id")})
        if ep_parents:
            season_map: dict[int, tuple[Any, Any]] = {}
            for start in range(0, len(ep_parents), 500):
                chunk = ep_parents[start:start + 500]
                marks = ", ".join("?" for _ in chunk)
                for r in self.query_all_ro(
                        "SELECT id, parent_id, season_no FROM ms_items "
                        f"WHERE id IN ({marks})", tuple(chunk)):
                    season_map[int(r["id"])] = (
                        r.get("parent_id"), r.get("season_no"))
            for r in slim:
                if str(r.get("type")) != "episode":
                    continue
                season = season_map.get(int(r.get("parent_id") or 0))
                r["series_id"] = season[0] if season else None
                r["season_no_fb"] = season[1] if season else None
        groups: list[tuple[Any, list[dict]]] = []
        index: dict[Any, int] = {}
        import time as _time

        for _idx, row in enumerate(slim):
            if _idx and _idx % 5000 == 0:
                _time.sleep(0.001)  # CPU 让步：前台请求优先
            key = group_key(row)
            if key is None:
                key = ("single", int(row["id"]))
            if key in index:
                groups[index[key]][1].append(row)
            else:
                index[key] = len(groups)
                groups.append((key, [row]))
        multi_ids = [
            int(r["id"]) for _key, members in groups if len(members) > 1
            for r in members]
        scores = (
            self.ms_media_version_scores(multi_ids)
            if multi_ids else {})
        grouped: list[tuple[int, list[int]]] = []
        for _key, members in groups:
            # 单成员组跳过版本评分：评分含文件名流解析，对全库
            # 5 万余行逐行执行曾占 18 秒以上；单成员主版本即其自身。
            ordered = (
                members if len(members) == 1
                else order_versions(members, scores=scores))
            grouped.append((
                int(ordered[0]["id"]),
                [int(r["id"]) for r in ordered]))
        return len(grouped), grouped

    def _ms_fetch_full_rows(
        self, item_ids: Sequence[int], user_id: int | None = None,
    ) -> dict[int, dict]:
        clean = [int(i) for i in item_ids if i]
        if not clean:
            return {}
        result: dict[int, dict] = {}
        for start in range(0, len(clean), 500):
            chunk = clean[start:start + 500]
            marks = ", ".join("?" for _ in chunk)
            if user_id is not None:
                rows = self.query_all(
                    self._MS_ITEM_SELECT_BASE_PS
                    + f"WHERE i.id IN ({marks})",
                    tuple([int(user_id), *chunk]))
            else:
                rows = self.query_all(
                    self._MS_ITEM_SELECT_BASE + f"WHERE i.id IN ({marks})",
                    tuple(chunk))
            self._ms_attach_counts(rows)
            for row in rows:
                result[int(row["id"])] = row
        return result

    def ms_group_item_rows(
        self, rows: Sequence[dict], user_id: int | None = None,
    ) -> tuple[list[dict], dict[int, list[dict]]]:
        """把完整条目行按多版本分组，返回 (主条目行列表, 版本映射)。

        输入行顺序即组顺序（组取首次出现位置）；主条目行上的
        ps_* 已替换为组内合并播放状态（user_id 给定时）。版本
        映射 {主条目 id: [成员行...]}，成员按主版本优先排序，
        主条目行与映射首行是同一 dict 对象。
        """
        from .mediaserver.versions import group_key, order_versions

        groups: list[tuple[Any, list[dict]]] = []
        index: dict[Any, int] = {}
        for row in rows:
            key = group_key(row)
            if key is None:
                key = ("single", int(row["id"]))
            if key in index:
                groups[index[key]][1].append(row)
            else:
                index[key] = len(groups)
                groups.append((key, [row]))
        multi_ids = [
            int(r["id"]) for _key, members in groups if len(members) > 1
            for r in members]
        scores = (
            self.ms_media_version_scores(multi_ids) if multi_ids else {})
        primaries: list[dict] = []
        version_map: dict[int, list[dict]] = {}
        for _key, members in groups:
            ordered = (
                members if len(members) == 1
                else order_versions(members, scores=scores))
            primary = ordered[0]
            if user_id is not None and len(members) > 1:
                primary.update(self._ms_merged_ps(members))
            primaries.append(primary)
            version_map[int(primary["id"])] = ordered
        return primaries, version_map

    def ms_query_items_grouped(
        self, *, library_id: int | None = None,
        parent_id: int | None = None, recursive: bool = False,
        types: Sequence[str] | None = None, search: str | None = None,
        sort: str = "SortName", sort_order: str = "Ascending",
        start: int = 0, limit: int | None = 100,
        user_id: int | None = None, played: bool | None = None,
        favorite: bool | None = None, resumable: bool | None = None,
        ids: Sequence[int] | None = None,
    ) -> tuple[list[dict], int, dict[int, list[dict]]]:
        """多版本分组条目查询：返回 (主条目页, 组总数, 版本映射)。

        过滤/排序口径与 ms_query_items 一致，但分页与计数在
        分组后进行；played/favorite/resumable 按组内合并播放
        状态判定。版本映射仅含本页主条目的成员行（主版本优先）。
        ids 给定时逐个解析为主条目并去重（保持请求顺序）。

        分组结构（组序/主版本/成员顺序/总数）与播放状态解耦
        （第四轮 A 续修）：结构按结构代际缓存，播放进度写不
        使其失效；merged_ps 只对本页组现算叠加（完整行自带
        ps_*），进度写后 UserData 立即反映新值。带 ps 过滤的
        查询另走 playstate 组合代际 + SWR 的过滤结果缓存，
        不阻塞默认列表。
        """
        if ids:
            primaries: list[dict] = []
            version_map: dict[int, list[dict]] = {}
            seen: set[int] = set()
            for raw_id in ids:
                if not (str(raw_id).isdigit() or isinstance(raw_id, int)):
                    continue
                group = self.ms_version_group(int(raw_id), user_id=user_id)
                if not group:
                    continue
                primary = group[0]
                pid = int(primary["id"])
                if pid in seen:
                    continue
                if types and str(primary.get("type")) not in (
                        str(t).lower() for t in types):
                    continue
                seen.add(pid)
                primaries.append(primary)
                version_map[pid] = group
            total = len(primaries)
            page_start = max(0, int(start or 0))
            page_limit = 10000 if limit is None else max(0, int(limit))
            page = primaries[page_start:page_start + page_limit]
            return page, total, {
                int(p["id"]): version_map[int(p["id"])] for p in page}
        where_sql, params, order = self._ms_items_where(
            library_id=library_id, parent_id=parent_id,
            recursive=recursive, types=types, search=search,
            sort=sort, sort_order=sort_order, user_id=user_id,
            include_ps_filters=False)
        if where_sql is None:
            return [], 0, {}
        # 分组结构缓存（结构代际 + SWR）：热请求只剩本页完整行
        # 取数；结构代际变化后旧分组先行、后台重建，避免首击
        # 同步冷建数秒。播放进度写不递增结构代际，结构缓存在
        # 播放期间保持命中（旧实现进度写冲代际致恒冷重建）。
        # 结构输入全部由代际覆盖（条目/流），新鲜窗放宽至
        # 300 秒：无变更时不周期性重建与播放抢 CPU（搜索结构
        # 另受搜索索引新鲜度影响，保持 30 秒窗）。
        # 搜索走内存索引的相关性分组结构（不经 LIKE 全表扫描）。
        # DatePlayed 排序的组序依赖该用户 last_played_at：该结构
        # 改按 playstate 组合代际缓存（SWR），其余排序结构与
        # 用户/播放状态无关，跨用户共享同一份。
        ps_ordered = user_id is not None and str(
            sort or "SortName").strip().lower() in (
                "dateplayed", "lastplayed")
        if search:
            structure_key: Any = (
                "search_grouped_structure",
                str(search).strip().casefold(),
                tuple(sorted(str(t).lower() for t in (types or ()))),
                library_id, parent_id, recursive,
                str(sort), str(sort_order))

            def _get_structure() -> tuple[int, list[tuple[int, list[int]]]]:
                return self._ms_count_cached(
                    structure_key,
                    lambda: self._ms_search_grouped_structure_compute(
                        search=search, types=types,
                        library_id=library_id, parent_id=parent_id,
                        recursive=recursive, sort=sort,
                        sort_order=sort_order),
                    swr=True)
        elif ps_ordered:
            structure_key = (
                "grouped", where_sql, tuple(params), order,
                int(user_id), "ps_order")

            def _get_structure() -> tuple[int, list[tuple[int, list[int]]]]:
                return self._ms_count_cached(
                    structure_key,
                    lambda: self._ms_grouped_structure_compute(
                        where_sql, params, order,
                        ps_order_user=int(user_id)),
                    scope="playstate", swr=True,
                    fresh_ttl=300.0, swr_ttl=3600.0)
        else:
            structure_key = ("grouped", where_sql, tuple(params), order)

            def _get_structure() -> tuple[int, list[tuple[int, list[int]]]]:
                return self._ms_count_cached(
                    structure_key,
                    lambda: self._ms_grouped_structure_compute(
                        where_sql, params, order),
                    swr=True, fresh_ttl=300.0, swr_ttl=3600.0)
        ps_filtered = user_id is not None and (
            played is not None or favorite is not None
            or resumable is not None)
        if ps_filtered:
            # ps 过滤需全组 merged_ps 判定：单独缓存过滤结果
            # （playstate 组合代际 + SWR 后台重建，请求先行旧值），
            # 重建只做结构命中 + 用户 ps 全取 + 逐组合并，不再
            # 瘦身重建整库分组；默认列表不受其影响。
            total, grouped = self._ms_count_cached(
                ("grouped_ps", structure_key, int(user_id),
                 played, favorite, resumable),
                lambda: self._ms_grouped_ps_filter_compute(
                    _get_structure(), int(user_id),
                    played, favorite, resumable),
                scope="playstate", swr=True,
                fresh_ttl=300.0, swr_ttl=3600.0)
        else:
            total, grouped = _get_structure()
        page_start = max(0, int(start or 0))
        page_limit = 10000 if limit is None else max(0, int(limit))
        page_groups = grouped[page_start:page_start + page_limit]
        if not page_groups:
            return [], total, {}
        member_ids = [
            mid for _pid, ordered_ids in page_groups
            for mid in ordered_ids]
        full = self._ms_fetch_full_rows(member_ids, user_id=user_id)
        primaries: list[dict] = []
        version_map: dict[int, list[dict]] = {}
        for _pid, ordered_ids in page_groups:
            members = [
                full[mid] for mid in ordered_ids if mid in full]
            if not members:
                continue
            primary = members[0]
            if user_id is not None and len(members) > 1:
                # merged_ps 按页现算：完整行自带最新 ps_*，
                # 进度写入后立即反映（单成员组保持行内 ps_* 原样，
                # 与旧实现口径一致）
                primary.update(self._ms_merged_ps(members))
            primaries.append(primary)
            version_map[int(primary["id"])] = members
        return primaries, total, version_map

    def ms_recent_aggregated(
        self, *, start: int = 0, limit: int = 24,
        user_id: int | None = None,
    ) -> tuple[list[dict], int, dict[int, list[dict]]]:
        """最近添加聚合：一部剧一张卡、一部电影一张卡。

        剧集以其最新入库集的 added_at 排序（同剧多集同时入库
        只出一张，带「更新至 S#E#」与集数）；电影按多版本组
        合并。返回 (主条目页, 总数, 版本映射)，口径与
        ms_query_items_grouped 一致；聚合序经 30 秒+代际缓存。
        """
        def _compute() -> list[tuple[int, str]]:
            rows = self.query_all_ro_batched(
                "WITH ep AS ("
                " SELECT s.parent_id AS series_id, MAX(e.added_at) AS act"
                " FROM ms_items e JOIN ms_items s ON e.parent_id = s.id"
                " WHERE e.type='episode' AND s.type='season'"
                " GROUP BY s.parent_id) "
                "SELECT id, kind FROM ("
                " SELECT i.id AS id, 'series' AS kind,"
                " COALESCE(ep.act, i.added_at) AS act"
                " FROM ms_items i LEFT JOIN ep ON ep.series_id = i.id"
                " WHERE i.type='series'"
                " UNION ALL"
                " SELECT MIN(id) AS id, 'movie' AS kind,"
                " MAX(added_at) AS act FROM ms_items"
                " WHERE type='movie'"
                " GROUP BY library_id,"
                " CASE WHEN COALESCE(tmdb_id,0)>0 THEN tmdb_id ELSE -id END"
                ") ORDER BY act DESC, id DESC")
            return [(int(r["id"]), str(r["kind"])) for r in rows]

        # 聚合序只依赖条目 added_at（结构代际覆盖）：新鲜窗放宽，
        # 播放进度写不冲缓存、无变更时不周期性重建
        ordered = list(self._ms_count_cached(
            "recent_aggregated", _compute, swr=True,
            fresh_ttl=300.0, swr_ttl=3600.0))
        total = len(ordered)
        page_start = max(0, int(start or 0))
        page_limit = max(0, int(limit or 0))
        page = ordered[page_start:page_start + page_limit]
        if not page:
            return [], total, {}
        rows, _t, version_map = self.ms_query_items_grouped(
            ids=[pid for pid, _kind in page], user_id=user_id)
        series_ids = [int(r["id"]) for r in rows
                      if str(r.get("type")) == "series"]
        labels: dict[int, tuple[str, int]] = {}
        if series_ids:
            marks = ",".join("?" * len(series_ids))
            for r in self.query_all(
                    "SELECT s.parent_id AS sid,"
                    " MAX(e.season_no*100000+e.episode_no) AS mx,"
                    " COUNT(*) AS c FROM ms_items e"
                    " JOIN ms_items s ON e.parent_id = s.id"
                    f" WHERE e.type='episode' AND s.parent_id IN ({marks})"
                    " GROUP BY s.parent_id", tuple(series_ids)):
                mx = int(r["mx"] or 0)
                season_no, episode_no = divmod(mx, 100000)
                label = (f"更新至 E{episode_no}" if season_no <= 1
                         else f"更新至 S{season_no}E{episode_no}")
                labels[int(r["sid"])] = (label, int(r["c"] or 0))
        out: list[dict] = []
        for r in rows:
            row = dict(r)
            hit = labels.get(int(row["id"]))
            if hit:
                row["recent_label"] = hit[0]
                row["episode_count"] = hit[1]
            out.append(row)
        return out, total, version_map

    def ms_version_group(
        self, item_id: int, user_id: int | None = None,
        row: dict | None = None,
    ) -> list[dict]:
        """单条目的多版本组成员行列表（主版本在首位）。

        成员为完整行（主版本优先），主条目行 ps_* 已合并
        （user_id 给定时）。条目不存在返回空列表；不分组类型
        （剧集/季/人物/无集号单集）组内仅自身。
        """
        from .mediaserver.versions import group_key, order_versions

        item_id = int(item_id)
        # row 为调用方已取的完整行（含 series_id/season_no_fb
        # 关联字段，如 ms_get_item_full 结果）时复用，省一次查询
        if row is not None and int(row.get("id") or 0) == item_id:
            if user_id is not None and "ps_position_ticks" not in row:
                # 复用行未带播放状态时补齐，避免组内合并丢进度
                ps = self.ms_get_playstate(int(user_id), item_id) or {}
                row = dict(row)
                row.update({
                    "ps_position_ticks": int(ps.get("position_ticks") or 0),
                    "ps_play_count": int(ps.get("play_count") or 0),
                    "ps_played": int(ps.get("played") or 0),
                    "ps_favorite": int(ps.get("favorite") or 0),
                    "ps_last_played_at": ps.get("last_played_at"),
                })
            full = {item_id: row}
        else:
            full = self._ms_fetch_full_rows([item_id], user_id=user_id)
        row = full.get(item_id)
        if row is None:
            return []
        key = group_key(row)
        member_ids = [item_id]
        if key is not None and key[0] == "ep":
            _kind, series_id, season_no, episode_no = key
            # 以季行 parent 索引驱动：防规划器改扫全部单集
            # （type 索引 3.8 万行）逐个探季行，单查约 200ms
            rows = self.query_all(
                "SELECT e.id AS id FROM ms_items s "
                "INDEXED BY idx_ms_items_parent_type_ep "
                "CROSS JOIN ms_items e "
                "INDEXED BY idx_ms_items_parent_type_ep "
                "ON e.parent_id=s.id "
                "WHERE s.parent_id=? AND e.type='episode' "
                "AND COALESCE(e.season_no, s.season_no, 0)=? "
                "AND e.episode_no=? "
                "UNION "
                "SELECT e.id AS id FROM ms_items e "
                "INDEXED BY idx_ms_items_parent_type_ep "
                "WHERE e.parent_id=? AND e.type='episode' "
                "AND COALESCE(e.season_no, 0)=? AND e.episode_no=?",
                (int(series_id), int(season_no), int(episode_no),
                 int(series_id), int(season_no), int(episode_no)))
            member_ids = sorted({int(r["id"]) for r in rows} | {item_id})
        elif key is not None and key[0] == "manual":
            _kind, library_id, manual_key = key
            rows = self.query_all(
                "SELECT id FROM ms_items WHERE library_id=? "
                "AND manual_group_key=? AND type IN ('movie','episode')",
                (int(library_id), str(manual_key)))
            member_ids = sorted({int(r["id"]) for r in rows} | {item_id})
        elif key is not None and key[0] == "mv":
            _kind, library_id, tmdb_id = key
            rows = self.query_all(
                "SELECT id FROM ms_items WHERE library_id=? "
                "AND tmdb_id=? AND type='movie'",
                (int(library_id), int(tmdb_id)))
            member_ids = sorted({int(r["id"]) for r in rows} | {item_id})
        elif key is not None and key[0] == "mv-stem":
            from .mediaserver.versions import normalized_stem

            _kind, library_id, stem = key
            # stem 最长 token 必为文件名子串：先以 LIKE 预筛，
            # 避免对库内全部无 tmdb 电影逐行算 stem
            tokens = [t for t in stem.split() if len(t) >= 2]
            if tokens:
                pattern = f"%{self._ms_escape_like(max(tokens, key=len))}%"
                rows = self.query_all(
                    "SELECT id, path, source_path FROM ms_items "
                    "WHERE library_id=? AND type='movie' "
                    "AND (tmdb_id IS NULL OR tmdb_id=0) "
                    "AND (path LIKE ? ESCAPE '\\' "
                    "OR source_path LIKE ? ESCAPE '\\')",
                    (int(library_id), pattern, pattern))
            else:
                rows = self.query_all(
                    "SELECT id, path, source_path FROM ms_items "
                    "WHERE library_id=? AND type='movie' "
                    "AND (tmdb_id IS NULL OR tmdb_id=0)",
                    (int(library_id),))
            member_ids = sorted(
                {int(r["id"]) for r in rows
                 if normalized_stem(r) == stem} | {item_id})
        missing = [i for i in member_ids if i not in full]
        if missing:
            full.update(
                self._ms_fetch_full_rows(missing, user_id=user_id))
        members = [full[i] for i in member_ids if i in full]
        if not members:
            return []
        scores = (
            self.ms_media_version_scores(member_ids)
            if len(members) > 1 else {})
        ordered = order_versions(members, scores=scores)
        primary = ordered[0]
        if user_id is not None and len(ordered) > 1:
            primary.update(self._ms_merged_ps(ordered))
        return ordered

    def ms_version_primary_id(self, item_id: int) -> int:
        """条目所属多版本组的主条目 id（不存在时原样返回）。"""
        group = self.ms_version_group(int(item_id))
        if not group:
            return int(item_id)
        return int(group[0]["id"])

    def ms_children(
        self, parent_id: int, user_id: int | None = None
    ) -> list[dict]:
        rows, _total = self.ms_query_items(
            parent_id=int(parent_id), user_id=user_id,
            sort="SortName", limit=None)
        rows.sort(key=lambda r: (
            int(r.get("season_no") or 0), int(r.get("episode_no") or 0),
            str(r.get("sort_name") or "")))
        return rows

    def ms_children_batch(
        self, parent_ids: Sequence[int], user_id: int | None = None
    ) -> dict[int, list[dict]]:
        """多个父条目的直接子级一次查回（剧集详情季集组装用）。

        返回 {parent_id: [child...]}，子级按季/集号排序；无子级
        的父条目对应空列表。旧路径逐季 ms_children 是 N+1 查询。
        """
        clean = [int(p) for p in parent_ids if p]
        result: dict[int, list[dict]] = {p: [] for p in clean}
        if not clean:
            return result
        marks = ", ".join("?" for _ in clean)
        if user_id is not None:
            rows = self.query_all(
                self._MS_ITEM_SELECT_BASE_PS
                + f"WHERE i.parent_id IN ({marks}) AND i.type != 'person'",
                tuple([int(user_id), *clean]))
        else:
            rows = self.query_all(
                self._MS_ITEM_SELECT_BASE
                + f"WHERE i.parent_id IN ({marks}) AND i.type != 'person'",
                tuple(clean))
        self._ms_attach_counts(rows)
        for row in rows:
            pid = row.get("parent_id")
            if pid is not None and int(pid) in result:
                result[int(pid)].append(row)
        for children in result.values():
            children.sort(key=lambda r: (
                int(r.get("season_no") or 0),
                int(r.get("episode_no") or 0),
                str(r.get("sort_name") or "")))
        return result

    def _ms_delete_item_ids(self, conn: sqlite3.Connection,
                            item_ids: list[int]) -> int:
        deleted = 0
        for start in range(0, len(item_ids), 500):
            chunk = item_ids[start:start + 500]
            marks = ", ".join("?" for _ in chunk)
            conn.execute(
                f"DELETE FROM ms_playstate WHERE item_id IN ({marks})", chunk)
            conn.execute(
                f"DELETE FROM ms_subtitles WHERE item_id IN ({marks})", chunk)
            conn.execute(
                f"DELETE FROM ms_media_streams WHERE item_id IN ({marks})",
                chunk)
            conn.execute(
                f"DELETE FROM ms_item_people WHERE item_id IN ({marks}) "
                f"OR person_id IN ({marks})", (*chunk, *chunk))
            cur = conn.execute(
                f"DELETE FROM ms_items WHERE id IN ({marks})", chunk)
            deleted += int(cur.rowcount)
        return deleted

    def ms_delete_items_not_seen(
        self, library_id: int, seen_paths: Sequence[str],
        roots: Sequence[str] | None = None,
    ) -> int:
        """删除库中 path 不在 seen_paths 的条目（增量扫描清理）。

        先在内存比对存量 (id, path) 求差集，再分批删除并级联清理
        playstate/字幕；随后清掉失去子条目的季/剧空壳。返回删除条数。

        ``roots`` 非空时只处理位于这些根之下的条目（本轮已扫的根）；
        未扫根（被移除/扫描失败）下的条目本轮不删除。
        """
        library_id = int(library_id)
        seen = {str(p) for p in seen_paths}
        scope_roots = [str(r).rstrip("/") for r in (roots or []) if str(r)]
        with self.connection() as conn:
            rows = conn.execute(
                "SELECT id, path FROM ms_items WHERE library_id=?",
                (library_id,)).fetchall()
            stale = [
                int(r[0]) for r in rows
                if str(r[1] or "") not in seen
                and (not scope_roots
                     or self._path_under_roots(str(r[1] or ""), scope_roots))]
            deleted = self._ms_delete_item_ids(conn, stale)
            deleted += self._ms_delete_empty_shells(conn, library_id,
                                                    scope_roots)
        if deleted:
            self._ms_bump_generation()
        return deleted

    def _ms_delete_empty_shells(
        self, conn: Any, library_id: int,
        scope_roots: list[str] | None = None,
    ) -> int:
        """清掉失去子条目的季/剧空壳（roots 非空时只清作用域内）。"""
        deleted = 0
        for _ in range(3):
            rows = conn.execute(
                "SELECT id, path FROM ms_items WHERE library_id=? "
                "AND type IN ('season', 'series', 'folder') AND id NOT IN "
                "(SELECT DISTINCT parent_id FROM ms_items "
                "WHERE parent_id IS NOT NULL)",
                (library_id,)).fetchall()
            shell_ids = [
                int(r[0]) for r in rows
                if not scope_roots
                or self._path_under_roots(str(r[1] or ""), scope_roots)]
            if not shell_ids:
                break
            deleted += self._ms_delete_item_ids(conn, shell_ids)
        return deleted

    def ms_library_item_index(self, library_id: int) -> dict[str, dict]:
        """库内条目 path -> {source_path, cloud_file_id, file_size,
        file_mtime} 索引（API 扫描增量复用 STRM 源与变化判定用）。"""
        rows = self.query_all(
            "SELECT path, source_path, cloud_file_id, file_size, "
            "file_mtime FROM ms_items WHERE library_id=?",
            (int(library_id),))
        return {str(r.get("path") or ""): r for r in rows}

    def ms_mark_missing_items(
        self, library_id: int, seen_paths: Sequence[str],
        threshold: int = 2, roots: Sequence[str] | None = None,
    ) -> tuple[int, int]:
        """API 扫描的防误删删除：未见条目 missing_rounds+1，连续
        ``threshold`` 轮缺失才删除；见到的条目清零。

        返回 (本轮删除数, 已标记待删数)。季/剧空壳清理与
        ms_delete_items_not_seen 一致（仅在有删除时执行）。
        ``roots`` 非空时只标记/删除位于这些根之下的条目。
        """
        library_id = int(library_id)
        seen = {str(p) for p in seen_paths}
        scope_roots = [str(r).rstrip("/") for r in (roots or []) if str(r)]
        with self.connection() as conn:
            rows = conn.execute(
                "SELECT id, path, missing_rounds FROM ms_items "
                "WHERE library_id=?", (library_id,)).fetchall()
            to_delete: list[int] = []
            pending = 0
            reset_ids: list[int] = []
            bump_ids: list[int] = []
            for row in rows:
                item_id, path, rounds = int(row[0]), str(row[1] or ""), int(row[2] or 0)
                if scope_roots and not self._path_under_roots(
                        path, scope_roots):
                    continue
                if path in seen:
                    if rounds:
                        reset_ids.append(item_id)
                    continue
                rounds += 1
                if rounds >= max(1, int(threshold)):
                    to_delete.append(item_id)
                else:
                    bump_ids.append(item_id)
                    pending += 1
            for start in range(0, len(reset_ids), 500):
                chunk = reset_ids[start:start + 500]
                marks = ",".join("?" * len(chunk))
                conn.execute(
                    f"UPDATE ms_items SET missing_rounds=0 WHERE id IN ({marks})",
                    chunk)
            for start in range(0, len(bump_ids), 500):
                chunk = bump_ids[start:start + 500]
                marks = ",".join("?" * len(chunk))
                conn.execute(
                    "UPDATE ms_items SET missing_rounds=missing_rounds+1 "
                    f"WHERE id IN ({marks})", chunk)
            deleted = self._ms_delete_item_ids(conn, to_delete)
            if deleted:
                deleted += self._ms_delete_empty_shells(
                    conn, library_id, scope_roots)
        if deleted:
            self._ms_bump_generation()
        return deleted, pending

    def ms_recent(
        self, limit: int = 20, user_id: int | None = None,
        types: Sequence[str] | None = None, library_id: int | None = None,
        start: int = 0, grouped: bool = False,
    ) -> list[dict]:
        if grouped:
            rows, _total, _vm = self.ms_query_items_grouped(
                library_id=library_id, recursive=True,
                types=types or ("movie", "series", "episode", "video"),
                sort="DateCreated", sort_order="Descending",
                start=start, limit=max(1, int(limit or 20)),
                user_id=user_id)
            return rows
        rows, _total = self.ms_query_items(
            library_id=library_id, recursive=True,
            types=types or ("movie", "series", "episode", "video"),
            sort="DateCreated", sort_order="Descending",
            start=start, limit=max(1, int(limit or 20)), user_id=user_id)
        return rows

    def ms_resume(
        self, user_id: int, limit: int = 12, start: int = 0,
        grouped: bool = False,
    ) -> list[dict]:
        if grouped:
            rows = self.query_all(
                self._MS_ITEM_SELECT_BASE_PS
                + "WHERE ps.user_id=? AND ps.position_ticks>0 "
                  "AND ps.played=0 AND i.type IN ('movie', 'episode', 'video') "
                  "ORDER BY ps.last_played_at DESC, ps.item_id DESC "
                  "LIMIT 10000",
                (int(user_id), int(user_id)))
            self._ms_attach_counts(rows)
            primaries, _vm = self.ms_group_item_rows(rows, user_id=user_id)
            resumable = [
                p for p in primaries
                if int(p.get("ps_position_ticks") or 0) > 0
                and not p.get("ps_played")]
            resumable.sort(
                key=lambda p: (str(p.get("ps_last_played_at") or ""),
                               int(p["id"])), reverse=True)
            page_start = max(0, int(start or 0))
            return resumable[page_start:page_start + max(1, int(limit or 12))]
        rows = self.query_all(
            self._MS_ITEM_SELECT_BASE_PS
            + "WHERE ps.user_id=? AND ps.position_ticks>0 AND ps.played=0 "
              "AND i.type IN ('movie', 'episode', 'video') "
              "ORDER BY ps.last_played_at DESC, ps.item_id DESC "
              "LIMIT ? OFFSET ?",
            (int(user_id), int(user_id), max(1, int(limit or 12)),
             max(0, int(start or 0))))
        return self._ms_attach_counts(rows)

    def ms_next_up(
        self, user_id: int, limit: int = 12, grouped: bool = False,
    ) -> list[dict]:
        """下一集：用户已开始的每部剧取第一集未看且不在续播中的集。

        按该剧最近播放时间倒序，每剧一集。先用 CTE 一次算出每剧
        活跃度，再窗口函数取每剧第一集，避免逐行相关子查询。
        grouped 时按多版本组判定未看（组内任一版本已看/续播
        即整集跳过），返回主条目。
        """
        uid = int(user_id)
        if grouped:
            activity = self.query_all(
                "SELECT s.parent_id AS series_id, "
                "MAX(p.last_played_at) AS last_activity "
                "FROM ms_playstate p "
                "JOIN ms_items e ON e.id=p.item_id "
                "JOIN ms_items s ON s.id=e.parent_id "
                "WHERE p.user_id=? AND e.type='episode' "
                "AND (p.played=1 OR p.play_count>0 OR p.position_ticks>0) "
                "GROUP BY s.parent_id", (uid,))
            if not activity:
                return []
            series_ids = [int(r["series_id"]) for r in activity]
            # 先按剧取季、再按季取单集瘦身行（parent 索引驱动），
            # 分组/挑选后仅对命中集取完整行；旧路径对全部单集
            # 取完整行（含逐行计数子查询）。
            marks = ", ".join("?" for _ in series_ids)
            season_rows = self.query_all(
                "SELECT id, parent_id, season_no FROM ms_items "
                f"WHERE parent_id IN ({marks}) AND type='season'",
                tuple(series_ids))
            if not season_rows:
                return []
            season_map = {
                int(r["id"]): (int(r["parent_id"]), r.get("season_no"))
                for r in season_rows}
            season_ids = sorted(season_map)
            episodes: list[dict] = []
            for start in range(0, len(season_ids), 500):
                chunk = season_ids[start:start + 500]
                marks = ", ".join("?" for _ in chunk)
                episodes.extend(self.query_all(
                    "SELECT i.id, i.type, i.library_id, i.tmdb_id, "
                    "i.parent_id, i.season_no, i.episode_no, i.path, "
                    "i.source_path, i.poster_path, "
                    "COALESCE(ps.position_ticks, 0) AS ps_position_ticks, "
                    "COALESCE(ps.play_count, 0) AS ps_play_count, "
                    "COALESCE(ps.played, 0) AS ps_played, "
                    "COALESCE(ps.favorite, 0) AS ps_favorite, "
                    "ps.last_played_at AS ps_last_played_at "
                    "FROM ms_items i "
                    "LEFT JOIN ms_playstate ps ON ps.item_id=i.id "
                    "AND ps.user_id=? "
                    f"WHERE i.parent_id IN ({marks}) "
                    "AND i.type='episode'",
                    tuple([uid, *chunk])))
            for ep in episodes:
                season = season_map.get(int(ep.get("parent_id") or 0))
                ep["series_id"] = season[0] if season else None
                ep["season_no_fb"] = season[1] if season else None
            primaries, _vm = self.ms_group_item_rows(
                episodes, user_id=uid)
            activity_map = {
                int(r["series_id"]): str(r.get("last_activity") or "")
                for r in activity}
            by_series: dict[int, list[dict]] = {}
            for ep in primaries:
                by_series.setdefault(
                    int(ep.get("series_id") or 0), []).append(ep)
            picks: list[dict] = []
            for series_id, eps in by_series.items():
                eps.sort(key=lambda e: (
                    int(e.get("season_no") or e.get("season_no_fb") or 0),
                    int(e.get("episode_no") or 0), int(e["id"])))
                for ep in eps:
                    if not ep.get("ps_played") and not int(
                            ep.get("ps_position_ticks") or 0):
                        picks.append(ep)
                        break
            picks.sort(
                key=lambda e: (
                    activity_map.get(int(e.get("series_id") or 0), ""),
                    int(e["id"])), reverse=True)
            picks = picks[:max(1, int(limit or 12))]
            if not picks:
                return []
            full = self._ms_fetch_full_rows(
                [int(p["id"]) for p in picks], user_id=uid)
            result = []
            for pick in picks:
                row = full.get(int(pick["id"]))
                if row is None:
                    continue
                # 主条目行播放状态替换为组内合并值（瘦身行已合并）
                for field in ("ps_position_ticks", "ps_play_count",
                              "ps_played", "ps_favorite",
                              "ps_last_played_at"):
                    if field in pick:
                        row[field] = pick[field]
                result.append(row)
            return result
        id_rows = self.query_all(
            "WITH activity AS ("
            "SELECT s.parent_id AS series_id, "
            "MAX(p.last_played_at) AS last_activity "
            "FROM ms_playstate p "
            "JOIN ms_items e ON e.id=p.item_id "
            "JOIN ms_items s ON s.id=e.parent_id "
            "WHERE p.user_id=? AND e.type='episode' "
            "AND (p.played=1 OR p.play_count>0 OR p.position_ticks>0) "
            "GROUP BY s.parent_id), "
            "ranked AS ("
            "SELECT i.id AS id, activity.last_activity AS last_activity, "
            "ROW_NUMBER() OVER (PARTITION BY series.id "
            "ORDER BY COALESCE(i.season_no, 0), "
            "COALESCE(i.episode_no, 0), i.id) AS rn "
            "FROM ms_items i "
            "JOIN ms_items season ON season.id=i.parent_id "
            "JOIN ms_items series ON series.id=season.parent_id "
            "JOIN activity ON activity.series_id=series.id "
            "LEFT JOIN ms_playstate ps ON ps.item_id=i.id AND ps.user_id=? "
            "WHERE i.type='episode' AND COALESCE(ps.played, 0)=0 "
            "AND COALESCE(ps.position_ticks, 0)=0) "
            "SELECT id FROM ranked WHERE rn=1 "
            "ORDER BY COALESCE(last_activity, '') DESC, id LIMIT ?",
            (uid, uid, max(1, int(limit or 12))))
        page_ids = [int(r["id"]) for r in id_rows]
        if not page_ids:
            return []
        by_id = self._ms_fetch_full_rows(page_ids, user_id=uid)
        return [by_id[i] for i in page_ids if i in by_id]

    # -- ms_playstate ------------------------------------------------------
    def ms_get_playstate(self, user_id: int, item_id: int) -> dict | None:
        return self.query_one(
            "SELECT * FROM ms_playstate WHERE user_id=? AND item_id=?",
            (int(user_id), int(item_id)))

    def ms_get_playstates_batch(
        self, user_id: int, item_ids: Sequence[int]
    ) -> dict[int, dict]:
        """多条目播放状态一次查回：{item_id: playstate 行}。

        供列表组装给未带 ps_* 字段的行（如 /Persons 人物行）
        批量补播放状态，替代逐条 ms_get_playstate。无记录的
        条目不在结果中（调用方按无播放状态处理）。"""
        clean = sorted({int(i) for i in item_ids or [] if i})
        result: dict[int, dict] = {}
        if not clean:
            return result
        for start in range(0, len(clean), 500):
            chunk = clean[start:start + 500]
            marks = ", ".join("?" for _ in chunk)
            rows = self.query_all(
                "SELECT * FROM ms_playstate "
                f"WHERE user_id=? AND item_id IN ({marks})",
                (int(user_id), *chunk))
            for row in rows:
                result[int(row["item_id"])] = row
        return result

    def ms_upsert_playstate(
        self, user_id: int, item_id: int, *,
        position_ticks: int | None = None, play_count: int | None = None,
        played: bool | int | None = None, favorite: bool | int | None = None,
        last_played_at: str | None = None,
    ) -> dict:
        """部分更新播放状态（只写传入字段），返回更新后的行。"""
        user_id = int(user_id)
        item_id = int(item_id)
        existing = self.ms_get_playstate(user_id, item_id)
        if existing is None:
            self.execute(
                "INSERT INTO ms_playstate (user_id, item_id, position_ticks, "
                "play_count, played, favorite, last_played_at) "
                "VALUES (?, ?, ?, ?, ?, ?, ?)",
                (user_id, item_id,
                 int(position_ticks or 0), int(play_count or 0),
                 _to_int_flag(played) if played is not None else 0,
                 _to_int_flag(favorite) if favorite is not None else 0,
                 last_played_at))
        else:
            updates: dict[str, Any] = {}
            if position_ticks is not None:
                updates["position_ticks"] = int(position_ticks)
            if play_count is not None:
                updates["play_count"] = int(play_count)
            if played is not None:
                updates["played"] = _to_int_flag(played)
            if favorite is not None:
                updates["favorite"] = _to_int_flag(favorite)
            if last_played_at is not None:
                updates["last_played_at"] = last_played_at
            if updates:
                assignments = ", ".join(f"{k}=?" for k in updates)
                self.execute(
                    f"UPDATE ms_playstate SET {assignments} "
                    "WHERE user_id=? AND item_id=?",
                    (*updates.values(), user_id, item_id))
        self._ms_bump_generation("playstate")
        return self.ms_get_playstate(user_id, item_id) or {
            "user_id": user_id, "item_id": item_id, "position_ticks": 0,
            "play_count": 0, "played": 0, "favorite": 0,
            "last_played_at": None,
        }

    def ms_playback_activity(self, limit: int = 20) -> list[dict]:
        """最近播放活动（面板用）：按 last_played_at 倒序取最近 N 条。"""
        return self.query_all(
            "SELECT ps.user_id AS user_id, u.name AS user_name, "
            "ps.item_id AS item_id, i.name AS item_name, "
            "i.type AS item_type, i.runtime_ticks AS runtime_ticks, "
            "ps.position_ticks AS position_ticks, "
            "ps.play_count AS play_count, ps.played AS played, "
            "ps.favorite AS favorite, ps.last_played_at AS last_played_at "
            "FROM ms_playstate ps "
            "JOIN ms_items i ON i.id=ps.item_id "
            "LEFT JOIN ms_users u ON u.id=ps.user_id "
            "WHERE ps.last_played_at IS NOT NULL AND ps.last_played_at != '' "
            "ORDER BY ps.last_played_at DESC, ps.item_id DESC LIMIT ?",
            (max(1, int(limit or 20)),))

    def ms_playback_stats(self) -> dict[str, int]:
        """播放概览计数（30 秒缓存）：继续观看/已播/收藏/总记录。"""

        def _compute() -> dict[str, int]:
            row = self.query_one(
                "SELECT COUNT(*) AS total, "
                "SUM(CASE WHEN position_ticks>0 AND played=0 "
                "THEN 1 ELSE 0 END) AS resumable, "
                "SUM(CASE WHEN played=1 THEN 1 ELSE 0 END) AS played, "
                "SUM(CASE WHEN favorite=1 THEN 1 ELSE 0 END) AS favorite "
                "FROM ms_playstate") or {}
            return {
                "total": int(row.get("total") or 0),
                "resumable": int(row.get("resumable") or 0),
                "played": int(row.get("played") or 0),
                "favorite": int(row.get("favorite") or 0),
            }

        # 播放统计依赖播放状态：按 playstate 组合代际失效
        return dict(self._ms_count_cached(
            "playback_stats", _compute, scope="playstate"))

    def ms_users_with_activity(self) -> list[dict]:
        """媒体用户列表 + 最近登录（token last_seen 最大值）与播放计数。"""
        return self.query_all(
            "SELECT u.*, "
            "(SELECT MAX(t.last_seen) FROM ms_tokens t "
            "WHERE t.user_id=u.id) AS last_seen, "
            "(SELECT COUNT(*) FROM ms_playstate p "
            "WHERE p.user_id=u.id) AS playstate_count "
            "FROM ms_users u ORDER BY u.id")

    # -- ms_subtitles ------------------------------------------------------
    def ms_list_subtitles(self, item_id: int) -> list[dict]:
        return self.query_all(
            "SELECT * FROM ms_subtitles WHERE item_id=? "
            "ORDER BY index_no, id",
            (int(item_id),))

    def ms_list_subtitles_batch(
        self, item_ids: Sequence[int],
    ) -> dict[int, list[dict]]:
        clean = [int(i) for i in item_ids or [] if i]
        result: dict[int, list[dict]] = {i: [] for i in clean}
        if not clean:
            return result
        for start in range(0, len(clean), 500):
            chunk = clean[start:start + 500]
            marks = ", ".join("?" for _ in chunk)
            rows = self.query_all(
                "SELECT * FROM ms_subtitles "
                f"WHERE item_id IN ({marks}) ORDER BY index_no, id",
                tuple(chunk))
            for row in rows:
                result.setdefault(int(row["item_id"]), []).append(row)
        return result

    def ms_replace_subtitles(self, item_id: int, subs: Sequence[dict]) -> int:
        return self.ms_replace_subtitles_batch({int(item_id): list(subs)})

    def ms_replace_subtitles_batch(
        self, mapping: dict[int, Sequence[dict]]
    ) -> int:
        """批量替换字幕关联（单事务）：mapping 为 item_id -> 字幕列表。

        每条字幕 dict 含 path/language/codec；index_no 按列表顺序从 0 编号，
        同路径去重。返回写入的字幕总条数。
        """
        total = 0
        with self.connection() as conn:
            for item_id, subs in mapping.items():
                conn.execute(
                    "DELETE FROM ms_subtitles WHERE item_id=?",
                    (int(item_id),))
                seen_paths: set[str] = set()
                index_no = 0
                for sub in subs or []:
                    path = str((sub or {}).get("path") or "")
                    if not path or path in seen_paths:
                        continue
                    seen_paths.add(path)
                    conn.execute(
                        "INSERT INTO ms_subtitles "
                        "(item_id, path, language, codec, index_no) "
                        "VALUES (?, ?, ?, ?, ?)",
                        (int(item_id), path,
                         str((sub or {}).get("language") or ""),
                         str((sub or {}).get("codec") or ""),
                         index_no))
                    index_no += 1
                    total += 1
        return total

    def ms_subtitle_item_ids(self, library_id: int) -> set[int]:
        rows = self.query_all(
            "SELECT DISTINCT s.item_id AS item_id FROM ms_subtitles s "
            "JOIN ms_items i ON i.id=s.item_id WHERE i.library_id=?",
            (int(library_id),))
        return {int(r["item_id"]) for r in rows}

    # -- ms_media_streams --------------------------------------------------
    @staticmethod
    @lru_cache(maxsize=8192)
    def _ms_parse_streams_json_cached(raw: str) -> tuple[dict, ...]:
        """streams_json 解析缓存（原文为键，列表热路径免重复 loads）。

        返回共享元组，调用方须拷贝字典后再用（见
        _ms_parse_streams_json）。"""
        try:
            parsed = json.loads(raw)
        except (TypeError, ValueError):
            return ()
        if isinstance(parsed, list):
            return tuple(s for s in parsed if isinstance(s, dict))
        return ()

    @staticmethod
    def _ms_parse_streams_json(raw: Any) -> list[dict]:
        if isinstance(raw, list):
            return [dict(s) for s in raw if isinstance(s, dict)]
        return [dict(s) for s in Database._ms_parse_streams_json_cached(
            str(raw or "[]"))]

    @classmethod
    def _ms_media_streams_row(cls, row: dict | None) -> dict | None:
        if not row:
            return None
        out = dict(row)
        out["streams"] = cls._ms_parse_streams_json(out.get("streams_json"))
        return out

    def ms_set_media_streams(
        self, item_id: int, streams: Sequence[dict] | None,
        size_bytes: int | None = None, container: str = "",
        bitrate: int | None = None, probed_at: str | None = None,
        source: str = "",
    ) -> bool:
        return self.ms_set_media_streams_batch([{
            "item_id": int(item_id), "streams": list(streams or []),
            "size_bytes": size_bytes, "container": container,
            "bitrate": bitrate, "probed_at": probed_at, "source": source,
        }]) > 0

    def ms_set_media_streams_batch(self, entries: Sequence[dict]) -> int:
        """批量写入真实媒体流（单事务，覆盖更新，幂等可重跑）。"""
        written = 0
        now = now_iso()
        with self.connection() as conn:
            for entry in entries or []:
                try:
                    item_id = int((entry or {}).get("item_id") or 0)
                except (TypeError, ValueError):
                    continue
                if not item_id:
                    continue
                streams = [
                    s for s in ((entry or {}).get("streams") or [])
                    if isinstance(s, dict)]
                size_raw = (entry or {}).get("size_bytes")
                bitrate_raw = (entry or {}).get("bitrate")
                try:
                    size_bytes = int(size_raw) if size_raw else None
                except (TypeError, ValueError):
                    size_bytes = None
                try:
                    bitrate = int(bitrate_raw) if bitrate_raw else None
                except (TypeError, ValueError):
                    bitrate = None
                conn.execute(
                    "INSERT INTO ms_media_streams "
                    "(item_id, streams_json, size_bytes, container, bitrate, "
                    "probed_at, source, updated_at) "
                    "VALUES (?, ?, ?, ?, ?, ?, ?, ?) "
                    "ON CONFLICT(item_id) DO UPDATE SET "
                    "streams_json=excluded.streams_json, "
                    "size_bytes=excluded.size_bytes, "
                    "container=excluded.container, "
                    "bitrate=excluded.bitrate, "
                    "probed_at=excluded.probed_at, "
                    "source=excluded.source, "
                    "updated_at=excluded.updated_at",
                    (item_id,
                     json.dumps(streams, ensure_ascii=False),
                     size_bytes,
                     str((entry or {}).get("container") or ""),
                     bitrate,
                     str((entry or {}).get("probed_at") or "") or now,
                     str((entry or {}).get("source") or ""),
                     now))
                written += 1
        if written:
            # 真实流影响主版本评分（成员顺序）：失效分组结构缓存
            self._ms_bump_generation("structure")
        return written

    def ms_mark_media_streams_probe_failed(
        self, item_id: int, probed_at: str | None = None
    ) -> bool:
        """探测失败标记：空流 + probe_failed + probed_at（7 天后重试）。"""
        return self.ms_set_media_streams(
            int(item_id), [], probed_at=probed_at or now_iso(),
            source="probe_failed")

    def ms_get_media_streams(self, item_id: int) -> dict | None:
        row = self.query_one(
            "SELECT * FROM ms_media_streams WHERE item_id=?",
            (int(item_id),))
        return self._ms_media_streams_row(row)

    def ms_get_media_streams_batch(
        self, item_ids: Sequence[int]
    ) -> dict[int, dict]:
        clean = [int(i) for i in item_ids or [] if i]
        if not clean:
            return {}
        result: dict[int, dict] = {}
        for start in range(0, len(clean), 500):
            chunk = clean[start:start + 500]
            marks = ", ".join("?" for _ in chunk)
            rows = self.query_all(
                f"SELECT * FROM ms_media_streams WHERE item_id IN ({marks})",
                tuple(chunk))
            for row in rows:
                parsed = self._ms_media_streams_row(row)
                if parsed is not None:
                    result[int(parsed["item_id"])] = parsed
        return result

    def ms_media_version_scores(
        self, item_ids: Sequence[int]
    ) -> dict[int, tuple[int, int]]:
        """多版本主版本评分素材：{item_id: (有真实流, 最大像素)}。

        SQL JSON1 直接算像素，避免把上万条 streams_json 拉回
        Python 逐条 json 解析（分组冷建的主要成本之一）。
        口径与 versions.version_score 的真实流分支一致：
        has_real 为流数组非空，pixels 为 Video 流
        Width*Height 最大值。JSON1 不可用时回退批量解析。
        """
        clean = [int(i) for i in item_ids or [] if i]
        if not clean:
            return {}
        result: dict[int, tuple[int, int]] = {}
        try:
            for start in range(0, len(clean), 500):
                chunk = clean[start:start + 500]
                marks = ", ".join("?" for _ in chunk)
                rows = self.query_all(
                    "SELECT item_id, "
                    "CASE WHEN json_valid(streams_json) THEN "
                    "(SELECT MAX(CAST(json_extract(s.value, '$.Width') "
                    "AS INTEGER) * CAST(json_extract(s.value, "
                    "'$.Height') AS INTEGER)) "
                    "FROM json_each(streams_json) s "
                    "WHERE json_extract(s.value, '$.Type')='Video') "
                    "ELSE NULL END AS pixels, "
                    "CASE WHEN json_valid(streams_json) "
                    "AND json_array_length(streams_json) > 0 "
                    "THEN 1 ELSE 0 END AS has_real "
                    f"FROM ms_media_streams WHERE item_id IN ({marks})",
                    tuple(chunk))
                for row in rows:
                    result[int(row["item_id"])] = (
                        int(row.get("has_real") or 0),
                        int(row.get("pixels") or 0))
            return result
        except Exception:
            from .mediaserver.versions import _pixels, _real_streams

            media_map = self.ms_get_media_streams_batch(clean)
            return {
                item_id: (
                    1 if _real_streams(info) else 0,
                    _pixels(_real_streams(info)))
                for item_id, info in media_map.items()}

    def ms_items_missing_streams(
        self, limit: int = 50, after_id: int = 0,
        retry_before: str | None = None,
    ) -> list[dict]:
        """待探测条目：电影/单集且无真实流（失败标记满 7 天才重试）。

        retry_before 为 ISO 时间界：probed_at 早于它（或为空）的
        失败/空流记录重新入选；缺省按当前时间减 7 天计算。
        """
        if retry_before is None:
            retry_before = (
                datetime.now(timezone.utc) - timedelta(days=7)
            ).isoformat(timespec="seconds")
        return self.query_all(
            "SELECT i.* FROM ms_items i "
            "LEFT JOIN ms_media_streams s ON s.item_id=i.id "
            "WHERE i.type IN ('movie', 'episode', 'video') AND i.id > ? "
            "AND (s.item_id IS NULL "
            "OR ((s.streams_json IS NULL OR s.streams_json IN ('', '[]')) "
            "AND (s.probed_at IS NULL OR s.probed_at='' "
            "OR s.probed_at < ?))) "
            "ORDER BY i.id LIMIT ?",
            (int(after_id or 0), str(retry_before),
             max(1, int(limit or 50))))

    def ms_media_streams_stats(self) -> dict[str, int]:
        def _count(sql: str) -> int:
            row = self.query_one(sql) or {}
            return int(row.get("c") or 0)

        playable = _count(
            "SELECT COUNT(*) AS c FROM ms_items "
            "WHERE type IN ('movie', 'episode', 'video')")
        with_streams = _count(
            "SELECT COUNT(*) AS c FROM ms_media_streams "
            "WHERE streams_json NOT IN ('', '[]')")
        failed = _count(
            "SELECT COUNT(*) AS c FROM ms_media_streams "
            "WHERE source='probe_failed'")
        return {
            "playable": playable,
            "with_streams": with_streams,
            "pending": max(playable - with_streams, 0),
            "failed": failed,
        }

    # -- TMDB 搜索缓存 ----------------------------------------------------
    def tmdb_cache_get(self, cache_key: str) -> dict | None:
        return self.query_one(
            "SELECT * FROM tmdb_search_cache WHERE cache_key=?", (cache_key,))

    def tmdb_cache_set(
        self, cache_key: str, media_type: str, query_norm: str,
        year: int | None, payload_json: str, negative: bool,
        expires_at: float, created_at: float,
    ) -> None:
        self.execute(
            "INSERT INTO tmdb_search_cache "
            "(cache_key, media_type, query_norm, year, payload_json, negative, "
            "expires_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?) "
            "ON CONFLICT(cache_key) DO UPDATE SET media_type=excluded.media_type, "
            "query_norm=excluded.query_norm, year=excluded.year, "
            "payload_json=excluded.payload_json, negative=excluded.negative, "
            "expires_at=excluded.expires_at, created_at=excluded.created_at",
            (cache_key, media_type, query_norm,
             int(year) if year is not None else None,
             payload_json, 1 if negative else 0,
             float(expires_at), float(created_at)))

    def tmdb_cache_delete(self, cache_key: str) -> bool:
        return self.execute(
            "DELETE FROM tmdb_search_cache WHERE cache_key=?", (cache_key,)) > 0

    def tmdb_cache_prune_expired(self, now_ts: float) -> int:
        return self.execute(
            "DELETE FROM tmdb_search_cache WHERE expires_at<=?", (float(now_ts),))


# ---------------------------------------------------------------------------
# tasks CRUD
# ---------------------------------------------------------------------------
def list_tasks(db: Database) -> list[dict]:
    """全部任务，按 id 升序。"""
    return db.query_all("SELECT * FROM tasks ORDER BY id ASC")


def get_task(db: Database, task_id: int) -> dict | None:
    """按 id 取任务，不存在返回 None。"""
    return db.query_one("SELECT * FROM tasks WHERE id=?", (int(task_id),))


def create_task(db: Database, data: dict | None = None, **kwargs: Any) -> int:
    """新建任务，返回新任务 id。

    ``data`` 为 dict 或用关键字传字段（name/watch_dir/target_root/strm_root/
    category_rules/enabled/use_ai/dry_run/delete_empty_dir）。category_rules
    可传 list/dict（自动 JSON 序列化）或 JSON 字符串。
    """
    merged: dict[str, Any] = {}
    if data:
        merged.update(data)
    merged.update(kwargs)
    fields = _normalize_task_data(merged)
    fields.setdefault("name", "")
    fields.setdefault("watch_dir", "")
    fields.setdefault("target_root", "")
    fields.setdefault("strm_root", "")
    fields.setdefault("enabled", 0)
    fields.setdefault("use_ai", 1)
    fields.setdefault("dry_run", 1)
    fields.setdefault("delete_empty_dir", 1)
    now = now_iso()
    fields["created"] = now
    fields["updated"] = now
    cols = list(fields.keys())
    sql = (
        f"INSERT INTO tasks ({', '.join(cols)}) "
        f"VALUES ({', '.join('?' for _ in cols)})"
    )
    return db.execute(sql, [fields[c] for c in cols])


def update_task(db: Database, task_id: int, data: dict | None = None, **kwargs: Any) -> bool:
    """更新任务字段（只更新传入的字段），返回是否命中一行。"""
    merged: dict[str, Any] = {}
    if data:
        merged.update(data)
    merged.update(kwargs)
    fields = _normalize_task_data(merged)
    if not fields:
        return get_task(db, task_id) is not None
    fields["updated"] = now_iso()
    assignments = ", ".join(f"{c}=?" for c in fields)
    rowcount = db.execute(
        f"UPDATE tasks SET {assignments} WHERE id=?",
        [*fields.values(), int(task_id)],
    )
    return rowcount > 0


def delete_task(db: Database, task_id: int) -> bool:
    """删除任务，返回是否命中一行。历史记录保留（task_id 悬空无碍）。"""
    return db.execute("DELETE FROM tasks WHERE id=?", (int(task_id),)) > 0


# ---------------------------------------------------------------------------
# history CRUD
# ---------------------------------------------------------------------------
def add_history(db: Database, data: dict | None = None, **kwargs: Any) -> int:
    """写一条历史记录，返回新记录 id。

    recognition_json 可传 dict/list（自动 JSON 序列化）或字符串。
    """
    merged: dict[str, Any] = {}
    if data:
        merged.update(data)
    merged.update(kwargs)
    fields = _normalize_history_data(merged)
    cols = list(fields.keys())
    sql = (
        f"INSERT INTO history ({', '.join(cols)}) "
        f"VALUES ({', '.join('?' for _ in cols)})"
    )
    return db.execute(sql, [fields[c] for c in cols])


def list_history(
    db: Database, limit: int = 100, task_id: int | None = None,
    offset: int = 0,
) -> list[dict]:
    """历史记录，按 id 降序（最新在前）；可按 task_id 过滤，支持分页偏移。"""
    limit = max(1, int(limit))
    offset = max(0, int(offset or 0))
    if task_id is None:
        return db.query_all(
            "SELECT * FROM history ORDER BY id DESC LIMIT ? OFFSET ?",
            (limit, offset),
        )
    return db.query_all(
        "SELECT * FROM history WHERE task_id=? ORDER BY id DESC LIMIT ? OFFSET ?",
        (int(task_id), limit, offset),
    )


def count_history(db: Database, task_id: int | None = None) -> int:
    """历史记录总数（分页总页数计算用）；可按 task_id 过滤。"""
    if task_id is None:
        row = db.query_one("SELECT COUNT(*) AS c FROM history")
    else:
        row = db.query_one(
            "SELECT COUNT(*) AS c FROM history WHERE task_id=?", (int(task_id),))
    return int((row or {}).get("c") or 0)


def get_history(db: Database, history_id: int) -> dict | None:
    """按 id 取历史记录，不存在返回 None。"""
    return db.query_one("SELECT * FROM history WHERE id=?", (int(history_id),))


def delete_history(db: Database, history_id: int) -> bool:
    """删除一条历史记录（只删记录，不动已归档文件）；返回是否删到。"""
    if get_history(db, history_id) is None:
        return False
    db.execute("DELETE FROM history WHERE id=?", (int(history_id),))
    return True


def clear_history(db: Database) -> int:
    """清空全部历史记录（只删记录，不动已归档文件）；返回删除条数。"""
    count = count_history(db)
    db.execute("DELETE FROM history")
    return count


# ---------------------------------------------------------------------------
# file_states 辅助（watcher 用）
# ---------------------------------------------------------------------------
def get_file_state(db: Database, path: str) -> dict | None:
    return db.query_one("SELECT * FROM file_states WHERE path=?", (str(path),))


def upsert_file_state(
    db: Database,
    path: str,
    size: int,
    mtime: float,
    stable_count: int,
    processed: int = 0,
) -> None:
    db.execute(
        "INSERT INTO file_states (path, size, mtime, stable_count, processed) "
        "VALUES (?, ?, ?, ?, ?) "
        "ON CONFLICT(path) DO UPDATE SET size=excluded.size, "
        "mtime=excluded.mtime, stable_count=excluded.stable_count, "
        "processed=excluded.processed",
        (str(path), int(size), float(mtime), int(stable_count), int(processed)),
    )


def mark_file_processed(db: Database, path: str) -> None:
    db.execute(
        "UPDATE file_states SET processed=1 WHERE path=?", (str(path),)
    )


# 运行记录批量查询（rapid_runs / clean_runs）
_RUN_TABLES = ("rapid_runs", "clean_runs")


def latest_runs_by_task(
    db: Database, table: str, task_ids: Sequence[int]
) -> dict[int, dict]:
    """批量取多个任务各自最新一条运行记录（按 id 最大），返回 {task_id: row}。

    一次查询替代逐任务 list_*_runs(limit=1) 的 N+1；table 仅允许
    rapid_runs / clean_runs 两个运行记录表。
    """
    if table not in _RUN_TABLES:
        raise ValueError(f"unsupported runs table: {table}")
    ids = [int(t) for t in task_ids if t is not None]
    if not ids:
        return {}
    placeholders = ", ".join("?" for _ in ids)
    rows = db.query_all(
        f"SELECT * FROM {table} WHERE id IN ("
        f"SELECT MAX(id) FROM {table} WHERE task_id IN ({placeholders}) "
        f"GROUP BY task_id)",
        ids,
    )
    return {int(r["task_id"]): r for r in rows}


# ---------------------------------------------------------------------------
# rapid_tasks / rapid_runs / rapid_history / rapid_states（115 秒传）
# ---------------------------------------------------------------------------
def list_rapid_tasks(db: Database) -> list[dict]:
    """全部秒传任务，按 id 升序。"""
    return db.query_all("SELECT * FROM rapid_tasks ORDER BY id ASC")


def get_rapid_task(db: Database, task_id: int) -> dict | None:
    """按 id 取秒传任务，不存在返回 None。"""
    return db.query_one("SELECT * FROM rapid_tasks WHERE id=?", (int(task_id),))


def create_rapid_task(db: Database, data: dict | None = None, **kwargs: Any) -> int:
    """新建秒传任务，返回新任务 id。

    默认值：enabled=1、dry_run=1、delete_source=0、upload_fallback=1、
    interval_minutes=60。
    """
    merged: dict[str, Any] = {}
    if data:
        merged.update(data)
    merged.update(kwargs)
    fields = _normalize_rapid_task_data(merged)
    fields.setdefault("name", "")
    fields.setdefault("source_dir", "")
    fields.setdefault("target_cid", "")
    fields.setdefault("target_path", "")
    fields.setdefault("enabled", 1)
    fields.setdefault("dry_run", 1)
    fields.setdefault("delete_source", 0)
    fields.setdefault("upload_fallback", 1)
    fields.setdefault("interval_minutes", 60)
    now = now_iso()
    fields["created_at"] = now
    fields["updated_at"] = now
    cols = list(fields.keys())
    sql = (
        f"INSERT INTO rapid_tasks ({', '.join(cols)}) "
        f"VALUES ({', '.join('?' for _ in cols)})"
    )
    return db.execute(sql, [fields[c] for c in cols])


def update_rapid_task(
    db: Database, task_id: int, data: dict | None = None, **kwargs: Any
) -> bool:
    """更新秒传任务字段（只更新传入的字段），返回是否命中一行。"""
    merged: dict[str, Any] = {}
    if data:
        merged.update(data)
    merged.update(kwargs)
    fields = _normalize_rapid_task_data(merged)
    if not fields:
        return get_rapid_task(db, task_id) is not None
    fields["updated_at"] = now_iso()
    assignments = ", ".join(f"{c}=?" for c in fields)
    rowcount = db.execute(
        f"UPDATE rapid_tasks SET {assignments} WHERE id=?",
        [*fields.values(), int(task_id)],
    )
    return rowcount > 0


def delete_rapid_task(db: Database, task_id: int) -> bool:
    """删除秒传任务及其运行/状态记录，返回是否命中一行。

    rapid_history 保留（审计与秒传码导出仍可用，task_id 悬空无碍）。
    """
    db.execute("DELETE FROM rapid_runs WHERE task_id=?", (int(task_id),))
    db.execute("DELETE FROM rapid_states WHERE task_id=?", (int(task_id),))
    return db.execute("DELETE FROM rapid_tasks WHERE id=?", (int(task_id),)) > 0


def create_rapid_run(db: Database, task_id: int) -> int:
    """新建一条秒传运行记录（status=running，计数全零），返回 run id。"""
    return db.execute(
        "INSERT INTO rapid_runs (task_id, started_at, finished_at, status, "
        "total, rapid_ok, uploaded, skipped, need_upload, failed, message) "
        "VALUES (?, ?, NULL, 'running', 0, 0, 0, 0, 0, 0, '')",
        (int(task_id), now_iso()),
    )


def update_rapid_run(
    db: Database, run_id: int, data: dict | None = None, **kwargs: Any
) -> bool:
    """更新秒传运行记录字段（完成时写入计数/message/finished_at），返回是否命中一行。"""
    merged: dict[str, Any] = {}
    if data:
        merged.update(data)
    merged.update(kwargs)
    fields = _normalize_rapid_run_data(merged)
    if not fields:
        return get_rapid_run(db, run_id) is not None
    assignments = ", ".join(f"{c}=?" for c in fields)
    rowcount = db.execute(
        f"UPDATE rapid_runs SET {assignments} WHERE id=?",
        [*fields.values(), int(run_id)],
    )
    return rowcount > 0


def get_rapid_run(db: Database, run_id: int) -> dict | None:
    """按 id 取秒传运行记录，不存在返回 None。"""
    return db.query_one("SELECT * FROM rapid_runs WHERE id=?", (int(run_id),))


def list_rapid_runs(db: Database, task_id: int, limit: int = 20) -> list[dict]:
    """某秒传任务的运行记录，按 id 降序（最新在前）。"""
    limit = max(1, int(limit))
    return db.query_all(
        "SELECT * FROM rapid_runs WHERE task_id=? ORDER BY id DESC LIMIT ?",
        (int(task_id), limit),
    )


def get_running_rapid_run(db: Database, task_id: int) -> dict | None:
    """某秒传任务当前 running 的运行记录（取最新一条），无则 None。"""
    return db.query_one(
        "SELECT * FROM rapid_runs WHERE task_id=? AND status='running' "
        "ORDER BY id DESC LIMIT 1",
        (int(task_id),),
    )


def add_rapid_history(db: Database, data: dict | None = None, **kwargs: Any) -> int:
    """写一条秒传历史记录，返回新记录 id。

    status 取值见 :data:`RAPID_HISTORY_STATUSES`；task_id/run_id 可为 None
    （秒传码导入场景）。
    """
    merged: dict[str, Any] = {}
    if data:
        merged.update(data)
    merged.update(kwargs)
    fields = _normalize_rapid_history_data(merged)
    cols = list(fields.keys())
    sql = (
        f"INSERT INTO rapid_history ({', '.join(cols)}) "
        f"VALUES ({', '.join('?' for _ in cols)})"
    )
    return db.execute(sql, [fields[c] for c in cols])


def list_rapid_history(
    db: Database,
    limit: int = 100,
    offset: int = 0,
    task_id: int | None = None,
    status: str | None = None,
) -> list[dict]:
    """秒传历史分页查询，按 id 降序（最新在前）；可按 task_id/status 过滤。"""
    limit = max(1, int(limit))
    offset = max(0, int(offset))
    clauses: list[str] = []
    params: list[Any] = []
    if task_id is not None:
        clauses.append("task_id=?")
        params.append(int(task_id))
    if status:
        clauses.append("status=?")
        params.append(str(status))
    where = f" WHERE {' AND '.join(clauses)}" if clauses else ""
    return db.query_all(
        f"SELECT * FROM rapid_history{where} ORDER BY id DESC LIMIT ? OFFSET ?",
        (*params, limit, offset),
    )






def get_rapid_state(db: Database, task_id: int, rel_path: str) -> dict | None:
    """取某任务下某相对路径的增量状态，不存在返回 None。"""
    return db.query_one(
        "SELECT * FROM rapid_states WHERE task_id=? AND rel_path=?",
        (int(task_id), str(rel_path)),
    )


def upsert_rapid_state(
    db: Database,
    task_id: int,
    rel_path: str,
    size: int = 0,
    mtime_ns: int = 0,
    sha1: str = "",
    preid: str = "",
    status: str = "",
    updated_at: str | None = None,
) -> None:
    """写入/更新增量状态（主键 task_id+rel_path）。

    status 记录最近一次处理结果；增量跳过只对
    :data:`RAPID_SUCCESS_STATUSES` 且 size+mtime_ns 未变的文件生效
    （判定在引擎侧）。
    """
    db.execute(
        "INSERT INTO rapid_states (task_id, rel_path, size, mtime_ns, sha1, preid, status, updated_at) "
        "VALUES (?, ?, ?, ?, ?, ?, ?, ?) "
        "ON CONFLICT(task_id, rel_path) DO UPDATE SET size=excluded.size, "
        "mtime_ns=excluded.mtime_ns, sha1=excluded.sha1, preid=excluded.preid, "
        "status=excluded.status, updated_at=excluded.updated_at",
        (
            int(task_id),
            str(rel_path),
            _to_int_value(size, default=0, min_value=0),
            _to_int_value(mtime_ns, default=0, min_value=0),
            "" if sha1 is None else str(sha1),
            "" if preid is None else str(preid),
            "" if status is None else str(status),
            updated_at or now_iso(),
        ),
    )




def list_rapid_exportable(
    db: Database, task_id: int | None = None, limit: int = 500
) -> list[dict]:
    """可导出秒传码的历史记录：成功状态且 sha1/preid 齐全，按 sha1 去重。

    同一 sha1 取最新一条（MAX(id)）；结果按 id 降序，limit 为返回条数上限。
    """
    limit = max(1, int(limit))
    clauses = [
        "status IN ('rapid_ok', 'uploaded', 'skipped_exists')",
        "sha1 IS NOT NULL AND sha1 <> ''",
        "preid IS NOT NULL AND preid <> ''",
    ]
    params: list[Any] = []
    if task_id is not None:
        clauses.append("task_id=?")
        params.append(int(task_id))
    where = " AND ".join(clauses)
    return db.query_all(
        "SELECT * FROM rapid_history WHERE id IN "
        f"(SELECT MAX(id) FROM rapid_history WHERE {where} GROUP BY sha1) "
        "ORDER BY id DESC LIMIT ?",
        (*params, limit),
    )


def get_rapid_stats(db: Database, today: str | None = None) -> dict:
    """仪表盘计数汇总。

    返回键：rapid_ok_total（秒传成功总数）、uploaded_total、success_total
    （rapid_ok+uploaded）、skipped_exists_total、today_rapid_ok（今日秒传数）、
    today_success、need_upload_total（历史 need_upload 条数）、pending_upload
    （rapid_states 中待普通上传的文件数）、failed_total、today（所用日期）。
    ``today`` 为 YYYY-MM-DD，默认取 UTC 当日（与 now_iso 存储口径一致）。
    """
    today_str = today or datetime.now(timezone.utc).date().isoformat()

    def _count(sql: str, params: tuple = ()) -> int:
        row = db.query_one(sql, params)
        return int(row["n"]) if row else 0

    rapid_ok_total = _count(
        "SELECT COUNT(*) AS n FROM rapid_history WHERE status='rapid_ok'"
    )
    uploaded_total = _count(
        "SELECT COUNT(*) AS n FROM rapid_history WHERE status='uploaded'"
    )
    return {
        "rapid_ok_total": rapid_ok_total,
        "uploaded_total": uploaded_total,
        "success_total": rapid_ok_total + uploaded_total,
        "skipped_exists_total": _count(
            "SELECT COUNT(*) AS n FROM rapid_history WHERE status='skipped_exists'"
        ),
        "today_rapid_ok": _count(
            "SELECT COUNT(*) AS n FROM rapid_history "
            "WHERE status='rapid_ok' AND substr(created_at, 1, 10)=?",
            (today_str,),
        ),
        "today_success": _count(
            "SELECT COUNT(*) AS n FROM rapid_history "
            "WHERE status IN ('rapid_ok', 'uploaded') AND substr(created_at, 1, 10)=?",
            (today_str,),
        ),
        "need_upload_total": _count(
            "SELECT COUNT(*) AS n FROM rapid_history WHERE status='need_upload'"
        ),
        "pending_upload": _count(
            "SELECT COUNT(*) AS n FROM rapid_states WHERE status='need_upload'"
        ),
        "failed_total": _count(
            "SELECT COUNT(*) AS n FROM rapid_history WHERE status='failed'"
        ),
        "today": today_str,
    }


# ---------------------------------------------------------------------------
# clean_tasks / clean_runs（115 清理任务）
# ---------------------------------------------------------------------------
def list_clean_tasks(db: Database) -> list[dict]:
    """全部清理任务，按 id 升序。"""
    return db.query_all("SELECT * FROM clean_tasks ORDER BY id ASC")


def get_clean_task(db: Database, task_id: int) -> dict | None:
    """按 id 取清理任务，不存在返回 None。"""
    return db.query_one("SELECT * FROM clean_tasks WHERE id=?", (int(task_id),))


def create_clean_task(db: Database, data: dict | None = None, **kwargs: Any) -> int:
    """新建清理任务，返回新任务 id。

    默认值：clean_recycle=1、clean_empty_dirs=1、enabled=0（默认停用，
    停用时引擎只允许预演）、daily_time='04:00'、max_delete=200。
    """
    merged: dict[str, Any] = {}
    if data:
        merged.update(data)
    merged.update(kwargs)
    fields = _normalize_clean_task_data(merged)
    fields.setdefault("name", "")
    fields.setdefault("root_cid", "")
    fields.setdefault("root_path", "")
    fields.setdefault("clean_recycle", 1)
    fields.setdefault("clean_empty_dirs", 1)
    fields.setdefault("enabled", 0)
    fields.setdefault("daily_time", "04:00")
    fields.setdefault("max_delete", 200)
    now = now_iso()
    fields["created_at"] = now
    fields["updated_at"] = now
    cols = list(fields.keys())
    sql = (
        f"INSERT INTO clean_tasks ({', '.join(cols)}) "
        f"VALUES ({', '.join('?' for _ in cols)})"
    )
    return db.execute(sql, [fields[c] for c in cols])


def update_clean_task(
    db: Database, task_id: int, data: dict | None = None, **kwargs: Any
) -> bool:
    """更新清理任务字段（只更新传入的字段），返回是否命中一行。"""
    merged: dict[str, Any] = {}
    if data:
        merged.update(data)
    merged.update(kwargs)
    fields = _normalize_clean_task_data(merged)
    if not fields:
        return get_clean_task(db, task_id) is not None
    fields["updated_at"] = now_iso()
    assignments = ", ".join(f"{c}=?" for c in fields)
    rowcount = db.execute(
        f"UPDATE clean_tasks SET {assignments} WHERE id=?",
        [*fields.values(), int(task_id)],
    )
    return rowcount > 0


def delete_clean_task(db: Database, task_id: int) -> bool:
    """删除清理任务及其运行记录，返回是否命中一行。"""
    db.execute("DELETE FROM clean_runs WHERE task_id=?", (int(task_id),))
    return db.execute("DELETE FROM clean_tasks WHERE id=?", (int(task_id),)) > 0


def create_clean_run(db: Database, task_id: int, dry_run: int = 0) -> int:
    """新建一条清理运行记录（status=running），返回 run id。"""
    return db.execute(
        "INSERT INTO clean_runs (task_id, started_at, finished_at, status, dry_run, "
        "recycle_count, recycle_cleaned, empty_dirs_found, empty_dirs_deleted, message) "
        "VALUES (?, ?, NULL, 'running', ?, 0, 0, 0, 0, '')",
        (int(task_id), now_iso(), _to_int_flag(dry_run)),
    )


def update_clean_run(
    db: Database, run_id: int, data: dict | None = None, **kwargs: Any
) -> bool:
    """更新清理运行记录字段（完成时写入计数/message/finished_at），返回是否命中一行。"""
    merged: dict[str, Any] = {}
    if data:
        merged.update(data)
    merged.update(kwargs)
    fields = _normalize_clean_run_data(merged)
    if not fields:
        return get_clean_run(db, run_id) is not None
    assignments = ", ".join(f"{c}=?" for c in fields)
    rowcount = db.execute(
        f"UPDATE clean_runs SET {assignments} WHERE id=?",
        [*fields.values(), int(run_id)],
    )
    return rowcount > 0


def get_clean_run(db: Database, run_id: int) -> dict | None:
    """按 id 取清理运行记录，不存在返回 None。"""
    return db.query_one("SELECT * FROM clean_runs WHERE id=?", (int(run_id),))


def list_clean_runs(db: Database, task_id: int, limit: int = 20) -> list[dict]:
    """某清理任务的运行记录，按 id 降序（最新在前）。"""
    limit = max(1, int(limit))
    return db.query_all(
        "SELECT * FROM clean_runs WHERE task_id=? ORDER BY id DESC LIMIT ?",
        (int(task_id), limit),
    )


def get_running_clean_run(db: Database, task_id: int) -> dict | None:
    """某清理任务当前 running 的运行记录（取最新一条），无则 None。"""
    return db.query_one(
        "SELECT * FROM clean_runs WHERE task_id=? AND status='running' "
        "ORDER BY id DESC LIMIT 1",
        (int(task_id),),
    )


# ---------------------------------------------------------------------------
# 设置中心第二轮：变更审计 / 导入快照
# ---------------------------------------------------------------------------

def add_settings_audit(
    db: Database,
    key: str,
    source: str,
    sensitive: bool,
    old_summary: str,
    new_summary: str,
) -> int:
    """落一条设置变更审计。敏感键的摘要由调用方保证不含值本身。"""
    return db.execute(
        "INSERT INTO settings_audit (ts, key, source, sensitive, old_summary, new_summary) "
        "VALUES (?, ?, ?, ?, ?, ?)",
        (now_iso(), str(key), str(source or ""), 1 if sensitive else 0,
         str(old_summary or ""), str(new_summary or "")),
    )


def list_settings_audit(db: Database, limit: int = 20) -> list[dict]:
    """最近的设置变更审计（最新在前）。"""
    limit = max(1, int(limit))
    return db.query_all(
        "SELECT * FROM settings_audit ORDER BY id DESC LIMIT ?", (limit,))


def create_settings_snapshot(db: Database, source: str, payload_json: str) -> int:
    """写入一份 settings 快照（payload 为 settings 原始行的 JSON），返回快照 id。"""
    return db.execute(
        "INSERT INTO settings_snapshots (ts, source, payload_json) VALUES (?, ?, ?)",
        (now_iso(), str(source or ""), str(payload_json or "{}")),
    )


def latest_settings_snapshot(db: Database) -> dict | None:
    """最近一份 settings 快照（无则 None）。"""
    return db.query_one(
        "SELECT * FROM settings_snapshots ORDER BY id DESC LIMIT 1")


