"""每日追更简报：统计组装（纯函数可单测）+ TG 文本生成。

统计口径（按 UTC 日期，与全库时间格式一致）：
- 今日新候选：tesee_candidates.first_seen 在今日的条数，及其中待处理条数；
- 已解锁：今日成功解锁条数与花费积分（points_before-points_after 求和）；
- 已转存：今日转存成功条数，及补齐集数（成功转存对应集数去重计数）；
- 缺集变化：今日补齐集数 + 当前各订阅缺集总览（缺集数与涉及订阅）；
- 积分余额：调用方传入（HDHaven profile），缺失时回落最近签到总积分。
"""

from __future__ import annotations

from datetime import datetime, timezone
from typing import Any

from .tracking import owned_from_episode_texts, pairs_from_json


def _today() -> str:
    return datetime.now(timezone.utc).date().isoformat()


def _count(db: Any, sql: str, params: tuple = ()) -> int:
    try:
        row = db.query_one(sql, params)
    except Exception:
        return 0
    if not row:
        return 0
    try:
        return int(row["c"])
    except (TypeError, ValueError, KeyError):
        return 0


def collect_briefing_stats(
    db: Any, day: str | None = None, points: int | None = None
) -> dict[str, Any]:
    """从 DB 汇总某日简报统计（points 未传时回落最近签到总积分）。"""
    day = day or _today()
    stats: dict[str, Any] = {
        "day": day,
        "new_candidates": 0,
        "pending_candidates": 0,
        "unlocked": 0,
        "points_spent": 0,
        "transferred": 0,
        "eps_filled": 0,
        "missing_total": 0,
        "missing_subs": [],
        "completed_subs": [],
        "points": points,
    }
    if db is None:
        return stats
    stats["new_candidates"] = _count(
        db, "SELECT COUNT(*) AS c FROM tesee_candidates WHERE substr(first_seen,1,10)=?", (day,)
    )
    stats["pending_candidates"] = _count(
        db, "SELECT COUNT(*) AS c FROM tesee_candidates WHERE status='pending'"
    )
    stats["unlocked"] = _count(
        db,
        "SELECT COUNT(*) AS c FROM tesee_unlock_log WHERE status='ok' AND substr(ts,1,10)=?",
        (day,),
    )
    try:
        rows = db.query_all(
            "SELECT points_before, points_after FROM tesee_unlock_log "
            "WHERE status='ok' AND substr(ts,1,10)=? "
            "AND points_before IS NOT NULL AND points_after IS NOT NULL",
            (day,),
        ) or []
        spent = 0
        for row in rows:
            try:
                spent += max(0, int(row["points_before"]) - int(row["points_after"]))
            except (TypeError, ValueError, KeyError):
                continue
        stats["points_spent"] = spent
    except Exception:
        pass
    stats["transferred"] = _count(
        db,
        "SELECT COUNT(*) AS c FROM tesee_transfers WHERE status IN ('ok','exists') "
        "AND substr(ts,1,10)=?",
        (day,),
    )
    # 今日补齐集数：今日成功转存对应解锁的集数去重
    try:
        rows = db.query_all(
            "SELECT u.episode_range AS episode_range, u.sub_id AS sub_id "
            "FROM tesee_transfers t JOIN tesee_unlock_log u ON u.id=t.unlock_id "
            "WHERE t.status IN ('ok','exists') AND substr(t.ts,1,10)=?",
            (day,),
        ) or []
        filled: set[tuple[Any, Any]] = set()
        for row in rows:
            for pair in owned_from_episode_texts([row.get("episode_range") or ""]):
                filled.add((row.get("sub_id"), pair))
        stats["eps_filled"] = len(filled)
    except Exception:
        pass
    # 当前缺集总览与今日完成
    try:
        subs = db.query_all(
            "SELECT id, title, missing_eps_json, completed, completed_at, state "
            "FROM tesee_subs ORDER BY id"
        ) or []
        for sub in subs:
            missing = pairs_from_json(sub.get("missing_eps_json") or "[]")
            if missing:
                stats["missing_total"] += len(missing)
                stats["missing_subs"].append(
                    {"title": str(sub.get("title") or ""), "missing": len(missing)}
                )
            completed_at = str(sub.get("completed_at") or "")
            if completed_at[:10] == day and int(sub.get("completed") or 0):
                stats["completed_subs"].append(str(sub.get("title") or ""))
    except Exception:
        pass
    if stats["points"] is None:
        try:
            row = db.query_one(
                "SELECT total FROM tesee_checkin_log WHERE site='hdhaven' AND ok=1 "
                "ORDER BY id DESC LIMIT 1"
            )
            if row is not None:
                stats["points"] = int(row["total"])
        except Exception:
            pass
    return stats


def build_daily_briefing(stats: dict[str, Any]) -> str:
    """把统计组装成 TG 简报文本（纯函数）。"""
    day = str(stats.get("day") or _today())
    lines = [f"📋 Tesee 追更简报（{day}）"]
    lines.append(
        f"新候选 {int(stats.get('new_candidates') or 0)} 条"
        f"（待处理 {int(stats.get('pending_candidates') or 0)} 条）"
    )
    unlocked = int(stats.get("unlocked") or 0)
    spent = int(stats.get("points_spent") or 0)
    lines.append(f"已解锁 {unlocked} 条" + (f"，花费 {spent} 积分" if spent else ""))
    lines.append(
        f"已转存 {int(stats.get('transferred') or 0)} 条"
        f"，补齐 {int(stats.get('eps_filled') or 0)} 集"
    )
    missing_total = int(stats.get("missing_total") or 0)
    missing_subs = stats.get("missing_subs") or []
    if missing_total:
        detail = "、".join(
            f"《{m.get('title')}》缺 {m.get('missing')} 集" for m in missing_subs[:5]
        )
        lines.append(f"缺集：共 {missing_total} 集（{detail}）")
    else:
        lines.append("缺集：无，已追平")
    completed = stats.get("completed_subs") or []
    if completed:
        lines.append("今日完成：" + "、".join(f"《{t}》" for t in completed[:5]))
    points = stats.get("points")
    lines.append(f"积分余额：{points}" if points is not None else "积分余额：—")
    return "\n".join(lines)
