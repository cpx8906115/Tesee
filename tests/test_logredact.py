"""日志脱敏（app.logredact）与 DB 补索引（app.db）的测试。

全部离线：构造 LogRecord 过滤器断言，SQLite 用内存库查 sqlite_master。
测试中出现的密钥均为假值。
"""

from __future__ import annotations

import logging
import sys

import pytest

from app.db import Database
from app.logredact import RedactFilter, install_log_redaction, redact_text

TMDB_KEY = "test-tmdb-key-000"
# 合成形态：保留 Telegram token 的数字:AAE 前缀形态以验证打码正则，非真实凭据
TG_TOKEN = "123456789:AAEtest-token-000000000000000000"
BEARER = "eyJhbGciOiJIUzI1NiJ9.fake-payload.fake-signature"
EMBY_KEY = "test-emby-key-000"
COOKIE_VALUE = "UID=12345; CID=fakecid; SEID=fake-seid-secret; KID=fake-kid-secret"


def _record(msg, args=(), exc_info=None):
    record = logging.LogRecord(
        name="test", level=logging.INFO, pathname=__file__, lineno=1,
        msg=msg, args=args, exc_info=exc_info)
    return record


def _filtered_text(record):
    assert RedactFilter().filter(record) is True
    return record.getMessage()


# ---------------------------------------------------------------------------
# redact_text：各类密钥形态
# ---------------------------------------------------------------------------

def test_redact_tmdb_api_key_url_keeps_structure():
    out = redact_text(
        f"GET https://api.themoviedb.org/3/search/tv?api_key={TMDB_KEY}"
        "&query=示例动画&language=zh-CN 200")
    assert TMDB_KEY not in out
    assert "api_key=***" in out
    assert "query=示例动画" in out and "language=zh-CN" in out
    assert out.startswith("GET https://api.themoviedb.org/3/search/tv?")


def test_redact_tg_bot_token_url():
    out = redact_text(f"POST https://api.telegram.org/bot{TG_TOKEN}/sendMessage 失败")
    assert TG_TOKEN not in out
    assert "AAEtest" not in out
    assert "/bot***/sendMessage" in out


def test_redact_bare_tg_token():
    out = redact_text(f"TG 请求失败 token={TG_TOKEN}")
    assert TG_TOKEN not in out


def test_redact_bearer_header():
    out = redact_text(f"headers={{'Authorization': 'Bearer {BEARER}', 'Accept': 'application/json'}}")
    assert BEARER not in out
    assert "Bearer ***" in out
    assert "'Accept': 'application/json'" in out


def test_redact_cookie_header():
    out = redact_text(f"Cookie: {COOKIE_VALUE}")
    assert "fake-seid-secret" not in out
    assert "fake-kid-secret" not in out
    assert "fakecid" not in out
    assert out.startswith("Cookie: ***")


def test_redact_emby_api_key_param_and_header():
    out = redact_text(f"GET /emby/Items/42?api_key={EMBY_KEY}&Fields=Path,MediaSources")
    assert EMBY_KEY not in out
    assert "api_key=***" in out and "Fields=Path,MediaSources" in out
    out2 = redact_text(f"X-Emby-Token: {EMBY_KEY}")
    assert EMBY_KEY not in out2
    assert "X-Emby-Token: ***" in out2


def test_redact_query_secret_variants():
    url = ("https://example.com/cb?token=tok-secret&access_token=at-secret"
           "&refresh_token=rt-secret&password=pw-secret&secret=s-secret"
           "&auth=auth-secret&key=key-secret&page=2")
    out = redact_text(url)
    for secret in ("tok-secret", "at-secret", "rt-secret", "pw-secret",
                   "s-secret", "auth-secret", "key-secret"):
        assert secret not in out, secret
    assert "page=2" in out
    assert out.count("***") >= 7


def test_redact_url_userinfo_password():
    out = redact_text("connect https://alice:test-password-000@example.com:9090/path ok")
    assert "test-password-000" not in out
    assert "https://alice:***@example.com:9090/path" in out


def test_redact_json_and_dict_forms():
    out = redact_text('{"password": "test-password-000", "user": "alice"}')
    assert "test-password-000" not in out
    assert '"password": "***"' in out and '"user": "alice"' in out
    out2 = redact_text("{'access_token': 'at-secret-2', 'ok': True}")
    assert "at-secret-2" not in out2
    assert "'access_token': '***'" in out2


def test_redact_keeps_plain_text_and_key_names():
    plain = "归档完成：示例动画 S01E107 -> Season 1，共 3 个文件"
    assert redact_text(plain) == plain
    # 只含键名、无值的日志保持可读（裸 key= 短标识符豁免）
    assert redact_text("settings.set 失败 key=tmdb_api_key") == "settings.set 失败 key=tmdb_api_key"
    # 长裸 key 值仍打码
    assert redact_text("key=test-google-key-0000000000") == "key=***"


def test_redact_is_idempotent():
    text = f"GET /emby/Items?api_key={EMBY_KEY} Authorization: Bearer {BEARER}"
    once = redact_text(text)
    assert redact_text(once) == once


# ---------------------------------------------------------------------------
# RedactFilter：LogRecord 的 msg/args 与异常堆栈
# ---------------------------------------------------------------------------

def test_filter_redacts_msg_and_args():
    record = _record(
        "TMDB 请求 %s 失败，headers=%s",
        (f"https://api.themoviedb.org/3/movie/1?api_key={TMDB_KEY}",
         {"Authorization": f"Bearer {BEARER}", "Cookie": COOKIE_VALUE}))
    out = _filtered_text(record)
    for secret in (TMDB_KEY, BEARER, "fake-seid-secret", "fake-kid-secret"):
        assert secret not in out, secret
    assert "api_key=***" in out
    assert "Bearer ***" in out
    assert "TMDB 请求" in out and "失败" in out
    assert record.args == ()


def test_filter_redacts_tg_and_emby_in_args():
    record = _record("TG 发送失败：%s；Emby 刷新：%s",
                     (f"https://api.telegram.org/bot{TG_TOKEN}/sendMessage",
                      f"http://127.0.0.1:8096/emby/Library/Refresh?api_key={EMBY_KEY}"))
    out = _filtered_text(record)
    assert TG_TOKEN not in out and EMBY_KEY not in out
    assert "/bot***/sendMessage" in out
    assert "api_key=***" in out


def test_filter_redacts_exception_traceback():
    try:
        raise RuntimeError(
            f"httpx 请求失败 https://api.telegram.org/bot{TG_TOKEN}/sendMessage "
            f"?api_key={TMDB_KEY}")
    except RuntimeError:
        record = _record("发送失败", exc_info=sys.exc_info())
    RedactFilter().filter(record)
    assert record.exc_text is not None
    assert TG_TOKEN not in record.exc_text
    assert TMDB_KEY not in record.exc_text
    assert "RuntimeError" in record.exc_text
    assert "/bot***/sendMessage" in record.exc_text


def test_filter_formatted_output_has_no_secret():
    handler_text = []

    class _Capture(logging.Handler):
        def emit(self, record):
            handler_text.append(self.format(record))

    logger = logging.getLogger("test.logredact.capture")
    logger.handlers = []
    logger.setLevel(logging.DEBUG)
    logger.propagate = False
    handler = _Capture()
    handler.setFormatter(logging.Formatter("%(levelname)s %(message)s"))
    handler.addFilter(RedactFilter())
    logger.addHandler(handler)
    try:
        logger.warning("请求 %s 头 %s",
                       f"https://x.example/api?api_key={TMDB_KEY}",
                       f"Cookie: {COOKIE_VALUE}")
    finally:
        logger.removeHandler(handler)
    assert handler_text, "应有日志输出"
    joined = "\n".join(handler_text)
    assert TMDB_KEY not in joined and "fake-seid-secret" not in joined
    assert "api_key=***" in joined


# ---------------------------------------------------------------------------
# install_log_redaction：幂等
# ---------------------------------------------------------------------------

def test_install_log_redaction_idempotent():
    root = logging.getLogger()
    httpx_logger = logging.getLogger("httpx")
    root_handler = logging.StreamHandler()
    httpx_handler = logging.StreamHandler()
    root.addHandler(root_handler)
    httpx_logger.addHandler(httpx_handler)
    try:
        first = install_log_redaction()
        assert first >= 2
        assert sum(isinstance(f, RedactFilter) for f in root_handler.filters) == 1
        assert sum(isinstance(f, RedactFilter) for f in httpx_handler.filters) == 1
        second = install_log_redaction()
        assert second == 0
        assert sum(isinstance(f, RedactFilter) for f in root_handler.filters) == 1
        assert sum(isinstance(f, RedactFilter) for f in httpx_handler.filters) == 1
    finally:
        root.removeHandler(root_handler)
        httpx_logger.removeHandler(httpx_handler)


# ---------------------------------------------------------------------------
# DB 索引存在（sqlite_master）
# ---------------------------------------------------------------------------

EXPECTED_INDEXES = {
    "idx_history_task_created": ("history", ("task_id", "created")),
    "idx_history_status_created": ("history", ("status", "created")),
    "idx_redia_play_item_created": ("redia_play_records", ("item_id", "created")),
    "idx_redia_play_created_result": ("redia_play_records", ("created", "result")),
    "idx_redia_url_cache_expires": ("redia_url_cache", ("expires_at",)),
    "idx_tesee_unlock_status_ts": ("tesee_unlock_log", ("status", "ts")),
    "idx_tesee_unlock_slug_status": ("tesee_unlock_log", ("slug", "status", "sub_id")),
    "idx_tesee_transfers_status_ts": ("tesee_transfers", ("status", "ts")),
    "idx_tesee_transfers_retry": ("tesee_transfers", ("status", "next_retry_at")),
    "idx_tesee_transfers_unlock": ("tesee_transfers", ("unlock_id",)),
    "idx_tesee_transfers_share": ("tesee_transfers", ("share_url", "pan", "status")),
    "idx_tesee_candidates_status": ("tesee_candidates", ("status",)),
    "idx_tesee_subs_state": ("tesee_subs", ("state",)),
    "idx_tesee_subs_tmdb": ("tesee_subs", ("tmdb_id", "media_type")),
    "idx_tesee_checkin_site_ok": ("tesee_checkin_log", ("site", "ok")),
    "idx_tesee_app_logs_level_ts": ("tesee_app_logs", ("level", "ts")),
    "idx_sync_runs_task_status": ("sync_runs", ("task_id", "status")),
    "idx_rapid_runs_task_status": ("rapid_runs", ("task_id", "status")),
    "idx_rapid_history_task_status": ("rapid_history", ("task_id", "status")),
    "idx_rapid_history_status_created": ("rapid_history", ("status", "created_at")),
    "idx_rapid_states_status": ("rapid_states", ("status",)),
    "idx_mp_discover_expires": ("mp_discover_cache", ("expires_at",)),
    "idx_mp_discover_source_board": ("mp_discover_cache", ("source", "media_type", "board")),
    "idx_mp_subtitle_missing_series": ("mp_subtitle_missing", ("series_title", "season", "episode")),
    "idx_mp_download_status_created": ("mp_download_archive_log", ("status", "created")),
    # 复核前已存在、本次保留的索引
    "idx_history_created": ("history", ("created",)),
    "idx_redia_play_created": ("redia_play_records", ("created",)),
    "idx_tesee_unlock_ts": ("tesee_unlock_log", ("ts",)),
    "idx_tesee_transfers_ts": ("tesee_transfers", ("ts",)),
}


def _index_columns(db: Database, index_name: str) -> tuple[str, tuple[str, ...]] | None:
    row = db.query_one(
        "SELECT tbl_name FROM sqlite_master WHERE type='index' AND name=?",
        (index_name,))
    if row is None:
        return None
    cols = db.query_all(f"PRAGMA index_info({index_name})")
    return row["tbl_name"], tuple(str(c["name"]) for c in cols)


def test_db_indexes_exist():
    db = Database(":memory:")
    try:
        for name, (table, columns) in EXPECTED_INDEXES.items():
            found = _index_columns(db, name)
            assert found is not None, f"索引 {name} 不存在"
            assert found == (table, columns), f"索引 {name} 定义不符：{found}"
    finally:
        db.close()


def test_db_init_idempotent_with_indexes(tmp_path):
    path = tmp_path / "idx.db"
    db = Database(path)
    db.init()  # 重复 init 不应报错（IF NOT EXISTS 幂等迁移）
    assert _index_columns(db, "idx_history_task_created") is not None
    db.close()
    # 已有库重新打开同样补齐/保持索引
    db2 = Database(path)
    try:
        assert _index_columns(db2, "idx_mp_discover_expires") is not None
    finally:
        db2.close()


def test_db_index_used_for_history_task_query():
    db = Database(":memory:")
    try:
        db.add_history(task_id=1, file_name="a.mkv", status="success")
        rows = db.query_all(
            "EXPLAIN QUERY PLAN SELECT * FROM history "
            "WHERE task_id=? AND created>=? ORDER BY created",
            (1, "2000-01-01"))
        plan = " ".join(str(r.get("detail") or "") for r in rows)
        assert "idx_history_task_created" in plan, plan
    finally:
        db.close()


# ---------------------------------------------------------------------------
# 错误页模板存在且含关键入口
# ---------------------------------------------------------------------------

def test_error_template_contents():
    from pathlib import Path

    path = Path(__file__).resolve().parents[1] / "app" / "templates" / "error.html"
    html = path.read_text(encoding="utf-8")
    assert "status_code" in html
    assert 'href="/"' in html  # 回到仪表盘
    assert 'href="/login"' in html  # 前往登录
    assert "回到仪表盘" in html and "前往登录" in html
    assert "app.css" in html  # 与全站一致的深色风格
    assert "viewport-fit=cover" in html  # 移动端适配
    assert "Tesee" in html
