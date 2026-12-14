"""追更引擎共享小工具（原 subs/transfer/tracking/checkin/tg 各一份）。"""

from __future__ import annotations

from datetime import datetime, timezone
from typing import Any

from ...settings_util import get_field as _g
from .links import parse_share_links


def load_models():
    try:
        from .. import models  # type: ignore

        return models
    except Exception:
        return None


def ts_epoch(ts: Any) -> float:
    if isinstance(ts, (int, float)):
        return float(ts)
    if isinstance(ts, str):
        s = ts.strip()
        if not s:
            return 0.0
        try:
            return float(s)
        except ValueError:
            pass
        try:
            return datetime.fromisoformat(s.replace("Z", "+00:00")).timestamp()
        except ValueError:
            pass
        for fmt in ("%Y-%m-%d %H:%M:%S", "%Y-%m-%dT%H:%M:%S", "%Y-%m-%d"):
            try:
                return datetime.strptime(s[:19], fmt).timestamp()
            except ValueError:
                continue
    return 0.0


def today_start_epoch() -> float:
    # 全库时间格式为 UTC ISO（db.now_iso），「今日」按 UTC 日界对齐
    return datetime.now(timezone.utc).replace(
        hour=0, minute=0, second=0, microsecond=0).timestamp()


def link_url(link: Any) -> str:
    if isinstance(link, str):
        return link
    return str(_g(link, "url", "href", "link", "share_url", "raw", default="") or "")


def parse_links(text: str, hrefs: list[str] | None = None) -> list:
    # 纯解析无副作用，TypeError 回退保留。
    try:
        return list(parse_share_links(text, hrefs or []) or [])
    except TypeError:
        try:
            return list(parse_share_links(text) or [])
        except Exception:
            return []
    except Exception:
        return []


def res_rank(res: Any) -> int:
    """分辨率等级：480p=1, 720p=2, 1080p=3, 2160p/4K=4，未知=0。"""
    s = str(res or "").lower()
    if not s:
        return 0
    if "2160" in s or "4k" in s or "uhd" in s:
        return 4
    if "1080" in s:
        return 3
    if "720" in s:
        return 2
    if "480" in s or "360" in s:
        return 1
    return 0
