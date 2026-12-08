"""文件名规则解析 + 路径中的 TMDB 标记提取。

支持的集数写法：``S01E107`` / ``S1E7`` / ``EP107`` / ``E107`` /
``第107集`` / ``第107话`` / ``第3季第12话`` / ``Season 1`` /
``Season 2 Episode 5`` / 中文标题+集数连写（如 ``示例动画107``）。
年份：``(2023)`` 或裸 ``2023``。分辨率：``2160p``/``1080p``/``4K`` 等
（``4K`` 归一为 ``2160p``）。来源：``WEB-DL``/``BluRay``/``HDTV`` 等。
制作组后缀：``-XXX`` / ``[XXX]`` / ``@XXX`` / ``【XXX】``。

设计决定：
- 有集数而无季数时 ``season`` 默认为 1（归档需要季号）。
- 拼音连写标题保持原样（如 ``ExampleAnimation`` 不分词），保证稳定可复现。
"""

from __future__ import annotations

import re
from dataclasses import dataclass

_VIDEO_EXTS = {
    ".mkv", ".mp4", ".avi", ".ts", ".mov", ".wmv", ".flv",
    ".m4v", ".mpg", ".mpeg", ".rmvb",
}


@dataclass
class ParsedMedia:
    title: str
    year: int | None = None
    season: int | None = None
    episode: int | None = None
    media_type_hint: str | None = None
    resolution: str | None = None
    source: str | None = None
    release_group: str | None = None
    raw: str = ""


_RE_TMDB_BRACKET = re.compile(r"\{\[tmdbid=([^\]]+)\]\}", re.IGNORECASE)
_RE_TMDB_SIMPLE = re.compile(r"\{tmdb-(\d+)\}", re.IGNORECASE)

_RE_SXE = re.compile(r"(?<![A-Za-z0-9])S(\d{1,2})E(\d{1,4})(?![0-9])", re.IGNORECASE)
_RE_SEASON_EPISODE = re.compile(
    r"Season\s*(\d{1,2})\s*(?:Episode|Ep\.?|E)\s*(\d{1,4})", re.IGNORECASE
)
_RE_SEASON_ONLY = re.compile(r"Season\s*(\d{1,2})(?![0-9])", re.IGNORECASE)
_RE_CN_SEASON_EPISODE = re.compile(
    r"第\s*([0-9一二三四五六七八九十百零〇]+)\s*季\s*第\s*([0-9一二三四五六七八九十百零〇]+)\s*[集话話期]"
)
_RE_CN_EPISODE = re.compile(r"第\s*([0-9一二三四五六七八九十百零〇]+)\s*[集话話期]")
_RE_CN_SEASON = re.compile(r"第\s*([0-9一二三四五六七八九十百零〇]+)\s*季")
_RE_EP = re.compile(r"(?<![A-Za-z0-9])EP(\d{1,4})(?![0-9])", re.IGNORECASE)
_RE_E = re.compile(r"(?<![A-Za-z0-9])E(\d{1,4})(?![0-9])", re.IGNORECASE)
_RE_S_ONLY = re.compile(r"(?<![A-Za-z0-9])S(\d{1,2})(?![0-9A-Za-z])", re.IGNORECASE)

_RE_YEAR_PAREN = re.compile(r"[（(]\s*((?:19|20)\d{2})\s*[）)]")
_RE_YEAR = re.compile(r"(?<![0-9])((?:19|20)\d{2})(?![0-9])")

_RE_RESOLUTION = re.compile(
    r"(?<![A-Za-z0-9])(2160p|1440p|1080p|720p|480p|360p|8K|4K|UHD)(?![A-Za-z0-9])",
    re.IGNORECASE,
)
_RE_SOURCE = re.compile(
    r"(?<![A-Za-z0-9])(WEB-DL|WEBRip|WEB|BluRay|BDRip|BRRip|HDTV|DVDRip|HDRip|REMUX|AMZN|NF|DSNP)(?![A-Za-z0-9])",
    re.IGNORECASE,
)
_RE_TECH = re.compile(
    r"(?<![A-Za-z0-9])(H\.?26[45]|x26[45]|HEVC|AVC|10bit|8bit|60fps|30fps|24fps|"
    r"SDR|HDR10\+?|HDR|DDP|DD\+?|Atmos|AAC|DTS(?:-HD)?|TrueHD|FLAC|AC3|EAC3|"
    r"5\.1|7\.1|2\.0|PROPER|REPACK|COMPLETE|中字|国语|双语|字幕|国配)(?![A-Za-z0-9])",
    re.IGNORECASE,
)

_RE_BRACKET_GROUP = re.compile(r"[\[【]([^\]】]{1,40})[\]】]")
_RE_AT_GROUP = re.compile(r"@([A-Za-z0-9_\-\u4e00-\u9fff]{2,30})\s*$")
_RE_HYPHEN_GROUP = re.compile(r"-([A-Za-z0-9_]{2,30})\s*$")
_RE_CN_TRAILING_EP = re.compile(r"^(.+?[\u4e00-\u9fff])\s*(\d{1,4})$")

_SOURCE_CANON = {
    "web-dl": "WEB-DL",
    "webrip": "WEBRip",
    "web": "WEB-DL",
    "bluray": "BluRay",
    "bdrip": "BDRip",
    "brrip": "BRRip",
    "hdtv": "HDTV",
    "dvdrip": "DVDRip",
    "hdrip": "HDRip",
    "remux": "REMUX",
    "amzn": "WEB-DL",
    "nf": "WEB-DL",
    "dsnp": "WEB-DL",
}

_RES_CANON = {
    "8k": "4320p",
    "4k": "2160p",
    "uhd": "2160p",
}

_CN_DIGITS = {
    "零": 0, "〇": 0, "一": 1, "二": 2, "三": 3, "四": 4,
    "五": 5, "六": 6, "七": 7, "八": 8, "九": 9,
}


def _cn_number(text: str) -> int | None:
    """解析阿拉伯数字或简单中文数字（一~九百九十九）。"""
    text = (text or "").strip()
    if not text:
        return None
    if text.isdigit():
        return int(text)
    if not all(ch in _CN_DIGITS or ch in "十百" for ch in text):
        return None
    total = 0
    current = 0
    for ch in text:
        if ch in _CN_DIGITS:
            current = _CN_DIGITS[ch]
        elif ch == "十":
            total += (current or 1) * 10
            current = 0
        elif ch == "百":
            total += (current or 1) * 100
            current = 0
    return total + current


def _strip_extension(name: str) -> str:
    lower = name.lower()
    for ext in _VIDEO_EXTS:
        if lower.endswith(ext):
            return name[: -len(ext)]
    m = re.search(r"\.[A-Za-z0-9]{2,4}$", name)
    if m and not re.search(r"\d\.\d$", name):
        return name[: m.start()]
    return name


def _clean_title(text: str) -> str:
    text = text.replace(".", " ").replace("_", " ")
    text = re.sub(r"[\s\-–—·]+$", "", text)
    text = re.sub(r"^[\s\-–—·]+", "", text)
    text = re.sub(r"\s+", " ", text).strip()
    text = re.sub(r"[（(\[【]\s*[）)\]】]\s*$", "", text).strip()
    # 去掉切标题时残留的孤括号
    text = text.strip(" []【】()（）")
    text = re.sub(r"[\[【]\s*[\]】]", "", text)
    return re.sub(r"\s+", " ", text).strip()


def parse_filename(name: str) -> ParsedMedia:
    """解析单个文件名（可带扩展名）为 :class:`ParsedMedia`。"""
    raw = str(name or "")
    stem = _strip_extension(raw.strip())

    stem = _RE_TMDB_BRACKET.sub(" ", stem)
    stem = _RE_TMDB_SIMPLE.sub(" ", stem)

    release_group: str | None = None

    m = _RE_AT_GROUP.search(stem)
    if m:
        release_group = m.group(1)
        stem = stem[: m.start()].rstrip(" .-_")

    # 括号组：技术/分辨率/年份类保留内文供后续提取；其余单 token 视为制作组剔除
    def _bracket_repl(m: re.Match) -> str:
        nonlocal release_group
        inner = m.group(1).strip()
        if (
            _RE_RESOLUTION.search(inner)
            or _RE_SOURCE.search(inner)
            or _RE_TECH.search(inner)
            or _RE_YEAR.search(inner)
            or _RE_SXE.search(inner)
            or _RE_CN_EPISODE.search(inner)
        ):
            return f" {inner} "
        if release_group is None and inner:
            release_group = inner
        return " "

    stem = _RE_BRACKET_GROUP.sub(_bracket_repl, stem)

    m = _RE_HYPHEN_GROUP.search(stem)
    if m and m.group(1).upper() not in {"DL", "RIP"} and not re.search(r"WEB$", stem[: m.start()], re.IGNORECASE):
        before = stem[: m.start()]
        if _RE_TECH.search(before) or _RE_SXE.search(before) or _RE_RESOLUTION.search(before) or _RE_SOURCE.search(before) or _RE_YEAR.search(before) or _RE_CN_EPISODE.search(before) or m.group(1).isupper():
            if release_group is None:
                release_group = m.group(1)
            stem = before.rstrip(" .-_")

    season: int | None = None
    episode: int | None = None
    marker_starts: list[int] = []

    def _note(match: re.Match | None) -> None:
        if match is not None:
            marker_starts.append(match.start())

    m = _RE_SXE.search(stem)
    if m:
        season, episode = int(m.group(1)), int(m.group(2))
        _note(m)
    else:
        m = _RE_SEASON_EPISODE.search(stem)
        if m:
            season, episode = int(m.group(1)), int(m.group(2))
            _note(m)
        else:
            m = _RE_CN_SEASON_EPISODE.search(stem)
            if m:
                season = _cn_number(m.group(1))
                episode = _cn_number(m.group(2))
                _note(m)
            else:
                m = _RE_CN_EPISODE.search(stem)
                if m:
                    episode = _cn_number(m.group(1))
                    _note(m)
                    ms = _RE_CN_SEASON.search(stem)
                    if ms:
                        season = _cn_number(ms.group(1))
                        _note(ms)
                else:
                    m = _RE_EP.search(stem) or _RE_E.search(stem)
                    if m:
                        episode = int(m.group(1))
                        _note(m)
                    else:
                        ms = _RE_CN_SEASON.search(stem) or _RE_SEASON_ONLY.search(stem) or _RE_S_ONLY.search(stem)
                        if ms:
                            season = _cn_number(ms.group(1)) if not ms.group(1).isdigit() else int(ms.group(1))
                            _note(ms)

    year: int | None = None
    m = _RE_YEAR_PAREN.search(stem)
    if m:
        year = int(m.group(1))
        _note(m)
    else:
        m = _RE_YEAR.search(stem)
        if m:
            year = int(m.group(1))
            _note(m)

    resolution: str | None = None
    m = _RE_RESOLUTION.search(stem)
    if m:
        resolution = _RES_CANON.get(m.group(1).lower(), m.group(1).lower())
        _note(m)

    source: str | None = None
    m = _RE_SOURCE.search(stem)
    if m:
        source = _SOURCE_CANON.get(m.group(1).lower(), m.group(1))
        _note(m)

    m = _RE_TECH.search(stem)
    if m:
        _note(m)

    if marker_starts:
        cut = min(marker_starts)
        title_part = stem[:cut]
    else:
        title_part = stem
    title = _clean_title(title_part)

    if episode is None and title:
        m = _RE_CN_TRAILING_EP.match(title)
        if m:
            digits = m.group(2)
            num = int(digits)
            is_year_like = len(digits) == 4 and digits[:2] in ("19", "20")
            if not is_year_like and num > 0:
                title = _clean_title(m.group(1))
                episode = num
            elif is_year_like and year is None:
                title = _clean_title(m.group(1))
                year = num

    if episode is not None and season is None:
        season = 1

    if episode is not None or season is not None:
        media_type_hint: str | None = "tv"
    elif year is not None:
        media_type_hint = "movie"
    else:
        media_type_hint = None

    if not title:
        # 兜底：剔除全部已知标记后剩余文本作标题（如年份在标题前的命名）
        rest = stem
        for pattern in (
            _RE_SXE, _RE_SEASON_EPISODE, _RE_CN_SEASON_EPISODE, _RE_CN_EPISODE,
            _RE_EP, _RE_YEAR_PAREN, _RE_YEAR, _RE_RESOLUTION, _RE_SOURCE, _RE_TECH,
        ):
            rest = pattern.sub(" ", rest)
        title = _clean_title(rest) or _clean_title(stem)

    return ParsedMedia(
        title=title,
        year=year,
        season=season,
        episode=episode,
        media_type_hint=media_type_hint,
        resolution=resolution,
        source=source,
        release_group=release_group,
        raw=raw,
    )


def extract_tmdb_hint(path: str) -> dict | None:
    """从路径任意段提取 TMDB 标记。

    支持 ``{tmdb-123456}`` 与 ``{[tmdbid=654321;type=tv;s=1]}``，
    返回 ``{"tmdb_id": int, "media_type": str|None, "season": int|None}``，
    无标记返回 ``None``。
    """
    text = str(path or "")
    m = _RE_TMDB_BRACKET.search(text)
    if m:
        body = m.group(1)
        pairs: dict[str, str] = {}
        for part in body.split(";"):
            if "=" in part:
                k, v = part.split("=", 1)
                pairs[k.strip().lower()] = v.strip()
            elif part.strip().isdigit() and "tmdbid" not in pairs:
                pairs["tmdbid"] = part.strip()
        tmdb_id: int | None = None
        for key in ("tmdbid", "tmdb_id", "id", "tmdb"):
            if key in pairs and pairs[key].isdigit():
                tmdb_id = int(pairs[key])
                break
        if tmdb_id is None:
            digits = re.search(r"\d+", body)
            if digits:
                tmdb_id = int(digits.group(0))
        if tmdb_id is None:
            return None
        media_type = pairs.get("type", "").lower() or None
        if media_type not in ("tv", "movie"):
            media_type = None
        season_raw = pairs.get("s") or pairs.get("season")
        season = int(season_raw) if season_raw and season_raw.isdigit() else None
        return {"tmdb_id": tmdb_id, "media_type": media_type, "season": season}

    m = _RE_TMDB_SIMPLE.search(text)
    if m:
        return {"tmdb_id": int(m.group(1)), "media_type": None, "season": None}
    return None
