"""后台调度：订阅轮询、雷达轮询、每日签到、TG 长轮询。

- subs 每 subs_poll_interval_sec（默认 1800），radar 每 radar_poll_interval_sec（默认 1200），
  两者独立循环；checkin 每日 checkin_time（默认 06:13，可在设置修改，
  调度循环 30 秒内感知变更并重算下一次运行，无需重启）；TG getUpdates 长轮询。
- pt_checkin 每日 pt_checkin_time（明确 HH:MM，默认 07:30，签到页/PT 设置可改，
  同样 30 秒感知变更）。
- 每轮更新 tasks 表（last_run/next_run/ok/message）；异常全捕获，连续失败退避 60s。
- run_job_now(name) 供 Web 手动触发（'tesee_subs'/'radar'/'checkin'/'pt_checkin'）。
- settings.tesee_scheduler_enabled=false 时 start() 不启动循环（仍可手动触发；
  历史键 scheduler_autostart 仅读时回落）。
"""
from __future__ import annotations

import asyncio
import logging
from datetime import datetime, timedelta
from typing import Any
from ..settings_util import accepts_call as _accepts_call
from ..settings_util import await_maybe as _await_maybe, setting_bool as _setting_bool
from ..settings_util import setting_int as _setting_int, setting_int_any as _setting_int_any
from ..settings_util import setting_raw as _setting_raw

log = logging.getLogger(__name__)

try:  # 签到时间唯一口径（checkin_time > checkin_hour/minute > 06:13；
    # pt_checkin_time 明确 HH:MM，默认 07:30）
    from ..config import effective_checkin_hhmm, effective_pt_checkin_hhmm
except Exception:  # 独立加载兜底：_checkin_time/_pt_checkin_time 内联同等逻辑
    effective_checkin_hhmm = None  # type: ignore[assignment]
    effective_pt_checkin_hhmm = None  # type: ignore[assignment]

# 签到调度感知设置变更的轮询间隔（秒），与媒体自动扫描同为 30 秒
CHECKIN_SENSE_INTERVAL_SEC = 30


def _load_models():
    try:
        from . import models  # type: ignore

        return models
    except Exception:
        return None


def _fmt(dt: datetime) -> str:
    return dt.strftime("%Y-%m-%d %H:%M:%S")


class Scheduler:
    def __init__(
        self,
        db: Any,
        settings: Any,
        subs_engine: Any,
        checkin_engine: Any,
        tg_runner: Any = None,
        license_manager: Any = None,
        pt_engine: Any = None,
        pt_checkin_engine: Any = None,
    ):
        self.db = db
        self.settings = settings
        self.subs_engine = subs_engine
        self.checkin_engine = checkin_engine
        self.tg_runner = tg_runner
        self.license_manager = license_manager
        self.pt_engine = pt_engine
        self.pt_checkin_engine = pt_checkin_engine
        self._tasks: list[asyncio.Task] = []
        self._stop_event: asyncio.Event | None = None
        self._running = False
        self._failures: dict[str, int] = {}
        # per-job 互斥：正在执行的作业名 → 开始时刻。手动触发与定时
        # 循环、双击重叠时同 job 只跑一份，后到者直接跳过不排队，
        # 避免重复搜索/解锁/转存/推送。
        self._job_running: dict[str, datetime] = {}

    # -- tasks 表 --
    def _set_task(self, name: str, *, last_run: str | None = None, next_run: str | None = None,
                  ok: bool | None = None, message: str | None = None):
        models = _load_models()
        if models is not None and self.db is not None:
            fn = getattr(models, "set_task", None)
            if callable(fn):
                try:
                    fn(self.db, name, last_run=last_run, next_run=next_run, ok=ok, message=message)
                    return
                except Exception:
                    log.exception("models.set_task 失败，退回 SQL")
        if self.db is None:
            return
        try:
            row = self.db.query_one("SELECT * FROM tesee_tasks WHERE name = ?", (name,))
            cur = dict(row) if row is not None and not isinstance(row, dict) else (row or {})
            merged = {
                "last_run": last_run if last_run is not None else cur.get("last_run"),
                "next_run": next_run if next_run is not None else cur.get("next_run"),
                "ok": (1 if ok else 0) if ok is not None else cur.get("ok"),
                "message": message if message is not None else cur.get("message"),
            }
            self.db.execute(
                "INSERT INTO tesee_tasks(name, last_run, next_run, ok, message) VALUES(?, ?, ?, ?, ?) "
                "ON CONFLICT(name) DO UPDATE SET last_run = excluded.last_run, "
                "next_run = excluded.next_run, ok = excluded.ok, message = excluded.message",
                (name, merged["last_run"], merged["next_run"], merged["ok"], merged["message"]),
            )
        except Exception:
            log.exception("tasks 表更新失败 name=%s", name)

    def _log(self, level: str, message: str):
        models = _load_models()
        if models is not None and self.db is not None:
            fn = getattr(models, "add_log", None)
            if callable(fn):
                try:
                    fn(self.db, str(level).upper(), "scheduler", message)
                    return
                except Exception:
                    pass
        getattr(log, level if level in ("debug", "info", "warning", "error") else "info")("%s", message)

    # -- 作业执行 --
    def _interval(self, name: str) -> int:
        if name == "tesee_subs":
            return max(60, _setting_int_any(
                self.settings, ("subs_poll_interval_sec", "subs_interval_sec"), 1800))
        if name == "radar":
            return max(60, _setting_int_any(
                self.settings, ("radar_poll_interval_sec", "radar_interval_sec"), 1200))
        if name == "pt_subs":
            return max(300, _setting_int_any(
                self.settings, ("pt_poll_interval_sec",), 1800))
        return 0

    def _checkin_time(self) -> tuple[int, int]:
        """每日签到时间：checkin_time（默认 06:13）为准，
        历史键 checkin_hour/minute 兼容回落；非法值逐级回落不抛错。"""
        if effective_checkin_hhmm is not None:
            return effective_checkin_hhmm(self.settings)
        raw = _setting_raw(self.settings, "checkin_time")
        if raw:
            try:
                hh, mm = str(raw).split(":")[:2]
                hour, minute = int(hh), int(mm)
                if 0 <= hour <= 23 and 0 <= minute <= 59:
                    return hour, minute
            except (ValueError, IndexError):
                pass
        hour = _setting_int(self.settings, "checkin_hour", 6)
        minute = _setting_int(self.settings, "checkin_minute", 13)
        return (hour if 0 <= hour <= 23 else 6,
                minute if 0 <= minute <= 59 else 13)

    def _next_checkin(self, after: datetime | None = None) -> datetime:
        after = after or datetime.now()
        hour, minute = self._checkin_time()
        nxt = after.replace(hour=hour, minute=minute, second=0, microsecond=0)
        if nxt <= after:
            nxt += timedelta(days=1)
        return nxt

    def _briefing_time(self) -> tuple[int, int]:
        """每日简报时刻：设置 daily_briefing_time（HH:MM，默认 09:00）。"""
        raw = _setting_raw(self.settings, "daily_briefing_time")
        if raw:
            try:
                hh, mm = str(raw).split(":")[:2]
                return int(hh) % 24, int(mm) % 60
            except (ValueError, IndexError):
                pass
        return 9, 0

    def _next_briefing(self, after: datetime | None = None) -> datetime:
        after = after or datetime.now()
        hour, minute = self._briefing_time()
        nxt = after.replace(hour=hour, minute=minute, second=0, microsecond=0)
        if nxt <= after:
            nxt += timedelta(days=1)
        return nxt

    def _pt_checkin_time(self, day: datetime | None = None) -> tuple[int, int]:
        """PT 签到时间：pt_checkin_time 明确 HH:MM（默认 07:30）。

        day 参数仅保留旧接口兼容，明确时刻与日期无关。"""
        if effective_pt_checkin_hhmm is not None:
            return effective_pt_checkin_hhmm(self.settings)
        raw = _setting_raw(self.settings, "pt_checkin_time")
        if raw:
            try:
                hh, mm = str(raw).split(":")[:2]
                hour, minute = int(hh), int(mm)
                if 0 <= hour <= 23 and 0 <= minute <= 59:
                    return hour, minute
            except (ValueError, IndexError):
                pass
        return 7, 30

    def _next_pt_checkin(self, after: datetime | None = None) -> datetime:
        after = after or datetime.now()
        hour, minute = self._pt_checkin_time()
        nxt = after.replace(hour=hour, minute=minute, second=0, microsecond=0)
        if nxt <= after:
            nxt += timedelta(days=1)
        return nxt

    def _next_run_for(self, name: str) -> str:
        now = datetime.now()
        if name in ("tesee_subs", "radar", "pt_subs"):
            return _fmt(now + timedelta(seconds=self._interval(name)))
        if name == "checkin":
            return _fmt(self._next_checkin(now))
        if name == "pt_checkin":
            return _fmt(self._next_pt_checkin(now))
        if name == "daily_briefing":
            return _fmt(self._next_briefing(now))
        if name == "transfer_retry":
            return _fmt(now + timedelta(seconds=60))
        return ""

    def _license_blocked(self) -> bool:
        """授权门控：subs 功能位未开通时全部追更作业停转。"""
        manager = self.license_manager
        return manager is not None and not manager.feature_allowed("subs")

    async def _execute(self, name: str, manual: bool = False) -> Any:
        if self._license_blocked():
            return {"skipped": "license", "errors": []}
        if name == "tesee_subs":
            # 手动触发不受订阅搜索退避影响；签名预检决定 force，
            # 只跑一轮（已执行后抛 TypeError 不得无参重跑整轮）。
            if manual and _accepts_call(self.subs_engine.run_once, force=True):
                return await _await_maybe(self.subs_engine.run_once(force=True))
            return await _await_maybe(self.subs_engine.run_once())
        if name == "radar":
            return await _await_maybe(self.subs_engine.run_radar_once())
        if name == "checkin":
            # 手动 force=True 照常发简报；定时/补跑 force=False，
            # 当日幂等与简报每天一次由签到引擎闸门保证（勿改回恒 True）
            return await _await_maybe(self.checkin_engine.run_once(force=manual))
        if name == "daily_briefing":
            fn = getattr(self.subs_engine, "send_daily_briefing", None)
            if not callable(fn):
                raise ValueError("订阅引擎未实现 send_daily_briefing")
            # 手动 force=True 可重发；定时/补跑 force=False 当日去重。
            # 旧签名（无 force 参数）兼容直接调用（签名预检，不靠
            # TypeError 回退重跑）。
            if _accepts_call(fn, force=manual):
                return await _await_maybe(fn(force=manual))
            return await _await_maybe(fn())
        if name == "pt_subs":
            if self.pt_engine is None:
                return {"checked": 0, "pushed": 0, "failed": 0, "errors": []}
            if manual and _accepts_call(self.pt_engine.run_once, force=True):
                return await _await_maybe(self.pt_engine.run_once(force=True))
            return await _await_maybe(self.pt_engine.run_once())
        if name == "pt_checkin":
            if self.pt_checkin_engine is None:
                return {"checked": 0, "ok": 0, "already": 0, "failed": 0, "errors": []}
            return await _await_maybe(self.pt_checkin_engine.run_once())
        if name == "transfer_retry":
            engine = getattr(self.subs_engine, "transfer_engine", None)
            fn = getattr(engine, "process_retry_queue", None)
            if not callable(fn):
                return {"checked": 0, "succeeded": 0, "failed": 0}
            return await _await_maybe(fn())
        raise ValueError(f"未知作业：{name}")

    # -- per-job 互斥 --
    def _already_running_result(self, name: str) -> dict:
        started = self._job_running.get(name)
        return {
            "skipped": "already_running",
            "running": True,
            "job": name,
            "errors": [],
            "message": f"作业 {name} 已在运行"
                       + (f"（始于 {_fmt(started)}）" if started else "")
                       + "，跳过本次触发",
        }

    @staticmethod
    def _is_already_running(result: Any) -> bool:
        return isinstance(result, dict) and result.get("skipped") == "already_running"

    async def _run_exclusive(self, name: str, manual: bool = False) -> Any:
        """同 job 互斥执行：运行中再次触发直接返回已运行/跳过，
        不排队、不重复执行。claim 在首个 await 前同步完成，
        单事件循环内检查与登记原子；取消/异常经 finally 释放。"""
        if name in self._job_running:
            return self._already_running_result(name)
        self._job_running[name] = datetime.now()
        try:
            return await self._execute(name, manual=manual)
        finally:
            self._job_running.pop(name, None)

    async def run_job_now(self, name: str) -> Any:
        """手动触发单个作业（Web 调用），更新 tasks 表并返回摘要。

        同 job 已在运行（定时轮次或上一次手动）时直接返回
        skipped=already_running，不覆盖正在运行那份的任务状态。"""
        if name not in ("tesee_subs", "radar", "checkin", "daily_briefing", "transfer_retry", "pt_subs", "pt_checkin"):
            raise ValueError(f"未知作业：{name}")
        if name in self._job_running:
            return self._already_running_result(name)
        started = datetime.now()
        self._set_task(name, last_run=_fmt(started), next_run=self._next_run_for(name))
        try:
            result = await self._run_exclusive(name, manual=True)
        except asyncio.CancelledError:
            # 超时取消（run_coro）/停止：如实标记未完成，不报成功；
            # 协程已被真正取消并等待清理完成（见 runtime.run_coro），
            # 用户重试不会与原任务重叠。
            self._set_task(name, ok=False, message="已取消（超时或停止），未完成",
                           next_run=self._next_run_for(name))
            self._log("warning", f"作业 {name} 已取消（超时或停止）")
            raise
        except Exception as exc:
            self._failures[name] = self._failures.get(name, 0) + 1
            self._set_task(name, ok=False, message=str(exc)[:200])
            self._log("error", f"作业 {name} 失败：{exc}")
            raise
        if self._is_already_running(result):
            return result
        self._failures[name] = 0
        message = ""
        if isinstance(result, dict):
            errors = result.get("errors") or []
            if result.get("skipped"):
                message = str(result.get("message") or f"跳过（{result['skipped']}）")
            else:
                message = f"完成，错误 {len(errors)}" if errors else "完成"
        self._set_task(name, ok=True, message=message, next_run=self._next_run_for(name))
        return result

    async def _job_loop(self, name: str, initial_delay: float):
        await self._sleep(initial_delay)
        while not self._stopped():
            if name in self._job_running:
                # 手动触发的那份还在跑：本轮定时跳过（不排队补跑），
                # cadence 不变，下一轮照常。
                self._log("info", f"作业 {name} 已在运行，跳过本轮定时触发")
                await self._sleep(self._interval(name))
                continue
            started = datetime.now()
            self._set_task(name, last_run=_fmt(started), next_run=self._next_run_for(name))
            executing = True
            try:
                result = await self._run_exclusive(name)
                executing = False
                if self._is_already_running(result):
                    await self._sleep(self._interval(name))
                    continue
                self._failures[name] = 0
                message = ""
                if isinstance(result, dict):
                    errors = result.get("errors") or []
                    if result.get("skipped"):
                        message = str(result.get("message")
                                      or f"跳过（{result['skipped']}）")
                    else:
                        message = f"完成，错误 {len(errors)}" if errors else "完成"
                self._set_task(name, ok=True, message=message, next_run=self._next_run_for(name))
            except asyncio.CancelledError:
                if executing:
                    self._set_task(name, ok=False, message="已取消（超时或停止），未完成",
                                   next_run=self._next_run_for(name))
                raise
            except Exception as exc:
                self._failures[name] = self._failures.get(name, 0) + 1
                self._set_task(name, ok=False, message=str(exc)[:200],
                               next_run=self._next_run_for(name))
                self._log("error", f"作业 {name} 失败（第 {self._failures[name]} 次）：{exc}")
                await self._sleep(60)  # 失败退避
            await self._sleep(self._interval(name))

    async def _wait_until_daily(self, task_name: str, next_fn, time_fn) -> bool:
        """等到下一次每日时刻；等待中每 ≤30 秒感知时间变更并重算。

        改到近未来时刻则提前到点触发；改到今日已过时刻则下一次为次日
        （不补签、当日幂等由引擎闸门保证）；新时刻恰在感知窗口内到点
        也立即触发。返回 True=到点应触发，False=调度已停止。
        """
        nxt = next_fn()
        self._set_task(task_name, next_run=_fmt(nxt))
        last_tick = datetime.now()
        while not self._stopped():
            now = datetime.now()
            if now >= nxt:
                return True
            await self._sleep(
                min((nxt - now).total_seconds(), CHECKIN_SENSE_INTERVAL_SEC))
            now = datetime.now()
            if now >= nxt:
                return True
            recomputed = next_fn(now)
            if recomputed != nxt:
                hour, minute = time_fn()
                today_candidate = now.replace(
                    hour=hour, minute=minute, second=0, microsecond=0)
                if last_tick < today_candidate <= now:
                    return True
                nxt = recomputed
                self._set_task(task_name, next_run=_fmt(nxt))
            last_tick = now
        return False

    async def _checkin_loop(self):
        # 启动时若今日签到时间已过，先补跑一次（引擎内部按今日记录去重）；
        # 今日时刻未到则等到点，不提前签
        await self._sleep(30)
        now = datetime.now()
        hour, minute = self._checkin_time()
        today_candidate = now.replace(
            hour=hour, minute=minute, second=0, microsecond=0)
        if _setting_bool(self.settings, "checkin_enabled", True) and today_candidate <= now:
            try:
                await self._run_checkin_once()
            except asyncio.CancelledError:
                raise
            except Exception:
                pass
        while not self._stopped():
            reached = await self._wait_until_daily(
                "checkin", self._next_checkin, self._checkin_time)
            if not reached:
                break
            if _setting_bool(self.settings, "checkin_enabled", True):
                await self._run_checkin_once()

    async def _run_checkin_once(self):
        if "checkin" in self._job_running:
            self._log("info", "签到作业已在运行，跳过本次定时/补跑触发")
            return self._already_running_result("checkin")
        started = datetime.now()
        self._set_task("checkin", last_run=_fmt(started), next_run=_fmt(self._next_checkin(started)))
        executing = True
        try:
            # manual=False → force=False：当日幂等/简报每天一次不变
            result = await self._run_exclusive("checkin", manual=False)
            executing = False
            if self._is_already_running(result):
                return result
            self._failures["checkin"] = 0
            message = "完成"
            if isinstance(result, dict) and result.get("skipped"):
                message = str(result.get("message")
                              or f"跳过（{result['skipped']}）")
            self._set_task("checkin", ok=True, message=message,
                           next_run=_fmt(self._next_checkin()))
            return result
        except asyncio.CancelledError:
            if executing:
                self._set_task("checkin", ok=False,
                               message="已取消（超时或停止），未完成",
                               next_run=_fmt(self._next_checkin()))
            raise
        except Exception as exc:
            self._failures["checkin"] = self._failures.get("checkin", 0) + 1
            self._set_task("checkin", ok=False, message=str(exc)[:200],
                           next_run=_fmt(self._next_checkin()))
            self._log("error", f"签到作业失败：{exc}")
            await self._sleep(60)

    async def _pt_checkin_loop(self):
        """PT 站点每日签到：启动时若今日时刻已过先补跑（引擎按日去重）；
        等待中感知 pt_checkin_time 变更并重算下一次（无需重启）。"""
        await self._sleep(35)
        now = datetime.now()
        hour, minute = self._pt_checkin_time()
        today_candidate = now.replace(
            hour=hour, minute=minute, second=0, microsecond=0)
        if _setting_bool(self.settings, "pt_checkin_enabled", True) \
                and today_candidate <= now:
            try:
                await self._run_pt_checkin_once()
            except asyncio.CancelledError:
                raise
            except Exception:
                pass
        while not self._stopped():
            reached = await self._wait_until_daily(
                "pt_checkin", self._next_pt_checkin, self._pt_checkin_time)
            if not reached:
                break
            if _setting_bool(self.settings, "pt_checkin_enabled", True):
                await self._run_pt_checkin_once()

    async def _run_pt_checkin_once(self):
        if "pt_checkin" in self._job_running:
            self._log("info", "PT 签到作业已在运行，跳过本次定时/补跑触发")
            return self._already_running_result("pt_checkin")
        started = datetime.now()
        self._set_task("pt_checkin", last_run=_fmt(started),
                       next_run=_fmt(self._next_pt_checkin(started)))
        executing = True
        try:
            result = await self._run_exclusive("pt_checkin")
            executing = False
            if self._is_already_running(result):
                return result
            self._failures["pt_checkin"] = 0
            message = ""
            if isinstance(result, dict):
                errors = result.get("errors") or []
                if result.get("skipped"):
                    message = str(result.get("message")
                                  or f"跳过（{result['skipped']}）")
                else:
                    message = f"完成，错误 {len(errors)}" if errors else "完成"
            self._set_task("pt_checkin", ok=True, message=message,
                           next_run=_fmt(self._next_pt_checkin()))
            return result
        except asyncio.CancelledError:
            if executing:
                self._set_task("pt_checkin", ok=False,
                               message="已取消（超时或停止），未完成",
                               next_run=_fmt(self._next_pt_checkin()))
            raise
        except Exception as exc:
            self._failures["pt_checkin"] = self._failures.get("pt_checkin", 0) + 1
            self._set_task("pt_checkin", ok=False, message=str(exc)[:200],
                           next_run=_fmt(self._next_pt_checkin()))
            self._log("error", f"PT 签到作业失败：{exc}")
            await self._sleep(60)

    async def _run_briefing_once(self) -> Any:
        """定时/补跑一轮每日追更简报（force=False）。

        当日去重在引擎内（daily_briefing_sent_date，成功才标记）：
        已发返回 skipped=already_sent 只记跳过不重发；发送失败
        引擎抛错，这里如实记 ok=False，不报成功、不标记已发，
        下次重启补跑或手动 force 可重发。"""
        if "daily_briefing" in self._job_running:
            self._log("info", "每日简报作业已在运行，跳过本次触发")
            return self._already_running_result("daily_briefing")
        started = datetime.now()
        self._set_task("daily_briefing", last_run=_fmt(started),
                       next_run=_fmt(self._next_briefing(started)))
        executing = True
        try:
            result = await self._run_exclusive("daily_briefing", manual=False)
            executing = False
            if self._is_already_running(result):
                return result
            self._failures["daily_briefing"] = 0
            message = "完成"
            if isinstance(result, dict) and result.get("skipped"):
                message = str(result.get("message")
                              or f"跳过（{result['skipped']}）")
            self._set_task("daily_briefing", ok=True, message=message,
                           next_run=_fmt(self._next_briefing()))
            return result
        except asyncio.CancelledError:
            if executing:
                self._set_task("daily_briefing", ok=False,
                               message="已取消（超时或停止），未完成",
                               next_run=_fmt(self._next_briefing()))
            raise
        except Exception as exc:
            self._failures["daily_briefing"] = self._failures.get("daily_briefing", 0) + 1
            self._set_task("daily_briefing", ok=False, message=str(exc)[:200],
                           next_run=_fmt(self._next_briefing()))
            self._log("error", f"每日简报作业失败：{exc}")
            return {"sent": False, "failed": True, "errors": [str(exc)]}

    async def _briefing_loop(self):
        """每日追更简报：到 daily_briefing_time 触发（开关在引擎内判定）。

        启动时若今日时刻已过先补跑一次（仿签到补跑）：当日未发
        补发、当日已发由引擎去重跳过，重启不重复刷简报。"""
        await self._sleep(45)
        now = datetime.now()
        hour, minute = self._briefing_time()
        today_candidate = now.replace(
            hour=hour, minute=minute, second=0, microsecond=0)
        if today_candidate <= now and not self._stopped():
            try:
                result = await self._run_briefing_once()
                if isinstance(result, dict) and result.get("failed"):
                    await self._sleep(60)  # 失败退避，与到点触发一致
            except asyncio.CancelledError:
                raise
            except Exception:
                pass
        while not self._stopped():
            nxt = self._next_briefing()
            self._set_task("daily_briefing", next_run=_fmt(nxt))
            while not self._stopped():
                remaining = (nxt - datetime.now()).total_seconds()
                if remaining <= 0:
                    break
                await self._sleep(min(remaining, 60))
            if self._stopped():
                break
            result = await self._run_briefing_once()
            if isinstance(result, dict) and result.get("failed"):
                await self._sleep(60)

    async def _retry_loop(self):
        """转存重试队列：每分钟处理到期重试（退避时刻由转存引擎排定）。"""
        await self._sleep(30)
        while not self._stopped():
            if "transfer_retry" in self._job_running:
                # 手动重试那份还在跑：本轮跳过，60 秒 cadence 不变，
                # 同一批到期重试不会被两份队列重复转存。
                self._log("info", "转存重试作业已在运行，跳过本轮定时触发")
                await self._sleep(60)
                continue
            executing = True
            try:
                result = await self._run_exclusive("transfer_retry")
                executing = False
                if self._is_already_running(result):
                    await self._sleep(60)
                    continue
                checked = int(result.get("checked") or 0) if isinstance(result, dict) else 0
                if checked:
                    self._set_task("transfer_retry", last_run=_fmt(datetime.now()),
                                   ok=True, message=f"重试 {checked} 条",
                                   next_run=self._next_run_for("transfer_retry"))
                self._failures["transfer_retry"] = 0
            except asyncio.CancelledError:
                if executing:
                    self._set_task("transfer_retry", ok=False,
                                   message="已取消（超时或停止），未完成",
                                   next_run=self._next_run_for("transfer_retry"))
                raise
            except Exception as exc:
                self._failures["transfer_retry"] = self._failures.get("transfer_retry", 0) + 1
                self._set_task("transfer_retry", ok=False, message=str(exc)[:200],
                               next_run=self._next_run_for("transfer_retry"))
                self._log("error", f"转存重试作业失败：{exc}")
            await self._sleep(60)

    async def _tg_loop(self):
        runner = self.tg_runner
        if runner is None:
            return
        # 授权门控：subs 未开通时 TG 入站命令循环暂停（出站通知不受影响）
        while self._license_blocked() and not self._stopped():
            await self._sleep(60)
        if self._stopped():
            return
        # tg_runner 可能是 BotRunner / TelegramClient / 带 poll_once 的对象
        if hasattr(runner, "run_forever"):
            # 预检决定是否带 stop_event，只启动一次（循环内抛
            # TypeError 不得无参重启长轮询）。
            if _accepts_call(runner.run_forever, self._stop_event):
                await _await_maybe(runner.run_forever(self._stop_event))
            else:
                await _await_maybe(runner.run_forever())
            return
        if hasattr(runner, "poll_once"):
            failures = 0
            while not self._stopped():
                try:
                    await _await_maybe(runner.poll_once())
                    failures = 0
                except asyncio.CancelledError:
                    raise
                except Exception as exc:
                    failures += 1
                    self._log("error", f"TG 长轮询失败（第 {failures} 次）：{exc}")
                    await self._sleep(min(60, 5 * failures))
            return
        if hasattr(runner, "get_updates") and hasattr(runner, "send_message"):
            # 裸 TelegramClient：拼一个 BotRunner 驱动
            from .clients.tg import BotRunner

            bot = BotRunner(
                self.settings, self.db, tg_client=runner,
                subs_engine=self.subs_engine, checkin_engine=self.checkin_engine,
                transfer_engine=getattr(self.subs_engine, "transfer_engine", None),
            )
            await bot.run_forever(self._stop_event)
            return
        self._log("warning", "tg_runner 不支持长轮询接口，跳过 TG 循环")

    # -- 生命周期 --
    def _stopped(self) -> bool:
        return self._stop_event is not None and self._stop_event.is_set()

    async def _sleep(self, seconds: float):
        if seconds <= 0:
            return
        if self._stop_event is None:
            await asyncio.sleep(seconds)
            return
        try:
            await asyncio.wait_for(self._stop_event.wait(), timeout=seconds)
        except asyncio.TimeoutError:
            pass

    async def start(self):
        if self._running:
            return
        if not _setting_bool(self.settings, "tesee_scheduler_enabled",
                             _setting_bool(self.settings, "scheduler_autostart", True)):
            log.info("tesee_scheduler_enabled=false，调度循环不自动启动（可手动 run_job_now）")
            return
        self._stop_event = asyncio.Event()
        self._running = True
        self._set_task("tesee_subs", next_run=_fmt(datetime.now() + timedelta(seconds=20)))
        self._set_task("radar", next_run=_fmt(datetime.now() + timedelta(seconds=10)))
        self._set_task("checkin", next_run=_fmt(self._next_checkin()))
        self._set_task("daily_briefing", next_run=_fmt(self._next_briefing()))
        self._set_task("transfer_retry", next_run=_fmt(datetime.now() + timedelta(seconds=30)))
        self._set_task("pt_subs", next_run=_fmt(datetime.now() + timedelta(seconds=40)))
        self._set_task("pt_checkin", next_run=_fmt(self._next_pt_checkin()))
        self._tasks = [
            asyncio.create_task(self._job_loop("tesee_subs", initial_delay=20), name="myhaven-subs"),
            asyncio.create_task(self._job_loop("radar", initial_delay=10), name="myhaven-radar"),
            asyncio.create_task(self._checkin_loop(), name="myhaven-checkin"),
            asyncio.create_task(self._briefing_loop(), name="tesee-briefing"),
            asyncio.create_task(self._retry_loop(), name="tesee-transfer-retry"),
            asyncio.create_task(self._job_loop("pt_subs", initial_delay=40), name="tesee-pt-subs"),
            asyncio.create_task(self._pt_checkin_loop(), name="tesee-pt-checkin"),
            asyncio.create_task(self._tg_loop(), name="myhaven-tg"),
        ]
        log.info("调度器已启动")

    async def stop(self):
        if self._stop_event is not None:
            self._stop_event.set()
        for task in self._tasks:
            task.cancel()
        if self._tasks:
            await asyncio.gather(*self._tasks, return_exceptions=True)
        self._tasks = []
        self._running = False
        log.info("调度器已停止")

    def status(self) -> dict:
        tasks: dict[str, Any] = {}
        if self.db is not None:
            try:
                rows = self.db.query_all("SELECT * FROM tesee_tasks") or []
                for row in rows:
                    data = dict(row) if not isinstance(row, dict) else row
                    tasks[str(data.get("name"))] = data
            except Exception:
                pass
        return {
            "running": self._running,
            "running_jobs": sorted(self._job_running),
            "tesee_tasks": tasks,
            "failures": dict(self._failures),
            "next": {
                "tesee_subs": self._next_run_for("tesee_subs"),
                "radar": self._next_run_for("radar"),
                "checkin": _fmt(self._next_checkin()),
                "daily_briefing": _fmt(self._next_briefing()),
                "transfer_retry": self._next_run_for("transfer_retry"),
                "pt_subs": self._next_run_for("pt_subs"),
                "pt_checkin": _fmt(self._next_pt_checkin()),
            },
        }
