"""日志脱敏：给 logging 链路加一层打码过滤器，密钥永不进日志。

覆盖范围（``redact_text`` 按顺序应用，全部替换为 ``***`` 且保留可读结构）：

1. URL 查询参数：``token`` / ``key`` / ``api_key`` / ``apikey`` / ``api-key`` /
   ``password`` / ``passwd`` / ``pwd`` / ``secret`` / ``client_secret`` /
   ``auth`` / ``authorization`` / ``access_token`` / ``refresh_token`` /
   ``id_token`` / ``session`` / ``session_id`` / ``cookie`` / ``sig`` /
   ``signature`` / ``auth_key`` / ``sign`` / ``k_ec`` / ``userkey`` /
   ``sign_key`` / ``sign_val`` / ``pickcode`` / ``x-amz-signature`` /
   ``x-oss-signature`` / ``security-token`` 等键的值（Emby 的 ``api_key``
   参数、TMDB 的 ``api_key``、115 的 ``k_ec``/``sig``、云盘直链签名都在内）。
2. Telegram Bot Token：路径段 ``/bot<数字>:<token>/`` 与裸 token
   （``<6 位以上数字>:<30 位以上字母数字_- >``）整体打码。
3. ``Authorization`` 头：``Bearer`` / ``Basic`` / ``Token`` 等方案后的值，
   以及 ``X-Emby-Token`` / ``X-MediaBrowser-Token`` / ``X-Api-Key`` /
   ``Api-Key`` 头的值。
4. ``Cookie`` / ``Set-Cookie`` 头：整段值打码；115 cookie 家族字段
   ``SEID`` / ``KID`` 的值亦打码。
5. 通用键值形态：``键=值`` / ``键: 值`` / ``"键": "值"`` / ``'键': '值'``
   （含 dict repr、JSON、表单体），键名命中敏感词表即打码值。裸键名
   ``key`` 在普通文本中仅当值长度 ≥16 时打码，避免把
   ``settings.set 失败 key=tmdb_api_key`` 这类只含键名的日志打成不可读；
   URL 查询串中的 ``key=`` 不受此豁免。
6. URL 内嵌口令：``scheme://user:pass@host`` 中的 ``pass``。

``RedactFilter`` 对 ``LogRecord`` 的 ``msg`` 与 ``args`` 格式化后的文本
打码，并同步打码异常堆栈文本（``exc_text`` / ``stack_info``），因为
httpx 等库的异常消息常把带密钥的完整 URL 拼进 ``str(exc)``，
``logger.exception`` 的堆栈同样会带出来。

``install_log_redaction()`` 把过滤器加到 root / httpx / uvicorn 各
logger 的所有 handler 上（幂等，重复调用不重复添加）。handler 级
过滤器对子 logger 传播上来的记录同样生效，因此 ``mymedia.*`` 全部
日志与 httpx 的请求日志、uvicorn 的访问日志（Emby 代理请求行带
``api_key`` 查询串）都被覆盖。uvicorn 若在 ``create_app`` 之后才
配置自己的 handler，需在 lifespan 启动时再调用一次（幂等，可放心
重复调用）。
"""

from __future__ import annotations

import logging
import re

MASK = "***"

#: URL 查询串中需要打码的键名（小写，含连字符变体）。
_URL_SECRET_KEYS = (
    "access_token", "refresh_token", "id_token", "api_key", "apikey",
    "api-key", "client_secret", "auth_key", "x-amz-signature",
    "x-oss-signature", "security-token", "session_id", "sign_key",
    "sign_val", "authorization", "password", "passwd", "secret",
    "session", "cookie", "token", "auth", "sign", "signature", "sig",
    "k_ec", "userkey", "pickcode", "pwd", "key",
)

#: 通用键值形态中需要打码的键名（小写）。裸 ``key`` 单独走长度规则。
_GENERIC_SECRET_KEYS = (
    "access_token", "refresh_token", "id_token", "api_key", "apikey",
    "api-key", "x-api-key", "client_secret", "auth_key", "tg_bot_token",
    "bot_token", "emby_api_key", "tmdb_api_key", "ai_api_key",
    "opensubtitles_api_key", "session_secret", "web_password_hash",
    "p115_cookie", "password", "passwd", "secret", "credential",
    # authorization 不在此列：由头规则处理，以保留 Bearer 等方案名且保证幂等。
    "private_key", "cookie", "token", "auth", "pwd",
    "session", "session_id", "sig", "signature", "sign", "k_ec",
    "userkey", "sign_key", "sign_val", "pickcode",
)

#: 头名：值整体打码（Cookie 段内含分号分隔的多个键值，整段打掉）。
_HEADER_SECRET_NAMES = (
    "authorization", "proxy-authorization", "cookie", "set-cookie",
    "x-emby-token", "x-mediabrowser-token", "x-api-key", "api-key",
    "x-auth-token", "x-access-token",
)

def _alternation(keys: tuple[str, ...]) -> str:
    # 长键优先，避免 token 先于 access_token 之类被截断匹配。
    return "|".join(re.escape(k) for k in sorted(keys, key=len, reverse=True))


# 1) URL 查询参数：?api_key=xxx& 或 &token=xxx（值到 & / 空白 / 引号 / <> 为止）
_URL_PARAM_RE = re.compile(
    r"(?i)([?&](?:" + _alternation(_URL_SECRET_KEYS) + r")=)([^&\s'\"<>]+)"
)

# 2) Telegram Bot Token 路径段：/bot123456:ABC-DEF.../
_TG_BOT_PATH_RE = re.compile(r"(?i)(/bot)\d+:[A-Za-z0-9_-]+(?=/|\b)")
# 裸 TG token（不在 /bot 路径里时）
_TG_BOT_BARE_RE = re.compile(r"\b\d{6,}:[A-Za-z0-9_-]{30,}\b")

# 3) Authorization 方案值：Bearer/Basic/Token/Digest 后的凭据
_AUTH_SCHEME_RE = re.compile(
    r"(?i)\b(Bearer|Basic|Token|Digest)\s+[A-Za-z0-9._~+/=-]+"
)

# 4) 敏感头：Authorization: xxx / Cookie: xxx / 'X-Emby-Token': 'xxx'
#    值取到行尾或闭合引号/括号/逗号为止（Cookie 含分号，故不能以 ; 截断）。
_HEADER_RE = re.compile(
    r"(?i)([\"']?(?:" + _alternation(_HEADER_SECRET_NAMES) + r")[\"']?\s*[:=]\s*[\"']?)"
    r"([^\s\"',}\]]+(?:[^\n\"'}]*[^\s\"',}\]])?)"
)

# 5) 通用键值：key=value / key: value / "key": "value"（值可带引号）
_GENERIC_KV_RE = re.compile(
    r"(?i)([\"']?(?:" + _alternation(_GENERIC_SECRET_KEYS) + r")[\"']?\s*[:=]\s*)"
    r"(\"[^\"]*\"|'[^']*'|[^\s&;,'\"}\]]+)"
)
# 裸 key=长值（普通文本中长度 ≥16 才打码，见模块 docstring 第 5 条）
_BARE_KEY_RE = re.compile(r"(?i)(\bkey\s*[:=]\s*)(\"[^\"]*\"|'[^']*'|[^\s&;,'\"}\]]+)")

# 6) 115 cookie 家族会话字段
_P115_COOKIE_FIELD_RE = re.compile(r"(?i)\b(SEID|KID)=([^;\s&,'\"}\]]+)")

# 7) URL 内嵌口令：scheme://user:pass@host
_URL_USERINFO_RE = re.compile(r"([a-zA-Z][a-zA-Z0-9+.-]*://[^/\s:@]+:)([^/\s@]+)(@)")


def _mask_quoted(value: str) -> str:
    """打码一个可能带引号的值，保留引号本身以维持可读结构。"""
    if len(value) >= 2 and value[0] == value[-1] and value[0] in "\"'":
        return value[0] + MASK + value[-1]
    return MASK


def redact_text(text: str) -> str:
    """把文本中的密钥类内容打码为 ``***``，保留键名与结构。

    非字符串入参先 ``str()``；空文本原样返回。本函数幂等：对已打码
    文本重复调用结果不变（``***`` 不会被再次改写）。
    """
    if text is None:
        return ""
    out = str(text)
    if not out:
        return out
    # TG 路径段先于通用规则，避免 token 中的冒号干扰键值匹配。
    out = _TG_BOT_PATH_RE.sub(r"\g<1>" + MASK, out)
    out = _TG_BOT_BARE_RE.sub(MASK, out)
    out = _URL_USERINFO_RE.sub(r"\g<1>" + MASK + r"\g<3>", out)
    out = _URL_PARAM_RE.sub(r"\g<1>" + MASK, out)
    out = _AUTH_SCHEME_RE.sub(lambda m: f"{m.group(1)} {MASK}", out)

    def _header_sub(m: re.Match) -> str:
        # Authorization 的方案名（Bearer/Basic/Token）保留，便于排查问题类型。
        scheme = re.match(r"(?i)(Bearer|Basic|Token|Digest)\b", m.group(2))
        if scheme:
            return m.group(1) + scheme.group(1) + " " + MASK
        return m.group(1) + MASK

    out = _HEADER_RE.sub(_header_sub, out)
    out = _GENERIC_KV_RE.sub(
        lambda m: m.group(1) + _mask_quoted(m.group(2)), out)

    def _bare_key_sub(m: re.Match) -> str:
        raw = m.group(2)
        bare = raw[1:-1] if len(raw) >= 2 and raw[0] == raw[-1] and raw[0] in "\"'" else raw
        if len(bare) >= 16:
            return m.group(1) + _mask_quoted(raw)
        return m.group(0)

    out = _BARE_KEY_RE.sub(_bare_key_sub, out)
    out = _P115_COOKIE_FIELD_RE.sub(lambda m: f"{m.group(1)}={MASK}", out)
    return out


class RedactFilter(logging.Filter):
    """logging 过滤器：打码每条记录的消息与异常堆栈文本，永不丢弃记录。

    对 ``msg`` 与 ``args`` 格式化后的完整文本打码（因此 args 里的
    URL、headers dict、异常字符串都会被覆盖），然后把结果写回
    ``record.msg`` 并清空 ``args``，避免格式化阶段二次插值。
    ``exc_info`` 存在时预生成打码后的 ``exc_text``，使
    ``logger.exception`` 的堆栈同样脱敏。
    """

    def filter(self, record: logging.LogRecord) -> bool:
        try:
            message = record.getMessage()
        except Exception:
            message = str(getattr(record, "msg", ""))
        record.msg = redact_text(message)
        record.args = ()
        if getattr(record, "exc_info", None):
            try:
                exc_text = record.exc_text or logging.Formatter().formatException(
                    record.exc_info)
                record.exc_text = redact_text(exc_text)
            except Exception:
                record.exc_text = None
        elif getattr(record, "exc_text", None):
            record.exc_text = redact_text(record.exc_text)
        if getattr(record, "stack_info", None):
            record.stack_info = redact_text(record.stack_info)
        return True


#: install_log_redaction 覆盖的 logger 名（"" 为 root）。
REDACTED_LOGGERS = ("", "httpx", "uvicorn", "uvicorn.error", "uvicorn.access")


def install_log_redaction(logger_names: tuple[str, ...] = REDACTED_LOGGERS) -> int:
    """给指定 logger 的所有 handler 加 ``RedactFilter``（幂等）。

    每个 handler 只加一份（按类型判重），重复调用返回 0。logger 本身
    没有 handler 时不额外处理：其记录会传播到 root 的 handler 被打码
    （uvicorn.access 等自带 handler 的 logger 已在默认清单内）。
    返回本次新添加的过滤器数量。
    """
    added = 0
    for name in logger_names:
        target = logging.getLogger(name) if name else logging.getLogger()
        for handler in list(target.handlers):
            if any(isinstance(f, RedactFilter) for f in handler.filters):
                continue
            handler.addFilter(RedactFilter())
            added += 1
    return added


LOG_LEVELS = ("DEBUG", "INFO", "WARNING", "ERROR", "CRITICAL")

#: 高频第三方 logger：非 DEBUG 时压到 WARNING，避免 httpx 每请求
#: 一条 INFO 刷屏；用户显式选 DEBUG 时放行其 DEBUG 以便排障。
_NOISY_LOGGERS = ("httpx", "httpcore")


def apply_log_level(level: object) -> str:
    """把设置中的 log_level 应用到 root/mymedia（启动与保存共用）。

    非法值回落 INFO。返回实际生效的级别名。
    """
    name = str(level or "INFO").strip().upper()
    if name not in LOG_LEVELS:
        name = "INFO"
    numeric = getattr(logging, name)
    logging.getLogger().setLevel(numeric)
    logging.getLogger("mymedia").setLevel(numeric)
    noisy = logging.DEBUG if name == "DEBUG" else logging.WARNING
    for noisy_name in _NOISY_LOGGERS:
        logging.getLogger(noisy_name).setLevel(noisy)
    return name
