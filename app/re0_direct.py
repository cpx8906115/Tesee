"""影巢 RE0 直达转存：资源链接/媒体页/TMDB -> 解锁 -> 网盘转存 -> 触发归档。

与 HDHaven 直达同构：复用 DirectCandidate/DirectResult/评分与归档触发，
解锁门控为 ``re0_direct_max_points``（默认 0，仅免费自动解锁；超过上限
返回 needs_confirm，确认后以 confirm=True 重新调用）。
"""

from __future__ import annotations

import logging
from typing import Any

from .hdhaven_direct import (
    DirectCandidate,
    DirectResult,
    _g,
    _setting_int,
    _to_int,
    _unlock_candidate,
    candidate_from_item,
    normalize_direct_pan,
    score_candidate,
)
from .tesee.engine.links import Re0Target

logger = logging.getLogger("mymedia.re0_direct")

SOURCE = "re0_direct"
SUPPORTED_PANS = ("guangya", "p115", "p123")


def select_re0_candidate(
    candidates: list[DirectCandidate], target: Re0Target
) -> DirectCandidate | None:
    if not candidates:
        return None
    pref = normalize_direct_pan(target.pan_pref)
    if pref and pref not in SUPPORTED_PANS:
        same = [c for c in candidates if c.pan == pref]
        if same:
            return max(same, key=lambda c: score_candidate(c, target))  # type: ignore[arg-type]
    usable = [c for c in candidates if c.pan in SUPPORTED_PANS]
    if not usable:
        return None
    return max(usable, key=lambda c: score_candidate(c, target))  # type: ignore[arg-type]


class Re0DirectService:
    """影巢直达解锁转存服务（TG 机器人与网页转存页共用）。"""

    def __init__(self, db: Any, settings: Any, re0_client: Any = None,
                 transfer_engine: Any = None) -> None:
        self.db = db
        self.settings = settings
        self.re0 = re0_client
        self.transfer_engine = transfer_engine

    def max_points(self) -> int:
        return max(0, _setting_int(self.settings, "re0_direct_max_points", 0))

    def _record_transfer(self, pan: str, share_url: str, status: str,
                         error: str = "", detail: str = "",
                         unlock_id: Any = None) -> Any:
        if self.db is None:
            return None
        try:
            from .tesee import models

            return models.add_transfer(
                self.db, unlock_id=unlock_id, pan=pan or "re0",
                share_url=share_url, target_dir="", status=status,
                error=error, detail=detail)
        except Exception:
            logger.exception("影巢直达转存记录写入失败")
            return None

    def _annotate_transfer(self, unlock_id: Any, detail: str) -> Any:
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
            logger.exception("影巢直达转存记录补记失败")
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
            if str(data.get("source") or "") not in (SOURCE, "re0", ""):
                return None
            return data if str(data.get("link") or "") else None
        except Exception:
            logger.exception("影巢已解锁记录查询失败")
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
            logger.exception("影巢解锁记录写入失败")
            return None

    async def _balance(self) -> int | None:
        client = self.re0
        if client is None or not callable(getattr(client, "profile", None)):
            return None
        try:
            prof = await client.profile()
            points = _g(prof, "points", "balance", default=None)
            return _to_int(points) if points is not None else None
        except Exception:
            return None

    async def _candidates_from_items(self, items: Any) -> list[DirectCandidate]:
        found: list[DirectCandidate] = []
        for item in items or []:
            cand = candidate_from_item(item)
            if cand is not None:
                found.append(cand)
        return found

    async def resolve(self, target: Re0Target) -> DirectCandidate | None:
        client = self.re0
        if client is None:
            return None
        if target.slug:
            try:
                detail = await client.resource_detail(target.slug)
            except Exception:
                detail = None
            if isinstance(detail, dict) and detail:
                data = detail.get("data") if isinstance(detail.get("data"), dict) else detail
                cand = candidate_from_item(data)
                if cand is not None:
                    if not cand.slug:
                        cand.slug = target.slug
                    return cand
                extract = getattr(client, "_extract_items", None)
                if callable(extract):
                    candidates = await self._candidates_from_items(extract(data))
                    selected = select_re0_candidate(candidates, target)
                    if selected is not None:
                        return selected
            media_resources = getattr(client, "media_resources", None)
            if callable(media_resources):
                items = await media_resources(
                    target.slug, target.media_type_hint, include_unlocked=True)
                return select_re0_candidate(await self._candidates_from_items(items), target)
            return None
        if target.media_slug:
            media_resources = getattr(client, "media_resources", None)
            if callable(media_resources):
                items = await media_resources(
                    target.media_slug, target.media_type_hint, include_unlocked=True)
                return select_re0_candidate(await self._candidates_from_items(items), target)
            return None
        if target.tmdb_id:
            media_types = [target.media_type_hint] if target.media_type_hint else ["movie", "tv"]
            search_candidates = getattr(client, "search_candidates", None)
            for media_type in media_types:
                if callable(search_candidates):
                    items = await search_candidates(
                        tmdb_id=target.tmdb_id, media_type=media_type,
                        title=target.title_hint, include_unlocked=True)
                else:
                    items = await client.search(
                        {"tmdb_id": target.tmdb_id, "title": target.title_hint,
                         "media_type": media_type},
                        media_type=media_type, include_unlocked=True)
                candidates = await self._candidates_from_items(items)
                selected = select_re0_candidate(candidates, target)
                if selected is not None:
                    return selected
        return None

    async def execute(self, target: Re0Target, *, confirm: bool = False,
                      source: str = SOURCE, notify: bool = True) -> DirectResult:
        title_hint = target.title_hint or ""
        if self.re0 is None:
            msg = "影巢未配置，请先在追更设置中绑定影巢"
            self._record_transfer(target.pan_pref or "re0", target.raw[:300],
                                  "failed", msg, f"re0 slug={target.slug} tmdb={target.tmdb_id}")
            return DirectResult("failed", msg, title=title_hint, slug=target.slug)
        if self.transfer_engine is None:
            return DirectResult("failed", "转存引擎未就绪", title=title_hint, slug=target.slug)
        try:
            cand = await self.resolve(target)
        except Exception as exc:  # noqa: BLE001
            msg = f"影巢资源查询失败：{str(getattr(exc, 'message', '') or exc)[:200]}"
            self._record_transfer(target.pan_pref or "re0", target.raw[:300],
                                  "failed", msg, f"re0 slug={target.slug} tmdb={target.tmdb_id}")
            return DirectResult("failed", msg, title=title_hint, slug=target.slug)
        if cand is None:
            msg = "影巢上没有可转存的资源（仅夸克/迅雷/百度/电驴或无此资源）"
            self._record_transfer(
                normalize_direct_pan(target.pan_pref) or "re0",
                target.raw[:300], "failed", msg,
                f"re0 slug={target.slug} media={target.media_slug} tmdb={target.tmdb_id} 无可用资源")
            return DirectResult("no_resource", msg, title=title_hint, slug=target.slug)
        if cand.pan not in SUPPORTED_PANS:
            msg = f"该资源为 {cand.pan or '未知'} 网盘，暂不支持直达转存"
            self._record_transfer(cand.pan or "re0", target.raw[:300],
                                  "failed", msg, f"re0 slug={cand.slug} pan={cand.pan}")
            return DirectResult("no_resource", msg, title=cand.title or title_hint,
                                pan=cand.pan, slug=cand.slug, candidate=cand)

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
                    f"re0 slug={cand.slug} 待确认解锁 {cand.points} 积分")
                return DirectResult(
                    "needs_confirm", msg, title=cand.title or title_hint,
                    pan=cand.pan, slug=cand.slug, points_cost=cand.points,
                    points_balance=points_balance, size_text=cand.size_text,
                    candidate=cand)
            try:
                unlocked = await self.re0.unlock(
                    _unlock_candidate(cand), max_points=max(cand.points, cap))
            except Exception as exc:  # noqa: BLE001
                msg = f"影巢解锁失败：{str(getattr(exc, 'message', '') or exc)[:200]}"
                self._record_unlock(cand, "", None, None, status="failed", error=msg)
                self._record_transfer(cand.pan, target.raw[:300], "failed", msg,
                                      f"re0 slug={cand.slug} 解锁失败")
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
                msg = "影巢解锁未返回链接"
                self._record_transfer(cand.pan, target.raw[:300], "failed", msg,
                                      f"re0 slug={cand.slug} 解锁无链接", unlock_id)
                return DirectResult("failed", msg, title=cand.title or title_hint,
                                    pan=cand.pan, slug=cand.slug, candidate=cand)

        detail = f"re0 slug={cand.slug} 积分消耗 {points_cost}"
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
