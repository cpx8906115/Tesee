"""播放运行时：装配网盘驱动与直链缓存，供媒体服务端播放解析复用。

与 Tesee 主应用的衔接：
- 复用主应用的 Database（play_records/url_cache 表）与 SettingsStore（同一 settings 表）；
- 115 直链读 ``p115_cookie``，与秒传/转存同一会话；
- 光鸭优先复用 Tesee 运行时的 GuangyaClient 实例（同一令牌、同一刷新锁），
  无 Tesee 运行时时自建客户端（仍读同一令牌键）。

历史上的 Emby 播放反代（8131 监听）已删除：播放统一走媒体服务端
8140 直链解析，播放记录仍落 play_records。
"""

from __future__ import annotations

import logging
from datetime import datetime, time, timezone
from typing import Any

from .cache import DirectUrlCache
from .drives.guangya_drive import GuangyaDrive
from .drives.p115_drive import P115Drive

logger = logging.getLogger("mymedia.playback.runtime")


def today_start_utc_iso() -> str:
    """本地今天零点的 UTC ISO（播放「今日」计数口径）。"""
    local_now = datetime.now().astimezone()
    start_local = datetime.combine(local_now.date(), time.min, tzinfo=local_now.tzinfo)
    return start_local.astimezone(timezone.utc).isoformat(timespec="seconds")


def today_play_stats(db: Any) -> dict[str, Any]:
    """今日播放计数（仪表盘卡片与状态接口共用）：总数/直链命中率/失败数。"""
    stats: dict[str, Any] = {
        "total": 0, "redirect": 0, "proxy": 0, "failed": 0, "error": 0,
        "failures": 0, "hit_rate": None, "hit_rate_display": "—",
    }
    try:
        counts = db.play_counts(today_start_utc_iso())
    except Exception:
        return stats
    stats.update(counts)
    stats["failures"] = int(counts.get("failed") or 0) + int(counts.get("error") or 0)
    total = int(counts.get("total") or 0)
    if total:
        rate = int(counts.get("redirect") or 0) / total
        stats["hit_rate"] = round(rate, 4)
        stats["hit_rate_display"] = f"{rate * 100:.0f}%"
    return stats


class PlaybackRuntime:
    """播放子系统运行时句柄（挂在 ``app.state.playback``）。

    只装配网盘驱动与直链缓存：媒体服务端经 ``url_cache``/``drives``
    复用同一缓存与驱动实例。
    """

    def __init__(self, db: Any, settings: Any, guangya_client: Any = None,
                 license_manager: Any = None) -> None:
        self.db = db
        self.settings = settings
        self.license_manager = license_manager
        self.p115 = P115Drive(settings)
        # db 供光鸭 path->file_id 持久缓存（冷起播免逐段解析）
        self.guangya = GuangyaDrive(settings, client=guangya_client, db=db)
        try:
            expire = float(settings.get_int("url_cache_expire", 86400) or 86400)
        except Exception:
            expire = 86400.0
        self.url_cache = DirectUrlCache(db, default_expire=expire)
        self.drives = {"115": self.p115, "guangya": self.guangya}

    async def stop(self) -> None:
        await self.guangya.aclose()
        try:
            self.p115.close()
        except Exception:
            pass


def build_runtime(db: Any, settings: Any, guangya_client: Any = None,
                  license_manager: Any = None) -> PlaybackRuntime:
    return PlaybackRuntime(db, settings, guangya_client=guangya_client,
                        license_manager=license_manager)
