"""订阅创建服务：发现/缺集/助手共用的一键建订阅入口。

复用现有订阅创建服务 ``app.tesee.models.create_sub``（与追更页新建订阅
同一入口，含相同的字段口径）；去重口径与追更页一致：同 tmdb_id +
media_type 已有订阅时返回已有 id 而不重复创建。带已入库集数时用一条
UPDATE 补写集数跟踪列（owned_eps_* / missing_eps_json / total_eps /
season / emby_item_id，均为 tesee_subs 现有列，不改 tesee 核心逻辑）。
"""

from __future__ import annotations

import json
from typing import Any

from ..tesee import models as tesee_models


def find_sub_by_tmdb(db: Any, tmdb_id: str, media_type: str) -> Any | None:
    tmdb_id = str(tmdb_id or "").strip()
    if not tmdb_id:
        return None
    for sub in tesee_models.list_subs(db):
        if str(sub.tmdb_id) == tmdb_id and sub.media_type == media_type:
            return sub
    return None


def subscribed_tmdb_keys(db: Any) -> dict[tuple[str, str], int]:
    """(media_type, tmdb_id) -> sub_id，供榜单「已订阅」标注。"""
    out: dict[tuple[str, str], int] = {}
    for sub in tesee_models.list_subs(db):
        if sub.tmdb_id:
            out[(sub.media_type, str(sub.tmdb_id))] = sub.id
    return out


def create_subscription(
    db: Any,
    *,
    title: str,
    media_type: str = "tv",
    tmdb_id: str = "",
    year: str = "",
    poster_path: str = "",
    pan_pref: str = "guangya",
    owned_eps: list[int] | None = None,
    missing_eps: list[int] | None = None,
    total_eps: int = 0,
    season: int = 1,
    emby_item_id: str = "",
) -> tuple[int, bool]:
    """建订阅，返回 (sub_id, 是否新建)。已有同 TMDB 订阅时返回 (已有 id, False)。"""
    title = str(title or "").strip()
    if not title:
        raise ValueError("标题不能为空")
    media_type = media_type if media_type in ("movie", "tv") else "tv"
    tmdb_id = str(tmdb_id or "").strip()
    existing = find_sub_by_tmdb(db, tmdb_id, media_type)
    if existing is not None:
        sub_id, created = existing.id, False
    else:
        sub_id = tesee_models.create_sub(
            db,
            title=title,
            media_type=media_type,
            tmdb_id=tmdb_id,
            year=str(year or "").strip()[:4],
            poster_path=str(poster_path or "").strip(),
            enabled=True,
            pan_pref=pan_pref or "guangya",
        )
        created = True
    if owned_eps is not None or missing_eps is not None or total_eps or emby_item_id:
        owned = sorted({int(e) for e in (owned_eps or []) if int(e) > 0})
        missing = sorted({int(e) for e in (missing_eps or []) if int(e) > 0})
        db.execute(
            "UPDATE tesee_subs SET owned_eps_count=?, owned_eps_json=?, "
            "missing_eps_json=?, total_eps=?, season=?, emby_item_id=? WHERE id=?",
            (
                len(owned),
                json.dumps(owned),
                json.dumps(missing),
                int(total_eps or 0),
                int(season or 1),
                str(emby_item_id or ""),
                int(sub_id),
            ),
        )
    return int(sub_id), created
