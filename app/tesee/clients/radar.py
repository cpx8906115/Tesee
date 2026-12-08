"""TG 公开频道雷达：t.me/s/<channel> 预览页抓取与解析。

方案见 research-tg-radar.md §1：无需账号，GET 预览页 HTML，
div.tgme_widget_message[data-post] 为帖子容器，?before=<最小id> 向旧翻页。
无预览（302 跳回 t.me/<channel> 或页面无消息块）判定为 invalid，不重试。
"""
from __future__ import annotations

import asyncio
import logging
import re
import urllib.error
import urllib.request
from dataclasses import dataclass, field
from html.parser import HTMLParser
from typing import Any

log = logging.getLogger(__name__)

try:  # 核心层统一异常（app.errors，common 再导出）
    from ..errors import ClientError  # type: ignore
except Exception:  # pragma: no cover - 兜底路径
    try:
        from .common import ClientError  # type: ignore
    except Exception:
        class ClientError(Exception):  # type: ignore
            def __init__(self, message: str = "", kind: str = "unknown", **_kw: Any):
                super().__init__(message or kind)
                self.kind = kind
                self.category = kind
                self.message = message or kind


def make_error(kind: str, message: str) -> Exception:
    """构造 ClientError（核心签名：ClientError(message, kind=...)）。"""
    try:
        return ClientError(message, kind=kind)  # type: ignore[operator]
    except TypeError:
        err = ClientError(message)  # type: ignore[operator]
        try:
            err.kind = kind  # type: ignore[attr-defined]
        except Exception:
            pass
        return err


def error_kind(err: BaseException) -> str:
    for attr in ("kind", "category", "code", "error_type"):
        val = getattr(err, attr, None)
        if isinstance(val, str) and val:
            return val
    return "network"


# ---------------------------------------------------------------------------
# 分享链接解析：优先用 engine.links，缺失时本地兜底（正则源自 research §4.3）
# ---------------------------------------------------------------------------
try:
    from ..engine.links import ShareLink, parse_share_links  # type: ignore
except Exception:  # pragma: no cover - 兜底路径
    @dataclass
    class ShareLink:  # type: ignore
        pan: str = ""
        url: str = ""
        code: str = ""
        key: str = ""
        raw: str = ""

    _PAN_PATTERNS = [
        ("p115", re.compile(r"https?://(?:www\.)?(?:115\.com|115cdn\.com|share\.115\.com)/s/([A-Za-z0-9]+)(?:\?password=([A-Za-z0-9]+))?")),
        ("p123", re.compile(r"https?://(?:www\.|yun\.)?(?:123pan\.com|123684\.com|123865\.com|123912\.com)/s/([A-Za-z0-9]+)")),
        ("guangya", re.compile(r"https?://(?:www\.|h5\.|app\.)?guangyapan\.com/s/([A-Za-z0-9]+)")),
        ("aliyun", re.compile(r"https?://(?:www\.)?(?:aliyundrive\.com|alipan\.com)/s/([A-Za-z0-9]+)")),
        ("baidu", re.compile(r"https?://pan\.baidu\.com/s/1([A-Za-z0-9_-]+)")),
        ("tianyi", re.compile(r"https?://cloud\.189\.cn/t/([A-Za-z0-9]+)")),
        ("quark", re.compile(r"https?://pan\.quark\.cn/s/([A-Za-z0-9]+)")),
        ("xunlei", re.compile(r"https?://pan\.xunlei\.com/s/([A-Za-z0-9]+)")),
        ("magnet", re.compile(r"magnet:\?xt=urn:btih:([A-Fa-f0-9]{40}|[A-Za-z2-7]{32})[^\s]*")),
        ("ed2k", re.compile(r"ed2k://\|file\|[^|]+\|\d+\|[A-Fa-f0-9]{32}\|/")),
    ]
    _CODE_RE = re.compile(r"(?:访问码|提取码|密码|code)\s*[:：]?\s*([A-Za-z0-9]{4,8})", re.IGNORECASE)

    def parse_share_links(text: str = "", hrefs: list[str] | None = None) -> list:  # type: ignore
        text = text or ""
        sources = [text] + list(hrefs or [])
        found: list = []
        seen: set[tuple[str, str]] = set()
        for src in sources:
            for pan, pat in _PAN_PATTERNS:
                for m in pat.finditer(src):
                    url = m.group(0).rstrip("#)").rstrip("，。；：、）】》」』")
                    key = m.group(1) if m.groups() else url
                    if (pan, key) in seen:
                        continue
                    seen.add((pan, key))
                    code = ""
                    if pan == "p115" and m.lastindex and m.lastindex >= 2 and m.group(2):
                        code = m.group(2)
                    if not code:
                        window = text[max(0, text.find(url) - 200): text.find(url) + len(url) + 200] if url in text else text
                        cm = _CODE_RE.search(window)
                        if cm:
                            code = cm.group(1)
                    found.append(ShareLink(pan=pan, url=url, code=code, key=key, raw=url))
        return found


def _parse_links(text: str, hrefs: list[str]) -> list:
    """兼容 parse_share_links 的多种签名。"""
    try:
        links = parse_share_links(text, hrefs)  # type: ignore[arg-type]
        if links:
            return list(links)
    except TypeError:
        pass
    except Exception:
        log.exception("parse_share_links(text, hrefs) 失败，退回单参调用")
    try:
        links = list(parse_share_links(text) or [])  # type: ignore[arg-type]
    except Exception:
        links = []
    if hrefs:
        try:
            extra = list(parse_share_links("\n".join(hrefs)) or [])  # type: ignore[arg-type]
        except Exception:
            extra = []
        seen_urls = {getattr(l, "url", "") or getattr(l, "href", "") for l in links}
        for l in extra:
            u = getattr(l, "url", "") or getattr(l, "href", "")
            if u and u not in seen_urls:
                links.append(l)
                seen_urls.add(u)
    return links


# ---------------------------------------------------------------------------
# 帖子数据
# ---------------------------------------------------------------------------
@dataclass
class RadarPost:
    channel: str
    post_id: int
    text: str = ""
    links: list = field(default_factory=list)
    hrefs: list[str] = field(default_factory=list)
    date: str | None = None
    views: str | None = None
    title_candidate: str = ""
    edited: bool = False

    @property
    def url(self) -> str:
        return f"https://t.me/{self.channel}/{self.post_id}"


_META_SEG_RE = [
    re.compile(r"^(19|20)\d{2}$"),                       # 年份
    re.compile(r"^(480|720|1080|2160)p$", re.I),          # 分辨率
    re.compile(r"^4k$", re.I),
    re.compile(r"^\d+(\.\d+)?\s*(g|gb|m|mb)$", re.I),   # 大小
    re.compile(r"集|更新|全集|完结"),                      # 集数
    re.compile(r"^(mp4|mkv|avi|web-?dl|bluray|hdr|dv)$", re.I),
    re.compile(r"中字|国语|粤语|台标|水印|字幕|配音|原盘"),
]


def title_candidate_from_text(text: str) -> str:
    """标题候选：首个非空行，方括号元数据版式取剧名段。"""
    for raw_line in (text or "").splitlines():
        line = raw_line.strip().lstrip("#").strip()
        if not line:
            continue
        segments = re.findall(r"\[([^\]]+)\]", line)
        if segments:
            candidates = []
            for seg in segments:
                seg = seg.strip()
                if not seg:
                    continue
                if any(p.search(seg) for p in _META_SEG_RE):
                    continue
                # 演员名单段通常带顿号/逗号分隔多人名，降权但不完全排除
                candidates.append(seg)
            for seg in candidates:
                if len(re.findall(r"[一-鿿]", seg)) >= 2 and "，" not in seg and "、" not in seg:
                    return seg
            if candidates:
                return candidates[0]
            stripped = re.sub(r"\[[^\]]*\]", " ", line).strip(" -|")
            return stripped or line
        # 去掉尾部话题标签
        line = re.sub(r"(?:\s+#\S+)+\s*$", "", line).strip()
        return line
    return ""


# ---------------------------------------------------------------------------
# HTML 解析（stdlib html.parser）
# ---------------------------------------------------------------------------
class _ChannelHTMLParser(HTMLParser):
    def __init__(self, channel: str):
        super().__init__(convert_charrefs=True)
        self.channel = channel
        self.posts: list[RadarPost] = []
        self._stack: list[tuple[str, set[str]]] = []
        self._cur: dict[str, Any] | None = None
        self._msg_depth = 0

    # -- 上下文判断 --
    def _in_class(self, cls: str) -> bool:
        return any(cls in classes for _, classes in self._stack)

    def handle_starttag(self, tag: str, attrs: list[tuple[str, str | None]]):
        attr = dict(attrs)
        classes = set((attr.get("class") or "").split())
        self._stack.append((tag, classes))

        if tag == "div" and "tgme_widget_message" in classes and attr.get("data-post"):
            post_ref = attr["data-post"] or ""
            try:
                post_id = int(post_ref.rsplit("/", 1)[-1])
            except (ValueError, IndexError):
                post_id = 0
            self._cur = {
                "post_id": post_id,
                "text_parts": [],
                "hrefs": [],
                "date": None,
                "views_parts": [],
                "date_text_parts": [],
                "meta_parts": [],
                "edited": False,
            }
            self._msg_depth = len(self._stack)
            return

        if self._cur is None:
            return
        if tag == "br" and self._in_class("tgme_widget_message_text"):
            self._cur["text_parts"].append("\n")
        if tag == "a" and attr.get("href"):
            self._cur["hrefs"].append(attr["href"])
        # 日期必须限定在 .tgme_widget_message_date 内取 time[datetime]，
        # 避免误取视频时长的 <time>
        if tag == "time" and self._in_class("tgme_widget_message_date") and attr.get("datetime"):
            if self._cur["date"] is None:
                self._cur["date"] = attr["datetime"]

    def handle_startendtag(self, tag: str, attrs: list[tuple[str, str | None]]):
        # 自闭合标签（如 <br/>）：只处理换行，不入栈
        if self._cur is not None and tag == "br" and self._in_class("tgme_widget_message_text"):
            self._cur["text_parts"].append("\n")

    def handle_data(self, data: str):
        if self._cur is None:
            return
        if self._in_class("tgme_widget_message_text"):
            self._cur["text_parts"].append(data)
        if self._in_class("tgme_widget_message_views"):
            self._cur["views_parts"].append(data)
        if self._in_class("tgme_widget_message_date"):
            self._cur["date_text_parts"].append(data)
        if self._in_class("tgme_widget_message_meta") or self._in_class("tgme_widget_message_footer"):
            self._cur["meta_parts"].append(data)

    def handle_endtag(self, tag: str):
        # 弹出匹配的栈帧（容忍不规范嵌套）
        for i in range(len(self._stack) - 1, -1, -1):
            if self._stack[i][0] == tag:
                del self._stack[i:]
                break
        if self._cur is not None and len(self._stack) < self._msg_depth:
            self._finish_post()

    def _finish_post(self):
        cur, self._cur = self._cur, None
        if not cur or not cur["post_id"]:
            return
        text = "".join(cur["text_parts"])
        text = re.sub(r"\n{3,}", "\n\n", text).strip()
        views = "".join(cur["views_parts"]).strip() or None
        if views:
            views = views.replace(" ", " ").replace(" ", " ").strip()
        date_text = ("".join(cur["date_text_parts"]) + "".join(cur["meta_parts"])).lower()
        edited = "edited" in date_text
        post = RadarPost(
            channel=self.channel,
            post_id=cur["post_id"],
            text=text,
            links=[],
            hrefs=cur["hrefs"],
            date=cur["date"],
            views=views,
            title_candidate=title_candidate_from_text(text),
            edited=edited,
        )
        post.links = _parse_links(text, cur["hrefs"])
        self.posts.append(post)


def parse_channel_html(html: str, channel: str) -> list[RadarPost]:
    """解析 t.me/s 预览页 HTML，返回帖子列表（页内顺序：旧→新）。"""
    parser = _ChannelHTMLParser(channel)
    parser.feed(html or "")
    parser.close()
    if parser._cur is not None:  # 未闭合的尾帖
        parser._finish_post()
    return parser.posts


# ---------------------------------------------------------------------------
# 抓取客户端
# ---------------------------------------------------------------------------
_BROWSER_UA = (
    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
    "(KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)


def _setting(settings: Any, key: str, default: Any = None) -> Any:
    if settings is None:
        return default
    for method in ("get", "get_str", "get_value"):
        fn = getattr(settings, method, None)
        if callable(fn):
            try:
                val = fn(key, default)
            except TypeError:
                try:
                    val = fn(key)
                except Exception:
                    continue
            except Exception:
                continue
            return default if val is None else val
    if isinstance(settings, dict):
        return settings.get(key, default)
    return getattr(settings, key, default)


class RadarClient:
    """抓取公开频道预览页。client 可注入 httpx.AsyncClient 以便测试/复用。"""

    def __init__(self, settings: Any = None, client: Any = None):
        self.settings = settings
        self._client = client
        self._own_client = False
        self.timeout = float(_setting(settings, "http_timeout_sec", 15) or 15)

    async def _get_client(self):
        if self._client is not None:
            return self._client
        try:
            import httpx  # type: ignore

            self._client = httpx.AsyncClient(timeout=self.timeout, follow_redirects=True, trust_env=False)
            self._own_client = True
        except ImportError:
            self._client = None
        return self._client

    async def aclose(self):
        if self._own_client and self._client is not None:
            try:
                await self._client.aclose()
            except Exception:
                pass
            self._client = None
            self._own_client = False

    async def _fetch_raw(self, url: str) -> tuple[int, str, str]:
        """返回 (status, final_url, body)。"""
        client = await self._get_client()
        headers = {"User-Agent": _BROWSER_UA, "Accept-Language": "zh-CN,zh;q=0.9,en;q=0.8"}
        if client is not None:
            try:
                resp = await client.get(url, headers=headers)
            except Exception as exc:
                raise make_error("network", f"雷达抓取失败：{exc}") from exc
            status = int(getattr(resp, "status_code", 200) or 200)
            final_url = str(getattr(resp, "url", url) or url)
            body = getattr(resp, "text", "") or ""
            return status, final_url, body

        def _sync_get() -> tuple[int, str, str]:
            req = urllib.request.Request(url, headers=headers)
            try:
                with urllib.request.urlopen(req, timeout=self.timeout) as resp:  # noqa: S310
                    return resp.status, resp.geturl(), resp.read().decode("utf-8", "replace")
            except urllib.error.HTTPError as e:
                return e.code, e.geturl() or url, ""
            except Exception as exc:
                raise make_error("network", f"雷达抓取失败：{exc}") from exc

        return await asyncio.to_thread(_sync_get)

    async def fetch_page(self, channel: str, before: int | None = None) -> list[RadarPost]:
        channel = (channel or "").strip().lstrip("@")
        url = f"https://t.me/s/{channel}"
        if before:
            url += f"?before={int(before)}"
        status, final_url, body = await self._fetch_raw(url)
        if status == 429:
            raise make_error("throttle", f"频道 {channel} 抓取被限流（429）")
        if status >= 500:
            raise make_error("network", f"频道 {channel} 抓取失败（HTTP {status}）")
        if status >= 400:
            raise make_error("invalid", f"频道 {channel} 抓取失败（HTTP {status}）")
        # 302 到 t.me/<channel>（无 /s/）= 无公开预览
        if f"/s/{channel}" not in final_url:
            raise make_error("invalid", f"频道 {channel} 无公开预览")
        posts = parse_channel_html(body, channel)
        if not posts:
            raise make_error("invalid", f"频道 {channel} 无公开预览")
        return posts

    async def fetch_new(self, channel: str, last_id: int | None = 0) -> tuple[list[RadarPost], int]:
        """增量抓取：返回 (id>last_id 的帖子升序, 本轮最大 id)。

        实现 research §1.4：第一页全为新帖时用 before=min_id 向旧翻页，
        最多 5 页。last_id 为 0/None（首次）时只取第一页，避免回溯全历史。
        429/5xx 抛错且不推进状态（由调用方保证不写 radar_state）。
        """
        last_id = int(last_id or 0)
        page = await self.fetch_page(channel)
        if not page:
            return [], last_id
        max_id = max(p.post_id for p in page)
        if not last_id:
            return sorted(page, key=lambda p: p.post_id), max_id

        collected: dict[int, RadarPost] = {p.post_id: p for p in page}
        min_id = min(collected)
        pages = 1
        while min_id > last_id and pages < 5:
            older = await self.fetch_page(channel, before=min_id)
            if not older:
                break
            pages += 1
            new_min = min(p.post_id for p in older)
            for p in older:
                collected.setdefault(p.post_id, p)
            if new_min >= min_id:  # 服务端未推进，防止死循环
                break
            min_id = new_min
        new_posts = [p for pid, p in sorted(collected.items()) if pid > last_id]
        return new_posts, max(max_id, last_id)
