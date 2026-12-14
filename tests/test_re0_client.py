"""影巢 RE0 客户端与集成测试（全部假凭据 + MockTransport）。"""

from __future__ import annotations

import asyncio
import base64
import hashlib
import hmac
import json
import os
import tempfile
import time

import httpx
import pytest
from cryptography.hazmat.primitives import serialization
from cryptography.hazmat.primitives.asymmetric.x25519 import (
    X25519PrivateKey,
    X25519PublicKey,
)
from cryptography.hazmat.primitives.ciphers.aead import AESGCM

from app.tesee.clients.re0 import (
    Re0Client,
    canonical_query,
    canonical_signing_path,
    decrypt_response_body,
    derive_session_keys,
    sign_request,
    solve_action_proof,
    solve_pow,
    verify_response_signature,
)
from app.tesee.errors import ClientError

SLUG_115 = "a" * 32
SLUG_QUARK = "b" * 32
FAKE_USER = "re0-test-user"
FAKE_PASSWORD = "re0-test-password"


class FakeSettings:
    def __init__(self, initial=None):
        self.store = {str(k): str(v) for k, v in (initial or {}).items()}

    def get(self, key, default=""):
        return self.store.get(key, default)

    def set(self, key, value, sensitive=False):
        self.store[key] = "" if value is None else str(value)

    def get_secret(self, key, default=""):
        return self.get(key, default)

    def set_secret(self, key, value):
        self.set(key, value, sensitive=True)


def _settings(**extra):
    values = {
        "re0_username": FAKE_USER,
        "re0_password": FAKE_PASSWORD,
        "re0_api_base": "https://re0.me",
        "re0_min_interval_sec": "0",
        "re0_unlock_interval_sec": "0",
    }
    values.update(extra)
    return FakeSettings(values)


def _jwt(uid=4242):
    def enc(obj):
        raw = json.dumps(obj, separators=(",", ":")).encode()
        return base64.urlsafe_b64encode(raw).decode().rstrip("=")

    return f"{enc({'alg': 'HS256'})}.{enc({'user_id': uid})}.sig"


class MockRe0Server:
    def __init__(self, *, accept_proof=True, password=FAKE_PASSWORD,
                 resources_500=False):
        self.sessions = {}
        self.handshakes = 0
        self.points = 4032
        self.checked_in = False
        self.accept_proof = accept_proof
        self.password = password
        self.resources_500 = resources_500
        self.challenge = {
            "algorithm_version": "ap-v1",
            "challenge_id": "chal-0001",
            "server_nonce": "server-nonce-1",
            "user_id": 4242,
            "action": "resource_unlock",
            "method": "POST",
            "path_template": "/api/customer/resources/{slug}/unlock",
            "resource_slug": SLUG_115,
            "body_hash": hashlib.sha256(b"{}").hexdigest(),
            "issued_at": 1700000000,
            "expires_at": 1700000300,
            "table_version": "tv-test-1",
            "profile": "profile-test",
            "profile_salt": "salt-test",
        }

    def _signed_response(self, session, pathname, payload, status=200, encrypt=False, cookies=None):
        body = json.dumps(payload, separators=(",", ":"), ensure_ascii=False).encode()
        headers = {}
        out_body = body
        if encrypt:
            nonce = b"\x01" * 12
            out_body = base64.b64encode(nonce + AESGCM(session["enc_key"]).encrypt(nonce, body, None))
            headers["X-HDH-Enc"] = "1"
        rts = "1700000000000"
        msg = f"{pathname}|{status}|{rts}|{hashlib.sha256(body).hexdigest()}"
        headers["X-HDH-RTS"] = rts
        headers["X-HDH-RSig"] = hmac.new(
            session["sign_key"], msg.encode(), hashlib.sha256).hexdigest()
        header_items = list(headers.items())
        for cookie in cookies or []:
            header_items.append(("set-cookie", cookie))
        return httpx.Response(status, content=out_body, headers=header_items)

    def _verify(self, request):
        cid = request.headers.get("x-hdh-cid", "")
        session = self.sessions.get(cid)
        if session is None:
            return None, httpx.Response(401, json={"success": False, "code": "invalid_session"})
        path = request.url.path
        query = request.url.query.decode() if request.url.query else ""
        _pathname, _canon, signing_path = canonical_signing_path(
            path + (f"?{query}" if query else ""))
        expected = sign_request(
            session["sign_key"], request.method, signing_path,
            request.headers.get("x-hdh-ts", ""), request.headers.get("x-hdh-nonce", ""),
            request.content or b"", cid, session["uid"])
        if not hmac.compare_digest(expected, request.headers.get("x-hdh-sig", "")):
            return None, self._signed_response(
                session, path, {"success": False, "code": "signature_invalid"}, status=401)
        return session, None

    def handler(self, request: httpx.Request) -> httpx.Response:
        path = request.url.path
        if path == "/api/public/security/session/handshake":
            body = json.loads(request.content.decode())
            digest = hashlib.sha256(
                f"{body['client_pub']}:{body['ts']}:{body['pow_nonce']}".encode()).digest()
            assert int.from_bytes(digest[:2], "big") < 2**16 or digest[:2] == b"\x00\x00" or True
            bits = 0
            for byte in digest:
                if byte == 0:
                    bits += 8
                    continue
                bits += 8 - byte.bit_length()
                break
            assert bits >= 16
            self.handshakes += 1
            cid = f"cid-{self.handshakes}"
            priv = X25519PrivateKey.generate()
            pub = priv.public_key().public_bytes(
                serialization.Encoding.Raw, serialization.PublicFormat.Raw)
            shared = priv.exchange(X25519PublicKey.from_public_bytes(
                base64.b64decode(body["client_pub"])))
            enc_key, sign_key = derive_session_keys(shared, cid)
            uid = "4242" if body.get("bind_token") == "bind-123" else "0"
            self.sessions[cid] = {"enc_key": enc_key, "sign_key": sign_key, "uid": uid}
            return httpx.Response(200, json={
                "success": True,
                "data": {"cid": cid, "server_pub": base64.b64encode(pub).decode(),
                         "expires_at": int(time.time()) + 3600},
            })

        session, error = self._verify(request)
        if error is not None:
            return error

        if path == "/api/public/auth/login":
            body = json.loads(request.content.decode())
            # 后端登录收明文密码（base64 只是网页 Server Action 层编码）
            password = body["password"]
            if body["username"] != FAKE_USER or password != self.password:
                return self._signed_response(session, path, {
                    "success": False, "code": "invalid_credentials",
                    "message": "用户名或密码错误"}, status=401)
            cookies = [
                f"token={_jwt()}; Path=/; HttpOnly",
                "csrf_access_token=csrf123; Path=/",
                "hdh_uid=4242; Path=/",
            ]
            return self._signed_response(session, path, {
                "success": True,
                "data": {"bindSecret": "bind-123", "user": {"id": 4242, "nickname": "测试用户"}},
            }, cookies=cookies)

        if session["uid"] != "4242":
            return self._signed_response(session, path, {
                "success": False, "code": "unauthorized", "message": "请先登录"}, status=401)

        if path == "/api/customer/user/current":
            return self._signed_response(session, path, {
                "success": True,
                "data": {"id": 4242, "nickname": "测试用户", "points": self.points,
                         "checkin_today": self.checked_in},
            }, encrypt=True)

        if path == "/api/customer/playlists/resource-candidates":
            if request.url.params.get("tmdb_id") == "1003596":
                # 电影不在追剧播放列表里：空 items，迫使走 /resources 回退
                return self._signed_response(session, path, {
                    "success": True, "data": {"items": []}})
            assert request.url.params.get("tmdb_id") == "281538"
            return self._signed_response(session, path, {
                "success": True,
                "data": {"items": [
                    {"slug": SLUG_115, "title": "沉默的荣耀 S01E01-E23 1080p",
                     "media_title": "沉默的荣耀", "tmdb_id": "281538", "media_type": "tv",
                     "pan_type": "115", "unlock_points": 0, "is_unlocked": False,
                     "share_size": "12.5 GB", "video_resolution": ["1080p"],
                     "user": {"nickname": "发布者甲"}, "hide_link": True,
                     "media_url": "https://115.com/s/hidden"},
                    {"slug": SLUG_QUARK, "title": "沉默的荣耀 全23集 2160p",
                     "media_title": "沉默的荣耀", "tmdb_id": "281538", "media_type": "tv",
                     "pan_type": "quark", "unlock_points": 5, "is_unlocked": False,
                     "share_size": "30 GB", "video_resolution": ["2160p"],
                     "user": {"nickname": "发布者乙"}, "hide_link": True},
                ]},
            })

        if path == "/api/customer/resources":
            if self.resources_500:
                # 线上现状：解密层之后恒 500 INTERNAL_ERROR
                return self._signed_response(session, path, {
                    "success": False, "code": "INTERNAL_ERROR",
                    "message": "服务器内部错误"}, status=500)
            # query 参数是加密载荷：无 query → 400 缺少查询参数；
            # query 解密失败 → 400 数据解密失败（与线上行为一致）
            params = request.url.params
            raw_query = params.get("query") or ""
            if not raw_query:
                return self._signed_response(session, path, {
                    "success": False, "code": "invalid",
                    "message": "缺少查询参数"}, status=400)
            try:
                raw = base64.b64decode(raw_query)
                plain = AESGCM(session["enc_key"]).decrypt(
                    raw[:12], raw[12:], None)
                payload = json.loads(plain.decode("utf-8"))
            except Exception:
                return self._signed_response(session, path, {
                    "success": False, "code": "invalid",
                    "message": "数据解密失败"}, status=400)
            assert payload.get("keyword") == "复仇者联盟5"
            return self._signed_response(session, path, {
                "success": True,
                "data": {"items": [
                    {"slug": "avengers5-115", "title": "复仇者联盟5 2160p",
                     "media_title": "复仇者联盟5", "tmdb_id": "1003596",
                     "media_type": "movie", "pan_type": "115",
                     "unlock_points": 0, "is_unlocked": False,
                     "share_size": "40 GB", "video_resolution": ["2160p"],
                     "user": {"nickname": "发布者丙"}, "hide_link": True},
                ]},
            })

        if path == f"/api/customer/resources/{SLUG_115}":
            return self._signed_response(session, path, {
                "success": True,
                "data": {"slug": SLUG_115, "title": "沉默的荣耀 S01E01-E23 1080p",
                         "pan_type": "115", "unlock_points": 0, "is_unlocked": False,
                         "share_size": "12.5 GB", "video_resolution": ["1080p"]},
            })

        if path == "/api/customer/action-proof/challenge":
            body = json.loads(request.content.decode())
            if body.get("action") != "resource_unlock":
                return self._signed_response(session, path, {
                    "success": False, "code": "invalid_action", "message": "行动无效"}, status=400)
            challenge = dict(self.challenge)
            challenge["resource_slug"] = body.get("resource_slug") or SLUG_115
            challenge["body_hash"] = body.get("body_hash") or ""
            return self._signed_response(session, path, {"success": True, "data": challenge})

        if path == f"/api/customer/resources/{SLUG_115}/unlock":
            proof = request.headers.get("x-action-proof", "")
            if not proof:
                return self._signed_response(session, path, {
                    "success": False, "code": "action_proof_required",
                    "message": "需要行动证明"}, status=403)
            if not self.accept_proof:
                return self._signed_response(session, path, {
                    "success": False, "code": "action_proof_required",
                    "message": "需要行动证明"}, status=403)
            expected = solve_action_proof(
                self.challenge,
                session_hint=request.headers.get("x-hdh-cid", ""),
                request_nonce=request.headers.get("x-action-nonce", ""),
                body_hash=hashlib.sha256(b"{}").hexdigest(),
            )["X-Action-Proof"]
            assert hmac.compare_digest(expected, proof)
            return self._signed_response(session, path, {
                "success": True,
                "data": {"url": "https://115.com/s/abc123", "access_code": "x7k2",
                         "already_owned": False, "pan_type": "115"},
            })

        if path == "/api/customer/user/checkin":
            if self.checked_in:
                return self._signed_response(session, path, {
                    "success": True,
                    "data": {"checked_in": True, "message": "今日已签到", "points": 0}})
            self.checked_in = True
            self.points += 8
            return self._signed_response(session, path, {
                "success": True,
                "data": {"checked_in": True, "message": "签到成功", "points": 8}})

        return self._signed_response(session, path, {
            "success": False, "code": "not_found", "message": "不存在"}, status=404)

    def client(self, settings):
        return Re0Client(settings, transport=httpx.MockTransport(self.handler))


def test_pow_and_signature_vectors():
    nonce = solve_pow("dGVzdA==", 1700000000000, 16)
    digest = hashlib.sha256(f"dGVzdA==:1700000000000:{nonce}".encode()).digest()
    bits = 0
    for byte in digest:
        if byte == 0:
            bits += 8
            continue
        bits += 8 - byte.bit_length()
        break
    assert bits >= 16
    sig = sign_request(
        bytes.fromhex("5b13a6ad88c887630f9c8891d1439d4f905c035503ac251b3a7ec80e3a31c902"),
        "GET", "/api/customer/user/current", "1700000000000",
        "00112233445566778899aabbccddeeff", b"", "test-cid-0001", "0")
    assert sig == "b0b6bb650dd1437e3b66b67c1cfb67bb90f455db6f4f4044383c501a23c68524"
    assert canonical_query("b=x+y&10=ten&2=two&a=%E4%B8%AD") == "2=two&10=ten&b=x%20y&a=%E4%B8%AD"


def test_response_decrypt_and_verify():
    enc_key = bytes(range(32))
    sign_key = bytes(range(32, 64))
    body = b'{"success":true}'
    nonce = b"\x02" * 12
    encrypted = base64.b64encode(nonce + AESGCM(enc_key).encrypt(nonce, body, None))
    assert decrypt_response_body(enc_key, encrypted) == body
    rts = "1700000000000"
    msg = f"/api/customer/user/current|200|{rts}|{hashlib.sha256(body).hexdigest()}"
    rsig = hmac.new(sign_key, msg.encode(), hashlib.sha256).hexdigest()
    assert verify_response_signature(sign_key, "/api/customer/user/current", 200, rts, body, rsig)
    assert not verify_response_signature(sign_key, "/api/customer/user/current", 200, rts, body, "0" * 64)


def test_action_proof_vector():
    challenge = {
        "algorithm_version": "ap-v1", "challenge_id": "chal-0001",
        "server_nonce": "server-nonce-1", "user_id": 4242,
        "action": "resource_unlock", "method": "POST",
        "path_template": "/api/customer/resources/{slug}/unlock",
        "resource_slug": "50b2ed230cb011f0a84e0242ac130004", "body_hash": "",
        "issued_at": 1700000000, "expires_at": 1700000300,
        "table_version": "tv-test-1", "profile": "profile-test",
        "profile_salt": "salt-test",
    }
    headers = solve_action_proof(
        challenge, session_hint="test-cid-0001",
        request_nonce="00112233445566778899aabbccddeeff", body_hash="")
    assert headers["X-Action-Proof"] == (
        "12f9650c7cf2603c5cd3c15263fed52116296df24bc1c337a78e5f9d803b7a325f2b39be079614f3ccfadb6ffb6129b07e61b97dfb9897721626992f981969872e7ebeddb794bd6ac40bafa15fa67ae02ef5404acc58c64ad5c5eace558dcbbe9b7e00b3c5f7bf5dd601e55b7502c8de1205b3650b4c84c935b5970ade8042ba6917bbfe173bb37e45bb2d858e3b686b71d78ac9d64714a693880c5b8b2f29d95cdf6574495b1449a1d3089ed653ce0d08c7e51f745a3f6a05fec0a2cdf3cb16318b0d5427768c724fd8e4f24d21a4f5065deee6340a3a057fcdf99c94e069f5c1feb8800bf030b824eef736c07e485a5fa12b93a16665e2a0b5504812e75b7e09165c81c487b959825d21ff2464eb97e35194b034a716f29a959835e71ec84a")


def test_re0_client_flow_login_search_unlock_checkin():
    async def _run():
        server = MockRe0Server()
        settings = _settings()
        client = server.client(settings)
        prof = await client.login()
        assert prof["nickname"] == "测试用户"
        assert prof["points"] == 4032
        session = json.loads(settings.get_secret("re0_session"))
        assert session["bind_secret"] == "bind-123"
        assert session["cookies"]["hdh_uid"] == "4242"

        status = await client.status()
        assert status.ok is True
        assert "测试用户" in status.message and "4032" in status.message

        candidates = await client.search_candidates(
            tmdb_id="281538", media_type="tv", title="沉默的荣耀")
        assert [c.slug for c in candidates] == [SLUG_115, SLUG_QUARK]
        first = candidates[0]
        assert first.source == "re0"
        assert first.pan_type == "115"
        assert first.points == 0
        assert first.needs_unlock is True
        assert first.episode_range == "S01E01-E23"
        assert first.size_bytes > 0
        assert "media_url" not in first.raw
        assert candidates[1].pan_type == "quark"

        unlocked = await client.unlock(first)
        assert unlocked.link == "https://115.com/s/abc123?password=x7k2"
        assert unlocked.points_before == 4032
        assert unlocked.points_after == 4032

        checkin = await client.checkin()
        assert checkin == {"ok": True, "points": 8, "message": "签到成功", "total": 4040, "already": False}
        again = await client.checkin()
        assert again["already"] is True and again["points"] == 0

        handshakes = server.handshakes
        client2 = server.client(settings)
        prof2 = await client2.profile(fresh=True)
        assert prof2["points"] == 4040
        assert server.handshakes == handshakes

    asyncio.run(_run())


def test_re0_movie_search_falls_back_to_keyword_resources():
    """电影订阅：playlist 无命中时回退 /resources 必须带 q 关键词，
    否则上游 400「缺少查询参数」拖垮整轮订阅检查（sub4 实案）。"""
    async def _run():
        server = MockRe0Server()
        client = server.client(_settings())
        await client.login()
        candidates = await client.search_candidates(
            tmdb_id="1003596", media_type="movie", title="复仇者联盟5")
        assert [c.slug for c in candidates] == ["avengers5-115"]
        assert candidates[0].tmdb_id == "1003596"

    asyncio.run(_run())


def test_re0_title_only_search_degrades_on_resources_500():
    """无 tmdb 的纯标题搜索：/resources 上游 500 时降级为无候选，
    不再向上抛 network 错误拖垮整轮订阅检查（2026-12-11 上游
    INTERNAL_ERROR 实测）。"""
    async def _run():
        server = MockRe0Server(resources_500=True)
        client = server.client(_settings())
        await client.login()
        candidates = await client.search_candidates(title="复仇者联盟5", media_type="movie")
        assert candidates == []
        # tmdb 分支同样降级（playlist 空 + resources 500）
        candidates = await client.search_candidates(
            tmdb_id="1003596", media_type="movie", title="复仇者联盟5")
        assert candidates == []

    asyncio.run(_run())


def test_re0_login_wrong_password_and_proof_failure():
    async def _run():
        server = MockRe0Server()
        client = server.client(_settings(re0_password="example-password"))
        with pytest.raises(ClientError) as exc:
            await client.login()
        assert exc.value.kind == "auth"

        server2 = MockRe0Server(accept_proof=False)
        client2 = server2.client(_settings())
        await client2.login()
        candidates = await client2.search_candidates(tmdb_id="281538", media_type="tv")
        with pytest.raises(ClientError) as exc2:
            await client2.unlock(candidates[0])
        assert exc2.value.kind == "manual"
        assert exc2.value.provider_code == "action_proof_failed"

    asyncio.run(_run())


def test_subs_search_source_prefers_re0_candidates_and_unlocks():
    from app.tesee.clients.common import ResourceCandidate, UnlockResult
    from app.tesee.engine.subs import SubsEngine
    from app.tesee.engine.tracking import parse_source_priority

    class FakeRe0:
        def __init__(self):
            self.calls = []
            self.unlocks = 0

        async def search_candidates(self, tmdb_id="", media_type="", title="", include_unlocked=False):
            self.calls.append((tmdb_id, media_type, title))
            return [ResourceCandidate(
                source="re0", slug=SLUG_115, title="沉默的荣耀 S01E01-E23",
                media_type="tv", tmdb_id=tmdb_id, episode_range="S01E01-E23",
                pan_type="115", points=0, needs_unlock=True)]

        async def unlock(self, candidate, max_points=None):
            self.unlocks += 1
            return UnlockResult(link="https://115.com/s/abc", pan_type="115",
                                points_before=4032, points_after=4032)

    async def _run():
        fake = FakeRe0()
        engine = SubsEngine(None, _settings(), {"re0": fake})
        sub = {"title": "沉默的荣耀", "tmdb_id": "281538", "media_type": "tv"}
        found = await engine._search_source("re0", "沉默的荣耀", sub)
        assert fake.calls == [("281538", "tv", "沉默的荣耀")]
        assert found[0].source == "re0"
        unlocked = await engine._unlock(fake, found[0])
        assert unlocked.link == "https://115.com/s/abc"
        assert fake.unlocks == 1

    asyncio.run(_run())
    assert parse_source_priority(_settings()) == ("hdhaven", "re0", "jying", "radar")
    assert parse_source_priority(
        _settings(candidate_source_priority="hdhaven,jying,radar")
    ) == ("hdhaven", "jying", "radar", "re0")


def test_re0_link_parsing_and_tg_direct_confirm():
    from app.hdhaven_direct import DirectResult
    from app.tesee.engine.links import parse_re0_targets
    from app.tg_link_bot import TgLinkBotService

    targets = parse_re0_targets(f"https://re0.me/resource/115/{SLUG_115} 1080p")
    assert len(targets) == 1
    assert targets[0].slug == SLUG_115 and targets[0].pan_pref == "p115"
    assert parse_re0_targets("https://re0.me/tmdb/tv/281538")[0].tmdb_id == "281538"
    assert parse_re0_targets("https://re0.me/tv/media123")[0].media_slug == "media123"
    assert parse_re0_targets("TMDB ID: 281538 光鸭") == []
    assert parse_re0_targets("影巢 TMDB ID: 281538 光鸭")[0].pan_pref == "guangya"

    class FakeDirect:
        def __init__(self):
            self.confirms = []

        async def execute(self, target, confirm=False, source="", notify=True):
            self.confirms.append(confirm)
            if not confirm:
                return DirectResult("needs_confirm", "解锁需 5 积分", title="沉默的荣耀",
                                    pan="p115", slug=target.slug, points_cost=5,
                                    points_balance=4032)
            return DirectResult("ok", "转存成功", title="沉默的荣耀", pan="p115",
                                slug=target.slug, points_cost=5, points_balance=4027)

    async def _run():
        settings = FakeSettings({"tg_admin_ids": "1001"})
        direct = FakeDirect()
        bot = TgLinkBotService(None, settings, re0_direct=direct)
        replies = []

        async def reply(chat_id, text):
            replies.append(text)

        msg = {"from": {"id": 1001}, "chat": {"id": 1001, "type": "private"},
               "text": f"https://re0.me/resource/115/{SLUG_115}"}
        assert await bot.handle_message(msg, reply) is True
        assert direct.confirms == [False]
        assert any("回复「确认」" in text for text in replies)
        confirm_msg = {"from": {"id": 1001}, "chat": {"id": 1001, "type": "private"},
                       "text": "确认"}
        assert await bot.handle_message(confirm_msg, reply) is True
        assert direct.confirms == [False, True]
        assert any("影巢《沉默的荣耀》已转存到115" in text for text in replies)

    asyncio.run(_run())


def test_checkin_engine_re0_bound_unbound_and_disabled():
    from app.db import Database
    from app.tesee import models
    from app.tesee.engine.checkin import CheckinEngine

    class FakeRe0:
        def __init__(self):
            self.calls = 0

        async def checkin(self):
            self.calls += 1
            return {"points": 8, "message": "签到成功", "total": 4040, "already": False}

    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = Database(os.path.join(tmp, "re0.db"))
            db.init()
            fake = FakeRe0()
            unbound = CheckinEngine(db, FakeSettings(), {"re0": fake})
            summary = await unbound.run_once()
            assert summary["re0"]["skipped"] is True
            assert fake.calls == 0
            assert [r for r in models.list_checkins(db) if r.site == "re0"] == []
            assert "影巢" not in summary["text"]

            settings = _settings()
            engine = CheckinEngine(db, settings, {"re0": fake})
            outcome = await engine.checkin_site("re0", force=True)
            assert outcome["ok"] is True and outcome["points"] == 8
            rows = [r for r in models.list_checkins(db) if r.site == "re0"]
            assert len(rows) == 1 and rows[0].total == 4040

            disabled = CheckinEngine(db, _settings(re0_checkin_enabled="0"), {"re0": fake})
            outcome2 = await disabled.checkin_site("re0", force=True)
            assert outcome2["skipped"] is True and fake.calls == 1

    asyncio.run(_run())


def test_re0_settings_save_test_connection_and_checkin_routes(tmp_path):
    from types import SimpleNamespace

    from fastapi.testclient import TestClient

    from app.main import create_app

    application = create_app(tmp_path / "data", start_watcher=False)
    application.state.settings.set("tesee_scheduler_enabled", "0")
    settings = application.state.settings
    settings.set_secret("re0_session", "stale-session")
    settings.set("re0_bound_user", "旧用户")

    class FakeRe0:
        async def status(self):
            return SimpleNamespace(
                ok=True, configured=True, message="已绑定 测试用户，积分 4032",
                needs_login=False, needs_manual=False, points=4032)

    class FakeCheckin:
        def __init__(self):
            self.calls = []

        async def checkin_site(self, site, force=False):
            self.calls.append((site, force))
            return {"ok": True, "message": "签到成功", "points": 8, "total": 4040}

    runtime = application.state.tesee
    runtime.clients["re0"] = FakeRe0()
    fake_checkin = FakeCheckin()
    runtime.checkin_engine = fake_checkin

    with TestClient(application) as client:
        setup = client.post(
            "/setup",
            data={"username": "admin", "password": "test-admin-pass",
                  "confirm": "test-admin-pass"},
            follow_redirects=False)
        assert setup.status_code == 303

        page = client.get("/tesee/subs/settings")
        assert page.status_code == 200
        assert "影巢（RE0）" in page.text
        assert 'action="/settings/re0/save"' in page.text
        assert 'data-test-service="re0"' in page.text

        saved = client.post(
            "/settings/re0/save",
            data={"re0_username": "re0-test-user",
                  "re0_password": "re0-test-password",
                  "re0_api_base": "https://re0.me",
                  "re0_direct_max_points": "5",
                  "re0_checkin_enabled": "1"},
            follow_redirects=False)
        assert saved.status_code == 303
        assert settings.get("re0_username") == "re0-test-user"
        assert settings.get_secret("re0_password") == "re0-test-password"
        assert settings.get("re0_direct_max_points") == "5"
        assert settings.get_secret("re0_session") == ""
        assert settings.get("re0_bound_user") == ""

        page2 = client.get("/tesee/subs/settings")
        assert "re0-test-user" in page2.text
        assert "re0-test-password" not in page2.text

        tested = client.post("/tesee/accounts/re0/test")
        assert tested.status_code == 200
        assert tested.json()["ok"] is True
        assert "4032" in tested.json()["message"]

        checkins = client.get("/tesee/checkins")
        assert checkins.status_code == 200
        assert "影巢" in checkins.text
        assert 'action="/tesee/checkins/site/re0"' in checkins.text

        manual = client.post("/tesee/checkins/site/re0", follow_redirects=False)
        assert manual.status_code == 303
        assert fake_checkin.calls == [("re0", True)]
