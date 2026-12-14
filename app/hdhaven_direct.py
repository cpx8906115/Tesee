"""HDHaven 直达转存：帖子链接/文本 -> 解锁 -> 网盘转存 -> 触发归档。

流程（与订阅解锁链路共用客户端与台账）：
- 目标识别见 ``app.tesee.engine.links.parse_hdhaven_targets``；
- 有 slug 直接取资源详情；只有 TMDB id 时按网盘偏好与质量选最优资源
  （ed2k/磁力等不支持的网盘跳过）；
- 解锁门控：``hdhaven_direct_max_points``（默认 0）为单次直达自动
  解锁上限。资源积分 <= 上限直接解锁；超过则返回 ``needs_confirm``
  （带积分与余额），调用方确认后以 ``confirm=True`` 重新调用；
- 解锁写 ``tesee_unlock_log``（source=hdhaven_direct），转存走
  TransferEngine（光鸭 -> 来自：分享，115 -> sylink，沿用引擎默认
  目标目录），转存记录 detail 补记 slug 与积分消耗；
- 已有成功解锁记录的 slug 直接复用其链接，不重复解锁扣分。
"""

from __future__ import annotations

import asyncio
import logging
from dataclasses import dataclass, field
from typing import Any

from .tesee.engine.links import HDHavenTarget, canonical_hdhaven_slug
from .settings_util import get_field as _g, pick_call_args, sget_int, to_int

logger = logging.getLogger("mymedia.hdhaven_direct")

SOURCE = "hdhaven_direct"
SUPPORTED_PANS = ("guangya", "p115")
PAN_LABELS = {"guangya": "光鸭", "p115": "115", "p123": "123"}

# 网盘 -> 归档任务匹配关键词（与 tg_link_bot 一致）
_PAN_TASK_HINTS = {
    "p115": ("115open", "115"),
    "guangya": ("光鸭", "GY"),
    "p123": ("123",),
}


def _to_int(value: Any, default: int = 0) -> int:
    return to_int(value, default)


def _setting_int(settings: Any, key: str, default: int) -> int:
    return sget_int(settings, key, default, use_get_int=False)


def normalize_direct_pan(value: Any) -> str:
    pan = str(value or "").strip().lower()
    if pan in ("115", "p115"):
        return "p115"
    if pan in ("guangya", "gy"):
        return "guangya"
    if pan in ("123", "p123"):
        return "p123"
    return pan


def _resolution_rank(text: str) -> int:
    try:
        from .tesee.clients.common import resolution_rank

        return int(resolution_rank(text))
    except Exception:
        lowered = str(text or "").lower()
        for token, rank in (("2160", 4), ("4k", 4), ("1080", 3), ("720", 2), ("480", 1)):
            if token in lowered:
                return rank
        return 0


@dataclass
class DirectCandidate:
    slug: str
    title: str = ""
    pan: str = ""
    points: int = 0
    size_text: str = ""
    res: str = ""
    quality_text: str = ""
    raw: Any = None


@dataclass
class DirectResult:
    status: str  # ok / exists / needs_confirm / failed / no_resource
    message: str = ""
    title: str = ""
    pan: str = ""
    slug: str = ""
    points_cost: int = 0
    points_balance: int | None = None
    size_text: str = ""
    transfer_id: Any = None
    unlock_id: Any = None
    candidate: DirectCandidate | None = field(default=None, repr=False)

    @property
    def ok(self) -> bool:
        return self.status in ("ok", "exists")


def candidate_from_item(item: Any) -> DirectCandidate | None:
    """把 HDHaven 资源 dict / ResourceCandidate 归一为 DirectCandidate。"""
    if item is None:
        return None
    slug = str(_g(item, "slug", "resource_id", "id", default="") or "")
    if not slug:
        return None
    data = item if isinstance(item, dict) else getattr(item, "raw", None)
    if not isinstance(data, dict):
        data = {}
    title = str(_g(item, "title", "media_title", "name", default="") or "")
    pan = normalize_direct_pan(_g(item, "pan_type", "pan", default=""))
    points = _to_int(_g(item, "unlock_points", "unlockPoints", "points", default=0), 0)
    res = str(_g(item, "res", default="") or "")
    if not res:
        resolutions = data.get("video_resolution") or []
        if isinstance(resolutions, str):
            resolutions = [resolutions]
        best, best_rank = "", -1
        for entry in resolutions:
            rank = _resolution_rank(str(entry))
            if rank > best_rank:
                best, best_rank = str(entry), rank
        res = best
    size_text = str(_g(item, "size_text", default="") or "")
    if not size_text:
        size_raw = _g(item, "share_size", "size", "file_size", default="")
        size_text = str(size_raw or "")
    quality_bits: list[str] = []
    for key in ("quality", "video_quality", "source_type", "subtitle", "tags"):
        val = data.get(key)
        if isinstance(val, (list, tuple)):
            quality_bits.extend(str(v) for v in val)
        elif val:
            quality_bits.append(str(val))
    quality_text = " ".join([title, res, *quality_bits])
    return DirectCandidate(
        slug=slug, title=title, pan=pan, points=points,
        size_text=size_text, res=res, quality_text=quality_text, raw=item)


def score_candidate(cand: DirectCandidate, target: HDHavenTarget) -> float:
    score = 0.0
    if target.pan_pref and cand.pan == normalize_direct_pan(target.pan_pref):
        score += 100.0
    if cand.pan == "guangya":
        score += 10.0
    score += _resolution_rank(cand.res or cand.quality_text) * 5.0
    text = cand.quality_text.upper()
    for hint in target.quality_hints:
        if hint and hint.upper() in text:
            score += 3.0
    if "REMUX" in text:
        score += 4.0
    if "HDR" in text or "杜比视界" in cand.quality_text:
        score += 2.0
    if cand.size_text:
        score += 1.0
    score -= min(cand.points, 1000) / 1000.0  # 同分时低积分优先
    return score


def select_candidate(
    candidates: list[DirectCandidate], target: HDHavenTarget
) -> DirectCandidate | None:
    usable = [c for c in candidates if c.pan in SUPPORTED_PANS]
    if not usable:
        return None
    return max(usable, key=lambda c: score_candidate(c, target))


def slug_variants(slug: str) -> list[str]:
    """同一 slug 的等价形式（规范形优先），最多 3 个，有界核实。

    首次解析可能拿到 32 位无连字符形式，上游按此查询返回「资源
    不存在」；核实真实状态时依次试规范带连字符形与紧凑形，只有
    全部确认不存在才判定链接失效。
    """
    value = str(slug or "").strip()
    variants: list[str] = []
    for cand in (canonical_hdhaven_slug(value), value,
                 value.replace("-", "") if "-" in value else ""):
        if cand and cand not in variants:
            variants.append(cand)
    return variants[:3]


def _is_not_found(exc: Exception) -> bool:
    code = str(getattr(exc, "provider_code", "") or "")
    if code == "RESOURCE_NOT_FOUND":
        return True
    msg = str(getattr(exc, "message", "") or exc)
    return getattr(exc, "kind", "") == "invalid" and (
        "资源不存在" in msg or "已下架" in msg)


class HDHavenLinkGone(Exception):
    """全部 slug 形式经核实均不存在：链接确认失效（区别于解析失败）。"""


class HDHavenDirectService:
    """HDHaven 直达解锁转存服务（TG 机器人与网页转存页共用）。"""

    def __init__(self, db: Any, settings: Any, hdhaven_client: Any = None,
                 transfer_engine: Any = None) -> None:
        self.db = db
        self.settings = settings
        self.hdhaven = hdhaven_client
        self.transfer_engine = transfer_engine

    # -- 设置 ------------------------------------------------------------
    def max_points(self) -> int:
        return max(0, _setting_int(self.settings, "hdhaven_direct_max_points", 0))

    # -- 台账 ------------------------------------------------------------
    def _record_transfer(self, pan: str, share_url: str, status: str,
                         error: str = "", detail: str = "",
                         unlock_id: Any = None) -> Any:
        if self.db is None:
            return None
        try:
            from .tesee import models

            return models.add_transfer(
                self.db, unlock_id=unlock_id, pan=pan or "hdhaven",
                share_url=share_url, target_dir="", status=status,
                error=error, detail=detail)
        except Exception:
            logger.exception("HDHaven 直达转存记录写入失败")
            return None

    def _annotate_transfer(self, unlock_id: Any, detail: str) -> Any:
        """给引擎已写的转存记录补记 slug/积分 detail，返回记录 id。"""
        if self.db is None or unlock_id is None:
            return None
        try:
            row = self.db.query_one(
                "SELECT id, detail FROM tesee_transfers WHERE unlock_id=? "
                "ORDER BY id DESC LIMIT 1", (unlock_id,))
            if not row:
                return None
            row = dict(row) if not isinstance(row, dict) else row
            old = str(row.get("detail") or "")
            merged = f"{old}；{detail}" if old and detail not in old else (old or detail)
            from .tesee import models

            models.update_transfer(self.db, int(row["id"]), detail=merged[:500])
            return row["id"]
        except Exception:
            logger.exception("HDHaven 直达转存记录补记失败")
            return None

    def _find_ok_unlock(self, slug: str) -> dict | None:
        if self.db is None or not slug:
            return None
        try:
            from .tesee import models

            row = models.find_ok_unlock(self.db, None, slug=slug)
            if row is None:
                return None
            data = row.to_dict() if hasattr(row, "to_dict") else dict(row)
            return data if str(data.get("link") or "") else None
        except Exception:
            logger.exception("HDHaven 已解锁记录查询失败")
            return None

    def _record_unlock(self, cand: DirectCandidate, link: str,
                       points_before: Any, points_after: Any,
                       status: str = "ok", error: str = "") -> Any:
        if self.db is None:
            return None
        try:
            from .tesee import models

            return models.add_unlock_log(
                self.db, source=SOURCE, title=cand.title, slug=cand.slug,
                pan_type=cand.pan,
                points_before=points_before if isinstance(points_before, int) else None,
                points_after=points_after if isinstance(points_after, int) else None,
                link=link, size_text=cand.size_text, res=cand.res,
                status=status, error=error)
        except Exception:
            logger.exception("HDHaven 解锁记录写入失败")
            return None

    # -- 资源解析 ----------------------------------------------------------
    async def _balance(self) -> int | None:
        client = self.hdhaven
        if client is None or not callable(getattr(client, "profile", None)):
            return None
        try:
            prof = await client.profile()
            points = _g(prof, "points", "balance", default=None)
            return _to_int(points) if points is not None else None
        except Exception:
            return None

    async def resolve(self, target: HDHavenTarget) -> DirectCandidate | None:
        client = self.hdhaven
        if client is None:
            return None
        if target.slug:
            last_exc: Exception | None = None
            for variant in slug_variants(target.slug):
                try:
                    detail = await client.resource_detail(variant)
                except Exception as exc:  # noqa: BLE001
                    if _is_not_found(exc):
                        last_exc = exc
                        continue
                    raise
                data = detail.get("data") if isinstance(detail, dict) else None
                item = data if isinstance(data, dict) and data else detail
                cand = candidate_from_item(item)
                if cand is not None:
                    # 以实际查通的形式为准，保证台账/复用键一致
                    cand.slug = canonical_hdhaven_slug(cand.slug or variant)
                    return cand
                last_exc = None
            if last_exc is not None:
                raise HDHavenLinkGone(
                    "HDHaven 资源不存在或已下架（已核实）") from last_exc
            return None
        if target.tmdb_id:
            candidates = await self._search_candidates(target)
            return select_candidate(candidates, target)
        return None

    async def _search_candidates(self, target: HDHavenTarget) -> list[DirectCandidate]:
        client = self.hdhaven
        media_types = [target.media_type_hint] if target.media_type_hint else ["movie", "tv"]
        found: list[DirectCandidate] = []
        search = getattr(client, "search", None)
        if callable(search):
            for media_type in media_types:
                # 预检选签名后只搜一次，内部 TypeError 不换签名重发请求。
                query = {"tmdb_id": target.tmdb_id, "title": target.title_hint,
                         "media_type": media_type}
                picked = pick_call_args(search, [
                    ((query,), {"media_type": media_type,
                                "include_unlocked": True}),
                    ((query,), {"media_type": media_type}),
                ])
                if picked is None:
                    raise TypeError("HDHaven search 签名不兼容")
                items = await search(*picked[0], **picked[1])
                for item in items or []:
                    cand = candidate_from_item(item)
                    if cand is not None:
                        found.append(cand)
                if found:
                    break
            return found
        for media_type in media_types:
            data = await client.resources(
                tmdb_id=target.tmdb_id, media_type=media_type)
            items = (data.get("items") or []) if isinstance(data, dict) else []
            for item in items:
                cand = candidate_from_item(item)
                if cand is not None:
                    found.append(cand)
            if found:
                break
        return found

    # -- 主流程 ------------------------------------------------------------
    async def execute(self, target: HDHavenTarget, *, confirm: bool = False,
                      source: str = SOURCE, notify: bool = True) -> DirectResult:
        title_hint = target.title_hint or ""
        if self.hdhaven is None:
            msg = "HDHaven 未配置，请先在设置页绑定 HDHaven"
            self._record_transfer(target.pan_pref or "hdhaven", target.raw[:300],
                                  "failed", msg, f"hdhaven slug={target.slug} tmdb={target.tmdb_id}")
            return DirectResult("failed", msg, title=title_hint, slug=target.slug)
        if self.transfer_engine is None:
            msg = "转存引擎未就绪"
            return DirectResult("failed", msg, title=title_hint, slug=target.slug)
        try:
            cand = await self.resolve(target)
        except HDHavenLinkGone:
            msg = "HDHaven 链接已失效：资源不存在或已下架（已核实）"
            self._record_transfer(target.pan_pref or "hdhaven", target.raw[:300],
                                  "failed", msg, f"hdhaven slug={target.slug} tmdb={target.tmdb_id}")
            return DirectResult("invalid_link", msg, title=title_hint, slug=target.slug)
        except Exception as exc:  # noqa: BLE001
            msg = f"HDHaven 链接解析失败（未确认失效，可稍后重发）：{str(getattr(exc, 'message', '') or exc)[:200]}"
            self._record_transfer(target.pan_pref or "hdhaven", target.raw[:300],
                                  "failed", msg, f"hdhaven slug={target.slug} tmdb={target.tmdb_id}")
            return DirectResult("failed", msg, title=title_hint, slug=target.slug)
        if cand is None:
            msg = "HDHaven 上没有可转存的资源（仅电驴/磁力或无此资源）"
            self._record_transfer(
                normalize_direct_pan(target.pan_pref) or "hdhaven",
                target.raw[:300], "failed", msg,
                f"hdhaven slug={target.slug} tmdb={target.tmdb_id} 无可用资源")
            return DirectResult("no_resource", msg, title=title_hint, slug=target.slug)
        if cand.pan not in SUPPORTED_PANS:
            msg = f"该资源为 {cand.pan or '未知'} 网盘，暂不支持直达转存"
            self._record_transfer(cand.pan or "hdhaven", target.raw[:300],
                                  "failed", msg, f"hdhaven slug={cand.slug} pan={cand.pan}")
            return DirectResult("no_resource", msg, title=cand.title or title_hint,
                                pan=cand.pan, slug=cand.slug, candidate=cand)

        # 已解锁过：复用链接，不重复扣分
        existing = self._find_ok_unlock(cand.slug)
        link = ""
        unlock_id: Any = None
        points_cost = 0
        points_balance: int | None = None
        if existing is not None:
            link = str(existing.get("link") or "")
            unlock_id = existing.get("id")
        else:
            cap = self.max_points()
            if cand.points > cap and not confirm:
                points_balance = await self._balance()
                msg = (f"解锁需 {cand.points} 积分"
                       + (f"（余额 {points_balance}）" if points_balance is not None else ""))
                self._record_transfer(
                    cand.pan, target.raw[:300], "pending", "",
                    f"hdhaven slug={cand.slug} 待确认解锁 {cand.points} 积分")
                return DirectResult(
                    "needs_confirm", msg, title=cand.title or title_hint,
                    pan=cand.pan, slug=cand.slug, points_cost=cand.points,
                    points_balance=points_balance, size_text=cand.size_text,
                    candidate=cand)
            try:
                unlocked = await self.hdhaven.unlock(
                    _unlock_candidate(cand), max_points=max(cand.points, cap))
            except Exception as exc:  # noqa: BLE001
                msg = f"HDHaven 解锁失败：{str(getattr(exc, 'message', '') or exc)[:200]}"
                self._record_unlock(cand, "", None, None, status="failed", error=msg)
                self._record_transfer(cand.pan, target.raw[:300], "failed", msg,
                                      f"hdhaven slug={cand.slug} 解锁失败")
                return DirectResult("failed", msg, title=cand.title or title_hint,
                                    pan=cand.pan, slug=cand.slug, candidate=cand)
            link = str(_g(unlocked, "link", "url", "share_url", default="") or "")
            before = _g(unlocked, "points_before", default=None)
            after = _g(unlocked, "points_after", default=None)
            if isinstance(before, int) and isinstance(after, int):
                points_cost = max(0, before - after)
                points_balance = after
            else:
                points_cost = 0 if str(_g(unlocked, "status", default="") or "") == "already_owned" else cand.points
            unlock_id = self._record_unlock(cand, link, before, after)
            if not link:
                msg = "HDHaven 解锁未返回链接"
                self._record_transfer(cand.pan, target.raw[:300], "failed", msg,
                                      f"hdhaven slug={cand.slug} 解锁无链接", unlock_id)
                return DirectResult("failed", msg, title=cand.title or title_hint,
                                    pan=cand.pan, slug=cand.slug, candidate=cand)

        detail = f"hdhaven slug={cand.slug} 积分消耗 {points_cost}"
        try:
            result = await self.transfer_engine.transfer_link(
                link, target_pan=cand.pan, source=source,
                unlock_id=unlock_id, notify=notify)
        except Exception as exc:  # noqa: BLE001
            msg = f"转存失败：{str(getattr(exc, 'message', '') or exc)[:200]}"
            self._record_transfer(cand.pan, link, "failed", msg, detail, unlock_id)
            return DirectResult("failed", msg, title=cand.title or title_hint,
                                pan=cand.pan, slug=cand.slug,
                                points_cost=points_cost, candidate=cand)
        transfer_id = self._annotate_transfer(unlock_id, detail)
        ok = bool(_g(result, "ok", "success", default=False))
        status = str(_g(result, "status", default="") or "")
        message = str(_g(result, "detail", "message", "error", default="") or "")
        if transfer_id is None:
            # 引擎未落台账时由直达服务补写，保证全程有记录
            row_status = status if status in (
                "ok", "exists", "failed", "needs_login", "needs_manual",
                "invalid_link") else ("ok" if ok else "failed")
            transfer_id = self._record_transfer(
                cand.pan, link, row_status,
                "" if ok else message, detail, unlock_id)
        if status == "exists":
            return DirectResult("exists", message or "已转存过",
                                title=cand.title or title_hint, pan=cand.pan,
                                slug=cand.slug, points_cost=points_cost,
                                points_balance=points_balance,
                                size_text=cand.size_text,
                                transfer_id=transfer_id, unlock_id=unlock_id,
                                candidate=cand)
        if ok:
            return DirectResult("ok", message or "转存成功",
                                title=cand.title or title_hint, pan=cand.pan,
                                slug=cand.slug, points_cost=points_cost,
                                points_balance=points_balance,
                                size_text=cand.size_text,
                                transfer_id=transfer_id, unlock_id=unlock_id,
                                candidate=cand)
        return DirectResult("failed", message or "转存失败",
                            title=cand.title or title_hint, pan=cand.pan,
                            slug=cand.slug, points_cost=points_cost,
                            size_text=cand.size_text,
                            transfer_id=transfer_id, unlock_id=unlock_id,
                            candidate=cand)


def _unlock_candidate(cand: DirectCandidate) -> Any:
    """HDHavenClient.unlock 需要带 slug/points/pan_type 的候选对象。"""
    raw = cand.raw
    if raw is not None and hasattr(raw, "slug"):
        return raw
    from types import SimpleNamespace

    return SimpleNamespace(
        slug=cand.slug, resource_id=cand.slug, points=cand.points,
        pan_type=cand.pan, title=cand.title)


async def trigger_archive_for_pan(db: Any, coordinator: Any, pan: str,
                                  settle_sec: float = 1.0,
                                  source: str = "hdhaven_direct") -> str:
    """转存成功后触发对应归档任务，返回给用户看的归档说明。"""
    pan = normalize_direct_pan(pan)
    hints = _PAN_TASK_HINTS.get(pan, ())
    task = None
    try:
        for entry in db.list_tasks():
            haystack = f"{entry.get('name') or ''} {entry.get('watch_dir') or ''}"
            if any(hint in haystack for hint in hints):
                task = entry
                break
    except Exception:
        task = None
    if task is None or coordinator is None:
        return "未找到对应归档任务，文件已转存待手动归档。"
    try:
        outcome = await coordinator.trigger(int(task.get("id") or 0), source=source, wait=True)
        results = list(outcome.get("results") or [])
        if not results and settle_sec > 0:
            await asyncio.sleep(settle_sec)
            outcome = await coordinator.trigger(int(task.get("id") or 0), source=source, wait=True)
            results = list(outcome.get("results") or [])
    except Exception as exc:  # noqa: BLE001
        logger.exception("HDHaven 直达触发归档失败")
        return f"归档触发失败：{exc}"
    if not results:
        return "已转存，归档将在下一轮轮询处理（文件稳定性确认中）。"
    lines: list[str] = []
    for result in results:
        status = str(result.get("status") or "")
        name = str(result.get("file_name") or "")
        if status == "success":
            lines.append(f"已归档：{name} → {result.get('target_path') or ''}")
        elif status == "dry_run":
            lines.append(f"预演模式仅计划：{name} → {result.get('target_path') or ''}")
        elif status == "skipped_conflict":
            lines.append(f"已存在同名文件跳过：{name}")
        elif status == "unmatched":
            lines.append(f"未匹配到 TMDB，留在待归档目录：{name}")
        else:
            lines.append(f"归档失败：{name}（{result.get('error') or '未知原因'}）")
    return "\n".join(lines)
