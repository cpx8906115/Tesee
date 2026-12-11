"""NexusPHP 站点客户端：Cookie 登录态、种子搜索解析、种子下载、账户信息、每日签到。

站点由用户自填（名称/域名/Cookie 在设置中心维护），本模块不写死任何站点。
解析以标准 NexusPHP 列表页结构为准（torrents.php 表格行 + details.php /
download.php 链接），各站魔改时做容错：字段缺失给默认值，不抛异常。
Cookie 只进请求头，永不进日志与异常文本。
"""

from __future__ import annotations

import html as _html
import re
from typing import Any
from urllib.parse import quote, urljoin

import httpx

_UA = ("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
       "(KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")

_SIZE_UNITS = {"TB": 1024 ** 4, "GB": 1024 ** 3, "MB": 1024 ** 2, "KB": 1024, "B": 1}
_SIZE_RE = re.compile(r"([\d]+(?:\.\d+)?)\s*(TB|GB|MB|KB|B)\b", re.IGNORECASE)
_DATETIME_RE = re.compile(r"(\d{4}-\d{2}-\d{2})[ T](\d{2}:\d{2}(?::\d{2})?)")
_DETAILS_RE = re.compile(r"(?<![A-Za-z])details\.php\?id=(\d+)")
_TAG_RE = re.compile(r"<[^>]+>")
_FREE_MARKERS = ("pro_free", "freeleech", "2xfree", "2x free", "免费", 'alt="free"',
                 "alt='free'", "free_leech", "profree")


class PTError(Exception):
    """PT 站点请求失败（消息不含 Cookie）。"""


def normalize_base_url(raw: str) -> str:
    text = str(raw or "").strip().rstrip("/")
    if text and not text.startswith(("http://", "https://")):
        text = "https://" + text
    return text


def parse_size(text: str) -> int:
    m = _SIZE_RE.search(str(text or ""))
    if not m:
        return 0
    try:
        return int(float(m.group(1)) * _SIZE_UNITS[m.group(2).upper()])
    except (TypeError, ValueError):
        return 0


_SVG_RE = re.compile(r"<svg\b.*?</svg>", re.IGNORECASE | re.DOTALL)
_SCRIPT_RE = re.compile(r"<script\b.*?</script>", re.IGNORECASE | re.DOTALL)
_SVG_OPEN_RE = re.compile(r"<svg\b.*$", re.IGNORECASE | re.DOTALL)
_PATH_TAG_RE = re.compile(r"<path\b[^>]*", re.IGNORECASE)
_DANGLING_TAG_RE = re.compile(r"<[a-zA-Z][^>]*$")


def _strip_tags(fragment: str) -> str:
    # 先反转义再剥标签：站点常把 SVG/<font> 以 &lt;...&gt; 形式嵌进标题格，
    # 若先剥后反转义，转义标签会还原成可见文本（如 <path d="M450...">）。
    # 片段可能在标签中间被截断（副标题取尾窗口），无闭合 > 的残片也要清掉。
    text = _html.unescape(fragment or "")
    text = _SCRIPT_RE.sub(" ", text)
    text = _SVG_RE.sub(" ", text)
    text = _SVG_OPEN_RE.sub(" ", text)
    text = _PATH_TAG_RE.sub(" ", text)
    text = _TAG_RE.sub(" ", text)
    text = _DANGLING_TAG_RE.sub(" ", text)
    text = _html.unescape(text)
    text = _PATH_TAG_RE.sub(" ", text)
    # 残留的 JS tooltip 参数片段（如 'trail', false, 'delay',500）
    text = re.sub(
        r"['\u2019][^'\u2019]*['\u2019],\s*(?:true|false)\b.*$",
        " ", text, flags=re.DOTALL)
    text = re.sub(r"['\u2019],\s*['\u2019]trail['\u2019].*$", " ", text,
                  flags=re.DOTALL)
    return " ".join(text.replace("\xa0", " ").split()).rstrip("',\u2019 ").strip()


def _cell_texts(row_html: str) -> list[str]:
    cells = re.findall(r"<td[^>]*>(.*?)</td>", row_html, re.IGNORECASE | re.DOTALL)
    return [_strip_tags(c) for c in cells]


def _first_int(text: str) -> int | None:
    m = re.search(r"\d[\d,]*", str(text or ""))
    if not m:
        return None
    try:
        return int(m.group(0).replace(",", ""))
    except ValueError:
        return None


def _is_free(row_html: str) -> bool:
    low = (row_html or "").lower()
    return any(marker in low for marker in _FREE_MARKERS)


def _promo_text(row_html: str) -> str:
    """优惠标记文案（免费/折扣），无则空串。"""
    if _is_free(row_html):
        return "免费"
    m = re.search(r"(\d{1,3})\s*%\s*(?:off|优惠|折扣)?", row_html or "", re.IGNORECASE)
    if m and ("pro_" in (row_html or "").lower() or "优惠" in row_html or "折扣" in row_html):
        return f"{m.group(1)}% 优惠"
    return ""


def parse_torrent_list(page_html: str, base_url: str = "") -> list[dict]:
    """解析 torrents.php 列表页 → 种子 dict 列表。

    每条：id/title/subtitle/size_bytes/size_text/seeders/leechers/completed/
    added_at/free/promo/detail_url/download_url。
    """
    text = page_html or ""
    rows = re.split(r"<tr[\s>]", text, flags=re.IGNORECASE)
    out: list[dict] = []
    seen: set[str] = set()
    for row in rows:
        m = _DETAILS_RE.search(row)
        if not m:
            continue
        tid = m.group(1)
        if tid in seen:
            continue
        # 标题：details 链接文本（优先 title 属性，NexusPHP 标题常截断展示）
        title = ""
        link_m = re.search(
            r'<a[^>]*href="[^"]*(?<![A-Za-z])details\.php\?id=' + tid + r'[^"]*"[^>]*>(.*?)</a>',
            row, re.IGNORECASE | re.DOTALL)
        if link_m:
            title = _strip_tags(link_m.group(1))
            attr_m = re.search(r'title="([^"]+)"', link_m.group(0))
            if attr_m and len(attr_m.group(1)) > len(title):
                title = _html.unescape(attr_m.group(1)).strip()
        if not title:
            continue
        # 过滤非种子行（侧边栏/页眉等含 details 链接但无下载链接与大小列的行）
        if "download.php" not in row.lower() and not _SIZE_RE.search(row):
            continue
        seen.add(tid)
        cells = _cell_texts(row)
        size_bytes = 0
        size_text = ""
        size_idx = -1
        for i, cell in enumerate(cells):
            sb = parse_size(cell)
            if sb > 0:
                size_bytes, size_text, size_idx = sb, cell, i
                break
        seeders = leechers = completed = 0
        if size_idx >= 0:
            nums: list[int] = []
            for cell in cells[size_idx + 1:]:
                n = _first_int(cell)
                if n is not None and _SIZE_RE.search(cell) is None:
                    nums.append(n)
                if len(nums) >= 3:
                    break
            if len(nums) >= 1:
                seeders = nums[0]
            if len(nums) >= 2:
                leechers = nums[1]
            if len(nums) >= 3:
                completed = nums[2]
        added_at = ""
        dm = _DATETIME_RE.search(row)
        if dm:
            added_at = f"{dm.group(1)} {dm.group(2)}"
        # 副标题：标题链接之后的纯文本片段（NexusPHP 常把副标题放在同格 <br> 后）
        subtitle = ""
        if link_m:
            tail = row[link_m.end():link_m.end() + 2000]
            tail_text = _strip_tags(re.split(r"</td>", tail, flags=re.IGNORECASE)[0])
            subtitle = tail_text[:120]
        detail_url = urljoin(base_url + "/", f"details.php?id={tid}") if base_url else f"details.php?id={tid}"
        download_url = urljoin(base_url + "/", f"download.php?id={tid}") if base_url else f"download.php?id={tid}"
        out.append({
            "id": tid,
            "title": title,
            "subtitle": subtitle,
            "size_bytes": size_bytes,
            "size_text": size_text,
            "seeders": seeders,
            "leechers": leechers,
            "completed": completed,
            "added_at": added_at,
            "free": _is_free(row),
            "promo": _promo_text(row),
            "detail_url": detail_url,
            "download_url": download_url,
        })
    return out


def parse_user_info(page_html: str) -> dict:
    """解析首页/个人页的账户信息（尽力而为，缺失字段为空/0）。

    返回 {logged_in, username, user_class, uploaded_bytes, downloaded_bytes,
    ratio, bonus}。logged_in 以出现登出链接或用户详情链接判定。
    """
    text = page_html or ""
    low = text.lower()
    logged_in = ("logout.php" in low) or ("userdetails.php?id=" in low)
    if 'name="password"' in low and "login.php" in low and not logged_in:
        logged_in = False
    username = ""
    m = re.search(r'userdetails\.php\?id=\d+"[^>]*>(.*?)</a>', text, re.IGNORECASE | re.DOTALL)
    if m:
        username = _strip_tags(m.group(1))[:40]
    if not username:
        m = re.search(r"(?:欢迎回来|Welcome back)[，,\s]*<[^>]*>([^<]+)", text, re.IGNORECASE)
        if m:
            username = _strip_tags(m.group(1))[:40]
    user_class = ""
    m = re.search(r"(?:等级|Class|用户等级)[：:\s]*<[^>]*>([^<]+)", text, re.IGNORECASE)
    if m:
        user_class = _strip_tags(m.group(1))[:40]
    def _amount(*labels: str) -> int:
        for label in labels:
            m = re.search(label + r"[^0-9]{0,40}([\d.]+)\s*(TB|GB|MB|KB)", text, re.IGNORECASE)
            if m:
                return parse_size(f"{m.group(1)} {m.group(2)}")
        return 0
    uploaded = _amount("上传量", "上傳量", "Uploaded", "上载")
    downloaded = _amount("下载量", "下載量", "Downloaded")
    ratio = ""
    m = re.search(r"(?:分享率|Ratio)[^0-9]{0,30}([\d.]+|∞|Inf)", text, re.IGNORECASE)
    if m:
        ratio = m.group(1)
    bonus = ""
    m = re.search(r"(?:魔力值|魔力|积分|Bonus|Points)[^0-9]{0,30}([\d,]+\.?\d*)", text, re.IGNORECASE)
    if m:
        bonus = m.group(1)
    return {
        "logged_in": bool(logged_in),
        "username": username,
        "user_class": user_class,
        "uploaded_bytes": uploaded,
        "downloaded_bytes": downloaded,
        "ratio": ratio,
        "bonus": bonus,
    }


# ---------------------------------------------------------------------------
# 每日签到（attendance.php）
# ---------------------------------------------------------------------------

_ALREADY_STRONG_MARKERS = (
    "您今天已经签到过了", "你今天已经签到过了", "今天已经签到", "今日已签到",
    "已经签到过了", "already checked in", "already signed",
)
_ALREADY_WEAK_MARKERS = ("已签到",)
_SUCCESS_MARKERS = (
    "签到成功", "成功签到", "本次签到", "签到奖励", "check-in successful",
    "checked in successfully",
)
_BONUS_RES = (
    re.compile(r"(?:获得|奖励|得到)\s*([\d,]+(?:\.\d+)?)\s*(?:个)?(?:魔力|积分|bonus|points)", re.IGNORECASE),
    re.compile(r"(?:魔力值?|积分|bonus|points)\s*[:：]?\s*\+?\s*([\d,]+(?:\.\d+)?)", re.IGNORECASE),
    re.compile(r"\+\s*([\d,]+(?:\.\d+)?)\s*(?:魔力|积分|bonus|points)", re.IGNORECASE),
)
_STREAK_RE = re.compile(r"(?:连续签到|连续|streak)[^0-9]{0,10}(\d+)\s*(?:天|days?)", re.IGNORECASE)


def _parse_bonus(text: str) -> tuple[str, float | None]:
    for pattern in _BONUS_RES:
        m = pattern.search(text or "")
        if m:
            raw = m.group(1).replace(",", "")
            try:
                return m.group(1), float(raw)
            except ValueError:
                return m.group(1), None
    return "", None


def parse_attendance(page_html: str) -> dict:
    """解析 attendance.php 签到页状态（容错，不抛异常）。

    返回 {status, bonus, bonus_value, streak_days, message, has_form}：
    status ∈ ok（页面显示签到成功）/ already（今日已签到）/
    pending（未签到，页面有签到表单或按钮）/ needs_login / unknown。
    """
    text = page_html or ""
    plain = _strip_tags(text)
    info = parse_user_info(text)
    low = text.lower()
    if not info["logged_in"] and ("login.php" in low or 'name="password"' in low):
        return {"status": "needs_login", "bonus": "", "bonus_value": None,
                "streak_days": None, "message": "登录态失效，请更新 Cookie",
                "has_form": False}
    bonus, bonus_value = _parse_bonus(plain)
    streak = None
    sm = _STREAK_RE.search(plain)
    if sm:
        try:
            streak = int(sm.group(1))
        except ValueError:
            streak = None
    if any(marker in plain for marker in _ALREADY_STRONG_MARKERS):
        return {"status": "already", "bonus": bonus, "bonus_value": bonus_value,
                "streak_days": streak, "message": "今日已签到", "has_form": False}
    if any(marker in plain for marker in _SUCCESS_MARKERS):
        msg = "签到成功" + (f"，获得 {bonus} 魔力" if bonus else "")
        return {"status": "ok", "bonus": bonus, "bonus_value": bonus_value,
                "streak_days": streak, "message": msg, "has_form": False}
    if any(marker in plain for marker in _ALREADY_WEAK_MARKERS):
        return {"status": "already", "bonus": bonus, "bonus_value": bonus_value,
                "streak_days": streak, "message": "今日已签到", "has_form": False}
    has_form = _find_attendance_form(text) is not None or _find_attendance_link(text) is not None
    if has_form or "签到" in plain:
        return {"status": "pending", "bonus": bonus, "bonus_value": bonus_value,
                "streak_days": streak, "message": "尚未签到", "has_form": has_form}
    return {"status": "unknown", "bonus": bonus, "bonus_value": bonus_value,
            "streak_days": streak, "message": "未识别签到状态", "has_form": False}


def _find_attendance_form(page_html: str) -> tuple[str, dict] | None:
    """找签到表单：action 含 attendance 或表单内含「签到」提交按钮。

    返回 (action, fields)；fields 含 hidden 输入与提交按钮（容错取全部
    input 的 name/value，checkbox/radio 只取 checked）。
    """
    for form_m in re.finditer(r"<form\b([^>]*)>(.*?)</form>", page_html or "",
                              re.IGNORECASE | re.DOTALL):
        attrs, body = form_m.group(1), form_m.group(2)
        action_m = re.search(r'action\s*=\s*"([^"]*)"', attrs, re.IGNORECASE)
        action = _html.unescape(action_m.group(1)) if action_m else ""
        body_plain = _strip_tags(body)
        if "attendance" not in action.lower() and "签到" not in body_plain \
                and "check" not in body_plain.lower():
            continue
        fields: dict[str, str] = {}
        for input_m in re.finditer(r"<input\b([^>]*)>", body, re.IGNORECASE):
            iattrs = input_m.group(1)
            name_m = re.search(r'name\s*=\s*"([^"]*)"', iattrs, re.IGNORECASE)
            if not name_m:
                continue
            type_m = re.search(r'type\s*=\s*"([^"]*)"', iattrs, re.IGNORECASE)
            itype = (type_m.group(1) if type_m else "text").lower()
            if itype in ("checkbox", "radio") and "checked" not in iattrs.lower():
                continue
            value_m = re.search(r'value\s*=\s*"([^"]*)"', iattrs, re.IGNORECASE)
            fields[_html.unescape(name_m.group(1))] = \
                _html.unescape(value_m.group(1)) if value_m else ""
        return action, fields
    return None


def _find_attendance_link(page_html: str) -> str | None:
    """找 GET 式签到链接（href 含 attendance.php 且带参数或锚文本含「签到」）。"""
    for link_m in re.finditer(r'<a\b[^>]*href\s*=\s*"([^"]*attendance\.php[^"]*)"[^>]*>(.*?)</a>',
                              page_html or "", re.IGNORECASE | re.DOTALL):
        href = _html.unescape(link_m.group(1))
        label = _strip_tags(link_m.group(2))
        if "?" in href or "签到" in label or "check" in label.lower():
            return href
    return None


class NexusPHPClient:
    """单站点客户端（异步）。可注入 httpx.AsyncClient（测试用 MockTransport）。"""

    def __init__(
        self,
        base_url: str,
        cookie: str = "",
        *,
        client: httpx.AsyncClient | None = None,
        timeout: float = 20.0,
    ) -> None:
        self.base_url = normalize_base_url(base_url)
        self._cookie = (cookie or "").strip()
        self._client = client
        self._own_client: httpx.AsyncClient | None = None
        self._timeout = timeout

    def _http(self) -> httpx.AsyncClient:
        if self._client is not None:
            return self._client
        if self._own_client is None:
            self._own_client = httpx.AsyncClient(
                timeout=self._timeout, follow_redirects=True)
        return self._own_client

    async def aclose(self) -> None:
        if self._own_client is not None:
            await self._own_client.aclose()
            self._own_client = None

    def _headers(self) -> dict[str, str]:
        headers = {"User-Agent": _UA, "Accept-Language": "zh-CN,zh;q=0.9,en;q=0.8"}
        if self._cookie:
            headers["Cookie"] = self._cookie
        return headers

    def _url(self, path: str) -> str:
        text = str(path or "")
        if text.startswith(("http://", "https://")):
            return text
        return f"{self.base_url}/{text.lstrip('/')}"

    async def _get(self, path: str, **kwargs: Any) -> httpx.Response:
        if not self.base_url:
            raise PTError("站点地址未配置")
        try:
            return await self._http().get(
                self._url(path), headers=self._headers(), **kwargs)
        except httpx.HTTPError:
            raise PTError("站点网络请求失败") from None

    async def _post(self, path: str, data: dict | None = None, **kwargs: Any) -> httpx.Response:
        if not self.base_url:
            raise PTError("站点地址未配置")
        try:
            return await self._http().post(
                self._url(path), headers=self._headers(), data=data or {}, **kwargs)
        except httpx.HTTPError:
            raise PTError("站点网络请求失败") from None

    async def check_login(self) -> dict:
        """请求首页验证登录态并解析账户信息。"""
        resp = await self._get("index.php")
        if resp.status_code >= 400:
            raise PTError(f"站点返回 HTTP {resp.status_code}")
        info = parse_user_info(resp.text)
        if not info["logged_in"]:
            # 部分站点首页不带用户信息，退到个人页再确认一次
            resp2 = await self._get("usercp.php")
            if resp2.status_code < 400:
                info2 = parse_user_info(resp2.text)
                if info2["logged_in"]:
                    info = info2
        return info

    async def search(self, keyword: str, *, cat: str = "", page: int = 0) -> list[dict]:
        """torrents.php 标题搜索。cat 为站点品类 id（空=全部）。"""
        params: dict[str, Any] = {
            "search": keyword or "",
            "search_area": 0,
            "search_mode": 0,
            "incldead": 1,
        }
        if cat:
            params["cat"] = cat
        if page:
            params["page"] = page
        resp = await self._get("torrents.php", params=params)
        if resp.status_code >= 400:
            raise PTError(f"站点搜索返回 HTTP {resp.status_code}")
        info = parse_user_info(resp.text)
        if not info["logged_in"] and ("login.php" in resp.text.lower()):
            raise PTError("站点登录态失效，请更新 Cookie")
        return parse_torrent_list(resp.text, self.base_url)

    async def attendance(self) -> dict:
        """每日签到：打开 attendance.php，未签到则提交签到动作后复查确认。

        返回 parse_attendance 结构，status ∈ ok/already/failed/needs_login。
        标准 NexusPHP 签到插件为 GET 页面 + POST 表单；部分站 GET 带参链接
        直接签到。两种都尝试，提交后以页面复查结果为准。
        """
        resp = await self._get("attendance.php")
        if resp.status_code >= 400:
            raise PTError(f"签到页返回 HTTP {resp.status_code}")
        state = parse_attendance(resp.text)
        if state["status"] in ("ok", "already", "needs_login"):
            return state
        # 未签到：优先 POST 表单，其次 GET 签到链接
        form = _find_attendance_form(resp.text)
        if form is not None:
            action, fields = form
            target = action or "attendance.php"
            post_resp = await self._post(target, data=fields)
            if post_resp.status_code < 400:
                state = parse_attendance(post_resp.text)
                if state["status"] in ("ok", "already", "needs_login"):
                    return state
        else:
            link = _find_attendance_link(resp.text)
            if link:
                link_resp = await self._get(link)
                if link_resp.status_code < 400:
                    state = parse_attendance(link_resp.text)
                    if state["status"] in ("ok", "already", "needs_login"):
                        return state
        # 提交后复查签到页确认最终状态
        resp2 = await self._get("attendance.php")
        if resp2.status_code < 400:
            state = parse_attendance(resp2.text)
            if state["status"] in ("ok", "already", "needs_login"):
                return state
        return {"status": "failed", "bonus": state.get("bonus", ""),
                "bonus_value": state.get("bonus_value"),
                "streak_days": state.get("streak_days"),
                "message": "签到未确认成功（站点签到页结构可能不同）",
                "has_form": state.get("has_form", False)}

    async def download_torrent(self, torrent_id: str) -> bytes:
        """下载 .torrent 内容（校验 bencode 头，避免把错误页当种子）。"""
        resp = await self._get(f"download.php?id={quote(str(torrent_id))}")
        if resp.status_code >= 400:
            raise PTError(f"种子下载返回 HTTP {resp.status_code}")
        content = resp.content or b""
        if not content.startswith(b"d") or b"info" not in content[:4096]:
            raise PTError("站点返回的不是种子文件（可能触发下载限制或登录态失效）")
        return content
