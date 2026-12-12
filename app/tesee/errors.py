"""统一的客户端错误分类。

所有外部调用（资源站、网盘、TG、TMDB）的失败都应归一成 :class:`ClientError`，
调度层据 ``kind`` / ``retryable`` 决定是重试、停手还是提示用户手动处理。

纪律：错误消息里永不包含凭据值（token/cookie/密码）。构造错误时只写
状态码、站点返回的业务码与简短原因。
"""

from __future__ import annotations

# 错误类别全集：
#   auth            登录态失效 / 凭据错误，需要重新登录
#   throttle        被限流（429 等），应停手并记录，不要立即重试
#   invalid         请求或资源本身无效（链接失效、参数错误、资源不存在）
#   network         网络层失败（超时、连接错误、5xx），可稍后重试
#   manual          需要人工介入（验证码、扫码、风控验证）
#   not_configured  尚未配置（缺账号/token 等），功能不可用
#   not_implemented 接口尚未实现（桩）
#   unknown         未能归类的其他错误
ERROR_KINDS = frozenset(
    {
        "auth",
        "throttle",
        "invalid",
        "network",
        "manual",
        "not_configured",
        "not_implemented",
        "unknown",
    }
)

# 默认可重试的类别（调用方仍可显式覆盖 retryable）。
_RETRYABLE_KINDS = frozenset({"network", "throttle"})


class ClientError(Exception):
    """外部客户端调用失败的统一异常。

    Attributes:
        kind: 见 ``ERROR_KINDS``。
        message: 面向日志/UI 的简短中文或英文说明（不含凭据）。
        retryable: 是否值得稍后重试（throttle 类即使 retryable 也应先停手）。
        status_code: HTTP 状态码（如有）。
        provider_code: 站点业务错误码（如有，字符串或数字）。
        provider: 来源标识，如 ``"jying"`` / ``"guangya"``（可选）。
    """

    def __init__(
        self,
        message: str,
        kind: str = "unknown",
        retryable: bool | None = None,
        status_code: int | None = None,
        provider_code: str | int | None = None,
        provider: str = "",
    ) -> None:
        if kind not in ERROR_KINDS:
            kind = "unknown"
        self.kind = kind
        self.message = message or kind
        self.retryable = (kind in _RETRYABLE_KINDS) if retryable is None else bool(retryable)
        self.status_code = status_code
        self.provider_code = provider_code
        self.provider = provider
        super().__init__(self.message)

    def __repr__(self) -> str:  # pragma: no cover - 调试辅助
        bits = [f"kind={self.kind!r}", f"message={self.message!r}"]
        if self.status_code is not None:
            bits.append(f"status_code={self.status_code}")
        if self.provider_code is not None:
            bits.append(f"provider_code={self.provider_code!r}")
        if self.provider:
            bits.append(f"provider={self.provider!r}")
        return f"ClientError({', '.join(bits)})"

    def to_dict(self) -> dict:
        """转成可落日志/JSON 的字典（不含敏感信息）。"""
        return {
            "kind": self.kind,
            "message": self.message,
            "retryable": self.retryable,
            "status_code": self.status_code,
            "provider_code": self.provider_code,
            "provider": self.provider,
        }


# 响应正文里出现这些词时，优先判为需要人工介入（验证码/风控）。
_MANUAL_HINTS = (
    "captcha",
    "验证码",
    "滑块",
    "人机验证",
    "安全验证",
    "请完成验证",
    "扫码",
    "scan qr",
    "风控",
)

_THROTTLE_HINTS = (
    "too many requests",
    "rate limit",
    "请求过于频繁",
    "操作过于频繁",
    "稍后再试",
    "限流",
)

_AUTH_HINTS = (
    "unauthorized",
    "未登录",
    "请先登录",
    "登录已过期",
    "登录失效",
    "token expired",
    "invalid token",
    "session expired",
)


def classify_http_status(status_code: int | None, body: str = "") -> tuple[str, bool]:
    """把 HTTP 状态码（+ 可选响应正文片段）归类为 ``(kind, retryable)``。

    正文只用于识别验证码/限流/登录失效等提示词，调用方不要把含凭据的
    原始响应塞进来。
    """
    text = (body or "").lower()

    if any(hint in text for hint in _MANUAL_HINTS):
        return "manual", False
    if status_code == 429 or any(hint in text for hint in _THROTTLE_HINTS):
        # 限流：理论上可重试，但调用方应先停手并记录（retryable=True 表示
        # “等一轮调度再试”，不是立即重试）。
        return "throttle", True
    if status_code in (401, 403) or any(hint in text for hint in _AUTH_HINTS):
        return "auth", False
    if status_code in (400, 404, 405, 409, 410, 422):
        return "invalid", False
    if status_code is None or status_code == 0:
        return "network", True
    if status_code == 408 or status_code >= 500:
        return "network", True
    if 200 <= status_code < 300:
        # 2xx 却走到错误分类，多半是业务层错误。
        return "unknown", False
    return "unknown", False


def http_error(
    status_code: int | None,
    message: str = "",
    body: str = "",
    provider: str = "",
    provider_code: str | int | None = None,
) -> ClientError:
    """按 HTTP 状态码构造 :class:`ClientError`。"""
    kind, retryable = classify_http_status(status_code, body)
    if not message:
        message = f"HTTP {status_code}" if status_code else "网络请求失败"
    return ClientError(
        message,
        kind=kind,
        retryable=retryable,
        status_code=status_code,
        provider_code=provider_code,
        provider=provider,
    )


def classify_exception(exc: BaseException) -> ClientError:
    """把任意异常归一成 :class:`ClientError`（已是 ClientError 则原样返回）。"""
    if isinstance(exc, ClientError):
        return exc
    if isinstance(exc, (TimeoutError, ConnectionError, OSError)):
        return ClientError(f"网络错误：{exc.__class__.__name__}", kind="network", retryable=True)
    if isinstance(exc, NotImplementedError):
        return ClientError("接口尚未实现", kind="not_implemented", retryable=False)
    if isinstance(exc, (ValueError, KeyError, TypeError)):
        return ClientError(f"数据解析失败：{exc.__class__.__name__}", kind="invalid", retryable=False)
    return ClientError(f"未知错误：{exc.__class__.__name__}", kind="unknown", retryable=False)


def not_configured(what: str, provider: str = "") -> ClientError:
    """快捷构造“尚未配置”错误，如 ``not_configured("光鸭 token")``。"""
    return ClientError(f"{what} 尚未配置", kind="not_configured", retryable=False, provider=provider)


def not_implemented(what: str, provider: str = "") -> ClientError:
    """快捷构造“尚未实现”错误（接口桩用）。"""
    return ClientError(f"{what} 尚未实现", kind="not_implemented", retryable=False, provider=provider)


def make_error(kind: str, message: str) -> ClientError:
    """构造 ClientError（核心签名：ClientError(message, kind=...)）。"""
    try:
        return ClientError(message, kind=kind)
    except TypeError:  # pragma: no cover - 签名不兼容时的兜底
        err = ClientError(message)
        try:
            err.kind = kind
        except Exception:
            pass
        return err


def client_error(kind: str, message: str, provider: str = "",
                 **kw: object) -> ClientError:
    """带 provider 的 ClientError 构造（各客户端 _err 的统一实现）。"""
    try:
        return ClientError(message, kind=kind, provider=provider, **kw)  # type: ignore[arg-type]
    except TypeError:
        return ClientError(message, kind=kind)


def error_kind(err: BaseException) -> str:
    for attr in ("kind", "category", "code", "error_type"):
        val = getattr(err, attr, None)
        if isinstance(val, str) and val:
            return val
    return "network"
