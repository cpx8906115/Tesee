"""TG 收链接转存机器人：管理员私聊发 115/光鸭/123 分享链接 ->
自动转存 -> 触发对应归档任务 -> 回复结果。

接入方式：复用既有 BotRunner 长轮询（getUpdates，offset 持久化在
tesee_tg_state 防重复处理，网络失败退避重试），不依赖公网 webhook。
本服务只处理「链接自动转存」一条线：BotRunner 在消息处理前把
私聊消息交给本服务；命令（/status 等）与按钮流程保持原有行为。

权限：仅 tg_admin_ids（空时回落 tg_allowed_user_ids）内的用户、
仅私聊；其他人/群聊静默忽略（记日志不回复）。

转存目标沿用 TransferEngine 现有配置（{pan}_target_dir 设置；
光鸭默认落「来自：分享」）；转存后经归档触发协调器内部触发
对应归档任务（与归档轮询共用互斥与防抖），等待归档
结果后回复。机器人 token 与管理员 ID 只经设置注入，代码不含
任何真实值。
"""

from __future__ import annotations

import asyncio
import json
import logging
import re
from datetime import datetime, timezone
from typing import Any

from .tesee.clients.tg import _extract_hrefs, escape_html
from .tesee.engine.links import (
    PAN_115, PAN_123, PAN_GUANGYA, HDHavenTarget, Re0Target,
    parse_hdhaven_targets, parse_re0_targets, parse_share_links,
)

logger = logging.getLogger("mymedia.tg_link_bot")

SUPPORTED_PANS = {PAN_115, PAN_GUANGYA, PAN_123}
PAN_LABELS = {PAN_115: "115", PAN_GUANGYA: "光鸭", PAN_123: "123",
              "p115": "115", "p123": "123"}
# 网盘 -> 归档任务匹配关键词（watch_dir 或任务名包含即命中）
_PAN_TASK_HINTS = {
    PAN_115: ("115open", "115"),
    PAN_GUANGYA: ("光鸭", "GY"),
    PAN_123: ("123",),
}

HELP_TEXT = (
    "<b>Tesee 收链接转存</b>\n"
    "把 115 / 光鸭 / 123 的分享链接发给我（可带提取码，一条消息"
    "可多条），我会自动转存并触发归档，完成后回复结果。\n"
    "HDHaven 帖子链接或帖子文本也可以直接发：我会解锁并转存"
    "（需积分时会先请你回复「确认」）。\n"
    "影巢（re0.me）资源链接也可以直接发：我会解锁并转存"
    "（需积分时会先请你回复「确认」）。\n"
    "其他命令：/status 运行状态、/subs 订阅列表、/help 帮助。"
)

_HD_CONFIRM_WORDS = {"确认", "确认解锁", "yes", "ok"}
_HD_PENDING_TTL_SEC = 600

_STATUS_REPLIES = {
    "invalid_link": "链接已失效或提取码错误，请确认链接与提取码后重发。",
    "needs_login": "网盘未登录（或登录已失效），请先在 Tesee 设置中心登录该网盘后重发。",
    "needs_manual": "网盘要求人工验证（验证码/风控），请在网盘端处理后重发。",
    "exists": "已转存过，不重复转存。",
}


def _now_iso() -> str:
    return datetime.now(timezone.utc).astimezone().isoformat(
        timespec="seconds")


def _parse_admin_ids(raw: Any) -> set[int]:
    ids: set[int] = set()
    for part in re.split(r"[,，\s]+", str(raw or "")):
        part = part.strip()
        if part.isdigit() or (part.startswith("-") and part[1:].isdigit()):
            ids.add(int(part))
    return ids


def humanize_failure(status: str, message: str) -> str:
    """转存失败状态 -> 人话回复。"""
    status = str(status or "").lower()
    if status in _STATUS_REPLIES:
        return _STATUS_REPLIES[status]
    msg = str(message or "")
    if "解析失败" in msg:
        # 解析/查询失败不等于链接失效，原样报告，避免误报失效
        return msg
    lowered = msg.lower()
    if any(h in lowered for h in ("429", "限流", "频繁", "配额", "quota")):
        return "网盘限流，请稍后再发一次。"
    if any(h in msg for h in ("登录", "未配置")) or "token" in lowered:
        return "网盘未登录（或未配置），请先在 Tesee 设置中心登录该网盘后重发。"
    if any(h in msg for h in ("失效", "不存在", "已删除", "提取码")):
        return "链接已失效或提取码错误，请确认后重发。"
    return f"转存失败：{msg or '未知错误'}"


class TgLinkBotService:
    """收链接转存服务（挂在 BotRunner.services["link_bot"]）。"""

    def __init__(
        self, db: Any, settings: Any,
        transfer_engine: Any = None,
        archive_trigger: Any = None,
        archive_settle_sec: float = 1.0,
        hdhaven_direct: Any = None,
        re0_direct: Any = None,
    ) -> None:
        self.db = db
        self.settings = settings
        self.transfer_engine = transfer_engine
        self.archive_trigger = archive_trigger
        self.archive_settle_sec = archive_settle_sec
        self.hdhaven_direct = hdhaven_direct
        self.re0_direct = re0_direct

    # -- 设置 ------------------------------------------------------------
    def _get(self, key: str, default: str = "") -> str:
        try:
            value = self.settings.get(key, default)
        except Exception:
            return default
        return default if value is None else str(value)

    def admin_ids(self) -> set[int]:
        ids = _parse_admin_ids(self._get("tg_admin_ids"))
        if not ids:
            ids = _parse_admin_ids(self._get("tg_allowed_user_ids"))
        return ids

    def enabled(self) -> bool:
        flag = self._get("tg_link_bot_enabled", "0").strip().lower()
        if flag not in ("1", "true", "yes", "on"):
            return False
        if not self.admin_ids():
            return False
        try:
            token = self.settings.get_secret("tg_bot_token")
        except Exception:
            token = self._get("tg_bot_token")
        return bool(str(token or "").strip())

    def note_poll(self) -> None:
        """长轮询成功一轮后记录时间（面板连接状态用）。"""
        try:
            self.settings.set("tg_link_bot_last_poll_at", _now_iso())
        except Exception:
            pass

    # -- 记录 ------------------------------------------------------------
    def _record_recent(self, pan: str, status: str, text: str) -> None:
        try:
            raw = self._get("tg_link_bot_recent", "[]")
            items = json.loads(raw) if raw.strip() else []
            if not isinstance(items, list):
                items = []
        except (TypeError, ValueError):
            items = []
        items.insert(0, {
            "at": _now_iso(), "pan": pan, "status": status,
            "text": text[:200],
        })
        try:
            self.settings.set(
                "tg_link_bot_recent",
                json.dumps(items[:10], ensure_ascii=False))
            self.settings.set("tg_link_bot_last_message_at", _now_iso())
        except Exception:
            pass

    # -- 归档触发 ----------------------------------------------------------
    def _archive_task_for_pan(self, pan: str) -> dict | None:
        hints = _PAN_TASK_HINTS.get(pan, ())
        try:
            tasks = self.db.list_tasks()
        except Exception:
            return None
        for task in tasks:
            haystack = f"{task.get('name') or ''} {task.get('watch_dir') or ''}"
            if any(hint in haystack for hint in hints):
                return task
        return None

    async def _trigger_archive(self, pan: str) -> str:
        """触发对应归档任务并等待结果，返回给用户的归档说明。"""
        task = self._archive_task_for_pan(pan)
        if task is None or self.archive_trigger is None:
            return "未找到对应归档任务，文件已转存待手动归档。"
        task_id = int(task.get("id") or 0)
        results: list[dict] = []
        try:
            outcome = await self.archive_trigger.trigger(
                task_id, source="tg", wait=True)
            results = list(outcome.get("results") or [])
            if not results:
                # 首轮只登记文件稳定性，稍等后补触发一轮取归档结果
                if self.archive_settle_sec > 0:
                    await asyncio.sleep(self.archive_settle_sec)
                outcome = await self.archive_trigger.trigger(
                    task_id, source="tg", wait=True)
                results = list(outcome.get("results") or [])
        except Exception as exc:  # noqa: BLE001
            logger.exception("TG 触发归档失败")
            return f"归档触发失败：{exc}"
        if not results:
            return "已转存，归档将在下一轮轮询处理（文件稳定性确认中）。"
        lines: list[str] = []
        for result in results:
            status = str(result.get("status") or "")
            name = str(result.get("file_name") or "")
            if status == "success":
                lines.append(
                    f"已归档：{name} → {result.get('target_path') or ''}")
            elif status == "dry_run":
                lines.append(
                    f"预演模式仅计划：{name} → "
                    f"{result.get('target_path') or ''}")
            elif status == "skipped_conflict":
                lines.append(f"已存在同名文件跳过：{name}")
            elif status == "unmatched":
                lines.append(
                    f"未匹配到 TMDB，留在待归档目录：{name}")
            else:
                lines.append(
                    f"归档失败：{name}（{result.get('error') or '未知原因'}）")
        return "\n".join(lines)

    # -- 消息处理 ----------------------------------------------------------
    async def handle_message(self, message: dict, reply) -> bool:
        """处理一条 TG 消息；返回 True 表示已接管（BotRunner 不再走
        旧流程），False 表示交回旧流程（命令等）。"""
        sender = message.get("from") or {}
        chat = message.get("chat") or {}
        chat_type = str(chat.get("type") or "")
        text = str(message.get("text") or message.get("caption") or "")
        stripped = text.strip()
        is_command = stripped.startswith("/")
        if chat_type != "private":
            if is_command:
                return False
            logger.info(
                "TG 收链接：忽略群聊消息 chat=%s user=%s",
                chat.get("id"), sender.get("id"))
            return True
        try:
            user_id = int(sender.get("id"))
        except (TypeError, ValueError):
            user_id = 0
        if user_id not in self.admin_ids():
            logger.info("TG 收链接：忽略非管理员消息 user=%s", user_id)
            return True
        if is_command:
            cmd = stripped.split()[0][1:].split("@")[0].lower()
            if cmd in ("start", "help"):
                await reply(chat.get("id"), HELP_TEXT)
                return True
            return False

        chat_id = chat.get("id")
        # HDHaven/影巢待确认解锁：管理员回复「确认」后执行
        if stripped.lower() in _HD_CONFIRM_WORDS:
            pending = self._pop_hd_pending(user_id)
            if pending is not None:
                await reply(chat_id, "收到确认，解锁转存中…")
                await self._process_hdhaven(pending, chat_id, reply, confirm=True)
                return True
            re0_pending = self._pop_re0_pending(user_id)
            if re0_pending is not None:
                await reply(chat_id, "收到确认，解锁转存中…")
                await self._process_re0(re0_pending, chat_id, reply, confirm=True)
                return True

        hrefs = _extract_hrefs(message)
        hd_targets = parse_hdhaven_targets(text, hrefs)
        re0_targets = parse_re0_targets(text, hrefs)
        links = [
            link for link in parse_share_links(text, hrefs)
            if link.pan in SUPPORTED_PANS
        ]
        if not links and not hd_targets and not re0_targets:
            await reply(chat.get("id"), HELP_TEXT)
            return True

        if links:
            await reply(
                chat_id,
                f"收到 {len(links)} 条链接，转存中…")
            for link in links:
                await self._process_link(link, chat_id, reply)
        for target in hd_targets:
            await self._process_hdhaven(target, chat_id, reply, user_id=user_id)
        for target in re0_targets:
            await self._process_re0(target, chat_id, reply, user_id=user_id)
        return True

    # -- HDHaven 直达 ------------------------------------------------------
    def _hd_pending_store(self) -> dict:
        try:
            raw = self._get("tg_hdhaven_pending", "{}")
            data = json.loads(raw) if raw.strip() else {}
            return data if isinstance(data, dict) else {}
        except (TypeError, ValueError):
            return {}

    def _save_hd_pending(self, user_id: int, target: HDHavenTarget) -> None:
        import time

        store = self._hd_pending_store()
        store[str(user_id)] = {
            "slug": target.slug, "tmdb_id": target.tmdb_id,
            "pan_pref": target.pan_pref, "title_hint": target.title_hint,
            "media_type_hint": target.media_type_hint,
            "quality_hints": list(target.quality_hints),
            "raw": target.raw,
            "expires_at": time.time() + _HD_PENDING_TTL_SEC,
        }
        try:
            self.settings.set(
                "tg_hdhaven_pending", json.dumps(store, ensure_ascii=False))
        except Exception:
            pass

    def _pop_hd_pending(self, user_id: int) -> HDHavenTarget | None:
        import time

        store = self._hd_pending_store()
        entry = store.pop(str(user_id), None)
        try:
            self.settings.set(
                "tg_hdhaven_pending", json.dumps(store, ensure_ascii=False))
        except Exception:
            pass
        if not isinstance(entry, dict):
            return None
        if float(entry.get("expires_at") or 0) < time.time():
            return None
        return HDHavenTarget(
            slug=str(entry.get("slug") or ""),
            tmdb_id=str(entry.get("tmdb_id") or ""),
            pan_pref=str(entry.get("pan_pref") or ""),
            title_hint=str(entry.get("title_hint") or ""),
            media_type_hint=str(entry.get("media_type_hint") or ""),
            quality_hints=tuple(entry.get("quality_hints") or ()),
            raw=str(entry.get("raw") or ""))

    async def _process_hdhaven(self, target: HDHavenTarget, chat_id: Any,
                               reply, *, confirm: bool = False,
                               user_id: int = 0) -> None:
        service = self.hdhaven_direct
        if service is None:
            await reply(chat_id, "HDHaven 直达转存未就绪，请稍后再试。")
            return
        await reply(chat_id, "收到 HDHaven 资源，处理中…")
        try:
            result = await service.execute(
                target, confirm=confirm, source="tg_hdhaven_direct",
                notify=False)
        except Exception as exc:  # noqa: BLE001
            logger.exception("TG HDHaven 直达失败")
            text = f"❌ HDHaven：{humanize_failure('', str(exc))}"
            await reply(chat_id, text)
            self._record_recent("hdhaven", "failed", text)
            return
        status = str(getattr(result, "status", "") or "")
        title = str(getattr(result, "title", "") or target.title_hint or "该资源")
        pan = str(getattr(result, "pan", "") or "")
        label = PAN_LABELS.get(pan, pan or "网盘")
        if status == "needs_confirm":
            if user_id:
                self._save_hd_pending(user_id, target)
            cost = int(getattr(result, "points_cost", 0) or 0)
            balance = getattr(result, "points_balance", None)
            balance_text = f"（余额 {balance}）" if balance is not None else ""
            text = (
                f"🔒 《{escape_html(title)}》解锁需 {cost} 积分{balance_text}，"
                "回复「确认」继续（10 分钟内有效）。")
            await reply(chat_id, text)
            self._record_recent("hdhaven", "needs_confirm", text)
            return
        if status in ("ok", "exists"):
            archive_text = await self._trigger_archive(pan)
            cost = int(getattr(result, "points_cost", 0) or 0)
            size_text = str(getattr(result, "size_text", "") or "")
            head = f"✅ HDHaven《{escape_html(title)}》已转存到{label}"
            if size_text:
                head += f"（{escape_html(size_text)}）"
            head += f"，积分消耗 {cost}。"
            if status == "exists":
                head = f"♻️ HDHaven《{escape_html(title)}》已转存过，不重复转存。"
            text = f"{head}\n{archive_text}"
            await reply(chat_id, text)
            self._record_recent(pan or "hdhaven", status, text)
            return
        message = str(getattr(result, "message", "") or "")
        text = f"❌ HDHaven：{humanize_failure(status, message)}"
        await reply(chat_id, text)
        self._record_recent(pan or "hdhaven", status or "failed", text)

    # -- 影巢直达 ----------------------------------------------------------
    def _re0_pending_store(self) -> dict:
        try:
            raw = self._get("tg_re0_pending", "{}")
            data = json.loads(raw) if raw.strip() else {}
            return data if isinstance(data, dict) else {}
        except (TypeError, ValueError):
            return {}

    def _save_re0_pending(self, user_id: int, target: Re0Target) -> None:
        import time

        store = self._re0_pending_store()
        store[str(user_id)] = {
            "slug": target.slug, "media_slug": target.media_slug,
            "tmdb_id": target.tmdb_id, "pan_pref": target.pan_pref,
            "title_hint": target.title_hint,
            "media_type_hint": target.media_type_hint,
            "quality_hints": list(target.quality_hints),
            "raw": target.raw,
            "expires_at": time.time() + _HD_PENDING_TTL_SEC,
        }
        try:
            self.settings.set(
                "tg_re0_pending", json.dumps(store, ensure_ascii=False))
        except Exception:
            pass

    def _pop_re0_pending(self, user_id: int) -> Re0Target | None:
        import time

        store = self._re0_pending_store()
        entry = store.pop(str(user_id), None)
        try:
            self.settings.set(
                "tg_re0_pending", json.dumps(store, ensure_ascii=False))
        except Exception:
            pass
        if not isinstance(entry, dict):
            return None
        if float(entry.get("expires_at") or 0) < time.time():
            return None
        return Re0Target(
            slug=str(entry.get("slug") or ""),
            media_slug=str(entry.get("media_slug") or ""),
            tmdb_id=str(entry.get("tmdb_id") or ""),
            pan_pref=str(entry.get("pan_pref") or ""),
            title_hint=str(entry.get("title_hint") or ""),
            media_type_hint=str(entry.get("media_type_hint") or ""),
            quality_hints=tuple(entry.get("quality_hints") or ()),
            raw=str(entry.get("raw") or ""))

    async def _process_re0(self, target: Re0Target, chat_id: Any,
                           reply, *, confirm: bool = False,
                           user_id: int = 0) -> None:
        service = self.re0_direct
        if service is None:
            await reply(chat_id, "影巢直达转存未就绪，请稍后再试。")
            return
        await reply(chat_id, "收到影巢资源，处理中…")
        try:
            result = await service.execute(
                target, confirm=confirm, source="tg_re0_direct",
                notify=False)
        except Exception as exc:  # noqa: BLE001
            logger.exception("TG 影巢直达失败")
            text = f"❌ 影巢：{humanize_failure('', str(exc))}"
            await reply(chat_id, text)
            self._record_recent("re0", "failed", text)
            return
        status = str(getattr(result, "status", "") or "")
        title = str(getattr(result, "title", "") or target.title_hint or "该资源")
        pan = str(getattr(result, "pan", "") or "")
        label = PAN_LABELS.get(pan, pan or "网盘")
        if status == "needs_confirm":
            if user_id:
                self._save_re0_pending(user_id, target)
            cost = int(getattr(result, "points_cost", 0) or 0)
            balance = getattr(result, "points_balance", None)
            balance_text = f"（余额 {balance}）" if balance is not None else ""
            text = (
                f"🔒 《{escape_html(title)}》解锁需 {cost} 积分{balance_text}，"
                "回复「确认」继续（10 分钟内有效）。")
            await reply(chat_id, text)
            self._record_recent("re0", "needs_confirm", text)
            return
        if status in ("ok", "exists"):
            archive_text = await self._trigger_archive(pan)
            cost = int(getattr(result, "points_cost", 0) or 0)
            size_text = str(getattr(result, "size_text", "") or "")
            head = f"✅ 影巢《{escape_html(title)}》已转存到{label}"
            if size_text:
                head += f"（{escape_html(size_text)}）"
            head += f"，积分消耗 {cost}。"
            if status == "exists":
                head = f"♻️ 影巢《{escape_html(title)}》已转存过，不重复转存。"
            text = f"{head}\n{archive_text}"
            await reply(chat_id, text)
            self._record_recent(pan or "re0", status, text)
            return
        message = str(getattr(result, "message", "") or "")
        text = f"❌ 影巢：{humanize_failure(status, message)}"
        await reply(chat_id, text)
        self._record_recent(pan or "re0", status or "failed", text)

    async def _process_link(self, link: Any, chat_id: Any, reply) -> None:
        pan = str(getattr(link, "pan", "") or "")
        label = PAN_LABELS.get(pan, pan)
        engine = self.transfer_engine
        if engine is None:
            await reply(chat_id, "转存引擎未就绪，请稍后再试。")
            return
        try:
            result = await engine.transfer_link(
                link, source="tg_link_bot", notify=False)
        except Exception as exc:  # noqa: BLE001
            logger.exception("TG 转存调用失败")
            text = f"❌ {label}：{humanize_failure('', str(exc))}"
            await reply(chat_id, text)
            self._record_recent(pan, "failed", text)
            return
        ok = bool(getattr(result, "ok", False)
                  if not isinstance(result, dict)
                  else result.get("ok"))
        status = str(
            (result.get("status") if isinstance(result, dict)
             else getattr(result, "status", "")) or "")
        message = str(
            (result.get("message") if isinstance(result, dict)
             else getattr(result, "message", ""))
            or (result.get("detail") if isinstance(result, dict)
                else getattr(result, "detail", ""))
            or "")
        if status == "exists" or (ok and status == "exists"):
            archive_text = await self._trigger_archive(pan)
            text = f"♻️ {label}：已转存过，不重复转存。{archive_text}"
            await reply(chat_id, text)
            self._record_recent(pan, "exists", text)
            return
        if not ok:
            text = f"❌ {label}：{humanize_failure(status, message)}"
            await reply(chat_id, text)
            self._record_recent(pan, status or "failed", text)
            return
        landed = ""
        landed_names = (
            result.get("landed_names") if isinstance(result, dict)
            else getattr(result, "landed_names", None))
        if landed_names:
            landed = "、".join(str(n) for n in list(landed_names)[:5])
        archive_text = await self._trigger_archive(pan)
        head = f"✅ {label} 转存成功"
        if landed:
            head += f"：{escape_html(landed)}"
        text = f"{head}\n{archive_text}"
        await reply(chat_id, text)
        self._record_recent(pan, "ok", text)
