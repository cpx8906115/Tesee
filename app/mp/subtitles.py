"""字幕补全：缺字幕扫描、字幕源匹配下载、落盘与每日自动补全。

字幕源取舍（详见 DESIGN「Discovery, subtitles, downloads, assistant」一节）：
- 已实现 OpenSubtitles：官方 REST API，按 tmdb_id + 季集精确检索，
  搜索只需用户自备 Api-Key；下载端点需要账号令牌，可在设置页另填
  OpenSubtitles 用户名/密码（加密存储），未填时下载失败会明确记录原因。
- 射手网（assrt）留接口占位：其公开接口以文件哈希匹配为主，云盘
  FUSE 路径下逐文件取哈希成本高且需站点令牌，本期不实现，
  :class:`ShooterProvider` 仅占位并给出明确错误。

缺字幕判定：Emby 条目 MediaStreams 字幕轨语言 + 媒体目录旁挂字幕
（.srt/.ass/.ssa/.vtt）双路检测；STRM 条目先解析 .strm 内容得到真实
媒体路径再检测/落盘。落盘失败（云盘 FUSE 只读等）记录原因，不中断整批。
"""

from __future__ import annotations

import asyncio
import difflib
import os
import re
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Protocol

import httpx

from . import models
from .common import normalize_title, sget, sget_bool, sget_float, sget_int, sget_secret, tg_notify
from .emby import tmdb_id_of

SUBTITLE_EXTS = {".srt", ".ass", ".ssa", ".vtt", ".sup"}

_LANG_ALIASES = {
    "zh-cn": "zh-CN", "zh_cn": "zh-CN", "zh": "zh-CN", "chi": "zh-CN",
    "zho": "zh-CN", "chs": "zh-CN", "sc": "zh-CN", "cn": "zh-CN",
    "simplified": "zh-CN", "简体": "zh-CN", "简中": "zh-CN",
    "zh-tw": "zh-TW", "zh_tw": "zh-TW", "cht": "zh-TW", "tc": "zh-TW",
    "traditional": "zh-TW", "繁体": "zh-TW", "繁中": "zh-TW",
    "en": "en", "eng": "en", "english": "en",
    "ja": "ja", "jpn": "ja", "ko": "ko", "kor": "ko",
}
# 落盘文件语言后缀（Emby 识别口径）
_LANG_SUFFIX = {"zh-CN": "chi", "zh-TW": "cht", "en": "eng", "ja": "jpn", "ko": "kor"}


def normalize_language(raw: Any) -> str:
    text = str(raw or "").strip().lower()
    if not text:
        return ""
    return _LANG_ALIASES.get(text, text)


def desired_languages(settings: Any) -> list[str]:
    raw = sget(settings, "subtitle_languages", "zh-CN,zh-TW,en")
    langs = [normalize_language(p) for p in re.split(r"[,，\s]+", raw) if p.strip()]
    return [lang for lang in langs if lang] or ["zh-CN"]


# ---------------------------------------------------------------------------
# 媒体路径与字幕轨检测
# ---------------------------------------------------------------------------

def resolve_media_path(item: dict) -> str:
    """由 Emby 条目 Path 推导真实媒体路径：.strm 解析内容首行，其余原样。"""
    path = str(item.get("Path") or "")
    if not path:
        for source in item.get("MediaSources") or []:
            if isinstance(source, dict) and source.get("Path"):
                path = str(source["Path"])
                break
    if path.lower().endswith(".strm"):
        try:
            content = Path(path).read_text(encoding="utf-8", errors="ignore").strip()
            first = content.splitlines()[0].strip() if content else ""
            return first or path
        except OSError:
            return path
    return path


def embedded_subtitle_languages(item: dict) -> list[str]:
    """条目内嵌字幕轨语言（MediaStreams 中 Type=Subtitle）。"""
    streams: list[dict] = []
    streams.extend(s for s in item.get("MediaStreams") or [] if isinstance(s, dict))
    for source in item.get("MediaSources") or []:
        if isinstance(source, dict):
            streams.extend(s for s in source.get("MediaStreams") or [] if isinstance(s, dict))
    langs: list[str] = []
    for stream in streams:
        if str(stream.get("Type") or "") != "Subtitle":
            continue
        lang = normalize_language(stream.get("Language") or stream.get("DisplayLanguage"))
        if lang and lang not in langs:
            langs.append(lang)
    return langs


def sidecar_subtitles(media_path: str) -> list[tuple[str, str]]:
    """媒体同目录旁挂字幕：返回 [(文件路径, 归一化语言或 'unknown')]。"""
    if not media_path:
        return []
    media = Path(media_path)
    if media.suffix.lower() == ".strm":
        return []
    try:
        entries = list(os.scandir(media.parent))
    except OSError:
        return []
    stem = media.stem
    found: list[tuple[str, str]] = []
    for entry in entries:
        try:
            if not entry.is_file():
                continue
        except OSError:
            continue
        name = entry.name
        suffix = Path(name).suffix.lower()
        if suffix not in SUBTITLE_EXTS:
            continue
        base = name[: -len(suffix)]
        if base == stem:
            found.append((entry.path, "unknown"))
        elif base.startswith(stem + "."):
            token = base[len(stem) + 1:]
            found.append((entry.path, normalize_language(token) or "unknown"))
    return found


@dataclass
class MissingItem:
    item_id: str
    item_type: str
    title: str
    series_title: str = ""
    season: int | None = None
    episode: int | None = None
    tmdb_id: str = ""
    media_path: str = ""
    present_langs: list[str] = field(default_factory=list)
    missing_langs: list[str] = field(default_factory=list)
    has_sidecar: bool = False

    def to_dict(self) -> dict:
        return {
            "item_id": self.item_id,
            "item_type": self.item_type,
            "title": self.title,
            "series_title": self.series_title,
            "season": self.season,
            "episode": self.episode,
            "tmdb_id": self.tmdb_id,
            "media_path": self.media_path,
            "present_langs": list(self.present_langs),
            "missing_langs": list(self.missing_langs),
            "has_sidecar": self.has_sidecar,
        }


def analyze_item(item: dict, wanted: list[str]) -> MissingItem | None:
    """判定单个 Emby 条目是否缺首选语言字幕；不缺返回 None（纯函数）。"""
    media_path = resolve_media_path(item)
    present = embedded_subtitle_languages(item)
    sidecars = sidecar_subtitles(media_path)
    has_unknown_sidecar = any(lang == "unknown" for _, lang in sidecars)
    for _, lang in sidecars:
        if lang != "unknown" and lang not in present:
            present.append(lang)
    missing = [lang for lang in wanted if lang not in present]
    preferred = wanted[0] if wanted else "zh-CN"
    if preferred in present or has_unknown_sidecar:
        return None
    season = item.get("ParentIndexNumber")
    episode = item.get("IndexNumber")
    return MissingItem(
        item_id=str(item.get("Id") or ""),
        item_type=str(item.get("Type") or ""),
        title=str(item.get("Name") or ""),
        series_title=str(item.get("SeriesName") or ""),
        season=int(season) if season is not None else None,
        episode=int(episode) if episode is not None else None,
        tmdb_id=tmdb_id_of(item),
        media_path=media_path,
        present_langs=present,
        missing_langs=missing,
        has_sidecar=bool(sidecars),
    )


async def scan_missing_subtitles(db: Any, emby: Any, settings: Any) -> dict:
    """扫描 Emby 电影/剧集条目，生成缺字幕清单并落库缓存。"""
    wanted = desired_languages(settings)
    items = await emby.items(
        "Movie,Episode",
        fields="ProviderIds,Path,MediaSources,ProductionYear",
    )
    missing: list[MissingItem] = []
    for item in items:
        result = analyze_item(item, wanted)
        if result is not None and result.item_id:
            missing.append(result)
    models.replace_subtitle_missing(db, [m.to_dict() for m in missing])
    return {"scanned": len(items), "missing": len(missing), "languages": wanted}


# ---------------------------------------------------------------------------
# 字幕源
# ---------------------------------------------------------------------------

class SubtitleError(Exception):
    """字幕源错误（消息不含凭据）。"""


@dataclass
class SubtitleQuery:
    title: str
    media_type: str = "movie"  # movie / episode
    tmdb_id: str = ""
    season: int | None = None
    episode: int | None = None
    languages: list[str] = field(default_factory=lambda: ["zh-CN"])


@dataclass
class SubtitleCandidate:
    provider: str
    file_id: str
    language: str
    release: str = ""
    feature_title: str = ""
    season: int | None = None
    episode: int | None = None
    download_count: int = 0
    file_name: str = ""


class SubtitleProvider(Protocol):
    name: str

    async def search(self, query: SubtitleQuery) -> list[SubtitleCandidate]:
        ...

    async def download(self, candidate: SubtitleCandidate) -> bytes:
        ...


_SE_RE = re.compile(r"[Ss](\d{1,2})[Ee](\d{1,3})")


def parse_season_episode(text: str) -> tuple[int | None, int | None]:
    match = _SE_RE.search(str(text or ""))
    if not match:
        return None, None
    return int(match.group(1)), int(match.group(2))


def score_candidate(candidate: SubtitleCandidate, query: SubtitleQuery) -> float | None:
    """匹配打分：季集精确 + 标题相似度 + 语言优先级；不合格返回 None。"""
    language = normalize_language(candidate.language)
    if language not in query.languages:
        return None
    score = 0.0
    cand_season, cand_episode = candidate.season, candidate.episode
    if cand_episode is None:
        cand_season, cand_episode = parse_season_episode(
            f"{candidate.release} {candidate.file_name}"
        )
    if query.episode is not None:
        if cand_episode is not None and cand_episode != query.episode:
            return None
        if query.season is not None and cand_season is not None and cand_season != query.season:
            return None
        if cand_episode == query.episode:
            score += 50.0
        else:
            score -= 10.0
    target = normalize_title(query.title)
    best_sim = 0.0
    for text in (candidate.feature_title, candidate.release, candidate.file_name):
        cand = normalize_title(text)
        if not cand or not target:
            continue
        if cand == target:
            best_sim = 1.0
            break
        ratio = difflib.SequenceMatcher(None, target, cand).ratio()
        if target in cand or cand in target:
            ratio = max(ratio, 0.8)
        best_sim = max(best_sim, ratio)
    score += 30.0 * best_sim
    lang_index = query.languages.index(language)
    score += (len(query.languages) - lang_index) * 5.0
    score += min(candidate.download_count, 1000) / 1000.0
    return score


def pick_best_candidate(
    candidates: list[SubtitleCandidate], query: SubtitleQuery
) -> SubtitleCandidate | None:
    scored = [
        (score, cand)
        for cand in candidates
        if (score := score_candidate(cand, query)) is not None
    ]
    if not scored:
        return None
    scored.sort(key=lambda pair: pair[0], reverse=True)
    return scored[0][1]


class OpenSubtitlesProvider:
    """OpenSubtitles 官方 API（api.opensubtitles.com/api/v1）。"""

    name = "opensubtitles"
    BASE = "https://api.opensubtitles.com/api/v1"

    def __init__(
        self,
        api_key: str,
        username: str = "",
        password: str = "",
        client: httpx.AsyncClient | None = None,
        base_url: str = BASE,
        user_agent: str = "Tesee v1.0",
    ) -> None:
        self.api_key = (api_key or "").strip()
        self.username = (username or "").strip()
        self._password = password or ""
        self._client = client
        self.base_url = (base_url or self.BASE).rstrip("/")
        self.user_agent = user_agent
        self._token = ""

    @classmethod
    def from_settings(cls, settings: Any, client: httpx.AsyncClient | None = None) -> "OpenSubtitlesProvider":
        return cls(
            sget_secret(settings, "opensubtitles_api_key"),
            username=sget(settings, "opensubtitles_username", ""),
            password=sget_secret(settings, "opensubtitles_password"),
            client=client,
        )

    def _headers(self, auth: bool = False) -> dict[str, str]:
        headers = {
            "Api-Key": self.api_key,
            "User-Agent": self.user_agent,
            "Accept": "application/json",
        }
        if auth and self._token:
            headers["Authorization"] = f"Bearer {self._token}"
        return headers

    async def _request(
        self, method: str, path: str, *, params: dict | None = None,
        json_body: dict | None = None, auth: bool = False,
    ) -> httpx.Response:
        if not self.api_key:
            raise SubtitleError("OpenSubtitles API Key 尚未配置")
        url = f"{self.base_url}{path}"
        try:
            if self._client is not None:
                return await self._client.request(
                    method, url, params=params or {}, json=json_body,
                    headers=self._headers(auth=auth),
                )
            from ..http_pool import get_shared_client

            client = get_shared_client("mp-subtitles", timeout=20.0)
            return await client.request(
                method, url, params=params or {}, json=json_body,
                headers=self._headers(auth=auth), timeout=20.0,
            )
        except httpx.HTTPError:
            raise SubtitleError("OpenSubtitles 网络请求失败") from None

    async def _login(self) -> None:
        if self._token or not self.username or not self._password:
            return
        resp = await self._request(
            "POST", "/login",
            json_body={"username": self.username, "password": self._password},
        )
        if resp.status_code >= 400:
            raise SubtitleError("OpenSubtitles 登录失败，请检查用户名/密码")
        try:
            self._token = str((resp.json() or {}).get("token") or "")
        except ValueError:
            self._token = ""

    async def search(self, query: SubtitleQuery) -> list[SubtitleCandidate]:
        params: dict[str, Any] = {
            "query": query.title,
            "languages": ",".join(lang.lower() for lang in query.languages),
        }
        if query.tmdb_id:
            params["tmdb_id"] = query.tmdb_id
        if query.season is not None:
            params["season_number"] = query.season
        if query.episode is not None:
            params["episode_number"] = query.episode
        resp = await self._request("GET", "/subtitles", params=params)
        if resp.status_code >= 400:
            raise SubtitleError(f"OpenSubtitles 搜索失败（HTTP {resp.status_code}）")
        try:
            data = resp.json()
        except ValueError:
            raise SubtitleError("OpenSubtitles 返回了非 JSON 响应") from None
        candidates: list[SubtitleCandidate] = []
        for entry in (data or {}).get("data") or []:
            if not isinstance(entry, dict):
                continue
            attrs = entry.get("attributes") or {}
            feature = attrs.get("feature_details") or {}
            files = attrs.get("files") or []
            if not files:
                continue
            first_file = files[0] if isinstance(files[0], dict) else {}
            season = feature.get("season_number")
            episode = feature.get("episode_number")
            candidates.append(
                SubtitleCandidate(
                    provider=self.name,
                    file_id=str(first_file.get("file_id") or ""),
                    language=str(attrs.get("language") or ""),
                    release=str(attrs.get("release") or ""),
                    feature_title=str(feature.get("title") or feature.get("movie_name") or ""),
                    season=int(season) if season not in (None, "") else None,
                    episode=int(episode) if episode not in (None, "") else None,
                    download_count=int(attrs.get("download_count") or 0),
                    file_name=str(first_file.get("file_name") or ""),
                )
            )
        return [c for c in candidates if c.file_id]

    async def download(self, candidate: SubtitleCandidate) -> bytes:
        await self._login()
        resp = await self._request(
            "POST", "/download",
            json_body={"file_id": int(candidate.file_id) if candidate.file_id.isdigit() else candidate.file_id},
            auth=True,
        )
        if resp.status_code in (401, 403):
            raise SubtitleError(
                "OpenSubtitles 下载需要账号登录，请在 MP 设置页填写用户名/密码"
            )
        if resp.status_code >= 400:
            raise SubtitleError(f"OpenSubtitles 下载失败（HTTP {resp.status_code}）")
        try:
            link = str((resp.json() or {}).get("link") or "")
        except ValueError:
            link = ""
        if not link:
            raise SubtitleError("OpenSubtitles 未返回下载链接")
        try:
            if self._client is not None:
                file_resp = await self._client.get(link, headers={"User-Agent": self.user_agent})
            else:
                from ..http_pool import get_shared_client

                client = get_shared_client(
                    "mp-subtitles-dl", timeout=30.0, follow_redirects=True)
                file_resp = await client.get(
                    link, headers={"User-Agent": self.user_agent}, timeout=30.0)
        except httpx.HTTPError:
            raise SubtitleError("字幕文件下载失败") from None
        if file_resp.status_code >= 400 or not file_resp.content:
            raise SubtitleError("字幕文件下载失败")
        return file_resp.content


class ShooterProvider:
    """射手网（assrt）接口占位：本期未实现，调用时给出明确错误。

    取舍见 DESIGN：射手网以文件哈希匹配为主，云盘 FUSE 下取哈希成本高，
    且需站点令牌；OpenSubtitles 支持 tmdb_id+季集精确检索，更贴合
    STRM/云盘路线，故本期实现 OpenSubtitles，射手网保留此占位以便后续接入。
    """

    name = "shooter"

    async def search(self, query: SubtitleQuery) -> list[SubtitleCandidate]:
        raise SubtitleError("射手网字幕源为预留接口，本期未实现（请使用 OpenSubtitles）")

    async def download(self, candidate: SubtitleCandidate) -> bytes:
        raise SubtitleError("射手网字幕源为预留接口，本期未实现（请使用 OpenSubtitles）")


def make_provider(settings: Any, client: httpx.AsyncClient | None = None) -> SubtitleProvider:
    name = sget(settings, "subtitle_provider", "opensubtitles").strip().lower()
    if name == "shooter":
        return ShooterProvider()
    return OpenSubtitlesProvider.from_settings(settings, client=client)


# ---------------------------------------------------------------------------
# 补全执行
# ---------------------------------------------------------------------------

def subtitle_target_path(media_path: str, language: str) -> Path:
    media = Path(media_path)
    suffix = _LANG_SUFFIX.get(normalize_language(language), normalize_language(language) or "chi")
    return media.parent / f"{media.stem}.{suffix}.srt"


async def fill_subtitle_for_item(
    db: Any,
    settings: Any,
    provider: SubtitleProvider,
    item: dict,
    emby: Any | None = None,
) -> dict:
    """为单个条目补字幕：搜索→匹配→下载→落盘→记录。返回结果 dict。"""
    wanted = desired_languages(settings)
    item_id = str(item.get("Id") or item.get("item_id") or "")
    title = str(item.get("Name") or item.get("title") or "")
    series_title = str(item.get("SeriesName") or item.get("series_title") or "")
    season = item.get("ParentIndexNumber", item.get("season"))
    episode = item.get("IndexNumber", item.get("episode"))
    season = int(season) if season is not None else None
    episode = int(episode) if episode is not None else None
    media_path = str(item.get("media_path") or "") or resolve_media_path(item)
    query_title = series_title or title
    result: dict[str, Any] = {
        "item_id": item_id, "title": title, "ok": False,
        "language": "", "saved_path": "", "error": "",
    }

    def _record(status: str, language: str = "", saved_path: str = "", error: str = "") -> None:
        models.add_subtitle_record(
            db, item_id=item_id, title=title, season=season, episode=episode,
            language=language, provider=getattr(provider, "name", ""),
            status=status, saved_path=saved_path, error=error,
        )

    if not media_path or Path(media_path).suffix.lower() == ".strm":
        result["error"] = "无法推导真实媒体路径（STRM 内容不可读或 Path 为空）"
        _record("failed", error=result["error"])
        return result

    query = SubtitleQuery(
        title=query_title,
        media_type="episode" if episode is not None else "movie",
        tmdb_id=str(item.get("tmdb_id") or tmdb_id_of(item)),
        season=season,
        episode=episode,
        languages=wanted,
    )
    try:
        candidates = await provider.search(query)
    except SubtitleError as exc:
        result["error"] = str(exc)
        _record("failed", error=result["error"])
        return result
    best = pick_best_candidate(candidates, query)
    if best is None:
        result["error"] = "字幕源未找到匹配字幕"
        _record("not_found", error=result["error"])
        return result
    language = normalize_language(best.language)
    try:
        content = await provider.download(best)
    except SubtitleError as exc:
        result["error"] = str(exc)
        _record("failed", language=language, error=result["error"])
        return result
    target = subtitle_target_path(media_path, language)
    try:
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_bytes(content)
    except OSError as exc:
        result["error"] = f"字幕落盘失败（媒体目录可能只读/FUSE 写入失败）：{exc}"
        _record("failed", language=language, error=result["error"])
        return result
    result.update(ok=True, language=language, saved_path=str(target))
    _record("ok", language=language, saved_path=str(target))
    models.delete_subtitle_missing(db, item_id)
    if emby is not None and item_id:
        try:
            await emby.refresh_item(item_id)
        except Exception:
            pass
    await tg_notify(
        settings, "subtitle",
        f"💬 字幕已补全：《{series_title or title}》"
        + (f" S{season:02d}E{episode:02d}" if season is not None and episode is not None else "")
        + f"（{language}）",
    )
    return result


async def run_auto_fill(
    db: Any,
    settings: Any,
    provider: SubtitleProvider,
    emby: Any,
    *,
    limit: int | None = None,
) -> dict:
    """每日自动补全一轮：先刷新缺字幕清单，再按单日上限逐条补（限速间隔）。"""
    if not sget_bool(settings, "subtitle_auto_enabled", False) and limit is None:
        return {"skipped": True, "reason": "subtitle_auto_enabled 未开启"}
    daily_max = sget_int(settings, "subtitle_daily_max", 20)
    if daily_max <= 0:
        return {"skipped": True, "reason": "subtitle_daily_max=0（暂停）"}
    done_today = models.count_subtitle_filled_today(db)
    budget = daily_max - done_today
    if limit is not None:
        budget = min(budget, int(limit))
    if budget <= 0:
        return {"skipped": True, "reason": "今日补全已达上限", "done_today": done_today}
    scan = await scan_missing_subtitles(db, emby, settings)
    interval = max(0.0, sget_float(settings, "subtitle_interval_sec", 3.0))
    results: list[dict] = []
    for row in models.list_subtitle_missing(db, limit=budget):
        item = {
            "Id": row["item_id"], "Name": row["title"],
            "SeriesName": row["series_title"], "season": row["season"],
            "episode": row["episode"], "tmdb_id": row["tmdb_id"],
            "media_path": row["media_path"],
        }
        results.append(await fill_subtitle_for_item(db, settings, provider, item, emby=emby))
        if interval > 0:
            await asyncio.sleep(interval)
    ok_count = sum(1 for r in results if r.get("ok"))
    return {
        "scanned": scan["scanned"], "missing": scan["missing"],
        "attempted": len(results), "filled": ok_count,
        "failed": len(results) - ok_count, "results": results,
    }
