"""Telegram Bot 客户端 + 命令/转发处理（Bot API 长轮询方案，research §2）。

- sendMessage：HTML parse_mode、关链接预览、429 按 retry_after 重试一次、超 4096 分片。
- getUpdates 长轮询（timeout=25），offset 持久化到 tg_state['last_update_id']。
- 白名单：message.from.id ∈ tg_allowed_users，非白名单静默忽略。
- 转发/粘贴分享链接 → 存 pending_links（tg_state JSON，封顶）+ 内联按钮选网盘转存。
- token 永不进日志/异常文本（统一脱敏）。
"""
from __future__ import annotations

import asyncio
import html as _html
import inspect
import json
import logging
import re
import time
import urllib.error
import urllib.request
from typing import Any

log = logging.getLogger(__name__)

try:
    from ..errors import ClientError  # type: ignore
except Exception:  # pragma: no cover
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


try:
    from ..engine.links import ShareLink, parse_share_links  # type: ignore
except Exception:  # pragma: no cover
    from .radar import ShareLink, parse_share_links  # type: ignore


# ---------------------------------------------------------------------------
# 通用小工具
# ---------------------------------------------------------------------------
def escape_html(text: Any) -> str:
    """HTML parse_mode 转义：& < >（动态文本进消息前必须过一遍）。"""
    return _html.escape(str(text if text is not None else ""), quote=False)


def _setting(settings: Any, key: str, default: Any = None) -> Any:
    if settings is None:
        return default
    for method in ("get_secret", "get", "get_str", "get_value"):
        fn = getattr(settings, method, None)
        if not callable(fn):
            continue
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


async def _await_maybe(value: Any) -> Any:
    if inspect.isawaitable(value):
        return await value
    return value


async def _call_maybe_async(fn: Any, *args: Any, **kwargs: Any) -> Any:
    return await _await_maybe(fn(*args, **kwargs))


def _link_url(link: Any) -> str:
    if isinstance(link, str):
        return link
    for attr in ("url", "href", "link", "share_url", "raw"):
        val = getattr(link, attr, None)
        if isinstance(val, str) and val:
            return val
    if isinstance(link, dict):
        for key in ("url", "href", "link", "share_url"):
            if link.get(key):
                return str(link[key])
    return ""


def _link_pan(link: Any) -> str:
    if isinstance(link, dict):
        return str(link.get("pan") or link.get("pan_type") or link.get("type") or "")
    for attr in ("pan", "pan_type", "type"):
        val = getattr(link, attr, None)
        if isinstance(val, str) and val:
            return val
    return ""


def _link_code(link: Any) -> str:
    if isinstance(link, dict):
        return str(link.get("code") or link.get("password") or link.get("pwd") or "")
    for attr in ("code", "password", "pwd", "extract_code"):
        val = getattr(link, attr, None)
        if isinstance(val, str) and val:
            return val
    return ""


def _parse_links(text: str, hrefs: list[str]) -> list:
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
        seen = {_link_url(l) for l in links}
        for l in extra:
            if _link_url(l) and _link_url(l) not in seen:
                links.append(l)
                seen.add(_link_url(l))
    return links


# ---------------------------------------------------------------------------
# tg_state 读写（models 优先，SQL 兜底）
# ---------------------------------------------------------------------------
def _load_models():
    try:
        from .. import models  # type: ignore

        return models
    except Exception:
        return None


def tg_state_get(db: Any, key: str, default: Any = None) -> Any:
    models = _load_models()
    if models is not None:
        for name in ("tg_state_get", "get_tg_state", "tg_get"):
            fn = getattr(models, name, None)
            if callable(fn):
                for args in ((db, key), (key,)):
                    try:
                        val = fn(*args)
                    except TypeError:
                        continue
                    except Exception:
                        break
                    return default if val is None else val
    if db is not None:
        try:
            row = db.query_one("SELECT value FROM tesee_tg_state WHERE key = ?", (key,))
            if row is not None:
                val = row["value"] if isinstance(row, dict) else row[0]
                return default if val is None else val
        except Exception:
            log.exception("tg_state 读取失败 key=%s", key)
    return default


def tg_state_set(db: Any, key: str, value: Any) -> None:
    models = _load_models()
    if models is not None:
        for name in ("tg_state_set", "set_tg_state", "tg_set"):
            fn = getattr(models, name, None)
            if callable(fn):
                done = False
                for args in ((db, key, value), (key, value)):
                    try:
                        fn(*args)
                        done = True
                        break
                    except TypeError:
                        continue
                    except Exception:
                        break
                if done:
                    return
    if db is not None:
        try:
            db.execute(
                "INSERT INTO tesee_tg_state(key, value) VALUES(?, ?) "
                "ON CONFLICT(key) DO UPDATE SET value = excluded.value",
                (key, str(value)),
            )
        except Exception:
            log.exception("tg_state 写入失败 key=%s", key)


PENDING_KEY = "pending_links"
PENDING_CAP = 50


def load_pending_links(db: Any) -> list[dict]:
    raw = tg_state_get(db, PENDING_KEY, "[]")
    try:
        data = json.loads(raw) if isinstance(raw, str) else raw
        return data if isinstance(data, list) else []
    except Exception:
        return []


def store_pending_links(db: Any, links: list, source_text: str = "") -> list[int]:
    """追加待转存链接，返回每条的下标（callback_data 用）。封顶保留最近 N 条。"""
    pending = load_pending_links(db)
    indices: list[int] = []
    for link in links:
        pending.append(
            {
                "url": _link_url(link),
                "pan": _link_pan(link),
                "code": _link_code(link),
                "source_text": (source_text or "")[:500],
                "ts": int(time.time()),
                "used": False,
            }
        )
        indices.append(len(pending) - 1)
    if len(pending) > PENDING_CAP:
        drop = len(pending) - PENDING_CAP
        pending = pending[drop:]
        indices = [i - drop for i in indices]
    tg_state_set(db, PENDING_KEY, json.dumps(pending, ensure_ascii=False))
    return indices


def mark_pending_used(db: Any, idx: int) -> None:
    pending = load_pending_links(db)
    if 0 <= idx < len(pending) and isinstance(pending[idx], dict):
        pending[idx]["used"] = True
        tg_state_set(db, PENDING_KEY, json.dumps(pending, ensure_ascii=False))


def pending_to_sharelink(entry: dict) -> Any:
    url = str(entry.get("url") or "")
    pan = str(entry.get("pan") or "")
    code = str(entry.get("code") or "")
    for kwargs in (
        {"pan": pan, "url": url, "code": code},
        {"pan_type": pan, "url": url, "code": code},
        {"url": url, "pan": pan, "password": code},
        {"url": url},
    ):
        try:
            return ShareLink(**kwargs)  # type: ignore[operator]
        except TypeError:
            continue
    try:
        return ShareLink(pan, url, code)  # type: ignore[operator]
    except Exception:
        pass

    class _Link:
        pass

    obj = _Link()
    obj.pan = pan  # type: ignore[attr-defined]
    obj.pan_type = pan  # type: ignore[attr-defined]
    obj.url = url  # type: ignore[attr-defined]
    obj.code = code  # type: ignore[attr-defined]
    obj.password = code  # type: ignore[attr-defined]
    return obj


def transfer_buttons(idx: int) -> list[list[tuple[str, str]]]:
    return [
        [
            ("转存到光鸭", f"xfer:guangya:{idx}"),
            ("转存到115", f"xfer:p115:{idx}"),
            ("转存到123", f"xfer:p123:{idx}"),
            ("忽略", f"xfer:ignore:{idx}"),
        ]
    ]


# ---------------------------------------------------------------------------
# Bot API 客户端
# ---------------------------------------------------------------------------
def _buttons_markup(buttons: Any) -> dict | None:
    """buttons: [[(text, callback_data), ...], ...] 或 [[{text, callback_data}]]。"""
    if not buttons:
        return None
    rows = []
    for row in buttons:
        out_row = []
        for btn in row:
            if isinstance(btn, dict):
                out_row.append({"text": str(btn.get("text", "")), "callback_data": str(btn.get("callback_data", ""))})
            elif isinstance(btn, (list, tuple)) and len(btn) >= 2:
                out_row.append({"text": str(btn[0]), "callback_data": str(btn[1])})
        if out_row:
            rows.append(out_row)
    return {"inline_keyboard": rows} if rows else None


def _chunk_text(text: str, limit: int = 4000) -> list[str]:
    if len(text) <= limit:
        return [text]
    chunks: list[str] = []
    rest = text
    while len(rest) > limit:
        cut = rest.rfind("\n", 0, limit)
        if cut < limit // 2:
            cut = limit
        chunks.append(rest[:cut])
        rest = rest[cut:].lstrip("\n")
    if rest:
        chunks.append(rest)
    return chunks


class TelegramClient:
    def __init__(self, settings: Any = None, client: Any = None):
        self.settings = settings
        self._client = client
        self._own_client = False
        self.timeout = float(_setting(settings, "http_timeout_sec", 15) or 15)

    @property
    def token(self) -> str:
        return str(_setting(self.settings, "tg_bot_token", "") or "").strip()

    @property
    def chat_id(self) -> str:
        return str(_setting(self.settings, "tg_chat_id", "") or "").strip()

    @property
    def allowed_users(self) -> set[int]:
        raw = (
            _setting(self.settings, "tg_allowed_user_ids", "")
            or _setting(self.settings, "tg_allowed_users", "")
            or ""
        )
        users: set[int] = set()
        for part in re.split(r"[,，\s]+", str(raw)):
            part = part.strip()
            if part.isdigit() or (part.startswith("-") and part[1:].isdigit()):
                users.add(int(part))
        if not users and self.chat_id.lstrip("-").isdigit():
            users.add(int(self.chat_id))
        return users

    def is_allowed(self, user_id: Any) -> bool:
        try:
            uid = int(user_id)
        except (TypeError, ValueError):
            return False
        allowed = self.allowed_users
        return uid in allowed if allowed else False

    def _mask(self, text: Any) -> str:
        s = str(text)
        tok = self.token
        if tok:
            s = s.replace(tok, "***")
        return s

    async def _get_client(self):
        if self._client is not None:
            return self._client
        try:
            import httpx  # type: ignore

            self._client = httpx.AsyncClient(timeout=self.timeout + 30, trust_env=False)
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

    async def _post(self, method: str, payload: dict, timeout: float | None = None) -> dict:
        token = self.token
        if not token:
            raise make_error("not_configured", "未配置 TG bot token")
        url = f"https://api.telegram.org/bot{token}/{method}"
        client = await self._get_client()
        if client is not None:
            try:
                resp = await client.post(url, json=payload, timeout=timeout or self.timeout + 30)
            except Exception as exc:
                raise make_error("network", self._mask(f"TG 请求失败：{exc}")) from exc
            try:
                data = resp.json()
            except Exception:
                data = {"ok": False, "error_code": getattr(resp, "status_code", 0), "description": self._mask(getattr(resp, "text", ""))}
            return data if isinstance(data, dict) else {"ok": False, "description": "响应格式异常"}

        def _sync_post() -> dict:
            body = json.dumps(payload).encode("utf-8")
            req = urllib.request.Request(url, data=body, headers={"Content-Type": "application/json"})
            try:
                with urllib.request.urlopen(req, timeout=timeout or self.timeout + 30) as resp:  # noqa: S310
                    return json.loads(resp.read().decode("utf-8", "replace"))
            except urllib.error.HTTPError as e:
                try:
                    return json.loads(e.read().decode("utf-8", "replace"))
                except Exception:
                    return {"ok": False, "error_code": e.code, "description": str(e)}
            except Exception as exc:
                raise make_error("network", self._mask(f"TG 请求失败：{exc}")) from exc

        return await asyncio.to_thread(_sync_post)

    async def _call(self, method: str, payload: dict, timeout: float | None = None, _retried: bool = False) -> Any:
        data = await self._post(method, payload, timeout=timeout)
        if data.get("ok"):
            return data.get("result")
        code = int(data.get("error_code") or 0)
        desc = self._mask(data.get("description") or "TG API 错误")
        if code == 429 and not _retried:
            retry_after = 1
            params = data.get("parameters") or {}
            if isinstance(params, dict) and params.get("retry_after"):
                retry_after = int(params["retry_after"])
            log.warning("TG 限流，%s 秒后重试一次", retry_after)
            await asyncio.sleep(min(retry_after, 60))
            return await self._call(method, payload, timeout=timeout, _retried=True)
        if code == 429:
            raise make_error("throttle", f"TG 限流：{desc}")
        if code in (401, 403):
            raise make_error("auth", f"TG 鉴权失败：{desc}")
        if code >= 500:
            raise make_error("network", f"TG 服务端错误：{desc}")
        raise make_error("invalid", f"TG 请求无效：{desc}")

    async def send_message(
        self,
        text: str,
        chat_id: Any = None,
        buttons: Any = None,
        *,
        disable_notification: bool = False,
    ) -> Any:
        """发送消息（HTML 模式）。动态文本请先用 escape_html 转义；超长自动分片。

        buttons 只挂在最后一片上。返回最后一条消息的 result。
        """
        target = chat_id if chat_id is not None else self.chat_id
        if not target:
            raise make_error("not_configured", "未配置 TG chat_id")
        chunks = _chunk_text(str(text or ""))
        markup = _buttons_markup(buttons)
        result = None
        for i, chunk in enumerate(chunks):
            payload: dict[str, Any] = {
                "chat_id": target,
                "text": chunk,
                "parse_mode": "HTML",
                "link_preview_options": {"is_disabled": True},
            }
            if disable_notification:
                payload["disable_notification"] = True
            if markup and i == len(chunks) - 1:
                payload["reply_markup"] = markup
            try:
                result = await self._call("sendMessage", payload)
            except Exception as exc:
                # 动态文本含未转义 <>& 时 HTML 解析失败：整片转义后重发
                if error_kind(exc) == "invalid" and "parse" in str(exc).lower():
                    payload["text"] = escape_html(chunk)
                    result = await self._call("sendMessage", payload)
                else:
                    raise
        return result

    async def edit_message_text(self, chat_id: Any, message_id: Any, text: str, buttons: Any = None) -> Any:
        payload: dict[str, Any] = {
            "chat_id": chat_id,
            "message_id": message_id,
            "text": _chunk_text(str(text or ""))[0],
            "parse_mode": "HTML",
            "link_preview_options": {"is_disabled": True},
        }
        markup = _buttons_markup(buttons)
        if markup:
            payload["reply_markup"] = markup
        return await self._call("editMessageText", payload)

    async def answer_callback(self, callback_id: str, text: str | None = None, show_alert: bool = False) -> Any:
        payload: dict[str, Any] = {"callback_query_id": callback_id}
        if text:
            payload["text"] = text[:200]
        if show_alert:
            payload["show_alert"] = True
        return await self._call("answerCallbackQuery", payload)

    async def get_updates(self, offset: int | None = None, timeout: int = 25) -> list[dict]:
        payload: dict[str, Any] = {
            "timeout": int(timeout),
            "allowed_updates": ["message", "callback_query"],
        }
        if offset:
            payload["offset"] = int(offset)
        result = await self._call("getUpdates", payload, timeout=float(timeout) + 15)
        return result if isinstance(result, list) else []

    async def set_my_commands(self) -> Any:
        commands = [
            {"command": "status", "description": "查看运行状态"},
            {"command": "tesee_subs", "description": "查看订阅列表"},
            {"command": "checkin", "description": "立即签到"},
            {"command": "radar", "description": "立即检查雷达"},
            {"command": "help", "description": "帮助"},
        ]
        return await self._call("setMyCommands", {"commands": commands})


# ---------------------------------------------------------------------------
# 更新处理（命令 / 转发 / 按钮回调）
# ---------------------------------------------------------------------------
HELP_TEXT = (
    "<b>Tesee 机器人</b>\n"
    "/status 运行状态\n"
    "/subs 订阅列表\n"
    "/checkin 立即签到\n"
    "/radar 立即检查雷达\n"
    "/help 帮助\n\n"
    "把资源帖转发给我，或直接粘贴网盘分享链接，我会给出转存按钮。"
)

PAN_LABELS = {"guangya": "光鸭", "p115": "115", "p123": "123"}


def _extract_hrefs(message: dict) -> list[str]:
    hrefs: list[str] = []
    text = message.get("text") or message.get("caption") or ""
    for key in ("entities", "caption_entities"):
        for ent in message.get(key) or []:
            if not isinstance(ent, dict):
                continue
            if ent.get("type") == "text_link" and ent.get("url"):
                hrefs.append(str(ent["url"]))
            elif ent.get("type") == "url":
                off, ln = int(ent.get("offset") or 0), int(ent.get("length") or 0)
                if text and ln:
                    hrefs.append(text[off:off + ln])
    return hrefs


class BotRunner:
    """处理 getUpdates 的更新。ctx 提供业务回调：

    on_status() / on_subs() / on_checkin() / on_radar() -> str（可 async）
    on_transfer_link(sharelink, source_text, target_pan=...) -> str 或结果对象
    on_forward(text, hrefs) -> str | None（返回字符串表示已接管处理）
    未提供 ctx 时用 services（subs_engine/checkin_engine/transfer_engine/db）拼默认实现。
    """

    def __init__(
        self,
        settings: Any = None,
        db: Any = None,
        tg_client: TelegramClient | None = None,
        ctx: Any = None,
        **services: Any,
    ):
        self.settings = settings
        self.db = db
        self.tg = tg_client or TelegramClient(settings)
        self.services = services
        self.ctx = ctx if ctx is not None else self._default_ctx()

    # -- 默认业务回调 --
    def _default_ctx(self):
        runner = self

        class _Ctx:
            async def on_status(self_inner):
                models = _load_models()
                if models is not None and runner.db is not None:
                    fn = getattr(models, "dashboard_stats", None)
                    if callable(fn):
                        try:
                            stats = fn(runner.db)
                            if isinstance(stats, dict) and stats:
                                labels = [
                                    ("subs_enabled", "启用订阅"),
                                    ("subs_following", "追更中"),
                                    ("subs_done", "已完结"),
                                    ("transfers_today", "今日转存"),
                                    ("transfers_ok", "转存成功"),
                                    ("transfers_failed", "转存失败"),
                                    ("unlocks_today", "今日解锁"),
                                    ("checkins_today", "今日签到"),
                                ]
                                lines = ["<b>Tesee 状态</b>"]
                                for key, label in labels:
                                    if key in stats:
                                        lines.append(f"{label}：{escape_html(stats[key])}")
                                points = stats.get("points")
                                if isinstance(points, dict) and points:
                                    for site, val in points.items():
                                        lines.append(f"{escape_html(site)} 积分：{escape_html(val)}")
                                if len(lines) > 1:
                                    return "\n".join(lines)
                        except Exception:
                            log.exception("dashboard_stats 失败")
                return "Tesee 运行中。"

            async def on_subs(self_inner):
                models = _load_models()
                subs = []
                if models is not None and runner.db is not None:
                    fn = getattr(models, "list_subs", None)
                    if callable(fn):
                        try:
                            subs = list(fn(runner.db) or [])
                        except Exception:
                            subs = []
                if not subs and runner.db is not None:
                    try:
                        subs = list(runner.db.query_all("SELECT * FROM tesee_subs ORDER BY id") or [])
                    except Exception:
                        subs = []
                if not subs:
                    return "暂无订阅。"
                lines = ["<b>订阅列表</b>"]
                for s in subs[:30]:
                    title = s.get("title") if isinstance(s, dict) else getattr(s, "title", "")
                    reason = s.get("state_reason") if isinstance(s, dict) else getattr(s, "state_reason", "")
                    lines.append(f"· {escape_html(title)} {escape_html(reason or '')}".rstrip())
                return "\n".join(lines)

            async def on_checkin(self_inner):
                engine = runner.services.get("checkin_engine")
                if engine is None:
                    return "签到引擎未就绪。"
                summary = await _call_maybe_async(engine.run_once, force=True)
                if isinstance(summary, dict) and summary.get("text"):
                    return str(summary["text"])
                return "签到完成。"

            async def on_radar(self_inner):
                engine = runner.services.get("subs_engine")
                if engine is None:
                    return "雷达引擎未就绪。"
                summary = await _call_maybe_async(engine.run_radar_once)
                if isinstance(summary, dict):
                    return (
                        f"雷达检查完成：新帖 {summary.get('posts', 0)}，"
                        f"命中订阅 {summary.get('matched', 0)}，转存 {summary.get('transferred', 0)}。"
                    )
                return "雷达检查完成。"

            async def on_transfer_link(self_inner, link, source_text="", target_pan=None):
                engine = runner.services.get("transfer_engine")
                if engine is None:
                    subs_engine = runner.services.get("subs_engine")
                    engine = getattr(subs_engine, "transfer_engine", None) if subs_engine else None
                if engine is None:
                    return "转存引擎未就绪。"
                result = await _call_maybe_async(
                    engine.transfer_link, link, target_pan=target_pan, source="tg"
                )
                ok = getattr(result, "ok", None)
                if ok is None and isinstance(result, dict):
                    ok = result.get("ok")
                msg = ""
                for attr in ("message", "detail", "error"):
                    val = result.get(attr) if isinstance(result, dict) else getattr(result, attr, None)
                    if val:
                        msg = str(val)
                        break
                label = PAN_LABELS.get(str(target_pan or ""), str(target_pan or "目标网盘"))
                return f"✅ 已转存到{label}。{msg}".strip() if ok else f"❌ 转存失败：{msg or '未知错误'}"

            async def on_forward(self_inner, text, hrefs):
                return None  # 交回默认链接按钮流程

        return _Ctx()

    # -- 主处理 --
    async def handle_update(self, update: dict, ctx: Any = None) -> None:
        ctx = ctx if ctx is not None else self.ctx
        update_id = update.get("update_id")
        try:
            if isinstance(update.get("message"), dict):
                await self._handle_message(update["message"], ctx)
            elif isinstance(update.get("callback_query"), dict):
                await self._handle_callback(update["callback_query"], ctx)
        except Exception:
            log.exception("处理 TG 更新失败 update_id=%s", update_id)
        finally:
            if update_id is not None and self.db is not None:
                try:
                    tg_state_set(self.db, "last_update_id", int(update_id) + 1)
                except Exception:
                    log.exception("持久化 last_update_id 失败")

    async def _reply(self, chat_id: Any, text: str, buttons: Any = None):
        try:
            await self.tg.send_message(text, chat_id=chat_id, buttons=buttons)
        except Exception:
            log.exception("TG 回复发送失败")

    async def _handle_message(self, message: dict, ctx: Any):
        # 收链接转存机器人（启用时优先接管私聊链接消息；命令与
        # 未启用时保持原有按钮流程）
        link_bot = self.services.get("link_bot")
        if link_bot is not None:
            try:
                if link_bot.enabled():
                    handled = await link_bot.handle_message(
                        message, self._reply)
                    if handled:
                        return
            except Exception:
                log.exception("TG 收链接处理失败，回落原流程")
        sender = message.get("from") or {}
        if not self.tg.is_allowed(sender.get("id")):
            return  # 非白名单静默忽略
        chat_id = (message.get("chat") or {}).get("id")
        text = str(message.get("text") or message.get("caption") or "").strip()

        if text.startswith("/"):
            cmd = text.split()[0][1:].split("@")[0].lower()
            if cmd in ("start", "help"):
                await self._reply(chat_id, HELP_TEXT)
            elif cmd == "status":
                await self._reply(chat_id, str(await self._ctx_call(ctx, "on_status") or "Tesee 运行中。"))
            elif cmd == "tesee_subs":
                await self._reply(chat_id, str(await self._ctx_call(ctx, "on_subs") or "暂无订阅。"))
            elif cmd == "checkin":
                await self._reply(chat_id, "正在签到…")
                await self._reply(chat_id, str(await self._ctx_call(ctx, "on_checkin") or "签到完成。"))
            elif cmd == "radar":
                await self._reply(chat_id, "正在检查雷达…")
                await self._reply(chat_id, str(await self._ctx_call(ctx, "on_radar") or "雷达检查完成。"))
            else:
                await self._reply(chat_id, "未知命令。\n\n" + HELP_TEXT)
            return

        hrefs = _extract_hrefs(message)
        forwarded = await self._ctx_call(ctx, "on_forward", text, hrefs)
        if isinstance(forwarded, str) and forwarded:
            await self._reply(chat_id, forwarded)
            return

        links = _parse_links(text, hrefs)
        if not links:
            await self._reply(chat_id, "没识别到分享链接。把资源帖转发给我，或粘贴 115/123/光鸭链接即可。")
            return
        links = links[:5]
        indices = store_pending_links(self.db, links, source_text=text) if self.db is not None else list(range(len(links)))
        for link, idx in zip(links, indices):
            pan = _link_pan(link)
            label = PAN_LABELS.get(pan, pan or "未知网盘")
            code = _link_code(link)
            head = f"识别到{label}链接"
            if code:
                head += f"（提取码 {escape_html(code)}）"
            body = f"{head}\n<code>{escape_html(_link_url(link))}</code>\n选择转存目标："
            await self._reply(chat_id, body, buttons=transfer_buttons(idx))

    async def _handle_callback(self, callback: dict, ctx: Any):
        sender = callback.get("from") or {}
        if not self.tg.is_allowed(sender.get("id")):
            return
        callback_id = str(callback.get("id") or "")
        data = str(callback.get("data") or "")
        message = callback.get("message") or {}
        chat_id = (message.get("chat") or {}).get("id")
        message_id = message.get("message_id")

        m = re.match(r"^xfer:([a-z0-9]+):(\d+)$", data)
        if not m:
            await self._safe_answer(callback_id, "未知操作")
            return
        pan, idx = m.group(1), int(m.group(2))
        if pan == "ignore":
            await self._safe_answer(callback_id, "已忽略")
            if self.db is not None:
                mark_pending_used(self.db, idx)
            await self._safe_edit(chat_id, message_id, "已忽略该链接。")
            return

        pending = load_pending_links(self.db) if self.db is not None else []
        if idx >= len(pending) or not isinstance(pending[idx], dict):
            await self._safe_answer(callback_id, "链接已过期，请重新转发", show_alert=True)
            return
        entry = pending[idx]
        if entry.get("used"):
            await self._safe_answer(callback_id, "该链接已处理过")
            return
        await self._safe_answer(callback_id, f"正在转存到{PAN_LABELS.get(pan, pan)}…")
        link = pending_to_sharelink(entry)
        result_text = await self._ctx_call(
            ctx, "on_transfer_link", link, str(entry.get("source_text") or ""), target_pan=pan
        )
        if self.db is not None:
            mark_pending_used(self.db, idx)
        text_out = str(result_text) if result_text else "转存完成。"
        await self._safe_edit(chat_id, message_id, text_out)

    async def _safe_answer(self, callback_id: str, text: str, show_alert: bool = False):
        if not callback_id:
            return
        try:
            await self.tg.answer_callback(callback_id, text, show_alert=show_alert)
        except Exception:
            log.exception("answerCallbackQuery 失败")

    async def _safe_edit(self, chat_id: Any, message_id: Any, text: str):
        if chat_id is None or message_id is None:
            await self._reply(chat_id, text)
            return
        try:
            await self.tg.edit_message_text(chat_id, message_id, text)
        except Exception:
            log.exception("editMessageText 失败，改发新消息")
            await self._reply(chat_id, text)

    async def _ctx_call(self, ctx: Any, name: str, *args: Any, **kwargs: Any) -> Any:
        fn = getattr(ctx, name, None) if ctx is not None else None
        if not callable(fn):
            return None
        try:
            return await _call_maybe_async(fn, *args, **kwargs)
        except TypeError:
            # 回调签名不带 target_pan 等可选参时退回位置参
            try:
                return await _call_maybe_async(fn, *args)
            except Exception:
                log.exception("ctx.%s 调用失败", name)
                return None
        except Exception:
            log.exception("ctx.%s 调用失败", name)
            return None

    # -- 长轮询 --
    async def poll_once(self, timeout: int = 25) -> int:
        offset_raw = tg_state_get(self.db, "last_update_id", 0) if self.db is not None else 0
        try:
            offset = int(offset_raw or 0)
        except (TypeError, ValueError):
            offset = 0
        updates = await self.tg.get_updates(offset=offset or None, timeout=timeout)
        link_bot = self.services.get("link_bot")
        if link_bot is not None:
            try:
                link_bot.note_poll()
            except Exception:
                pass
        for update in updates:
            await self.handle_update(update)
        return len(updates)

    async def run_forever(self, stop_event: asyncio.Event | None = None):
        if not self.tg.token:
            log.info("未配置 TG bot token，跳过 TG 长轮询")
            return
        try:
            await self.tg.set_my_commands()
        except Exception:
            log.exception("setMyCommands 失败（忽略）")
        failures = 0
        while stop_event is None or not stop_event.is_set():
            try:
                await self.poll_once(timeout=25)
                failures = 0
            except asyncio.CancelledError:
                raise
            except Exception as exc:
                failures += 1
                log.warning("TG 长轮询失败（第 %s 次）：%s", failures, self.tg._mask(exc))
                await asyncio.sleep(min(60, 5 * failures))
