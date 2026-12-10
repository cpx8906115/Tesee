"""播放反代运行时：装配网盘驱动/直链缓存/播放解析/反代监听管理。

与 Tesee 主应用的衔接：
- 复用主应用的 Database（redia_* 表）与 SettingsStore（同一 settings 表）；
- 115 直链读 ``p115_cookie``，与秒传/转存同一会话；
- 光鸭优先复用 Tesee 运行时的 GuangyaClient 实例（同一令牌、同一刷新锁），
  无 Tesee 运行时时自建客户端（仍读同一令牌键）；
- 全新安装（redia_servers 为空）种入默认 Emby 条目：
  后端 http://172.17.0.1:8096、监听 8131、115/光鸭两条默认映射。
"""

from __future__ import annotations

import logging
from datetime import datetime, time, timezone
from typing import Any

from ..notify import tg_send
from .cache import DirectUrlCache
from .drives.guangya_drive import GuangyaDrive
from .drives.p115_drive import P115Drive
from .playback import PlaybackResolver
from .proxy import ProxyContext, ProxyManager
from .strm import default_mappings

logger = logging.getLogger("mymedia.redia.runtime")

DEFAULT_BACKEND_URL = "http://172.17.0.1:8096"
DEFAULT_LISTEN_PORT = 8131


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
        counts = db.redia_play_counts(today_start_utc_iso())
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


def seed_default_server(db: Any) -> None:
    """redia_servers 为空时种入默认 Emby 条目（全新安装）。"""
    if db.list_redia_servers():
        return
    db.create_redia_server({
        "name": "Emby",
        "kind": "emby",
        "backend_url": DEFAULT_BACKEND_URL,
        "listen_port": DEFAULT_LISTEN_PORT,
        "emby_api_key": "",
        "mappings_json": default_mappings(),
        "direct_enabled": 1,
        "fallback_proxy": 1,
        "enabled": 1,
    })
    logger.info("已创建默认 Emby 播放条目（%s -> %s）", DEFAULT_BACKEND_URL, DEFAULT_LISTEN_PORT)


class RediaRuntime:
    """播放子系统运行时句柄（挂在 ``app.state.redia``）。"""

    def __init__(self, db: Any, settings: Any, guangya_client: Any = None,
                 license_manager: Any = None) -> None:
        self.db = db
        self.settings = settings
        self.license_manager = license_manager
        seed_default_server(db)
        self.p115 = P115Drive(settings)
        self.guangya = GuangyaDrive(settings, client=guangya_client)
        try:
            expire = float(settings.get_int("url_cache_expire", 1800) or 1800)
        except Exception:
            expire = 1800.0
        self.url_cache = DirectUrlCache(db, default_expire=expire)
        self.resolver = PlaybackResolver(
            settings, self.url_cache,
            drives={"115": self.p115, "guangya": self.guangya})

        async def _tg_notify(text: str) -> bool:
            return await tg_send(
                settings.get_secret("tg_bot_token", ""),
                settings.get("tg_chat_id", ""), text)

        self.ctx = ProxyContext(
            db=db, settings=settings, resolver=self.resolver, tg_notify=_tg_notify,
            license_manager=license_manager)
        self.manager = ProxyManager(self.ctx)

    async def start(self) -> None:
        await self.manager.start_all()

    async def stop(self) -> None:
        await self.manager.stop_all()
        await self.guangya.aclose()
        try:
            self.p115.close()
        except Exception:
            pass

    def listener_statuses(self) -> list[dict[str, Any]]:
        """各条目监听状态（状态接口/播放页共用）。"""
        out: list[dict[str, Any]] = []
        for server in self.db.list_redia_servers():
            sid = int(server.get("id") or 0)
            enabled = bool(server.get("enabled"))
            status = self.manager.status.get(sid, "已停用" if not enabled else "未启动")
            listening = status.startswith("监听")
            out.append({
                "id": sid,
                "name": str(server.get("name") or ""),
                "kind": str(server.get("kind") or ""),
                "backend_url": str(server.get("backend_url") or ""),
                "listen_port": int(server.get("listen_port") or 0),
                "enabled": enabled,
                "listening": listening,
                "status": status,
            })
        return out


def build_runtime(db: Any, settings: Any, guangya_client: Any = None,
                  license_manager: Any = None) -> RediaRuntime:
    return RediaRuntime(db, settings, guangya_client=guangya_client,
                        license_manager=license_manager)
