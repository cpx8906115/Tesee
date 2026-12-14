"""追更/订阅设置保存的共享实现（设置中心 POST /settings/subs）。

别名键只写 canonical：unlock_max_per_run / subs_poll_interval_sec /
radar_poll_interval_sec / checkin_time（历史键 unlock_per_run_max /
subs_interval_sec / radar_interval_sec / checkin_hour/minute /
scheduler_autostart 仅读时回落）。返回错误文案或 None。
"""

from __future__ import annotations

import re
from typing import Any

from .settings_util import sset as _sset_util, to_int as _to_int


def _sset(settings: Any, key: str, value: Any) -> None:
    _sset_util(settings, key, value, on_error="log", dict_mode="none")


def save_subs_settings(form: Any, settings: Any, *,
                       extra_text_keys: tuple[str, ...] = (),
                       extra_checkboxes: tuple[str, ...] = ()) -> str | None:
    def _int_field(name: str) -> int | None:
        raw = str(form.get(name) or "").strip()
        if raw == "":
            return None
        value = _to_int(raw)
        return value if value is not None and value >= 0 else -1

    for name in ("unlock_daily_max", "unlock_max_per_run", "unlock_max_points_per_item",
                 "unlock_min_balance_reserve", "transfer_delay_sec", "p115_offline_daily_max",
                 "transfer_retry_max", "transfer_retry_base_sec"):
        value = _int_field(name)
        if value is None:
            continue
        if value < 0:
            return f"{name} 须为非负整数"
        _sset(settings, name, str(value))
    for minute_key, sec_key in (
        ("subs_interval_minutes", "subs_poll_interval_sec"),
        ("radar_interval_minutes", "radar_poll_interval_sec"),
    ):
        minutes = _to_int(form.get(minute_key))
        if minutes is None:
            continue
        if minutes <= 0:
            return "调度间隔须为正整数（分钟）"
        _sset(settings, sec_key, str(minutes * 60))

    checkin_time = str(form.get("checkin_time") or "").strip()
    if checkin_time:
        match = re.match(r"^(\d{1,2}):(\d{2})$", checkin_time)
        if not match or int(match.group(1)) > 23 or int(match.group(2)) > 59:
            return "签到时刻格式应为 HH:MM"
        hh, mm = int(match.group(1)), int(match.group(2))
        _sset(settings, "checkin_time", f"{hh:02d}:{mm:02d}")

    for key in ("guangya_target_dir", "guangya_offline_dir", "p115_target_dir",
                "p115_offline_dir", "p123_target_dir", "p123_offline_dir",
                *extra_text_keys, "candidate_source_priority"):
        if form.get(key) is not None:
            _sset(settings, key, str(form.get(key) or "").strip())

    briefing_time = str(form.get("daily_briefing_time") or "").strip()
    if briefing_time:
        match = re.match(r"^(\d{1,2}):(\d{2})$", briefing_time)
        if not match or int(match.group(1)) > 23 or int(match.group(2)) > 59:
            return "简报时刻格式应为 HH:MM"
        _sset(settings, "daily_briefing_time",
              f"{int(match.group(1)):02d}:{int(match.group(2)):02d}")

    for key in ("candidate_score_weight_resolution", "candidate_score_weight_subtitle",
                "candidate_score_weight_size", "candidate_score_weight_source"):
        raw = str(form.get(key) or "").strip()
        if raw == "":
            continue
        try:
            value = float(raw)
        except ValueError:
            return "候选评分权重须为非负数"
        if value < 0:
            return "候选评分权重须为非负数"
        _sset(settings, key, str(value))

    # 复选框：未勾选即 0（门控语义：auto_unlock 关或上限为 0 即暂停）
    for key in ("auto_unlock", "checkin_enabled", *extra_checkboxes,
                "tg_notify_daily_briefing"):
        _sset(settings, key, "1" if form.get(key) else "0")
    return None
