"""识别编排：规则解析 → TMDB 搜索 →（低置信）AI 辅助 → TMDB 重搜。

- 文件夹/路径带 TMDB 标记（folder_hint）时直接按 id 取详情，置信度 1.0。
- 否则 TMDB 搜索（tv 与 movie 都搜）后 pick_best 打分。
- 置信度 < 阈值（默认 0.6）或无匹配，且 use_ai 且 ai 非空时：
  AI 解析文件名，用其 title/original_title/year 重搜 TMDB，取更好者。
- 最终置信度仍低于阈值时 match 置 None（归档层记 unmatched，不动文件）。
- season/episode 优先规则解析结果，其次 AI 结果。
- 本模块不抛异常：外部客户端失败一律降级为未匹配。
- TMDB 搜索结果缓存由 TMDBClient 内部承担（按规范化标题+年份+媒体类型
  落库，见 app.tmdb.TMDBSearchCache），本编排层签名与语义不变；同批
  文件的重复标题搜索命中缓存后零网络请求。
"""

from __future__ import annotations

from dataclasses import dataclass, replace

from .ai import AIClient
from .parser import ParsedMedia, parse_filename
from .tmdb import TMDBClient, TMDBMatch, pick_best

DEFAULT_CONFIDENCE_THRESHOLD = 0.6


@dataclass
class Recognition:
    parsed: ParsedMedia
    ai_result: dict | None = None
    match: TMDBMatch | None = None
    confidence: float = 0.0
    used_ai: bool = False
    season: int | None = None
    episode: int | None = None
    note: str = ""


async def _search_best(
    tmdb: TMDBClient, scoring_parsed: ParsedMedia
) -> tuple[TMDBMatch | None, float]:
    """tv 与 movie 都搜，合并后 pick_best。失败返回 (None, 0.0)。"""
    matches: list[TMDBMatch] = []
    try:
        matches.extend(await tmdb.search_tv(scoring_parsed.title, scoring_parsed.year))
    except Exception:
        pass
    try:
        matches.extend(await tmdb.search_movie(scoring_parsed.title, scoring_parsed.year))
    except Exception:
        pass
    if not matches:
        return None, 0.0
    return pick_best(matches, scoring_parsed)


async def _get_by_hint(
    tmdb: TMDBClient, tmdb_id: int, media_type: str | None, parsed: ParsedMedia
) -> TMDBMatch | None:
    order: list[str]
    if media_type == "tv":
        order = ["tv"]
    elif media_type == "movie":
        order = ["movie"]
    elif parsed.media_type_hint == "movie":
        order = ["movie", "tv"]
    else:
        order = ["tv", "movie"]
    for kind in order:
        try:
            match = await (tmdb.get_tv(tmdb_id) if kind == "tv" else tmdb.get_movie(tmdb_id))
        except Exception:
            match = None
        if match is not None:
            return match
    return None


async def recognize(
    file_name: str,
    folder_hint: dict | None,
    tmdb: TMDBClient,
    ai: AIClient | None,
    use_ai: bool = True,
    confidence_threshold: float = DEFAULT_CONFIDENCE_THRESHOLD,
) -> Recognition:
    """识别单个文件名，返回 :class:`Recognition`（不抛异常）。"""
    parsed = parse_filename(file_name)
    season = parsed.season
    episode = parsed.episode

    # 1) 路径 TMDB 标记直达
    if folder_hint and folder_hint.get("tmdb_id"):
        try:
            tmdb_id = int(folder_hint["tmdb_id"])
        except (TypeError, ValueError):
            tmdb_id = 0
        if tmdb_id:
            match = await _get_by_hint(
                tmdb, tmdb_id, folder_hint.get("media_type"), parsed
            )
            if match is not None:
                hint_season = folder_hint.get("season")
                final_season = (
                    int(hint_season) if hint_season is not None else season
                )
                if final_season is None and episode is not None:
                    final_season = 1
                return Recognition(
                    parsed=parsed,
                    ai_result=None,
                    match=match,
                    confidence=1.0,
                    used_ai=False,
                    season=final_season,
                    episode=episode,
                    note="路径 TMDB 标记直达",
                )
            # 标记查不到详情时落入正常搜索

    # 2) TMDB 搜索
    best_match, best_conf = await _search_best(tmdb, parsed)
    if best_match is not None and best_conf >= confidence_threshold:
        return Recognition(
            parsed=parsed,
            ai_result=None,
            match=best_match,
            confidence=best_conf,
            used_ai=False,
            season=season,
            episode=episode,
            note="TMDB 规则搜索命中",
        )

    # 3) 低置信 / 无匹配 -> AI 辅助后重搜
    ai_result: dict | None = None
    used_ai = False
    note = "TMDB 未达置信阈值"
    if use_ai and ai is not None:
        try:
            ai_result = await ai.parse(file_name)
        except Exception:
            ai_result = None
        if ai_result:
            used_ai = True
            if season is None and ai_result.get("season") is not None:
                season = int(ai_result["season"])
            if episode is None and ai_result.get("episode") is not None:
                episode = int(ai_result["episode"])
            if season is None and episode is not None:
                season = 1

            ai_year = ai_result.get("year") or parsed.year
            ai_hint = ai_result.get("type") or parsed.media_type_hint
            titles: list[str] = []
            for candidate in (ai_result.get("title"), ai_result.get("original_title")):
                if candidate and candidate not in titles:
                    titles.append(str(candidate))
            for ai_title in titles:
                scoring = replace(
                    parsed,
                    title=ai_title,
                    year=int(ai_year) if ai_year else None,
                    media_type_hint=ai_hint,
                )
                cand_match, cand_conf = await _search_best(tmdb, scoring)
                if cand_match is not None and cand_conf > best_conf:
                    best_match, best_conf = cand_match, cand_conf
            note = "AI 辅助后重搜 TMDB"
        else:
            note = "TMDB 未达置信阈值且 AI 解析失败"

    if best_match is not None and best_conf >= confidence_threshold:
        return Recognition(
            parsed=parsed,
            ai_result=ai_result,
            match=best_match,
            confidence=best_conf,
            used_ai=used_ai,
            season=season,
            episode=episode,
            note=note,
        )

    return Recognition(
        parsed=parsed,
        ai_result=ai_result,
        match=None,
        confidence=best_conf,
        used_ai=used_ai,
        season=season,
        episode=episode,
        note=note + "，未匹配",
    )
