"""115 秒传/清理引擎测试：app.rapid + app.db 秒传/清理 CRUD。

全部离线：tmp_path 建源文件树，115 客户端用假对象注入（client_factory），
哈希用本地 hashlib 假实现 monkeypatch 引擎包装函数；真实 p115hash/p115code
用例在 A 模块就位前自动 skip（importorskip），集成后自动跑。
"""
from __future__ import annotations

import hashlib
from datetime import datetime, timedelta, timezone
from pathlib import Path

import pytest

def count_rapid_history(db, task_id=None):
    """测试本地计数（生产侧同名函数已随死代码清理删除）。"""
    if task_id is None:
        row = db.query_one("SELECT COUNT(*) AS c FROM rapid_history")
    else:
        row = db.query_one(
            "SELECT COUNT(*) AS c FROM rapid_history WHERE task_id=?",
            (int(task_id),))
    return int((row or {}).get("c") or 0)

from app import rapid
from app.db import (
    Database,
    add_rapid_history,
    create_clean_task,
    create_rapid_task,
    get_clean_task,
    get_rapid_stats,
    get_rapid_state,
    get_rapid_task,
    list_rapid_history,
    list_rapid_runs,
    update_clean_task,
    update_rapid_task,
)
from app.rapid import (
    due_clean_tasks,
    due_rapid_tasks,
    export_codes,
    import_codes,
    is_clean_due,
    is_rapid_due,
    make_client,
    run_clean_task,
    run_due,
    run_rapid_task,
)


# ---------------------------------------------------------------------------
# 假哈希 / 假设置 / 假 115 客户端
# ---------------------------------------------------------------------------
def fake_hash_file(path, progress_cb=None):
    data = Path(path).read_bytes()
    return {
        "sha1": hashlib.sha1(data).hexdigest().upper(),
        "preid": hashlib.sha1(data[:131072]).hexdigest().upper(),
        "size": len(data),
    }


def fake_sha1_range(path, start, end_inclusive):
    data = Path(path).read_bytes()
    return hashlib.sha1(data[start:end_inclusive + 1]).hexdigest().upper()


def sha1_of(data: bytes) -> str:
    return hashlib.sha1(data).hexdigest().upper()


@pytest.fixture(autouse=True)
def _fake_hash(monkeypatch):
    monkeypatch.setattr(rapid, "_hash_file", fake_hash_file)
    monkeypatch.setattr(rapid, "_sha1_range", fake_sha1_range)


class FakeSettings:
    def __init__(self, cookie="fake-cookie"):
        self._cookie = cookie

    def get_secret(self, key, default=""):
        return self._cookie if key == "p115_cookie" else default


class FakeP115Client:
    """按契约实现的假 115 客户端：目录树 + 按 sha1 编程命中/挑战/失败。"""

    def __init__(self):
        self.nodes: dict[str, dict] = {}
        self.children: dict[str, list[str]] = {}
        self._counter = 0
        self.login_ok = True
        self.hit_sha1s: set[str] = set()
        self.challenge_sha1s: set[str] = set()
        self.challenge_expected: dict[str, str] = {}
        self.fail_sha1s: set[str] = set()
        self.forbid_upload = False
        self.recycle_n = 0
        self.recheck_add_file: set[str] = set()  # list_dir 复查时往该目录塞文件
        # 调用记录
        self.mkdir_calls: list[tuple[str, str]] = []
        self.upload_calls: list[dict] = []
        self.rapid_init_calls: list[dict] = []
        self.delete_calls: list[list[str]] = []
        self.recycle_clean_calls = 0
        self.add_dir_node("0", "", "0")

    # -- 建树辅助（测试 setup 用，非契约方法） --
    def _next_fid(self, prefix="f"):
        self._counter += 1
        return f"{prefix}{self._counter}"

    def add_dir_node(self, fid, name, pid):
        self.nodes[fid] = {"fid": fid, "name": name, "is_dir": True,
                           "size": 0, "pid": pid, "pickcode": "", "sha1": ""}
        self.children.setdefault(fid, [])
        if pid != fid:
            self.children.setdefault(pid, []).append(fid)
        return fid

    def add_dir(self, pid, name, fid=None):
        return self.add_dir_node(fid or self._next_fid("dir"), name, pid)

    def add_file(self, pid, name, size, sha1="", pickcode="pc-x"):
        fid = self._next_fid("file")
        self.nodes[fid] = {"fid": fid, "name": name, "is_dir": False,
                           "size": size, "pid": pid, "pickcode": pickcode,
                           "sha1": sha1}
        self.children.setdefault(pid, []).append(fid)
        return fid

    def dir_cid(self, pid, name):
        for fid in self.children.get(pid, []):
            node = self.nodes[fid]
            if node["is_dir"] and node["name"] == name:
                return fid
        return None

    def file_names(self, pid):
        return [self.nodes[f]["name"] for f in self.children.get(pid, [])
                if not self.nodes[f]["is_dir"]]

    # -- 契约方法 --
    def check_login(self):
        return {"ok": self.login_ok, "userid": "42" if self.login_ok else "",
                "errno": None if self.login_ok else 990001,
                "msg": "" if self.login_ok else "cookie expired"}

    def list_dir(self, cid, offset=0, limit=1000):
        cid = str(cid)
        if cid in self.recheck_add_file:
            self.recheck_add_file.discard(cid)
            self.add_file(cid, "并发写入.txt", 3)
        fids = self.children.get(cid, [])
        items = [dict(self.nodes[f]) for f in fids[offset:offset + limit]]
        return {"count": len(fids), "items": items}

    def list_all(self, cid):
        return [dict(self.nodes[f]) for f in self.children.get(str(cid), [])]

    def mkdir(self, pid, name):
        self.mkdir_calls.append((str(pid), name))
        existing = self.dir_cid(str(pid), name)
        if existing:
            return existing
        return self.add_dir(str(pid), name)

    def delete_items(self, fids):
        self.delete_calls.append(list(fids))
        for fid in fids:
            node = self.nodes.pop(str(fid), None)
            if node is not None:
                siblings = self.children.get(node["pid"], [])
                if str(fid) in siblings:
                    siblings.remove(str(fid))
            self.children.pop(str(fid), None)
        return {"ok": True}

    def recycle_count(self):
        return self.recycle_n

    def recycle_clean(self):
        self.recycle_clean_calls += 1
        self.recycle_n = 0
        return {"ok": True}

    def rapid_init(self, filename, size, sha1, pid, sign_key="", sign_val=""):
        self.rapid_init_calls.append(
            {"filename": filename, "size": size, "sha1": sha1, "pid": str(pid),
             "sign_key": sign_key, "sign_val": sign_val}
        )
        base = {"pickcode": "", "bucket": "", "object": "", "callback": None,
                "sign_key": "", "sign_check": "", "raw": {}}
        if sha1 in self.challenge_sha1s and not sign_val:
            return {**base, "status": 7, "sign_key": "key1", "sign_check": "0-3"}
        if sha1 in self.challenge_sha1s and sign_val:
            if sign_val != self.challenge_expected.get(sha1):
                return {**base, "status": 7, "sign_key": "key1", "sign_check": "0-3"}
        if sha1 in self.hit_sha1s:
            return {**base, "status": 2, "pickcode": f"pc-{sha1[:6]}"}
        return {**base, "status": 1}

    def upload_file(self, path, pid, progress_cb=None, allow_rapid=True,
                    hashed=None, rapid_only=False):
        if self.forbid_upload:
            raise AssertionError("dry-run 不应调用 upload_file")
        hashed = hashed or fake_hash_file(path)
        sha1 = hashed["sha1"]
        self.upload_calls.append(
            {"path": str(path), "pid": str(pid), "rapid_only": rapid_only, "sha1": sha1}
        )
        if sha1 in self.fail_sha1s:
            raise RuntimeError("boom upload")
        name = Path(path).name
        size = hashed["size"]
        if sha1 in self.hit_sha1s:
            self.add_file(str(pid), name, size, sha1, f"pc-{sha1[:6]}")
            return {"mode": "rapid", "pickcode": f"pc-{sha1[:6]}",
                    "sha1": sha1, "preid": hashed["preid"], "size": size}
        if rapid_only:
            return {"mode": "need_upload", "pickcode": "",
                    "sha1": sha1, "preid": hashed["preid"], "size": size}
        self.add_file(str(pid), name, size, sha1, f"pc-up-{sha1[:6]}")
        return {"mode": "uploaded", "pickcode": f"pc-up-{sha1[:6]}",
                "sha1": sha1, "preid": hashed["preid"], "size": size}


# ---------------------------------------------------------------------------
# 构造辅助
# ---------------------------------------------------------------------------
def _make_db(tmp_path) -> Database:
    return Database(tmp_path / "test.db")


def _put(path: Path, data: bytes) -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(data)
    return path


def _make_rapid_task(db, source: Path, client: FakeP115Client, **overrides) -> dict:
    client.add_dir("0", "目标", fid="100")
    data = {
        "name": "秒传任务",
        "source_dir": str(source),
        "target_cid": "100",
        "target_path": "/目标",
        "enabled": 1,
        "dry_run": 0,
        "delete_source": 0,
        "upload_fallback": 1,
        "interval_minutes": 60,
    }
    data.update(overrides)
    return get_rapid_task(db, create_rapid_task(db, data))


def _factory(client):
    return lambda settings: client


def _history_by_rel(db, task_id):
    rows = list_rapid_history(db, limit=1000, task_id=task_id)
    return {r["rel_path"]: r for r in rows}


# ---------------------------------------------------------------------------
# 秒传：命中 / 未命中 / 已存在
# ---------------------------------------------------------------------------
def test_rapid_hit_history_state_and_incremental_skip(tmp_path):
    db = _make_db(tmp_path)
    source = tmp_path / "src"
    data = b"movie-content"
    _put(source / "a.mkv", data)
    client = FakeP115Client()
    client.hit_sha1s.add(sha1_of(data))
    task = _make_rapid_task(db, source, client)

    run = run_rapid_task(db, FakeSettings(), task["id"], client_factory=_factory(client))
    assert run["status"] == "completed", run
    assert run["total"] == 1 and run["rapid_ok"] == 1 and run["failed"] == 0
    history = _history_by_rel(db, task["id"])
    assert history["a.mkv"]["status"] == "rapid_ok"
    assert history["a.mkv"]["pickcode"] == f"pc-{sha1_of(data)[:6]}"
    assert history["a.mkv"]["sha1"] == sha1_of(data)
    assert history["a.mkv"]["target_path"] == "/目标/a.mkv"
    state = get_rapid_state(db, task["id"], "a.mkv")
    assert state["status"] == "rapid_ok" and state["sha1"] == sha1_of(data)
    assert client.file_names("100") == ["a.mkv"]

    run2 = run_rapid_task(db, FakeSettings(), task["id"], client_factory=_factory(client))
    assert run2["status"] == "completed"
    assert run2["skipped"] == 1 and run2["rapid_ok"] == 0  # 增量跳过计入 skipped
    assert "增量跳过 1" in run2["message"]
    assert count_rapid_history(db, task_id=task["id"]) == 1  # 不重复写 history
    assert len(client.upload_calls) == 1  # 不重复上传


def test_miss_upload_fallback_uploaded(tmp_path):
    db = _make_db(tmp_path)
    source = tmp_path / "src"
    _put(source / "b.mkv", b"not-on-115")
    client = FakeP115Client()
    task = _make_rapid_task(db, source, client, upload_fallback=1)

    run = run_rapid_task(db, FakeSettings(), task["id"], client_factory=_factory(client))
    assert run["status"] == "completed"
    assert run["uploaded"] == 1 and run["rapid_ok"] == 0
    assert _history_by_rel(db, task["id"])["b.mkv"]["status"] == "uploaded"
    assert client.upload_calls[0]["rapid_only"] is False


def test_miss_no_fallback_need_upload_and_retry(tmp_path):
    db = _make_db(tmp_path)
    source = tmp_path / "src"
    _put(source / "c.mkv", b"miss-content")
    client = FakeP115Client()
    task = _make_rapid_task(db, source, client, upload_fallback=0)

    run = run_rapid_task(db, FakeSettings(), task["id"], client_factory=_factory(client))
    assert run["need_upload"] == 1
    assert _history_by_rel(db, task["id"])["c.mkv"]["status"] == "need_upload"
    assert client.upload_calls[0]["rapid_only"] is True
    assert get_rapid_state(db, task["id"], "c.mkv")["status"] == "need_upload"

    run2 = run_rapid_task(db, FakeSettings(), task["id"], client_factory=_factory(client))
    assert run2["need_upload"] == 1  # need_upload 不增量跳过，下次重试
    assert len(client.upload_calls) == 2


def test_existing_same_size_skipped_diff_size_uploads(tmp_path):
    db = _make_db(tmp_path)
    source = tmp_path / "src"
    _put(source / "same.mkv", b"12345")
    _put(source / "diff.mkv", b"1234567")
    client = FakeP115Client()
    client.hit_sha1s.add(sha1_of(b"1234567"))
    task = _make_rapid_task(db, source, client)
    client.add_file("100", "same.mkv", 5, sha1_of(b"12345"), "pc-exist")
    client.add_file("100", "diff.mkv", 3)  # 同名不同大小

    run = run_rapid_task(db, FakeSettings(), task["id"], client_factory=_factory(client))
    assert run["status"] == "completed"
    assert run["skipped"] == 1 and run["rapid_ok"] == 1
    history = _history_by_rel(db, task["id"])
    assert history["same.mkv"]["status"] == "skipped_exists"
    assert history["same.mkv"]["pickcode"] == "pc-exist"
    assert history["diff.mkv"]["status"] == "rapid_ok"
    assert [c["path"] for c in client.upload_calls] == [str(source / "diff.mkv")]


# ---------------------------------------------------------------------------
# 秒传：dry-run
# ---------------------------------------------------------------------------
def test_dry_run_statuses_and_no_upload_no_mkdir(tmp_path):
    db = _make_db(tmp_path)
    source = tmp_path / "src"
    _put(source / "hit.mkv", b"hit-data")
    _put(source / "miss.mkv", b"miss-data")
    _put(source / "exist.mkv", b"exist!")
    _put(source / "sub" / "hit2.mkv", b"hit2-data")
    client = FakeP115Client()
    client.hit_sha1s.update({sha1_of(b"hit-data"), sha1_of(b"hit2-data")})
    client.forbid_upload = True  # 上传路径被调用即断言失败
    task = _make_rapid_task(db, source, client, dry_run=1)
    client.add_file("100", "exist.mkv", 6)

    run = run_rapid_task(db, FakeSettings(), task["id"], client_factory=_factory(client))
    assert run["status"] == "completed", run
    assert run["total"] == 4
    assert run["rapid_ok"] == 2 and run["need_upload"] == 1 and run["skipped"] == 1
    history = _history_by_rel(db, task["id"])
    assert history["hit.mkv"]["status"] == "dry_hit"
    assert history["miss.mkv"]["status"] == "dry_miss"
    assert history["exist.mkv"]["status"] == "dry_exists"
    assert history["sub/hit2.mkv"]["status"] == "dry_hit"
    assert client.upload_calls == []
    assert client.mkdir_calls == []  # dry-run 不建远端目录
    assert (source / "hit.mkv").exists()  # dry-run 不删源


def test_dry_run_challenge_sign_val(tmp_path):
    db = _make_db(tmp_path)
    source = tmp_path / "src"
    path = _put(source / "chal.mkv", b"challenge-data")
    client = FakeP115Client()
    sha1 = sha1_of(b"challenge-data")
    client.hit_sha1s.add(sha1)
    client.challenge_sha1s.add(sha1)
    client.challenge_expected[sha1] = fake_sha1_range(path, 0, 3)
    task = _make_rapid_task(db, source, client, dry_run=1)

    run = run_rapid_task(db, FakeSettings(), task["id"], client_factory=_factory(client))
    assert run["status"] == "completed"
    assert _history_by_rel(db, task["id"])["chal.mkv"]["status"] == "dry_hit"
    assert len(client.rapid_init_calls) == 2
    assert client.rapid_init_calls[1]["sign_key"] == "key1"
    assert client.rapid_init_calls[1]["sign_val"] == fake_sha1_range(path, 0, 3)


# ---------------------------------------------------------------------------
# 秒传：子目录 / 删源 / 异常
# ---------------------------------------------------------------------------
def test_subdir_mkdir_and_upload_to_subcid(tmp_path):
    db = _make_db(tmp_path)
    source = tmp_path / "src"
    _put(source / "sub" / "deep" / "b.mkv", b"deep-data")
    _put(source / "sub" / "c.mkv", b"c-data")
    client = FakeP115Client()
    client.hit_sha1s.update({sha1_of(b"deep-data"), sha1_of(b"c-data")})
    task = _make_rapid_task(db, source, client)

    run = run_rapid_task(db, FakeSettings(), task["id"], client_factory=_factory(client))
    assert run["status"] == "completed" and run["rapid_ok"] == 2
    sub_cid = client.dir_cid("100", "sub")
    deep_cid = client.dir_cid(sub_cid, "deep")
    assert sub_cid and deep_cid
    # sub 只建一次（缓存复用），deep 建一次
    assert client.mkdir_calls == [("100", "sub"), (sub_cid, "deep")]
    by_name = {Path(c["path"]).name: c for c in client.upload_calls}
    assert by_name["b.mkv"]["pid"] == deep_cid
    assert by_name["c.mkv"]["pid"] == sub_cid
    history = _history_by_rel(db, task["id"])
    assert history["sub/deep/b.mkv"]["target_path"] == "/目标/sub/deep/b.mkv"


def test_delete_source_on_success_and_exists_not_on_failed(tmp_path):
    db = _make_db(tmp_path)
    source = tmp_path / "src"
    _put(source / "hit.mkv", b"hit-del")
    _put(source / "exist.mkv", b"exist-del")
    _put(source / "fail.mkv", b"fail-del")
    client = FakeP115Client()
    client.hit_sha1s.add(sha1_of(b"hit-del"))
    client.fail_sha1s.add(sha1_of(b"fail-del"))
    task = _make_rapid_task(db, source, client, delete_source=1)
    client.add_file("100", "exist.mkv", len(b"exist-del"))

    run = run_rapid_task(db, FakeSettings(), task["id"], client_factory=_factory(client))
    assert run["status"] == "completed"
    assert not (source / "hit.mkv").exists()      # rapid_ok 删源
    assert not (source / "exist.mkv").exists()    # skipped_exists 也删源
    assert (source / "fail.mkv").exists()         # failed 不删


def test_login_expired_run_failed_no_history(tmp_path):
    db = _make_db(tmp_path)
    source = tmp_path / "src"
    _put(source / "a.mkv", b"data")
    client = FakeP115Client()
    client.login_ok = False
    task = _make_rapid_task(db, source, client)

    run = run_rapid_task(db, FakeSettings(), task["id"], client_factory=_factory(client))
    assert run["status"] == "failed"
    assert "登录过期" in run["message"]
    assert count_rapid_history(db, task_id=task["id"]) == 0
    assert client.upload_calls == []


def test_single_file_exception_does_not_abort_run(tmp_path):
    db = _make_db(tmp_path)
    source = tmp_path / "src"
    _put(source / "bad.mkv", b"bad-data")
    _put(source / "good.mkv", b"good-data")
    client = FakeP115Client()
    client.hit_sha1s.add(sha1_of(b"good-data"))
    client.fail_sha1s.add(sha1_of(b"bad-data"))
    task = _make_rapid_task(db, source, client)

    run = run_rapid_task(db, FakeSettings(), task["id"], client_factory=_factory(client))
    assert run["status"] == "completed"  # 有 failed 也不算 run failed
    assert run["failed"] == 1 and run["rapid_ok"] == 1
    history = _history_by_rel(db, task["id"])
    assert history["bad.mkv"]["status"] == "failed"
    assert "boom upload" in history["bad.mkv"]["error"]
    assert history["good.mkv"]["status"] == "rapid_ok"


def test_empty_file_failed_and_hidden_skipped(tmp_path):
    db = _make_db(tmp_path)
    source = tmp_path / "src"
    _put(source / "empty.mkv", b"")
    _put(source / "ok.mkv", b"ok-data")
    _put(source / ".hidden.mkv", b"hidden")
    _put(source / ".hdir" / "x.mkv", b"hidden2")
    client = FakeP115Client()
    client.hit_sha1s.add(sha1_of(b"ok-data"))
    task = _make_rapid_task(db, source, client)

    run = run_rapid_task(db, FakeSettings(), task["id"], client_factory=_factory(client))
    assert run["total"] == 2  # 隐藏文件/目录不计
    assert run["failed"] == 1 and run["rapid_ok"] == 1
    history = _history_by_rel(db, task["id"])
    assert history["empty.mkv"]["status"] == "failed"
    assert history["empty.mkv"]["error"] == "空文件"
    assert ".hidden.mkv" not in history


def test_make_client_without_cookie_raises():
    with pytest.raises(rapid.P115Error, match="未登录"):
        make_client(FakeSettings(cookie=None))
    with pytest.raises(rapid.P115Error, match="未登录"):
        make_client(FakeSettings(cookie=""))


def test_run_rapid_task_missing_task_raises(tmp_path):
    db = _make_db(tmp_path)
    with pytest.raises(ValueError):
        run_rapid_task(db, FakeSettings(), 9999, client_factory=_factory(FakeP115Client()))


# ---------------------------------------------------------------------------
# 秒传码导入 / 导出
# ---------------------------------------------------------------------------
def _fake_parse_codes(text):
    codes, errors = [], []
    for line in text.splitlines():
        line = line.strip()
        if not line:
            continue
        parts = line.split("|")
        if len(parts) != 4:
            errors.append(f"坏行：{line}")
            continue
        name, size, sha1, preid = parts
        codes.append({"name": name, "size": int(size), "sha1": sha1, "preid": preid})
    return codes, errors


def _fake_make_code(name, size, sha1, preid):
    return f"{name}|{size}|{sha1}|{preid}"


def test_import_codes_hit_miss_challenge_bad_line(tmp_path, monkeypatch):
    monkeypatch.setattr(rapid, "_parse_codes", _fake_parse_codes)
    db = _make_db(tmp_path)
    client = FakeP115Client()
    hit_sha1, miss_sha1, chal_sha1 = "A" * 40, "B" * 40, "C" * 40
    client.hit_sha1s.add(hit_sha1)
    client.challenge_sha1s.add(chal_sha1)
    text = "\n".join([
        f"hit.mkv|100|{hit_sha1}|{'1' * 40}",
        f"miss.mkv|200|{miss_sha1}|{'2' * 40}",
        f"chal.mkv|300|{chal_sha1}|{'3' * 40}",
        "这不是秒传码",
    ])

    result = import_codes(db, FakeSettings(), text, "100", "/目标",
                          client_factory=_factory(client))
    by_name = {r["name"]: r for r in result["results"]}
    assert by_name["hit.mkv"]["status"] == "rapid_ok"
    assert by_name["hit.mkv"]["pickcode"] == f"pc-{hit_sha1[:6]}"
    assert by_name["miss.mkv"]["status"] == "need_upload"
    assert by_name["chal.mkv"]["status"] == "need_upload"
    assert "二次验证" in by_name["chal.mkv"]["error"]
    assert len(result["errors"]) == 1 and "坏行" in result["errors"][0]

    rows = list_rapid_history(db, limit=10)
    assert len(rows) == 3
    assert all(r["task_id"] is None and r["run_id"] is None for r in rows)
    hit_row = next(r for r in rows if r["file_name"] == "hit.mkv")
    assert hit_row["target_path"] == "/目标/hit.mkv"


def test_import_codes_login_expired(tmp_path, monkeypatch):
    monkeypatch.setattr(rapid, "_parse_codes", _fake_parse_codes)
    db = _make_db(tmp_path)
    client = FakeP115Client()
    client.login_ok = False
    result = import_codes(db, FakeSettings(), f"a.mkv|1|{'A' * 40}|{'1' * 40}",
                          "100", "/目标", client_factory=_factory(client))
    assert result["results"] == []
    assert any("登录过期" in e for e in result["errors"])
    assert count_rapid_history(db) == 0


def test_export_codes_dedupe_and_filter(tmp_path, monkeypatch):
    monkeypatch.setattr(rapid, "_make_code", _fake_make_code)
    db = _make_db(tmp_path)
    sha1 = "D" * 40
    add_rapid_history(db, file_name="old.mkv", rel_path="old.mkv", size=10,
                      sha1=sha1, preid="1" * 40, status="rapid_ok")
    add_rapid_history(db, file_name="new.mkv", rel_path="new.mkv", size=10,
                      sha1=sha1, preid="1" * 40, status="uploaded")
    add_rapid_history(db, file_name="fail.mkv", rel_path="fail.mkv", size=10,
                      sha1="E" * 40, preid="2" * 40, status="failed")
    add_rapid_history(db, file_name="nopre.mkv", rel_path="nopre.mkv", size=10,
                      sha1="F" * 40, preid="", status="rapid_ok")

    text = export_codes(db)
    lines = [line for line in text.splitlines() if line]
    assert lines == [f"new.mkv|10|{sha1}|{'1' * 40}"]  # 按 sha1 去重取最新


def test_export_parse_roundtrip_real_p115code(tmp_path):
    p115code = pytest.importorskip("app.p115code")
    db = _make_db(tmp_path)
    add_rapid_history(db, file_name="电影.mkv", rel_path="电影.mkv", size=12345,
                      sha1="A" * 40, preid="B" * 40, status="rapid_ok")
    add_rapid_history(db, file_name="剧集.mkv", rel_path="剧集.mkv", size=678,
                      sha1="C" * 40, preid="D" * 40, status="skipped_exists")
    text = export_codes(db)
    codes, errors = p115code.parse_codes(text)
    assert errors == []
    assert {c["sha1"] for c in codes} == {"A" * 40, "C" * 40}
    assert {c["name"] for c in codes} == {"电影.mkv", "剧集.mkv"}


def test_real_p115hash_matches_hashlib(tmp_path):
    p115hash = pytest.importorskip("app.p115hash")
    path = _put(tmp_path / "f.bin", b"real-hash-data" * 100)
    result = p115hash.hash_file(path)
    assert result["sha1"] == sha1_of(b"real-hash-data" * 100)
    assert result["size"] == len(b"real-hash-data" * 100)
    assert result["preid"]


# ---------------------------------------------------------------------------
# 清理任务
# ---------------------------------------------------------------------------
def _make_clean_task(db, client: FakeP115Client, **overrides) -> dict:
    client.add_dir("0", "根", fid="200")
    data = {
        "name": "清理任务",
        "root_cid": "200",
        "root_path": "/根",
        "clean_recycle": 1,
        "clean_empty_dirs": 1,
        "enabled": 1,
        "daily_time": "04:00",
        "max_delete": 200,
    }
    data.update(overrides)
    return get_clean_task(db, create_clean_task(db, data))


def _build_clean_tree(client: FakeP115Client):
    """root/empty1、root/parent/child（全空）、root/full/file、root/mixed/file+emptySub。"""
    empty1 = client.add_dir("200", "empty1")
    parent = client.add_dir("200", "parent")
    child = client.add_dir(parent, "child")
    full = client.add_dir("200", "full")
    client.add_file(full, "movie.mkv", 10)
    mixed = client.add_dir("200", "mixed")
    client.add_file(mixed, "note.txt", 3)
    mixed_sub = client.add_dir(mixed, "emptySub")
    return {"empty1": empty1, "parent": parent, "child": child,
            "full": full, "mixed": mixed, "mixed_sub": mixed_sub}


def test_clean_deletes_empty_bottom_up_and_recycle(tmp_path):
    db = _make_db(tmp_path)
    client = FakeP115Client()
    task = _make_clean_task(db, client)
    ids = _build_clean_tree(client)
    client.recycle_n = 5

    run = run_clean_task(db, FakeSettings(), task["id"], client_factory=_factory(client))
    assert run["status"] == "completed", run
    assert run["dry_run"] == 0
    assert run["recycle_count"] == 5 and run["recycle_cleaned"] == 5
    assert client.recycle_clean_calls == 1
    # empty1、child、parent（子空后父空）、emptySub 共 4 个
    assert run["empty_dirs_found"] == 4
    assert run["empty_dirs_deleted"] == 4
    deleted_order = [call[0] for call in client.delete_calls]
    assert deleted_order.index(ids["child"]) < deleted_order.index(ids["parent"])
    assert "200" not in deleted_order  # root 本身绝不删
    assert ids["full"] in client.nodes and ids["mixed"] in client.nodes  # 非空保留
    assert ids["empty1"] not in client.nodes
    assert get_clean_task(db, task["id"])["last_run_date"]  # 完成更新日期


def test_clean_max_delete_cap(tmp_path):
    db = _make_db(tmp_path)
    client = FakeP115Client()
    task = _make_clean_task(db, client, max_delete=1)
    for i in range(3):
        client.add_dir("200", f"empty{i}")

    run = run_clean_task(db, FakeSettings(), task["id"], client_factory=_factory(client))
    assert run["empty_dirs_found"] == 3
    assert run["empty_dirs_deleted"] == 1
    assert len(client.delete_calls) == 1
    assert "上限" in run["message"]


def test_clean_recheck_prevents_delete(tmp_path):
    db = _make_db(tmp_path)
    client = FakeP115Client()
    task = _make_clean_task(db, client)
    target = client.add_dir("200", "willfill")
    client.recheck_add_file.add(target)  # 复查时目录已非空

    run = run_clean_task(db, FakeSettings(), task["id"], client_factory=_factory(client))
    assert run["empty_dirs_found"] == 1
    assert run["empty_dirs_deleted"] == 0
    assert client.delete_calls == []
    assert target in client.nodes
    assert "复查" in run["message"]


def test_clean_dry_run_no_delete_no_recycle_clean(tmp_path):
    db = _make_db(tmp_path)
    client = FakeP115Client()
    task = _make_clean_task(db, client)
    client.add_dir("200", "empty1")
    client.recycle_n = 7

    run = run_clean_task(db, FakeSettings(), task["id"], dry_run=True,
                         client_factory=_factory(client))
    assert run["status"] == "completed"
    assert run["dry_run"] == 1
    assert run["recycle_count"] == 7 and run["recycle_cleaned"] == 0
    assert run["empty_dirs_found"] == 1 and run["empty_dirs_deleted"] == 0
    assert client.delete_calls == [] and client.recycle_clean_calls == 0


def test_clean_disabled_forces_dry_run(tmp_path):
    db = _make_db(tmp_path)
    client = FakeP115Client()
    task = _make_clean_task(db, client, enabled=0)
    client.add_dir("200", "empty1")

    run = run_clean_task(db, FakeSettings(), task["id"], dry_run=False,
                         client_factory=_factory(client))
    assert run["dry_run"] == 1  # enabled=0 只允许预演
    assert run["empty_dirs_deleted"] == 0
    assert client.delete_calls == []


def test_clean_login_expired_failed(tmp_path):
    db = _make_db(tmp_path)
    client = FakeP115Client()
    task = _make_clean_task(db, client)
    client.login_ok = False

    run = run_clean_task(db, FakeSettings(), task["id"], client_factory=_factory(client))
    assert run["status"] == "failed"
    assert "登录过期" in run["message"]
    assert client.delete_calls == []


def test_clean_root_itself_empty_not_deleted(tmp_path):
    db = _make_db(tmp_path)
    client = FakeP115Client()
    task = _make_clean_task(db, client)  # root 下什么都没有

    run = run_clean_task(db, FakeSettings(), task["id"], client_factory=_factory(client))
    assert run["status"] == "completed"
    assert run["empty_dirs_found"] == 0
    assert client.delete_calls == []
    assert "200" in client.nodes


# ---------------------------------------------------------------------------
# 到期判定与 run_due
# ---------------------------------------------------------------------------
def test_is_rapid_due_boundaries(tmp_path):
    db = _make_db(tmp_path)
    now = datetime(2026, 12, 8, 12, 0, tzinfo=timezone.utc)
    base = {"enabled": 1, "interval_minutes": 60, "last_run_at": None}
    assert is_rapid_due(base, now) is True                       # 从未运行
    assert is_rapid_due({**base, "enabled": 0}, now) is False
    assert is_rapid_due({**base, "interval_minutes": 0}, now) is False
    assert is_rapid_due(
        {**base, "last_run_at": (now - timedelta(minutes=59)).isoformat()}, now
    ) is False
    assert is_rapid_due(
        {**base, "last_run_at": (now - timedelta(minutes=60)).isoformat()}, now
    ) is True  # 恰好到达间隔

    task = _make_rapid_task(db, tmp_path / "src", FakeP115Client())
    update_rapid_task(db, task["id"], last_run_at=(now - timedelta(minutes=61)).isoformat())
    assert [t["id"] for t in due_rapid_tasks(db, now)] == [task["id"]]


def test_is_clean_due_boundaries(tmp_path):
    db = _make_db(tmp_path)
    base = {"enabled": 1, "daily_time": "04:00", "last_run_date": None}
    before = datetime(2026, 12, 8, 3, 59)   # 本地 naive
    at = datetime(2026, 12, 8, 4, 0)
    after = datetime(2026, 12, 8, 23, 30)
    assert is_clean_due(base, before) is False
    assert is_clean_due(base, at) is True    # 恰好到达 daily_time
    assert is_clean_due(base, after) is True
    assert is_clean_due({**base, "enabled": 0}, after) is False
    assert is_clean_due({**base, "last_run_date": "2026-12-08"}, after) is False
    assert is_clean_due({**base, "last_run_date": "2026-12-07"}, after) is True

    task = _make_clean_task(db, FakeP115Client())
    assert [t["id"] for t in due_clean_tasks(db, after)] == [task["id"]]
    update_clean_task(db, task["id"], last_run_date="2026-12-08")
    assert due_clean_tasks(db, after) == []


def test_run_due_runs_rapid_and_clean(tmp_path):
    db = _make_db(tmp_path)
    source = tmp_path / "src"
    _put(source / "a.mkv", b"due-data")
    client = FakeP115Client()
    client.hit_sha1s.add(sha1_of(b"due-data"))
    rapid_task = _make_rapid_task(db, source, client)
    clean_task = _make_clean_task(db, client, daily_time="00:00")
    client.add_dir("200", "empty1")
    now = datetime.now().astimezone()

    summary = run_due(db, FakeSettings(), client_factory=_factory(client), now=now)
    assert summary["rapid_ran"] == 1 and summary["clean_ran"] == 1
    assert summary["rapid"][0]["status"] == "completed"
    assert summary["rapid"][0]["rapid_ok"] == 1
    assert summary["clean"][0]["status"] == "completed"
    assert summary["clean"][0]["empty_dirs_deleted"] == 1

    summary2 = run_due(db, FakeSettings(), client_factory=_factory(client), now=now)
    assert summary2["ran"] == 0  # 间隔未到且清理今日已跑


# ---------------------------------------------------------------------------
# DB 层：CRUD / 分页 / 统计
# ---------------------------------------------------------------------------
def test_db_rapid_crud_defaults_and_pagination(tmp_path):
    db = _make_db(tmp_path)
    task_id = create_rapid_task(db, name="默认任务")
    task = get_rapid_task(db, task_id)
    assert task["enabled"] == 1 and task["dry_run"] == 1
    assert task["delete_source"] == 0 and task["upload_fallback"] == 1
    assert task["interval_minutes"] == 60

    for i in range(5):
        add_rapid_history(db, task_id=task_id, file_name=f"f{i}.mkv",
                          rel_path=f"f{i}.mkv", size=1, status="rapid_ok")
    assert count_rapid_history(db, task_id=task_id) == 5
    page1 = list_rapid_history(db, limit=2, offset=0, task_id=task_id)
    page2 = list_rapid_history(db, limit=2, offset=2, task_id=task_id)
    assert [r["file_name"] for r in page1] == ["f4.mkv", "f3.mkv"]
    assert [r["file_name"] for r in page2] == ["f2.mkv", "f1.mkv"]
    assert len(list_rapid_runs(db, task_id)) == 0


def test_db_rapid_stats(tmp_path):
    db = _make_db(tmp_path)
    task_id = create_rapid_task(db, name="统计任务")
    add_rapid_history(db, task_id=task_id, file_name="a.mkv", status="rapid_ok")
    add_rapid_history(db, task_id=task_id, file_name="b.mkv", status="uploaded")
    add_rapid_history(db, task_id=task_id, file_name="c.mkv", status="need_upload")
    from app.db import upsert_rapid_state
    upsert_rapid_state(db, task_id, "c.mkv", size=1, mtime_ns=1, status="need_upload")

    stats = get_rapid_stats(db)
    assert stats["rapid_ok_total"] == 1
    assert stats["uploaded_total"] == 1
    assert stats["success_total"] == 2
    assert stats["today_rapid_ok"] == 1
    assert stats["need_upload_total"] == 1
    assert stats["pending_upload"] == 1


def test_db_clean_crud_defaults(tmp_path):
    db = _make_db(tmp_path)
    task_id = create_clean_task(db, name="默认清理")
    task = get_clean_task(db, task_id)
    assert task["enabled"] == 0 and task["daily_time"] == "04:00"
    assert task["max_delete"] == 200
    assert task["clean_recycle"] == 1 and task["clean_empty_dirs"] == 1
