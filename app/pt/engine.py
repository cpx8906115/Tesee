"""PT 订阅引擎：轮询站点搜索 → 匹配缺集 → 下载种子推送 qB。

与网盘订阅（app/tesee/engine/subs.py）分工：网盘订阅走转存，PT 订阅走
种子下载；两者共用集数解析（engine/episodes.py）、标题匹配（subs.titles_match）
与「TMDB 总集数判定完成」口径。下载完成后的归档走现有 qB 完成监控
（app/mp/downloads.run_archive_monitor，分类 tesee）。

防重复三层：pt_downloads 唯一键（站点+种子 id）、已推送集数覆盖、
媒体库已入库集数（ms_items 按 tmdb_id 查）。免费种子加分优先（可关），
做种数下限可配（全局 pt_min_seeders，订阅可覆盖）。
"""

from __future__ import annotations

import asyncio
import json
import logging
from datetime import datetime
from typing import Any

from ..mp.common import sget, sget_bool, sget_int, tg_notify
from ..mp.qbittorrent import TESEE_CATEGORY, QBittorrentClient
from ..tesee.engine.episodes import parse_episode_range, parse_season
from ..tesee.engine.subs import titles_match
from . import models
from .nexus import NexusPHPClient, PTError

log = logging.getLogger("mymedia.pt.engine")


def owned_episodes(db: Any, sub: dict) -> set[int]:
    """媒体库已入库集数（ms_items 按 tmdb_id + 季查；电影返回 {0} 表示已入库）。"""
    tmdb_id = str(sub.get("tmdb_id") or "").strip()
    if not tmdb_id:
        return set()
    try:
        if sub.get("media_type") == "movie":
            row = db.query_one(
                "SELECT id FROM ms_items WHERE type='movie' AND tmdb_id=? LIMIT 1",
                (int(tmdb_id),))
            return {0} if row else set()
        rows = db.query_all(
            "SELECT e.episode_no AS ep FROM ms_items e "
            "JOIN ms_items s ON e.parent_id=s.id "
            "JOIN ms_items sr ON s.parent_id=sr.id "
            "WHERE sr.type='series' AND sr.tmdb_id=? AND e.type='episode' "
            "AND s.season_no=? AND e.episode_no IS NOT NULL",
            (int(tmdb_id), int(sub.get("season") or 1)),
        )
        return {int(r["ep"]) for r in rows if r.get("ep") is not None}
    except Exception:
        log.exception("PT 已入库集数查询失败 sub=%s", sub.get("id"))
        return set()


def candidate_episodes(title: str, total_eps: int = 0) -> tuple[set[int], bool]:
    """种子标题 → (集数集合, 是否全集包)。全集包无明确集数时按 1..total 展开。"""
    rng = parse_episode_range(title)
    eps = set(rng.episodes or set())
    if rng.complete and not eps and total_eps > 0:
        eps = set(range(1, total_eps + 1))
    return eps, bool(rng.complete)


def score_candidate(
    torrent: dict,
    *,
    new_eps: set[int],
    target_res: str = "",
    free_first: bool = True,
    site_priority: int = 100,
) -> float:
    """候选评分：覆盖新集数为主，免费/分辨率/做种/站点优先级为辅。"""
    score = len(new_eps) * 10.0
    if free_first and torrent.get("free"):
        score += 25.0
    score += min(int(torrent.get("seeders") or 0), 50) * 0.2
    title_low = str(torrent.get("title") or "").lower()
    res = str(target_res or "").lower().strip()
    if res and res in title_low:
        score += 15.0
    elif "2160p" in title_low or "4k" in title_low:
        score += 5.0
    score += max(0, 100 - int(site_priority or 100)) * 0.05
    return score


def sort_search_results(results: list[dict]) -> list[dict]:
    """手动搜索排序：免费优先，其次做种数（渐进返回时每批到达后重排）。"""
    return sorted(results, key=lambda t: (not t.get("free"),
                                          -int(t.get("seeders") or 0)))


async def iter_completed_site_searches(sites, search_one):
    """多站并行搜索，逐站完成即产出 (site, found, error)，不等最慢站。

    search_one(site) -> (found, error)；异常收敛为该站 error，不拖垮其余站。
    调用方据此流式回已完成站结果，后台其余站继续跑完补齐。
    """
    async def _run(site):
        try:
            found, error = await search_one(site)
            return site, list(found or []), str(error or "")
        except Exception as exc:  # 单站失败只记该站
            return site, [], str(exc)[:160]

    tasks = [asyncio.ensure_future(_run(site)) for site in sites]
    try:
        for coro in asyncio.as_completed(tasks):
            yield await coro
    finally:
        for task in tasks:
            if not task.done():
                task.cancel()


class _SiteClientMixin:
    """站点客户端构造 + 请求间隔（订阅/签到两引擎共用）。"""

    settings: Any
    _site_client_factory: Any
    _request_interval: float | None

    def _site_client(self, site: dict) -> Any:
        if callable(self._site_client_factory):
            return self._site_client_factory(site)
        return NexusPHPClient(
            site.get("base_url") or "",
            models.get_site_cookie(self.settings, int(site["id"])),
        )

    async def _sleep_interval(self) -> None:
        interval = self._request_interval
        if interval is None:
            interval = max(0, sget_int(self.settings, "pt_request_interval_sec", 1))
        if interval:
            await asyncio.sleep(float(interval))


class PtSubsEngine(_SiteClientMixin):
    """PT 订阅轮询引擎。可注入站点客户端工厂 / qB / TMDB（测试 mock）。"""

    def __init__(
        self,
        db: Any,
        settings: Any,
        *,
        qb: Any = None,
        qb_factory: Any = None,
        site_client_factory: Any = None,
        tmdb_client: Any = None,
        request_interval_sec: float | None = None,
    ) -> None:
        self.db = db
        self.settings = settings
        self._qb = qb
        self._qb_factory = qb_factory
        self._site_client_factory = site_client_factory
        self._tmdb_client = tmdb_client
        self._request_interval = request_interval_sec

    # -- 客户端 ---------------------------------------------------------------
    def _qb_client(self) -> Any:
        if self._qb is not None:
            return self._qb
        if callable(self._qb_factory):
            return self._qb_factory()
        return QBittorrentClient.from_settings(self.settings)

    def _savepath(self, media_type: str) -> str:
        key = "pt_savepath_movie" if media_type == "movie" else "pt_savepath_tv"
        return sget(self.settings, key, "") or sget(self.settings, "qb_download_dir", "")

    # -- 请求量治理（搜索退避 / 同轮去重 / TMDB 节流） -------------------------
    def _backoff_cfg(self) -> tuple[bool, int, int]:
        enabled = sget_bool(self.settings, "pt_search_backoff_enabled",
                            sget_bool(self.settings, "subs_search_backoff_enabled", True))
        base = sget_int(self.settings, "pt_search_backoff_base_sec", 0) or \
            sget_int(self.settings, "subs_search_backoff_base_sec", 1800)
        cap = sget_int(self.settings, "pt_search_backoff_max_sec", 0) or \
            sget_int(self.settings, "subs_search_backoff_max_sec", 21600)
        base = max(60, int(base))
        return enabled, base, max(base, int(cap))

    @staticmethod
    def _missing_sig(sub: dict, missing: set[int], total: int) -> str:
        import hashlib

        raw = json.dumps({
            "mt": str(sub.get("media_type") or ""),
            "missing": sorted(int(e) for e in (missing or set())),
            "total": int(total or 0),
            "terms": [str(sub.get("title") or ""),
                      str(sub.get("keywords") or "")],
        }, ensure_ascii=False, sort_keys=True)
        return hashlib.sha1(raw.encode("utf-8")).hexdigest()[:16]

    def _should_skip_search(self, sub: dict, sig: str, force: bool) -> bool:
        if force:
            return False
        enabled, _base, _cap = self._backoff_cfg()
        if not enabled:
            return False
        if not str(sub.get("last_search_at") or ""):
            return False  # 新订阅立即搜索
        if int(sub.get("search_backoff_streak") or 0) < 1:
            return False  # streak=0（上轮有候选）下轮照常搜索
        if sig != str(sub.get("last_search_sig") or ""):
            return False  # 缺集变化立即恢复
        from ..tesee.engine.subs import _ts_epoch

        import time as _time

        return _ts_epoch(sub.get("next_search_at")) > _time.time()

    def _record_search_outcome(self, sub: dict, sig_before: str,
                               sig_after: str, found_any: bool,
                               had_error: bool) -> None:
        from ..tesee.engine.subs import _iso_at, search_backoff_delay

        import time as _time

        enabled, base, cap = self._backoff_cfg()
        streak = int(sub.get("search_backoff_streak") or 0)
        if enabled and not found_any and not had_error \
                and sig_after == sig_before:
            streak += 1
        else:
            streak = 0
        delay = search_backoff_delay(streak, base, cap) if enabled else base
        now_epoch = _time.time()
        fields = {
            "search_backoff_streak": streak,
            "next_search_at": _iso_at(now_epoch + delay),
            "last_search_sig": sig_after,
            "last_search_at": _iso_at(now_epoch),
        }
        models.update_sub(self.db, int(sub["id"]), fields)
        sub.update(fields)

    # -- TMDB 总集数 ------------------------------------------------------------
    async def _backfill_total(self, sub: dict) -> int:
        total = int(sub.get("total_eps") or 0)
        tmdb_id = str(sub.get("tmdb_id") or "").strip()
        if sub.get("media_type") != "tv" or not tmdb_id or self._tmdb_client is None:
            return total
        details = getattr(self._tmdb_client, "details", None)
        if not callable(details):
            return total
        # 节流：查过且未超间隔则不重查（新订阅 tmdb_checked_at 空立即查）
        interval = sget_int(self.settings, "pt_tmdb_backfill_interval_sec", 0) or \
            sget_int(self.settings, "subs_tmdb_backfill_interval_sec", 21600)
        if interval > 0 and str(sub.get("tmdb_checked_at") or ""):
            from ..tesee.engine.subs import _ts_epoch

            import time as _time

            if _time.time() - _ts_epoch(sub.get("tmdb_checked_at")) < interval:
                return total
        # 同轮同 tmdb_id 去重
        cache = getattr(self, "_round_tmdb_cache", None)
        if cache is None:
            cache = self._round_tmdb_cache = {}
        if tmdb_id in cache:
            detail = cache[tmdb_id]
            self._round_dedup_hits = getattr(self, "_round_dedup_hits", 0) + 1
        else:
            try:
                detail = await details(tmdb_id, "tv")
            except Exception:
                log.exception("PT TMDB 总集数查询失败 sub=%s", sub.get("id"))
                cache[tmdb_id] = None
                return total
            cache[tmdb_id] = detail
            self._round_tmdb_requests = getattr(self, "_round_tmdb_requests", 0) + 1
        if not isinstance(detail, dict):
            return total
        from ..db import now_iso as _now_iso

        models.update_sub(self.db, int(sub["id"]),
                          {"tmdb_checked_at": _now_iso()})
        sub["tmdb_checked_at"] = _now_iso()
        season = int(sub.get("season") or 1)
        new_total = 0
        seasons = detail.get("seasons") or []
        for row in seasons:
            if isinstance(row, dict) and int(row.get("season_number") or 0) == season:
                new_total = int(row.get("episode_count") or 0)
                break
        if not new_total and len([s for s in seasons if isinstance(s, dict)
                                  and int(s.get("season_number") or 0) > 0]) <= 1:
            new_total = int(detail.get("number_of_episodes") or 0)
        if new_total > 0 and new_total != total:
            models.update_sub(self.db, int(sub["id"]), {"total_eps": new_total})
            sub["total_eps"] = new_total
            return new_total
        return total

    # -- 搜索与匹配 ---------------------------------------------------------------
    def _search_terms(self, sub: dict) -> list[str]:
        terms = [str(sub.get("title") or "").strip()]
        for extra in str(sub.get("keywords") or "").replace("，", ",").split(","):
            extra = extra.strip()
            if extra and extra not in terms:
                terms.append(extra)
        return [t for t in terms if t]

    def _title_ok(self, sub: dict, torrent_title: str) -> bool:
        if titles_match(sub.get("title"), torrent_title):
            return True
        return any(titles_match(term, torrent_title) for term in self._search_terms(sub)[1:])

    async def _collect_candidates(
        self, sub: dict, sites: list[dict], missing: set[int], total: int,
    ) -> list[dict]:
        min_seeders = int(sub.get("min_seeders") or 0) or sget_int(
            self.settings, "pt_min_seeders", 1)
        async def _collect_site(site: dict) -> list[dict]:
            found: list[dict] = []
            client = self._site_client(site)
            cat = str(site.get("cat_movie") if sub.get("media_type") == "movie"
                      else site.get("cat_tv") or "")
            for term in self._search_terms(sub):
                # 同轮相同查询去重：同站同词同分类只请求一次
                cache_key = (int(site["id"]), term, cat)
                search_cache = getattr(self, "_round_search_cache", None)
                if search_cache is None:
                    search_cache = self._round_search_cache = {}
                if cache_key in search_cache:
                    results = search_cache[cache_key]
                    self._round_dedup_hits = \
                        getattr(self, "_round_dedup_hits", 0) + 1
                else:
                    try:
                        results = await client.search(term, cat=cat)
                    except PTError as exc:
                        log.warning("PT 搜索失败 site=%s：%s", site.get("name"), exc)
                        self._round_search_error = True
                        continue
                    except Exception:
                        log.exception("PT 搜索异常 site=%s", site.get("name"))
                        self._round_search_error = True
                        continue
                    search_cache[cache_key] = results
                    stats = getattr(self, "_round_search_stats", None)
                    if stats is None:
                        stats = self._round_search_stats = {}
                    sname = str(site.get("name") or site["id"])
                    stats[sname] = stats.get(sname, 0) + 1
                for torrent in results:
                    if int(torrent.get("seeders") or 0) < min_seeders:
                        continue
                    if not self._title_ok(sub, str(torrent.get("title") or "")):
                        continue
                    if sub.get("media_type") == "movie":
                        new_eps = {0}
                    else:
                        season = parse_season(str(torrent.get("title") or ""))
                        if season is not None and season != int(sub.get("season") or 1):
                            continue
                        eps, _complete = candidate_episodes(
                            str(torrent.get("title") or ""), total)
                        new_eps = eps & missing
                        if not new_eps:
                            continue
                    if models.get_download(self.db, int(site["id"]), str(torrent["id"])):
                        existing = models.get_download(
                            self.db, int(site["id"]), str(torrent["id"]))
                        if existing and existing.get("status") == "pushed":
                            continue
                    found.append({
                        "site": site, "torrent": torrent, "new_eps": new_eps,
                        "score": score_candidate(
                            torrent, new_eps=new_eps,
                            target_res=str(sub.get("target_res") or ""),
                            free_first=sget_bool(self.settings, "pt_free_first", True),
                            site_priority=int(site.get("priority") or 100)),
                    })
                await self._sleep_interval()
            return found

        async def _collect_pair(site: dict):
            return await _collect_site(site), ""

        # 站点间并行、逐站完成即收（站内多搜索词仍串行+间隔，尊重单站频率）；
        # 候选最终按评分降序定序，贪心选种结果不随站点返回先后漂移
        candidates: list[dict] = []
        async for site, found, error in iter_completed_site_searches(
                sites, _collect_pair):
            if error:
                log.warning("PT 搜索失败 site=%s：%s", site.get("name"), error)
                continue
            candidates.extend(found)
        candidates.sort(key=lambda c: -float(c.get("score") or 0))
        return candidates

    def _select(self, candidates: list[dict], missing: set[int],
                max_per_run: int) -> list[dict]:
        """贪心集覆盖：每轮选「评分/新集数」最优者，直到覆盖完或达上限。"""
        selected: list[dict] = []
        remaining = set(missing)
        pool = list(candidates)
        while remaining and pool and len(selected) < max_per_run:
            best = None
            best_key = None
            for cand in pool:
                gain = cand["new_eps"] & remaining
                if not gain:
                    continue
                key = (cand["score"] / max(1, len(gain)), cand["score"])
                if best_key is None or key > best_key:
                    best, best_key = cand, key
            if best is None:
                break
            best["gain_eps"] = best["new_eps"] & remaining
            selected.append(best)
            remaining -= best["gain_eps"]
            pool.remove(best)
        return selected

    async def _push(self, sub: dict, cand: dict) -> dict:
        site = cand["site"]
        torrent = cand["torrent"]
        client = self._site_client(site)
        try:
            content = await client.download_torrent(str(torrent["id"]))
        except PTError as exc:
            models.record_download(
                self.db, sub_id=int(sub["id"]), site_id=int(site["id"]),
                torrent_id=str(torrent["id"]), title=str(torrent.get("title") or ""),
                episodes=sorted(cand.get("gain_eps") or cand["new_eps"]),
                size_bytes=int(torrent.get("size_bytes") or 0),
                free=bool(torrent.get("free")), seeders=int(torrent.get("seeders") or 0),
                status="failed", error=str(exc)[:300])
            return {"ok": False, "error": str(exc)}
        filename = f"pt-{site['id']}-{torrent['id']}.torrent"
        try:
            await self._qb_client().add_torrent_file(
                content, filename,
                category=str(site.get("category") or TESEE_CATEGORY),
                savepath=self._savepath(str(sub.get("media_type") or "tv")),
            )
        except Exception as exc:
            models.record_download(
                self.db, sub_id=int(sub["id"]), site_id=int(site["id"]),
                torrent_id=str(torrent["id"]), title=str(torrent.get("title") or ""),
                episodes=sorted(cand.get("gain_eps") or cand["new_eps"]),
                size_bytes=int(torrent.get("size_bytes") or 0),
                free=bool(torrent.get("free")), seeders=int(torrent.get("seeders") or 0),
                status="failed", error=f"推送 qB 失败：{str(exc)[:200]}")
            return {"ok": False, "error": str(exc)}
        models.record_download(
            self.db, sub_id=int(sub["id"]), site_id=int(site["id"]),
            torrent_id=str(torrent["id"]), title=str(torrent.get("title") or ""),
            episodes=sorted(cand.get("gain_eps") or cand["new_eps"]),
            size_bytes=int(torrent.get("size_bytes") or 0),
            free=bool(torrent.get("free")), seeders=int(torrent.get("seeders") or 0),
            status="pushed")
        return {"ok": True}

    # -- 主流程 -------------------------------------------------------------------
    async def run_sub(self, sub: dict, force: bool = False) -> dict:
        """单个 PT 订阅一轮：算缺集 → 搜索 → 选种 → 推送。

        force=True（手动触发/指定单个）不受搜索退避影响；退避期
        内的无变化订阅跳过站点搜索（缺集仍照常重算落盘）。
        """
        from ..db import now_iso

        sub_id = int(sub["id"])
        result: dict[str, Any] = {"sub_id": sub_id, "pushed": 0, "failed": 0,
                                  "missing": [], "done": False, "errors": []}
        total = await self._backfill_total(sub)
        owned = owned_episodes(self.db, sub)
        downloaded = models.downloaded_episodes(self.db, sub_id)
        if sub.get("media_type") == "movie":
            missing = set() if (0 in owned or downloaded) else {0}
        else:
            if total > 0:
                missing = set(range(1, total + 1)) - owned - downloaded
            else:
                # 总集数未知：以已推送/已入库的最大集 +1 起追（追更模式）
                frontier = max(owned | downloaded, default=0)
                missing = {frontier + 1} if frontier else set()
                if not missing:
                    result["errors"].append("总集数未知且无已入库集数，请填总集数或 TMDB ID")
        models.update_sub(self.db, sub_id, {
            "owned_eps_json": json.dumps(sorted(owned - {0})),
            "missing_eps_json": json.dumps(sorted(missing - {0})),
            "last_check": now_iso(),
        })
        result["missing"] = sorted(missing - {0})
        if not missing:
            models.update_sub(self.db, sub_id, {
                "state": "done",
                "state_reason": "已齐（入库或已推送下载）" if total else "已入库",
            })
            result["done"] = True
            return result

        sig_before = self._missing_sig(sub, missing, total)
        if self._should_skip_search(sub, sig_before, force):
            result["skipped_backoff"] = True
            return result
        self._round_search_error = False

        site_ids = sub.get("site_id_list") or []
        sites = models.list_sites(self.db, self.settings, enabled_only=True)
        if site_ids:
            sites = [s for s in sites if int(s["id"]) in site_ids]
        if not sites:
            result["errors"].append("没有可用的 PT 站点（请在设置中心添加并启用）")
            models.update_sub(self.db, sub_id, {"state_reason": result["errors"][-1]})
            return result

        candidates = await self._collect_candidates(sub, sites, missing, total)
        max_per_run = max(1, sget_int(self.settings, "pt_max_per_run", 3))
        selected = self._select(candidates, missing, max_per_run)
        for cand in selected:
            outcome = await self._push(sub, cand)
            if outcome.get("ok"):
                result["pushed"] += 1
                await tg_notify(
                    self.settings, "download",
                    f"⬇️ PT 订阅推送下载：《{sub.get('title')}》"
                    f"{'免费' if cand['torrent'].get('free') else ''}"
                    f"种子 {cand['torrent'].get('title', '')[:80]}"
                    f"（{cand['site'].get('name')}）")
            else:
                result["failed"] += 1
                result["errors"].append(str(outcome.get("error") or "推送失败"))
            await self._sleep_interval()

        # 推送后重算缺集与状态
        downloaded = models.downloaded_episodes(self.db, sub_id)
        if sub.get("media_type") == "movie":
            still_missing = set() if downloaded else {0}
        elif total > 0:
            still_missing = set(range(1, total + 1)) - owned - downloaded
        else:
            still_missing = missing - downloaded
        models.update_sub(self.db, sub_id, {
            "missing_eps_json": json.dumps(sorted(still_missing - {0})),
            "state": "done" if not still_missing else "following",
            "state_reason": ("已全部推送下载" if not still_missing
                             else f"还缺 {len(still_missing - {0})} 集" if total
                             else "追更中（总集数未知）"),
        })
        self._record_search_outcome(
            sub, sig_before, self._missing_sig(sub, still_missing, total),
            found_any=bool(candidates),
            had_error=bool(getattr(self, "_round_search_error", False)))
        result["missing"] = sorted(still_missing - {0})
        result["done"] = not still_missing
        return result

    async def run_once(self, sub_id: int | None = None,
                       force: bool = False) -> dict:
        """全部启用 PT 订阅一轮（或指定单个）。

        指定单个（sub_id）与 force=True 均为手动触发，不受搜索
        退避影响。summary 含按站实际搜索次数与退避跳过数。
        """
        if not sget_bool(self.settings, "pt_enabled", True):
            return {"skipped": True, "reason": "PT 模块未开启", "errors": []}
        subs = models.list_subs(self.db, enabled_only=True)
        if sub_id is not None:
            subs = [s for s in subs if int(s["id"]) == int(sub_id)]
            force = True
        self._round_search_cache = {}
        self._round_tmdb_cache = {}
        self._round_search_stats = {}
        self._round_dedup_hits = 0
        self._round_tmdb_requests = 0
        self._round_search_error = False
        summary: dict[str, Any] = {"checked": len(subs), "pushed": 0, "failed": 0,
                                   "errors": [], "details": [],
                                   "searches": {}, "search_skipped_backoff": 0,
                                   "search_dedup_hits": 0, "tmdb_requests": 0}
        for sub in subs:
            try:
                outcome = await self.run_sub(sub, force=force)
            except Exception as exc:
                log.exception("PT 订阅运行失败 sub=%s", sub.get("id"))
                outcome = {"sub_id": sub.get("id"), "pushed": 0, "failed": 1,
                           "errors": [str(exc)[:200]]}
            summary["pushed"] += int(outcome.get("pushed") or 0)
            summary["failed"] += int(outcome.get("failed") or 0)
            if outcome.get("skipped_backoff"):
                summary["search_skipped_backoff"] += 1
            summary["errors"].extend(outcome.get("errors") or [])
            summary["details"].append(outcome)
        summary["searches"] = dict(self._round_search_stats)
        summary["search_dedup_hits"] = self._round_dedup_hits
        summary["tmdb_requests"] = self._round_tmdb_requests
        return summary


async def push_manual_download(
    db: Any, settings: Any, *, site: dict, torrent_id: str, title: str = "",
    media_type: str = "tv", qb: Any = None, site_client: Any = None,
) -> dict:
    """手动搜索一键下载：下载种子 → 推送 qB → 记录（sub_id 为空）。"""
    client = site_client or NexusPHPClient(
        site.get("base_url") or "", models.get_site_cookie(settings, int(site["id"])))
    content = await client.download_torrent(str(torrent_id))
    qb_client = qb or QBittorrentClient.from_settings(settings)
    savepath_key = "pt_savepath_movie" if media_type == "movie" else "pt_savepath_tv"
    savepath = sget(settings, savepath_key, "") or sget(settings, "qb_download_dir", "")
    await qb_client.add_torrent_file(
        content, f"pt-{site['id']}-{torrent_id}.torrent",
        category=str(site.get("category") or TESEE_CATEGORY), savepath=savepath)
    models.record_download(
        db, sub_id=None, site_id=int(site["id"]), torrent_id=str(torrent_id),
        title=title, status="pushed")
    return {"ok": True}


# ---------------------------------------------------------------------------
# 每日签到引擎
# ---------------------------------------------------------------------------

CHECKIN_OK_STATUSES = ("ok", "already")
# 当日幂等（与主签到引擎同口径）：成功即停（含手动 force），
# 真失败当日最多 3 轮、间隔 ≥30 分钟，次日重置。
CHECKIN_MAX_ATTEMPTS_PER_DAY = 3
CHECKIN_RETRY_MIN_INTERVAL_SEC = 30 * 60


def _checkin_elapsed_sec(checked_at: Any) -> float | None:
    text = str(checked_at or "").strip()
    if not text:
        return None
    try:
        parsed = datetime.fromisoformat(text.replace("Z", "+00:00"))
    except ValueError:
        return None
    now = datetime.now(parsed.tzinfo) if parsed.tzinfo else datetime.now()
    return (now - parsed).total_seconds()


class PtCheckinEngine(_SiteClientMixin):
    """PT 站点每日签到：逐站 attendance，结果落 pt_checkins（site+date 唯一）。

    今日已有 ok/already 记录时跳过（不重复请求站点，force 亦然）；
    失败当日最多 3 轮、间隔 ≥30 分钟。成功不通知（克制风格），
    失败/登录失效才 TG 通知（事件 pt_checkin），被闸门跳过的轮次不重复通知。
    """

    def __init__(
        self,
        db: Any,
        settings: Any,
        *,
        site_client_factory: Any = None,
        request_interval_sec: float | None = None,
        retry_delay_sec: float = 5.0,
    ) -> None:
        self.db = db
        self.settings = settings
        self._site_client_factory = site_client_factory
        self._request_interval = request_interval_sec
        self._retry_delay = retry_delay_sec

    async def _attempt(self, site: dict) -> dict:
        client = self._site_client(site)
        try:
            result = await client.attendance()
        except PTError as exc:
            return {"status": "failed", "bonus": "", "bonus_value": None,
                    "streak_days": None, "message": str(exc)[:300]}
        except Exception as exc:
            log.exception("PT 签到异常 site=%s", site.get("name"))
            return {"status": "failed", "bonus": "", "bonus_value": None,
                    "streak_days": None, "message": str(exc)[:300]}
        if not isinstance(result, dict):
            return {"status": "failed", "bonus": "", "bonus_value": None,
                    "streak_days": None, "message": "签到返回异常"}
        return result

    async def checkin_site(self, site: dict, *, force: bool = False) -> dict:
        """单个站点签到一轮。返回 {site_id, site_name, status, skipped, ...}。

        force 仅保留接口兼容：当日成功即停、失败上限/间隔对所有触发一律生效。
        """
        site_id = int(site["id"])
        today = models.get_checkin(self.db, site_id)
        if today and str(today.get("status")) in CHECKIN_OK_STATUSES:
            return {"site_id": site_id, "site_name": site.get("name", ""),
                    "status": str(today.get("status")), "skipped": True,
                    "bonus": today.get("bonus", ""), "streak_days": today.get("streak_days"),
                    "message": "今日已签到"}
        if today:
            attempts = int(today.get("attempts") or 0)
            if attempts >= CHECKIN_MAX_ATTEMPTS_PER_DAY:
                return {"site_id": site_id, "site_name": site.get("name", ""),
                        "status": str(today.get("status") or "failed"), "skipped": True,
                        "bonus": today.get("bonus", ""),
                        "streak_days": today.get("streak_days"),
                        "message": f"今日签到已失败 {attempts} 次，明日再试"}
            elapsed = _checkin_elapsed_sec(today.get("checked_at"))
            if elapsed is not None and elapsed < CHECKIN_RETRY_MIN_INTERVAL_SEC:
                return {"site_id": site_id, "site_name": site.get("name", ""),
                        "status": str(today.get("status") or "failed"), "skipped": True,
                        "bonus": today.get("bonus", ""),
                        "streak_days": today.get("streak_days"),
                        "message": "签到失败，30 分钟后重试"}
        result = await self._attempt(site)
        status = str(result.get("status") or "failed")
        if status not in ("ok", "already", "failed", "needs_login"):
            status = "failed"
        models.record_checkin(
            self.db, site_id=site_id, status=status,
            bonus=str(result.get("bonus") or ""),
            bonus_value=result.get("bonus_value"),
            streak_days=result.get("streak_days"),
            message=str(result.get("message") or "")[:300])
        # 同步站点连通性状态（登录失效时设置页能看到原因）
        if status == "needs_login":
            models.update_site_check(
                self.db, site_id, ok=False, message="签到时登录态失效，请更新 Cookie",
                stats=(site.get("stats") or {}))
        return {"site_id": site_id, "site_name": site.get("name", ""),
                "status": status, "skipped": False,
                "bonus": str(result.get("bonus") or ""),
                "streak_days": result.get("streak_days"),
                "message": str(result.get("message") or "")}

    async def run_once(self, *, force: bool = False) -> dict:
        """全部启用站点签到一轮（调度与手动触发共用）。"""
        if not sget_bool(self.settings, "pt_checkin_enabled", True):
            return {"skipped": True, "reason": "PT 签到未开启", "errors": []}
        sites = models.list_sites(self.db, self.settings, enabled_only=True)
        summary: dict[str, Any] = {"checked": len(sites), "ok": 0, "already": 0,
                                   "failed": 0, "errors": [], "details": []}
        failures: list[str] = []
        for site in sites:
            try:
                outcome = await self.checkin_site(site, force=force)
            except Exception as exc:
                log.exception("PT 签到运行失败 site=%s", site.get("name"))
                outcome = {"site_id": site.get("id"), "site_name": site.get("name", ""),
                           "status": "failed", "skipped": False,
                           "message": str(exc)[:200]}
            summary["details"].append(outcome)
            status = str(outcome.get("status") or "failed")
            if status == "ok":
                summary["ok"] += 1
            elif status == "already":
                summary["already"] += 1
            else:
                summary["failed"] += 1
                reason = ("登录态失效，请更新 Cookie" if status == "needs_login"
                          else str(outcome.get("message") or "签到失败"))
                if not outcome.get("skipped"):
                    # 被当日闸门（上限/间隔）跳过的轮次不重复 TG 通知
                    failures.append(f"· {outcome.get('site_name') or site.get('name')}：{reason}")
                summary["errors"].append(
                    f"{outcome.get('site_name') or site.get('name')}：{reason}")
            await self._sleep_interval()
        if failures:
            await tg_notify(
                self.settings, "pt_checkin",
                "⚠️ PT 站点签到失败\n" + "\n".join(failures))
        return summary
