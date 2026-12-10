"""client_ip 转发头信任边界：公网直连时伪造的 CF/XFF 头必须被忽略。"""
from types import SimpleNamespace

from app.security import client_ip


def _req(peer: str, headers: dict | None = None):
    return SimpleNamespace(
        client=SimpleNamespace(host=peer),
        headers=headers or {},
    )


def test_public_peer_spoofed_headers_ignored():
    req = _req("203.0.113.9", {"cf-connecting-ip": "198.51.100.1",
                               "x-forwarded-for": "198.51.100.2"})
    assert client_ip(req) == "203.0.113.9"


def test_loopback_proxy_headers_honored():
    req = _req("127.0.0.1", {"cf-connecting-ip": "198.51.100.1"})
    assert client_ip(req) == "198.51.100.1"


def test_private_proxy_xff_honored():
    req = _req("172.17.0.1", {"x-forwarded-for": "198.51.100.2, 10.0.0.1"})
    assert client_ip(req) == "198.51.100.2"


def test_no_headers_falls_back_to_peer():
    assert client_ip(_req("192.168.1.50")) == "192.168.1.50"
    assert client_ip(_req("")) == "unknown"
