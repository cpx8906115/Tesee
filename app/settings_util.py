"""设置读写与小工具的统一实现（原各模块各一份的 sget/sset 家族合并至此）。

settings 形态兼容：SettingsStore（get/get_secret/set/set_secret/get_int/
get_bool/is_set）、普通 dict（测试 mock）、None。各历史实现之间的语义差异
（dict 是否落键、异常是吞掉还是上抛、bool 真值集合、空值回落）不强行抹平，
而是通过关键字参数保留，调用方以薄包装或别名导入固定各自口径：

- ``sget(..., empty_default=True)``：空字符串也回落 default（原 p115 客户端）。
- ``sget(..., falsy_blank=True)``：存值 0/False/"" 一律读成 ""（原
  archive_trigger / mediaserver.runtime）。
- ``sset(..., on_error=...)``："raise" 上抛（客户端）、"log" 记录后吞掉
  （Web 层）、"ignore" 静默吞掉（re0）。
- ``sset(..., dict_mode=...)``："raw" 原样落键、"str" 转字符串落键
  （mp.common）、"none" dict 不落键（Web 层/re0/p115 历史行为）。
- ``sget_bool(..., mode=...)``："y_only" 非真值集合即 False（mp/tesee web）、
  "both" 真/假集合外回落 default（mediaserver/staging）、"both_no_y"
  同 both 但集合不含 y/n（main/settings_center）。
- ``truthy(..., true_values=...)``：各处真值集合不同，见 TRUTHY_* 常量；
  ``other_as_str=True`` 时非数值/字符串类型按 str(value) 判定（Web 层），
  否则按 bool(value) 判定；``empty_default=True`` 时 "" 回落 default
  （订阅引擎）。
"""

from __future__ import annotations

import inspect
import logging
import re
from typing import Any

logger = logging.getLogger("mymedia.settings_util")

# ---------------------------------------------------------------------------
# truthy：真值集合各处不同，逐一保留
# ---------------------------------------------------------------------------

TRUTHY_STANDARD = frozenset({"1", "true", "yes", "on", "y"})
TRUTHY_OK = frozenset({"1", "true", "yes", "on", "ok"})          # main
TRUTHY_OK_Y = frozenset({"1", "true", "yes", "on", "ok", "y"})   # tesee web / mp.common
TRUTHY_NO_ON = frozenset({"1", "true", "yes", "y"})              # guangya 客户端
TRUTHY_BASIC = frozenset({"1", "true", "yes"})                   # emby_import
TRUTHY_CN = frozenset({"1", "true", "yes", "on", "y", "是", "开"})  # setting_bool 等
TRUTHY_CN_NO_Y = frozenset({"1", "true", "yes", "on", "是", "开"})  # 订阅引擎 _truthy（无 y）


def truthy(value: Any, default: bool = False, *,
           true_values: frozenset = TRUTHY_STANDARD,
           other_as_str: bool = False,
           empty_default: bool = False) -> bool:
    if value is None or (empty_default and value == ""):
        return default
    if isinstance(value, bool):
        return value
    if isinstance(value, (int, float)):
        return bool(value)
    if isinstance(value, str):
        return value.strip().lower() in true_values
    if other_as_str:
        return str(value or "").strip().lower() in true_values
    return bool(value)


def to_int(value: Any, default: int | None = None, *,
           exact_int: bool = False, via_str: bool = False) -> int | None:
    """宽松转 int：None/空串/非法回落 default；"3.9" -> 3。

    exact_int=True 时 int 原样保留（避免 mtime_ns 等大整数经 float 丢精度，
    原 rapid/versions 口径），并先尝试 int(value) 再退 float。
    """
    if via_str:
        value = str(value).strip()
    if value is None or (isinstance(value, str) and value.strip() == ""):
        return default
    if exact_int:
        if isinstance(value, bool):
            return int(value)
        if isinstance(value, int):
            return value
        try:
            return int(value)  # type: ignore[arg-type]
        except (TypeError, ValueError):
            pass
    try:
        return int(float(value))  # type: ignore[arg-type]
    except Exception:
        return default


async def await_maybe(value: Any) -> Any:
    if inspect.isawaitable(value):
        return await value
    return value


def pick_call_args(fn: Any, attempts: list) -> tuple | None:
    """调用前用 ``inspect.signature`` 预检，选第一个可绑定的签名形态。

    ``attempts`` 为 ``[(args, kwargs), ...]``（按优先序）。有副作用的
    调用（解锁/转存/离线/TG 推送/调度/写库）禁止「先调用、捕获
    TypeError 再换签名重试」：内部已执行（扣分/转存/推送）后抛出的
    TypeError 与签名不匹配无法区分，重试会重复执行。预检后只调用
    一次，内部 TypeError 原样上抛。

    返回选中的 ``(args, kwargs)``；无一可绑定返回 None（调用方应
    报签名不兼容，绝不试调用）。签名不可内省（部分内置/动态对象）
    时退回第一个形态且只调用一次——同样不靠 TypeError 回退。
    """
    try:
        sig = inspect.signature(fn)
    except (TypeError, ValueError):
        return attempts[0] if attempts else None
    for args, kwargs in attempts:
        try:
            sig.bind(*args, **kwargs)
        except TypeError:
            continue
        return args, kwargs
    return None


def accepts_call(fn: Any, *args: Any, **kwargs: Any) -> bool:
    """``fn(*args, **kwargs)`` 签名是否可绑定（不可内省时视为可）。"""
    try:
        sig = inspect.signature(fn)
    except (TypeError, ValueError):
        return True  # 不可内省：无法预检，按可调用处理（只调用一次）
    try:
        sig.bind(*args, **kwargs)
    except TypeError:
        return False
    return True


def first_value(d: Any, *keys: str, default: Any = None,
                skip_empty: bool = False) -> Any:
    """dict 中按 keys 顺序取第一个非 None 值（skip_empty 时空串也跳过）。"""
    if not isinstance(d, dict):
        return default
    for key in keys:
        if key in d and d[key] is not None and not (skip_empty and d[key] == ""):
            return d[key]
    return default


def get_field(obj: Any, *names: str, default: Any = None,
              truthy_only: bool = False) -> Any:
    """dict 键或对象属性二选一取值，跳过 None/""（truthy_only 时跳过一切假值）。"""
    for name in names:
        if truthy_only:
            value = getattr(obj, name, None)
            if value:
                return value
            if isinstance(obj, dict) and obj.get(name):
                return obj.get(name)
            continue
        if isinstance(obj, dict) and obj.get(name) not in (None, ""):
            return obj[name]
        value = getattr(obj, name, None)
        if value not in (None, ""):
            return value
    return default


# ---------------------------------------------------------------------------
# sget / sset 家族
# ---------------------------------------------------------------------------

def sget(settings: Any, key: str, default: str = "", *, secret: bool = False,
         empty_default: bool = False, falsy_blank: bool = False,
         secret_fallback: bool = False, retry_key_only: bool = True,
         key_only_first: bool = False) -> str:
    """读字符串设置。异常一律回落 default（与 Web 层历史口径一致；
    原客户端实现对非 TypeError 异常上抛，现统一吞掉）。"""
    if settings is None:
        return default
    if isinstance(settings, dict):
        value = settings.get(key, default)
        if value is None or (empty_default and not value):
            return default
        return str(value)
    methods = ("get_secret", "get") if secret else (
        ("get", "get_secret") if secret_fallback else ("get",))
    for name in methods:
        fn = getattr(settings, name, None)
        if not callable(fn):
            continue
        try:
            value = fn(key) if key_only_first else fn(key, default)
        except TypeError:
            if key_only_first:
                try:
                    value = fn(key, default)
                except Exception:
                    continue
            elif retry_key_only or name == "get_secret":
                # get_secret 历史签名多为单参（p115 客户端/mock），始终重试
                try:
                    value = fn(key)
                except Exception:
                    continue
            else:
                return default
        except Exception:
            continue
        if value is None or (empty_default and not value):
            return default
        if falsy_blank:
            return str(value or "")
        return str(value)
    return default


def sget_secret(settings: Any, key: str, *, fallback: bool = True) -> str:
    """读敏感设置；get_secret 不可用/异常时回落普通 get（fallback=False
    时直接返回 ""，原 license 口径）。"""
    if settings is None:
        return ""
    if isinstance(settings, dict):
        value = settings.get(key, "")
        return "" if value is None else str(value)
    fn = getattr(settings, "get_secret", None)
    if callable(fn):
        try:
            value = fn(key)
            return "" if value is None else str(value)
        except Exception:
            if not fallback:
                return ""
    elif not fallback:
        return sget(settings, key, "")
    return sget(settings, key, "")


def sset(settings: Any, key: str, value: Any, *, secret: bool = False,
         on_error: str = "raise", dict_mode: str = "raw",
         sensitive_retry: bool = False, secret_fallback: bool = False,
         sensitive_fallback: bool = False) -> None:
    """写设置。口径参数见模块 docstring。

    secret=True 时优先 set_secret、缺失退 set；secret_fallback=True 时
    set_secret 抛异常也退 set（原 main/settings_center/tesee web）；
    sensitive_fallback=True 时无 set_secret 则 set(..., sensitive=True)
    （签名预检不支持 sensitive 时退普通 set，原 p115 客户端）；
    sensitive_retry=True 时普通 set 签名不符才带 sensitive=secret
    （原 hdhaven 客户端）。签名一律调用前预检，写后抛 TypeError
    不重写。
    """
    if settings is None:
        return
    if isinstance(settings, dict):
        if dict_mode == "raw":
            settings[key] = value
        elif dict_mode == "str":
            settings[key] = "" if value is None else str(value)
        elif on_error == "log":
            logger.exception("settings.set 失败 key=%s", key)
        return
    fn = getattr(settings, "set_secret", None) if secret else None
    if fn is not None and callable(fn):
        try:
            fn(key, value)
            return
        except Exception:
            if not secret_fallback:
                if on_error == "raise":
                    raise
                if on_error == "log":
                    logger.exception("settings.set_secret 失败 key=%s", key)
                return
    fn = getattr(settings, "set", None)
    if not callable(fn):
        return
    attempts = []
    if sensitive_fallback and secret:
        attempts.append(((key, value), {"sensitive": True}))
    attempts.append(((key, value), {}))
    if sensitive_retry:
        attempts.append(((key, value), {"sensitive": secret}))
    picked = pick_call_args(fn, attempts)
    try:
        if picked is None:
            raise TypeError("settings.set 签名不兼容")
        fn(*picked[0], **picked[1])
    except TypeError:
        if on_error == "raise":
            raise
        elif on_error == "log":
            logger.exception("settings.set 失败 key=%s", key)
    except Exception:
        if on_error == "raise":
            raise
        if on_error == "log":
            logger.exception("settings.set 失败 key=%s", key)


def sset_secret(settings: Any, key: str, value: str, **kw: Any) -> None:
    sset(settings, key, value, secret=True, **kw)


def sget_int(settings: Any, key: str, default: int = 0, *,
             use_get_int: bool = True,
             get_int_error: str = "fallback",
             falsy_blank: bool = False,
             secret_fallback: bool = False) -> int:
    """读 int 设置。get_int_error="default" 时 get_int 异常直接回落
    default、不再读原始字符串（原 image_maint 口径）。"""
    if use_get_int and settings is not None and not isinstance(settings, dict):
        fn = getattr(settings, "get_int", None)
        if callable(fn):
            try:
                return int(fn(key, default))
            except Exception:
                if get_int_error == "default":
                    return default
    raw = sget(settings, key, "", falsy_blank=falsy_blank,
               secret_fallback=secret_fallback)
    try:
        return int(float(raw)) if raw != "" else default
    except (TypeError, ValueError):
        return default


def sget_float(settings: Any, key: str, default: float = 0.0) -> float:
    raw = sget(settings, key, "")
    try:
        return float(raw) if raw != "" else default
    except (TypeError, ValueError):
        return default


_BOOL_TRUE = ("1", "true", "yes", "on", "y")
_BOOL_FALSE = ("0", "false", "no", "off", "n")


def sget_bool(settings: Any, key: str, default: bool = False, *,
              mode: str = "y_only", use_get_bool: bool = True,
              falsy_blank: bool = False) -> bool:
    """读 bool 设置；mode 口径见模块 docstring。"""
    if use_get_bool and settings is not None and not isinstance(settings, dict):
        fn = getattr(settings, "get_bool", None)
        if callable(fn):
            try:
                return bool(fn(key, default))
            except Exception:
                pass
    raw = sget(settings, key, "", falsy_blank=falsy_blank).strip().lower()
    if mode == "y_only":
        return default if raw == "" else raw in _BOOL_TRUE
    true_values = _BOOL_TRUE if mode == "both" else _BOOL_TRUE[:-1]
    false_values = _BOOL_FALSE if mode == "both" else _BOOL_FALSE[:-1]
    if raw in true_values:
        return True
    if raw in false_values:
        return False
    return default


def to_bool(value: Any, default: bool = False) -> bool:
    """值级 bool 解析：真/假集合命中即定，未知回落 default（原 re0 _to_bool）。"""
    if isinstance(value, bool):
        return value
    if value is None:
        return default
    if isinstance(value, (int, float)):
        return value != 0
    text = str(value).strip().lower()
    if text in TRUTHY_STANDARD:
        return True
    if text in ("0", "false", "no", "n", "off", ""):
        return False
    return default


def is_set(settings: Any, key: str, *, strip: bool = False) -> bool:
    fn = getattr(settings, "is_set", None)
    if callable(fn) and not isinstance(settings, dict):
        try:
            return bool(fn(key))
        except Exception:
            pass
    value = sget_secret(settings, key)
    return bool(value.strip() if strip else value)


# ---------------------------------------------------------------------------
# 原值读取（引擎层 _setting 家族）：多方法探测，返回未字符串化的原值
# ---------------------------------------------------------------------------

SETTING_METHODS = ("get", "get_str", "get_value")
SETTING_METHODS_SECRET_LAST = ("get", "get_str", "get_value", "get_secret")
SETTING_METHODS_SECRET_FIRST = ("get_secret", "get", "get_str", "get_value")


def setting_value(settings: Any, key: str, default: Any = None, *,
                  methods: tuple = SETTING_METHODS) -> Any:
    """读设置原值（只读无副作用，TypeError 签名回退保留）。"""
    if settings is None:
        return default
    for name in methods:
        fn = getattr(settings, name, None)
        if not callable(fn):
            continue
        try:
            value = fn(key, default)
        except TypeError:
            try:
                value = fn(key)
            except Exception:
                continue
        except Exception:
            continue
        return default if value is None else value
    if isinstance(settings, dict):
        return settings.get(key, default)
    return getattr(settings, key, default)


def setting_raw(settings: Any, key: str, *,
                methods: tuple = SETTING_METHODS) -> Any:
    """读取设置原值；未配置返回 None（SettingsStore 的核心默认值会被读到）。"""
    value = setting_value(settings, key, "", methods=methods)
    return None if value in (None, "") else value


def setting_int(settings: Any, key: str, default: int, *,
                methods: tuple = SETTING_METHODS) -> int:
    raw = setting_raw(settings, key, methods=methods)
    if raw is None:
        return default
    try:
        return int(float(raw))
    except (TypeError, ValueError):
        return default


def setting_int_any(settings: Any, keys: tuple[str, ...], default: int, *,
                    methods: tuple = SETTING_METHODS) -> int:
    for key in keys:
        raw = setting_raw(settings, key, methods=methods)
        if raw is not None:
            try:
                return int(float(raw))
            except (TypeError, ValueError):
                continue
    return default


def setting_bool(settings: Any, key: str, default: bool = True, *,
                 methods: tuple = SETTING_METHODS) -> bool:
    raw = setting_raw(settings, key, methods=methods)
    if raw is None:
        return default
    return truthy(raw, default, true_values=TRUTHY_CN)


# ---------------------------------------------------------------------------
# 大小 / 时长格式化（style 保留各处显示样式）
# ---------------------------------------------------------------------------

def format_size(value: Any, *, style: str = "dash1") -> str:
    """style: dash1（main，非法/负数 "—"，B..TB 一位小数带空格）、
    dash1_pb（system_status，None "—"，含 PB）、plain1（pt，一位小数）、
    plain2（image_maint，两位小数）、compact（watcher，G/M/K 无空格）、
    nospace2（hdhaven，两位小数无空格，<=0 空串）。"""
    if style == "nospace2":
        if value <= 0:
            return ""
        for unit, div in (("TB", 1024 ** 4), ("GB", 1024 ** 3),
                          ("MB", 1024 ** 2), ("KB", 1024)):
            if value >= div:
                return f"{value / div:.2f}{unit}"
        return f"{value}B"
    if style == "compact":
        size = float(max(0, int(value or 0)))
        if size >= 1024 ** 3:
            return f"{size / 1024 ** 3:.2f}G"
        if size >= 1024 ** 2:
            return f"{size / 1024 ** 2:.1f}M"
        if size >= 1024:
            return f"{size / 1024:.1f}K"
        return f"{int(size)}B"
    if style == "plain2":
        size = float(max(0, int(value or 0)))
        for unit in ("B", "KB", "MB", "GB", "TB"):
            if size < 1024 or unit == "TB":
                return f"{size:.0f} {unit}" if unit == "B" else f"{size:.2f} {unit}"
            size /= 1024
    if style == "plain1":
        size = float(value or 0)
        for unit in ("B", "KB", "MB", "GB", "TB"):
            if size < 1024 or unit == "TB":
                return f"{size:.1f} {unit}" if unit != "B" else f"{int(size)} B"
            size /= 1024
    if style == "dash1_pb":
        if value is None:
            return "—"
        amount = float(value)
        units = ("B", "KB", "MB", "GB", "TB", "PB")
        unit = units[0]
        for unit in units:
            if amount < 1024 or unit == units[-1]:
                break
            amount /= 1024
        return f"{int(amount)} B" if unit == "B" else f"{amount:.1f} {unit}"
    # dash1
    try:
        amount = float(value)
    except (TypeError, ValueError):
        return "—"
    if amount < 0:
        return "—"
    units = ["B", "KB", "MB", "GB", "TB"]
    i = 0
    while amount >= 1024 and i < len(units) - 1:
        amount /= 1024
        i += 1
    return f"{int(amount)} B" if i == 0 else f"{amount:.1f} {units[i]}"


def format_duration(value: Any, *, style: str = "dash_sec") -> str:
    """style: dash_sec（main，非法/负数 "—"）、elapsed（watcher，四舍五入
    秒、"X分Y秒"）、long（system_status，天/小时/分钟/秒，None "—"）。"""
    if style == "elapsed":
        total = int(round(max(0.0, float(value or 0))))
        if total < 60:
            return f"{total}秒"
        return f"{total // 60}分{total % 60}秒"
    if style == "long":
        if value is None:
            return "—"
        total = max(0, int(float(value)))
        days, rem = divmod(total, 86400)
        hours, rem = divmod(rem, 3600)
        minutes, secs = divmod(rem, 60)
        parts: list[str] = []
        if days:
            parts.append(f"{days} 天")
        if hours:
            parts.append(f"{hours} 小时")
        if minutes:
            parts.append(f"{minutes} 分钟")
        if not parts:
            parts.append(f"{secs} 秒")
        return " ".join(parts[:3])
    # dash_sec
    try:
        seconds = float(value)
    except (TypeError, ValueError):
        return "—"
    if seconds < 0:
        return "—"
    if seconds < 60:
        return f"{seconds:.1f} 秒"
    return f"{int(seconds // 60)} 分 {int(seconds % 60)} 秒"


_TITLE_STRIP_RE = re.compile(r"[^0-9a-z\u4e00-\u9fff]+")


def normalize_title(text: Any) -> str:
    """标题归一化：小写、去空格标点，只留字母数字与 CJK。"""
    return _TITLE_STRIP_RE.sub("", str(text or "").lower())


def parse_iso(value: object):
    """ISO 时间串/datetime → aware datetime；非法返回 None（无时区按 UTC）。"""
    from datetime import datetime, timezone

    if value is None or value == "":
        return None
    if isinstance(value, datetime):
        return value if value.tzinfo else value.replace(tzinfo=timezone.utc)
    try:
        parsed = datetime.fromisoformat(str(value).replace("Z", "+00:00"))
    except ValueError:
        return None
    return parsed if parsed.tzinfo else parsed.replace(tzinfo=timezone.utc)


LEVEL_ORDER = {"ok": 0, "running": 1, "warn": 2, "error": 3}


def worst_level(levels: list[str]) -> str:
    worst = "ok"
    for level in levels:
        if LEVEL_ORDER.get(level, 0) > LEVEL_ORDER.get(worst, 0):
            worst = level
    return worst
