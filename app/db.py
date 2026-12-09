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
from datetime import datetime, timezone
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

-- 播放反代相关表（字段与旧版播放模块表结构对齐，便于迁移脚本逐行搬运）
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

-- 媒体发现与下载联动功能（app/mp）：缺集扫描缓存 / 字幕 / 下载归档日志 / 助手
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
        conn = sqlite3.connect(self.path, timeout=10.0, check_same_thread=False)
        conn.row_factory = sqlite3.Row
        conn.execute("PRAGMA foreign_keys=ON")
        conn.execute("PRAGMA busy_timeout=5000")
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

    def add_history(self, data: dict | None = None, **kwargs: Any) -> int:
        return add_history(self, data, **kwargs)

    def list_history(self, limit: int = 100, task_id: int | None = None,
                     offset: int = 0) -> list[dict]:
        return list_history(self, limit=limit, task_id=task_id, offset=offset)

    def count_history(self, task_id: int | None = None) -> int:
        return count_history(self, task_id=task_id)

    def get_history(self, history_id: int) -> dict | None:
        return get_history(self, history_id)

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

    def get_running_sync_run(self, task_id: int) -> dict | None:
        return get_running_sync_run(self, task_id)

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
