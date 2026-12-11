"""签到编排：聚影签到 + HDHaven 签到 + 115 签到（枫叶，可关）。

结果写 checkin_log 并 TG 通知汇总。今日已有 ok 记录时跳过（force 可重跑）。
"""
from __future__ import annotations

import inspect
import logging
from datetime import datetime
from typing import Any

log = logging.getLogger(__name__)

from .transfer import classify_error, normalize_pan  # noqa: E402


def _setting(settings: Any, key: str, default: Any = None) -> Any:
    if settings is None:
        return default
    for method in ("get", "get_str", "get_value"):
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


def _today() -> str:
    # 与 db.today_str() 对齐：UTC 日期（签到去重口径）
    from datetime import timezone

    return datetime.now(timezone.utc).date().isoformat()


SITE_LABELS = {"jying": "聚影", "hdhaven": "HDHaven", "re0": "影巢", "p115": "115"}
SITES = ("jying", "hdhaven", "re0", "p115")
SITE_POINT_UNITS = {"p115": "枫叶"}


class CheckinEngine:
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

    async def _notify(self, text: str):
        if self.notify is None:
            return
        # 签到事件开关（未单独设置时回落 tg_notify_enabled 总开关）
        try:
            from ...notify import tg_event_enabled

            enabled = tg_event_enabled(self.settings, "checkin")
        except Exception:
            raw = _setting(self.settings, "tg_notify_enabled", "")
            enabled = str(raw).strip().lower() not in ("0", "false", "no", "off")
        if not enabled:
            return
        try:
            await _await_maybe(self.notify(text))
        except Exception:
            log.exception("签到通知发送失败")

    def _client(self, name: str) -> Any:
        return self.clients.get(name)

    def _p115_enabled(self) -> bool:
        raw = _setting(self.settings, "p115_checkin_enabled", "1")
        return str(raw).strip().lower() not in ("0", "false", "no", "off", "")

    def _re0_enabled(self) -> bool:
        raw = _setting(self.settings, "re0_checkin_enabled", "1")
        return str(raw).strip().lower() not in ("0", "false", "no", "off", "")

    def _re0_bound(self) -> bool:
        username = str(_setting(self.settings, "re0_username", "") or "").strip()
        password = ""
        getter = getattr(self.settings, "get_secret", None)
        if callable(getter):
            try:
                password = str(getter("re0_password", "") or "")
            except Exception:
                password = ""
        if not password:
            password = str(_setting(self.settings, "re0_password", "") or "")
        return bool(username and password)

    async def checkin_site(self, site: str, force: bool = False) -> dict:
        """单站签到（签到页「立即签到」用）；115 关闭时返回 skipped。"""
        if site == "p115" and not self._p115_enabled():
            return {"site": site, "ok": False, "skipped": True,
                    "message": "115 自动签到已关闭", "points": None, "total": None}
        if site == "re0" and not self._re0_enabled():
            return {"site": site, "ok": False, "skipped": True,
                    "message": "影巢自动签到已关闭", "points": None, "total": None}
        if site == "re0" and not self._re0_bound():
            return {"site": site, "ok": False, "skipped": True,
                    "message": "尚未绑定影巢账号", "points": None, "total": None}
        return await self._do_checkin(site, force)

    def _today_row(self, site: str) -> dict | None:
        if self.db is None:
            return None
        try:
            row = self.db.query_one(
                "SELECT * FROM tesee_checkin_log WHERE site = ? AND day = ? ORDER BY id DESC",
                (site, _today()),
            )
        except Exception:
            log.exception("checkin_log 查询失败")
            return None
        return dict(row) if row is not None and not isinstance(row, dict) else row

    def _record(self, site: str, ok: bool, points: Any, message: str, total: Any = None) -> Any:
        try:
            points_i = int(float(points)) if points is not None else 0
        except (TypeError, ValueError):
            points_i = 0
        try:
            total_i = int(float(total)) if total is not None else 0
        except (TypeError, ValueError):
            total_i = 0
        models = _load_models()
        if models is not None and self.db is not None:
            fn = getattr(models, "add_checkin", None)
            if callable(fn):
                try:
                    return fn(
                        self.db, site=site, day=_today(), ok=bool(ok),
                        points=points_i, message=message, total=total_i,
                    )
                except Exception:
                    log.exception("models.add_checkin 失败，退回 SQL")
        if self.db is not None:
            try:
                return self.db.insert(
                    "tesee_checkin_log",
                    {"site": site, "day": _today(), "ts": _now_iso(),
                     "ok": 1 if ok else 0, "points": points_i,
                     "message": message, "total": total_i},
                )
            except Exception:
                log.exception("checkin_log 写入失败")
        return None

    async def _do_checkin(self, site: str, force: bool) -> dict:
        label = SITE_LABELS.get(site, site)
        existing = self._today_row(site)
        if existing is not None and not force:
            if int(existing.get("ok") or 0):
                return {"site": site, "ok": True, "skipped": True,
                        "message": "今日已签到", "points": existing.get("points"),
                        "total": existing.get("total")}
            if site == "hdhaven":
                # 待映射状态每日只记一条，避免刷屏
                return {"site": site, "ok": False, "skipped": True,
                        "message": str(existing.get("message") or "待接口映射"),
                        "points": None, "total": None}

        client = self._client(site)
        if client is None:
            msg = f"未配置{label}客户端"
            if site == "re0":
                return {"site": site, "ok": False, "skipped": True, "message": "尚未绑定影巢账号", "points": None, "total": None}
            self._record(site, False, None, msg)
            return {"site": site, "ok": False, "skipped": False, "message": msg, "points": None, "total": None}

        fn = getattr(client, "checkin", None)
        if not callable(fn):
            msg = "待接口映射" if site == "hdhaven" else f"{label}未实现签到"
            self._record(site, False, None, msg)
            return {"site": site, "ok": False, "skipped": False, "message": msg, "points": None, "total": None}

        try:
            result = await _await_maybe(fn())
        except Exception as exc:
            status = classify_error(exc)
            if site == "re0" and status == "not_configured":
                return {"site": site, "ok": False, "skipped": True, "message": "尚未绑定影巢账号", "points": None, "total": None}
            if status == "not_implemented":
                msg = "待接口映射" if site == "hdhaven" else "接口未实现"
                if existing is None or force:
                    self._record(site, False, None, msg)
                log.info("%s 签到接口待映射，跳过", label)
                return {"site": site, "ok": False, "skipped": True, "message": msg, "points": None, "total": None}
            msg = str(exc)[:200]
            self._record(site, False, None, msg)
            return {"site": site, "ok": False, "skipped": False, "message": msg, "points": None, "total": None}

        ok_val = _g(result, "ok", "success")
        ok = bool(ok_val) if ok_val is not None else True
        points = _g(result, "points", "gained", "bonus")
        total = _g(result, "total", "balance", "points_total")
        message = str(_g(result, "message", "msg", default="签到成功" if ok else "签到失败") or "")
        try:
            points = int(float(points)) if points is not None else None
        except (TypeError, ValueError):
            points = None
        try:
            total = int(float(total)) if total is not None else None
        except (TypeError, ValueError):
            total = None
        self._record(site, ok, points, message, total)
        return {"site": site, "ok": ok, "skipped": False, "message": message, "points": points, "total": total}

    async def run_once(self, force: bool = False) -> dict:
        # 授权门控：subs 功能位未开通时签到停转
        manager = self.license_manager
        if manager is not None and not manager.feature_allowed("subs"):
            return {
                site: {"site": site, "ok": False, "skipped": True,
                       "message": "授权未激活或已过期，签到已暂停",
                       "points": None, "total": None}
                for site in SITES
            }
        results: dict[str, dict] = {}
        for site in SITES:
            if site == "p115" and not self._p115_enabled():
                results[site] = {"site": site, "ok": False, "skipped": True,
                                 "message": "115 自动签到已关闭",
                                 "points": None, "total": None}
                continue
            if site == "re0" and not self._re0_enabled():
                results[site] = {"site": site, "ok": False, "skipped": True,
                                 "message": "影巢自动签到已关闭",
                                 "points": None, "total": None}
                continue
            if site == "re0" and not self._re0_bound():
                results[site] = {"site": site, "ok": False, "skipped": True,
                                 "message": "尚未绑定影巢账号",
                                 "points": None, "total": None}
                continue
            try:
                results[site] = await self._do_checkin(site, force)
            except Exception as exc:
                log.exception("签到异常 %s", site)
                results[site] = {"site": site, "ok": False, "skipped": False,
                                 "message": str(exc)[:200], "points": None, "total": None}

        lines = ["📋 每日签到"]
        for site in SITES:
            r = results[site]
            if site == "p115" and r.get("message") == "115 自动签到已关闭":
                continue  # 关闭时不打扰
            if site == "re0" and r.get("message") in ("影巢自动签到已关闭", "尚未绑定影巢账号"):
                continue  # 关闭/未绑定时不打扰
            label = SITE_LABELS.get(site, site)
            unit = SITE_POINT_UNITS.get(site, "积分")
            if r.get("skipped") and r.get("ok"):
                lines.append(f"· {label}：今日已签到")
            elif r.get("ok"):
                extra = ""
                if r.get("points") is not None:
                    extra += f" +{r['points']} {unit}"
                if r.get("total") is not None:
                    total_label = "余额" if site == "p115" else "总"
                    extra += f"（{total_label} {r['total']}）"
                lines.append(f"· {label}：✅ {r.get('message') or '签到成功'}{extra}")
            elif r.get("skipped"):
                lines.append(f"· {label}：{r.get('message') or '跳过'}")
            else:
                lines.append(f"· {label}：❌ {r.get('message') or '签到失败'}")
        text = "\n".join(lines)
        await self._notify(text)
        return {**results, "text": text}
