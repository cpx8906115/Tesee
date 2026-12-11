"""内置社区授权（v1.6.0）测试：离线验签、全功能、无服务器请求、篡改拒绝。

用本地生成的测试密钥对签发 bundled 令牌并注入 LicenseManager，
不触碰生产令牌；另有一条用例校验发布包内嵌的生产令牌本身可验签。
"""

from __future__ import annotations

import base64
import json

import httpx
import pytest
from cryptography.hazmat.primitives import serialization
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey

from app.license import (
    BUNDLED_LICENSE_TOKEN,
    FEATURES,
    LICENSE_PUBLIC_KEYS,
    STATE_BUNDLED,
    LicenseManager,
    is_bundled_payload,
    parse_and_verify_token,
)

KID = "test-bundled"


def _b64url(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode("ascii")


class Signer:
    def __init__(self):
        self.private = Ed25519PrivateKey.generate()
        pub = self.private.public_key().public_bytes(
            serialization.Encoding.Raw, serialization.PublicFormat.Raw)
        self.public_keys = {KID: base64.b64encode(pub).decode("ascii")}

    def token(self, payload: dict) -> str:
        body = json.dumps(payload, separators=(",", ":"), sort_keys=True).encode("utf-8")
        return f"{_b64url(body)}.{_b64url(self.private.sign(body))}"


def bundled_payload(**overrides) -> dict:
    payload = {
        "type": "bundled",
        "license_id": "community",
        "machine_id": "*",
        "plan": "perpetual",
        "features": list(FEATURES),
        "issued_at": 1_700_000_000,
        "expires_at": None,
        "grace_until": None,
        "kid": KID,
    }
    payload.update(overrides)
    return payload


def make_manager(tmp_path, signer, bundled_token, transport=None, settings=None):
    return LicenseManager(
        settings if settings is not None else {},
        tmp_path / "data",
        server_url="https://license.test",
        transport=transport,
        public_keys=signer.public_keys,
        mode="enforce",
        bundled_token=bundled_token,
    )


def exploding_transport():
    def handler(request: httpx.Request) -> httpx.Response:
        raise AssertionError(f"不应发起服务器请求: {request.url}")

    return httpx.MockTransport(handler)


def test_bundled_token_grants_full_features_offline(tmp_path):
    signer = Signer()
    manager = make_manager(
        tmp_path, signer, signer.token(bundled_payload()),
        transport=exploding_transport())
    assert manager.bundled_active() is True
    assert manager.state() == STATE_BUNDLED
    assert manager.features() == list(FEATURES)
    assert all(manager.feature_allowed(f) for f in FEATURES)
    status = manager.status()
    assert status["bundled"] is True
    assert status["state_label"] == "社区授权（内置）"
    assert status["plan"] == "perpetual"
    assert status["expires_at"] is None


def test_bundled_verify_activate_deactivate_never_touch_network(tmp_path):
    signer = Signer()
    manager = make_manager(
        tmp_path, signer, signer.token(bundled_payload()),
        transport=exploding_transport())
    assert manager.verify()["ok"] is True
    assert manager.verify()["state"] == STATE_BUNDLED
    assert manager.activate("TSEE-AAAA-BBBB-CCCC-DDDD")["ok"] is True
    assert manager.deactivate()["ok"] is True
    assert manager.state() == STATE_BUNDLED


def test_tampered_bundled_token_rejected(tmp_path):
    signer = Signer()
    token = signer.token(bundled_payload())
    body, sig = token.split(".")
    tampered = body + "." + ("A" if sig[0] != "A" else "B") + sig[1:]
    manager = make_manager(tmp_path, signer, tampered)
    assert manager.bundled_active() is False
    assert manager.state() == "unlicensed"
    assert manager.features() == []


def test_bundled_payload_shape_enforced(tmp_path):
    signer = Signer()
    # 绑机器的普通令牌冒充 bundled：machine_id 非 "*" 应被拒
    bound = signer.token(bundled_payload(machine_id="sha256:abc"))
    assert make_manager(tmp_path, signer, bound).bundled_active() is False
    # 带到期时间的 bundled 应被拒
    expiring = signer.token(bundled_payload(expires_at=1_900_000_000))
    assert make_manager(tmp_path, signer, expiring).bundled_active() is False
    # 无 type=bundled 应被拒
    plain = signer.token(bundled_payload(type="standard"))
    assert make_manager(tmp_path, signer, plain).bundled_active() is False


def test_bundled_overrides_revoked_stored_token(tmp_path):
    signer = Signer()
    settings = {"license_reject_reason": "revoked"}
    manager = make_manager(
        tmp_path, signer, signer.token(bundled_payload()),
        transport=exploding_transport(), settings=settings)
    # 旧吊销记录不影响内置授权：升级后不出现锁定
    assert manager.state() == STATE_BUNDLED
    assert all(manager.feature_allowed(f) for f in FEATURES)


def test_shipped_bundled_token_verifies_with_production_keys(tmp_path):
    payload = parse_and_verify_token(BUNDLED_LICENSE_TOKEN, LICENSE_PUBLIC_KEYS)
    assert is_bundled_payload(payload)
    assert payload["plan"] == "perpetual"
    assert set(payload["features"]) == set(FEATURES)
    manager = LicenseManager({}, tmp_path / "data", mode="enforce")
    assert manager.state() == STATE_BUNDLED
    assert manager.status()["license_id"] == "community"
