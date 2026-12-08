"""集数/季解析：把资源标题里的集数表达归一成集合与范围。

支持的表达（中英文混排均可）：
- ``S01E05``、``S01E01-E12``、``S01E01~E12``、``EP05``、``E05``
- ``第5集``、``第1-18集``、``第1集-第18集``、``第1季第5集``
- ``更新至18集``（按 1..18 的合集理解）、``18集全``、``全18集``、``全集``
- 中文数字：``第五集``、``第一集至第十八集``、``更新至十八集``
- 范围分隔符：``-``、``~``、``至``

订阅引擎用它判断“有没有新集”与“还缺哪些集”。
"""

from __future__ import annotations

import re
import unicodedata
from dataclasses import dataclass, field

_CN_DIGITS = {
    "零": 0,
    "〇": 0,
    "一": 1,
    "二": 2,
    "两": 2,
    "三": 3,
    "四": 4,
    "五": 5,
    "六": 6,
    "七": 7,
    "八": 8,
    "九": 9,
}

_NUM = r"(?:\d{1,4}|[零〇一二两三四五六七八九十百]+)"
_SEP = r"[-~～—–至]"

_MAX_SPAN = 10000


def cn_to_int(text: str) -> int | None:
    """中文数字转整数（支持 一..九十九，及百位如 一百零五）。"""
    if not text:
        return None
    if text.isdigit():
        return int(text)
    result = 0
    current = 0
    seen = False
    for ch in text:
        if ch in _CN_DIGITS:
            current = _CN_DIGITS[ch]
            seen = True
        elif ch == "十":
            result += (current or 1) * 10
            current = 0
            seen = True
        elif ch == "百":
            result += (current or 1) * 100
            current = 0
            seen = True
        else:
            return None
    if not seen:
        return None
    return result + current


def _num(token: str | None) -> int | None:
    if token is None:
        return None
    token = token.strip()
    if not token:
        return None
    if token.isdigit():
        return int(token)
    return cn_to_int(token)


def _span(start: int, end: int) -> set[int]:
    if end < start:
        start, end = end, start
    if end - start > _MAX_SPAN:
        end = start + _MAX_SPAN
    return set(range(start, end + 1))


@dataclass
class EpisodeRange:
    """解析结果：季、集数集合、起止集、是否全集。"""

    season: int | None = None
    start: int | None = None
    end: int | None = None
    episodes: set[int] = field(default_factory=set)
    complete: bool = False
    raw: str = ""

    @property
    def count(self) -> int:
        return len(self.episodes)

    @property
    def max_episode(self) -> int:
        return max(self.episodes) if self.episodes else 0

    @property
    def min_episode(self) -> int:
        return min(self.episodes) if self.episodes else 0

    @property
    def is_empty(self) -> bool:
        return not self.episodes and not self.complete

    def covers(self, episode: int) -> bool:
        return episode in self.episodes


def _build(
    episodes: set[int],
    season: int | None,
    complete: bool,
    raw: str,
) -> EpisodeRange:
    start = min(episodes) if episodes else None
    end = max(episodes) if episodes else None
    return EpisodeRange(
        season=season,
        start=start,
        end=end,
        episodes=set(episodes),
        complete=complete,
        raw=raw,
    )


def parse_season(text: str | None) -> int | None:
    """从文本提取季号：``S01`` / ``Season 2`` / ``第1季`` / ``第一季``。"""
    if not text:
        return None
    normalized = unicodedata.normalize("NFKC", str(text))
    match = re.search(rf"第\s*({_NUM})\s*季", normalized)
    if match:
        return _num(match.group(1))
    match = re.search(r"(?<![A-Za-z])S(\d{1,2})(?!\d)", normalized, re.IGNORECASE)
    if match:
        return int(match.group(1))
    match = re.search(r"Season\s*(\d{1,2})", normalized, re.IGNORECASE)
    if match:
        return int(match.group(1))
    match = re.search(r"(\d{1,2})(?:st|nd|rd|th)\s*Season", normalized, re.IGNORECASE)
    if match:
        return int(match.group(1))
    return None


def parse_episode_range(text: str | None) -> EpisodeRange:
    """解析文本中的集数信息，返回 :class:`EpisodeRange`。"""
    raw = "" if text is None else str(text)
    if not raw.strip():
        return EpisodeRange(raw=raw)
    normalized = unicodedata.normalize("NFKC", raw)
    season = parse_season(normalized)

    # -- 全集（带总数）：全18集 / 18集全 / 共18集 ----------------------
    match = re.search(rf"(?:全|共)\s*({_NUM})\s*集", normalized)
    if not match:
        match = re.search(rf"({_NUM})\s*集\s*(?:全|完结)", normalized)
    if match:
        total = _num(match.group(1))
        if total:
            return _build(_span(1, total), season, True, raw)

    complete = bool(re.search(r"全集|完结|全季|Complete", normalized, re.IGNORECASE))

    # -- SxxExx 范围：S01E01-E12 / S01E01~12 --------------------------
    match = re.search(
        rf"(?<![A-Za-z])S(\d{{1,2}})\s*E(\d{{1,4}})\s*{_SEP}\s*(?:S\d{{1,2}}\s*)?E?(\d{{1,4}})",
        normalized,
        re.IGNORECASE,
    )
    if match:
        return _build(
            _span(int(match.group(2)), int(match.group(3))),
            int(match.group(1)),
            complete,
            raw,
        )

    # -- Exx 范围：E01-E12 / EP01~EP12 ---------------------------------
    match = re.search(
        rf"(?<![A-Za-z])EP?(\d{{1,4}})\s*{_SEP}\s*EP?(\d{{1,4}})",
        normalized,
        re.IGNORECASE,
    )
    if match:
        return _build(_span(int(match.group(1)), int(match.group(2))), season, complete, raw)

    # -- 更新至N集：按 1..N 合集理解 -----------------------------------
    match = re.search(rf"(?:更新至|更新到|更至|已更至)\s*(?:第\s*)?({_NUM})\s*集", normalized)
    if match:
        total = _num(match.group(1))
        if total:
            return _build(_span(1, total), season, complete, raw)

    # -- 第A-B集 / 第A集-第B集 / 第A至B集 -------------------------------
    match = re.search(
        rf"第\s*({_NUM})\s*(?:集\s*)?{_SEP}\s*(?:第\s*)?({_NUM})\s*集",
        normalized,
    )
    if match:
        start, end = _num(match.group(1)), _num(match.group(2))
        if start and end:
            return _build(_span(start, end), season, complete, raw)

    # -- 裸范围 A-B集 ---------------------------------------------------
    match = re.search(rf"(?<![\dA-Za-z])({_NUM})\s*{_SEP}\s*({_NUM})\s*集", normalized)
    if match:
        start, end = _num(match.group(1)), _num(match.group(2))
        if start and end:
            return _build(_span(start, end), season, complete, raw)

    # -- SxxExx / EPxx / Exx 单集（可多个） -----------------------------
    e_tokens = [
        int(m.group(1))
        for m in re.finditer(r"(?<![A-Za-z])EP?(\d{1,4})(?!\d)", normalized, re.IGNORECASE)
    ]
    if e_tokens:
        return _build(set(e_tokens), season, complete, raw)

    # -- 第N集（可多个，如 第5集 第6集） --------------------------------
    cn_tokens = [
        n
        for n in (_num(m.group(1)) for m in re.finditer(rf"第\s*({_NUM})\s*[集话期]", normalized))
        if n
    ]
    if cn_tokens:
        return _build(set(cn_tokens), season, complete, raw)

    # -- 裸 N集（最后兜底，按单集 N 理解） -------------------------------
    match = re.search(rf"(?<![\dA-Za-z第])({_NUM})\s*集", normalized)
    if match:
        single = _num(match.group(1))
        if single:
            return _build({single}, season, complete, raw)

    return _build(set(), season, complete, raw)


def extract_episodes(text: str | None) -> set[int]:
    """提取文本中出现的全部集号集合。"""
    return set(parse_episode_range(text).episodes)


def episode_coverage(text: str | None) -> tuple[int, int, int]:
    """返回 ``(min, max, count)``；无集数信息时返回 ``(0, 0, 0)``。"""
    parsed = parse_episode_range(text)
    if not parsed.episodes:
        return (0, 0, 0)
    return (parsed.min_episode, parsed.max_episode, parsed.count)


def is_newer_episode(candidate_text: str | None, seen_text: str | None) -> bool:
    """候选是否比已见记录更新：最大集号更大，或由连载升级为全集。

    仅补齐中间缺集（最大集号未超过已见）不算“更新”，缺集处理走
    :func:`missing_episodes`。
    """
    candidate = parse_episode_range(candidate_text)
    if candidate.is_empty:
        return False
    seen = parse_episode_range(seen_text)
    if seen.is_empty:
        return True
    if candidate.max_episode > seen.max_episode:
        return True
    if (
        candidate.complete
        and not seen.complete
        and candidate.max_episode > 0
        and candidate.max_episode >= seen.max_episode
    ):
        return True
    return False


def merge_episode_texts(texts: list[str] | tuple[str, ...]) -> EpisodeRange:
    """合并多段集数文本（如多条已见记录）：集数取并集。

    ``complete`` 仅当任一段标记全集且并集恰好覆盖 1..max 时为真。
    """
    episodes: set[int] = set()
    seasons: list[int] = []
    any_complete = False
    for text in texts or []:
        parsed = parse_episode_range(text)
        episodes |= parsed.episodes
        if parsed.season is not None:
            seasons.append(parsed.season)
        any_complete = any_complete or parsed.complete
    season = seasons[0] if seasons else None
    complete = bool(
        any_complete and episodes and episodes == set(range(1, max(episodes) + 1))
    )
    return _build(episodes, season, complete, " | ".join(str(t) for t in (texts or [])))


def missing_episodes(have: set[int] | list[int], total: int) -> set[int]:
    """已有集数 ``have`` 相对总集数 ``total`` 还缺哪些集。"""
    if total <= 0:
        return set()
    return set(range(1, total + 1)) - set(have or set())


def _compress(eps: set[int]) -> list[tuple[int, int]]:
    ranges: list[tuple[int, int]] = []
    for ep in sorted(eps):
        if ranges and ep == ranges[-1][1] + 1:
            ranges[-1] = (ranges[-1][0], ep)
        else:
            ranges.append((ep, ep))
    return ranges


def format_episode_range(eps: set[int] | list[int], season: int | None = None) -> str:
    """把集数集合格式化成可读范围，如 ``S01E01-E12`` 或 ``第1-3、5集``。"""
    episodes = {int(e) for e in (eps or set()) if int(e) > 0}
    if not episodes:
        return f"S{season:02d}" if season else ""
    ranges = _compress(episodes)
    if season:
        parts = [
            f"E{a:02d}" if a == b else f"E{a:02d}-E{b:02d}" for a, b in ranges
        ]
        return f"S{season:02d}" + "、".join(parts)
    parts = [f"{a}" if a == b else f"{a}-{b}" for a, b in ranges]
    return "第" + "、".join(parts) + "集"
