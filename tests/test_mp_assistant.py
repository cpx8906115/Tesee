"""MP 助手：工具白名单、写操作确认门、对话历史、LLM 路径与回落路由。"""
from __future__ import annotations

import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.config import SettingsStore
from app.crypto import CredentialCipher
from app.db import Database, add_history
from app.mp import assistant as A
from app.mp import models
from app.mp.subs_service import create_subscription
from app.tesee import models as tesee_models


@pytest.fixture()
def ctx(tmp_path):
    db = Database(tmp_path / "test.db")
    settings = SettingsStore(db, CredentialCipher(tmp_path))
    polled = []

    async def poll():
        polled.append(True)
        return {"subs_checked": 1}

    context = A.AssistantContext(db=db, settings=settings, poll_trigger=poll)
    context.extra["polled"] = polled
    return context


async def test_whitelist_rejects_forbidden_tools(ctx):
    for name in ("run_command", "execute_shell", "read_file", "write_file",
                 "delete_sub", "unlock_resource", ""):
        with pytest.raises(A.ToolNotAllowed):
            await A.execute_tool(ctx, name, {})
    assert set(A.ALL_TOOLS) == set(A.READ_TOOLS) | set(A.WRITE_TOOLS)


async def test_write_tool_requires_confirmation(ctx):
    with pytest.raises(A.ConfirmationRequired):
        await A.execute_tool(ctx, "create_sub", {"title": "测试剧"})
    assert tesee_models.list_subs(ctx.db) == []
    result = await A.execute_tool(ctx, "create_sub", {"title": "测试剧"}, confirmed=True)
    assert result["created"] is True
    assert len(tesee_models.list_subs(ctx.db)) == 1


async def test_read_tools(ctx):
    create_subscription(ctx.db, title="在追剧", media_type="tv", tmdb_id="1")
    tesee_models.add_checkin(ctx.db, site="hdhaven", ok=True, points=5, total=317)
    ctx.db.insert("redia_play_records", {
        "item_id": "e1", "item_name": "某集", "user_name": "davide",
        "client": "Emby", "result": "redirect", "drive": "115",
        "created": "2026-12-08T00:00:00+00:00"})
    add_history(ctx.db, file_name="a.mkv", status="success", title="片")

    subs = await A.execute_tool(ctx, "get_subs_status", {})
    assert subs["count"] == 1 and subs["subs"][0]["title"] == "在追剧"
    points = await A.execute_tool(ctx, "get_points", {})
    assert points["points"]["hdhaven"]["points"] == 317
    plays = await A.execute_tool(ctx, "get_play_records", {})
    assert plays["count"] == 1 and plays["records"][0]["item_name"] == "某集"
    history = await A.execute_tool(ctx, "get_archive_history", {})
    assert history["count"] == 1
    missing = await A.execute_tool(ctx, "get_missing_episodes", {})
    assert missing["scanned"] is False


async def test_chat_fallback_read_and_history(ctx):
    create_subscription(ctx.db, title="在追剧", media_type="tv", tmdb_id="1")
    result = await A.chat(ctx, "我的订阅状态")
    assert "在追剧" in result["reply"]
    assert result["actions"] == []
    history = models.list_chat_history(ctx.db)
    roles = [h["role"] for h in history]
    assert roles[0] == "user" and "assistant" in roles and "tool" in roles


async def test_chat_write_action_confirm_gate(ctx):
    result = await A.chat(ctx, "建订阅《新剧》")
    assert len(result["actions"]) == 1
    # 确认前不执行
    assert tesee_models.list_subs(ctx.db) == []
    action_id = result["actions"][0]["id"]
    confirmed = await A.confirm_action(ctx, action_id)
    assert confirmed["ok"] is True
    subs = tesee_models.list_subs(ctx.db)
    assert len(subs) == 1 and subs[0].title == "新剧"
    # 重复确认被拒
    again = await A.confirm_action(ctx, action_id)
    assert again["ok"] is False


async def test_chat_reject_action(ctx):
    result = await A.chat(ctx, "触发订阅轮询")
    assert len(result["actions"]) == 1
    rejected = A.reject_action(ctx, result["actions"][0]["id"])
    assert rejected["ok"] is True
    assert ctx.extra["polled"] == []


async def test_chat_llm_path_forbidden_tool_rejected(ctx):
    async def fake_ai(messages, tools):
        return {"content": "", "tool_calls": [{
            "id": "1", "type": "function",
            "function": {"name": "run_command", "arguments": '{"cmd": "rm -rf /"}'},
        }]}

    ctx.ai_chat = fake_ai
    result = await A.chat(ctx, "帮我执行命令")
    assert "不在白名单" in result["reply"]
    assert result["actions"] == []


async def test_chat_llm_path_write_tool_pending_only(ctx):
    async def fake_ai(messages, tools):
        return {"content": "", "tool_calls": [{
            "id": "1", "type": "function",
            "function": {"name": "create_sub",
                         "arguments": '{"title": "LLM剧", "media_type": "tv"}'},
        }]}

    ctx.ai_chat = fake_ai
    result = await A.chat(ctx, "订阅 LLM剧")
    assert len(result["actions"]) == 1
    assert tesee_models.list_subs(ctx.db) == []
    pending = models.list_pending_actions(ctx.db)
    assert pending[0]["tool"] == "create_sub"


async def test_trigger_subs_poll_confirmed(ctx):
    result = await A.execute_tool(ctx, "trigger_subs_poll", {}, confirmed=True)
    assert result["queued"] is True
    assert ctx.extra["polled"] == [True]
