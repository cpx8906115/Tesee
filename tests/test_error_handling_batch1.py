"""错误处理组回归：TypeError 预检不重复执行 + 未知错误非终态。

1. 有副作用调用（解锁/转存/离线/TG/调度/写库）内部已执行后抛
   TypeError 时，不得换签名重试（重复扣分/转存/推送）。
2. 未知业务码 / 403 / 非 JSON 默认可重试非终态，只有明确失效码
   才 invalid_link 终态；401 才走重登。
"""
from __future__ import annotations

import asyncio
from types import SimpleNamespace

import httpx
import pytest

from app.settings_util import pick_call_args, sset
from app.tesee.errors import ClientError, classify_http_status
from app.tesee.engine.transfer import classify_error, transfer_status


def run(coro):
    return asyncio.run(coro)


# ---------------------------------------------------------------------------
# 1. TypeError 预检：内部抛错只执行一次
# ---------------------------------------------------------------------------
def test_pick_call_args_selects_bindable_only():
    def fn(a, b=1):
        return a, b

    assert pick_call_args(fn, [((1,), {"c": 2}), ((1,), {"b": 3})]) == ((1,), {"b": 3})
    assert pick_call_args(fn, [((1, 2, 3), {})]) is None
    assert pick_call_args(lambda *, slug: slug,
                          [(("x",), {}), ((), {"slug": "x"})]) == ((), {"slug": "x"})


def test_unlock_internal_typeerror_not_retried():
    from app.tesee.engine.subs import SubsEngine

    engine = SubsEngine.__new__(SubsEngine)
    calls = []

    class Client:
        async def unlock(self, candidate):
            calls.append(candidate)  # 已扣分
            raise TypeError("内部类型错误")

    cand = SimpleNamespace(slug="abc")
    with pytest.raises(TypeError):
        run(engine._unlock(Client(), cand))
    assert len(calls) == 1


def test_unlock_keyword_only_slug_and_incompatible_not_called():
    from app.tesee.engine.subs import SubsEngine

    engine = SubsEngine.__new__(SubsEngine)

    class KwClient:
        async def unlock(self, *, slug):
            return f"ok:{slug}"

    assert run(engine._unlock(KwClient(), SimpleNamespace(slug="s1"))) == "ok:s1"

    calls = []

    class BadClient:
        async def unlock(self, *, other):
            calls.append(other)

    with pytest.raises(ClientError) as exc:
        run(engine._unlock(BadClient(), SimpleNamespace(slug="s1")))
    assert exc.value.kind == "unknown"
    assert calls == []  # 签名不兼容绝不试调用


def test_transfer_and_offline_internal_typeerror_not_retried():
    from app.tesee.engine.transfer import TransferEngine

    engine = TransferEngine.__new__(TransferEngine)
    calls = []

    class Client:
        async def transfer_share(self, link, target_dir=""):
            calls.append(("transfer", target_dir))
            raise TypeError("已转存后内部错误")

        async def offline_add(self, url, save_dir_cid=""):
            calls.append(("offline", save_dir_cid))
            raise TypeError("已添加后内部错误")

    link = SimpleNamespace(url="https://www.guangyapan.com/s/x", pan="guangya", code="")
    with pytest.raises(TypeError):
        run(engine._call_transfer_share(Client(), link, "dir1"))
    with pytest.raises(TypeError):
        run(engine._call_offline(Client(), "p115", "magnet:?xt=urn:btih:x", "cid9"))
    # offline 的 target_dir 位置参形态被预检选中（save_dir_cid），各只调一次
    assert calls == [("transfer", "dir1"), ("offline", "cid9")]


def test_notify_internal_typeerror_not_resent():
    from app.tesee.engine.subs import SubsEngine

    engine = SubsEngine.__new__(SubsEngine)
    engine.settings = {}
    engine._tg_enabled = lambda event: True
    calls = []

    async def notify(text, buttons=None):
        calls.append(text)
        raise TypeError("已推送后内部错误")

    engine.notify = notify
    run(engine._notify("hi", buttons=[["b"]]))
    assert calls == ["hi"]


def test_scheduler_run_once_internal_typeerror_not_rerun():
    from app.tesee.scheduler import Scheduler

    sched = Scheduler.__new__(Scheduler)
    sched.license_manager = None
    calls = []

    class Subs:
        async def run_once(self, force=False):
            calls.append(force)
            raise TypeError("整轮已执行后内部错误")

    sched.subs_engine = Subs()
    with pytest.raises(TypeError):
        run(sched._execute("tesee_subs", manual=True))
    assert calls == [True]

    # 旧签名无 force：预检后直接无参跑一轮
    calls2 = []

    class OldSubs:
        async def run_once(self):
            calls2.append(1)
            return {"ok": True}

    sched.subs_engine = OldSubs()
    assert run(sched._execute("tesee_subs", manual=True)) == {"ok": True}
    assert calls2 == [1]


def test_tg_ctx_call_internal_typeerror_not_recalled():
    from app.tesee.clients.tg import BotRunner

    runner = BotRunner.__new__(BotRunner)
    calls = []

    class Ctx:
        async def on_transfer_link(self, link, source, target_pan=None):
            calls.append(target_pan)
            raise TypeError("已转存后内部错误")

    assert run(runner._ctx_call(Ctx(), "on_transfer_link", "l", "s",
                                target_pan="guangya")) is None
    assert calls == ["guangya"]


def test_hdhaven_direct_search_internal_typeerror_not_researched():
    from app.hdhaven_direct import HDHavenDirectService
    from app.tesee.engine.links import HDHavenTarget

    svc = HDHavenDirectService.__new__(HDHavenDirectService)
    calls = []

    class Client:
        async def search(self, query, media_type="", include_unlocked=False):
            calls.append(media_type)
            raise TypeError("内部错误")

    svc.hdhaven = Client()
    target = HDHavenTarget(slug="", tmdb_id="123", media_type_hint="movie",
                           title_hint="x", pan_pref="", raw="")
    with pytest.raises(TypeError):
        run(svc._search_candidates(target))
    assert calls == ["movie"]


def test_execute_rc_and_sset_internal_typeerror_not_rewritten():
    from app.main import _execute_rc

    calls = []

    class DB:
        def execute(self, sql, params):
            calls.append(sql)
            raise TypeError("已写后内部错误")

    assert _execute_rc(DB(), "UPDATE t SET a=1", ()) is None
    assert len(calls) == 1

    writes = []

    class Settings:
        def set(self, key, value):
            writes.append(key)
            raise TypeError("已写后内部错误")

    sset(Settings(), "k", "v", on_error="ignore")
    assert writes == ["k"]


# ---------------------------------------------------------------------------
# 2. 未知错误非终态 / 403 非 JSON 不判失效
# ---------------------------------------------------------------------------
def test_classify_http_status_403_not_auth():
    assert classify_http_status(401) == ("auth", False)
    assert classify_http_status(403) == ("network", True)
    assert classify_http_status(400) == ("network", True)
    assert classify_http_status(404) == ("invalid", False)
    assert classify_http_status(429) == ("throttle", True)
    assert classify_http_status(503) == ("network", True)


def test_classify_error_unknown_and_403_not_terminal():
    assert classify_error(ClientError("未知业务错误", kind="unknown")) == "unknown"
    assert classify_error(ClientError("HTTP 403", kind="invalid",
                                      status_code=403)) == "network"
    assert classify_error(ClientError("返回了非 JSON 响应", kind="network",
                                      status_code=403)) == "network"
    assert classify_error(Exception("403 forbidden")) == "unknown"
    assert classify_error(Exception("链接已失效")) == "invalid"
    assert classify_error(ClientError("分享已失效", kind="invalid")) == "invalid"
    for err in (ClientError("x", kind="unknown"),
                ClientError("x", kind="network", status_code=403)):
        assert transfer_status(classify_error(err)) == "failed"  # 进重试队列


def _guangya(responses):
    from app.tesee.clients.guangya import GuangyaClient

    client = GuangyaClient.__new__(GuangyaClient)
    client._file_headers = lambda auth=True, anonymous=False: {}
    client.refreshes = 0
    queue = list(responses)

    async def raw(method, url, json_body=None, headers=None, priority=1):
        return queue.pop(0)

    async def refresh(priority=1):
        client.refreshes += 1
        return "tok"

    client._raw_request = raw
    client.refresh_token = refresh
    return client


def test_guangya_unknown_403_nonjson_retryable_401_relogin():
    # 403 + 未知码：network，不刷新
    client = _guangya([httpx.Response(403, json={"code": 9999, "msg": "weird"})])
    with pytest.raises(ClientError) as exc:
        run(client._api_post("/x", {}))
    assert exc.value.kind == "network" and client.refreshes == 0
    # 403 非 JSON：network
    client = _guangya([httpx.Response(403, text="<html>waf</html>")])
    with pytest.raises(ClientError) as exc:
        run(client._api_post("/x", {}))
    assert exc.value.kind == "network"
    # 200 未知码：network 非终态
    client = _guangya([httpx.Response(200, json={"code": 7777, "msg": "未知"})])
    with pytest.raises(ClientError) as exc:
        run(client._api_post("/x", {}))
    assert exc.value.kind == "network"
    # 明确失效文案：invalid 终态
    client = _guangya([httpx.Response(200, json={"code": 400, "msg": "分享已失效"})])
    with pytest.raises(ClientError) as exc:
        run(client._api_post("/x", {}))
    assert exc.value.kind == "invalid"
    # 401：刷新一次后重试成功
    client = _guangya([httpx.Response(401, json={"code": 401, "msg": "unauthorized"}),
                       httpx.Response(200, json={"code": 0, "msg": "success",
                                                 "data": {}})])
    assert run(client._api_post("/x", {}))["code"] == 0
    assert client.refreshes == 1


def _p123(responses):
    from app.tesee.clients.p123 import P123Client

    client = P123Client.__new__(P123Client)
    client._limiter = SimpleNamespace(acquire=lambda: asyncio.sleep(0))
    client._headers = lambda auth=True, json_body=False: {}
    client.relogins = 0
    queue = list(responses)

    async def request(method, url, params=None, json=None, headers=None):
        return queue.pop(0)

    async def relogin():
        client.relogins += 1

    client.client = SimpleNamespace(request=request)
    client._relogin_once = relogin
    return client


def test_p123_unknown_403_nonjson_retryable():
    client = _p123([httpx.Response(403, json={"code": 9999, "message": "weird"})])
    with pytest.raises(ClientError) as exc:
        run(client._request("GET", "/x"))
    assert exc.value.kind == "network" and client.relogins == 0
    client = _p123([httpx.Response(403, text="<html>waf</html>")])
    with pytest.raises(ClientError) as exc:
        run(client._request("GET", "/x"))
    assert exc.value.kind == "network"
    client = _p123([httpx.Response(200, json={"code": 7777, "message": "未知"})])
    with pytest.raises(ClientError) as exc:
        run(client._request("GET", "/x"))
    assert exc.value.kind == "network"
    client = _p123([httpx.Response(200, json={"code": 400, "message": "分享已失效"})])
    with pytest.raises(ClientError) as exc:
        run(client._request("GET", "/x"))
    assert exc.value.kind == "invalid"


def test_hdhaven_unknown_403_nonjson_retryable_explicit_terminal():
    from app.tesee.clients.hdhaven import HDHavenClient

    client = HDHavenClient.__new__(HDHavenClient)
    with pytest.raises(ClientError) as exc:
        client._raise_for_payload(200, {"code": "SOME_NEW_CODE", "message": "?"})
    assert exc.value.kind == "network" and exc.value.retryable is True
    with pytest.raises(ClientError) as exc:
        client._raise_for_payload(403, {"code": "", "message": "forbidden"})
    assert exc.value.kind == "network"
    with pytest.raises(ClientError) as exc:
        client._raise_for_payload(404, {"code": "RESOURCE_NOT_FOUND"})
    assert exc.value.kind == "invalid"

    # 非 JSON 403/200：network，不判令牌失效
    client._limiter = SimpleNamespace(acquire=lambda: asyncio.sleep(0))
    client._unlock_limiter = client._limiter
    client._headers = lambda auth=True: {}

    async def request(method, url, params=None, json=None, headers=None):
        return httpx.Response(403, text="<html>waf</html>")

    client.client = SimpleNamespace(request=request)
    with pytest.raises(ClientError) as exc:
        run(client._raw_request("GET", "https://x", auth=False, count=False))
    assert exc.value.kind == "network"


def test_re0_unknown_403_nonjson_retryable():
    from app.tesee.clients.re0 import Re0Client, _Response

    client = Re0Client.__new__(Re0Client)

    def resp(status, payload, json_ok=True):
        return _Response(status=status, payload=payload, body=b"",
                         headers={}, pathname="/x", json_ok=json_ok)

    for status, payload in ((403, {"code": "weird"}), (400, {"code": "weird"}),
                            (200, {"success": False, "code": "weird"})):
        with pytest.raises(ClientError) as exc:
            client._raise_for_response(resp(status, payload))
        assert exc.value.kind == "network" and exc.value.retryable is True
    with pytest.raises(ClientError) as exc:
        client._raise_for_response(resp(404, {"code": "not_found"}))
    assert exc.value.kind == "invalid"
    with pytest.raises(ClientError) as exc:
        client._raise_for_response(resp(200, {"message": "<html>"}, json_ok=False))
    assert exc.value.kind == "network"
    with pytest.raises(ClientError) as exc:
        client._raise_for_response(resp(401, {"message": "<html>"}, json_ok=False))
    assert exc.value.kind == "auth"


def test_jying_403_nonjson_not_relogin():
    from app.tesee.clients.jying import JyingClient

    client = JyingClient.__new__(JyingClient)
    client.settings = {}
    client._headers = lambda: {}
    client._capture_refreshed_token = lambda resp: None
    client.logins = 0

    async def login():
        client.logins += 1
        return "tok"

    client.login = login
    queue = [httpx.Response(403, json={"status": "error", "message": "weird"}),
             httpx.Response(403, text="<html>waf</html>")]

    async def request(method, url, params=None, json=None, headers=None):
        return queue.pop(0)

    client.client = SimpleNamespace(request=request)
    for _ in range(2):
        with pytest.raises(ClientError) as exc:
            run(client._request("GET", "/api/app/movies/"))
        assert exc.value.kind == "network"
    assert client.logins == 0


def test_p115_unknown_errno_not_invalid():
    from app.clients.p115 import P115Error
    from app.tesee.clients.p115 import _wrap_error

    assert _wrap_error(P115Error("分享目录链接文件处理失败", errno=12345)).kind == "unknown"
    assert _wrap_error(P115Error("分享已失效", errno=12345)).kind == "invalid"
    assert _wrap_error(P115Error("forbidden", errno=1, http_status=403)).kind == "network"
    assert _wrap_error(P115Error("访问码错误", errno=10008)).kind == "invalid"


def test_transfer_unknown_error_goes_to_retry_queue_not_terminal(tmp_path):
    from app.db import Database
    from app.tesee.engine.transfer import TransferEngine

    db = Database(tmp_path / "t.db")
    db.init()

    class FakeGuangya:
        async def transfer_share(self, link, target_dir=""):
            raise ClientError("光鸭接口错误（暂时无法确认）：weird",
                              kind="network", status_code=403)

    engine = TransferEngine(db, {}, {"guangya": FakeGuangya()})
    result = run(engine.transfer_link("https://www.guangyapan.com/s/gUnknown1"))
    assert result.ok is False and result.status == "failed"
    row = db.query_one("SELECT status, next_retry_at FROM tesee_transfers "
                       "ORDER BY id DESC")
    assert row["status"] == "failed" and row["next_retry_at"]
