"""会话 cookie 签名与解析（支持「记住我」长效会话）。

与 security.py 同盐同格式（itsdangerous URLSafeTimedSerializer，载荷
{u, sid}），记住我时载荷多一个 r=1 标记：签名时效与 cookie Max-Age
同步从 7 天延长到 30 天。不勾选保持原 7 天。旧 cookie（无 r）按
7 天解析，升级不踢现有会话。服务端 sessions 表无过期列，会话时效
由 cookie 签名时效决定；改密码/登出删 sessions 行即时失效，不受
记住我影响。
"""

from __future__ import annotations

from datetime import datetime, timezone

from itsdangerous import URLSafeTimedSerializer

SESSION_SALT = "mymedia-session"
COOKIE_MAX_AGE = 7 * 24 * 3600
REMEMBER_MAX_AGE = 30 * 24 * 3600
LAST_USER_COOKIE = "tesee_last_user"
LAST_USER_MAX_AGE = 180 * 24 * 3600

def _serializer(secret: str) -> URLSafeTimedSerializer:
    return URLSafeTimedSerializer(secret, salt=SESSION_SALT)


def make_session_cookie(secret: str, username: str, session_id: str = "",
                        remember: bool = False) -> str:
    payload: dict[str, object] = {"u": username}
    if session_id:
        payload["sid"] = str(session_id)
    if remember:
        payload["r"] = 1
    return _serializer(secret).dumps(payload)


def parse_session_payload(secret: str,
                          value: str | None) -> dict[str, object] | None:
    """解析会话 cookie → {u, sid, r}；签名/过期/格式异常返回 None。"""
    if not value:
        return None
    try:
        data, issued = _serializer(secret).loads(value, return_timestamp=True)
    except Exception:  # BadSignature 等一切解析异常都视为未登录
        return None
    if not isinstance(data, dict):
        return None
    user = data.get("u")
    if not isinstance(user, str) or not user:
        return None
    remember = data.get("r") == 1
    max_age = REMEMBER_MAX_AGE if remember else COOKIE_MAX_AGE
    if issued is not None:
        age = (datetime.now(timezone.utc) - issued).total_seconds()
        if age > max_age:
            return None
    sid = data.get("sid")
    return {"u": user, "sid": sid if isinstance(sid, str) else "",
            "r": remember}


def request_session_payload(request, cookie_name: str) -> dict | None:
    """从请求 cookie 解析会话载荷（main/settings_center 共用）。"""
    return parse_session_payload(
        request.app.state.session_secret, request.cookies.get(cookie_name))
