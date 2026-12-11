"""AI 助手：对话页后端，工具白名单硬编码，写工具必须页面二次确认。

安全口径（硬性）：
- 工具注册表白名单硬编码：只读工具（查订阅/缺集/播放/积分/归档历史）
  可直接执行；写工具（建订阅/触发订阅轮询/触发字幕补全）只生成待确认
  动作卡，用户在页面点确认后才执行并记录；
- 白名单外工具（任意命令/文件执行类等）一律拒绝，LLM 也无法绕过：
  工具分发只认本模块注册表，不做动态导入/反射调用。

对话走现有 AI 配置（ai_base_url/ai_model/ai_api_key，千问 qwen4-max，
OpenAI 兼容 tool calling）。AI 未配置或调用失败时回落关键词路由，
保证离线可用且行为可测。对话历史落库 mp_chat_history。
"""

from __future__ import annotations

import json
import re
from dataclasses import dataclass, field
from typing import Any

import httpx

from ..tesee import models as tesee_models
from . import models
from .common import sget, sget_secret
from .subs_service import create_subscription

READ_TOOLS = {
    "get_subs_status": "查询订阅状态（可按标题过滤）",
    "get_missing_episodes": "查询全库缺集扫描结果（可按剧名过滤）",
    "get_play_records": "查询最近播放记录",
    "get_points": "查询积分资源站（HDHaven）/聚影积分",
    "get_archive_history": "查询最近归档历史",
}
WRITE_TOOLS = {
    "create_sub": "新建订阅（需用户确认）",
    "trigger_subs_poll": "触发一轮订阅轮询（需用户确认）",
    "trigger_subtitle_fill": "触发字幕补全（需用户确认）",
}
ALL_TOOLS = {**READ_TOOLS, **WRITE_TOOLS}

TOOL_SPECS: list[dict] = [
    {
        "type": "function",
        "function": {
            "name": name,
            "description": desc,
            "parameters": {
                "type": "object",
                "properties": {
                    "title": {"type": "string", "description": "标题过滤（可选）"},
                    "media_type": {"type": "string", "enum": ["tv", "movie"]},
                    "tmdb_id": {"type": "string"},
                    "year": {"type": "string"},
                    "limit": {"type": "integer"},
                    "item_id": {"type": "string", "description": "Emby 条目 id（字幕补全单条时）"},
                },
            },
        },
    }
    for name, desc in ALL_TOOLS.items()
]

SYSTEM_PROMPT = (
    "你是 Tesee 媒体库助手。只能通过给定工具查询或提议操作；"
    "写操作（建订阅、触发轮询、补字幕）只会生成待确认动作，必须由用户在页面确认后才执行，"
    "不要声称已执行。回答用简洁中文。"
)


class ToolNotAllowed(Exception):
    """工具不在白名单。"""


class ConfirmationRequired(Exception):
    """写工具未确认。"""


@dataclass
class AssistantContext:
    db: Any
    settings: Any
    emby: Any | None = None
    tmdb: Any | None = None
    subtitle_provider: Any | None = None
    poll_trigger: Any | None = None  # async callable() -> Any
    ai_chat: Any | None = None  # async callable(messages, tools) -> message dict | None
    extra: dict = field(default_factory=dict)


# ---------------------------------------------------------------------------
# 工具实现（只读）
# ---------------------------------------------------------------------------

def _tool_get_subs_status(ctx: AssistantContext, args: dict) -> dict:
    title = str(args.get("title") or "").strip()
    subs = []
    for sub in tesee_models.list_subs(ctx.db):
        if title and title not in sub.title:
            continue
        try:
            missing = json.loads(sub.missing_eps_json or "[]")
        except (TypeError, ValueError):
            missing = []
        subs.append(
            {
                "id": sub.id, "title": sub.title, "media_type": sub.media_type,
                "state": sub.state, "enabled": sub.enabled,
                "last_check": sub.last_check, "owned_eps_count": sub.owned_eps_count,
                "missing_eps": missing, "completed": sub.completed,
            }
        )
    return {"subs": subs, "count": len(subs)}


def _tool_get_missing_episodes(ctx: AssistantContext, args: dict) -> dict:
    title = str(args.get("title") or "").strip()
    latest = models.latest_library_scan(ctx.db)
    if latest is None:
        return {"scanned": False, "message": "尚未运行全库缺集扫描", "series": []}
    report = latest.get("report") or {}
    rows = []
    for series in report.get("series") or []:
        if not series.get("missing_total"):
            continue
        if title and title not in str(series.get("title") or ""):
            continue
        rows.append(
            {
                "title": series.get("title"), "tmdb_id": series.get("tmdb_id"),
                "missing_total": series.get("missing_total"),
                "seasons": [
                    {"season": s.get("season"), "missing": s.get("missing")}
                    for s in series.get("seasons") or [] if s.get("missing")
                ],
                "subscribed": series.get("subscribed"),
            }
        )
    return {
        "scanned": True, "scanned_at": latest.get("scanned_at"),
        "missing_series_count": report.get("missing_series_count"),
        "missing_episodes_count": report.get("missing_episodes_count"),
        "series": rows,
    }


def _tool_get_play_records(ctx: AssistantContext, args: dict) -> dict:
    limit = max(1, min(int(args.get("limit") or 10), 50))
    try:
        rows = ctx.db.query_all(
            "SELECT item_name, user_name, client, result, drive, created "
            "FROM redia_play_records ORDER BY id DESC LIMIT ?",
            (limit,),
        )
    except Exception:
        rows = []
    return {"records": rows, "count": len(rows)}


def _tool_get_points(ctx: AssistantContext, args: dict) -> dict:
    points: dict[str, Any] = {}
    for site, label in (("hdhaven", "积分资源站 HDHaven"), ("jying", "聚影")):
        try:
            total = tesee_models.latest_checkin_total(ctx.db, site)
        except Exception:
            total = None
        points[site] = {"label": label, "points": total}
    return {"points": points}


def _tool_get_archive_history(ctx: AssistantContext, args: dict) -> dict:
    limit = max(1, min(int(args.get("limit") or 10), 50))
    status = str(args.get("status") or "").strip()
    if status:
        rows = ctx.db.query_all(
            "SELECT file_name, status, title, season, episode, created, error "
            "FROM history WHERE status=? ORDER BY id DESC LIMIT ?",
            (status, limit),
        )
    else:
        rows = ctx.db.query_all(
            "SELECT file_name, status, title, season, episode, created, error "
            "FROM history ORDER BY id DESC LIMIT ?",
            (limit,),
        )
    return {"history": rows, "count": len(rows)}


_READ_IMPL = {
    "get_subs_status": _tool_get_subs_status,
    "get_missing_episodes": _tool_get_missing_episodes,
    "get_play_records": _tool_get_play_records,
    "get_points": _tool_get_points,
    "get_archive_history": _tool_get_archive_history,
}


# ---------------------------------------------------------------------------
# 工具实现（写，仅确认后调用）
# ---------------------------------------------------------------------------

async def _write_create_sub(ctx: AssistantContext, args: dict) -> dict:
    sub_id, created = create_subscription(
        ctx.db,
        title=str(args.get("title") or ""),
        media_type=str(args.get("media_type") or "tv"),
        tmdb_id=str(args.get("tmdb_id") or ""),
        year=str(args.get("year") or ""),
        poster_path=str(args.get("poster_path") or ""),
    )
    return {"sub_id": sub_id, "created": created,
            "message": f"订阅已{'创建' if created else '存在'}（id={sub_id}）"}


async def _write_trigger_subs_poll(ctx: AssistantContext, args: dict) -> dict:
    if ctx.poll_trigger is None:
        return {"queued": False, "message": "追更运行时未启动，轮询未触发"}
    result = ctx.poll_trigger()
    if hasattr(result, "__await__"):
        result = await result
    return {"queued": True, "message": f"订阅轮询已触发：{str(result)[:200]}"}


async def _write_trigger_subtitle_fill(ctx: AssistantContext, args: dict) -> dict:
    from .subtitles import fill_subtitle_for_item, run_auto_fill

    if ctx.subtitle_provider is None or ctx.emby is None:
        return {"ok": False, "message": "字幕源或 Emby 未就绪"}
    item_id = str(args.get("item_id") or "").strip()
    if item_id:
        row = models.get_subtitle_missing(ctx.db, item_id)
        if row is None:
            return {"ok": False, "message": "该条目不在缺字幕清单中"}
        item = {
            "Id": row["item_id"], "Name": row["title"],
            "SeriesName": row["series_title"], "season": row["season"],
            "episode": row["episode"], "tmdb_id": row["tmdb_id"],
            "media_path": row["media_path"],
        }
        result = await fill_subtitle_for_item(
            ctx.db, ctx.settings, ctx.subtitle_provider, item, emby=ctx.emby
        )
        return {"ok": bool(result.get("ok")), "message": result.get("error") or "字幕已补全",
                "detail": result}
    summary = await run_auto_fill(
        ctx.db, ctx.settings, ctx.subtitle_provider, ctx.emby, limit=5
    )
    return {"ok": True, "message": f"字幕补全已运行：{summary}", "detail": summary}


_WRITE_IMPL = {
    "create_sub": _write_create_sub,
    "trigger_subs_poll": _write_trigger_subs_poll,
    "trigger_subtitle_fill": _write_trigger_subtitle_fill,
}


def _summarize_action(tool: str, args: dict) -> str:
    if tool == "create_sub":
        return f"新建订阅：《{args.get('title') or ''}》（{args.get('media_type') or 'tv'}）"
    if tool == "trigger_subs_poll":
        return "触发一轮订阅轮询"
    if tool == "trigger_subtitle_fill":
        item_id = str(args.get("item_id") or "")
        return f"补全字幕（条目 {item_id}）" if item_id else "运行一轮字幕补全（最多 5 条）"
    return tool


async def execute_tool(
    ctx: AssistantContext, name: str, args: dict | None = None, *, confirmed: bool = False
) -> dict:
    """工具分发：白名单硬校验；写工具未确认抛 ConfirmationRequired。"""
    args = dict(args or {})
    if name not in ALL_TOOLS:
        raise ToolNotAllowed(f"工具 {name} 不在白名单，已拒绝")
    if name in READ_TOOLS:
        return _READ_IMPL[name](ctx, args)
    if not confirmed:
        raise ConfirmationRequired(f"写工具 {name} 需要用户在页面确认后执行")
    return await _WRITE_IMPL[name](ctx, args)


async def confirm_action(ctx: AssistantContext, action_id: int) -> dict:
    action = models.get_pending_action(ctx.db, action_id)
    if action is None:
        return {"ok": False, "message": "待确认动作不存在"}
    if action.get("status") != "pending":
        return {"ok": False, "message": f"动作已处理（{action.get('status')}）"}
    try:
        result = await execute_tool(ctx, action["tool"], action.get("args") or {}, confirmed=True)
        message = str(result.get("message") or json.dumps(result, ensure_ascii=False)[:300])
        models.decide_pending_action(ctx.db, action_id, "done", message)
        models.add_chat_message(ctx.db, "assistant", f"已执行：{action['summary']}。{message}",
                                tool_name=action["tool"])
        return {"ok": True, "message": message, "result": result}
    except Exception as exc:
        models.decide_pending_action(ctx.db, action_id, "failed", str(exc)[:300])
        return {"ok": False, "message": str(exc)[:300]}


def reject_action(ctx: AssistantContext, action_id: int) -> dict:
    action = models.get_pending_action(ctx.db, action_id)
    if action is None:
        return {"ok": False, "message": "待确认动作不存在"}
    if action.get("status") != "pending":
        return {"ok": False, "message": f"动作已处理（{action.get('status')}）"}
    models.decide_pending_action(ctx.db, action_id, "rejected", "用户拒绝")
    models.add_chat_message(ctx.db, "assistant", f"已取消：{action['summary']}",
                            tool_name=action["tool"])
    return {"ok": True, "message": "已取消"}


# ---------------------------------------------------------------------------
# LLM 调用（OpenAI 兼容 tool calling，复用现有 AI 配置）
# ---------------------------------------------------------------------------

async def llm_chat(
    settings: Any, messages: list[dict], tools: list[dict],
    client: httpx.AsyncClient | None = None,
) -> dict | None:
    base_url = sget(settings, "ai_base_url", "").rstrip("/")
    model = sget(settings, "ai_model", "")
    api_key = sget_secret(settings, "ai_api_key")
    if not base_url or not model or not api_key:
        return None
    payload = {"model": model, "messages": messages, "tools": tools, "tool_choice": "auto"}
    headers = {"Authorization": f"Bearer {api_key}", "Content-Type": "application/json"}
    try:
        if client is not None:
            resp = await client.post(f"{base_url}/chat/completions", json=payload, headers=headers)
        else:
            from ..http_pool import get_shared_client

            own = get_shared_client("mp-assistant", timeout=60.0)
            resp = await own.post(f"{base_url}/chat/completions", json=payload,
                                  headers=headers, timeout=60.0)
        if resp.status_code != 200:
            return None
        data = resp.json()
        choices = (data or {}).get("choices") or []
        if not choices or not isinstance(choices[0], dict):
            return None
        message = choices[0].get("message")
        return message if isinstance(message, dict) else None
    except Exception:
        return None


def _parse_tool_calls(message: dict) -> list[tuple[str, dict]]:
    calls: list[tuple[str, dict]] = []
    for call in message.get("tool_calls") or []:
        if not isinstance(call, dict):
            continue
        fn = call.get("function") or {}
        name = str(fn.get("name") or "")
        raw_args = fn.get("arguments")
        if isinstance(raw_args, dict):
            args = raw_args
        else:
            try:
                args = json.loads(str(raw_args or "{}"))
            except (TypeError, ValueError):
                args = {}
        if name:
            calls.append((name, args if isinstance(args, dict) else {}))
    return calls


# ---------------------------------------------------------------------------
# 关键词回落路由（AI 未配置/失败时）
# ---------------------------------------------------------------------------

def _fallback_route(text: str) -> list[tuple[str, dict]]:
    text = str(text or "")
    calls: list[tuple[str, dict]] = []
    sub_match = re.search(r"(?:建订阅|添加订阅|订阅)\s*[《「](.+?)[》」]", text)
    if sub_match:
        calls.append(("create_sub", {"title": sub_match.group(1).strip(), "media_type": "tv"}))
        return calls
    sub_match2 = re.search(r"(?:建订阅|添加订阅)\s*(.+)", text)
    if sub_match2 and sub_match2.group(1).strip():
        calls.append(("create_sub", {"title": sub_match2.group(1).strip(), "media_type": "tv"}))
        return calls
    if "补字幕" in text or "字幕补全" in text or "补全字幕" in text:
        calls.append(("trigger_subtitle_fill", {}))
        return calls
    if "轮询" in text or "检查更新" in text or "刷新订阅" in text:
        calls.append(("trigger_subs_poll", {}))
        return calls
    if "缺集" in text:
        calls.append(("get_missing_episodes", {}))
    if "播放" in text:
        calls.append(("get_play_records", {"limit": 10}))
    if "积分" in text:
        calls.append(("get_points", {}))
    if "归档" in text:
        calls.append(("get_archive_history", {"limit": 10}))
    if "订阅" in text and not calls:
        calls.append(("get_subs_status", {}))
    return calls


def _format_read_result(name: str, result: dict) -> str:
    if name == "get_subs_status":
        subs = result.get("subs") or []
        if not subs:
            return "当前没有订阅。"
        lines = [f"共 {len(subs)} 个订阅："]
        for sub in subs[:10]:
            lines.append(
                f"- 《{sub['title']}》{sub['state']}，已入库 {sub['owned_eps_count']} 集"
                + (f"，缺 {sub['missing_eps']}" if sub.get("missing_eps") else "")
            )
        return "\n".join(lines)
    if name == "get_missing_episodes":
        if not result.get("scanned"):
            return "尚未运行全库缺集扫描，可到「缺集扫描」页先扫一遍。"
        rows = result.get("series") or []
        if not rows:
            return "全库没有缺集。"
        lines = [
            f"缺集剧 {result.get('missing_series_count')} 部，共缺 "
            f"{result.get('missing_episodes_count')} 集："
        ]
        for row in rows[:10]:
            seasons = "；".join(
                f"S{s['season']:02d} 缺 {s['missing']}" for s in row.get("seasons") or []
            )
            lines.append(f"- 《{row['title']}》{seasons}")
        return "\n".join(lines)
    if name == "get_play_records":
        records = result.get("records") or []
        if not records:
            return "暂无播放记录。"
        return "最近播放：\n" + "\n".join(
            f"- {r.get('item_name')}（{r.get('result')}，{r.get('created')}）" for r in records[:10]
        )
    if name == "get_points":
        parts = []
        for info in (result.get("points") or {}).values():
            points = info.get("points")
            parts.append(f"{info.get('label')}：{points if points is not None else '未知'}")
        return "积分：" + "；".join(parts)
    if name == "get_archive_history":
        rows = result.get("history") or []
        if not rows:
            return "暂无归档记录。"
        return "最近归档：\n" + "\n".join(
            f"- {r.get('file_name')}（{r.get('status')}）" for r in rows[:10]
        )
    return json.dumps(result, ensure_ascii=False)[:500]


async def _handle_calls(
    ctx: AssistantContext, calls: list[tuple[str, dict]]
) -> tuple[list[dict], list[dict], list[str]]:
    """执行只读工具、为写工具建待确认动作；返回 (工具结果, 动作卡, 拒绝说明)。"""
    tool_results: list[dict] = []
    actions: list[dict] = []
    rejected: list[str] = []
    for name, args in calls:
        if name not in ALL_TOOLS:
            rejected.append(f"工具 {name} 不在白名单，已拒绝")
            tool_results.append({"tool": name, "error": "not_allowed"})
            continue
        if name in READ_TOOLS:
            try:
                result = await execute_tool(ctx, name, args)
            except Exception as exc:
                result = {"error": str(exc)[:200]}
            tool_results.append({"tool": name, "result": result})
            models.add_chat_message(
                ctx.db, "tool", json.dumps(result, ensure_ascii=False)[:2000], tool_name=name
            )
        else:
            summary = _summarize_action(name, args)
            action_id = models.create_pending_action(ctx.db, name, args, summary)
            actions.append(
                {"id": action_id, "tool": name, "args": args, "summary": summary,
                 "status": "pending"}
            )
            tool_results.append({"tool": name, "pending_action_id": action_id})
    return tool_results, actions, rejected


async def chat(ctx: AssistantContext, user_text: str) -> dict:
    """一轮对话：落库用户消息 → 工具调用（读直执行/写建动作卡）→ 落库回复。"""
    user_text = str(user_text or "").strip()
    models.add_chat_message(ctx.db, "user", user_text)
    history = models.list_chat_history(ctx.db, limit=20)
    messages: list[dict] = [{"role": "system", "content": SYSTEM_PROMPT}]
    for entry in history:
        if entry["role"] in ("user", "assistant"):
            messages.append({"role": entry["role"], "content": entry["content"]})

    message: dict | None = None
    if ctx.ai_chat is not None:
        try:
            message = await ctx.ai_chat(messages, TOOL_SPECS)
        except Exception:
            message = None
    else:
        message = await llm_chat(ctx.settings, messages, TOOL_SPECS)

    reply = ""
    actions: list[dict] = []
    tool_results: list[dict] = []
    if message is not None:
        calls = _parse_tool_calls(message)
        reply = str(message.get("content") or "")
        if calls:
            tool_results, actions, rejected = await _handle_calls(ctx, calls)
            read_texts = [
                _format_read_result(tr["tool"], tr["result"])
                for tr in tool_results if "result" in tr and isinstance(tr["result"], dict)
                and "error" not in tr["result"]
            ]
            if not reply:
                reply = "\n\n".join(read_texts)
            if actions:
                reply = (reply + "\n\n" if reply else "") + "以下操作需要你确认后才会执行："
            if rejected:
                reply = (reply + "\n" if reply else "") + "；".join(rejected)
    if message is None:
        calls = _fallback_route(user_text)
        if not calls:
            reply = (
                "我可以帮你查订阅状态、缺集、播放记录、积分和归档历史，"
                "也可以提议建订阅、触发订阅轮询或补字幕（需你确认）。试试问「我的订阅状态」或「哪些剧缺集」。"
            )
        else:
            tool_results, actions, rejected = await _handle_calls(ctx, calls)
            read_texts = [
                _format_read_result(tr["tool"], tr["result"])
                for tr in tool_results if "result" in tr and isinstance(tr["result"], dict)
                and "error" not in tr["result"]
            ]
            reply = "\n\n".join(read_texts)
            if actions:
                reply = (reply + "\n\n" if reply else "") + "以下操作需要你确认后才会执行："
            if rejected:
                reply = (reply + "\n" if reply else "") + "；".join(rejected)
    if not reply:
        reply = "已处理。"
    models.add_chat_message(ctx.db, "assistant", reply)
    return {"reply": reply, "actions": actions, "tool_results": tool_results}
