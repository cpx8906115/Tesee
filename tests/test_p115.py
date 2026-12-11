"""115 秒传模块测试：协议层 / 哈希 / 秒传码 / 客户端（全 mock，不联网）。"""

import base64
import hashlib
import hmac
import json
import struct
import zlib
from urllib.parse import parse_qs, urlsplit

import httpx
import pytest

import app.clients.p115 as p115_module
from app.clients.p115 import (
    BROWSER_UA,
    P115Client,
    P115Error,
    build_cookie,
    parse_cookie,
    qr_login,
    qr_status,
    qr_token,
)
from app.p115cipher import (
    AES_PUBKEY,
    APPVERSION,
    CRC_SALT,
    MD5_SALT,
    UA as UA_115,
    aes_decrypt,
    aes_encrypt,
    build_initupload_body,
    decrypt_response,
    lz4_decompress_115,
    make_k_ec,
    make_sig,
    make_token,
)
from app.p115code import make_code, make_link, parse_codes
from app.p115hash import hash_file, sha1_range

COOKIE = "UID=10001_A1_1700000000; CID=cidval; SEID=seidval; KID=kidval"
USERKEY = "UK-test-123"
SHA1_HELLO = hashlib.sha1(b"hello world").hexdigest().upper()


# -- 测试替身 ---------------------------------------------------------------
class FakeClock:
    def __init__(self, start=1000.0):
        self.now = start
        self.sleeps = []

    def time(self):
        return self.now

    def sleep(self, seconds):
        self.sleeps.append(seconds)
        self.now += seconds


class MockTransport:
    def __init__(self, handler):
        self.handler = handler
        self.calls = []

    def __call__(self, method, url, headers, data=None, params=None, timeout=30):
        call = {
            "method": method,
            "url": url,
            "headers": dict(headers or {}),
            "data": data,
            "params": params,
            "timeout": timeout,
        }
        self.calls.append(call)
        return self.handler(call)


def _json_response(payload, status=200):
    return status, {}, json.dumps(payload).encode("utf-8")


def _userkey_handler(call):
    return _json_response({"state": True, "data": {"userkey": USERKEY}})


def _lz4_literal_block(data: bytes) -> bytes:
    """纯 literal 的 LZ4 block 编码（测试构造加密响应专用）。"""
    size = len(data)
    if size < 15:
        return bytes([size << 4]) + data
    out = bytearray([0xF0])
    remaining = size - 15
    while remaining >= 255:
        out.append(255)
        remaining -= 255
    out.append(remaining)
    out += data
    return bytes(out)


def _encrypted_response(payload: dict, chunk_size=64):
    plain = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    framed = b"".join(
        struct.pack("<H", len(block)) + block
        for block in (
            _lz4_literal_block(plain[index : index + chunk_size])
            for index in range(0, len(plain), chunk_size)
        )
    )
    # 真实帧格式：密文后带 12 字节尾帧（NAS 实测），解密时截断忽略。
    return 200, {}, aes_encrypt(framed) + bytes(range(12))


def _decrypt_form_data(data_b64) -> dict:
    # 请求体现为裸密文字节；兼容旧 base64 字符串入参。
    raw = base64.b64decode(data_b64) if isinstance(data_b64, str) else bytes(data_b64)
    plain = aes_decrypt(raw).decode("utf-8")
    return {key: values[0] for key, values in parse_qs(plain).items()}


def _make_client(handler, min_interval=0.0, clock=None):
    clock = clock or FakeClock()
    transport = MockTransport(handler)
    client = P115Client(
        COOKIE,
        transport=transport,
        min_interval=min_interval,
        sleeper=clock.sleep,
        clock=clock.time,
    )
    return client, transport, clock


def _write_file(tmp_path, content: bytes, name="movie.mkv"):
    path = tmp_path / name
    path.write_bytes(content)
    return path


# -- 哈希 -------------------------------------------------------------------
def test_hash_small_file(tmp_path):
    path = _write_file(tmp_path, b"hello world")
    progress = []
    result = hash_file(path, progress_cb=lambda done, total: progress.append((done, total)))
    assert result == {"sha1": SHA1_HELLO, "preid": SHA1_HELLO, "size": 11}
    assert progress == [(11, 11)]


def test_hash_large_file_preid(tmp_path):
    content = (b"0123456789abcdef" * 12500)[:200000]
    path = _write_file(tmp_path, content)
    result = hash_file(path, chunk_size=65536)
    assert result["size"] == 200000
    assert result["sha1"] == hashlib.sha1(content).hexdigest().upper()
    assert result["preid"] == hashlib.sha1(content[:131072]).hexdigest().upper()
    assert result["preid"] != result["sha1"]


def test_hash_preid_boundary(tmp_path):
    exact = b"x" * 131072
    result = hash_file(_write_file(tmp_path, exact, "exact.bin"))
    assert result["preid"] == result["sha1"] == hashlib.sha1(exact).hexdigest().upper()
    over = exact + b"y"
    result = hash_file(_write_file(tmp_path, over, "over.bin"))
    assert result["preid"] == hashlib.sha1(exact).hexdigest().upper()
    assert result["sha1"] == hashlib.sha1(over).hexdigest().upper()


def test_hash_empty_file(tmp_path):
    result = hash_file(_write_file(tmp_path, b""))
    empty = hashlib.sha1(b"").hexdigest().upper()
    assert result == {"sha1": empty, "preid": empty, "size": 0}


def test_sha1_range(tmp_path):
    content = bytes(range(256)) * 4
    path = _write_file(tmp_path, content)
    assert sha1_range(path, 0, 99) == hashlib.sha1(content[:100]).hexdigest().upper()
    assert sha1_range(path, 100, 199) == hashlib.sha1(content[100:200]).hexdigest().upper()
    # end 超界钳制到文件末尾
    assert sha1_range(path, 1000, 999999) == hashlib.sha1(content[1000:]).hexdigest().upper()
    with pytest.raises(ValueError):
        sha1_range(path, 10, 9)
    with pytest.raises(ValueError):
        sha1_range(path, len(content), len(content) + 10)


# -- AES / 签名 ---------------------------------------------------------------
def test_aes_roundtrip_and_no_pad_on_multiple():
    for plain in (b"", b"a", b"123456789012345", b"0123456789abcdef", b"0123456789abcdefg", b"x" * 32, b"y" * 100):
        cipher = aes_encrypt(plain)
        assert len(cipher) % 16 == 0
        assert aes_decrypt(cipher) == plain
    # 恰好 16 倍数不填充：密文长度与明文相同
    assert len(aes_encrypt(b"0123456789abcdef")) == 16
    assert len(aes_encrypt(b"x" * 32)) == 32
    # 15 字节明文补 1 字节；明文尾部像填充也不误删
    tricky = b"A" * 13 + b"\x02\x02"
    assert aes_decrypt(aes_encrypt(tricky)) == tricky


def test_aes_decrypt_rejects_bad_length():
    with pytest.raises(ValueError):
        aes_decrypt(b"12345")


def test_k_ec_structure():
    ts = 1700000000
    decoded = base64.b64decode(make_k_ec(ts))
    assert len(decoded) == 48
    payload, crc_bytes = decoded[:44], decoded[44:]
    assert payload[:15] == AES_PUBKEY[:15]
    assert payload[15:20] == b"\x00s\x00\x00\x00"
    assert payload[20:24] == ts.to_bytes(4, "little")
    assert payload[24:39] == AES_PUBKEY[15:]
    assert payload[39:44] == b"\x00\x01\x00\x00\x00"
    expected_crc = zlib.crc32(CRC_SALT.encode() + payload) & 0xFFFFFFFF
    assert crc_bytes == expected_crc.to_bytes(4, "little")


def test_sig_and_token_independent():
    userid, fileid, target, userkey = 10001, SHA1_HELLO, "U_1_123", USERKEY
    inner = hashlib.sha1(f"{userid}{fileid}{target}0".encode()).hexdigest()
    expected_sig = hashlib.sha1((userkey + inner + "000000").encode()).hexdigest().upper()
    assert make_sig(userid, fileid, target, userkey) == expected_sig

    sign_key, sign_val, t = "SK", "SV", 1700000000
    material = (
        MD5_SALT
        + f"{fileid}12345{sign_key}{sign_val}{userid}{t}"
        + hashlib.md5(str(userid).encode()).hexdigest()
        + APPVERSION
    )
    assert make_token(fileid, 12345, sign_key, sign_val, userid, t) == hashlib.md5(material.encode()).hexdigest()


def test_build_initupload_body_fields():
    t = 1700000000
    k_ec, data_b64 = build_initupload_body(
        filename="沧元图.mkv", fileid=SHA1_HELLO.lower(), filesize=12345,
        pid=123, userid=10001, userkey=USERKEY, t=t,
    )
    assert k_ec == make_k_ec(t)
    fields = _decrypt_form_data(data_b64)
    assert fields["fileid"] == SHA1_HELLO
    assert fields["target"] == "U_1_123"
    assert fields["filename"] == "沧元图.mkv"
    assert fields["filesize"] == "12345"
    assert fields["userid"] == "10001"
    assert fields["t"] == str(t)
    assert fields["topupload"] == "true"
    assert fields["appversion"] == APPVERSION
    assert "appid" not in fields  # 假值项被过滤
    assert "sign_key" not in fields
    assert "path" not in fields
    assert fields["sig"] == make_sig(10001, SHA1_HELLO, "U_1_123", USERKEY)
    assert fields["token"] == make_token(SHA1_HELLO, 12345, "", "", 10001, t)

    _k2, data2 = build_initupload_body(
        filename="剧集/沧元图.mkv", fileid=SHA1_HELLO, filesize=1,
        pid="0", userid=10001, userkey=USERKEY, sign_key="SK", sign_val="SV", t=t,
    )
    fields2 = _decrypt_form_data(data2)
    assert fields2["path"] == "剧集"
    assert fields2["sign_key"] == "SK"
    assert fields2["sign_val"] == "SV"
    assert fields2["token"] == make_token(SHA1_HELLO, 1, "SK", "SV", 10001, t)


# -- LZ4 ----------------------------------------------------------------------
def test_lz4_literal_and_match_blocks():
    # 纯 literal 块
    literal = _lz4_literal_block(b"hello lz4 world")
    framed = struct.pack("<H", len(literal)) + literal
    assert lz4_decompress_115(framed) == b"hello lz4 world"
    # 带 match：abcd + offset4 拷 8 字节 = abcdabcdabcd
    match_block = bytes([0x44]) + b"abcd" + bytes([4, 0]) + bytes([0x00])
    framed = struct.pack("<H", len(match_block)) + match_block
    assert lz4_decompress_115(framed) == b"abcdabcdabcd"
    # 扩展长度：literal 20 字节
    ext_literal = _lz4_literal_block(b"0123456789abcdefghij")
    framed = struct.pack("<H", len(ext_literal)) + ext_literal
    assert lz4_decompress_115(framed) == b"0123456789abcdefghij"
    # match 扩展：ab + offset2 拷 40 字节
    ext_match = bytes([0x2F]) + b"ab" + bytes([2, 0, 21]) + bytes([0x00])
    framed = struct.pack("<H", len(ext_match)) + ext_match
    assert lz4_decompress_115(framed) == b"ab" * 21


def test_lz4_multiblock_and_invalid():
    block1 = _lz4_literal_block(b"first-")
    block2 = _lz4_literal_block(b"second")
    framed = struct.pack("<H", len(block1)) + block1 + struct.pack("<H", len(block2)) + block2
    assert lz4_decompress_115(framed) == b"first-second"
    assert lz4_decompress_115(b"") == b""
    with pytest.raises(ValueError):
        lz4_decompress_115(b"\x05\x00ab")  # 块长越界
    with pytest.raises(ValueError):
        bad = bytes([0x10]) + b"a" + bytes([9, 0])  # offset 超出已输出
        lz4_decompress_115(struct.pack("<H", len(bad)) + bad)


def test_decrypt_response_roundtrip():
    payload = {"state": True, "status": 2, "pickcode": "abc123", "msg": "成功"}
    _status, _headers, body = _encrypted_response(payload)
    assert decrypt_response(body) == payload


def test_decrypt_response_real_frame_trailer():
    """回归：真实响应为「密文 + 12 字节尾帧」（156 字节样本），尾帧不参与解密。

    样本为 2026-12-10 NAS 实测的 status 4 响应帧（密文 144 + 尾帧 12）。
    """
    body = bytes.fromhex(
        "33ef3f22d47d500572a4db5381265b6d8baddd674a464320c1313a3b2b770850"
        "d3fdc2d1b705ada2b84bda3714ae2a5c8baa5785c00058de4e154ef0ec75da34"
        "bd57347622f159064b592e60f165d8feea4f3dc51359cb74f10abe2c93187d8"
        "980c6a40cef92e77dd8320a93bb3af32e344d86eaea82bc8c95604c46a882850"
        "89ca180caf990add48fc015d6e0e14c9266f5f5f5010100f54a649753"
    )
    assert len(body) == 156
    result = decrypt_response(body)
    assert result["status"] == 4
    assert result["statuscode"] == 402
    assert result["request"] == "upload"
    # 无尾帧的纯密文同样可解；过短帧报错。
    _status, _headers, pure = _encrypted_response({"status": 1})
    assert decrypt_response(pure[:-12]) == {"status": 1}
    with pytest.raises(ValueError):
        decrypt_response(b"\x00" * 12)


# -- 秒传码 ---------------------------------------------------------------------
def test_code_roundtrip_chinese():
    sha1, preid = "A" * 40, "B" * 40
    code = make_code("沧元图 S01E107.mkv", 12345, sha1.lower(), preid.lower())
    assert code == f"沧元图 S01E107.mkv|12345|{sha1}|{preid}"
    ok, errors = parse_codes(code)
    assert errors == []
    assert ok == [{"name": "沧元图 S01E107.mkv", "size": 12345, "sha1": sha1, "preid": preid}]
    ok2, _ = parse_codes(make_link("沧元图 S01E107.mkv", 12345, sha1, preid))
    assert ok2 == ok


def test_code_parse_variants_and_errors():
    sha1, preid = "c" * 40, "D" * 40
    text = "\n".join(
        [
            f"a.mkv | 100 | {sha1} | {preid}",  # 字段间空格
            f"115://b.mkv|200|{sha1}",  # 无 preid
            "",  # 空行跳过
            "bad-line",
            f"c.mkv|-5|{sha1}|{preid}",  # 负 size
            f"d.mkv|10|{'Z' * 40}|{preid}",  # sha1 非 hex
            f"e.mkv|10|{sha1}|short",  # preid 非 40 hex
            f"f.mkv|10.5|{sha1}|{preid}",  # size 非整数
        ]
    )
    ok, errors = parse_codes(text)
    assert ok == [
        {"name": "a.mkv", "size": 100, "sha1": sha1.upper(), "preid": preid},
        {"name": "b.mkv", "size": 200, "sha1": sha1.upper(), "preid": ""},
    ]
    assert errors == [
        "bad-line",
        f"c.mkv|-5|{sha1}|{preid}",
        f"d.mkv|10|{'Z' * 40}|{preid}",
        f"e.mkv|10|{sha1}|short",
        f"f.mkv|10.5|{sha1}|{preid}",
    ]


def test_code_make_sanitizes_name():
    code = make_code("a|b\nc.mkv", 1, "A" * 40, "B" * 40)
    assert code.startswith("a_b_c.mkv|1|")
    ok, errors = parse_codes(code)
    assert errors == [] and ok[0]["name"] == "a_b_c.mkv"


# -- 客户端：登录与目录 ---------------------------------------------------------
def test_userid_from_cookie():
    client, _transport, _clock = _make_client(_userkey_handler)
    assert client.userid == 10001
    bad = P115Client("CID=x", transport=MockTransport(_userkey_handler))
    with pytest.raises(P115Error):
        _ = bad.userid


def test_check_login_ok_and_expired():
    def ok_handler(call):
        assert "check/sso" in call["url"]
        assert call["headers"]["Cookie"] == COOKIE
        assert call["headers"]["User-Agent"] == BROWSER_UA
        return _json_response({"state": True, "errno": 0, "data": {"userid": "10001"}})

    client, _t, _c = _make_client(ok_handler)
    assert client.check_login() == {"ok": True, "userid": "10001", "errno": 0, "msg": ""}

    client2, _t2, _c2 = _make_client(
        lambda call: _json_response({"state": False, "errno": 99, "msg": "登录过期"})
    )
    result = client2.check_login()
    assert result["ok"] is False
    assert result["errno"] == 99
    assert result["msg"] == "登录过期"


def test_check_login_wechatmini_state_zero_with_user_id():
    """wechatmini 槽位实测形状：state=0 + check_ssd + data.user_id → 登录有效。"""
    client, _t, _c = _make_client(
        lambda call: _json_response({
            "state": 0, "check_ssd": True,
            "data": {"user_id": 10115135, "user_name": "tester"},
        })
    )
    result = client.check_login()
    assert result["ok"] is True
    assert result["userid"] == "10115135"


def test_check_login_empty_data_not_logged_in():
    client, _t, _c = _make_client(
        lambda call: _json_response({"state": 0, "data": {}})
    )
    result = client.check_login()
    assert result["ok"] is False
    assert result["userid"] == ""


def test_check_login_errno99_beats_user_id():
    client, _t, _c = _make_client(
        lambda call: _json_response({
            "state": 0, "errno": 99, "data": {"user_id": 10115135},
        })
    )
    assert client.check_login()["ok"] is False


def test_list_dir_normalize_and_error():
    def handler(call):
        assert call["params"]["cid"] == "123"
        assert call["params"]["aid"] == 1
        return _json_response(
            {
                "state": True,
                "count": 2,
                "data": [
                    {"cid": "900", "fc": 0, "n": "剧集", "pid": "123", "pc": "pcdir"},
                    {"fid": "901", "fc": 1, "n": "a.mkv", "s": 555, "pid": "123", "pc": "pcfile", "sha1": "ab" * 20},
                ],
            }
        )

    client, _t, _c = _make_client(handler)
    result = client.list_dir(123)
    assert result["count"] == 2
    assert result["items"][0] == {
        "fid": "900", "name": "剧集", "is_dir": True, "size": 0,
        "pid": "123", "pickcode": "pcdir", "sha1": "", "modified": 0.0,
    }
    assert result["items"][1] == {
        "fid": "901", "name": "a.mkv", "is_dir": False, "size": 555,
        "pid": "123", "pickcode": "pcfile", "sha1": "AB" * 20,
        "modified": 0.0,
    }

    client2, _t2, _c2 = _make_client(
        lambda call: _json_response({"state": False, "errno": 99, "msg": "过期"})
    )
    with pytest.raises(P115Error) as excinfo:
        client2.list_dir(0)
    assert excinfo.value.errno == 99


def test_list_all_pagination():
    total = 2500

    def handler(call):
        offset, limit = call["params"]["offset"], call["params"]["limit"]
        items = [
            {"fid": str(i), "fc": 1, "n": f"f{i}.mkv", "s": i, "pid": "0", "pc": f"pc{i}"}
            for i in range(offset, min(offset + limit, total))
        ]
        return _json_response({"state": True, "count": total, "data": items})

    client, transport, _c = _make_client(handler)
    items = client.list_all(0)
    assert len(items) == total
    assert items[0]["fid"] == "0" and items[-1]["fid"] == "2499"
    assert [call["params"]["offset"] for call in transport.calls] == [0, 1000, 2000]


def test_mkdir_delete_recycle():
    def handler(call):
        if "files/add" in call["url"]:
            assert call["data"] == {"pid": "123", "cname": "新目录"}
            return _json_response({"state": True, "data": {"cid": "777"}})
        if "rb/delete" in call["url"]:
            assert call["data"] == {"fid[0]": "11", "fid[1]": "22"}
            return _json_response({"state": True})
        if "open/rb/del" in call["url"]:
            assert call["data"] == {"password": "000000"}
            return _json_response({"state": True, "msg": "ok"})
        assert call["params"]["aid"] == 7
        return _json_response({"state": True, "count": 42, "data": []})

    client, _t, _c = _make_client(handler)
    assert client.mkdir(123, "新目录") == "777"
    assert client.delete_items([11, "22"]) == {"state": True}
    assert client.recycle_count() == 42
    assert client.recycle_clean() == {"state": True, "msg": "ok"}
    with pytest.raises(ValueError):
        client.delete_items([])


def test_get_userkey_cached_and_error():
    client, transport, _c = _make_client(_userkey_handler)
    assert client.get_userkey() == USERKEY
    assert client.get_userkey() == USERKEY
    assert len(transport.calls) == 1

    client2, _t2, _c2 = _make_client(
        lambda call: _json_response({"state": False, "errno": 99, "msg": "过期"})
    )
    with pytest.raises(P115Error) as excinfo:
        client2.get_userkey()
    assert excinfo.value.errno == 99


# -- 客户端：秒传 -----------------------------------------------------------------
def _init_handler(responses, captures=None):
    """responses 为 initupload 响应 payload 列表，逐次返回。"""
    queue = list(responses)

    def handler(call):
        if "upload_key" in call["url"]:
            return _userkey_handler(call)
        assert "initupload.php" in call["url"]
        if captures is not None:
            captures.append(call)
        return _encrypted_response(queue.pop(0))

    return handler


def test_rapid_init_status2_request_and_response():
    captures = []
    client, _t, _c = _make_client(
        _init_handler([{"state": True, "status": 2, "pickcode": "pc-hit"}], captures)
    )
    result = client.rapid_init("movie.mkv", 11, SHA1_HELLO.lower(), 123)
    assert result["status"] == 2
    assert result["pickcode"] == "pc-hit"
    assert result["bucket"] == "" and result["callback"] is None

    call = captures[0]
    assert call["headers"]["User-Agent"] == UA_115
    assert call["headers"]["Cookie"] == COOKIE
    # 请求体为裸密文字节（表单 data=base64 会被服务端判 402，NAS 实测）。
    assert isinstance(call["data"], bytes)
    assert call["headers"]["Content-Type"] == "application/x-www-form-urlencoded"
    query = parse_qs(urlsplit(call["url"]).query)
    assert "k_ec" in query and query["k_ec"][0]
    fields = _decrypt_form_data(call["data"])
    assert fields["fileid"] == SHA1_HELLO
    assert fields["target"] == "U_1_123"
    assert fields["sig"] == make_sig(10001, SHA1_HELLO, "U_1_123", USERKEY)
    assert fields["token"] == make_token(SHA1_HELLO, 11, "", "", 10001, int(fields["t"]))


def test_rapid_init_status1_and_status7_shapes():
    callback = {"callback": "cb-body", "callback_var": "var-body"}
    client, _t, _c = _make_client(
        _init_handler(
            [
                {"state": True, "status": 1, "data": {"bucket": "bkt", "object": "dir/obj", "callback": callback}},
                {"state": True, "status": 7, "sign_key": "SK7", "sign_check": "0-99"},
            ]
        )
    )
    first = client.rapid_init("a.mkv", 1, SHA1_HELLO, 0)
    assert (first["status"], first["bucket"], first["object"]) == (1, "bkt", "dir/obj")
    assert first["callback"] == callback
    second = client.rapid_init("a.mkv", 1, SHA1_HELLO, 0)
    assert (second["status"], second["sign_key"], second["sign_check"]) == (7, "SK7", "0-99")


def test_rapid_init_error_raises():
    client, _t, _c = _make_client(
        _init_handler([{"state": False, "status": 0, "errno": 99, "msg": "过期"}])
    )
    with pytest.raises(P115Error) as excinfo:
        client.rapid_init("a.mkv", 1, SHA1_HELLO, 0)
    assert excinfo.value.errno == 99


def test_upload_file_rapid_hit(tmp_path):
    path = _write_file(tmp_path, b"hello world")
    client, transport, _c = _make_client(
        _init_handler([{"state": True, "status": 2, "pickcode": "pc-hit"}])
    )
    result = client.upload_file(path, 123)
    assert result == {
        "mode": "rapid", "pickcode": "pc-hit",
        "sha1": SHA1_HELLO, "preid": SHA1_HELLO, "size": 11,
    }
    assert all("gettoken" not in call["url"] and "oss-cn" not in call["url"] for call in transport.calls)


def test_upload_file_challenge_then_rapid(tmp_path):
    content = bytes(range(256)) * 2
    path = _write_file(tmp_path, content)
    captures = []
    client, _t, _c = _make_client(
        _init_handler(
            [
                {"state": True, "status": 7, "sign_key": "SK7", "sign_check": "0-99"},
                {"state": True, "status": 2, "pickcode": "pc-after"},
            ],
            captures,
        )
    )
    result = client.upload_file(path, 0)
    assert result["mode"] == "rapid" and result["pickcode"] == "pc-after"
    assert len(captures) == 2
    second_fields = _decrypt_form_data(captures[1]["data"])
    assert second_fields["sign_key"] == "SK7"
    assert second_fields["sign_val"] == hashlib.sha1(content[:100]).hexdigest().upper()


def test_upload_file_challenge_exhausted(tmp_path):
    path = _write_file(tmp_path, b"z" * 500)
    challenge = {"state": True, "status": 7, "sign_key": "SK", "sign_check": "0-9"}
    client, _t, _c = _make_client(_init_handler([dict(challenge) for _ in range(3)]))
    with pytest.raises(P115Error):
        client.upload_file(path, 0)


def test_upload_file_rapid_only_need_upload(tmp_path):
    path = _write_file(tmp_path, b"hello world")
    init_payload = {
        "state": True, "status": 1,
        "data": {"bucket": "bkt", "object": "obj", "callback": {"callback": "c", "callback_var": "v"}},
    }
    client, transport, _c = _make_client(_init_handler([dict(init_payload)]))
    result = client.upload_file(path, 0, rapid_only=True)
    assert result["mode"] == "need_upload"
    assert result["init"]["bucket"] == "bkt"
    assert all("oss-cn" not in call["url"] and "gettoken" not in call["url"] for call in transport.calls)

    client2, _t2, _c2 = _make_client(_init_handler([dict(init_payload)]))
    assert client2.upload_file(path, 0, allow_rapid=False)["mode"] == "need_upload"


def test_upload_file_hashed_param(tmp_path):
    path = _write_file(tmp_path, b"actual content")
    captures = []
    client, _t, _c = _make_client(
        _init_handler([{"state": True, "status": 2, "pickcode": "pc"}], captures)
    )
    hashed = {"sha1": "F" * 40, "preid": "E" * 40, "size": 999}
    result = client.upload_file(path, 0, hashed=hashed)
    assert result["sha1"] == "F" * 40 and result["size"] == 999
    fields = _decrypt_form_data(captures[0]["data"])
    assert fields["fileid"] == "F" * 40 and fields["filesize"] == "999"


# -- 客户端：OSS ------------------------------------------------------------------
def _recompute_authorization(call, bucket, obj, secret, access_key_id):
    query = urlsplit(call["url"]).query
    query_part = "?" + query if query else ""
    headers = call["headers"]
    oss_headers = {
        key.lower(): value for key, value in headers.items() if key.lower().startswith("x-oss-")
    }
    canonical = "\n".join(f"{key}:{oss_headers[key]}" for key in sorted(oss_headers))
    string_to_sign = (
        f"{call['method']}\n\n{headers.get('Content-Type', '')}\n{headers['Date']}\n"
        f"{canonical}\n/{bucket}/{obj}{query_part}"
    )
    signature = base64.b64encode(
        hmac.new(secret.encode(), string_to_sign.encode(), hashlib.sha1).digest()
    ).decode()
    return f"OSS {access_key_id}:{signature}"


def _oss_handler(sts_payload, complete_body=b'{"state": true, "pickcode": "pc-oss"}', put_status=200):
    init_payload = {
        "state": True, "status": 1,
        "data": {
            "bucket": "bkt",
            "object": "dir/obj.bin",
            "callback": {"callback": "cb-body", "callback_var": "var-body"},
        },
    }

    def handler(call):
        url = call["url"]
        if "upload_key" in url:
            return _userkey_handler(call)
        if "initupload.php" in url:
            return _encrypted_response(init_payload)
        if "gettoken.php" in url:
            return _json_response(sts_payload)
        assert "bkt.oss-cn-shenzhen.aliyuncs.com" in url
        query = parse_qs(urlsplit(url).query, keep_blank_values=True)
        if "partNumber" in query:
            number = query["partNumber"][0]
            return put_status, {"ETag": f'"etag-{number}"'}, b""
        if "uploads" in query:
            body = b'<?xml version="1.0"?><InitiateMultipartUploadResult><UploadId>UP-1</UploadId></InitiateMultipartUploadResult>'
            return 200, {}, body
        if "uploadId" in query:
            return 200, {}, complete_body
        if call["method"] == "PUT" and not query:
            return put_status, {}, complete_body  # 简单 PUT（单片）
        raise AssertionError(f"unexpected OSS url: {url}")

    return handler


STS_NESTED = {
    "state": True,
    "data": {
        "AccessKeyId": "AKID", "AccessKeySecret": "SECRET",
        "SecurityToken": "TOKEN", "Expiration": "2099-01-01T00:00:00Z",
    },
}


def test_upload_file_oss_full_flow(tmp_path, monkeypatch):
    monkeypatch.setattr(p115_module, "_part_size_for", lambda size: 100)
    content = b"o" * 250
    path = _write_file(tmp_path, content)
    progress = []
    client, transport, _c = _make_client(_oss_handler(STS_NESTED))
    result = client.upload_file(path, 0, progress_cb=lambda d, t: progress.append((d, t)))
    assert result["mode"] == "uploaded" and result["pickcode"] == "pc-oss"
    assert progress == [(100, 250), (200, 250), (250, 250)]

    oss_calls = [call for call in transport.calls if "oss-cn" in call["url"]]
    assert len(oss_calls) == 5  # initiate + 3 PUT + complete
    initiate = oss_calls[0]
    assert initiate["url"].endswith("?uploads")  # 空值子资源只写 key（uploads= 会签名不匹配）
    puts = [call for call in oss_calls if call["method"] == "PUT"]
    assert [len(call["data"]) for call in puts] == [100, 100, 50]
    for call in oss_calls:
        assert call["headers"]["Authorization"].startswith("OSS AKID:")
        assert call["headers"]["Authorization"] == _recompute_authorization(
            call, "bkt", "dir/obj.bin", "SECRET", "AKID"
        )
        assert call["headers"]["x-oss-security-token"] == "TOKEN"
    complete = oss_calls[-1]
    assert complete["headers"]["Content-Type"] == "text/xml"
    assert complete["headers"]["x-oss-callback"] == base64.b64encode(b"cb-body").decode()
    assert complete["headers"]["x-oss-callback-var"] == base64.b64encode(b"var-body").decode()
    body = complete["data"].decode()
    assert '<PartNumber>1</PartNumber><ETag>"etag-1"</ETag>' in body
    assert '<PartNumber>3</PartNumber><ETag>"etag-3"</ETag>' in body
    assert body.startswith("<CompleteMultipartUpload>") and body.endswith("</CompleteMultipartUpload>")


def test_oss_sts_top_level_and_cached(tmp_path):
    sts_top = {
        "AccessKeyId": "AKID", "AccessKeySecret": "SECRET",
        "SecurityToken": "TOKEN", "Expiration": "2099-01-01T00:00:00Z",
    }
    path = _write_file(tmp_path, b"small")
    client, transport, _c = _make_client(_oss_handler(sts_top))
    init = {
        "bucket": "bkt", "object": "dir/obj.bin", "pickcode": "pc-init",
        "callback": {"callback": "cb-body", "callback_var": "var-body"},
    }
    assert client.oss_upload(path, init) == {"pickcode": "pc-oss"}
    assert client.oss_upload(path, init) == {"pickcode": "pc-oss"}
    gettoken_calls = [call for call in transport.calls if "gettoken" in call["url"]]
    assert len(gettoken_calls) == 1  # STS 缓存复用


def test_oss_errors_raise(tmp_path):
    path = _write_file(tmp_path, b"small")
    init = {"bucket": "bkt", "object": "dir/obj.bin", "pickcode": "", "callback": None}
    client, _t, _c = _make_client(_oss_handler(STS_NESTED, put_status=403))
    with pytest.raises(P115Error):
        client.oss_upload(path, init)

    client2, _t2, _c2 = _make_client(
        _oss_handler(STS_NESTED, complete_body=b"<Error><Code>Bad</Code></Error>")
    )
    with pytest.raises(P115Error):
        client2.oss_upload(path, init)


def test_oss_single_part_put_and_callback_failure(tmp_path):
    """单片走简单 PUT 带回调头；回调 state:false（校验失败）必须报错。"""
    path = _write_file(tmp_path, b"small-content")
    init = {
        "bucket": "bkt", "object": "dir/obj.bin", "pickcode": "pc-init",
        "callback": {"callback": "cb-body", "callback_var": "var-body"},
    }
    client, transport, _c = _make_client(_oss_handler(STS_NESTED))
    assert client.oss_upload(path, init) == {"pickcode": "pc-oss"}
    oss_calls = [call for call in transport.calls if "oss-cn" in call["url"]]
    assert len(oss_calls) == 1  # 只有一次简单 PUT，无分片初始化
    put = oss_calls[0]
    assert put["method"] == "PUT" and put["data"] == b"small-content"
    assert put["headers"]["x-oss-callback"] == base64.b64encode(b"cb-body").decode()

    failing = _oss_handler(
        STS_NESTED,
        complete_body=b'{"state": false, "message": "verify failed", "code": 10002}',
    )
    client2, _t2, _c2 = _make_client(failing)
    with pytest.raises(P115Error, match="回调校验失败"):
        client2.oss_upload(path, init)


def test_share_create_and_cancel():
    calls = []

    def handler(call):
        calls.append(call)
        if "share/send" in call["url"]:
            return _json_response({
                "state": True,
                "data": {"share_code": "swtest123", "receive_code": "ab12"},
            })
        if "share/updateshare" in call["url"]:
            return _json_response({"state": True})
        raise AssertionError(call["url"])

    client, _t, _c = _make_client(handler)
    created = client.share_create(["111", "222"])
    assert created == {"share_code": "swtest123", "receive_code": "ab12"}
    assert calls[0]["data"]["file_ids"] == "111,222"
    assert calls[0]["data"]["ignore_warn"] == 1
    assert client.share_cancel("swtest123") == {"ok": True}
    assert calls[1]["data"] == {"share_code": "swtest123", "action": "cancel"}

    def failing(call):
        return _json_response({"state": False, "errno": 0, "error": "服务器开小差了"})

    client2, _t2, _c2 = _make_client(failing)
    with pytest.raises(P115Error):
        client2.share_create("111")


def test_part_size_logic():
    assert p115_module._part_size_for(0) == 10 * 1024 * 1024
    assert p115_module._part_size_for(5 * 1024 * 1024) == 10 * 1024 * 1024
    huge = 200 * 1024 * 1024 * 1024  # 200GiB -> 片数需放大
    part = p115_module._part_size_for(huge)
    assert part % (100 * 1024) == 0
    assert -(-huge // part) <= 10000


# -- 客户端：限速与重试 -------------------------------------------------------------
def test_rate_limit_sleeps_between_requests():
    clock = FakeClock(start=1000.0)
    client, _t, _c = _make_client(
        lambda call: _json_response({"state": True, "errno": 0, "data": {"userid": "10001"}}),
        min_interval=0.3,
        clock=clock,
    )
    client.check_login()
    client.check_login()
    # check_login 走播放通道：间隔为 playback_min_interval（0.15），
    # 批处理通道间隔（min_interval=0.3）见 test_playback_priority。
    assert len(clock.sleeps) == 1
    assert clock.sleeps[0] == pytest.approx(0.15)


def test_retry_on_401_then_success():
    attempts = {"count": 0}

    def handler(call):
        attempts["count"] += 1
        if attempts["count"] == 1:
            return 401, {}, b"unauthorized"
        return _json_response({"state": True, "errno": 0, "data": {"userid": "10001"}})

    clock = FakeClock()
    client, _t, _c = _make_client(handler, clock=clock)
    assert client.check_login()["ok"] is True
    assert attempts["count"] == 2
    assert clock.sleeps == [1]


def test_retry_network_error_and_exhaustion():
    attempts = {"count": 0}

    def flaky(call):
        attempts["count"] += 1
        if attempts["count"] == 1:
            raise ConnectionError("boom")
        return _json_response({"state": True, "errno": 0, "data": {"userid": "10001"}})

    client, _t, _c = _make_client(flaky)
    assert client.check_login()["ok"] is True

    clock = FakeClock()
    client2, transport2, _c2 = _make_client(lambda call: (500, {}, b"err"), clock=clock)
    with pytest.raises(P115Error):
        client2.check_login()
    assert len(transport2.calls) == 4  # 首发 + 3 次重试
    assert clock.sleeps == [1, 2, 4]


# -- 二维码登录 ---------------------------------------------------------------------
def test_qr_flow_and_cookie_helpers():
    def handler(call):
        url = call["url"]
        if "qrcodeapi.115.com/api/1.0/web/1.0/token/" in url:
            return _json_response(
                {"state": True, "data": {"uid": "UID-9", "sign": "SIGN", "time": 1700000000, "qrcode": "https://115.com/scan"}}
            )
        if "get/status/" in url:
            assert call["params"] == {"uid": "UID-9", "time": 1700000000, "sign": "SIGN"}
            return _json_response({"state": True, "data": {"status": 2, "msg": "确认"}})
        assert "login/qrcode/" in url
        assert call["data"] == {"app": "wechatmini", "account": "UID-9"}
        return _json_response(
            {"state": True, "data": {"cookie": {"UID": "10001_X", "CID": "c1", "SEID": "s1", "KID": "k1"}}}
        )

    transport = MockTransport(handler)
    token = qr_token(transport=transport)
    assert token["uid"] == "UID-9" and token["qrcode"].startswith("https://")
    status = qr_status(token["uid"], token["time"], token["sign"], transport=transport)
    assert status == {"status": 2, "msg": "确认"}
    cookie = qr_login(token["uid"], transport=transport)
    assert cookie == "UID=10001_X; CID=c1; SEID=s1; KID=k1"
    assert parse_cookie(cookie) == {"UID": "10001_X", "CID": "c1", "SEID": "s1", "KID": "k1"}
    assert build_cookie(parse_cookie(cookie)) == cookie
    assert parse_cookie("UID=a=b; bad; CID=c") == {"UID": "a=b", "CID": "c"}


def test_qr_login_failure_raises():
    transport = MockTransport(
        lambda call: _json_response({"state": False, "errno": 99, "msg": "过期"})
    )
    with pytest.raises(P115Error) as excinfo:
        qr_login("UID-9", transport=transport)
    assert excinfo.value.errno == 99


def test_qr_token_retries_transport_failures(monkeypatch):
    attempts = {"n": 0}
    sleeps = []
    closes = {"n": 0}

    def handler(call):
        attempts["n"] += 1
        if attempts["n"] < 3:
            raise httpx.ConnectTimeout("handshake timed out")
        return _json_response(
            {"state": True, "data": {"uid": "UID-9", "sign": "SIGN", "time": 1700000000, "qrcode": "https://115.com/scan"}}
        )

    monkeypatch.setattr(
        p115_module, "close_shared_sync_client",
        lambda: closes.__setitem__("n", closes["n"] + 1),
    )
    transport = MockTransport(handler)
    token = qr_token(transport=transport, sleeper=sleeps.append)
    assert token["uid"] == "UID-9"
    assert len(transport.calls) == 3
    assert sleeps == [1, 2]
    assert closes["n"] == 2


def test_qr_business_error_not_retried():
    sleeps = []
    transport = MockTransport(
        lambda call: _json_response({"state": False, "errno": 99, "msg": "过期"})
    )
    with pytest.raises(P115Error) as excinfo:
        qr_token(transport=transport, sleeper=sleeps.append)
    assert excinfo.value.errno == 99
    assert len(transport.calls) == 1
    assert sleeps == []


def test_qr_http_error_not_retried():
    sleeps = []
    transport = MockTransport(lambda call: (503, {}, b"busy"))
    with pytest.raises(P115Error) as excinfo:
        qr_token(transport=transport, sleeper=sleeps.append)
    assert excinfo.value.http_status == 503
    assert excinfo.value.transient is True
    assert len(transport.calls) == 1
    assert sleeps == []


def test_qr_transport_failure_exhausted_is_transient():
    sleeps = []

    def handler(call):
        raise httpx.ConnectError("handshake timed out")

    transport = MockTransport(handler)
    with pytest.raises(P115Error) as excinfo:
        qr_token(transport=transport, sleeper=sleeps.append)
    assert excinfo.value.transient is True
    assert "handshake" not in str(excinfo.value)
    assert len(transport.calls) == 3
    assert sleeps == [1, 2]


# -- 每日签到（枫叶） ---------------------------------------------------------

def _sign_handler(*, is_sign_today=0, continuous_day=3, points_num=1,
                  balance=42, sign_status=200, sign_payload=None,
                  balance_payload=None):
    def handler(call):
        if "points_sign" in call["url"]:
            if sign_payload is not None:
                return _json_response(sign_payload, status=sign_status)
            if call["method"] == "GET":
                return _json_response({
                    "state": True, "code": 0,
                    "data": {"is_sign_today": is_sign_today,
                             "continuous_day": continuous_day,
                             "sign_rules": {}},
                })
            return _json_response({
                "state": True, "code": 0,
                "data": {"continuous_day": continuous_day,
                         "points_num": points_num},
            })
        if "user/balance" in call["url"]:
            if balance_payload is not None:
                return _json_response(balance_payload)
            return _json_response({"state": True, "data": {"balance": balance}})
        raise AssertionError(f"unexpected url {call['url']}")

    return handler


def test_checkin_posts_token_and_returns_points():
    import hashlib

    client, transport, _clock = _make_client(_sign_handler())
    result = client.checkin()
    assert result["status"] == "ok"
    assert result["points_num"] == 1
    assert result["continuous_day"] == 3
    assert result["balance"] == 42
    posts = [c for c in transport.calls if c["method"] == "POST"]
    assert len(posts) == 1
    # FakeClock 起点 1000.0，UID=10001
    expected = hashlib.sha1(b"10001-Points_Sign@#115-1000").hexdigest()
    assert posts[0]["data"]["token"] == expected
    assert posts[0]["data"]["token_time"] == 1000
    assert posts[0]["headers"]["Referer"] == "https://115.com/"


def test_checkin_already_signed_skips_post():
    client, transport, _clock = _make_client(
        _sign_handler(is_sign_today=1, continuous_day=5, balance=10))
    result = client.checkin()
    assert result["status"] == "already"
    assert result["continuous_day"] == 5
    assert result["balance"] == 10
    assert [c for c in transport.calls if c["method"] == "POST"] == []


def test_checkin_login_expired_needs_login():
    client, transport, _clock = _make_client(_sign_handler(
        sign_payload={"state": False, "errno": 99, "msg": "请重新登录"}))
    result = client.checkin()
    assert result["status"] == "needs_login"
    assert [c for c in transport.calls if c["method"] == "POST"] == []


def test_checkin_http_405_needs_login():
    client, _transport, _clock = _make_client(_sign_handler(
        sign_status=405, sign_payload={"state": False}))
    result = client.checkin()
    assert result["status"] == "needs_login"


def test_checkin_balance_failure_keeps_ok():
    client, _transport, _clock = _make_client(_sign_handler(
        balance_payload={"state": False, "msg": "error"}))
    result = client.checkin()
    assert result["status"] == "ok"
    assert result["balance"] is None


def test_checkin_without_cookie_needs_login():
    client = P115Client("", transport=MockTransport(_sign_handler()))
    result = client.checkin()
    assert result["status"] == "needs_login"


def test_async_adapter_checkin_maps_engine_fields():
    import asyncio

    from app.tesee.clients.p115 import P115Client as AsyncP115Client

    class _Settings:
        def get_secret(self, key):
            return COOKIE if key == "p115_cookie" else ""

        def get(self, key, default=""):
            return default

    async def _run():
        client = AsyncP115Client(_Settings(), transport=MockTransport(_sign_handler()))
        result = await client.checkin()
        assert result["ok"] is True
        assert result["status"] == "ok"
        assert result["points"] == 1
        assert result["total"] == 42
        assert result["continuous_day"] == 3

        class _NoCookie(_Settings):
            def get_secret(self, key):
                return ""

        result2 = await AsyncP115Client(_NoCookie()).checkin()
        assert result2["ok"] is False
        assert result2["status"] == "needs_login"

    asyncio.run(_run())
