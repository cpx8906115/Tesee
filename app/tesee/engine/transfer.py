"""转存编排：选盘、离线配额、幂等核对、记录台账、失败分类通知。

幂等：transfers 表已有同 share_url+pan 的 ok 记录 → 直接返回「已转存过」，
不重复调用网盘。

失败重试队列（选型：tesee_transfers 加 retry_count/next_retry_at 两列，
不另建表——重试对象就是转存记录本身，同行更新可完整保留审计轨迹）：
- 可自动重试的失败（status=failed，多为网络/限流）按指数退避排定
  next_retry_at = now + min(base * 2^retry_count, cap)；
  needs_login/needs_manual/invalid_link 需人工介入或链接已死，不自动重试；
- 上限 transfer_retry_max（默认 3，0=不自动重试）；到期由调度线程
  process_retry_queue 执行，转存页也可手动重试（手动不受上限约束）；
- 解锁成功但转存失败时，重试凭 unlock_log 的既有链接转存，
  本引擎不调用解锁，天然幂等不重复扣分。
"""
from __future__ import annotations

import inspect
import logging
import re
import time
from datetime import datetime
from types import SimpleNamespace
from typing import Any

log = logging.getLogger(__name__)

try:
    from ..errors import ClientError  # type: ignore
except Exception:  # pragma: no cover
    class ClientError(Exception):  # type: ignore
        def __init__(self, message: str = "", kind: str = "unknown", **_kw: Any):
            super().__init__(message or kind)
            self.kind = kind
            self.category = kind
            self.message = message or kind

try:
    from ..clients.common import TransferResult  # type: ignore
except Exception:  # pragma: no cover
    from dataclasses import dataclass

    @dataclass
    class TransferResult:  # type: ignore
        ok: bool = False
        status: str = ""
        detail: str = ""
        error: str = ""
        target_dir: str = ""


def make_error(kind: str, message: str) -> Exception:
    """构造 ClientError（核心签名：ClientError(message, kind=...)）。"""
    try:
        return ClientError(message, kind=kind)  # type: ignore[operator]
    except TypeError:
        err = ClientError(message)  # type: ignore[operator]
        try:
            err.kind = kind  # type: ignore[attr-defined]
        except Exception:
            pass
        return err


def error_kind(err: BaseException) -> str:
    for attr in ("kind", "category", "code", "error_type"):
        val = getattr(err, attr, None)
        if isinstance(val, str) and val:
            return val
    return "network"


try:
    from .links import ShareLink, parse_share_links, detect_pan  # type: ignore
except Exception:  # pragma: no cover
    from ..clients.radar import ShareLink, parse_share_links  # type: ignore

    def detect_pan(url: str) -> str:  # type: ignore
        links = parse_share_links(url or "")
        return getattr(links[0], "pan", "") if links else ""


PAN_LABELS = {"guangya": "光鸭", "p115": "115", "p123": "123"}
_PAN_ALIASES = {"115": "p115", "123": "p123", "guangya": "guangya", "p115": "p115", "p123": "p123"}

STATUS_TEXT = {
    "ok": "转存成功",
    "exists": "已转存过",
    "auth": "需重登",
    "needs_login": "需重登",
    "manual": "需验证码",
    "captcha": "需验证码",
    "needs_manual": "需验证码",
    "invalid": "链接失效",
    "invalid_link": "链接失效",
    "throttle": "限流",
    "network": "网络错误",
    "quota": "离线配额已满",
    "not_implemented": "接口未实现",
    "not_configured": "未配置",
    "failed": "转存失败",
    "unknown": "转存失败",
}

# 客户端错误 kind → transfers/TransferResult 状态词表（Web UI 徽标词表）
_KIND_TO_STATUS = {
    "auth": "needs_login",
    "manual": "needs_manual",
    "invalid": "invalid_link",
    "throttle": "failed",
    "network": "failed",
    "not_configured": "failed",
    "not_implemented": "failed",
    "unknown": "failed",
}


def transfer_status(kind: str) -> str:
    return _KIND_TO_STATUS.get(str(kind or "").lower(), "failed")


def normalize_pan(pan: Any) -> str:
    return _PAN_ALIASES.get(str(pan or "").strip().lower(), str(pan or "").strip().lower())


def classify_error(err: BaseException) -> str:
    """把客户端异常归类为核心错误 kind（app.errors.ERROR_KINDS 词表）。"""
    kind = error_kind(err).lower()
    msg = str(err).lower()
    if kind in ("not_implemented", "notimplemented"):
        return "not_implemented"
    if kind in ("not_configured", "notconfigured"):
        return "not_configured"
    if kind in ("manual", "captcha") or any(
        s in msg for s in ("验证码", "captcha", "滑块", "人机验证", "安全验证", "风控", "扫码")
    ):
        return "manual"
    if kind in ("auth", "unauthorized", "login") or any(
        s in msg for s in ("登录", "重登", "未登录", "token", "cookie", "401", "403")
    ):
        return "auth"
    if kind in ("throttle", "rate_limit", "ratelimit", "quota") or any(
        s in msg for s in ("429", "限流", "频繁", "配额", "quota", "稍后再试")
    ):
        return "throttle"
    if kind in ("invalid", "not_found") or any(s in msg for s in ("失效", "不存在", "已删除", "invalid")):
        return "invalid"
    if kind in ("network", "timeout"):
        return "network"
    return kind if kind in ("auth", "throttle", "invalid", "network", "manual") else "unknown"


# ---------------------------------------------------------------------------
# 通用小工具
# ---------------------------------------------------------------------------
def _setting(settings: Any, key: str, default: Any = None) -> Any:
    if settings is None:
        return default
    for method in ("get", "get_str", "get_value", "get_secret"):
        fn = getattr(settings, method, None)
        if not callable(fn):
            continue
        try:
            val = fn(key, default)
        except TypeError:
            try:
                val = fn(key)
            except Exception:
                continue
        except Exception:
            continue
        return default if val is None else val
    if isinstance(settings, dict):
        return settings.get(key, default)
    return getattr(settings, key, default)


def _setting_raw(settings: Any, key: str) -> Any:
    """读取设置原值；未配置返回 None（SettingsStore 的核心默认值会被读到）。"""
    val = _setting(settings, key, "")
    return None if val in (None, "") else val


def _setting_int(settings: Any, key: str, default: int) -> int:
    raw = _setting_raw(settings, key)
    if raw is None:
        return default
    try:
        return int(float(raw))
    except (TypeError, ValueError):
        return default


def _setting_int_any(settings: Any, keys: tuple[str, ...], default: int) -> int:
    for key in keys:
        raw = _setting_raw(settings, key)
        if raw is not None:
            try:
                return int(float(raw))
            except (TypeError, ValueError):
                continue
    return default


def _setting_bool(settings: Any, key: str, default: bool = True) -> bool:
    raw = _setting_raw(settings, key)
    if raw is None:
        return default
    if isinstance(raw, bool):
        return raw
    if isinstance(raw, (int, float)):
        return bool(raw)
    return str(raw).strip().lower() in ("1", "true", "yes", "on", "y", "是", "开")


def _g(obj: Any, *names: str, default: Any = None) -> Any:
    for name in names:
        if isinstance(obj, dict) and obj.get(name) not in (None, ""):
            return obj[name]
        val = getattr(obj, name, None)
        if val not in (None, ""):
            return val
    return default


async def _await_maybe(value: Any) -> Any:
    if inspect.isawaitable(value):
        return await value
    return value


def _load_models():
    try:
        from .. import models  # type: ignore

        return models
    except Exception:
        return None


def _now_iso() -> str:
    return datetime.now().strftime("%Y-%m-%d %H:%M:%S")


def _utc_now_iso(moment: datetime | None = None) -> str:
    """与 db.now_iso 同格式的 UTC ISO（重试时间字符串可直接比较）。"""
    from datetime import timezone

    moment = moment or datetime.now(timezone.utc)
    if moment.tzinfo is None:
        moment = moment.replace(tzinfo=timezone.utc)
    return moment.astimezone(timezone.utc).isoformat(timespec="seconds")


#: 可自动重试的转存状态（网络/限流归一为 failed；需登录/验证码/链接失效不重试）
RETRYABLE_STATUSES = ("failed",)


def retry_backoff_seconds(retry_count: int, base_sec: int = 60, cap_sec: int = 3600) -> int:
    """指数退避：第 n 次重试前等待 base * 2^n 秒，封顶 cap。"""
    base = max(1, int(base_sec or 60))
    cap = max(base, int(cap_sec or 3600))
    return min(cap, base * (2 ** max(0, int(retry_count or 0))))


def _ts_epoch(ts: Any) -> float:
    if isinstance(ts, (int, float)):
        return float(ts)
    if isinstance(ts, str):
        s = ts.strip()
        if not s:
            return 0.0
        try:
            return float(s)
        except ValueError:
            pass
        try:
            return datetime.fromisoformat(s.replace("Z", "+00:00")).timestamp()
        except ValueError:
            pass
        for fmt in ("%Y-%m-%d %H:%M:%S", "%Y-%m-%dT%H:%M:%S", "%Y-%m-%d"):
            try:
                return datetime.strptime(s[:19], fmt).timestamp()
            except ValueError:
                continue
    return 0.0


def _today_start_epoch() -> float:
    # 全库时间格式为 UTC ISO（db.now_iso），「今日」按 UTC 日界对齐
    from datetime import timezone

    return datetime.now(timezone.utc).replace(hour=0, minute=0, second=0, microsecond=0).timestamp()


def _make_result(
    ok: bool, status: str, message: str, pan: str = "", detail: str = "", target_dir: str = ""
) -> Any:
    detail = detail or (message if ok else "")
    error = "" if ok else message
    kwargs = {
        "ok": ok, "status": status, "detail": detail, "error": error,
        "target_dir": target_dir, "message": message, "pan": pan,
    }
    fields = getattr(TransferResult, "__dataclass_fields__", None)
    if fields:
        try:
            return TransferResult(**{k: v for k, v in kwargs.items() if k in fields})  # type: ignore[operator]
        except Exception:
            pass
    try:
        return TransferResult(**kwargs)  # type: ignore[operator]
    except TypeError:
        return SimpleNamespace(**kwargs)


def _result_ok(result: Any) -> bool:
    if result is None:
        return False
    if isinstance(result, bool):
        return result
    ok = _g(result, "ok", "success")
    if ok is not None:
        return bool(ok)
    status = str(_g(result, "status", default="") or "").lower()
    return status in ("ok", "success", "done")


def _result_message(result: Any, default: str = "") -> str:
    msg = _g(result, "message", "detail", "error", "msg")
    return str(msg) if msg else default


def _link_url(link: Any) -> str:
    if isinstance(link, str):
        return link
    return str(_g(link, "url", "href", "link", "share_url", "raw", default="") or "")


def _link_pan(link: Any) -> str:
    return normalize_pan(_g(link, "pan", "pan_type", "type", default="") or "")


def _link_code(link: Any) -> str:
    return str(_g(link, "code", "access_code", "password", "pwd", "extract_code", default="") or "")


def _normalize_link(link: Any) -> Any:
    """把 str/字典/对象统一成带 url/pan/code 的对象。"""
    if isinstance(link, str):
        text = link.strip()
        try:
            parsed = parse_share_links(text)  # type: ignore[arg-type]
        except Exception:
            parsed = []
        if parsed:
            return parsed[0]
        pan = ""
        try:
            pan = normalize_pan(detect_pan(text))  # type: ignore[operator]
        except Exception:
            pan = ""
        if text.lower().startswith("magnet:"):
            pan = "magnet"
        elif text.lower().startswith("ed2k://"):
            pan = "ed2k"
        return SimpleNamespace(url=text, pan=pan, pan_type=pan, code="", password="", raw=text)
    if isinstance(link, dict):
        return SimpleNamespace(
            url=_link_url(link), pan=_link_pan(link), pan_type=_link_pan(link),
            code=_link_code(link), password=_link_code(link), raw=_link_url(link),
        )
    return link


def _parse_links(text: str, hrefs: list[str] | None = None) -> list:
    try:
        return list(parse_share_links(text, hrefs or []) or [])  # type: ignore[arg-type]
    except TypeError:
        try:
            return list(parse_share_links(text) or [])  # type: ignore[arg-type]
        except Exception:
            return []
    except Exception:
        return []


# ---------------------------------------------------------------------------
# 转存引擎
# ---------------------------------------------------------------------------
class TransferEngine:
    def __init__(self, db: Any, settings: Any, clients: dict | None = None, notify: Any = None,
                 license_manager: Any = None):
        self.license_manager = license_manager
        self.db = db
        self.settings = settings
        self.clients: dict[str, Any] = {}
        for key, client in (clients or {}).items():
            self.clients[normalize_pan(key) or str(key)] = client
            self.clients[str(key)] = client
        self.notify = notify

    # -- 基础设施 --
    def _license_blocked(self) -> bool:
        """授权门控：subs 功能位未开通时转存停转。"""
        manager = self.license_manager
        return manager is not None and not manager.feature_allowed("subs")

    async def _notify(self, text: str):
        if self.notify is None:
            return
        # 转存事件开关（未单独设置时回落 tg_notify_enabled 总开关）
        try:
            from ...notify import tg_event_enabled

            enabled = tg_event_enabled(self.settings, "transfer")
        except Exception:
            enabled = _setting_bool(self.settings, "tg_notify_enabled", True)
        if not enabled:
            return
        try:
            await _await_maybe(self.notify(text))
        except Exception:
            log.exception("转存通知发送失败")

    def _client(self, pan: str) -> Any:
        return self.clients.get(pan) or self.clients.get(normalize_pan(pan))

    def _target_dir(self, pan: str, target_dir: str | None, offline: bool = False) -> str:
        if target_dir:
            return target_dir
        keys = []
        # 设置键用 p115 前缀，链接 pan 为 "115"，两者都要查。
        prefixes = [pan, "p115"] if pan in ("115", "p115") else [pan]
        if offline:
            keys += [f"{p}_offline_dir" for p in prefixes] + ["offline_dir"]
        for p in prefixes:
            keys += [f"{p}_target_dir", f"{p}_dir"]
        keys += ["target_dir"]
        for key in keys:
            val = _setting(self.settings, key, "")
            if val:
                val = str(val)
                # 旧版遗留默认目录名：115 根下无此目录，存量设置仍为
                # 遗留值时映射到当前配置的目标目录，避免误建文件夹。
                if pan in ("115", "p115") and val in ("MyHaven", "MyHaven/离线"):
                    return _setting(self.settings, "p115_target_dir", "") \
                        if _setting(self.settings, "p115_target_dir", "") \
                        not in ("", "MyHaven", "MyHaven/离线") else "Tesee"
                return val
        if pan in ("115", "p115"):
            return "Tesee"
        return ""

    def _query_transfers(self) -> list[dict]:
        if self.db is None:
            return []
        try:
            rows = self.db.query_all("SELECT * FROM tesee_transfers ORDER BY id DESC LIMIT 500") or []
        except Exception:
            log.exception("transfers 查询失败")
            return []
        out = []
        for row in rows:
            out.append(dict(row) if not isinstance(row, dict) else row)
        return out

    def _failure_already_notified(self, share_url: str, pan: str, status: str) -> bool:
        """同链接同网盘同失败状态是否已通知过（防死链接每轮重复发 TG）。

        以 tesee_transfers 台账为准（重启后仍生效）：已有同
        (share_url, pan, status) 记录即视为已通知；无 DB 时退回内存集合。
        状态不同（如先 failed 后 invalid_link）视为新情况，仍会通知。
        """
        if not share_url or not status:
            return False
        if self.db is not None:
            try:
                row = self.db.query_one(
                    "SELECT id FROM tesee_transfers WHERE share_url = ? AND pan = ? "
                    "AND status = ? ORDER BY id DESC",
                    (share_url, pan, status),
                )
                return row is not None
            except Exception:
                log.exception("转存失败通知去重查询失败")
                return False
        seen = getattr(self, "_notified_failures", None)
        if seen is None:
            seen = self._notified_failures = set()
        key = (share_url, pan, status)
        if key in seen:
            return True
        seen.add(key)
        return False

    def _find_ok_transfer(self, share_url: str, pan: str) -> dict | None:
        if self.db is None or not share_url:
            return None
        try:
            row = self.db.query_one(
                "SELECT * FROM tesee_transfers WHERE share_url = ? AND pan = ? "
                "AND status IN ('ok', 'exists') ORDER BY id DESC",
                (share_url, pan),
            )
            if row is not None:
                return dict(row) if not isinstance(row, dict) else row
        except Exception:
            log.exception("幂等核对查询失败")
        return None

    def count_today_offline(self) -> int:
        start = _today_start_epoch()
        count = 0
        for row in self._query_transfers():
            url = str(row.get("share_url") or "")
            if not (url.lower().startswith("magnet:") or url.lower().startswith("ed2k://")):
                continue
            if _ts_epoch(row.get("ts")) >= start and str(row.get("status") or "") == "ok":
                count += 1
        return count

    # -- 重试队列 --
    def _retry_max(self) -> int:
        return max(0, _setting_int(self.settings, "transfer_retry_max", 3))

    def _next_retry_at(self, status: str, retry_count: int, now: datetime | None = None) -> str:
        """失败记录的下次自动重试时刻；不可重试/已达上限返回空串。"""
        if str(status or "").lower() not in RETRYABLE_STATUSES:
            return ""
        if self._retry_max() <= 0 or int(retry_count or 0) >= self._retry_max():
            return ""
        from datetime import timedelta, timezone

        moment = now or datetime.now(timezone.utc)
        delay = retry_backoff_seconds(
            retry_count,
            _setting_int(self.settings, "transfer_retry_base_sec", 60),
            _setting_int(self.settings, "transfer_retry_max_delay_sec", 3600),
        )
        return _utc_now_iso(moment + timedelta(seconds=delay))

    def _record_transfer(
        self,
        pan: str,
        share_url: str,
        target_dir: str,
        status: str,
        error: str = "",
        detail: str = "",
        unlock_id: Any = None,
        retry_count: int = 0,
    ) -> Any:
        next_retry_at = self._next_retry_at(status, retry_count)
        models = _load_models()
        if models is not None:
            fn = getattr(models, "add_transfer", None)
            if callable(fn):
                try:
                    return fn(
                        self.db, unlock_id=unlock_id, pan=pan, share_url=share_url,
                        target_dir=target_dir, status=status, error=error, detail=detail,
                        retry_count=int(retry_count or 0), next_retry_at=next_retry_at,
                    )
                except TypeError:
                    try:
                        return fn(
                            self.db, unlock_id=unlock_id, pan=pan, share_url=share_url,
                            target_dir=target_dir, status=status, error=error, detail=detail,
                        )
                    except Exception:
                        log.exception("models.add_transfer 失败，退回 SQL")
                except Exception:
                    log.exception("models.add_transfer 失败，退回 SQL")
        if self.db is not None:
            try:
                return self.db.insert(
                    "tesee_transfers",
                    {"ts": _utc_now_iso(), "unlock_id": unlock_id, "pan": pan,
                     "share_url": share_url, "target_dir": target_dir,
                     "status": status, "error": error, "detail": detail,
                     "retry_count": int(retry_count or 0), "next_retry_at": next_retry_at},
                )
            except Exception:
                log.exception("transfers 写入失败")
        return None

    def _update_transfer_row(self, transfer_id: Any, **fields: Any) -> None:
        models = _load_models()
        if models is not None and self.db is not None:
            fn = getattr(models, "update_transfer", None)
            if callable(fn):
                try:
                    fn(self.db, int(transfer_id), **fields)
                    return
                except Exception:
                    log.exception("models.update_transfer 失败，退回 SQL")
        if self.db is None or transfer_id is None:
            return
        allowed = {"status", "error", "detail", "retry_count", "next_retry_at", "ts",
                   "pan", "share_url", "target_dir", "unlock_id"}
        clean = {k: v for k, v in fields.items() if k in allowed}
        if not clean:
            return
        sets = [f"{k} = ?" for k in clean]
        try:
            self.db.execute(
                f"UPDATE tesee_transfers SET {', '.join(sets)} WHERE id = ?",
                (*clean.values(), transfer_id),
            )
        except Exception:
            log.exception("transfers 更新失败")

    def _get_transfer_row(self, transfer_id: Any) -> dict | None:
        if self.db is None or transfer_id is None:
            return None
        try:
            row = self.db.query_one("SELECT * FROM tesee_transfers WHERE id = ?", (transfer_id,))
        except Exception:
            log.exception("transfers 查询失败")
            return None
        return dict(row) if row is not None and not isinstance(row, dict) else row

    # -- 客户端调用（签名容错） --
    async def _call_transfer_share(self, client: Any, link: Any, target_dir: str) -> Any:
        url, code = _link_url(link), _link_code(link)
        fn = getattr(client, "transfer_share", None)
        if not callable(fn):
            raise make_error("not_implemented", "客户端未实现 transfer_share")
        attempts = [
            ((link,), {"target_dir": target_dir}),
            ((url, code), {"target_dir": target_dir}),
            ((url,), {"code": code, "target_dir": target_dir}),
            ((url, code, target_dir), {}),
            ((link, target_dir), {}),
            ((url,), {}),
        ]
        last_type_err: Exception | None = None
        for args, kwargs in attempts:
            try:
                return await _await_maybe(fn(*args, **kwargs))
            except TypeError as exc:
                last_type_err = exc
                continue
        raise make_error("unknown", f"transfer_share 签名不兼容：{last_type_err}")

    async def _call_offline(self, client: Any, pan: str, url: str, target_dir: str) -> Any:
        fn = None
        for name in ("offline_add", "cloud_add", "add_offline", "offline"):
            fn = getattr(client, name, None)
            if callable(fn):
                break
        if not callable(fn):
            raise make_error("not_implemented", f"{PAN_LABELS.get(pan, pan)} 未实现离线下载")
        attempts = [
            ((url,), {"target_dir": target_dir}),
            ((url, target_dir), {}),
            ((url,), {}),
        ]
        last_type_err: Exception | None = None
        for args, kwargs in attempts:
            try:
                return await _await_maybe(fn(*args, **kwargs))
            except TypeError as exc:
                last_type_err = exc
                continue
        raise make_error("unknown", f"离线下载签名不兼容：{last_type_err}")

    # -- 主入口 --
    async def transfer_link(
        self,
        link: Any,
        target_pan: str | None = None,
        target_dir: str | None = None,
        sub: Any = None,
        source: str = "manual",
        unlock_id: Any = None,
        notify: bool = True,
    ) -> Any:
        # notify=False 时不发引擎 TG 通知（TG 收链接机器人自带回复，
        # 避免同一结果发两条）
        if self._license_blocked():
            raise ClientError("授权未激活或已过期，转存已锁定", kind="license")
        link = _normalize_link(link)
        url = _link_url(link)
        link_pan = _link_pan(link)
        is_offline_link = link_pan in ("magnet", "ed2k") or url.lower().startswith(("magnet:", "ed2k://"))
        title = str(_g(sub, "title", default="") or "") if sub is not None else ""

        if not url:
            return _make_result(False, "invalid_link", "链接为空", detail="链接为空")

        if is_offline_link:
            pan = normalize_pan(target_pan) if target_pan else normalize_pan(_setting(self.settings, "offline_pan", "p115"))
            if pan not in ("p115", "guangya"):
                pan = "p115"
            daily_max = _setting_int_any(
                self.settings, ("p115_offline_daily_max", "offline_daily_max"), 20
            )
            if daily_max > 0 and self.count_today_offline() >= daily_max:
                msg = f"今日离线下载已达上限（{daily_max}）"
                self._record_transfer(pan, url, self._target_dir(pan, target_dir, offline=True),
                                      "failed", msg, source, unlock_id)
                await self._notify(f"⚠️ 离线下载未执行（限流）：{msg}。{title}".strip()) if notify else None
                return _make_result(False, "failed", msg, pan=pan, detail=msg)
        else:
            pan = normalize_pan(target_pan) if target_pan else link_pan
            if not pan:
                try:
                    pan = normalize_pan(detect_pan(url))  # type: ignore[operator]
                except Exception:
                    pan = ""
            if pan not in ("guangya", "p115", "p123"):
                msg = f"不支持的网盘链接：{url[:80]}"
                self._record_transfer(pan or "unknown", url, target_dir or "", "invalid_link", msg, source, unlock_id)
                return _make_result(False, "invalid_link", msg, pan=pan, detail=msg)

        dest_dir = self._target_dir(pan, target_dir, offline=is_offline_link)

        existing = self._find_ok_transfer(url, pan)
        if existing is not None:
            return _make_result(True, "exists", "已转存过", pan=pan, detail="已转存过", target_dir=dest_dir)

        client = self._client(pan)
        label = PAN_LABELS.get(pan, pan)
        if client is None:
            msg = f"未配置{label}客户端"
            already = self._failure_already_notified(url, pan, "failed")
            self._record_transfer(pan, url, dest_dir, "failed", msg, source, unlock_id)
            if not already:
                await self._notify(f"❌ 转存失败（未配置）：{msg}。{title}".strip()) if notify else None
            return _make_result(False, "failed", msg, pan=pan, detail=msg, target_dir=dest_dir)

        ok, status, msg = await self._attempt_transfer(pan, link, dest_dir, is_offline_link)
        if ok:
            self._record_transfer(pan, url, dest_dir, status, "", msg, unlock_id)
            await self._notify(f"✅ 已转存到{label}：{title or url[:60]}".strip()) if notify else None
            return _make_result(True, status, msg, pan=pan, detail=msg, target_dir=dest_dir)
        # 同一链接同一失败状态只通知一次（死链接不再每轮刷屏）
        already = self._failure_already_notified(url, pan, status)
        self._record_transfer(pan, url, dest_dir, status, msg, source, unlock_id)
        if not already:
            await self._notify(f"❌ 转存失败（{STATUS_TEXT.get(status, status)}）：{title or url[:60]} {msg}".strip()) if notify else None
        return _make_result(False, status, msg, pan=pan, detail=msg, target_dir=dest_dir)

    async def _attempt_transfer(
        self, pan: str, link: Any, dest_dir: str, is_offline_link: bool
    ) -> tuple[bool, str, str]:
        """执行一次转存尝试（只调网盘客户端，不写台账/不通知）。

        返回 (ok, status, message)；status 与 transfers 词表一致。
        transfer_link 与 retry_transfer 共用，保证重试路径与首转一致。
        """
        client = self._client(pan)
        label = PAN_LABELS.get(pan, pan)
        if client is None:
            return False, "failed", f"未配置{label}客户端"
        delay = _setting_int(self.settings, "transfer_delay_sec", 0)
        if delay > 0:
            import asyncio

            await asyncio.sleep(min(delay, 120))
        try:
            if is_offline_link:
                result = await self._call_offline(client, pan, _link_url(link), dest_dir)
            else:
                result = await self._call_transfer_share(client, link, dest_dir)
        except Exception as exc:
            kind = classify_error(exc)
            return False, transfer_status(kind), str(getattr(exc, "message", "") or exc)[:300]
        if _result_ok(result):
            detail = _result_message(result, "转存成功")
            status = str(_g(result, "status", default="ok") or "ok").lower()
            if status not in ("ok", "exists"):
                status = "ok"
            return True, status, detail
        raw_status = str(_g(result, "status", default="") or "").lower()
        if raw_status in ("ok", "exists", "failed", "pending", "needs_login", "needs_manual", "invalid_link"):
            status = raw_status if raw_status not in ("ok", "exists") else "failed"
        else:
            status = transfer_status(
                classify_error(make_error(raw_status or "unknown", _result_message(result)))
            )
        return False, status, _result_message(result, "转存失败")

    # -- 重试队列执行 --
    async def retry_transfer(
        self, transfer_id: Any, *, force: bool = False, now: datetime | None = None
    ) -> Any:
        """重试一条失败转存（同行更新 retry_count/next_retry_at）。

        幂等：unlock_id 指向成功解锁时凭 unlock_log 链接转存，
        不调用解锁（不重复扣分）；同链接已有 ok 记录时直接标记 exists。
        ``force=True`` 为手动重试，不受 transfer_retry_max 约束。
        """
        row = self._get_transfer_row(transfer_id)
        if row is None:
            return _make_result(False, "failed", "转存记录不存在", detail="转存记录不存在")
        status = str(row.get("status") or "").lower()
        pan = normalize_pan(row.get("pan") or "") or "guangya"
        dest_dir = str(row.get("target_dir") or "")
        url = str(row.get("share_url") or "")
        unlock_id = row.get("unlock_id")
        if status in ("ok", "exists"):
            return _make_result(True, "exists", "已转存过", pan=pan, detail="已转存过",
                                target_dir=dest_dir)
        retry_count = 0
        try:
            retry_count = int(row.get("retry_count") or 0)
        except (TypeError, ValueError):
            retry_count = 0
        if not force and retry_count >= self._retry_max():
            return _make_result(False, "failed", "已达重试上限", pan=pan,
                                detail="已达重试上限", target_dir=dest_dir)
        # 解锁幂等：凭 unlock_log 既有链接重试，绝不重新解锁
        if unlock_id:
            models = _load_models()
            unlock = None
            if models is not None:
                fn = getattr(models, "get_unlock_log", None)
                if callable(fn):
                    try:
                        unlock = fn(self.db, int(unlock_id))
                    except Exception:
                        unlock = None
            if unlock is None and self.db is not None:
                try:
                    urow = self.db.query_one(
                        "SELECT * FROM tesee_unlock_log WHERE id = ?", (unlock_id,))
                    unlock = dict(urow) if urow is not None and not isinstance(urow, dict) else urow
                except Exception:
                    unlock = None
            if unlock is not None and str(_g(unlock, "status", default="") or "") == "ok":
                link_url = str(_g(unlock, "link", default="") or "")
                if link_url:
                    url = link_url
        existing = self._find_ok_transfer(url, pan)
        if existing is not None and int(existing.get("id") or 0) != int(transfer_id):
            self._update_transfer_row(
                transfer_id, status="exists", error="", detail="已转存过",
                next_retry_at="", ts=_utc_now_iso(now),
            )
            return _make_result(True, "exists", "已转存过", pan=pan, detail="已转存过",
                                target_dir=dest_dir)
        link = _normalize_link(url)
        is_offline_link = _link_pan(link) in ("magnet", "ed2k") or url.lower().startswith(
            ("magnet:", "ed2k://"))
        new_count = retry_count + 1
        ok, new_status, msg = await self._attempt_transfer(pan, link, dest_dir, is_offline_link)
        if ok:
            self._update_transfer_row(
                transfer_id, status=new_status, error="", detail=msg,
                retry_count=new_count, next_retry_at="", ts=_utc_now_iso(now),
            )
            await self._notify(f"✅ 转存重试成功（第 {new_count} 次）：{url[:60]}")
            return _make_result(True, new_status, msg, pan=pan, detail=msg, target_dir=dest_dir)
        next_retry_at = self._next_retry_at(new_status, new_count, now=now)
        # 已以同一状态耗尽过重试的行（手动 force 反复重试）不再重复通知
        already_exhausted = (
            str(row.get("status") or "") == new_status
            and not str(row.get("next_retry_at") or "")
        )
        self._update_transfer_row(
            transfer_id, status=new_status, error=msg, detail="retry",
            retry_count=new_count, next_retry_at=next_retry_at, ts=_utc_now_iso(now),
        )
        if not next_retry_at and not already_exhausted:
            await self._notify(
                f"❌ 转存重试仍失败（{STATUS_TEXT.get(new_status, new_status)}）：{url[:60]} {msg}"
            )
        return _make_result(False, new_status, msg, pan=pan, detail=msg, target_dir=dest_dir)

    async def process_retry_queue(self, now: datetime | None = None) -> dict:
        """执行到期重试（调度线程调用）；返回 {checked,succeeded,failed}。"""
        summary = {"checked": 0, "succeeded": 0, "failed": 0}
        if self._license_blocked():
            return summary
        if self.db is None:
            return summary
        now_text = _utc_now_iso(now)
        due: list[Any] = []
        models = _load_models()
        if models is not None:
            fn = getattr(models, "list_due_retries", None)
            if callable(fn):
                try:
                    due = list(fn(self.db, now_text, self._retry_max()) or [])
                except Exception:
                    log.exception("models.list_due_retries 失败，退回 SQL")
        if not due:
            rows = []
            try:
                rows = self.db.query_all(
                    "SELECT * FROM tesee_transfers WHERE status='failed' AND retry_count < ? "
                    "AND next_retry_at <> '' AND next_retry_at <= ? ORDER BY next_retry_at, id LIMIT 50",
                    (self._retry_max(), now_text),
                ) or []
            except Exception:
                log.exception("重试队列查询失败")
            due = rows
        for item in due:
            transfer_id = _g(item, "id")
            if transfer_id is None:
                continue
            summary["checked"] += 1
            try:
                result = await self.retry_transfer(transfer_id, now=now)
            except Exception:
                log.exception("转存重试异常 id=%s", transfer_id)
                summary["failed"] += 1
                continue
            if _result_ok(result) or str(_g(result, "status", default="") or "") in ("ok", "exists"):
                summary["succeeded"] += 1
            else:
                summary["failed"] += 1
        return summary

    async def transfer_candidate(self, candidate: Any, sub: Any = None, rule: Any = None) -> Any:
        link = _g(candidate, "link", "share_link", "url", "href")
        if link is None:
            return _make_result(False, "invalid_link", "候选资源缺少链接")
        access_code = str(_g(candidate, "access_code", "code", default="") or "")
        if access_code and isinstance(link, str):
            pan0 = normalize_pan(_g(candidate, "pan_type", "pan", default="") or "")
            link = SimpleNamespace(
                url=link, pan=pan0, pan_type=pan0, code=access_code,
                access_code=access_code, password=access_code, raw=link,
            )
        target_pan = None
        rule_pans = str(_g(rule, "pans", default="") or "") if rule is not None else ""
        if rule_pans:
            first = re.split(r"[,，\s]+", rule_pans.strip())[0]
            if first:
                target_pan = normalize_pan(first)
        if not target_pan and sub is not None:
            pref = _g(sub, "pan_pref", "pan")
            if pref:
                target_pan = normalize_pan(pref)
        cand_pan = _link_pan(_normalize_link(link)) or normalize_pan(_g(candidate, "pan_type", "pan", default="") or "")
        # 分享链接只能转存到其所属网盘；规则/订阅偏好仅对磁力等离线链接选盘有意义
        if cand_pan in ("guangya", "p115", "p123"):
            target_pan = cand_pan
        return await self.transfer_link(
            link,
            target_pan=target_pan,
            sub=sub,
            source=str(_g(candidate, "source", default="tesee_subs") or "tesee_subs"),
            unlock_id=_g(candidate, "unlock_id"),
        )
