"""SQLite 存储层：settings / tasks / history / file_states。

设计（沿用 MyHaven 的模式）：
- WAL 模式、外键开启、行以 dict 返回。
- 复用单条长连接并用一把锁串行化，保证调度循环 + Web 请求多线程下安全；
  连接调优：cache_size=-8000（8MB 页缓存）、synchronous=NORMAL、
  busy_timeout=5000、temp_store=MEMORY。
- 建表全部 ``IF NOT EXISTS``，幂等。

``history.status`` 取值：``success`` / ``skipped_conflict`` / ``failed`` /
``dry_run`` / ``unmatched``。
"""

from __future__ import annotations

import json
import sqlite3
import threading
from contextlib import contextmanager
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any, Iterator, Sequence

HISTORY_STATUSES = ("success", "skipped_conflict", "failed", "dry_run", "unmatched")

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

-- MyRedia 融入：播放反代相关表（字段与 MyRedia 原表逐列对齐，便于迁移脚本逐行搬运）
CREATE TABLE IF NOT EXISTS redia_servers (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    name             TEXT,
    kind             TEXT DEFAULT 'emby',
    backend_url      TEXT,
    listen_port      INTEGER,
    emby_api_key     TEXT DEFAULT '',
    mappings_json    TEXT DEFAULT '[]',
    direct_enabled   INTEGER DEFAULT 1,
    fallback_proxy   INTEGER DEFAULT 1,
    enabled          INTEGER DEFAULT 1,
    created          TEXT,
    updated          TEXT
);

CREATE TABLE IF NOT EXISTS redia_play_records (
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
    created      TEXT
);

CREATE TABLE IF NOT EXISTS redia_url_cache (
    cache_key   TEXT PRIMARY KEY,
    drive       TEXT,
    cloud_path  TEXT,
    url         TEXT,
    ua          TEXT,
    created     TEXT,
    expires_at  REAL
);

CREATE INDEX IF NOT EXISTS idx_redia_play_created ON redia_play_records(created);
CREATE INDEX IF NOT EXISTS idx_redia_play_result ON redia_play_records(result);
CREATE INDEX IF NOT EXISTS idx_redia_servers_enabled ON redia_servers(enabled);

CREATE INDEX IF NOT EXISTS idx_history_task ON history(task_id);
CREATE INDEX IF NOT EXISTS idx_history_created ON history(created);
CREATE INDEX IF NOT EXISTS idx_tasks_enabled ON tasks(enabled);
CREATE INDEX IF NOT EXISTS idx_sync_tasks_enabled ON sync_tasks(enabled);
CREATE INDEX IF NOT EXISTS idx_sync_runs_task ON sync_runs(task_id);
CREATE INDEX IF NOT EXISTS idx_sync_runs_status ON sync_runs(status);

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
    emby_item_id TEXT NOT NULL DEFAULT ''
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
    error         TEXT NOT NULL DEFAULT ''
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
    next_retry_at TEXT NOT NULL DEFAULT ''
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
CREATE INDEX IF NOT EXISTS idx_rapid_runs_task ON rapid_runs(task_id);
CREATE INDEX IF NOT EXISTS idx_rapid_runs_status ON rapid_runs(status);
CREATE INDEX IF NOT EXISTS idx_rapid_history_task ON rapid_history(task_id);
CREATE INDEX IF NOT EXISTS idx_rapid_history_created ON rapid_history(created_at);
CREATE INDEX IF NOT EXISTS idx_rapid_history_status ON rapid_history(status);
CREATE INDEX IF NOT EXISTS idx_rapid_history_sha1 ON rapid_history(sha1);
CREATE INDEX IF NOT EXISTS idx_clean_tasks_enabled ON clean_tasks(enabled);
CREATE INDEX IF NOT EXISTS idx_clean_runs_task ON clean_runs(task_id);
CREATE INDEX IF NOT EXISTS idx_clean_runs_status ON clean_runs(status);

-- 下载整理工具 同类功能（app/mp）：缺集扫描缓存 / 字幕 / 下载归档日志 / 助手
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
    created TEXT NOT NULL DEFAULT '',
    updated TEXT NOT NULL DEFAULT '',
    UNIQUE(site_id, date)
);
CREATE INDEX IF NOT EXISTS idx_pt_checkins_site_date ON pt_checkins(site_id, date);

-- 常用查询列补索引（2026-12-08 复核）：全部 IF NOT EXISTS 幂等，
-- 已有库在下次 init 时自动补齐，不改表结构与业务语义。
-- history：按任务+时间、按状态+时间（状态接口近 24h 失败计数、助手按状态查）
CREATE INDEX IF NOT EXISTS idx_history_task_created ON history(task_id, created);
CREATE INDEX IF NOT EXISTS idx_history_status_created ON history(status, created);
-- redia_play_records：按条目查播放、按时间段分组计数（redia_play_counts）
CREATE INDEX IF NOT EXISTS idx_redia_play_item_created ON redia_play_records(item_id, created);
CREATE INDEX IF NOT EXISTS idx_redia_play_created_result ON redia_play_records(created, result);
-- redia_url_cache：过期清理与按过期时间列出
CREATE INDEX IF NOT EXISTS idx_redia_url_cache_expires ON redia_url_cache(expires_at);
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
-- sync_runs / rapid_runs：按任务查运行中记录（task_id+status）
CREATE INDEX IF NOT EXISTS idx_sync_runs_task_status ON sync_runs(task_id, status);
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
    people_fetched_at   TEXT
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
CREATE INDEX IF NOT EXISTS idx_ms_items_parent ON ms_items(parent_id);
CREATE INDEX IF NOT EXISTS idx_ms_items_library_type ON ms_items(library_id, type);
CREATE INDEX IF NOT EXISTS idx_ms_items_type ON ms_items(type);
CREATE INDEX IF NOT EXISTS idx_ms_items_sort ON ms_items(sort_name);
CREATE INDEX IF NOT EXISTS idx_ms_items_tmdb ON ms_items(tmdb_id, type);
CREATE INDEX IF NOT EXISTS idx_ms_items_added ON ms_items(added_at);
CREATE INDEX IF NOT EXISTS idx_ms_items_emby ON ms_items(emby_id);
CREATE INDEX IF NOT EXISTS idx_ms_items_lib_parent_sort
    ON ms_items(library_id, parent_id, sort_name);
CREATE INDEX IF NOT EXISTS idx_ms_items_type_added ON ms_items(type, added_at);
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

_SYNC_TASK_FIELDS = (
    "name",
    "media_dir",
    "strm_dir",
    "strm_exts",
    "metadata_exts",
    "exclude_words",
    "enabled",
    "dry_run",
    "remove_orphans",
    "copy_metadata",
    "interval_minutes",
    "last_run_at",
    "last_stats_json",
)

_SYNC_TASK_FLAG_FIELDS = ("enabled", "dry_run", "remove_orphans", "copy_metadata")

_SYNC_RUN_FIELDS = (
    "task_id",
    "started_at",
    "finished_at",
    "status",
    "stats_json",
    "error",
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

REDIA_SERVER_KINDS = ("emby", "generic")
REDIA_PLAY_RESULTS = ("redirect", "proxy", "failed", "error")

_REDIA_SERVER_FIELDS = (
    "name",
    "kind",
    "backend_url",
    "listen_port",
    "emby_api_key",
    "mappings_json",
    "direct_enabled",
    "fallback_proxy",
    "enabled",
)
_REDIA_SERVER_FLAG_FIELDS = ("direct_enabled", "fallback_proxy", "enabled")

_REDIA_PLAY_FIELDS = (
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
)


def _normalize_redia_server_data(data: dict[str, Any]) -> dict[str, Any]:
    out: dict[str, Any] = {}
    for key in _REDIA_SERVER_FIELDS:
        if key not in data:
            continue
        value = data[key]
        if key in _REDIA_SERVER_FLAG_FIELDS:
            if value is None:
                continue
            out[key] = _to_int_flag(value)
        elif key == "listen_port":
            try:
                out[key] = int(float(value))
            except (TypeError, ValueError):
                out[key] = 0
        elif key == "mappings_json":
            if isinstance(value, (list, dict)):
                out[key] = json.dumps(value, ensure_ascii=False)
            elif value is None:
                out[key] = "[]"
            else:
                out[key] = str(value)
        elif key == "kind":
            out[key] = str(value) if str(value) in REDIA_SERVER_KINDS else "generic"
        else:
            out[key] = "" if value is None else str(value)
    return out


def now_iso() -> str:
    """当前 UTC 时间的 ISO 字符串（秒精度），全库统一时间格式。"""
    return datetime.now(timezone.utc).isoformat(timespec="seconds")


def today_str() -> str:
    """今天的日期字符串 ``YYYY-MM-DD``（UTC；Tesee 签到去重用）。"""
    return datetime.now(timezone.utc).date().isoformat()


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


def _normalize_sync_task_data(data: dict[str, Any]) -> dict[str, Any]:
    out: dict[str, Any] = {}
    for key in _SYNC_TASK_FIELDS:
        if key not in data:
            continue
        value = data[key]
        if key in _SYNC_TASK_FLAG_FIELDS:
            if value is None:
                continue
            out[key] = _to_int_flag(value)
        elif key == "interval_minutes":
            if value is None or value == "":
                out[key] = 0
            else:
                try:
                    out[key] = max(0, int(float(value)))
                except (TypeError, ValueError):
                    out[key] = 0
        elif key == "last_stats_json":
            if isinstance(value, (dict, list)):
                out[key] = json.dumps(value, ensure_ascii=False, default=str)
            elif value is None:
                out[key] = None
            else:
                out[key] = str(value)
        elif key == "last_run_at":
            out[key] = None if value is None else str(value)
        else:
            out[key] = "" if value is None else str(value)
    return out


def _normalize_sync_run_data(data: dict[str, Any]) -> dict[str, Any]:
    out: dict[str, Any] = {}
    for key in _SYNC_RUN_FIELDS:
        if key not in data:
            continue
        value = data[key]
        if key == "task_id":
            out[key] = None if value is None or value == "" else int(value)
        elif key == "stats_json":
            if isinstance(value, (dict, list)):
                out[key] = json.dumps(value, ensure_ascii=False, default=str)
            elif value is None:
                out[key] = None
            else:
                out[key] = str(value)
        elif key == "status":
            out[key] = str(value) if value else "running"
        else:
            out[key] = None if value is None else str(value)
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

    def __init__(self, path: str | Path) -> None:
        self.path = str(path)
        self._memory = self.path == ":memory:"
        self._lock = threading.RLock()
        self._shared: sqlite3.Connection | None = None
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
        # 页缓存 8MB（负数=KB）：状态聚合数十次查询的热点页常驻内存；
        # 临时表/B-TREE 放内存，减少 /tmp 落盘（容器 /tmp 为 tmpfs 亦受益）。
        conn.execute("PRAGMA cache_size=-8000")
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
        """连接上下文：正常退出提交，异常回滚；复用共享长连接。"""
        with self._lock:
            conn = self._get_shared_connection()
            try:
                yield conn
                conn.commit()
            except BaseException:
                conn.rollback()
                raise

    # -- 初始化 --------------------------------------------------------
    def init(self) -> None:
        """建表（IF NOT EXISTS），幂等；旧库缺列时 ALTER 幂等加列。

        先迁移后建表：旧表先补齐新列，_SCHEMA 中的索引才不会因缺列失败；
        全新库迁移时表不存在直接跳过，随后由 _SCHEMA 建全。
        """
        self._migrate_tesee_columns()
        self.executescript(_SCHEMA)
        self._migrate_ms_columns()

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
            },
            "redia_play_records": {
                "prefetch_hit": "INTEGER DEFAULT 0",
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

    def query_one(self, sql: str, params: Sequence[Any] = ()) -> dict | None:
        """查询单行，返回 dict 或 ``None``。"""
        with self.connection() as conn:
            row = conn.execute(sql, tuple(params)).fetchone()
            return dict(row) if row is not None else None

    def query_all(self, sql: str, params: Sequence[Any] = ()) -> list[dict]:
        """查询多行，返回 dict 列表。"""
        with self.connection() as conn:
            rows = conn.execute(sql, tuple(params)).fetchall()
            return [dict(r) for r in rows]

    def close(self) -> None:
        """关闭共享长连接（后续操作会自动重建）。"""
        with self._lock:
            if self._shared is not None:
                self._shared.close()
                self._shared = None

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

    def list_settings_snapshots(self, limit: int = 10) -> list[dict]:
        return list_settings_snapshots(self, limit=limit)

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

    # -- sync_tasks / sync_runs CRUD（方法版，委托模块级函数） -----------
    def list_sync_tasks(self) -> list[dict]:
        return list_sync_tasks(self)

    def get_sync_task(self, task_id: int) -> dict | None:
        return get_sync_task(self, task_id)

    def create_sync_task(self, data: dict | None = None, **kwargs: Any) -> int:
        return create_sync_task(self, data, **kwargs)

    def update_sync_task(self, task_id: int, data: dict | None = None, **kwargs: Any) -> bool:
        return update_sync_task(self, task_id, data, **kwargs)

    def delete_sync_task(self, task_id: int) -> bool:
        return delete_sync_task(self, task_id)

    def create_sync_run(self, task_id: int, dry_run: int = 0) -> int:
        return create_sync_run(self, task_id, dry_run=dry_run)

    def update_sync_run(self, run_id: int, data: dict | None = None, **kwargs: Any) -> bool:
        return update_sync_run(self, run_id, data, **kwargs)

    def get_sync_run(self, run_id: int) -> dict | None:
        return get_sync_run(self, run_id)

    def list_sync_runs(self, task_id: int, limit: int = 20) -> list[dict]:
        return list_sync_runs(self, task_id, limit=limit)

    def latest_runs_by_task(self, table: str, task_ids: Sequence[int]) -> dict[int, dict]:
        return latest_runs_by_task(self, table, task_ids)

    def get_running_sync_run(self, task_id: int) -> dict | None:
        return get_running_sync_run(self, task_id)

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

    def count_rapid_history(
        self, task_id: int | None = None, status: str | None = None
    ) -> int:
        return count_rapid_history(self, task_id=task_id, status=status)

    def get_rapid_history(self, history_id: int) -> dict | None:
        return get_rapid_history(self, history_id)

    def get_rapid_state(self, task_id: int, rel_path: str) -> dict | None:
        return get_rapid_state(self, task_id, rel_path)

    def upsert_rapid_state(self, task_id: int, rel_path: str, **kwargs: Any) -> None:
        return upsert_rapid_state(self, task_id, rel_path, **kwargs)

    def list_rapid_states(self, task_id: int) -> list[dict]:
        return list_rapid_states(self, task_id)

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

    # -- redia_servers / redia_play_records / redia_url_cache（播放反代） --
    def list_redia_servers(self) -> list[dict]:
        return self.query_all("SELECT * FROM redia_servers ORDER BY id")

    def get_redia_server(self, server_id: int) -> dict | None:
        return self.query_one(
            "SELECT * FROM redia_servers WHERE id=?", (int(server_id),))

    def create_redia_server(self, data: dict | None = None, **kwargs: Any) -> int:
        merged = dict(data or {})
        merged.update(kwargs)
        values = _normalize_redia_server_data(merged)
        values.setdefault("name", "")
        values.setdefault("kind", "emby")
        values.setdefault("backend_url", "")
        values.setdefault("listen_port", 0)
        values.setdefault("emby_api_key", "")
        values.setdefault("mappings_json", "[]")
        values.setdefault("direct_enabled", 1)
        values.setdefault("fallback_proxy", 1)
        values.setdefault("enabled", 1)
        values["created"] = now_iso()
        values["updated"] = now_iso()
        cols = ", ".join(values.keys())
        marks = ", ".join("?" for _ in values)
        return self.execute(
            f"INSERT INTO redia_servers ({cols}) VALUES ({marks})",
            tuple(values.values()))

    def update_redia_server(
        self, server_id: int, data: dict | None = None, **kwargs: Any
    ) -> bool:
        merged = dict(data or {})
        merged.update(kwargs)
        values = _normalize_redia_server_data(merged)
        if not values:
            return False
        values["updated"] = now_iso()
        assignments = ", ".join(f"{k}=?" for k in values)
        changed = self.execute(
            f"UPDATE redia_servers SET {assignments} WHERE id=?",
            (*values.values(), int(server_id)))
        return changed > 0

    def delete_redia_server(self, server_id: int) -> bool:
        return self.execute(
            "DELETE FROM redia_servers WHERE id=?", (int(server_id),)) > 0

    def add_redia_play_record(self, data: dict | None = None, **kwargs: Any) -> int:
        merged = dict(data or {})
        merged.update(kwargs)
        values: dict[str, Any] = {}
        for key in _REDIA_PLAY_FIELDS:
            if key not in merged:
                continue
            value = merged[key]
            if key in ("server_id", "duration_ms", "prefetch_hit"):
                values[key] = None if value is None or value == "" else int(value)
            else:
                values[key] = None if value is None else str(value)
        if values.get("result") not in REDIA_PLAY_RESULTS:
            values["result"] = "error"
        values["created"] = now_iso()
        cols = ", ".join(values.keys())
        marks = ", ".join("?" for _ in values)
        return self.execute(
            f"INSERT INTO redia_play_records ({cols}) VALUES ({marks})",
            tuple(values.values()))

    def list_redia_play_records(
        self, limit: int = 100, result: str | None = None, offset: int = 0
    ) -> list[dict]:
        limit = max(1, min(int(limit or 100), 1000))
        offset = max(0, int(offset or 0))
        if result:
            return self.query_all(
                "SELECT * FROM redia_play_records WHERE result=? "
                "ORDER BY id DESC LIMIT ? OFFSET ?",
                (str(result), limit, offset))
        return self.query_all(
            "SELECT * FROM redia_play_records ORDER BY id DESC LIMIT ? OFFSET ?",
            (limit, offset))

    def count_redia_play_records(self, result: str | None = None) -> int:
        """播放记录总数（分页总页数计算用）；可按 result 过滤。"""
        if result:
            row = self.query_one(
                "SELECT COUNT(*) AS c FROM redia_play_records WHERE result=?",
                (str(result),))
        else:
            row = self.query_one("SELECT COUNT(*) AS c FROM redia_play_records")
        return int((row or {}).get("c") or 0)

    def delete_redia_play_record(self, record_id: int) -> bool:
        """删除单条播放记录（只删记录）；不存在返回 False。"""
        if self.query_one("SELECT id FROM redia_play_records WHERE id=?",
                          (int(record_id),)) is None:
            return False
        self.execute("DELETE FROM redia_play_records WHERE id=?", (int(record_id),))
        return True

    def clear_redia_play_records(self, result: str | None = None) -> int:
        """清空播放记录（可按 result 过滤）；返回删除条数。"""
        count = self.count_redia_play_records(result=result)
        if result:
            self.execute("DELETE FROM redia_play_records WHERE result=?", (str(result),))
        else:
            self.execute("DELETE FROM redia_play_records")
        return count

    def list_tesee_unlock_logs(
        self, limit: int = 50, offset: int = 0
    ) -> list[dict]:
        """解锁台账分页查询（id 降序）；返回原始行 dict。"""
        limit = max(1, min(int(limit or 50), 1000))
        offset = max(0, int(offset or 0))
        return self.query_all(
            "SELECT * FROM tesee_unlock_log ORDER BY id DESC LIMIT ? OFFSET ?",
            (limit, offset))

    def count_tesee_unlock_logs(self) -> int:
        """解锁台账总数（分页总页数计算用）。"""
        row = self.query_one("SELECT COUNT(*) AS c FROM tesee_unlock_log")
        return int((row or {}).get("c") or 0)

    def redia_play_counts(self, since_iso: str) -> dict[str, int]:
        """自 ``since_iso``（UTC ISO）起的播放计数：总数/直链/代理/失败/错误。"""
        # INDEXED BY：默认计划会全扫 (result) 索引保 GROUP BY 免排序，
        # 播放记录量大时远慢于按 (created, result) 覆盖索引做时间范围扫
        # （2026-12-08 EXPLAIN 抽查：6 万行种子数据约 3.7 倍差距）。
        rows = self.query_all(
            "SELECT result, COUNT(*) AS n FROM redia_play_records "
            "INDEXED BY idx_redia_play_created_result "
            "WHERE created>=? GROUP BY result",
            (since_iso,))
        counts = {"total": 0, "redirect": 0, "proxy": 0, "failed": 0, "error": 0}
        for row in rows:
            n = int(row.get("n") or 0)
            counts["total"] += n
            if row.get("result") in counts:
                counts[str(row["result"])] = n
        return counts

    def redia_cache_get(self, cache_key: str) -> dict | None:
        return self.query_one(
            "SELECT * FROM redia_url_cache WHERE cache_key=?", (cache_key,))

    def redia_cache_set(
        self, cache_key: str, drive: str, cloud_path: str, url: str, ua: str,
        expires_at: float,
    ) -> None:
        self.execute(
            "INSERT INTO redia_url_cache "
            "(cache_key, drive, cloud_path, url, ua, created, expires_at) "
            "VALUES (?, ?, ?, ?, ?, ?, ?) "
            "ON CONFLICT(cache_key) DO UPDATE SET drive=excluded.drive, "
            "cloud_path=excluded.cloud_path, url=excluded.url, ua=excluded.ua, "
            "created=excluded.created, expires_at=excluded.expires_at",
            (cache_key, drive, cloud_path, url, ua, now_iso(), float(expires_at)))

    def redia_cache_list(self, limit: int = 200) -> list[dict]:
        return self.query_all(
            "SELECT * FROM redia_url_cache ORDER BY expires_at DESC LIMIT ?",
            (max(1, min(int(limit or 200), 1000)),))

    def redia_cache_delete(self, cache_key: str) -> bool:
        return self.execute(
            "DELETE FROM redia_url_cache WHERE cache_key=?", (cache_key,)) > 0

    def redia_cache_clear(self) -> int:
        return self.execute("DELETE FROM redia_url_cache")

    def redia_cache_prune_expired(self, now_ts: float) -> int:
        return self.execute(
            "DELETE FROM redia_url_cache WHERE expires_at<=?", (float(now_ts),))

    # -- 媒体服务端 ms_*（app.mediaserver） --------------------------------
    # 约定：条目 type 取 movie/series/season/episode；列表查询一律 SQL
    # 分页（LIMIT/OFFSET + COUNT），不全表加载。ms_query_items 在传入
    # user_id 时 LEFT JOIN 播放状态并附带 child_count / recursive_item_count
    # 与季/剧关联字段，供 Emby DTO 直接组装。
    _MS_LIB_TYPES = ("movies", "tvshows", "mixed")
    _MS_ITEM_TYPES = ("movie", "series", "season", "episode", "person")
    _MS_ITEM_FIELDS = (
        "library_id", "parent_id", "type", "name", "sort_name", "year",
        "tmdb_id", "overview", "poster_path", "backdrop_path", "path",
        "source_path", "season_no", "episode_no", "runtime_ticks",
        "genres_json", "community_rating", "official_rating",
        "intro_start_ticks", "intro_end_ticks", "credits_start_ticks",
        "runtime_probed_at", "emby_id",
        "cloud_file_id", "file_size", "file_mtime", "people_fetched_at",
    )

    # -- ms_libraries ------------------------------------------------------
    def ms_list_libraries(self) -> list[dict]:
        return self.query_all("SELECT * FROM ms_libraries ORDER BY id")

    def ms_get_library(self, library_id: int) -> dict | None:
        return self.query_one(
            "SELECT * FROM ms_libraries WHERE id=?", (int(library_id),))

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
        return values

    def ms_create_library(self, data: dict | None = None, **kwargs: Any) -> int:
        merged = dict(data or {})
        merged.update(kwargs)
        values = self._ms_library_values(merged)
        values.setdefault("name", "")
        values.setdefault("path", "")
        values.setdefault("root_paths", "[]")
        values.setdefault("lib_type", "mixed")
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
            return int(cur.rowcount) > 0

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

    def ms_touch_token(self, raw_token: str) -> bool:
        return self.execute(
            "UPDATE ms_tokens SET last_seen=? WHERE token_hash=?",
            (now_iso(), self._ms_token_hash(raw_token))) > 0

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

    def ms_revoke_token(self, raw_token: str) -> bool:
        return self.execute(
            "DELETE FROM ms_tokens WHERE token_hash=?",
            (self._ms_token_hash(raw_token),)) > 0

    # -- ms_api_keys（供 下载整理工具/既有归档工具 等外部系统调用刷新接口） ------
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
                      "credits_start_ticks", "file_size")
        for key in self._MS_ITEM_FIELDS:
            if key == "genres_json":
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
        if values.get("runtime_ticks") is None and "runtime_ticks" in values:
            values["runtime_ticks"] = 0
        if "name" in values and not values.get("sort_name"):
            values["sort_name"] = values["name"]
        return values

    # -- 条目变更代际与计数缓存（列表/面板性能优化） --------------------
    # 代际分两域：items（条目/播放状态写，失效列表与计数缓存）与
    # people（演职员写，只失效演职员统计）——回填逐条标记若冲掉
    # 列表缓存，海报墙缓存将永不命中。
    def ms_items_generation(self) -> int:
        """条目数据代际号：条目/播放状态写操作递增，供缓存失效判定。"""
        return int(getattr(self, "_ms_items_generation", 0))

    def ms_people_generation(self) -> int:
        return int(getattr(self, "_ms_people_generation", 0))

    def _ms_bump_generation(self, scope: str = "items") -> None:
        if scope == "people":
            self._ms_people_generation = self.ms_people_generation() + 1
        else:
            self._ms_items_generation = self.ms_items_generation() + 1
        cache = getattr(self, "_ms_count_cache", None)
        if isinstance(cache, dict):
            for key in [k for k in cache if k[0] == scope]:
                cache.pop(key, None)

    def _ms_count_cached(self, key: Any, compute: Any,
                         scope: str = "items") -> Any:
        """30 秒计数缓存：对应域代际变化即失效（写操作会清缓存）。"""
        import time as _time

        cache = getattr(self, "_ms_count_cache", None)
        if not isinstance(cache, dict):
            cache = {}
            self._ms_count_cache = cache
        full_key = (scope, key)
        now = _time.monotonic()
        hit = cache.get(full_key)
        if hit is not None and now - hit[0] < 30.0:
            return hit[1]
        value = compute()
        if len(cache) > 256:
            cache.clear()
        cache[full_key] = (now, value)
        return value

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

    def ms_upsert_item(self, data: dict | None = None, **kwargs: Any) -> int:
        """按 (library_id, path) 唯一键 upsert 单个条目，返回条目 id。

        更新时保留 added_at；path 为空时退化为直接插入（调用方应保证
        可播放条目与剧/季条目都有路径）。
        """
        merged = dict(data or {})
        merged.update(kwargs)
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

    def ms_get_item_people(self, item_id: int) -> list[dict]:
        """条目自身演职员（按 sort_order），含人物姓名/头像/tmdb_id。"""
        return self.query_all(
            "SELECT p.id AS person_id, p.name AS name, "
            "p.tmdb_id AS tmdb_id, p.poster_path AS poster_path, "
            "p.updated_at AS person_updated_at, "
            "l.role AS role, l.kind AS kind, l.sort_order AS sort_order "
            "FROM ms_item_people l JOIN ms_items p ON p.id=l.person_id "
            "WHERE l.item_id=? AND p.type='person' "
            "ORDER BY l.sort_order, l.kind, p.name",
            (int(item_id),))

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
        """人物分页查询（/Persons 用），返回 (rows, total)。"""
        where = ["type='person'"]
        params: list[Any] = []
        if search:
            pattern = f"%{self._ms_escape_like(str(search))}%"
            where.append(
                "(name LIKE ? ESCAPE '\\' COLLATE NOCASE "
                "OR sort_name LIKE ? ESCAPE '\\' COLLATE NOCASE)")
            params.extend([pattern, pattern])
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
        return self.query_all(
            "SELECT i.* FROM ms_items i JOIN ms_item_people l "
            "ON l.item_id=i.id WHERE l.person_id=? "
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
        # 不再每次 COUNT 全表；条目写操作 bump 代际即失效。
        # played/favorite/resumable 依赖播放状态，播放进度写也会
        # bump 代际，故缓存口径安全。
        total = int(self._ms_count_cached(
            ("query_total", count_sql, tuple(count_params)),
            lambda: int((self.query_one(
                count_sql, tuple(count_params)) or {}).get("c") or 0)))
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
        marks = ", ".join("?" for _ in page_ids)
        if user_id is not None:
            rows = self.query_all(
                self._MS_ITEM_SELECT_WITH_PS + f"WHERE i.id IN ({marks})",
                tuple([int(user_id), *page_ids]))
        else:
            rows = self.query_all(
                self._MS_ITEM_SELECT + f"WHERE i.id IN ({marks})",
                tuple(page_ids))
        by_id = {int(r["id"]): r for r in rows}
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
            # 未限定类型时人物条目不混入媒体列表（人物走 /Persons
            # 或显式 IncludeItemTypes=Person）；按 Ids 查人物不受影响。
            where.append("i.type != 'person'")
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
                    self._MS_ITEM_SELECT_WITH_PS
                    + f"WHERE i.id IN ({marks})",
                    tuple([int(user_id), *chunk]))
            else:
                rows = self.query_all(
                    self._MS_ITEM_SELECT + f"WHERE i.id IN ({marks})",
                    tuple(chunk))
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
        media_map = (
            self.ms_get_media_streams_batch(multi_ids) if multi_ids else {})
        primaries: list[dict] = []
        version_map: dict[int, list[dict]] = {}
        for _key, members in groups:
            ordered = order_versions(members, media_map)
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
        """
        from .mediaserver.versions import group_key, order_versions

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
        ps_select = (
            "COALESCE(ps.position_ticks, 0) AS ps_position_ticks, "
            "COALESCE(ps.play_count, 0) AS ps_play_count, "
            "COALESCE(ps.played, 0) AS ps_played, "
            "COALESCE(ps.favorite, 0) AS ps_favorite, "
            "ps.last_played_at AS ps_last_played_at, "
        ) if user_id is not None else ""
        slim = self.query_all(
            "SELECT i.id, i.type, i.library_id, i.tmdb_id, i.parent_id, "
            "i.season_no, i.episode_no, i.path, i.source_path, "
            "i.poster_path, i.name, i.sort_name, i.added_at, i.year, "
            "season.season_no AS season_no_fb, series.id AS series_id, "
            + ps_select + "i.id AS _sort_id "
            "FROM ms_items i "
            "LEFT JOIN ms_items season ON season.id=i.parent_id "
            "AND i.type='episode' "
            "LEFT JOIN ms_items series ON series.id=season.parent_id "
            "LEFT JOIN ms_playstate ps ON ps.item_id=i.id AND ps.user_id=? "
            + where_sql + f" ORDER BY {order}",
            tuple([int(user_id) if user_id is not None else -1, *params]))
        if not slim:
            return [], 0, {}
        groups: list[tuple[Any, list[dict]]] = []
        index: dict[Any, int] = {}
        for row in slim:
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
        media_map = (
            self.ms_get_media_streams_batch(multi_ids) if multi_ids else {})
        grouped: list[tuple[dict, list[dict], dict[str, Any]]] = []
        for _key, members in groups:
            ordered = order_versions(members, media_map)
            merged_ps = self._ms_merged_ps(members)
            if user_id is not None:
                if played is not None and bool(
                        merged_ps["ps_played"]) != played:
                    continue
                if favorite is not None and bool(
                        merged_ps["ps_favorite"]) != favorite:
                    continue
                if resumable is not None:
                    is_resumable = (
                        merged_ps["ps_position_ticks"] > 0
                        and not merged_ps["ps_played"])
                    if is_resumable != resumable:
                        continue
            grouped.append((ordered[0], ordered, merged_ps))
        total = len(grouped)
        page_start = max(0, int(start or 0))
        page_limit = 10000 if limit is None else max(0, int(limit))
        page_groups = grouped[page_start:page_start + page_limit]
        if not page_groups:
            return [], total, {}
        member_ids = [
            int(r["id"]) for _p, ordered, _ps in page_groups
            for r in ordered]
        full = self._ms_fetch_full_rows(member_ids, user_id=user_id)
        primaries: list[dict] = []
        version_map: dict[int, list[dict]] = {}
        for primary_slim, ordered, merged_ps in page_groups:
            members = [
                full[int(r["id"])] for r in ordered
                if int(r["id"]) in full]
            if not members:
                continue
            primary = members[0]
            if user_id is not None and len(members) > 1:
                primary.update(merged_ps)
            primaries.append(primary)
            version_map[int(primary["id"])] = members
        return primaries, total, version_map

    def ms_version_group(
        self, item_id: int, user_id: int | None = None,
    ) -> list[dict]:
        """单条目的多版本组成员行列表（主版本在首位）。

        成员为完整行（主版本优先），主条目行 ps_* 已合并
        （user_id 给定时）。条目不存在返回空列表；不分组类型
        （剧集/季/人物/无集号单集）组内仅自身。
        """
        from .mediaserver.versions import group_key, order_versions

        item_id = int(item_id)
        full = self._ms_fetch_full_rows([item_id], user_id=user_id)
        row = full.get(item_id)
        if row is None:
            return []
        key = group_key(row)
        member_ids = [item_id]
        if key is not None and key[0] == "ep":
            _kind, series_id, season_no, episode_no = key
            rows = self.query_all(
                "SELECT e.id AS id FROM ms_items e "
                "JOIN ms_items s ON s.id=e.parent_id "
                "WHERE s.parent_id=? AND e.type='episode' "
                "AND COALESCE(e.season_no, s.season_no, 0)=? "
                "AND e.episode_no=? "
                "UNION "
                "SELECT e.id AS id FROM ms_items e "
                "WHERE e.parent_id=? AND e.type='episode' "
                "AND COALESCE(e.season_no, 0)=? AND e.episode_no=?",
                (int(series_id), int(season_no), int(episode_no),
                 int(series_id), int(season_no), int(episode_no)))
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
            rows = self.query_all(
                "SELECT id, path, source_path FROM ms_items "
                "WHERE library_id=? AND type='movie' "
                "AND (tmdb_id IS NULL OR tmdb_id=0)",
                (int(library_id),))
            member_ids = sorted(
                {int(r["id"]) for r in rows
                 if normalized_stem(r) == stem} | {item_id})
        if len(member_ids) > 1:
            full = self._ms_fetch_full_rows(member_ids, user_id=user_id)
        members = [full[i] for i in member_ids if i in full]
        if not members:
            return []
        media_map = (
            self.ms_get_media_streams_batch(member_ids)
            if len(members) > 1 else {})
        ordered = order_versions(members, media_map)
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
                self._MS_ITEM_SELECT_WITH_PS
                + f"WHERE i.parent_id IN ({marks}) AND i.type != 'person'",
                tuple([int(user_id), *clean]))
        else:
            rows = self.query_all(
                self._MS_ITEM_SELECT
                + f"WHERE i.parent_id IN ({marks}) AND i.type != 'person'",
                tuple(clean))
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
                "AND type IN ('season', 'series') AND id NOT IN "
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
                types=types or ("movie", "series", "episode"),
                sort="DateCreated", sort_order="Descending",
                start=start, limit=max(1, int(limit or 20)),
                user_id=user_id)
            return rows
        rows, _total = self.ms_query_items(
            library_id=library_id, recursive=True,
            types=types or ("movie", "series", "episode"),
            sort="DateCreated", sort_order="Descending",
            start=start, limit=max(1, int(limit or 20)), user_id=user_id)
        return rows

    def ms_resume(
        self, user_id: int, limit: int = 12, start: int = 0,
        grouped: bool = False,
    ) -> list[dict]:
        if grouped:
            rows = self.query_all(
                self._MS_ITEM_SELECT_WITH_PS
                + "WHERE ps.user_id=? AND ps.position_ticks>0 "
                  "AND ps.played=0 AND i.type IN ('movie', 'episode') "
                  "ORDER BY ps.last_played_at DESC, ps.item_id DESC "
                  "LIMIT 10000",
                (int(user_id), int(user_id)))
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
            self._MS_ITEM_SELECT_WITH_PS
            + "WHERE ps.user_id=? AND ps.position_ticks>0 AND ps.played=0 "
              "AND i.type IN ('movie', 'episode') "
              "ORDER BY ps.last_played_at DESC, ps.item_id DESC "
              "LIMIT ? OFFSET ?",
            (int(user_id), int(user_id), max(1, int(limit or 12)),
             max(0, int(start or 0))))
        return rows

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
            marks = ", ".join("?" for _ in series_ids)
            episodes = self.query_all(
                self._MS_ITEM_SELECT_WITH_PS
                + f"WHERE i.type='episode' AND series.id IN ({marks})",
                tuple([uid, *series_ids]))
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
            return picks[:max(1, int(limit or 12))]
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
        marks = ", ".join("?" for _ in page_ids)
        rows = self.query_all(
            self._MS_ITEM_SELECT_WITH_PS + f"WHERE i.id IN ({marks})",
            tuple([uid, *page_ids]))
        by_id = {int(r["id"]): r for r in rows}
        return [by_id[i] for i in page_ids if i in by_id]

    # -- ms_playstate ------------------------------------------------------
    def ms_get_playstate(self, user_id: int, item_id: int) -> dict | None:
        return self.query_one(
            "SELECT * FROM ms_playstate WHERE user_id=? AND item_id=?",
            (int(user_id), int(item_id)))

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
        self._ms_bump_generation()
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

        return dict(self._ms_count_cached("playback_stats", _compute))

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
    def _ms_parse_streams_json(raw: Any) -> list[dict]:
        if isinstance(raw, list):
            return [s for s in raw if isinstance(s, dict)]
        try:
            parsed = json.loads(str(raw or "[]"))
        except (TypeError, ValueError):
            return []
        if isinstance(parsed, list):
            return [s for s in parsed if isinstance(s, dict)]
        return []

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
            "WHERE i.type IN ('movie', 'episode') AND i.id > ? "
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
            "WHERE type IN ('movie', 'episode')")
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


# ---------------------------------------------------------------------------
# sync_tasks / sync_runs CRUD（STRM 同步任务）
# ---------------------------------------------------------------------------
def list_sync_tasks(db: Database) -> list[dict]:
    """全部同步任务，按 id 升序。"""
    return db.query_all("SELECT * FROM sync_tasks ORDER BY id ASC")


def get_sync_task(db: Database, task_id: int) -> dict | None:
    """按 id 取同步任务，不存在返回 None。"""
    return db.query_one("SELECT * FROM sync_tasks WHERE id=?", (int(task_id),))


def create_sync_task(db: Database, data: dict | None = None, **kwargs: Any) -> int:
    """新建同步任务，返回新任务 id。

    默认值：enabled=0、dry_run=1、remove_orphans=1、copy_metadata=1、
    interval_minutes=0（不定时）。strm_exts/metadata_exts/exclude_words
    存分号分隔字符串。
    """
    merged: dict[str, Any] = {}
    if data:
        merged.update(data)
    merged.update(kwargs)
    fields = _normalize_sync_task_data(merged)
    fields.setdefault("name", "")
    fields.setdefault("media_dir", "")
    fields.setdefault("strm_dir", "")
    fields.setdefault("strm_exts", "")
    fields.setdefault("metadata_exts", "")
    fields.setdefault("exclude_words", "")
    fields.setdefault("enabled", 0)
    fields.setdefault("dry_run", 1)
    fields.setdefault("remove_orphans", 1)
    fields.setdefault("copy_metadata", 1)
    fields.setdefault("interval_minutes", 0)
    now = now_iso()
    fields["created"] = now
    fields["updated"] = now
    cols = list(fields.keys())
    sql = (
        f"INSERT INTO sync_tasks ({', '.join(cols)}) "
        f"VALUES ({', '.join('?' for _ in cols)})"
    )
    return db.execute(sql, [fields[c] for c in cols])


def update_sync_task(
    db: Database, task_id: int, data: dict | None = None, **kwargs: Any
) -> bool:
    """更新同步任务字段（只更新传入的字段），返回是否命中一行。"""
    merged: dict[str, Any] = {}
    if data:
        merged.update(data)
    merged.update(kwargs)
    fields = _normalize_sync_task_data(merged)
    if not fields:
        return get_sync_task(db, task_id) is not None
    fields["updated"] = now_iso()
    assignments = ", ".join(f"{c}=?" for c in fields)
    rowcount = db.execute(
        f"UPDATE sync_tasks SET {assignments} WHERE id=?",
        [*fields.values(), int(task_id)],
    )
    return rowcount > 0


def delete_sync_task(db: Database, task_id: int) -> bool:
    """删除同步任务及其运行记录，返回是否命中一行。"""
    db.execute("DELETE FROM sync_runs WHERE task_id=?", (int(task_id),))
    return db.execute("DELETE FROM sync_tasks WHERE id=?", (int(task_id),)) > 0


def create_sync_run(db: Database, task_id: int, dry_run: int = 0) -> int:
    """新建一条同步运行记录（status=running），返回 run id。

    stats_json 预置 dry_run 标记与零值统计，便于运行中增量更新。
    """
    stats = {
        "dry_run": bool(dry_run),
        "scanned_files": 0,
        "strm_created": 0,
        "strm_updated": 0,
        "strm_skipped": 0,
        "strm_reused": 0,
        "orphans_removed": 0,
        "metadata_copied": 0,
        "errors": 0,
        "error_items": [],
    }
    return db.execute(
        "INSERT INTO sync_runs (task_id, started_at, finished_at, status, stats_json, error) "
        "VALUES (?, ?, NULL, 'running', ?, '')",
        (int(task_id), now_iso(), json.dumps(stats, ensure_ascii=False)),
    )


def update_sync_run(
    db: Database, run_id: int, data: dict | None = None, **kwargs: Any
) -> bool:
    """更新同步运行记录字段（stats_json 可传 dict），返回是否命中一行。"""
    merged: dict[str, Any] = {}
    if data:
        merged.update(data)
    merged.update(kwargs)
    fields = _normalize_sync_run_data(merged)
    if not fields:
        return get_sync_run(db, run_id) is not None
    assignments = ", ".join(f"{c}=?" for c in fields)
    rowcount = db.execute(
        f"UPDATE sync_runs SET {assignments} WHERE id=?",
        [*fields.values(), int(run_id)],
    )
    return rowcount > 0


def get_sync_run(db: Database, run_id: int) -> dict | None:
    """按 id 取同步运行记录，不存在返回 None。"""
    return db.query_one("SELECT * FROM sync_runs WHERE id=?", (int(run_id),))


def list_sync_runs(db: Database, task_id: int, limit: int = 20) -> list[dict]:
    """某任务的运行记录，按 id 降序（最新在前）。"""
    limit = max(1, int(limit))
    return db.query_all(
        "SELECT * FROM sync_runs WHERE task_id=? ORDER BY id DESC LIMIT ?",
        (int(task_id), limit),
    )


_RUN_TABLES = ("sync_runs", "rapid_runs", "clean_runs")


def latest_runs_by_task(
    db: Database, table: str, task_ids: Sequence[int]
) -> dict[int, dict]:
    """批量取多个任务各自最新一条运行记录（按 id 最大），返回 {task_id: row}。

    一次查询替代逐任务 list_*_runs(limit=1) 的 N+1；table 仅允许
    sync_runs / rapid_runs / clean_runs 三个运行记录表。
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


def get_running_sync_run(db: Database, task_id: int) -> dict | None:
    """某任务当前 running 的运行记录（取最新一条），无则 None。"""
    return db.query_one(
        "SELECT * FROM sync_runs WHERE task_id=? AND status='running' "
        "ORDER BY id DESC LIMIT 1",
        (int(task_id),),
    )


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


def count_rapid_history(
    db: Database, task_id: int | None = None, status: str | None = None
) -> int:
    """秒传历史计数（分页总页数用）；可按 task_id/status 过滤。"""
    clauses: list[str] = []
    params: list[Any] = []
    if task_id is not None:
        clauses.append("task_id=?")
        params.append(int(task_id))
    if status:
        clauses.append("status=?")
        params.append(str(status))
    where = f" WHERE {' AND '.join(clauses)}" if clauses else ""
    row = db.query_one(f"SELECT COUNT(*) AS n FROM rapid_history{where}", tuple(params))
    return int(row["n"]) if row else 0


def get_rapid_history(db: Database, history_id: int) -> dict | None:
    """按 id 取秒传历史记录，不存在返回 None。"""
    return db.query_one("SELECT * FROM rapid_history WHERE id=?", (int(history_id),))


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


def list_rapid_states(db: Database, task_id: int) -> list[dict]:
    """某秒传任务的全部增量状态，按 rel_path 升序。"""
    return db.query_all(
        "SELECT * FROM rapid_states WHERE task_id=? ORDER BY rel_path ASC",
        (int(task_id),),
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


def list_settings_snapshots(db: Database, limit: int = 10) -> list[dict]:
    """快照元信息列表（不含 payload，最新在前）。"""
    limit = max(1, int(limit))
    return db.query_all(
        "SELECT id, ts, source FROM settings_snapshots ORDER BY id DESC LIMIT ?",
        (limit,))
