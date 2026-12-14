"""设置读写：settings 表 + 敏感值 Fernet 加密。

契约：
- ``get(key, default="")``：读普通设置；未落库时回落 DEFAULT_SETTINGS，
  再回落 ``default``。落库值若为 ``enc:`` 密文且有 cipher，自动解密返回。
- ``set(key, value)``：明文落库（普通设置用）。
- ``get_secret(key)``：解密读（敏感设置用；与 get 同样自动解密）。
- ``set_secret(key, value)``：加密落库（有 cipher 时）；无 cipher 时明文落库
  （仅测试/无加密部署的兜底，正式部署必须传 cipher）。
- ``session_secret`` 首次启动自动生成并落库，之后保持稳定。

敏感值永不回显：``all_public()`` 对敏感键掩码为 ``********``。
"""

from __future__ import annotations

import contextvars
import threading
import json
import re
import secrets
import time
from typing import Any

from .crypto import CredentialCipher
from .db import Database, now_iso

#: 审计来源（请求路径等）：Web 层按请求设置，SettingsStore 写审计时读取。
#: 默认 "settings-store" 表示非 Web 路径（调度/内部调用）的直接写入。
audit_source_var: contextvars.ContextVar[str] = contextvars.ContextVar(
    "tesee_settings_audit_source", default="settings-store")

SENSITIVE_HINTS = (
    "token",
    "password",
    "cookie",
    "secret",
    "key",
    "session",
    "credential",
    "hash",
)

MASK = "********"

#: 内部心跳/运行状态键：由调度与轮询高频写入（TG 长轮询、暂存上云
#: 每轮、自动扫描调度等），不是用户配置变更，不写 settings_audit
#: （否则审计表日增数千行，淹没真正的配置变更）。只豁免审计，
#: 值照常落库供面板展示。新增高频状态键时登记到这里。
AUDIT_EXEMPT_KEYS = frozenset({
    # TG 收链接机器人轮询/待确认状态
    "tg_link_bot_last_poll_at",
    "tg_link_bot_last_message_at",
    "tg_link_bot_recent",
    "tg_hdhaven_pending",
    "tg_re0_pending",
    # 下载暂存上云每轮状态
    "staging_last_run_at",
    "staging_last_result",
    "staging_space_alert_active",
    # 媒体库定时扫描调度状态
    "media_auto_scan_next_at",
    "media_auto_scan_last_at",
    "media_auto_scan_last_result",
    # 维护/备份/签到简报等每日状态
    "maintenance_last_run",
    "last_backup_at",
    "backup_failure_alert_date",
    "checkin_brief_sent_date",
    "daily_briefing_sent_date",
    "mp_subtitle_last_auto_date",
    # 登录态探活/刷新状态
    "p115_check_at",
    "p115_check_ok",
    "p115_login_at",
    "guangya_token_expires_at",
    "guangya_verified_at",
    "jying_login_cooldown_until",
    # TG 通知持久去重状态（订阅引擎按日/按候选去重）
    "tg_notify_dedup_state",
})

# 全部默认值以字符串形式存放（settings 表 value 为 TEXT）。
DEFAULT_SETTINGS: dict[str, str] = {
    "tmdb_api_key": "",
    "ai_base_url": "https://maas.qianwenaiapi.com/compatible-mode/v1",
    "ai_model": "qwen4-max",
    "ai_api_key": "",
    "emby_url": "http://127.0.0.1:8096",
    "emby_api_key": "",
    "tg_bot_token": "",
    "tg_chat_id": "",
    "web_username": "admin",
    "web_password_hash": "",
    "poll_interval_sec": "60",
    "max_files_per_run": "20",
    "session_secret": "",
    # ---- Tesee 融入：订阅追更 ----
    # 调度间隔（秒）
    "subs_poll_interval_sec": "1800",
    "radar_poll_interval_sec": "1200",
    "tesee_scheduler_enabled": "1",
    "checkin_enabled": "1",
    "auto_transfer": "1",
    "p115_checkin_enabled": "1",
    # 每日签到时间（HH:MM，本地时间；canonical 键 checkin_time，
    # 历史键 checkin_hour/minute 仅读时回落、不再写入/导出）
    "checkin_time": "06:13",
    # 网盘目标目录
    "guangya_target_dir": "来自：分享",
    "guangya_offline_dir": "来自：离线",
    # 115 根下无 115open 文件夹（逻辑路径 /CloudNAS/115open 即 115 根），
    # 归档 watch 的 API 路径是根级 sylink。
    "p115_target_dir": "sylink",
    "p115_offline_dir": "sylink",
    "p123_target_dir": "MyHaven",
    "p123_offline_dir": "MyHaven/离线",
    # 解锁预算（门控语义与 Tesee 一致：auto_unlock 关或单轮/每日上限为 0 即暂停；
    # 单条积分上限 0 = 不限）。默认值取生产状态：自动解锁关闭、每日上限 0。
    "auto_unlock": "0",
    "unlock_max_per_run": "3",
    "unlock_daily_max": "0",
    "unlock_max_points_per_item": "0",
    "unlock_min_balance_reserve": "0",
    # 转存
    "transfer_delay_sec": "0",
    "p115_offline_daily_max": "10",
    # 转存失败重试队列：指数退避（base * 2^retry_count，封顶 max_delay），
    # transfer_retry_max 为自动重试次数上限（0 = 不自动重试，仍可手动重试）
    "transfer_retry_max": "3",
    "transfer_retry_base_sec": "60",
    "transfer_retry_max_delay_sec": "3600",
    # 候选评分权重（同集多候选按评分取优）：分辨率/字幕/大小/来源优先级
    "candidate_score_weight_resolution": "40",
    "candidate_score_weight_subtitle": "20",
    "candidate_score_weight_size": "15",
    "candidate_score_weight_source": "25",
    "candidate_source_priority": "hdhaven,re0,jying,radar",
    # 每日追更简报时刻（HH:MM，本地时间）
    "daily_briefing_time": "09:00",
    # 雷达频道（逗号或换行分隔）
    "radar_channels": "hdhavenpd",
    # Telegram（与 MyMedia 现有 TG 设置共用一份；迁移时以 Tesee 机器人配置为准）
    "tg_allowed_user_ids": "",
    "tg_notify_enabled": "1",
    # 追更新增分事件开关（默认开；判定仍走 tg_event_enabled 的回落逻辑）
    "tg_notify_new_candidate": "1",
    "tg_notify_daily_briefing": "1",
    # 资源站账号（敏感项自动加密）
    "hdhaven_token": "",
    "hdhaven_app_id": "",
    "hdhaven_app_key": "",
    "hdhaven_access_token": "",
    "hdhaven_api_base": "https://hdhaven.com/api/openapi/v1",
    "hdhaven_daily_max": "200",
    "hdhaven_direct_max_points": "0",
    "hdhaven_scope": "account:read checkin:write resources:read resources:unlock notifications:read notifications:write",
    "jying_username": "",
    "jying_password": "",
    "jying_token": "",
    "re0_username": "",
    "re0_password": "",
    "re0_api_base": "https://re0.me",
    "re0_direct_max_points": "0",
    "re0_checkin_enabled": "1",
    "re0_session": "",
    "re0_bound_user": "",
    # 网盘登录态（p115_cookie 与秒传模块共用同一会话）
    "guangya_refresh_token": "",
    "p115_cookie": "",
    "p123_token": "",
    "p123_username": "",
    "p123_password": "",
    # 日志与数据清理：log_retention_days 为历史类记录保留天数
    # （默认 90，0=不清理历史类）；每日维护做日志轮转（>10MB
    # 保留尾部 1MB）+ 保留期清理 + 图片统计缓存刷新
    "log_level": "INFO",
    "log_retention_days": "90",
    "maintenance_last_run": "",
    # ---- 播放（直链） ----
    # 直链缓存上限（秒）：实际 TTL 取链路有效期与此上限较小值；
    # 115 链实测约 17 天、光鸭链约 15 分钟，上限 1 天不截断长链、
    # 也不放大短链（短链靠预热续命）。
    "url_cache_expire": "86400",
    # 直链 UA 策略：client=用播放客户端 UA 取直链；fixed=用固定 UA。
    # 115 直链通常绑定取链 UA，默认 client 最稳妥（见播放设计说明）
    "ua_strategy": "client",
    "ua_fixed": "",
    # 网盘请求最小间隔（秒），播放直链串行限速（下限 0.3）
    "drive_min_interval_sec": "0.35",
    # 播放预热：播放成功后后台预取同剧下一集直链入直链缓存（默认开）
    "prefetch_next_episode": "1",
    # ---- 备份（app.backup）----
    # 备份口令（敏感，加密落库）：设了则导出/自动备份整包加密，未设为明文
    "backup_password": "",
    # 最近一次成功备份时刻（运行时状态，不参与设置导出）
    "last_backup_at": "",
    # 光鸭令牌组（与追更共用同一会话；guangya_refresh_token 见上）
    "guangya_access_token": "",
    "guangya_token_expires_at": "",
    "guangya_device_id": "",
    "guangya_smid": "",
    "guangya_phone": "",
    # ---- 下载整理工具 同类功能（app/mp）----
    # 发现：豆瓣热门榜单开关（失败降级只显示 TMDB）
    "mp_discover_douban_enabled": "1",
    # 字幕补全：OpenSubtitles 已实现（API Key 必填，下载需账号令牌故另有
    # 用户名/密码）；射手网为预留接口。每日自动补全默认关，单日上限 0=暂停。
    "subtitle_provider": "opensubtitles",
    "opensubtitles_api_key": "",
    "opensubtitles_username": "",
    "opensubtitles_password": "",
    "subtitle_auto_enabled": "0",
    "subtitle_daily_max": "20",
    "subtitle_languages": "zh-CN,zh-TW,en",
    "subtitle_interval_sec": "3",
    "subtitle_auto_hour": "3",
    "mp_subtitle_last_auto_date": "",
    # 下载器联动（qBittorrent）：密码加密存储；完成自动归档默认关，
    # qb_archive_task_id=0 表示自动选择归档任务。
    "qb_url": "http://127.0.0.1:9090",
    "qb_username": "",
    "qb_password": "",
    "qb_download_dir": "",
    "qb_archive_enabled": "0",
    "qb_archive_task_id": "0",
    "qb_poll_interval_sec": "60",
    "qb_archive_retry_max": "5",
    # PT 站点（NexusPHP）：站点 Cookie 经 secret 机制加密存储
    # （键 pt_site_cookie_{id}，不在默认值表内）；保存路径为 qB 侧路径。
    "pt_enabled": "1",
    "pt_poll_interval_sec": "1800",
    "pt_min_seeders": "1",
    "pt_free_first": "1",
    "pt_max_per_run": "3",
    "pt_request_interval_sec": "1",
    # PT 每日签到时间（HH:MM 明确时刻，本地时间；签到页与 PT 设置共用此键）
    "pt_checkin_time": "07:30",
    "pt_checkin_enabled": "1",
    "pt_savepath_tv": "/downloads/tv",
    "pt_savepath_movie": "/downloads/movies",
    # ---- 授权（app.license）----
    # 授权服务器地址（空 = 环境变量 TESEE_LICENSE_SERVER 或官方默认地址）
    "license_server": "",
    # 授权令牌与终局令牌（敏感，加密落库；键名含 token 自动命中敏感词表）
    "license_token": "",
    "license_eol_token": "",
    # 授权状态（运行时状态，不参与设置导出语义）：明确拒绝原因/上次复验
    "license_reject_reason": "",
    "license_last_verified_at": "",
    "license_last_verify_result": "",
    "license_last_error": "",
    # ---- 媒体服务端（自建，app.mediaserver；Emby 协议兼容，默认 8140）----
    # 开关/端口/服务器名在设置中心「媒体服务端（自建）」分组维护；
    # 端口在运行时启动时绑定，变更后重启 Tesee 生效。
    # media_server_id 为服务器标识（非敏感，键名不命中敏感词表）。
    "media_server_enabled": "1",
    "media_download_images": "1",
    "media_server_port": "8140",
    "media_server_name": "Tesee",
    "media_server_id": "",
    "media_auto_scan_hours": "6",
    # media_probe_enabled：ffprobe 媒体流探测（新条目懒探测+回填，
    # 单并发限速；真实流优先 Emby 导入，探测补新入库条目）
    "media_probe_enabled": "1",
    # media_image_size_mode：sized=TMDB 图片按展示尺寸落盘（海报
    # w500/背景 w1280/剧照 w300），导入重跑时超尺寸存量重下替换；
    # compact=省空间档（海报 w342/背景 w780/剧照 w185）；
    # original=不改写图片 URL（旧行为，原图落盘）
    "media_image_size_mode": "sized",
    # media_image_webp：新下载图片转 WebP（质量 80，默认开；
    # Pillow 无 WebP 支持时自动降级）；存量走批量转换任务
    "media_image_webp": "1",
    "image_stats_cache": "",
    "image_webp_progress": "",
    "image_webp_stop": "0",
    # 图片变体缓存（?w=185|342|780 的 WebP 变体）容量上限与
    # 每日 LRU 淘汰开关：默认上限 2 GiB，按 mtime 最旧先淘汰
    # （变体命中时节流 touch mtime，使 mtime≈最近使用）。
    "image_variant_max_bytes": "2147483648",
    "image_variant_prune_enabled": "1",
    # ---- 订阅请求量治理（防风控）----
    # 无变化订阅搜索退避：缺集集合未变且上轮搜索无候选时指数
    # 延长该订阅的搜索间隔（base*2^streak，上限 max，默认
    # 30 分钟起步、6 小时封顶）；新订阅/手动触发/有新候选
    # 不受退避影响。TMDB 总集数回填间隔：连载剧至多每该间隔
    # 查一次 TMDB 详情（已完结剧永不重查）；TMDB 客户端响应
    # 缓存 TTL（秒，0=关闭缓存）。
    "subs_search_backoff_enabled": "1",
    "subs_search_backoff_base_sec": "1800",
    "subs_search_backoff_max_sec": "21600",
    "subs_tmdb_backfill_interval_sec": "21600",
    "tmdb_cache_ttl_sec": "3600",
    # ---- 归档触发 ----
    # ---- 光鸭 API 原生化 ----
    # media_scan_api_guangya / archive_api_guangya：光鸭库扫描与 GY
    # 归档是否走光鸭 API（关=回退挂载遍历/文件操作）；
    # media_guangya_mount_prefix：媒体库光鸭根的挂载前缀（逻辑路径
    # 去掉该前缀即光鸭云内相对路径）。
    # media_guangya_api_bases：挂载前缀 -> 光鸭 API 目录基底（JSON
    # 对象，""=API 根目录）；/media/光鸭云盘 对应 API 的 media
    # 文件夹，/CloudNAS/光鸭云盘 对应 API 根目录（实测结构）。
    "media_scan_api_guangya": "1",
    "archive_api_guangya": "1",
    "media_guangya_mount_prefix": "/media/光鸭云盘",
    "media_guangya_api_bases": (
        '{"/media/光鸭云盘": "media", "/CloudNAS/光鸭云盘": ""}'),
    # ---- 115 API 原生化 ----
    # media_scan_api_115 / archive_api_115：115 库扫描与 115open
    # 归档是否走 115 API（关=回退挂载遍历/文件操作）；
    # media_p115_api_bases：挂载前缀 -> 115 API 目录基底（JSON
    # 对象，""=API 根目录）；115 API 根无 115open 文件夹，
    # /media/115open 对应「媒体」，/CloudNAS/115open 对应根目录。
    # p115_min_interval_sec：115 请求全局串行最小间隔（秒）。
    "media_scan_api_115": "1",
    "archive_api_115": "1",
    "media_p115_mount_prefix": "/media/115open",
    "media_p115_api_bases": (
        '{"/media/115open": "媒体", "/CloudNAS/115open": ""}'),
    "p115_min_interval_sec": "0.35",
    # ---- 下载暂存上云 ----
    # 外部整理工具把文件整理到本地暂存目录，Tesee 监视暂存并秒传
    # 到 115 sylink，核实落盘后删本地文件，随后归档链路照常。
    # staging_min_free_gb：暂存所在文件系统剩余空间低于此值
    # 时暂停上传并 TG 告警一次（恢复自动继续）。
    "staging_enabled": "1",
    "staging_dir": "/data/staging",
    "staging_target_dir": "sylink",
    "staging_interval_sec": "60",
    "staging_stable_sec": "120",
    "staging_min_free_gb": "5",
    "staging_max_attempts": "5",
    "staging_last_run_at": "",
    "staging_last_result": "",
    "staging_space_alert_active": "0",
    # TG 收链接转存机器人（长轮询；管理员私聊发链接自动转存+归档）
    "tg_link_bot_enabled": "0",
    "tg_admin_ids": "",
    "tg_link_bot_last_poll_at": "",
    "tg_link_bot_last_message_at": "",
    "tg_link_bot_recent": "[]",
    # TG 分事件开关（tg_notify_archive/unlock/transfer/checkin 等）
    # 不在此预置：未单独设置时回落 tg_notify_enabled 总开关，
    # 见 app.notify.tg_event_enabled；设置页保存后才落库。
}

_TRUE_VALUES = {"1", "true", "yes", "on", "y"}
_FALSE_VALUES = {"0", "false", "no", "off", "n", ""}


def is_sensitive_key(key: str) -> bool:
    """键名是否命中敏感词表（大小写不敏感）。"""
    lowered = (key or "").lower()
    return any(hint in lowered for hint in SENSITIVE_HINTS)


def _to_storage(value: Any) -> str:
    if value is None:
        return ""
    if isinstance(value, bool):
        return "1" if value else "0"
    return str(value)


# ---------------------------------------------------------------------------
# 每日签到时间（checkin_time）：调度/展示/导出导入的唯一口径
# ---------------------------------------------------------------------------
CHECKIN_TIME_DEFAULT = (6, 13)
_HHMM_RE = re.compile(r"^(\d{1,2}):(\d{1,2})$")


def parse_hhmm(raw: Any) -> tuple[int, int] | None:
    """解析 HH:MM（00:00–23:59）；非法返回 None。"""
    match = _HHMM_RE.match(str(raw or "").strip())
    if not match:
        return None
    hour, minute = int(match.group(1)), int(match.group(2))
    if hour > 23 or minute > 59:
        return None
    return hour, minute


def _stored_setting(settings: Any, key: str) -> Any:
    """落库原值（未落库返回 None），不回落默认值。

    SettingsStore 走 _raw（缓存的落库行）；dict 直接查键；其余鸭子类型
    对象回落 get(key, "")（空/None 视为未落库）。
    """
    if settings is None:
        return None
    raw_fn = getattr(settings, "_raw", None)
    if callable(raw_fn):
        try:
            return raw_fn(key)
        except Exception:
            pass
    if isinstance(settings, dict):
        return settings.get(key)
    get_fn = getattr(settings, "get", None)
    if callable(get_fn):
        try:
            value = get_fn(key, "")
        except TypeError:
            try:
                value = get_fn(key)
            except Exception:
                return None
        except Exception:
            return None
        return None if value in (None, "") else value
    return getattr(settings, key, None)


def _bounded_int(raw: Any, default: int, maximum: int) -> int:
    try:
        value = int(float(raw))
    except (TypeError, ValueError):
        return default
    return value if 0 <= value <= maximum else default


def effective_checkin_hhmm(settings: Any) -> tuple[int, int]:
    """每日签到时间的有效值（本地时间）。

    优先级：落库的 checkin_time（合法 HH:MM）> 落库的
    checkin_hour/checkin_minute（历史兼容键）> 默认 06:13。
    非法落库值（如 25:70）逐级回落，绝不抛错打断调度。
    """
    parsed = parse_hhmm(_stored_setting(settings, "checkin_time"))
    if parsed is not None:
        return parsed
    hour_raw = _stored_setting(settings, "checkin_hour")
    minute_raw = _stored_setting(settings, "checkin_minute")
    if hour_raw is not None or minute_raw is not None:
        return (
            _bounded_int(hour_raw, CHECKIN_TIME_DEFAULT[0], 23),
            _bounded_int(minute_raw, CHECKIN_TIME_DEFAULT[1], 59),
        )
    parsed = parse_hhmm(_stored_setting(settings, "checkin_time"))
    return parsed or CHECKIN_TIME_DEFAULT


def format_checkin_hhmm(settings: Any) -> str:
    """有效签到时间格式化为 HH:MM（页面展示/导出同步用）。"""
    hour, minute = effective_checkin_hhmm(settings)
    return f"{hour:02d}:{minute:02d}"


PT_CHECKIN_TIME_DEFAULT = (7, 30)


def effective_pt_checkin_hhmm(settings: Any) -> tuple[int, int]:
    """PT 每日签到时间的有效值：明确 HH:MM（默认 07:30）。

    落库值合法则用之；未设置/留空/非法一律回落默认，不再随机分钟。
    """
    parsed = parse_hhmm(_stored_setting(settings, "pt_checkin_time"))
    return parsed or PT_CHECKIN_TIME_DEFAULT


def format_pt_checkin_hhmm(settings: Any) -> str:
    """PT 有效签到时间格式化为 HH:MM（页面展示用）。"""
    hour, minute = effective_pt_checkin_hhmm(settings)
    return f"{hour:02d}:{minute:02d}"


class SettingsStore:
    """settings 表的访问层。"""

    # 读缓存 TTL（秒）：设置页一次组装要读上百个键，逐键查库在
    # 生产库上可达秒级；批量加载一次 + 本实例写入即时更新缓存。
    _CACHE_TTL_SEC = 45.0

    def __init__(self, db: Database, cipher: CredentialCipher | None = None) -> None:
        self.db = db
        self.cipher = cipher
        self._cache: dict[str, str] | None = None
        self._cache_ts = 0.0
        self._cache_lock = threading.Lock()
        self._decrypt_cache: dict[str, str] = {}
        self._ensure_session_secret()

    # -- 内部 ----------------------------------------------------------
    def _load_cache(self) -> dict[str, str]:
        # TTL 45s + 单飞：并发过期只查一次全表；本实例写入即时
        # 更新缓存（_store/delete），外部直写至多延迟一个 TTL。
        now = time.monotonic()
        if self._cache is not None and now - self._cache_ts < self._CACHE_TTL_SEC:
            return self._cache
        with self._cache_lock:
            now = time.monotonic()
            if self._cache is not None and \
                    now - self._cache_ts < self._CACHE_TTL_SEC:
                return self._cache
            rows = self.db.query_all("SELECT key, value FROM settings")
            self._cache = {
                str(r["key"]): ("" if r["value"] is None else str(r["value"]))
                for r in rows
            }
            self._cache_ts = now
            return self._cache


    def _raw(self, key: str) -> str | None:
        try:
            cache = self._load_cache()
        except Exception:
            row = self.db.query_one("SELECT value FROM settings WHERE key=?", (key,))
            return None if row is None else ("" if row["value"] is None else str(row["value"]))
        return cache.get(key)

    def _decrypt(self, raw: str) -> str:
        # 解密缓存：同一密文重复读（设置页上百键/调度轮询）不再
        # 反复 Fernet 解密；写入时清缓存防旧值。
        cached = self._decrypt_cache.get(raw)
        if cached is not None:
            return cached
        if self.cipher is not None:
            plain = self.cipher.try_decrypt_value(raw)
            if len(self._decrypt_cache) > 512:
                self._decrypt_cache.clear()
            self._decrypt_cache[raw] = plain
            return plain
        # 无 cipher 时无法解密：密文按未配置处理，绝不外泄密文。
        if CredentialCipher.is_encrypted(raw):
            return ""
        return raw

    def _store(self, key: str, text: str) -> None:
        self.db.execute(
            "INSERT INTO settings (key, value, updated) VALUES (?, ?, ?) "
            "ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated=excluded.updated",
            (key, text, now_iso()),
        )
        if self._cache is not None:
            self._cache[key] = text
            self._cache_ts = time.monotonic()
        self._decrypt_cache.clear()

    def _ensure_session_secret(self) -> None:
        """首次启动自动生成 session_secret 并落库；已存在则不动。"""
        try:
            raw = self._raw("session_secret")
            if raw is not None and self._decrypt(raw):
                return
            generated = secrets.token_urlsafe(32)
            if self.cipher is not None:
                self._store("session_secret", self.cipher.encrypt_value(generated))
            else:
                self._store("session_secret", generated)
        except Exception:
            # settings 表尚不可用等极端情况不阻断构造；Web 层可再调 seed_defaults。
            pass

    # -- 审计（设置中心第二轮） -------------------------------------------
    def _audit(self, key: str, old_effective: str, new_effective: str) -> None:
        """变更审计：值未变不记；敏感键只记「已设置/未设置」状态，永不记值。

        覆盖面：所有经 set/set_secret/delete 的写入（含设置中心各分组保存、
        导入、回滚与内部调用）；_store 直写（session_secret 引导）不审计。
        内部心跳/运行状态键（AUDIT_EXEMPT_KEYS）不审计，防审计表被
        TG 轮询、暂存每轮状态等高频写入淹没。
        审计失败绝不阻断设置写入。
        """
        if key in AUDIT_EXEMPT_KEYS:
            return
        if old_effective == new_effective:
            return
        try:
            from .db import add_settings_audit

            sensitive = is_sensitive_key(key)
            if sensitive:
                old_summary = "已设置" if old_effective else "未设置"
                new_summary = "已设置" if new_effective else "未设置"
            else:
                old_summary = old_effective[:80]
                new_summary = new_effective[:80]
            add_settings_audit(
                self.db, key, audit_source_var.get(), sensitive,
                old_summary, new_summary)
        except Exception:
            pass

    # -- 基础读写 --------------------------------------------------------
    def get(self, key: str, default: str = "") -> str:
        """读取设置（落库密文自动解密）。

        未落库时：显式传入的非空 ``default`` 优先，其次回落
        :data:`DEFAULT_SETTINGS`，最后返回 ``default``。
        """
        raw = self._raw(key)
        if raw is not None:
            return self._decrypt(raw)
        if default != "":
            return default
        return DEFAULT_SETTINGS.get(key, default)

    def set(self, key: str, value: Any) -> None:
        """明文写入普通设置。敏感设置请用 :meth:`set_secret`。"""
        text = _to_storage(value)
        old = self.get(key, "")
        self._store(key, text)
        self._audit(key, old, text)

    def delete(self, key: str) -> None:
        old = self.get(key, "")
        self.db.execute("DELETE FROM settings WHERE key=?", (key,))
        if self._cache is not None:
            self._cache.pop(key, None)
            self._cache_ts = time.monotonic()
        self._decrypt_cache.clear()
        self._audit(key, old, "")

    def is_set(self, key: str) -> bool:
        """该键是否有非空有效值（不暴露值本身）。"""
        raw = self._raw(key)
        if raw is None:
            return bool(DEFAULT_SETTINGS.get(key))
        if CredentialCipher.is_encrypted(raw):
            return bool(raw[len("enc:"):])
        return bool(raw)

    # -- 敏感值 ----------------------------------------------------------
    def get_secret(self, key: str, default: str = "") -> str:
        """读取敏感设置（解密后返回；只供客户端内部使用，勿打日志/回显）。"""
        return self.get(key, default)

    def set_secret(self, key: str, value: Any) -> None:
        """加密写入敏感设置（无 cipher 时明文兜底，仅测试场景）。"""
        text = _to_storage(value)
        old = self.get(key, "")
        stored = text
        if stored and self.cipher is not None:
            stored = self.cipher.encrypt_value(stored)
        self._store(key, stored)
        self._audit(key, old, text)

    # -- 类型化 ----------------------------------------------------------
    def get_int(self, key: str, default: int = 0) -> int:
        raw = self.get(key, "")
        try:
            return int(float(raw)) if raw != "" else default
        except (TypeError, ValueError):
            return default

    def get_bool(self, key: str, default: bool = False) -> bool:
        raw = self.get(key, "").strip().lower()
        if raw in _TRUE_VALUES:
            return True
        if raw in _FALSE_VALUES:
            return default if raw == "" and key not in DEFAULT_SETTINGS else False
        return default

    def get_json(self, key: str, default: Any = None) -> Any:
        raw = self.get(key, "")
        if not raw:
            return default
        try:
            return json.loads(raw)
        except (TypeError, ValueError):
            return default

    def set_json(self, key: str, obj: Any, secret: bool = False) -> None:
        text = json.dumps(obj, ensure_ascii=False)
        if secret:
            self.set_secret(key, text)
        else:
            self.set(key, text)

    # -- 对外展示 ----------------------------------------------------------
    def all_public(self) -> dict[str, str]:
        """全部设置的安全视图：敏感且已设置的值掩码为 ``********``。"""
        rows = self.db.query_all("SELECT key, value FROM settings")
        stored = {str(r["key"]): ("" if r["value"] is None else str(r["value"])) for r in rows}
        keys = list(dict.fromkeys([*DEFAULT_SETTINGS.keys(), *stored.keys()]))
        out: dict[str, str] = {}
        for key in keys:
            if key in stored:
                raw = stored[key]
                if is_sensitive_key(key) or CredentialCipher.is_encrypted(raw):
                    out[key] = MASK if self.is_set(key) else ""
                else:
                    out[key] = raw
            else:
                out[key] = "" if is_sensitive_key(key) else DEFAULT_SETTINGS.get(key, "")
        return out

    # -- 快照（导入前备份 / 回滚） ----------------------------------------
    def snapshot_raw(self) -> dict[str, str]:
        """全部 settings 原始行 {key: 落库值}（敏感行保持 enc: 密文形态）。"""
        rows = self.db.query_all("SELECT key, value FROM settings")
        return {str(r["key"]): ("" if r["value"] is None else str(r["value"]))
                for r in rows}

    def restore_raw(self, rows: dict[str, str]) -> None:
        """把 settings 表恢复为快照原始行：逐键原样写回（不二次加密），
        快照中没有的键删除（session_secret 除外，永不删除以免会话失效）。
        逐键走 _audit（来源由调用方经 audit_source_var 标注），敏感键不记值。
        """
        current = self.snapshot_raw()
        for key, raw in rows.items():
            old = self.get(key, "")
            self._store(key, raw)
            self._audit(key, old, self._decrypt(raw))
        for key in current:
            if key not in rows and key != "session_secret":
                self.delete(key)

    def seed_defaults(self) -> None:
        """把 DEFAULT_SETTINGS 中缺失的键落库（已有的不动），并确保 session_secret。"""
        for key, value in DEFAULT_SETTINGS.items():
            if key == "session_secret":
                continue
            if self._raw(key) is None:
                self.set(key, value)
        # 一次性迁移：直链缓存上限旧默认 1800 秒会把 115 长链
        # （实测约 17 天）截断到 30 分钟，下一集预取必过期；
        # 仍停留在旧默认值的库升到新默认 86400（用户改过的不动）。
        try:
            if self._raw("url_cache_expire") == "1800":
                self.set("url_cache_expire", "86400")
        except Exception:
            pass
        self._ensure_session_secret()
