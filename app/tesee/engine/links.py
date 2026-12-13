"""分享链接解析：从帖子文本/HTML href 中提取 115、123、光鸭、磁力、ed2k 链接。

要点：
- URL 在中文标点/汉字处截断，尾部 ``# ) ]`` 等杂字符剥除。
- 提取码配对：先取 URL 参数（password/receive_code/pwd/code/passcode/
  accessCode），否则在链接 ±200 字内找最近的“提取码/访问码/密码/code”，
  同行且位于链接之后的优先；两个链接之间的提取码不串配。
- 去重键：``(pan, key)``，磁力用 infohash 小写，光鸭 key 大小写敏感。
- 123 的提取码保持独立字段（拼 ``pwd=`` 不可靠），见 :func:`fold_code_into_url`。
"""

from __future__ import annotations

import re
from dataclasses import dataclass
from urllib.parse import parse_qsl, urlencode, urlsplit, urlunsplit

PAN_115 = "115"
PAN_123 = "123"
PAN_GUANGYA = "guangya"
PAN_MAGNET = "magnet"
PAN_ED2K = "ed2k"
PAN_HDHAVEN = "hdhaven"
PAN_RE0 = "re0"

_CODE_PARAM_NAMES = {
    "password",
    "receive_code",
    "pwd",
    "code",
    "passcode",
    "accesscode",
    "access_code",
    "share_pwd",
    "share_password",
}

_CODE_VALUE_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_-]{2,15}$")
_CODE_TEXT_RE = re.compile(
    # 结尾用 (?![A-Za-z0-9]) 而非 \b：提取码后紧跟汉字时 \b 不成立（汉字算 \w）。
    r"(?:访问码|提取码|密码|access\s*code|share\s*code|code|pwd)\s*[:：=]?\s*([A-Za-z0-9]{4,8})(?![A-Za-z0-9])",
    re.IGNORECASE,
)

_HTTP_TOKEN_RE = re.compile(r"https?://[^\s<>\"'`]+", re.IGNORECASE)
_SCHEMELESS_RE = re.compile(
    r"(?<![\w/.\-])((?:[a-z0-9\-]+\.)*"
    r"(?:115\.com|115cdn\.com|anxia\.com|123pan\.com|123684\.com|123865\.com"
    r"|123912\.com|123yunpan\.com|guangyapan\.com)/s/[^\s<>\"'`]+)",
    re.IGNORECASE,
)
_MAGNET_TOKEN_RE = re.compile(r"magnet:\?[^\s<>\"'`]+", re.IGNORECASE)
_ED2K_TOKEN_RE = re.compile(r"ed2k://[^\s<>\"'`]+", re.IGNORECASE)

_HOST_123_RE = re.compile(r"(123pan|123684|123865|123912|123yun)")

_TRAILING_JUNK = ".,;:!?#)]}>\"'、，。；：！？）】》」』…·*"
_CJK_PUNCT = set("，。、；：！？）】》」』…·《【「『")


@dataclass
class ShareLink:
    """一条解析出的分享链接。``key`` 为分享码/磁力 infohash/ed2k 哈希。"""

    pan: str
    url: str
    key: str
    code: str = ""
    raw: str = ""

    @property
    def dedupe_key(self) -> tuple[str, str]:
        if self.pan in (PAN_MAGNET, PAN_ED2K):
            return (self.pan, self.key.lower())
        return (self.pan, self.key)


# ----------------------------------------------------------------------
# 基础判定
# ----------------------------------------------------------------------
def detect_pan(url: str | None) -> str | None:
    """判断 URL 属于哪个网盘/协议，无法识别返回 ``None``。"""
    if not url:
        return None
    text = str(url).strip()
    lowered = text.lower()
    if lowered.startswith("magnet:"):
        return PAN_MAGNET
    if lowered.startswith("ed2k://"):
        return PAN_ED2K
    host = _host_of(text)
    if not host:
        return None
    if host == "115.com" or host.endswith(".115.com"):
        return PAN_115
    if host == "115cdn.com" or host.endswith(".115cdn.com"):
        return PAN_115
    if host == "anxia.com" or host.endswith(".anxia.com"):
        return PAN_115
    if host == "guangyapan.com" or host.endswith(".guangyapan.com"):
        return PAN_GUANGYA
    if _HOST_123_RE.search(host):
        return PAN_123
    return None


def _host_of(url: str) -> str:
    candidate = url if "://" in url else f"//{url}"
    try:
        return (urlsplit(candidate).hostname or "").lower()
    except ValueError:
        return ""


def _extract_key(pan: str, url: str) -> str:
    if pan == PAN_MAGNET:
        match = re.search(r"xt=urn:btih:([A-Za-z0-9]+)", url, re.IGNORECASE)
        return match.group(1).lower() if match else ""
    if pan == PAN_ED2K:
        parts = url.split("|")
        # ed2k://|file|name|size|hash|/
        if len(parts) >= 5 and re.fullmatch(r"[A-Fa-f0-9]{16,}", parts[4] or ""):
            return parts[4].lower()
        return url.lower()
    try:
        path = urlsplit(url if "://" in url else f"https://{url}").path
    except ValueError:
        return ""
    if pan == PAN_115:
        match = re.search(r"/s/([A-Za-z0-9]+)", path)
    else:
        match = re.search(r"/s/([A-Za-z0-9][A-Za-z0-9_-]*)", path)
    return match.group(1) if match else ""


def _code_from_url(url: str) -> str:
    try:
        query = urlsplit(url if "://" in url else f"https://{url}").query
    except ValueError:
        return ""
    for name, value in parse_qsl(query, keep_blank_values=True):
        if name.lower() in _CODE_PARAM_NAMES and _CODE_VALUE_RE.match(value or ""):
            return value
    return ""


# ----------------------------------------------------------------------
# URL 清洗与归一
# ----------------------------------------------------------------------
def _truncate_at_cjk(token: str) -> str:
    for idx, ch in enumerate(token):
        if ord(ch) >= 0x2E80:  # CJK 部首及之后（含汉字与全角标点）
            return token[:idx]
    return token


def _clean_http_token(token: str) -> str:
    token = _truncate_at_cjk(token)
    token = token.split("|", 1)[0]
    return token.rstrip(_TRAILING_JUNK)


def _clean_ed2k_token(token: str) -> str:
    for idx, ch in enumerate(token):
        if ch in _CJK_PUNCT:
            token = token[:idx]
            break
    return token.rstrip(_TRAILING_JUNK)


def _normalize_url(pan: str, token: str) -> str:
    if pan in (PAN_MAGNET, PAN_ED2K):
        return token
    url = token if "://" in token else f"https://{token}"
    try:
        parts = urlsplit(url)
    except ValueError:
        return url
    netloc = parts.netloc.lower()
    return urlunsplit((parts.scheme.lower(), netloc, parts.path, parts.query, ""))


def make_share_link(url: str, code: str = "", raw: str = "") -> ShareLink | None:
    """把单个 URL 归一成 :class:`ShareLink`；不是分享链接返回 ``None``。"""
    if not url:
        return None
    pan = detect_pan(url)
    if pan is None:
        return None
    if pan == PAN_ED2K:
        cleaned = _clean_ed2k_token(url.strip())
    else:
        cleaned = _clean_http_token(url.strip())
    normalized = _normalize_url(pan, cleaned)
    key = _extract_key(pan, normalized)
    if not key:
        return None
    final_code = code or _code_from_url(normalized)
    return ShareLink(pan=pan, url=normalized, key=key, code=final_code, raw=raw or url)


def fold_code_into_url(link: ShareLink) -> str:
    """把提取码折进 URL（便于直接打开/落库展示）。

    - 115：写入 ``password=`` 参数；
    - 光鸭：写入 ``code=`` 参数；
    - 123：原样返回——123 提取码需在转存请求里单独提交，拼 ``pwd=``
      并不可靠，故保留在 :attr:`ShareLink.code` 由客户端处理；
    - 磁力/ed2k：原样返回。
    """
    if not link.code or link.pan in (PAN_MAGNET, PAN_ED2K, PAN_123):
        return link.url
    param = "password" if link.pan == PAN_115 else "code"
    try:
        parts = urlsplit(link.url)
    except ValueError:
        return link.url
    pairs = [(k, v) for k, v in parse_qsl(parts.query, keep_blank_values=True) if k.lower() != param]
    pairs.append((param, link.code))
    return urlunsplit((parts.scheme, parts.netloc, parts.path, urlencode(pairs), parts.fragment))


# ----------------------------------------------------------------------
# 提取码配对
# ----------------------------------------------------------------------
def extract_access_code(text: str | None) -> str:
    """取文本中第一个“提取码/访问码/密码/code”后的码，无则 ``""``。"""
    if not text:
        return ""
    match = _CODE_TEXT_RE.search(str(text))
    return match.group(1) if match else ""


def _pair_code(
    text: str,
    span: tuple[int, int],
    all_spans: list[tuple[int, int]],
) -> str:
    start, end = span
    window_start = max(0, start - 200)
    window_end = min(len(text), end + 200)
    best_code = ""
    best_score: float | None = None
    for match in _CODE_TEXT_RE.finditer(text, window_start, window_end):
        cs, ce = match.start(), match.end()
        if any(cs < other_end and ce > other_start for other_start, other_end in all_spans):
            continue  # 落在某个链接内部（多半是 URL 参数，已另行处理）
        if ce <= start:
            dist = start - ce
            after = False
            between = text[ce:start]
        elif cs >= end:
            dist = cs - end
            after = True
            between = text[end:cs]
        else:
            continue
        if dist > 200:
            continue
        score = float(dist)
        if not after:
            score += 50
        else:
            score -= 100
        if "\n" not in between:
            score -= 200  # 同行优先
        # 另一个链接夹在提取码与本链接之间：多半不属于本链接。
        for other_start, other_end in all_spans:
            if (other_start, other_end) == span:
                continue
            if after and end <= other_start and other_end <= cs:
                score += 500
            if not after and ce <= other_start and other_end <= start:
                score += 500
        if best_score is None or score < best_score:
            best_score = score
            best_code = match.group(1)
    return best_code


# ----------------------------------------------------------------------
# 主解析
# ----------------------------------------------------------------------
def _collect_candidates(text: str) -> list[tuple[str, tuple[int, int] | None, str]]:
    """收集 (token, span, kind) 候选，按出现位置排序。"""
    found: list[tuple[int, str, tuple[int, int], str]] = []
    http_spans: list[tuple[int, int]] = []

    for match in _MAGNET_TOKEN_RE.finditer(text):
        found.append((match.start(), match.group(0), (match.start(), match.end()), PAN_MAGNET))
    for match in _ED2K_TOKEN_RE.finditer(text):
        found.append((match.start(), match.group(0), (match.start(), match.end()), PAN_ED2K))
    for match in _HTTP_TOKEN_RE.finditer(text):
        http_spans.append((match.start(), match.end()))
        found.append((match.start(), match.group(0), (match.start(), match.end()), "http"))
    for match in _SCHEMELESS_RE.finditer(text):
        span = (match.start(), match.end())
        if any(span[0] < hs[1] and span[1] > hs[0] for hs in http_spans):
            continue
        found.append((match.start(), match.group(1), span, "http"))

    found.sort(key=lambda item: item[0])
    return [(token, span, kind) for _, token, span, kind in found]


def parse_share_links(text: str | None, hrefs: list[str] | None = None) -> list[ShareLink]:
    """从帖子文本（及可选的 HTML href 列表）解析全部并去重分享链接。

    返回顺序为首次出现顺序（文本中的链接在前，href 独有的在后）。
    """
    body = "" if text is None else str(text)
    candidates = _collect_candidates(body)
    # 有效 span 按清洗后 token 长度计算：URL 后紧跟中文标点+提取码（无空格）时，
    # 原始 token 会把提取码一并吞掉，需用截断后的终点做配对。
    effective: list[tuple[str, tuple[int, int] | None, str]] = []
    for token, span, kind in candidates:
        cleaned = _clean_ed2k_token(token) if kind == PAN_ED2K else _clean_http_token(token)
        eff_span = (span[0], span[0] + len(cleaned)) if span is not None else None
        effective.append((cleaned, eff_span, kind))
    spans = [span for _, span, _ in effective if span is not None]

    results: dict[tuple[str, str], ShareLink] = {}
    order: list[tuple[str, str]] = []

    def _add(link: ShareLink | None) -> None:
        if link is None:
            return
        key = link.dedupe_key
        if key in results:
            existing = results[key]
            if not existing.code and link.code:
                existing.code = link.code
            return
        results[key] = link
        order.append(key)

    for cleaned, span, kind in effective:
        link = make_share_link(cleaned, raw=cleaned)
        if link is None:
            continue
        if not link.code and link.pan not in (PAN_MAGNET, PAN_ED2K) and span is not None:
            link.code = _pair_code(body, span, spans)
        _add(link)

    for href in hrefs or []:
        if not href:
            continue
        cleaned = _clean_http_token(str(href).strip())
        link = make_share_link(cleaned, raw=str(href))
        if link is None:
            continue
        if not link.code and link.pan not in (PAN_MAGNET, PAN_ED2K):
            pos = body.find(cleaned)
            if pos >= 0:
                link.code = _pair_code(body, (pos, pos + len(cleaned)), spans)
        _add(link)

    return [results[key] for key in order]


# ----------------------------------------------------------------------
# HDHaven（积分资源站）直达目标识别
# ----------------------------------------------------------------------
_SLUG_UUID_RE = re.compile(
    r"[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}")
_SLUG_IMP_RE = re.compile(r"imp-[0-9a-fA-F]{16,64}")
_SLUG_HEX32_RE = re.compile(r"(?<![0-9a-fA-F])[0-9a-fA-F]{32}(?![0-9a-fA-F])")
_SLUG_TOKEN_RE = re.compile(
    r"^(?:[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}"
    r"|[0-9a-fA-F]{32}|imp-[0-9a-fA-F]{16,64})$")


def canonical_hdhaven_slug(slug: str) -> str:
    """32 位无连字符 hex 是 UUID slug 的紧凑形式，规范化为带连字符。

    HDHaven 资源页 URL 里两种形式都出现过；紧凑形式直接查询会被
    上游判「资源不存在」，曾因此误报链接失效（2026-12-12）。
    """
    value = str(slug or "").strip()
    if re.fullmatch(r"[0-9a-fA-F]{32}", value):
        v = value.lower()
        return f"{v[:8]}-{v[8:12]}-{v[12:16]}-{v[16:20]}-{v[20:]}"
    return value
_TMDB_ID_RE = re.compile(r"TMDB\s*(?:ID)?\s*[:：#]?\s*(\d{3,})", re.IGNORECASE)
_TITLE_BOOK_RE = re.compile(r"《([^》]{1,60})》")
_QUALITY_TOKEN_RE = re.compile(
    r"2160p|1080p|720p|4K|REMUX|HDR(?:10\+?)?|杜比视界|Dolby\s*Vision|HEVC|H\.?265|DTS",
    re.IGNORECASE)
_HD_HAVEN_HOST_RE = re.compile(r"(?:^|\.)hdhaven\.com$", re.IGNORECASE)


@dataclass
class HDHavenTarget:
    """一个 HDHaven 直达转存目标（slug 直达或 TMDB 帖子文本）。"""

    slug: str = ""
    tmdb_id: str = ""
    pan_pref: str = ""          # guangya / p115 / ""（无偏好）
    title_hint: str = ""
    media_type_hint: str = ""   # movie / tv / ""
    quality_hints: tuple[str, ...] = ()
    raw: str = ""
    kind: str = PAN_HDHAVEN

    @property
    def dedupe_key(self) -> tuple[str, str]:
        if self.slug:
            return (PAN_HDHAVEN, self.slug.lower())
        return (PAN_HDHAVEN, f"tmdb:{self.tmdb_id}:{self.pan_pref}")


def _slug_from_text(fragment: str) -> str:
    match = (_SLUG_IMP_RE.search(fragment) or _SLUG_UUID_RE.search(fragment)
             or _SLUG_HEX32_RE.search(fragment))
    return canonical_hdhaven_slug(match.group(0)) if match else ""


def _slug_from_hdhaven_url(url: str) -> str:
    """从 HDHaven URL 的路径/查询中宽容提取 slug 候选。"""
    try:
        parts = urlsplit(url if "://" in url else f"https://{url}")
    except ValueError:
        return ""
    slug = _slug_from_text(parts.path) or _slug_from_text(parts.query)
    if slug:
        return slug
    for name, value in parse_qsl(parts.query, keep_blank_values=True):
        if name.lower() in ("slug", "id", "resource", "resource_id") and value:
            return canonical_hdhaven_slug(value.strip())
    segments = [s for s in parts.path.split("/") if s]
    if segments:
        last = segments[-1]
        if re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_-]{7,}", last) and last.lower() not in (
                "resources", "resource", "posts", "post", "detail", "index"):
            return canonical_hdhaven_slug(last)
    return ""


def _pan_pref_from_text(text: str) -> str:
    """帖子文本里的网盘偏好：以最先出现的网盘提示为准。"""
    hits: list[tuple[int, str]] = []
    idx = text.find("光鸭")
    if idx >= 0:
        hits.append((idx, PAN_GUANGYA))
    match = re.search(r"(?<![0-9A-Za-z])115(?![0-9])", text)
    if match:
        hits.append((match.start(), "p115"))
    if not hits:
        return ""
    hits.sort()
    return hits[0][1]


def _media_type_from_text(text: str) -> str:
    if re.search(r"S\d{1,2}E\d{1,3}|剧集|电视剧|国产剧|欧美剧|韩剧|日剧|动漫|综艺", text):
        return "tv"
    if "电影" in text:
        return "movie"
    return ""


def _title_hint_from_text(text: str) -> str:
    match = _TITLE_BOOK_RE.search(text)
    if match:
        return match.group(1).strip()
    # 形如「[欧美电影 · 光鸭网盘]《自由之声》 (2023)」已由书名号覆盖；
    # 兜底取首行里括号/标签之后、年份之前的片段。
    first = (text.strip().splitlines() or [""])[0]
    first = re.sub(r"^\[[^\]]*\]\s*", "", first)
    first = re.split(r"[（(]\d{4}[)）]", first)[0].strip(" ·-—")
    return first[:60] if first and "TMDB" not in first.upper() else ""


def _quality_hints_from_text(text: str) -> tuple[str, ...]:
    seen: list[str] = []
    for match in _QUALITY_TOKEN_RE.finditer(text):
        token = match.group(0).upper().replace(" ", "")
        if token not in seen:
            seen.append(token)
    return tuple(seen)


def parse_hdhaven_targets(
    text: str | None, hrefs: list[str] | None = None
) -> list[HDHavenTarget]:
    """识别 HDHaven 资源页 URL / 裸 slug / 帖子文本，产出直达目标。

    与 :func:`parse_share_links` 并列使用：直达分享链接仍走原解析，
    本函数只认 HDHaven 目标（slug 或 TMDB 帖子）。
    """
    body = "" if text is None else str(text)
    results: dict[tuple[str, str], HDHavenTarget] = {}
    order: list[tuple[str, str]] = []

    def _add(target: HDHavenTarget) -> None:
        key = target.dedupe_key
        if key in results:
            existing = results[key]
            for field in ("pan_pref", "title_hint", "media_type_hint"):
                if not getattr(existing, field) and getattr(target, field):
                    setattr(existing, field, getattr(target, field))
            if not existing.quality_hints and target.quality_hints:
                existing.quality_hints = target.quality_hints
            return
        results[key] = target
        order.append(key)

    pan_pref = _pan_pref_from_text(body)
    media_hint = _media_type_from_text(body)
    quality = _quality_hints_from_text(body)
    title_hint = _title_hint_from_text(body)

    # a. HDHaven 资源页 URL（正文与 href）
    urls: list[str] = [m.group(0) for m in _HTTP_TOKEN_RE.finditer(body)]
    urls += [str(h) for h in (hrefs or []) if h]
    for raw_url in urls:
        cleaned = _clean_http_token(raw_url.strip())
        host = _host_of(cleaned)
        if not host or not _HD_HAVEN_HOST_RE.search(host):
            continue
        slug = _slug_from_hdhaven_url(cleaned)
        if slug:
            _add(HDHavenTarget(
                slug=slug, pan_pref=pan_pref, title_hint=title_hint,
                media_type_hint=media_hint, quality_hints=quality, raw=cleaned))

    # c. 裸 slug（整段或独立 token）
    for token in re.split(r"\s+", body.strip()):
        token = token.strip(_TRAILING_JUNK)
        if token and _SLUG_TOKEN_RE.match(token):
            _add(HDHavenTarget(
                slug=canonical_hdhaven_slug(token), pan_pref=pan_pref, title_hint=title_hint,
                media_type_hint=media_hint, quality_hints=quality, raw=token))

    # b. 帖子文本：TMDB id + 网盘/标题提示
    tmdb_match = _TMDB_ID_RE.search(body)
    if tmdb_match:
        _add(HDHavenTarget(
            tmdb_id=tmdb_match.group(1), pan_pref=pan_pref,
            title_hint=title_hint, media_type_hint=media_hint,
            quality_hints=quality, raw=body.strip()[:500]))

    return [results[key] for key in order]


# ----------------------------------------------------------------------
# RE0（影巢）直达目标识别
# ----------------------------------------------------------------------
_RE0_HOST_RE = re.compile(r"(?:^|\.)re0\.me$", re.IGNORECASE)
_RE0_SLUG_RE = re.compile(r"^[0-9a-fA-F]{32}$")
_RE0_DISK_PAN = {
    "115": "p115",
    "p115": "p115",
    "123": "p123",
    "p123": "p123",
    "guangya": PAN_GUANGYA,
    "gy": PAN_GUANGYA,
    "quark": "quark",
    "xunlei": "xunlei",
    "baidu": "baidu",
    "189": "189",
}


@dataclass
class Re0Target:
    """一个影巢直达转存目标（资源 slug / 媒体页 id / TMDB 帖子文本）。"""

    slug: str = ""
    media_slug: str = ""
    tmdb_id: str = ""
    pan_pref: str = ""
    title_hint: str = ""
    media_type_hint: str = ""
    quality_hints: tuple[str, ...] = ()
    raw: str = ""
    kind: str = PAN_RE0

    @property
    def dedupe_key(self) -> tuple[str, str]:
        if self.slug:
            return (PAN_RE0, self.slug.lower())
        if self.media_slug:
            return (PAN_RE0, f"media:{self.media_slug.lower()}:{self.pan_pref}")
        return (PAN_RE0, f"tmdb:{self.tmdb_id}:{self.pan_pref}")


def _re0_pan_pref_from_text(text: str) -> str:
    hits: list[tuple[int, str]] = []
    for token, pan in (("光鸭", PAN_GUANGYA), ("夸克", "quark"), ("迅雷", "xunlei"),
                       ("百度", "baidu"), ("天翼", "189")):
        idx = text.find(token)
        if idx >= 0:
            hits.append((idx, pan))
    for pattern, pan in ((r"(?<![0-9A-Za-z])115(?![0-9])", "p115"),
                         (r"(?<![0-9A-Za-z])123(?![0-9])", "p123"),
                         (r"quark", "quark"), (r"xunlei", "xunlei"), (r"baidu", "baidu")):
        match = re.search(pattern, text, re.IGNORECASE)
        if match:
            hits.append((match.start(), pan))
    if not hits:
        return ""
    hits.sort()
    return hits[0][1]


def _re0_target_from_url(url: str, pan_pref: str, title_hint: str,
                         media_hint: str, quality: tuple[str, ...]) -> Re0Target | None:
    try:
        parts = urlsplit(url if "://" in url else f"https://{url}")
    except ValueError:
        return None
    segments = [s for s in parts.path.split("/") if s]
    query = dict(parse_qsl(parts.query, keep_blank_values=True))
    if len(segments) >= 3 and segments[0].lower() == "resource":
        disk = segments[1].lower()
        slug = segments[2]
        return Re0Target(
            slug=slug, pan_pref=_RE0_DISK_PAN.get(disk, pan_pref),
            title_hint=title_hint, media_type_hint=media_hint,
            quality_hints=quality, raw=url)
    if len(segments) >= 2 and segments[0].lower() in ("resource", "resources"):
        return Re0Target(
            slug=segments[1], pan_pref=pan_pref, title_hint=title_hint,
            media_type_hint=media_hint, quality_hints=quality, raw=url)
    if len(segments) >= 2 and segments[0].lower() in ("tv", "movie"):
        return Re0Target(
            media_slug=segments[1], pan_pref=pan_pref, title_hint=title_hint,
            media_type_hint=segments[0].lower(), quality_hints=quality, raw=url)
    if len(segments) >= 3 and segments[0].lower() == "tmdb" and segments[1].lower() in ("tv", "movie"):
        return Re0Target(
            tmdb_id=segments[2], pan_pref=pan_pref, title_hint=title_hint,
            media_type_hint=segments[1].lower(), quality_hints=quality, raw=url)
    for name in ("slug", "resource_id", "resource", "id"):
        value = str(query.get(name) or "").strip()
        if value and _RE0_SLUG_RE.match(value):
            return Re0Target(
                slug=value, pan_pref=pan_pref, title_hint=title_hint,
                media_type_hint=media_hint, quality_hints=quality, raw=url)
    tmdb_value = str(query.get("tmdb_id") or query.get("tmdb") or "").strip()
    if tmdb_value.isdigit():
        return Re0Target(
            tmdb_id=tmdb_value, pan_pref=pan_pref, title_hint=title_hint,
            media_type_hint=media_hint, quality_hints=quality, raw=url)
    return None


def parse_re0_targets(
    text: str | None, hrefs: list[str] | None = None
) -> list[Re0Target]:
    """识别影巢资源页/媒体页/TMDB 链接与裸 slug，产出直达目标。"""
    body = "" if text is None else str(text)
    results: dict[tuple[str, str], Re0Target] = {}
    order: list[tuple[str, str]] = []

    def _add(target: Re0Target | None) -> None:
        if target is None:
            return
        key = target.dedupe_key
        if key in results:
            existing = results[key]
            for field in ("pan_pref", "title_hint", "media_type_hint"):
                if not getattr(existing, field) and getattr(target, field):
                    setattr(existing, field, getattr(target, field))
            if not existing.quality_hints and target.quality_hints:
                existing.quality_hints = target.quality_hints
            return
        results[key] = target
        order.append(key)

    pan_pref = _re0_pan_pref_from_text(body)
    media_hint = _media_type_from_text(body)
    quality = _quality_hints_from_text(body)
    title_hint = _title_hint_from_text(body)

    urls: list[str] = [m.group(0) for m in _HTTP_TOKEN_RE.finditer(body)]
    urls += [str(h) for h in (hrefs or []) if h]
    for raw_url in urls:
        cleaned = _clean_http_token(raw_url.strip())
        host = _host_of(cleaned)
        if not host or not _RE0_HOST_RE.search(host):
            continue
        _add(_re0_target_from_url(cleaned, pan_pref, title_hint, media_hint, quality))

    for token in re.split(r"\s+", body.strip()):
        token = token.strip("，。；：、）】》」』…·*\"'")
        if token and _RE0_SLUG_RE.match(token):
            _add(Re0Target(
                slug=token, pan_pref=pan_pref, title_hint=title_hint,
                media_type_hint=media_hint, quality_hints=quality, raw=token))

    if "影巢" in body or "re0" in body.lower():
        tmdb_match = _TMDB_ID_RE.search(body)
        if tmdb_match:
            _add(Re0Target(
                tmdb_id=tmdb_match.group(1), pan_pref=pan_pref,
                title_hint=title_hint, media_type_hint=media_hint,
                quality_hints=quality, raw=body.strip()[:500]))

    return [results[key] for key in order]
