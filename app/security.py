"""安全基线：安全响应头、登录限流、服务端会话。

- 安全响应头（纯 ASGI，不缓冲响应体）：nosniff / Referrer-Policy /
  X-Frame-Options / CSP。仅挂在主应用（管理页）；播放反代（8131）
  是独立 Starlette 应用，不挂此中间件，Emby 客户端与内嵌播放不受影响。
  CSP 的 script-src 含 'unsafe-inline'：现有模板有内联脚本
  （base/login/setup 的 js 标记脚本、settings 与若干表单页的内联
  脚本、error/mp_settings 的 onclick），且 base.html 由前端组维护、
  本轮不改，故以 unsafe-inline 兼容；其余指令保持收紧
  （object-src 'none'、base-uri 'self'、frame-ancestors 'self'）。
- 登录限流：同 IP 连续失败 5 次锁定 10 分钟。状态落 ``login_attempts``
  表（每 IP 一行）+ 内存缓存（同进程写后即更新，缓存 30 秒内直接用）；
  成功清零；锁定到期后计数清零重新累计。锁定事件写审计日志
  （settings_audit，key=login_lockout），不记密码。
- 会话落库：``sessions`` 表（id/用户名/创建时间/IP/UA 摘要/last_seen）。
  cookie 仍为 itsdangerous 签名，载荷含 u（用户名）与 sid（会话 id）；
  校验中间件查库（30 秒缓存，踢下线同进程即时失效缓存）。改密码后
  删除其他会话；无 sid 的旧 cookie 视为未登录（升级后需重新登录一次，
  保证改密码能真正踢掉所有旧会话）。
"""

from __future__ import annotations

import logging
import secrets
import threading
import time
from datetime import datetime, timezone
from typing import Any

from itsdangerous import BadSignature, SignatureExpired, URLSafeTimedSerializer

logger = logging.getLogger("mymedia.security")

SESSION_SALT = "mymedia-session"
COOKIE_MAX_AGE = 7 * 24 * 3600

MAX_LOGIN_FAILURES = 5
LOGIN_LOCK_SECONDS = 600
_THROTTLE_CACHE_TTL = 30.0
_SESSION_CACHE_TTL = 30.0
_SESSION_TOUCH_INTERVAL = 60.0

CSP_HEADER = (
    "default-src 'self'; "
    "img-src 'self' data: https:; "
    "style-src 'self' 'unsafe-inline'; "
    "script-src 'self' 'unsafe-inline'; "
    "connect-src 'self'; "
    "font-src 'self' data:; "
    "object-src 'none'; "
    "base-uri 'self'; "
    "frame-ancestors 'self'"
)

SECURITY_HEADERS: tuple[tuple[bytes, bytes], ...] = (
    (b"x-content-type-options", b"nosniff"),
    (b"referrer-policy", b"same-origin"),
    (b"x-frame-options", b"SAMEORIGIN"),
    (b"content-security-policy", CSP_HEADER.encode("ascii")),
)

_SCHEMA = """
CREATE TABLE IF NOT EXISTS login_attempts (
    ip TEXT PRIMARY KEY,
    fail_count INTEGER NOT NULL DEFAULT 0,
    locked_until REAL NOT NULL DEFAULT 0,
    last_attempt_at TEXT,
    updated_at TEXT
);
CREATE TABLE IF NOT EXISTS sessions (
    id TEXT PRIMARY KEY,
    username TEXT,
    created_at TEXT,
    ip TEXT,
    ua TEXT,
    last_seen TEXT
);
CREATE INDEX IF NOT EXISTS idx_sessions_username ON sessions(username);
"""


def ensure_security_tables(db: Any) -> None:
    """幂等建表（login_attempts / sessions）。"""
    try:
        db.executescript(_SCHEMA)
    except Exception:
        logger.exception("安全相关表建表失败")


def _utc_now_iso() -> str:
    return datetime.now(timezone.utc).isoformat(timespec="seconds")


# ---------------------------------------------------------------------------
# 安全响应头
# ---------------------------------------------------------------------------

class SecurityHeadersMiddleware:
    """统一安全响应头（纯 ASGI）：已有同名头不覆盖。"""

    def __init__(self, app: Any) -> None:
        self.app = app

    async def __call__(self, scope: dict, receive: Any, send: Any) -> None:
        if scope.get("type") != "http":
            await self.app(scope, receive, send)
            return

        async def send_with_headers(message: dict) -> None:
            if message.get("type") == "http.response.start":
                headers = message.setdefault("headers", [])
                names = {k.lower() for k, _v in headers}
                for name, value in SECURITY_HEADERS:
                    if name not in names:
                        headers.append((name, value))
            await send(message)

        await self.app(scope, receive, send_with_headers)


# ---------------------------------------------------------------------------
# 客户端 IP / UA
# ---------------------------------------------------------------------------

def _peer_is_trusted_proxy(host: str) -> bool:
    """直连对端是否为可信转发者（本机或内网代理）。

    只有对端是回环/内网地址时才相信其注入的 CF-Connecting-IP /
    X-Forwarded-For；公网直连时这些头可被任意伪造（登录限流按 IP
    计数，伪造即绕过锁定），必须忽略。
    """
    import ipaddress

    try:
        addr = ipaddress.ip_address(host)
    except ValueError:
        return False
    if addr.is_loopback:
        return True
    # 只认 RFC1918 内网段（含 Docker 网桥 172.17/16）；不用 is_private，
    # 它会把 TEST-NET 等文档保留段也算作私有。
    trusted_nets = (
        ipaddress.ip_network("10.0.0.0/8"),
        ipaddress.ip_network("172.16.0.0/12"),
        ipaddress.ip_network("192.168.0.0/16"),
        ipaddress.ip_network("fc00::/7"),
    )
    return any(addr in net for net in trusted_nets)


def client_ip(request: Any) -> str:
    """取客户端 IP。

    对端为可信转发者（本机 cloudflared / 内网反代）时：
    CF-Connecting-IP > X-Forwarded-For 首跳 > 直连地址。
    公网直连时忽略一切转发头，只用直连地址，防伪造绕过登录限流。
    """
    client = getattr(request, "client", None)
    host = str(getattr(client, "host", "") or "") if client is not None else ""
    if _peer_is_trusted_proxy(host):
        headers = getattr(request, "headers", {}) or {}
        try:
            cf_ip = str(headers.get("cf-connecting-ip") or "").strip()
        except Exception:
            cf_ip = ""
        if cf_ip:
            return cf_ip[:64]
        try:
            forwarded = str(headers.get("x-forwarded-for") or "").strip()
        except Exception:
            forwarded = ""
        if forwarded:
            return forwarded.split(",", 1)[0].strip()[:64]
    return host[:64] or "unknown"


def ua_summary(request: Any) -> str:
    """UA 摘要：截断到 200 字符（会话列表展示与审计用）。"""
    try:
        ua = str((getattr(request, "headers", {}) or {}).get("user-agent") or "")
    except Exception:
        ua = ""
    return ua.strip()[:200]


# ---------------------------------------------------------------------------
# 会话 cookie（itsdangerous 签名，载荷 {u, sid}）
# ---------------------------------------------------------------------------

def _serializer(secret: str) -> URLSafeTimedSerializer:
    return URLSafeTimedSerializer(secret, salt=SESSION_SALT)


def make_session_cookie(secret: str, username: str, session_id: str = "") -> str:
    payload: dict[str, str] = {"u": username}
    if session_id:
        payload["sid"] = str(session_id)
    return _serializer(secret).dumps(payload)


def parse_session_payload(secret: str, value: str | None) -> dict[str, str] | None:
    """解析会话 cookie → {u, sid}；签名/过期/格式异常返回 None。"""
    if not value:
        return None
    try:
        data = _serializer(secret).loads(value, max_age=COOKIE_MAX_AGE)
    except (SignatureExpired, BadSignature):
        return None
    except Exception:
        return None
    if not isinstance(data, dict):
        return None
    user = data.get("u")
    if not isinstance(user, str) or not user:
        return None
    sid = data.get("sid")
    return {"u": user, "sid": sid if isinstance(sid, str) else ""}


# ---------------------------------------------------------------------------
# 登录限流
# ---------------------------------------------------------------------------

class LoginThrottle:
    """同 IP 登录失败限流：连续失败 5 次锁定 10 分钟，成功清零。

    DB 为准（重启后锁定仍在），内存缓存 30 秒；本进程所有写都同步
    更新缓存，故缓存与 DB 恒一致。时钟可注入（测试）。
    """

    def __init__(self, db: Any, *, clock=time.time,
                 max_failures: int = MAX_LOGIN_FAILURES,
                 lock_seconds: float = LOGIN_LOCK_SECONDS) -> None:
        self.db = db
        self._clock = clock
        self.max_failures = int(max_failures)
        self.lock_seconds = float(lock_seconds)
        self._lock = threading.RLock()
        # ip -> (fail_count, locked_until, cached_at)
        self._cache: dict[str, tuple[int, float, float]] = {}

    # -- 内部 ----------------------------------------------------------
    def _load_locked(self, ip: str) -> tuple[int, float]:
        now = self._clock()
        cached = self._cache.get(ip)
        if cached is not None and now - cached[2] < _THROTTLE_CACHE_TTL:
            return cached[0], cached[1]
        count, locked_until = 0, 0.0
        try:
            row = self.db.query_one(
                "SELECT fail_count, locked_until FROM login_attempts WHERE ip=?",
                (ip,))
            if row is not None:
                count = int(row.get("fail_count") or 0)
                locked_until = float(row.get("locked_until") or 0)
        except Exception:
            logger.exception("登录限流状态读取失败")
        self._cache[ip] = (count, locked_until, now)
        return count, locked_until

    def _store_locked(self, ip: str, count: int, locked_until: float) -> None:
        now = self._clock()
        self._cache[ip] = (int(count), float(locked_until), now)
        try:
            self.db.execute(
                "INSERT INTO login_attempts "
                "(ip, fail_count, locked_until, last_attempt_at, updated_at) "
                "VALUES (?, ?, ?, ?, ?) "
                "ON CONFLICT(ip) DO UPDATE SET fail_count=excluded.fail_count, "
                "locked_until=excluded.locked_until, "
                "last_attempt_at=excluded.last_attempt_at, "
                "updated_at=excluded.updated_at",
                (ip, int(count), float(locked_until), _utc_now_iso(), _utc_now_iso()))
        except Exception:
            logger.exception("登录限流状态落库失败")

    def _audit_lockout(self, ip: str) -> None:
        """锁定事件写审计日志（不记密码）。"""
        try:
            from .db import add_settings_audit

            add_settings_audit(
                self.db, "login_lockout", f"login:{ip}", False, "",
                f"连续失败 {self.max_failures} 次，锁定 {int(self.lock_seconds // 60)} 分钟")
        except Exception:
            logger.exception("登录锁定审计写入失败")

    # -- 对外 ----------------------------------------------------------
    def check(self, ip: str) -> tuple[bool, int]:
        """返回 (是否锁定, 剩余锁定秒数)。锁定到期自动清零计数。"""
        ip = str(ip or "unknown")
        with self._lock:
            count, locked_until = self._load_locked(ip)
            now = self._clock()
            if locked_until > now:
                return True, int(locked_until - now + 0.999)
            if locked_until and locked_until <= now:
                # 锁定到期：清零，重新累计
                self._store_locked(ip, 0, 0.0)
            return False, 0

    def record_failure(self, ip: str) -> dict[str, Any]:
        """记一次失败。返回 {locked, remaining, retry_after, fail_count}。"""
        ip = str(ip or "unknown")
        with self._lock:
            locked, retry_after = self.check(ip)
            if locked:
                return {"locked": True, "remaining": 0,
                        "retry_after": retry_after,
                        "fail_count": self.max_failures}
            count, _locked_until = self._load_locked(ip)
            count += 1
            if count >= self.max_failures:
                locked_until = self._clock() + self.lock_seconds
                self._store_locked(ip, count, locked_until)
                self._audit_lockout(ip)
                logger.warning("登录限流：IP %s 连续失败 %s 次，已锁定 %s 秒",
                               ip, count, int(self.lock_seconds))
                return {"locked": True, "remaining": 0,
                        "retry_after": int(self.lock_seconds),
                        "fail_count": count}
            self._store_locked(ip, count, 0.0)
            return {"locked": False,
                    "remaining": max(0, self.max_failures - count),
                    "retry_after": 0, "fail_count": count}

    def record_success(self, ip: str) -> None:
        """登录成功：清零失败计数与锁定。"""
        ip = str(ip or "unknown")
        with self._lock:
            self._store_locked(ip, 0, 0.0)


# ---------------------------------------------------------------------------
# 服务端会话
# ---------------------------------------------------------------------------

class SessionStore:
    """sessions 表的访问层 + 30 秒校验缓存。

    缓存条目：sid -> (username|None, last_seen_epoch, cached_at)。
    删除会话（登出/踢下线/改密码）同进程即时清缓存，故校验缓存
    不会让已踢会话继续可用。last_seen 每 60 秒最多落库一次。
    """

    def __init__(self, db: Any, *, clock=time.time) -> None:
        self.db = db
        self._clock = clock
        self._lock = threading.Lock()
        self._cache: dict[str, tuple[str | None, float, float]] = {}

    def create(self, username: str, ip: str = "", ua: str = "") -> str:
        """新建会话行，返回 session id。"""
        sid = secrets.token_urlsafe(24)
        now_iso = _utc_now_iso()
        try:
            self.db.execute(
                "INSERT INTO sessions (id, username, created_at, ip, ua, last_seen) "
                "VALUES (?, ?, ?, ?, ?, ?)",
                (sid, str(username or ""), now_iso, str(ip or "")[:64],
                 str(ua or "")[:200], now_iso))
        except Exception:
            logger.exception("会话创建失败")
        with self._lock:
            self._cache[sid] = (str(username or ""), self._clock(), self._clock())
        return sid

    def validate(self, sid: str) -> str | None:
        """校验会话：有效返回用户名，否则 None（顺带节流更新 last_seen）。"""
        sid = str(sid or "")
        if not sid:
            return None
        now = self._clock()
        with self._lock:
            cached = self._cache.get(sid)
            if cached is not None and now - cached[2] < _SESSION_CACHE_TTL:
                username, last_seen_epoch, _cached_at = cached
                if username is None:
                    return None
                if now - last_seen_epoch >= _SESSION_TOUCH_INTERVAL:
                    self._touch_locked(sid, username, now)
                return username
        username: str | None = None
        try:
            row = self.db.query_one(
                "SELECT username, last_seen FROM sessions WHERE id=?", (sid,))
            if row is not None:
                username = str(row.get("username") or "") or None
        except Exception:
            logger.exception("会话校验查询失败")
        with self._lock:
            self._cache[sid] = (username, now, now)
            if username is not None:
                self._touch_locked(sid, username, now)
        return username

    def _touch_locked(self, sid: str, username: str, now: float) -> None:
        try:
            self.db.execute(
                "UPDATE sessions SET last_seen=? WHERE id=?", (_utc_now_iso(), sid))
        except Exception:
            logger.exception("会话 last_seen 更新失败")
        self._cache[sid] = (username, now, now)

    def delete(self, sid: str) -> None:
        sid = str(sid or "")
        if not sid:
            return
        with self._lock:
            self._cache.pop(sid, None)
        try:
            self.db.execute("DELETE FROM sessions WHERE id=?", (sid,))
        except Exception:
            logger.exception("会话删除失败")

    def delete_others(self, keep_sid: str) -> int:
        """删除除 keep_sid 外的全部会话（踢下线其他会话），返回删除数。"""
        keep = str(keep_sid or "")
        with self._lock:
            for sid in [s for s in self._cache if s != keep]:
                self._cache.pop(sid, None)
        try:
            if keep:
                return int(self.db.execute(
                    "DELETE FROM sessions WHERE id<>?", (keep,)) or 0)
            return int(self.db.execute("DELETE FROM sessions") or 0)
        except Exception:
            logger.exception("删除其他会话失败")
            return 0

    def rename(self, sid: str, username: str) -> None:
        """会话所属用户名变更（改用户名时保持当前会话有效）。"""
        sid = str(sid or "")
        if not sid:
            return
        try:
            self.db.execute(
                "UPDATE sessions SET username=? WHERE id=?",
                (str(username or ""), sid))
        except Exception:
            logger.exception("会话用户名更新失败")
        with self._lock:
            now = self._clock()
            self._cache[sid] = (str(username or ""), now, now)

    def list_sessions(self) -> list[dict[str, Any]]:
        """全部会话（最近活跃在前），供账户安全分组展示。"""
        try:
            rows = self.db.query_all(
                "SELECT id, username, created_at, ip, ua, last_seen "
                "FROM sessions ORDER BY last_seen DESC, created_at DESC")
        except Exception:
            logger.exception("会话列表查询失败")
            return []
        return [dict(r) for r in rows or []]
