"""订阅追更引擎：规则匹配、集数新旧判断、解锁预算、雷达命中处理。

管线（BUILD_BRIEF 功能规格 1/2）：轮询启用订阅 → 各源搜索 → 规则过滤 →
集数核对（只处理新集/更优版本）→ 解锁（预算控制）→ 转存 → TG 通知 → 写台账。
雷达命中走同一 process_candidate 管线。
"""
from __future__ import annotations

import asyncio
import hashlib
import json
import logging
import re
from datetime import datetime
from types import SimpleNamespace
from typing import Any
from ...settings_util import (SETTING_METHODS_SECRET_LAST, await_maybe as _await_maybe,
                             get_field as _g, setting_bool, setting_int, setting_int_any)
from ...settings_util import accepts_call, pick_call_args, setting_raw, setting_value
from ...settings_util import sset as _sset_util
from ...settings_util import TRUTHY_CN_NO_Y, truthy
from ..errors import make_error as make_client_error
from .common import link_url as _link_url, load_models as _load_models
from .common import parse_links as _parse_links, res_rank
from .common import today_start_epoch as _today_start_epoch
from .common import ts_epoch as _ts_epoch

log = logging.getLogger(__name__)

#: 转存终态：链接已死或需人工介入，候选置 invalid 终态、不再自动重试
#: （needs_login 不在此列：用户重新登录后凭 unlocked 候选可恢复重试）
TERMINAL_TRANSFER_STATUSES = ("invalid_link", "needs_manual")


try:
    from ..clients.common import ResourceCandidate  # type: ignore
except Exception:  # pragma: no cover
    ResourceCandidate = None  # type: ignore


# --- 集数工具：优先 engine.episodes，缺失时本地兜底 ---
try:
    from .episodes import (  # type: ignore
        extract_episodes,
        format_episode_range,
        parse_episode_range,
        parse_season,
    )
except Exception:  # pragma: no cover
    def extract_episodes(text: Any) -> set[int]:  # type: ignore
        s = str(text or "")
        eps: set[int] = set()
        for m in re.finditer(r"[Ss](\d{1,2})[Ee](\d{1,3})", s):
            eps.add(int(m.group(2)))
        for m in re.finditer(r"第\s*(\d{1,3})\s*[集话期]", s):
            eps.add(int(m.group(1)))
        for m in re.finditer(r"更新至\s*第?\s*(\d{1,3})", s):
            eps.update(range(1, int(m.group(1)) + 1))
        for m in re.finditer(r"(?<!\d)(\d{1,3})\s*[-~至]\s*(\d{1,3})\s*[集话]?", s):
            a, b = int(m.group(1)), int(m.group(2))
            if 0 < a <= b <= 500:
                eps.update(range(a, b + 1))
        for m in re.finditer(r"全\s*(\d{1,3})\s*[集话]", s):
            eps.update(range(1, int(m.group(1)) + 1))
        if not eps:
            for m in re.finditer(r"(?<![A-Za-z0-9])[Ee][Pp]?\s*(\d{1,3})(?!\d)", s):
                eps.add(int(m.group(1)))
        return {e for e in eps if 0 < e <= 2000}

    def parse_episode_range(text: Any):  # type: ignore
        eps = extract_episodes(text)
        return (min(eps), max(eps)) if eps else (None, None)

    def is_newer_episode(candidate: Any, seen: Any) -> bool:  # type: ignore
        return bool(extract_episodes(candidate) - extract_episodes(seen))

    def format_episode_range(eps: Any) -> str:  # type: ignore
        eps = sorted(extract_episodes(eps) if not isinstance(eps, (set, list)) else set(eps))
        if not eps:
            return ""
        return f"第{eps[0]}集" if len(eps) == 1 else f"第{eps[0]}-{eps[-1]}集"

    def parse_season(text: Any) -> int | None:  # type: ignore
        m = re.search(r"[Ss](\d{1,2})[Ee]\d", str(text or ""))
        if m:
            return int(m.group(1))
        m = re.search(r"第\s*(\d{1,2})\s*季", str(text or ""))
        return int(m.group(1)) if m else None


# --- 链接工具 ---
try:
    from .links import parse_share_links  # type: ignore
except Exception:  # pragma: no cover
    from ..clients.radar import parse_share_links  # type: ignore  # noqa: F401


from .transfer import classify_error, normalize_pan  # noqa: E402
from .tracking import (  # noqa: E402
    candidate_episode_pairs,
    candidate_title_trusted,
    clamp_candidate_max,
    evaluate_completion,
    max_episode_of,
    owned_from_episode_texts,
    pairs_from_json,
    pairs_to_json,
    pairs_to_labels,
    parse_source_priority,
    parse_weights,
    score_candidate,
    sort_by_score,
    subtitle_score,
)

PAN_LABELS = {"guangya": "光鸭", "p115": "115", "p123": "123"}
SOURCE_LABELS = {"hdhaven": "积分资源站", "re0": "影巢", "jying": "聚影", "radar": "雷达"}


# ---------------------------------------------------------------------------
# 通用小工具
# ---------------------------------------------------------------------------

def _setting(settings: Any, key: str, default: Any = None) -> Any:
    return setting_value(settings, key, default, methods=SETTING_METHODS_SECRET_LAST)


def _setting_raw(settings: Any, key: str) -> Any:
    return setting_raw(settings, key, methods=SETTING_METHODS_SECRET_LAST)


def _setting_int(settings: Any, key: str, default: int) -> int:
    return setting_int(settings, key, default, methods=SETTING_METHODS_SECRET_LAST)


def _setting_int_any(settings: Any, keys: tuple[str, ...], default: int) -> int:
    return setting_int_any(settings, keys, default, methods=SETTING_METHODS_SECRET_LAST)


def _setting_bool(settings: Any, key: str, default: bool = True) -> bool:
    return setting_bool(settings, key, default, methods=SETTING_METHODS_SECRET_LAST)


def _truthy(val: Any, default: bool = False) -> bool:
    return truthy(val, default, true_values=TRUTHY_CN_NO_Y, empty_default=True)


def _now_iso() -> str:
    return datetime.now().strftime("%Y-%m-%d %H:%M:%S")


def _iso_at(epoch: float) -> str:
    return datetime.fromtimestamp(float(epoch)).strftime("%Y-%m-%d %H:%M:%S")


def search_backoff_delay(streak: int, base_sec: int, max_sec: int) -> int:
    """无候选退避间隔：streak=0 → base；之后 base*2^streak 封顶 max。"""
    base = max(60, int(base_sec or 1800))
    cap = max(base, int(max_sec or 21600))
    if int(streak or 0) <= 0:
        return base
    return min(base * (2 ** int(streak)), cap)


def missing_signature(media_type: Any, missing: Any,
                      total_eps: Any = 0, candidate_max_ep: Any = 0,
                      completed: Any = False) -> str:
    """缺集集合签名：缺集/总集数/候选上限/完成态任一变化签名即变。"""
    pairs = sorted(
        (int(s), int(e)) for s, e in (missing or set())
        if isinstance(s, (int, float)) and isinstance(e, (int, float)))
    raw = json.dumps({
        "mt": str(media_type or "").lower(),
        "missing": pairs,
        "total": int(total_eps or 0),
        "cand_max": int(candidate_max_ep or 0),
        "completed": bool(completed),
    }, ensure_ascii=False, sort_keys=True)
    return hashlib.sha1(raw.encode("utf-8")).hexdigest()[:16]


def _dedup_date_ordinal(raw: Any) -> int:
    """去重状态日期串（YYYY-MM-DD）转 ordinal；非法返回 0（会被清理）。"""
    try:
        return datetime.strptime(str(raw or "")[:10], "%Y-%m-%d") \
            .date().toordinal()
    except (TypeError, ValueError):
        return 0


def _rows(db: Any, sql: str, params: tuple = ()) -> list[dict]:
    if db is None:
        return []
    try:
        rows = db.query_all(sql, params) or []
    except Exception:
        log.exception("查询失败：%s", sql[:60])
        return []
    return [dict(r) if not isinstance(r, dict) else r for r in rows]


def _row(db: Any, sql: str, params: tuple = ()) -> dict | None:
    if db is None:
        return None
    try:
        row = db.query_one(sql, params)
    except Exception:
        log.exception("查询失败：%s", sql[:60])
        return None
    return dict(row) if row is not None and not isinstance(row, dict) else row


def _exec(db: Any, sql: str, params: tuple = ()) -> Any:
    if db is None:
        return None
    try:
        return db.execute(sql, params)
    except Exception:
        log.exception("执行失败：%s", sql[:60])
        return None


def _add_log(db: Any, level: str, source: str, message: str):
    models = _load_models()
    if models is not None and db is not None:
        fn = getattr(models, "add_log", None)
        if callable(fn):
            try:
                fn(db, str(level).upper(), source, message)
                return
            except Exception:
                pass
    getattr(log, level if level in ("debug", "info", "warning", "error") else "info")(
        "[%s] %s", source, message
    )


def _link_pan(link: Any) -> str:
    return normalize_pan(_g(link, "pan", "pan_type", "type", default="") or "")


def _link_code(link: Any) -> str:
    return str(_g(link, "code", "access_code", "password", "pwd", "extract_code", default="") or "")


def _link_hash(link: Any) -> str:
    url = _link_url(link)
    if not url:
        return ""
    models = _load_models()
    fn = getattr(models, "link_hash_of", None) if models is not None else None
    if callable(fn):
        try:
            return str(fn(url))
        except Exception:
            pass
    return hashlib.sha256(url.strip().encode("utf-8")).hexdigest()


def _candidate_link(candidate: Any) -> Any:
    """取候选链接对象：字符串链接 + access_code/pan_type 时包装成带码对象。"""
    link = _g(candidate, "link", "share_link", "url", "href")
    if link is None:
        return None
    code = str(_g(candidate, "access_code", "code", default="") or "")
    pan = normalize_pan(_g(candidate, "pan_type", "pan", default="") or "")
    if isinstance(link, str) and (code or pan):
        return SimpleNamespace(
            url=link, pan=pan, pan_type=pan, code=code,
            access_code=code, password=code, raw=link,
        )
    return link


# ---------------------------------------------------------------------------
# 分辨率 / 大小 / 集数解析
# ---------------------------------------------------------------------------
def candidate_res_rank(candidate: Any) -> int:
    rank = res_rank(_g(candidate, "res", "resolution", "quality", default=""))
    if rank:
        return rank
    return res_rank(f"{_g(candidate, 'title', default='')} {_raw_text_of(candidate)}")


def candidate_size_gb(candidate: Any) -> float | None:
    size_bytes = _g(candidate, "size_bytes", "size")
    if isinstance(size_bytes, (int, float)) and size_bytes > 0:
        return float(size_bytes) / 1e9
    text = str(_g(candidate, "size_text", default="") or "")
    if not text:
        text = str(_g(candidate, "title", default="") or "")
    m = re.search(r"(\d+(?:\.\d+)?)\s*(TB|GB|G|MB|M)\b", text, re.I)
    if not m:
        return None
    val, unit = float(m.group(1)), m.group(2).upper()
    if unit in ("TB",):
        return val * 1000
    if unit in ("GB", "G"):
        return val
    return val / 1000


def candidate_points(candidate: Any) -> int | None:
    val = _g(candidate, "points", "cost", "price", "point_cost")
    if val is None:
        return None
    try:
        return int(float(val))
    except (TypeError, ValueError):
        return None


def _raw_text_of(candidate: Any) -> str:
    """候选的原始文本：raw_text 字段，或 raw dict 里的文本类字段。"""
    text = _g(candidate, "raw_text", "description")
    if isinstance(text, str) and text:
        return text
    raw = _g(candidate, "raw")
    if isinstance(raw, dict):
        parts = []
        for key in ("text", "title", "description", "desc", "name", "content"):
            val = raw.get(key)
            if isinstance(val, str) and val:
                parts.append(val)
        return " ".join(parts)
    return str(raw) if isinstance(raw, str) else ""


def candidate_episodes(candidate: Any) -> set[int]:
    ep_range = _g(candidate, "episode_range", "episodes", "episode")
    eps: set[int] = set()
    if ep_range:
        try:
            eps |= set(extract_episodes(ep_range) or set())
        except Exception:
            pass
    if not eps:
        text = f"{_g(candidate, 'title', default='')} {_raw_text_of(candidate)}"
        try:
            eps |= set(extract_episodes(text) or set())
        except Exception:
            pass
    return eps


def candidate_is_complete(candidate: Any) -> bool:
    if _truthy(_g(candidate, "complete", "is_complete", "finished")):
        return True
    raw = _g(candidate, "raw")
    if isinstance(raw, dict) and _truthy(raw.get("complete")):
        return True
    text = f"{_g(candidate, 'episode_range', default='')} {_g(candidate, 'title', default='')} {_raw_text_of(candidate)}"
    try:
        parsed = parse_episode_range(text)
        if getattr(parsed, "complete", False):
            return True
    except Exception:
        pass
    return bool(re.search(r"全集|完结|全\d+集|已完结", text))


def candidate_total_eps(candidate: Any) -> int | None:
    val = _g(candidate, "total_eps", "total_episodes", "episode_total")
    if val:
        try:
            return int(float(val))
        except (TypeError, ValueError):
            pass
    text = f"{_g(candidate, 'episode_range', default='')} {_g(candidate, 'title', default='')} {_raw_text_of(candidate)}"
    m = re.search(r"全\s*(\d{1,3})\s*[集话]", text)
    return int(m.group(1)) if m else None


def split_words(text: Any) -> list[str]:
    if not text:
        return []
    if isinstance(text, (list, tuple)):
        return [str(w).strip() for w in text if str(w).strip()]
    return [w.strip() for w in re.split(r"[,，;；\s]+", str(text)) if w.strip()]


def _candidate_text(candidate: Any) -> str:
    parts = [
        str(_g(candidate, "title", default="") or ""),
        _raw_text_of(candidate),
        str(_g(candidate, "uploader", default="") or ""),
        str(_g(candidate, "res", "resolution", default="") or ""),
        str(_g(candidate, "episode_range", default="") or ""),
    ]
    return " ".join(parts)


def _size_value_gb(value: Any) -> float | None:
    """规则 min/max_size 解析：数字按 GB，字符串可带单位（500MB / 18.6G）。"""
    if value in (None, ""):
        return None
    if isinstance(value, (int, float)):
        return float(value)
    s = str(value).strip()
    if not s:
        return None
    m = re.search(r"(\d+(?:\.\d+)?)\s*(TB|GB|G|MB|M)?", s, re.I)
    if not m:
        return None
    val = float(m.group(1))
    unit = (m.group(2) or "GB").upper()
    if unit == "TB":
        return val * 1000
    if unit in ("MB", "M"):
        return val / 1000
    return val


# ---------------------------------------------------------------------------
# 规则匹配
# ---------------------------------------------------------------------------
def _rule_int(rule: Any, name: str) -> int:
    raw = _g(rule, name)
    try:
        return int(float(raw)) if raw not in (None, "") else 0
    except (TypeError, ValueError):
        return 0


def _rule_checks(
    candidate: Any, rule: Any, sub: Any = None,
    missing_pairs: set | None = None,
) -> list[str]:
    """逐条规则检查，返回未命中原因列表（空 = 命中）。

    检查顺序与历史 match_rule 一致（首条失败原因保持兼容）。
    新条件（集数范围/画质下限/字幕要求/单集积分上限）为空/0 即不限，
    旧规则对象没有这些字段时同样不限。未知字段（大小/积分/集数）放行。
    """
    failures: list[str] = []
    if rule is None:
        return failures
    text = _candidate_text(candidate)
    text_low = text.lower()

    media_type = str(_g(rule, "media_type", default="") or "").lower()
    cand_type = str(_g(candidate, "media_type", default="") or _g(sub, "media_type", default="") or "").lower()
    if media_type and media_type != "all" and cand_type and media_type != cand_type:
        failures.append(f"类型不符（规则 {media_type}）")

    for word in split_words(_g(rule, "include_words", "include")):
        if word.lower() not in text_low:
            failures.append(f"缺少包含词「{word}」")
            break
    for word in split_words(_g(rule, "exclude_words", "exclude")):
        if word.lower() in text_low:
            failures.append(f"命中排除词「{word}」")
            break

    cand_rank = candidate_res_rank(candidate)
    # 画质下限：min_resolution（新）与 resolution（旧）取较严者
    min_res_text = str(_g(rule, "min_resolution", default="") or "")
    floor_rank = max(res_rank(_g(rule, "resolution", default="")), res_rank(min_res_text))
    if floor_rank and cand_rank and cand_rank < floor_rank:
        if min_res_text and res_rank(min_res_text) >= res_rank(_g(rule, "resolution", default="")):
            failures.append(f"画质不足（低于下限 {min_res_text}）")
        else:
            failures.append("分辨率低于规则要求")

    wait_upgrade = _truthy(_g(rule, "wait_upgrade")) or _truthy(_g(sub, "wait_upgrade"))
    target_res = _g(rule, "target_res") or _g(sub, "target_res")
    target_rank = res_rank(target_res)
    if wait_upgrade and target_rank and cand_rank < target_rank:
        failures.append("等待更高分辨率")

    # 字幕要求：zh=需中字（中字/国语/双语），any=需有字幕，空=不限
    subtitle_req = str(_g(rule, "subtitle_req", default="") or "").strip().lower()
    if subtitle_req in ("zh", "chinese", "中字"):
        if subtitle_score(candidate) < 1.0:
            failures.append("字幕不满足（需中字）")
    elif subtitle_req in ("any", "subtitle", "字幕"):
        if subtitle_score(candidate) <= 0.3:
            failures.append("字幕不满足（需有字幕）")

    size_gb = candidate_size_gb(candidate)
    if size_gb is not None:
        min_size = _size_value_gb(_g(rule, "min_size"))
        max_size = _size_value_gb(_g(rule, "max_size"))
        if min_size is not None and min_size > 0 and size_gb < min_size:
            failures.append(f"体积过小（{size_gb:.2f}GB）")
        if max_size is not None and max_size > 0 and size_gb > max_size:
            failures.append(f"体积过大（{size_gb:.2f}GB）")

    points = candidate_points(candidate)
    if _truthy(_g(rule, "free_only")):
        if points is None:
            failures.append("仅免费资源（积分未知）")
        elif points > 0:
            failures.append(f"非免费资源（{points} 积分）")
    max_points_i = _rule_int(rule, "max_points")
    if max_points_i > 0 and points is not None and points > max_points_i:
        failures.append(f"积分超上限（{points} > {max_points_i}）")
    # 单集积分上限：总积分 / 候选集数（集数未知按 1 集计）
    max_per_ep_i = _rule_int(rule, "max_points_per_ep")
    if max_per_ep_i > 0 and points is not None and points > 0:
        ep_count = max(len(candidate_episodes(candidate)), 1)
        per_ep = points / ep_count
        if per_ep > max_per_ep_i:
            failures.append(f"单集积分超上限（{per_ep:.1f} > {max_per_ep_i}）")

    pans = [normalize_pan(p) for p in split_words(_g(rule, "pans", "pan"))]
    pans = [p for p in pans if p]
    if pans:
        cand_pan = normalize_pan(_g(candidate, "pan_type", "pan", default="") or "")
        link = _g(candidate, "link", "share_link", "url")
        if not cand_pan and link is not None:
            cand_pan = _link_pan(link)
        needs_unlock = _truthy(_g(candidate, "needs_unlock", "need_unlock"))
        if cand_pan in ("magnet", "ed2k"):
            pass  # 离线链接由转存层选盘
        elif cand_pan and cand_pan not in pans:
            failures.append(f"网盘不符（{PAN_LABELS.get(cand_pan, cand_pan)}）")
        elif not cand_pan and not needs_unlock:
            failures.append("网盘未知")
        # needs_unlock 且网盘未知：解锁后才知道，放行

    min_eps_i = _rule_int(rule, "min_eps")
    cand_eps = candidate_episodes(candidate)
    if min_eps_i > 0 and cand_type == "tv":
        if cand_eps and len(cand_eps) < min_eps_i:
            failures.append(f"集数不足（{len(cand_eps)} < {min_eps_i}）")

    # 集数范围：候选集数须与 [ep_min, ep_max] 有交集（0 = 不限该侧）
    ep_min_i = _rule_int(rule, "ep_min")
    ep_max_i = _rule_int(rule, "ep_max")
    if (ep_min_i > 0 or ep_max_i > 0) and cand_eps:
        lo = ep_min_i or 1
        hi = ep_max_i or max(cand_eps)
        if not any(lo <= ep <= hi for ep in cand_eps):
            failures.append(f"集数不在范围（{lo}-{hi}）")

    uploader = str(_g(rule, "uploader", default="") or "").strip()
    if uploader:
        cand_uploader = str(_g(candidate, "uploader", default="") or "").strip()
        if cand_uploader and uploader.lower() not in cand_uploader.lower():
            failures.append(f"发布者不符（{cand_uploader}）")

    sources = [s.lower() for s in split_words(_g(rule, "sources", "source"))]
    if sources:
        cand_source = str(_g(candidate, "source", default="") or "").lower()
        if cand_source and cand_source not in sources:
            failures.append(f"来源不符（{cand_source}）")

    # 非缺集：候选集数与当前缺集无交集（解锁/转存只针对缺集）
    if missing_pairs is not None and cand_type == "tv":
        season_hint = 1
        try:
            season_hint = int(_g(sub, "season", default=1) or 1)
        except (TypeError, ValueError):
            season_hint = 1
        pairs = candidate_episode_pairs(candidate, season_hint)
        if pairs and not (pairs & set(missing_pairs)):
            failures.append("非缺集（候选集数已入库）")

    return failures


def match_rule(candidate: Any, rule: Any, sub: Any = None) -> tuple[bool, str]:
    """规则匹配：返回 (是否通过, 原因)。未知字段（大小/积分/集数）一律放行。"""
    if rule is None:
        return True, "无规则，默认通过"
    failures = _rule_checks(candidate, rule, sub)
    if failures:
        return False, failures[0]
    return True, "匹配"


def explain_rule_match(
    candidate: Any, rule: Any, sub: Any = None, missing_pairs: set | None = None
) -> dict[str, Any]:
    """规则命中解释：命中哪条规则、未命中原因（画质不足/积分超上限/非缺集等）。"""
    rule_name = str(_g(rule, "name", default="") or "默认规则") if rule is not None else "无规则"
    rule_id = _g(rule, "id") if rule is not None else None
    failures = _rule_checks(candidate, rule, sub, missing_pairs=missing_pairs)
    matched = not failures
    if matched:
        text = f"命中规则「{rule_name}」"
    else:
        text = f"未命中规则「{rule_name}」：" + "；".join(failures)
    return {
        "matched": matched,
        "rule_id": rule_id,
        "rule_name": rule_name,
        "failures": failures,
        "reason": failures[0] if failures else "匹配",
        "text": text,
    }

def candidate_is_new(
    candidate: Any,
    seen_rows: list[Any],
    *,
    wait_target_rank: int = 0,
) -> tuple[bool, str]:
    """与台账比对：有新集 → 新；同集更高分辨率 → 升级（目标已达成则不算）。"""
    seen_eps: set[int] = set()
    best_seen_rank = 0
    for row in seen_rows or []:
        ep_range = _g(row, "episode_range", "episodes")
        if ep_range:
            try:
                seen_eps |= set(extract_episodes(ep_range) or set())
            except Exception:
                pass
        rank = res_rank(_g(row, "res", "resolution", default=""))
        best_seen_rank = max(best_seen_rank, rank)

    cand_eps = candidate_episodes(candidate)
    cand_rank = candidate_res_rank(candidate)

    if cand_eps:
        new_eps = cand_eps - seen_eps
        if new_eps:
            return True, f"新增第{min(new_eps)}-{max(new_eps)}集" if len(new_eps) > 1 else f"新增第{min(new_eps)}集"
        if cand_rank > best_seen_rank:
            if wait_target_rank and best_seen_rank >= wait_target_rank:
                return False, "已达目标分辨率"
            return True, "分辨率升级"
        return False, "集数已收录"

    # 电影/无集数信息：靠 slug/link_hash 去重（调用方已查），这里只比分辨率升级
    if not seen_rows:
        return True, "新资源"
    if cand_rank > best_seen_rank:
        if wait_target_rank and best_seen_rank >= wait_target_rank:
            return False, "已达目标分辨率"
        return True, "分辨率升级"
    return False, "已收录同等或更优版本"


# ---------------------------------------------------------------------------
# 标题归一化（雷达匹配）
# ---------------------------------------------------------------------------
def normalize_title(text: Any) -> str:
    s = str(text or "").lower()
    s = s.translate(str.maketrans("０１２３４５６７８９", "0123456789"))
    s = re.sub(r"[\s\-_·・:：,，.。!！?？《》「」『』【】\[\]()（）/\\|]+", "", s)
    return s


def titles_match(sub_title: Any, post_title: Any, post_text: Any = "") -> bool:
    sub_norm = normalize_title(sub_title)
    if len(sub_norm) < 2:
        return False
    title_norm = normalize_title(post_title)
    if sub_norm in title_norm or (title_norm and title_norm in sub_norm):
        return True
    return sub_norm in normalize_title(post_text)

# ---------------------------------------------------------------------------
# 订阅引擎
# ---------------------------------------------------------------------------
class SubsEngine:
    def __init__(
        self,
        db: Any,
        settings: Any,
        clients: dict | None = None,
        transfer_engine: Any = None,
        notify: Any = None,
        license_manager: Any = None,
    ):
        self.db = db
        self.settings = settings
        self.license_manager = license_manager
        self.clients: dict[str, Any] = {}
        for key, client in (clients or {}).items():
            self.clients[normalize_pan(key) or str(key)] = client
            self.clients[str(key)] = client
        self.transfer_engine = transfer_engine
        self.notify = notify
        self._run_unlocks = 0
        self._notified_keys: set[str] = set()
        # 本轮已发合并更新通知的订阅：随后的「已追平」通知不再重复发
        self._merged_notified_sub_ids: set[Any] = set()
        # 本轮新候选汇总（run_once 收集，轮末合并一条 TG）
        self._round_new_candidates: list[dict[str, Any]] = []
        # 本轮请求治理：同轮相同查询去重缓存与按源请求计数
        self._round_search_cache: dict[tuple, list[Any]] = {}
        self._round_tmdb_cache: dict[str, Any] = {}
        self._round_search_stats: dict[str, int] = {}
        self._round_dedup_hits = 0
        self._round_tmdb_requests = 0

    # -- 基础设施 --
    def _license_blocked(self) -> bool:
        """授权门控：subs 功能位未开通时引擎入口全部停转。"""
        manager = self.license_manager
        return manager is not None and not manager.feature_allowed("subs")

    def _tg_enabled(self, event: str) -> bool:
        """TG 分事件开关（tg_notify_*，未单独设置时回落总开关，默认开）。"""
        try:
            from ...notify import tg_event_enabled

            return tg_event_enabled(self.settings, event)
        except Exception:
            return _setting_bool(self.settings, "tg_notify_enabled", True)

    async def _notify(self, text: str, buttons: Any = None, pending_links: Any = None):
        if self.notify is None:
            return
        # 解锁事件开关（未单独设置时回落 tg_notify_enabled 总开关）
        if not self._tg_enabled("unlock"):
            return
        # 签名预检选最富形态后只发一次：已推送后抛 TypeError 再换
        # 签名重发会重复推送，内部异常只记日志。
        attempts = []
        if buttons is not None:
            attempts.append(((text,), {"buttons": buttons,
                                       "pending_links": pending_links}))
            attempts.append(((text,), {"buttons": buttons}))
        attempts.append(((text,), {}))
        picked = pick_call_args(self.notify, attempts)
        if picked is None:
            log.warning("订阅通知签名不兼容，跳过发送")
            return
        try:
            await _await_maybe(self.notify(*picked[0], **picked[1]))
        except Exception:
            log.exception("订阅通知发送失败")

    async def _notify_event(self, event: str, text: str):
        """按分事件开关发送 TG（new_candidate / daily_briefing 等）。"""
        if self.notify is None or not self._tg_enabled(event):
            return
        try:
            await _await_maybe(self.notify(text))
        except Exception:
            log.exception("TG 通知发送失败 event=%s", event)

    # -- TG 降噪：持久去重（预算/积分/解锁失败按日、按候选） --
    #: 去重状态设置键：JSON {去重键: 日期}，内部状态键免审计。
    _DEDUP_SETTING_KEY = "tg_notify_dedup_state"

    def _notify_dedup_claim(self, key: str,
                            events: tuple[str, ...] = ("unlock",)) -> bool:
        """持久去重认领：同 key 当天首次返回 True（应发送）并落库。

        此前只用内存 _notified_keys 且每轮清空，预算/积分不足通知
        每 30 分钟重复发；现落 settings 跨轮次/重启去重，按本地
        日期滚动（次日同 key 可再发一条）。过期条目顺手清理。
        通知通道未配置/相关开关全关时不认领（开关打开后仍能收到）。
        """
        if self.notify is None or not any(
                self._tg_enabled(event) for event in events):
            return False
        today = datetime.now().astimezone().date().isoformat()
        state: dict[str, str] = {}
        raw = _setting(self.settings, self._DEDUP_SETTING_KEY, "")
        if raw:
            try:
                parsed = json.loads(str(raw))
                if isinstance(parsed, dict):
                    state = {str(k): str(v) for k, v in parsed.items()}
            except (TypeError, ValueError):
                state = {}
        # 只保留近 7 天条目，防状态无限膨胀
        cutoff = (datetime.now().astimezone().date().toordinal() - 7)
        state = {
            k: v for k, v in state.items()
            if _dedup_date_ordinal(v) >= cutoff
        }
        if state.get(key) == today:
            return False
        state[key] = today
        if len(state) > 500:
            state = dict(sorted(state.items(), key=lambda kv: kv[1])[-500:])
        _sset_util(self.settings, self._DEDUP_SETTING_KEY,
                   json.dumps(state, ensure_ascii=False),
                   on_error="log", dict_mode="str")
        # 同轮内存集合保留：settings 写失败时同轮仍去重
        if key in self._notified_keys:
            return False
        self._notified_keys.add(key)
        return True

    async def _notify_merged_transfer(self, text: str) -> bool:
        """一集更新的合并通知（解锁+转存只发这一条）。

        转存引擎侧通知已在调用时以 notify=False 抑制；本条同时
        代表解锁与转存结果，任一分开关（unlock/transfer）开着
        就发送，两者都关才静默。返回是否实际发送。
        """
        if self.notify is None:
            return False
        if not (self._tg_enabled("unlock") or self._tg_enabled("transfer")):
            return False
        try:
            await _await_maybe(self.notify(text))
            return True
        except Exception:
            log.exception("合并转存通知发送失败")
            return False

    # -- 解锁门控 --
    def unlock_gate_status(self) -> tuple[bool, str]:
        """全局解锁门控：(是否开启, 关闭原因)。

        门控语义（与生产一致）：auto_unlock 关，或 unlock_daily_max /
        unlock_max_per_run 为 0，即暂停解锁。手动解锁同样受此门控。
        """
        if not _setting_bool(self.settings, "auto_unlock", True):
            return False, "自动解锁已关闭"
        per_run_max = _setting_int_any(
            self.settings, ("unlock_max_per_run", "unlock_per_run_max"), 12
        )
        if per_run_max == 0:
            return False, "单轮解锁上限为 0"
        daily_max = _setting_int(self.settings, "unlock_daily_max", 50)
        if daily_max == 0:
            return False, "每日解锁上限为 0"
        return True, ""

    def _client(self, name: str) -> Any:
        return self.clients.get(name) or self.clients.get(normalize_pan(name))

    def _log(self, level: str, message: str):
        _add_log(self.db, level, "tesee_subs", message)

    # -- 数据访问（models 优先，SQL 兜底） --
    def _list_subs(self) -> list[Any]:
        models = _load_models()
        if models is not None and self.db is not None:
            fn = getattr(models, "list_subs", None)
            if callable(fn):
                try:
                    return list(fn(self.db) or [])
                except Exception:
                    log.exception("models.list_subs 失败，退回 SQL")
        return _rows(self.db, "SELECT * FROM tesee_subs ORDER BY id")

    def _get_rule(self, sub: Any) -> Any:
        rule_id = _g(sub, "rule_id")
        if rule_id:
            models = _load_models()
            if models is not None and self.db is not None:
                fn = getattr(models, "get_rule", None)
                if callable(fn):
                    try:
                        rule = fn(self.db, int(rule_id))
                        if rule is not None:
                            return rule
                    except Exception:
                        log.exception("models.get_rule 失败，退回 SQL")
            row = _row(self.db, "SELECT * FROM tesee_sub_rules WHERE id = ?", (rule_id,))
            if row:
                return row
        return SimpleNamespace(
            id=None, name="默认", media_type=_g(sub, "media_type", default=""),
            include_words="", exclude_words="", resolution="", uploader="",
            sources="", min_size=None, max_size=None, max_points=0, free_only=0,
            pans=_g(sub, "pan_pref", default="") or "", min_eps=0,
            auto_unlock=1, auto_transfer=1,
            wait_upgrade=_g(sub, "wait_upgrade", default=0),
            target_res=_g(sub, "target_res", default=""),
        )

    def _seen_rows(self, sub_id: Any) -> list[Any]:
        models = _load_models()
        if models is not None and self.db is not None and sub_id is not None:
            fn = getattr(models, "list_seen", None)
            if callable(fn):
                try:
                    return list(fn(self.db, int(sub_id)) or [])
                except Exception:
                    log.exception("models.list_seen 失败，退回 SQL")
        return _rows(self.db, "SELECT * FROM tesee_sub_seen WHERE sub_id = ? ORDER BY id", (sub_id,))

    def _has_seen(self, sub_id: Any, slug: str, link_hash: str, source: str = "") -> bool:
        models = _load_models()
        if models is not None and self.db is not None and sub_id is not None:
            fn = getattr(models, "has_seen", None)
            if callable(fn):
                try:
                    return bool(fn(
                        self.db, int(sub_id),
                        source=source or None, slug=slug or None,
                        link_hash=link_hash or None,
                    ))
                except Exception:
                    log.exception("models.has_seen 失败，退回 SQL")
        if slug:
            if _row(self.db, "SELECT id FROM tesee_sub_seen WHERE sub_id = ? AND slug = ?", (sub_id, slug)):
                return True
        if link_hash:
            if _row(self.db, "SELECT id FROM tesee_sub_seen WHERE sub_id = ? AND link_hash = ?", (sub_id, link_hash)):
                return True
        return False

    def _record_seen(self, sub: Any, candidate: Any, source: str, link: Any = None):
        sub_id = _g(sub, "id")
        slug = str(_g(candidate, "slug", "id", default="") or "")
        link_hash = _link_hash(link) if link is not None else _link_hash(_g(candidate, "link", "url"))
        eps = candidate_episodes(candidate)
        ep_text = ""
        if eps:
            try:
                ep_text = str(format_episode_range(eps) or "")
            except Exception:
                ep_text = f"第{min(eps)}-{max(eps)}集" if len(eps) > 1 else f"第{min(eps)}集"
        if not ep_text:
            ep_text = str(_g(candidate, "episode_range", default="") or "")
        res = str(_g(candidate, "res", "resolution", default="") or "")
        size_text = str(_g(candidate, "size_text", default="") or "")
        link_url = _link_url(link) if link is not None else _link_url(_g(candidate, "link", "url"))
        models = _load_models()
        if models is not None and self.db is not None and sub_id is not None:
            fn = getattr(models, "record_seen", None)
            if callable(fn):
                try:
                    fn(
                        self.db, int(sub_id), source=source, slug=slug,
                        episode_range=ep_text, res=res, size_text=size_text,
                        link=link_url, link_hash=link_hash,
                    )
                    return
                except Exception:
                    log.exception("models.record_seen 失败，退回 SQL")
        _exec(
            self.db,
            "INSERT INTO tesee_sub_seen(sub_id, source, slug, episode_range, res, size_text, link_hash, ts) "
            "VALUES(?, ?, ?, ?, ?, ?, ?, ?)",
            (sub_id, source, slug, ep_text, res, size_text, link_hash, _now_iso()),
        )

    def _count_unlocks_today(self) -> int:
        start = _today_start_epoch()
        count = 0
        for row in _rows(self.db, "SELECT ts, status FROM tesee_unlock_log ORDER BY id DESC LIMIT 500"):
            if _ts_epoch(row.get("ts")) >= start and str(row.get("status") or "") == "ok":
                count += 1
        return count

    def _record_unlock(self, **fields: Any) -> Any:
        models = _load_models()
        if models is not None and self.db is not None:
            fn = getattr(models, "add_unlock_log", None)
            if callable(fn):
                try:
                    return fn(self.db, **fields)
                except Exception:
                    log.exception("models.add_unlock_log 失败，退回 SQL")
        if self.db is not None:
            data = {"ts": _now_iso()}
            for col in ("source", "sub_id", "title", "slug", "pan_type", "points_before",
                        "points_after", "link", "episode_range", "size_text", "res", "status", "error"):
                data[col] = fields.get(col)
            try:
                return self.db.insert("tesee_unlock_log", data)
            except Exception:
                log.exception("unlock_log 写入失败")
        return None

    def _mark_unlock_terminal(self, unlock_id: Any, status: str, msg: str):
        """把解锁记录同步标记为转存终态，使 _find_ok_unlock 不再凭它重试死链接。"""
        if unlock_id is None or self.db is None:
            return
        models = _load_models()
        if models is not None:
            fn = getattr(models, "update_unlock_log", None)
            if callable(fn):
                try:
                    fn(self.db, int(unlock_id), status=status, error=msg[:300])
                    return
                except Exception:
                    log.exception("models.update_unlock_log 失败，退回 SQL")
        _exec(
            self.db,
            "UPDATE tesee_unlock_log SET status = ?, error = ? WHERE id = ?",
            (status, msg[:300], unlock_id),
        )

    def _update_sub_state(self, sub: Any, state: str | None, reason: str | None, touch_check: bool = True):
        sub_id = _g(sub, "id")
        if sub_id is None:
            return
        fields: dict[str, Any] = {}
        if state is not None:
            fields["state"] = state
        if reason is not None:
            fields["state_reason"] = reason
        if touch_check:
            fields["last_check"] = _now_iso()
        if not fields:
            return
        models = _load_models()
        if models is not None and self.db is not None:
            fn = getattr(models, "update_sub", None)
            if callable(fn):
                try:
                    fn(self.db, int(sub_id), **fields)
                    return
                except Exception:
                    log.exception("models.update_sub 失败，退回 SQL")
        sets = [f"{k} = ?" for k in fields]
        params = list(fields.values()) + [sub_id]
        _exec(self.db, f"UPDATE tesee_subs SET {', '.join(sets)} WHERE id = ?", tuple(params))

    def _sub_progress_reason(self, sub: Any, candidate: Any, seen_rows: list[dict]) -> tuple[str, str]:
        """计算 (state, state_reason)：已完结 / 已追至第n集（附缺集数）。"""
        media_type = str(_g(sub, "media_type", default="") or "").lower()
        if media_type == "movie":
            return "done", "已转存"
        eps: set[int] = set()
        for row in seen_rows:
            ep_range = _g(row, "episode_range")
            if ep_range:
                try:
                    eps |= set(extract_episodes(ep_range) or set())
                except Exception:
                    pass
        eps |= candidate_episodes(candidate)
        if candidate_is_complete(candidate):
            return "done", "已完结"
        if not eps:
            return "following", "追更中"
        highest = max(eps)
        total = candidate_total_eps(candidate)
        missing = [e for e in range(1, highest + 1) if e not in eps]
        if total and total > highest:
            return "following", f"已追至第{highest}集，还缺{total - highest}集"
        if missing:
            return "following", f"已追至第{highest}集，还缺{len(missing)}集"
        return "following", f"已追至第{highest}集"

    # -- 集数跟踪 / 候选落库 --
    def _sub_season(self, sub: Any) -> int:
        try:
            return int(_g(sub, "season", default=1) or 1)
        except (TypeError, ValueError):
            return 1

    def _stored_owned(self, sub: Any) -> set:
        return pairs_from_json(_g(sub, "owned_eps_json", default="[]") or "[]")

    def _inferred_owned(self, sub: Any) -> set:
        """无 Emby 时以转存成功记录推算已入库集数。"""
        sub_id = _g(sub, "id")
        if self.db is None or sub_id is None:
            return set()
        texts: list[str] = []
        models = _load_models()
        if models is not None:
            fn = getattr(models, "successful_transfer_episodes", None)
            if callable(fn):
                try:
                    texts = list(fn(self.db, int(sub_id)) or [])
                except Exception:
                    texts = []
        if not texts:
            rows = _rows(
                self.db,
                "SELECT u.episode_range AS episode_range FROM tesee_transfers t "
                "JOIN tesee_unlock_log u ON u.id = t.unlock_id "
                "WHERE u.sub_id = ? AND t.status IN ('ok', 'exists')",
                (sub_id,),
            )
            texts = [str(r.get("episode_range") or "") for r in rows]
        # 已转存候选的集数同样计入（与转存记录互为补充）
        cand_rows = _rows(
            self.db,
            "SELECT episodes_json FROM tesee_candidates WHERE sub_id = ? AND status = 'transferred'",
            (sub_id,),
        )
        owned = owned_from_episode_texts(texts, self._sub_season(sub))
        for row in cand_rows:
            owned |= pairs_from_json(row.get("episodes_json") or "[]")
        return owned

    def _transfer_facts(self, sub_id: Any) -> dict[str, Any]:
        """该订阅的转存事实：是否有成功转存、最近一次转存状态。

        成功 = 转存记录 ok/exists，或候选已 transferred（重试队列成功
        也落转存记录，两者互为补充）。最近状态取转存记录最大 id 一行。
        """
        facts: dict[str, Any] = {"has_success": False, "latest_status": ""}
        if self.db is None or sub_id is None:
            return facts
        rows = _rows(
            self.db,
            "SELECT t.status AS status FROM tesee_transfers t "
            "JOIN tesee_unlock_log u ON u.id = t.unlock_id "
            "WHERE u.sub_id = ? ORDER BY t.id DESC",
            (sub_id,),
        )
        if rows:
            facts["latest_status"] = str(rows[0].get("status") or "")
            facts["has_success"] = any(
                str(r.get("status") or "") in ("ok", "exists") for r in rows
            )
        if not facts["has_success"]:
            cand = _rows(
                self.db,
                "SELECT id FROM tesee_candidates "
                "WHERE sub_id = ? AND status = 'transferred' LIMIT 1",
                (sub_id,),
            )
            facts["has_success"] = bool(cand)
        return facts

    def _local_movie_in_library(self, sub: Any) -> bool | None:
        """电影是否已在本地媒体库入库：True/False；无 TMDB/无库返回 None。

        2026-12-11 起改查本地 ms_items（旧 Emby 已删除）：按 tmdb_id
        找 type=movie 条目。查到时回填 emby_item_id 为本地条目 id
        （字段沿用旧名，供详情跳转）。
        """
        if self.db is None:
            return None
        tmdb_raw = str(_g(sub, "tmdb_id", default="") or "").strip()
        if not tmdb_raw:
            return None
        try:
            tmdb_id = int(tmdb_raw)
        except (TypeError, ValueError):
            return None
        try:
            row = self.db.query_one(
                "SELECT id FROM ms_items WHERE type='movie' AND tmdb_id=? "
                "ORDER BY id LIMIT 1",
                (tmdb_id,),
            )
        except Exception as exc:
            self._log("warning", f"本地库电影入库查询失败 《{_g(sub, 'title', default='')}》：{exc}")
            return None
        if not row:
            return False
        local_id = str(row.get("id") or "")
        if local_id and local_id != str(_g(sub, "emby_item_id", default="") or ""):
            self._update_sub_fields(sub, {"emby_item_id": local_id})
            try:
                sub.emby_item_id = local_id
            except Exception:
                pass
        return True

    def _local_owned(self, sub: Any) -> set | None:
        """本地媒体库已入库集数集合 {(season, episode)}。

        2026-12-11 起改查本地 ms_items（旧 Emby 已删除）：按 series
        的 tmdb_id 找剧行，再取其季/集子行（集行 parent 可能是季行
        或直接挂剧行，两种都覆盖）。无 TMDB/无库返回 None（回落推算）。
        """
        if self.db is None:
            return None
        tmdb_raw = str(_g(sub, "tmdb_id", default="") or "").strip()
        if not tmdb_raw:
            return None
        try:
            tmdb_id = int(tmdb_raw)
        except (TypeError, ValueError):
            return None
        try:
            rows = _rows(
                self.db,
                "SELECT e.season_no AS s_no, e.episode_no AS e_no, "
                "se.season_no AS season_s_no "
                "FROM ms_items e "
                "JOIN ms_items se ON e.parent_id = se.id "
                "LEFT JOIN ms_items sr ON se.parent_id = sr.id "
                "WHERE e.type='episode' AND ("
                "(se.type='season' AND sr.type='series' AND sr.tmdb_id=?) "
                "OR (se.type='series' AND se.tmdb_id=?))",
                (tmdb_id, tmdb_id),
            )
        except Exception as exc:
            self._log("warning", f"本地库已入库查询失败 《{_g(sub, 'title', default='')}》：{exc}")
            return None
        owned: set = set()
        for r in rows:
            try:
                ep = int(r.get("e_no") or 0)
            except (TypeError, ValueError):
                continue
            if ep <= 0:
                continue
            season_val = r.get("s_no")
            if season_val in (None, ""):
                season_val = r.get("season_s_no")
            try:
                season = int(season_val or 1)
            except (TypeError, ValueError):
                season = 1
            owned.add((season, ep))
        return owned

    # -- 订阅请求量治理（搜索退避 / 同轮去重 / TMDB 回填节流） --
    def _backoff_cfg(self) -> tuple[bool, int, int]:
        enabled = _setting_bool(self.settings, "subs_search_backoff_enabled", True)
        base = _setting_int(self.settings, "subs_search_backoff_base_sec", 1800)
        cap = _setting_int(self.settings, "subs_search_backoff_max_sec", 21600)
        return enabled, max(60, base), max(max(60, base), cap)

    def _search_signature(self, sub: Any, tracking: dict) -> str:
        return missing_signature(
            _g(sub, "media_type", default=""),
            tracking.get("missing") or set(),
            total_eps=_g(sub, "total_eps", default=0),
            candidate_max_ep=tracking.get("candidate_max_ep")
            or _g(sub, "candidate_max_ep", default=0),
            completed=tracking.get("completed", False),
        )

    def _should_skip_search(self, sub: Any, sig: str, now_epoch: float,
                            force: bool) -> bool:
        """退避判定：已搜索过、缺集签名未变、未到 next_search_at 才跳过。

        新订阅（last_search_at 空）与手动触发（force）永不跳过；
        缺集签名变化（入库/转存/总集数变化）立即恢复搜索。
        """
        if force:
            return False
        enabled, _base, _cap = self._backoff_cfg()
        if not enabled:
            return False
        if not str(_g(sub, "last_search_at", default="") or ""):
            return False
        try:
            if int(_g(sub, "search_backoff_streak", default=0) or 0) < 1:
                return False  # streak=0（上轮有候选）下轮照常搜索
        except (TypeError, ValueError):
            return False
        if sig != str(_g(sub, "last_search_sig", default="") or ""):
            return False
        next_at = _ts_epoch(_g(sub, "next_search_at", default=""))
        return next_at > now_epoch

    def _record_search_outcome(self, sub: Any, sig_before: str,
                               sig_after: str, found_any: bool,
                               had_error: bool, now_epoch: float) -> None:
        """搜索后更新退避状态：无候选且缺集未变 → streak+1 拉长间隔；
        有候选/缺集变化/源报错 → streak 清零、下轮正常搜索。"""
        enabled, base, cap = self._backoff_cfg()
        try:
            streak = int(_g(sub, "search_backoff_streak", default=0) or 0)
        except (TypeError, ValueError):
            streak = 0
        if enabled and not found_any and not had_error \
                and sig_after == sig_before:
            streak += 1
        else:
            streak = 0
        delay = search_backoff_delay(streak, base, cap) if enabled else base
        fields = {
            "search_backoff_streak": streak,
            "next_search_at": _iso_at(now_epoch + delay),
            "last_search_sig": sig_after,
            "last_search_at": _iso_at(now_epoch),
        }
        self._update_sub_fields(sub, fields)
        for key, value in fields.items():
            try:
                setattr(sub, key, value)
            except Exception:
                pass

    async def _tmdb_tv_detail(self, tmdb_id: str) -> dict | None:
        """TMDB tv 详情：同轮同 tmdb_id 去重（多订阅同剧只查一次）。"""
        if tmdb_id in self._round_tmdb_cache:
            self._round_dedup_hits += 1
            cached = self._round_tmdb_cache[tmdb_id]
            return cached if isinstance(cached, dict) else None
        client = self._client("tmdb")
        if client is None or not callable(getattr(client, "details", None)):
            return None
        self._round_tmdb_requests += 1
        try:
            detail = await _await_maybe(client.details(tmdb_id, "tv"))
        except Exception:
            self._round_tmdb_cache[tmdb_id] = None
            raise
        self._round_tmdb_cache[tmdb_id] = detail
        return detail if isinstance(detail, dict) else None

    async def _backfill_tmdb_total(self, sub: Any) -> None:
        """TMDB 总集数/状态回填：total_eps 为 0 或剧未完结时补查（失败不阻塞）。

        季集数取订阅所属季的 episode_count（无该季时单季剧用
        number_of_episodes）。请求量治理：已完结剧永不重查；连载剧
        至多每 subs_tmdb_backfill_interval_sec（默认 6h）查一次
        （tmdb_checked_at 落盘），新订阅（未查过）立即查；同轮
        同 tmdb_id 去重。TMDB 客户端另有响应 TTL 缓存兜底。
        """
        if str(_g(sub, "media_type", default="") or "").lower() != "tv":
            return
        tmdb_id = str(_g(sub, "tmdb_id", default="") or "").strip()
        if not tmdb_id:
            return
        status = str(_g(sub, "tmdb_status", default="") or "")
        try:
            total = int(_g(sub, "total_eps", default=0) or 0)
        except (TypeError, ValueError):
            total = 0
        if total > 0 and status in ("Ended", "Canceled"):
            return
        interval = _setting_int(
            self.settings, "subs_tmdb_backfill_interval_sec", 21600)
        checked_at = _ts_epoch(_g(sub, "tmdb_checked_at", default=""))
        if interval > 0 and checked_at > 0:
            import time as _time

            if _time.time() - checked_at < interval:
                return
        client = self._client("tmdb")
        if client is None or not callable(getattr(client, "details", None)):
            return
        try:
            detail = await self._tmdb_tv_detail(tmdb_id)
        except Exception as exc:
            self._log("warning", f"TMDB 总集数回填失败 《{_g(sub, 'title', default='')}》：{exc}")
            return
        if not isinstance(detail, dict):
            return
        # 查成功即记时刻（即便集数未变），节流窗口从此刻起算
        self._update_sub_fields(sub, {"tmdb_checked_at": _now_iso()})
        try:
            sub.tmdb_checked_at = _now_iso()
        except Exception:
            pass
        season = self._sub_season(sub)
        new_total = 0
        seasons = detail.get("seasons") or []
        for row in seasons:
            if isinstance(row, dict) and int(row.get("season_number") or 0) == season:
                new_total = int(row.get("episode_count") or 0)
                break
        if not new_total and len([s for s in seasons if isinstance(s, dict) and int(s.get("season_number") or 0) > 0]) <= 1:
            new_total = int(detail.get("number_of_episodes") or 0)
        new_status = str(detail.get("status") or "")
        fields: dict[str, Any] = {}
        if new_total > 0 and new_total != total:
            fields["total_eps"] = new_total
        if new_status and new_status != status:
            fields["tmdb_status"] = new_status
        if not fields:
            return
        self._update_sub_fields(sub, fields)
        for key, value in fields.items():
            try:
                setattr(sub, key, value)
            except Exception:
                pass
        self._log(
            "info",
            f"《{_g(sub, 'title', default='')}》TMDB 回填：总集数 {fields.get('total_eps', total)}"
            f"（状态 {fields.get('tmdb_status', status) or '未知'}）",
        )

    def _update_sub_fields(self, sub: Any, fields: dict[str, Any]):
        sub_id = _g(sub, "id")
        if sub_id is None or not fields:
            return
        models = _load_models()
        if models is not None and self.db is not None:
            fn = getattr(models, "update_sub", None)
            if callable(fn):
                try:
                    fn(self.db, int(sub_id), **fields)
                    return
                except Exception:
                    log.exception("models.update_sub 失败，退回 SQL")
        sets = [f"{k} = ?" for k in fields]
        values = [
            (1 if v else 0) if isinstance(v, bool) else v for v in fields.values()
        ]
        _exec(self.db, f"UPDATE tesee_subs SET {', '.join(sets)} WHERE id = ?",
              tuple(values) + (sub_id,))

    def _pending_candidate_count(self, sub_id: Any, missing: set) -> int:
        """待处理且覆盖缺集的候选数（完成判定用）。"""
        if self.db is None or sub_id is None or not missing:
            return 0
        rows = _rows(
            self.db,
            "SELECT episodes_json FROM tesee_candidates "
            "WHERE sub_id = ? AND status IN ('pending', 'unlocked')",
            (sub_id,),
        )
        count = 0
        for row in rows:
            if pairs_from_json(row.get("episodes_json") or "[]") & missing:
                count += 1
        return count

    async def refresh_tracking(
        self,
        sub: Any,
        *,
        candidate_max_ep: int | None = None,
        seen_complete_candidate: bool = False,
        extra_owned: set | None = None,
        notify_completion: bool = False,
    ) -> dict[str, Any]:
        """刷新集数跟踪：已入库（本地库实查 ∪ 转存推算）→ 缺集 → 完成判定。

        落库 owned/missing/completed 等字段；状态变 done（已完结）且
        notify_completion 时发 TG 完成通知。返回跟踪字典。
        """
        season = self._sub_season(sub)
        media_type = str(_g(sub, "media_type", default="") or "").lower()
        # 已入库综合判定：本地 ms_items 实查 ∪ 成功转存推算。转存成功后
        # 扫描尚未入库时推算补位；无 TMDB 时纯推算（与旧口径一致）。
        local_owned = self._local_owned(sub)
        owned = set(local_owned or set()) | self._inferred_owned(sub)
        if extra_owned:
            owned |= set(extra_owned)
        prev_candidate_max = 0
        try:
            prev_candidate_max = int(_g(sub, "candidate_max_ep", default=0) or 0)
        except (TypeError, ValueError):
            prev_candidate_max = 0
        total_eps = 0
        try:
            total_eps = int(_g(sub, "total_eps", default=0) or 0)
        except (TypeError, ValueError):
            total_eps = 0
        cand_max = max(prev_candidate_max, int(candidate_max_ep or 0), max_episode_of(owned, season))
        if total_eps > 0 and cand_max > total_eps:
            # 存量自愈：候选最新集数被异名资源污染超过 TMDB 总集数时钳制，
            # 缺集/完成状态随本次刷新重算（幻影缺集随之消失）
            self._log(
                "warning",
                f"《{_g(sub, 'title', default='')}》candidate_max_ep={cand_max} 超过 "
                f"TMDB 总集数 {total_eps}，已钳制并重算缺集",
            )
            cand_max = clamp_candidate_max(cand_max, total_eps)
        tmdb_status = str(_g(sub, "tmdb_status", default="") or "")
        # 旧数据 total_eps 仅在 Ended 时写入：状态为空且总集数已知按已完结
        series_ended = tmdb_status in ("Ended", "Canceled") or (total_eps > 0 and not tmdb_status)
        if media_type == "movie":
            # 电影完成判定综合两路事实：本地库按 TMDB 查到条目（回填
            # emby_item_id 为本地 id），或已有成功转存。state_reason
            # 每轮按最新事实重算，旧失败在成功后不再展示。
            facts = self._transfer_facts(_g(sub, "id"))
            in_library = self._local_movie_in_library(sub)
            completed = bool(in_library) or bool(facts["has_success"])
            if in_library:
                reason = "已入库"
            elif facts["has_success"]:
                reason = "已转存，等待入库"
            elif facts["latest_status"]:
                reason = f"转存失败（{facts['latest_status']}）"
            else:
                reason = "等待资源"
            was_completed = _truthy(_g(sub, "completed"))
            fields = {
                "owned_eps_count": 1 if completed else 0,
                "owned_eps_json": pairs_to_json(owned),
                "candidate_max_ep": cand_max,
                "missing_eps_json": "[]",
                "completed": completed,
                "state_reason": reason,
            }
            if completed:
                fields["state"] = "done"
                if not was_completed:
                    fields["completed_at"] = _now_iso()
            else:
                if was_completed:
                    fields["completed_at"] = ""
                if str(_g(sub, "state", default="") or "") != "paused":
                    fields["state"] = "following"
            self._update_sub_fields(sub, fields)
            for key, value in fields.items():
                try:
                    setattr(sub, key, value)
                except Exception:
                    pass
            tracking = {
                "owned": owned, "missing": set(), "candidate_max_ep": cand_max,
                "completed": completed, "finished": completed,
                "target_eps": 0, "reason": reason,
            }
            if notify_completion and completed and not was_completed:
                await self._notify(
                    f"🎉 《{_g(sub, 'title', default='')}》已入库：{reason}。"
                )
            return tracking
        # 先算缺集再数待处理候选（完成判定需要 pending 数）
        from .tracking import compute_missing

        missing = compute_missing(owned, cand_max, season=season, total_eps=total_eps)
        pending = self._pending_candidate_count(_g(sub, "id"), missing)
        result = evaluate_completion(
            owned, cand_max, season=season, total_eps=total_eps,
            series_ended=series_ended,
            seen_complete_candidate=seen_complete_candidate,
            pending_new_count=pending,
        )
        was_completed = _truthy(_g(sub, "completed"))
        was_done = str(_g(sub, "state", default="") or "") == "done"
        fields: dict[str, Any] = {
            "owned_eps_count": len({e for s, e in owned if s == season}),
            "owned_eps_json": pairs_to_json(owned),
            "candidate_max_ep": cand_max,
            "missing_eps_json": pairs_to_json(result["missing"]),
            "completed": bool(result["completed"]),
        }
        if result["completed"] and not was_completed:
            fields["completed_at"] = _now_iso()
        elif not result["completed"] and was_completed:
            fields["completed_at"] = ""
        # state_reason 每轮按最新事实重算，不粘滞旧失败/旧检查错误：
        # 完结/追平 > 缺集进度（附最近转存失败）> 最近转存失败 > 等待资源。
        facts = self._transfer_facts(_g(sub, "id"))
        latest = str(facts["latest_status"] or "")
        latest_failed = bool(latest) and latest not in ("ok", "exists")
        if result["finished"]:
            fields["state"] = "done"
            fields["state_reason"] = result["reason"]
        elif was_done and result["missing"]:
            # 曾完结但重算后又有缺集（口径修正/新集上线）：状态回落追更中
            fields["state"] = "following"
            fields["state_reason"] = result["reason"]
        elif result["completed"]:
            fields["state_reason"] = result["reason"]
        elif result["missing"]:
            highest = max_episode_of(owned, season)
            reason = (
                f"已追至第{highest}集，还缺{len(result['missing'])}集" if highest
                else f"还缺{len(result['missing'])}集"
            )
            if latest_failed:
                reason += f" · 最近转存失败（{latest}）"
            fields["state_reason"] = reason
        elif latest_failed:
            fields["state_reason"] = f"转存失败（{latest}）"
        elif owned:
            fields["state_reason"] = f"已追至第{max_episode_of(owned, season)}集"
        else:
            fields["state_reason"] = "等待资源"
        self._update_sub_fields(sub, fields)
        # 同步内存对象（后续逻辑读最新跟踪）
        for key, value in fields.items():
            try:
                setattr(sub, key, value)
            except Exception:
                pass
        tracking = {
            "owned": owned, "missing": result["missing"],
            "candidate_max_ep": cand_max, "completed": result["completed"],
            "finished": result["finished"], "target_eps": result["target_eps"],
            "reason": result["reason"], "pending": pending,
        }
        if notify_completion and result["completed"] and not was_completed:
            title = str(_g(sub, "title", default="") or "")
            if result["finished"]:
                await self._notify(
                    f"🎉 《{title}》已完结：{result['reason']}，已入库 {fields['owned_eps_count']} 集。"
                )
            elif _g(sub, "id") not in self._merged_notified_sub_ids:
                # 本轮刚发过合并更新通知（含已追至第 n 集）时不重复发；
                # 非转存触发的追平（如本地入库扫描发现）仍通知。
                await self._notify(
                    f"✅ 《{title}》{result['reason']}，已追平最新候选集数。"
                )
        return tracking

    def _record_candidate(
        self, sub: Any, rule: Any, candidate: Any, source: str,
        missing_pairs: set | None = None,
    ) -> tuple[Any, bool, dict[str, Any]]:
        """候选落库（upsert）：评分 + 规则解释 + 状态。返回 (行, 是否新建, 解释)。"""
        explain = explain_rule_match(candidate, rule, sub, missing_pairs=missing_pairs)
        score, _breakdown = score_candidate(
            candidate, parse_weights(self.settings),
            parse_source_priority(self.settings), source=source,
        )
        sub_id = _g(sub, "id")
        if self.db is None or sub_id is None:
            return None, False, explain
        season = self._sub_season(sub)
        pairs = candidate_episode_pairs(candidate, season)
        link = _candidate_link(candidate)
        status = "pending" if explain["matched"] else "skipped"
        models = _load_models()
        row = None
        created = False
        if models is not None and callable(getattr(models, "upsert_candidate", None)):
            try:
                cand_id, created = models.upsert_candidate(
                    self.db, int(sub_id),
                    source=source,
                    slug=str(_g(candidate, "slug", "id", default="") or ""),
                    resource_id=str(_g(candidate, "resource_id", default="") or ""),
                    ticket=str(_g(candidate, "ticket", default="") or ""),
                    tmdb_id=str(_g(candidate, "tmdb_id", default="") or ""),
                    title=str(_g(candidate, "title", default="") or ""),
                    episode_range=str(_g(candidate, "episode_range", default="") or "")
                    or (f"第{min(p[1] for p in pairs)}-{max(p[1] for p in pairs)}集" if pairs else ""),
                    episodes_json=pairs_to_json(pairs),
                    season=season,
                    res=str(_g(candidate, "res", "resolution", default="") or ""),
                    size_text=str(_g(candidate, "size_text", default="") or ""),
                    size_bytes=int(_g(candidate, "size_bytes", default=0) or 0)
                    if isinstance(_g(candidate, "size_bytes", default=0), (int, float)) else 0,
                    points=candidate_points(candidate) or 0,
                    pan_type=normalize_pan(_g(candidate, "pan_type", "pan", default="") or ""),
                    needs_unlock=_truthy(_g(candidate, "needs_unlock", "need_unlock")),
                    link=_link_url(link) if link is not None else "",
                    access_code=_link_code(link) if link is not None else "",
                    score=score,
                    rule_id=_g(rule, "id") if rule is not None else None,
                    rule_matched=bool(explain["matched"]),
                    rule_explanation=explain["text"],
                    status=status,
                )
                get_fn = getattr(models, "get_candidate", None)
                if callable(get_fn):
                    row = get_fn(self.db, int(cand_id))
            except Exception:
                log.exception("候选落库失败")
        return row, created, explain

    def _set_candidate_status(self, cand_row: Any, status: str, **fields: Any):
        if cand_row is None:
            return
        cand_id = _g(cand_row, "id")
        if cand_id is None or self.db is None:
            return
        models = _load_models()
        if models is not None and callable(getattr(models, "update_candidate", None)):
            try:
                models.update_candidate(self.db, int(cand_id), status=status, **fields)
                try:
                    cand_row.status = status  # type: ignore[attr-defined]
                except Exception:
                    pass
                return
            except Exception:
                log.exception("候选状态更新失败")
        _exec(self.db, "UPDATE tesee_candidates SET status = ? WHERE id = ?", (status, cand_id))

    def _candidate_from_row(self, row: Any) -> Any:
        """把候选行还原成引擎候选对象（手动解锁用，含 resource_id/ticket）。"""
        link = str(_g(row, "link", default="") or "")
        code = str(_g(row, "access_code", default="") or "")
        pan = str(_g(row, "pan_type", default="") or "")
        return SimpleNamespace(
            source=str(_g(row, "source", default="") or ""),
            slug=str(_g(row, "slug", default="") or ""),
            resource_id=str(_g(row, "resource_id", default="") or ""),
            ticket=str(_g(row, "ticket", default="") or ""),
            tmdb_id=str(_g(row, "tmdb_id", default="") or ""),
            title=str(_g(row, "title", default="") or ""),
            media_type="tv",
            episode_range=str(_g(row, "episode_range", default="") or ""),
            res=str(_g(row, "res", default="") or ""),
            size_bytes=int(_g(row, "size_bytes", default=0) or 0),
            size_text=str(_g(row, "size_text", default="") or ""),
            pan_type=pan,
            points=int(_g(row, "points", default=0) or 0),
            link=link or None,
            access_code=code,
            needs_unlock=_truthy(_g(row, "needs_unlock")),
            season=int(_g(row, "season", default=1) or 1),
            raw_text="",
            raw={},
        )

    # -- 客户端调用（签名容错） --
    async def _search_source(self, name: str, title: str, sub: Any) -> list[Any]:
        """单源搜索：同轮相同查询（源+标题+tmdb+类型）去重，深拷贝返回。"""
        cache_key = (
            name, normalize_title(title),
            str(_g(sub, "tmdb_id", "tmdbId", default="") or ""),
            str(_g(sub, "media_type", default="") or "").lower(),
        )
        if cache_key in self._round_search_cache:
            self._round_dedup_hits += 1
            import copy as _copy

            try:
                return _copy.deepcopy(self._round_search_cache[cache_key])
            except Exception:
                return list(self._round_search_cache[cache_key])
        self._round_search_stats[name] = \
            self._round_search_stats.get(name, 0) + 1
        result = await self._search_source_raw(name, title, sub)
        self._round_search_cache[cache_key] = result
        import copy as _copy

        try:
            return _copy.deepcopy(result)
        except Exception:
            return list(result)

    async def _search_source_raw(self, name: str, title: str, sub: Any) -> list[Any]:
        client = self._client(name)
        if client is None:
            return []
        media_type = str(_g(sub, "media_type", default="") or "")
        search_candidates = getattr(client, "search_candidates", None)
        if callable(search_candidates):
            tmdb_id = str(_g(sub, "tmdb_id", "tmdbId", default="") or "")
            # 预检：签名可绑定则只调一次（内部 TypeError 上抛，不再
            # 退 search 重复发请求）；不可绑定才走下方 search 形态。
            if accepts_call(search_candidates, tmdb_id=tmdb_id,
                            media_type=media_type, title=title):
                result = await _await_maybe(search_candidates(
                    tmdb_id=tmdb_id, media_type=media_type, title=title))
                return list(result or [])
        fn = getattr(client, "search", None)
        if not callable(fn):
            return []
        attempts = [
            ((title,), {"media_type": media_type}),
            ((title, media_type), {}),
            ((title,), {}),
        ]
        picked = pick_call_args(fn, attempts)
        if picked is None:
            raise make_client_error("unknown", f"{name}.search 签名不兼容")
        result = await _await_maybe(fn(*picked[0], **picked[1]))
        return list(result or [])

    async def _profile_points(self, client: Any) -> int | None:
        fn = getattr(client, "profile", None)
        if not callable(fn):
            return None
        try:
            profile = await _await_maybe(fn())
        except Exception:
            return None
        val = _g(profile, "points", "balance", "score", "total")
        try:
            return int(float(val)) if val is not None else None
        except (TypeError, ValueError):
            return None

    async def _unlock(self, client: Any, candidate: Any) -> Any:
        fn = getattr(client, "unlock", None)
        if not callable(fn):
            raise make_client_error("not_implemented", "客户端未实现 unlock")
        slug = _g(candidate, "slug", "id", "resource_id")
        attempts = [
            ((candidate,), {}),
            ((slug,), {}),
            ((), {"slug": slug}),
            ((str(slug),), {}),
        ]
        # 预检选签名后只调用一次：解锁已扣分后抛 TypeError 不得换
        # 签名重试（会重复扣分），内部异常原样上抛由上层分类。
        picked = pick_call_args(fn, attempts)
        if picked is None:
            raise make_client_error("unknown", "unlock 签名不兼容")
        return await _await_maybe(fn(*picked[0], **picked[1]))


    # -- 单候选处理 --
    def _find_ok_unlock(self, sub: Any, candidate: Any, cand_row: Any = None) -> Any:
        """已有成功解锁（候选 unlock_id 或同 slug 记录）→ 重试时凭此幂等。"""
        if self.db is None:
            return None
        unlock_id = _g(cand_row, "unlock_id") if cand_row is not None else None
        models = _load_models()
        if unlock_id:
            if models is not None and callable(getattr(models, "get_unlock_log", None)):
                try:
                    row = models.get_unlock_log(self.db, int(unlock_id))
                    if row is not None and str(_g(row, "status", default="") or "") == "ok":
                        return row
                except Exception:
                    pass
            row = _row(self.db, "SELECT * FROM tesee_unlock_log WHERE id = ?", (unlock_id,))
            if row and str(row.get("status") or "") == "ok":
                return row
        slug = str(_g(candidate, "slug", "id", default="") or "")
        if slug and models is not None and callable(getattr(models, "find_ok_unlock", None)):
            try:
                return models.find_ok_unlock(
                    self.db, _g(sub, "id"), slug=slug,
                    source=str(_g(candidate, "source", default="") or ""),
                )
            except Exception:
                pass
        if slug:
            return _row(
                self.db,
                "SELECT * FROM tesee_unlock_log WHERE slug = ? AND status = 'ok' "
                "AND sub_id = ? ORDER BY id DESC",
                (slug, _g(sub, "id")),
            )
        return None

    async def _unlock_and_transfer(
        self, sub: Any, rule: Any, candidate: Any, source: str,
        cand_row: Any, new_reason: str, seen_rows: list,
        *, manual: bool = False, existing_unlock: Any = None,
    ) -> dict:
        """解锁（或凭既有解锁幂等复用）→ 转存。调用方已做规则/缺集检查。"""
        title = str(_g(sub, "title", default="") or _g(candidate, "title", default="") or "")
        cand_title = str(_g(candidate, "title", default="") or title)
        slug = str(_g(candidate, "slug", "id", default="") or "")
        # TG 持久去重的候选标识（按候选去重用；slug 缺失退候选行 id/标题）
        cand_key = slug or str(_g(cand_row, "id", default="") or "") \
            or cand_title
        link = _candidate_link(candidate)
        extra_links: list = []
        outcome: dict[str, Any] = {"source": source, "title": cand_title, "action": "skipped", "reason": ""}
        needs_unlock = _truthy(_g(candidate, "needs_unlock", "need_unlock"))
        unlock_id = None

        if existing_unlock is not None:
            unlock_id = _g(existing_unlock, "id")
            link = str(_g(existing_unlock, "link", default="") or "") or link
            outcome["unlocked_reused"] = True
            needs_unlock = False
        elif needs_unlock:
            # 门控：手动与自动同受全局门控（auto_unlock 关或上限为 0 即不可解锁）
            gate_open, gate_reason = self.unlock_gate_status()
            rule_auto = _truthy(_g(rule, "auto_unlock"), default=True)
            if not manual and not rule_auto:
                outcome.update(action="notified", reason="待手动解锁（规则未开自动解锁）")
                return outcome
            if not gate_open:
                outcome.update(
                    action="gate_closed",
                    reason=f"门控关闭，不可解锁：{gate_reason}",
                )
                return outcome
            if not manual:
                per_run_max = _setting_int_any(
                    self.settings, ("unlock_max_per_run", "unlock_per_run_max"), 12
                )
                if self._run_unlocks >= per_run_max:
                    outcome.update(action="deferred", reason="本轮解锁预算已满")
                    return outcome
            daily_max = _setting_int(self.settings, "unlock_daily_max", 50)
            if self._count_unlocks_today() >= daily_max:
                # 持久去重：同订阅同日只提醒一次（手动解锁不去重）
                if manual or self._notify_dedup_claim(
                        f"budget:{_g(sub, 'id')}"):
                    await self._notify(f"⚠️ 今日解锁预算已达上限（{daily_max}），《{title}》新资源待明日处理。")
                outcome.update(action="deferred", reason="今日解锁预算已满")
                return outcome

            client = self._client(source)
            if client is None:
                outcome.update(action="skipped", reason=f"未配置 {source} 客户端")
                return outcome

            points_before = await self._profile_points(client)
            cost = candidate_points(candidate)
            max_per_item = _setting_int(self.settings, "unlock_max_points_per_item", 0)
            if max_per_item > 0 and cost is not None and cost > max_per_item:
                self._set_candidate_status(cand_row, "skipped")
                if manual or self._notify_dedup_claim(
                        f"over_cap:{_g(sub, 'id')}:{cand_key}"):
                    await self._notify(
                        f"⚠️ 积分超单条上限：《{title}》新资源需 {cost} 积分（上限 {max_per_item}），已跳过。"
                    )
                outcome.update(action="skipped", reason="积分超单条上限")
                return outcome
            reserve = _setting_int(self.settings, "unlock_min_balance_reserve", 0)
            if points_before is not None and cost is not None and points_before - cost < reserve:
                # 持久去重：同候选同日只提醒一次（积分回升后次日再提醒）
                if manual or self._notify_dedup_claim(
                        f"reserve:{_g(sub, 'id')}:{cand_key}"):
                    await self._notify(
                        f"⚠️ 积分不足：《{title}》新资源需 {cost} 积分，当前 {points_before}"
                        f"（保留 {reserve}），已跳过。"
                    )
                outcome.update(action="deferred", reason="积分不足")
                return outcome

            self._run_unlocks += 1
            try:
                result = await self._unlock(client, candidate)
            except Exception as exc:
                status = classify_error(exc)
                self._record_unlock(
                    source=source, sub_id=_g(sub, "id"), title=cand_title, slug=slug,
                    pan_type=_g(candidate, "pan_type", "pan", default="") or "",
                    points_before=points_before, points_after=None, link="",
                    episode_range=str(_g(candidate, "episode_range", default="") or ""),
                    size_text=str(_g(candidate, "size_text", default="") or ""),
                    res=str(_g(candidate, "res", "resolution", default="") or ""),
                    status=status, error=str(exc)[:300],
                )
                if status in ("invalid", "not_implemented"):
                    self._set_candidate_status(cand_row, "skipped")
                # 持久去重：同候选同失败状态同日只提醒一次
                if manual or self._notify_dedup_claim(
                        f"unlock_fail:{_g(sub, 'id')}:{cand_key}:{status}"):
                    await self._notify(f"❌ 解锁失败（{status}）：《{title}》{cand_title} {str(exc)[:120]}")
                outcome.update(action="unlock_failed", reason=status)
                return outcome

            result_ok = _g(result, "ok", "success")
            if result_ok is None:
                result_ok = bool(_g(result, "link", "url", "share_url"))
            unlocked_link = _g(result, "link", "url", "share_url")
            points_after = _g(result, "points_after", "points")
            if points_after is None:
                points_after = await self._profile_points(client)
            try:
                points_after = int(float(points_after)) if points_after is not None else None
            except (TypeError, ValueError):
                points_after = None
            if not result_ok or not unlocked_link:
                msg = str(_g(result, "message", "error", default="解锁未返回链接") or "解锁未返回链接")
                self._record_unlock(
                    source=source, sub_id=_g(sub, "id"), title=cand_title, slug=slug,
                    pan_type=_g(candidate, "pan_type", "pan", default="") or "",
                    points_before=points_before, points_after=points_after, link="",
                    episode_range=str(_g(candidate, "episode_range", default="") or ""),
                    size_text=str(_g(candidate, "size_text", default="") or ""),
                    res=str(_g(candidate, "res", "resolution", default="") or ""),
                    status="error", error=msg[:300],
                )
                if manual or self._notify_dedup_claim(
                        f"unlock_fail:{_g(sub, 'id')}:{cand_key}:error"):
                    await self._notify(f"❌ 解锁失败：《{title}》{cand_title} {msg[:120]}")
                outcome.update(action="unlock_failed", reason=msg)
                return outcome

            if isinstance(unlocked_link, str):
                parsed = _parse_links(unlocked_link)
                link = parsed[0] if parsed else unlocked_link
                extra_links = list(parsed[1:]) if parsed else []
            else:
                link = unlocked_link
                extra_links = []
            pan_type = _link_pan(link) or normalize_pan(_g(result, "pan_type", "pan", default="") or "")
            unlock_id = self._record_unlock(
                source=source, sub_id=_g(sub, "id"), title=cand_title, slug=slug,
                pan_type=pan_type, points_before=points_before, points_after=points_after,
                link=_link_url(link),
                episode_range=str(_g(candidate, "episode_range", default="") or ""),
                size_text=str(_g(candidate, "size_text", default="") or ""),
                res=str(_g(candidate, "res", "resolution", default="") or ""),
                status="ok", error="",
            )
            outcome["unlocked"] = True
            self._set_candidate_status(
                cand_row, "unlocked", unlock_id=unlock_id, link=_link_url(link),
            )

        if link is None:
            outcome.update(action="skipped", reason="候选缺少链接")
            return outcome

        # 解锁成功（或本就带链接）后先写台账，防止重复解锁花积分
        self._record_seen(sub, candidate, source, link)

        auto_transfer = _truthy(_g(rule, "auto_transfer"), default=True) and _setting_bool(
            self.settings, "auto_transfer", True
        )
        if manual:
            auto_transfer = True  # 手动解锁即期望一并转存
        if not auto_transfer or self.transfer_engine is None:
            state, state_reason = self._sub_progress_reason(sub, candidate, seen_rows)
            self._update_sub_state(sub, state, state_reason)
            await self._notify(
                f"🔎 《{title}》发现新资源（{new_reason}），已解锁待手动转存：{_link_url(link)}"
            )
            outcome.update(action="notified", reason="待手动转存")
            return outcome

        links_to_transfer = [link] + list(extra_links)
        transfer_result = None
        transfer_ok = True
        for one_link in links_to_transfer:
            one_pan = _link_pan(one_link) or None
            if one_pan in ("magnet", "ed2k"):
                rule_pans = [normalize_pan(p) for p in split_words(_g(rule, "pans", "pan"))]
                offline_pref = next((p for p in rule_pans if p in ("p115", "guangya")), None)
                if not offline_pref:
                    pref = normalize_pan(_g(sub, "pan_pref", default="") or "")
                    offline_pref = pref if pref in ("p115", "guangya") else None
                one_pan = offline_pref
            try:
                # notify=False：抑制转存引擎自己的「✅ 已转存」通知，
                # 本引擎在全部链接处理完后合并发一条更新通知
                # （一集更新只发一条，不再两引擎各发一条）。
                # 签名预检决定是否带 notify（旧引擎无此参），只调用
                # 一次：转存已执行后抛 TypeError 不得重试重复转存。
                transfer_kwargs: dict[str, Any] = {
                    "target_pan": one_pan, "sub": sub, "source": source,
                    "unlock_id": unlock_id,
                }
                if accepts_call(self.transfer_engine.transfer_link, one_link,
                                notify=False, **transfer_kwargs):
                    transfer_kwargs["notify"] = False
                transfer_result = await self.transfer_engine.transfer_link(
                    one_link, **transfer_kwargs)
            except Exception as exc:
                self._log("error", f"转存调用异常 《{title}》：{exc}")
                outcome.update(action="transfer_failed", reason=str(exc)[:200])
                return outcome
            one_ok = _g(transfer_result, "ok", "success")
            if one_ok is None:
                one_ok = str(_g(transfer_result, "status", default="") or "").lower() in ("ok", "exists")
            transfer_ok = transfer_ok and bool(one_ok)
            if not one_ok:
                break
        if transfer_ok:
            self._set_candidate_status(cand_row, "transferred")
            state, state_reason = self._sub_progress_reason(sub, candidate, seen_rows)
            self._update_sub_state(sub, state, state_reason)
            pan = _link_pan(link)
            if await self._notify_merged_transfer(
                    f"✅ 《{title}》更新（{new_reason}），已转存到{PAN_LABELS.get(pan, pan or '网盘')}。{state_reason}"):
                # 本轮已通知更新：随后的「已追平」不再重复发一条
                self._merged_notified_sub_ids.add(_g(sub, "id"))
            outcome.update(action="transferred", reason=state_reason)
            outcome["transferred_pairs"] = candidate_episode_pairs(
                candidate, self._sub_season(sub))
        else:
            status = str(_g(transfer_result, "status", default="error") or "error")
            msg = str(_g(transfer_result, "message", "detail", "error", default="转存失败") or "转存失败")
            if status in TERMINAL_TRANSFER_STATUSES:
                # 终态（链接失效/需人工介入）：候选置 invalid 终态、解锁记录同步
                # 标记，后续轮询不再凭旧 ok 解锁记录重试死链接（防转存死循环）
                prev_explain = str(_g(cand_row, "rule_explanation", default="") or "")
                terminal_note = f"转存终态（{status}）：{msg[:200]}"
                self._set_candidate_status(
                    cand_row, "invalid",
                    rule_explanation=(f"{prev_explain}；{terminal_note}" if prev_explain else terminal_note),
                )
                if unlock_id:
                    self._mark_unlock_terminal(unlock_id, status, msg)
                self._update_sub_state(sub, None, f"转存失败（{status}），链接已失效待新资源")
                outcome.update(
                    action="transfer_failed", terminal=True,
                    reason=f"{status}: {msg}（已置终态，不再重试）",
                )
            else:
                # 普通失败：解锁已成功而转存失败，候选保持 unlocked，
                # 重试凭 unlock_log 幂等（不重复解锁扣分）
                if unlock_id:
                    self._set_candidate_status(cand_row, "unlocked", unlock_id=unlock_id)
                self._update_sub_state(sub, None, f"转存失败（{status}）")
                outcome.update(action="transfer_failed", reason=f"{status}: {msg}")
            # 合并失败通知一条（转存引擎侧已抑制）：同候选同状态
            # 同日持久去重，终态/普通失败都不再每轮重复发。
            if manual or self._notify_dedup_claim(
                    f"transfer_fail:{_g(sub, 'id')}:{cand_key}:{status}",
                    events=("unlock", "transfer")):
                await self._notify_merged_transfer(
                    f"❌ 《{title}》更新（{new_reason}）转存失败（{status}）：{msg[:120]}")
        return outcome

    async def process_candidate(
        self, sub: Any, rule: Any, candidate: Any, source: str,
        *, tracking: dict[str, Any] | None = None, collect_new: bool = False,
    ) -> dict:
        title = str(_g(sub, "title", default="") or _g(candidate, "title", default="") or "")
        cand_title = str(_g(candidate, "title", default="") or title)
        slug = str(_g(candidate, "slug", "id", default="") or "")
        outcome: dict[str, Any] = {"source": source, "title": cand_title, "action": "skipped", "reason": ""}
        media_type = str(_g(sub, "media_type", default="") or _g(candidate, "media_type", default="") or "").lower()
        season = self._sub_season(sub)
        pairs = candidate_episode_pairs(candidate, season) if media_type == "tv" else set()
        # 电影已入库/已转存（本轮跟踪已判定完成）：不再解锁重复副本
        if media_type == "movie" and tracking is not None and tracking.get("completed"):
            outcome["reason"] = "电影已入库"
            return outcome
        # 标题可信度：异名候选不抬升集数上限、不参与缺集口径（防污染）
        trusted, trust_reason = candidate_title_trusted(sub, candidate)
        try:
            total_eps_now = int(_g(sub, "total_eps", default=0) or 0)
        except (TypeError, ValueError):
            total_eps_now = 0

        # 缺集集合：优先用本轮 tracking，否则按订阅已存跟踪现算
        missing: set | None = None
        if media_type == "tv":
            if tracking is not None:
                missing = set(tracking.get("missing") or set())
                owned_now = set(tracking.get("owned") or set())
            else:
                from .tracking import compute_missing

                owned_now = self._stored_owned(sub)
                cand_max = int(_g(sub, "candidate_max_ep", default=0) or 0)
                if trusted:
                    cand_max = max(cand_max, max_episode_of(pairs, season))
                missing = compute_missing(
                    owned_now, cand_max, season=season,
                    total_eps=total_eps_now,
                )
            if pairs and trusted:
                # 本候选带来的更新集数同样纳入缺集口径（受 TMDB 总集数钳制）
                missing |= {
                    p for p in pairs
                    if p not in owned_now and (total_eps_now <= 0 or p[1] <= total_eps_now)
                }

        cand_row, created, explain = self._record_candidate(
            sub, rule, candidate, source, missing_pairs=missing)
        cand_status = str(_g(cand_row, "status", default="") or "") if cand_row is not None else ""
        outcome["candidate_id"] = _g(cand_row, "id") if cand_row is not None else None
        outcome["candidate_created"] = created
        outcome["explanation"] = explain

        if cand_status == "ignored":
            outcome["reason"] = "已忽略"
            return outcome
        if cand_status == "transferred":
            outcome["reason"] = "已转存"
            return outcome
        if cand_status == "invalid":
            outcome["reason"] = "链接已失效（终态，不再重试）"
            return outcome
        if not trusted:
            # 异名污染防护：落库留痕但不解锁/转存、不参与缺集口径
            note = f"疑似异名资源，不参与缺集口径：{trust_reason}"
            self._set_candidate_status(
                cand_row, "skipped",
                rule_explanation=f"{explain['text']}；{note}",
                rule_matched=False,
            )
            outcome["explanation"] = {
                **explain, "matched": False, "reason": note,
                "text": f"{explain['text']}；{note}",
            }
            outcome["reason"] = note
            return outcome
        if not explain["matched"]:
            outcome["reason"] = explain["reason"]
            return outcome

        existing_unlock = self._find_ok_unlock(sub, candidate, cand_row)

        link = _candidate_link(candidate)
        link_hash = _link_hash(link) if link is not None else ""
        if existing_unlock is None and self._has_seen(_g(sub, "id"), slug, link_hash, source=source):
            if cand_status not in ("pending", "unlocked"):
                outcome["reason"] = "已处理"
                return outcome
            # pending 候选但台账已有记录（旧版本遗留）：凭解锁记录判定，
            # 无成功解锁则继续处理（解锁幂等由 unlock_log 保证）

        seen_rows = self._seen_rows(_g(sub, "id"))
        if media_type == "tv" and pairs:
            new_pairs = pairs & (missing or set())
            if not new_pairs:
                self._set_candidate_status(cand_row, "skipped")
                outcome["reason"] = "非缺集（候选集数已入库）"
                return outcome
            labels = pairs_to_labels(new_pairs)
            new_reason = f"新增{labels[0]}" if len(labels) == 1 else f"新增{labels[0]}-{labels[-1]}"
        else:
            wait_target = res_rank(_g(rule, "target_res") or _g(sub, "target_res"))
            is_new, new_reason = candidate_is_new(candidate, seen_rows, wait_target_rank=wait_target)
            if not is_new:
                outcome["reason"] = new_reason
                return outcome

        result = await self._unlock_and_transfer(
            sub, rule, candidate, source, cand_row, new_reason, seen_rows,
            existing_unlock=existing_unlock,
        )
        outcome.update(result)
        # 门控关闭/待手动解锁/预算延后的新候选：收集进本轮汇总（或即时通知）
        if outcome.get("action") in ("gate_closed", "notified", "deferred") and created:
            entry = {
                "sub_title": title, "title": cand_title, "source": source,
                "reason": new_reason, "candidate_id": outcome.get("candidate_id"),
                "gate_reason": outcome.get("reason", ""),
            }
            if collect_new:
                self._round_new_candidates.append(entry)
            elif outcome.get("action") == "gate_closed":
                await self._notify(
                    f"🔎 发现新资源待手动解锁：《{title}》{cand_title}（{new_reason}）"
                )
        if outcome.get("action") == "gate_closed":
            outcome["action"] = "notified" if created else "deferred"
        return outcome

    async def manual_unlock_candidate(self, candidate_id: Any) -> dict:
        """手动解锁单条候选（仍走门控检查与积分审计；门控关闭明确拒绝）。"""
        if self._license_blocked():
            return {"ok": False, "action": "license",
                    "reason": "授权未激活或已过期，解锁已锁定，请先完成授权激活"}
        models = _load_models()
        cand_row = None
        if models is not None and self.db is not None and callable(getattr(models, "get_candidate", None)):
            try:
                cand_row = models.get_candidate(self.db, int(candidate_id))
            except Exception:
                cand_row = None
        if cand_row is None:
            row = _row(self.db, "SELECT * FROM tesee_candidates WHERE id = ?", (candidate_id,))
            cand_row = row
        if cand_row is None:
            return {"ok": False, "action": "not_found", "reason": "候选不存在"}
        status = str(_g(cand_row, "status", default="") or "")
        if status == "ignored":
            return {"ok": False, "action": "ignored", "reason": "该候选已忽略"}
        if status == "transferred":
            return {"ok": False, "action": "transferred", "reason": "该候选已转存"}
        if status == "invalid":
            return {
                "ok": False, "action": "invalid",
                "reason": "该候选链接已失效（转存终态），请等待新资源，不要重复解锁",
            }
        # 已解锁候选重试转存不花积分，不受解锁门控拦截（凭 unlock_log 幂等）
        already_unlocked = status == "unlocked" and bool(_g(cand_row, "unlock_id"))
        gate_open, gate_reason = self.unlock_gate_status()
        if not gate_open and not already_unlocked:
            return {
                "ok": False, "action": "gate_closed",
                "reason": f"门控关闭，不可解锁：{gate_reason}。请在追更设置中开启自动解锁并设置解锁上限。",
            }
        sub = None
        sub_id = _g(cand_row, "sub_id")
        if models is not None and callable(getattr(models, "get_sub", None)):
            try:
                sub = models.get_sub(self.db, int(sub_id))
            except Exception:
                sub = None
        if sub is None:
            sub = _row(self.db, "SELECT * FROM tesee_subs WHERE id = ?", (sub_id,))
        if sub is None:
            return {"ok": False, "action": "not_found", "reason": "订阅不存在"}
        rule = self._get_rule(sub)
        candidate = self._candidate_from_row(cand_row)
        candidate.media_type = str(_g(sub, "media_type", default="tv") or "tv")
        source = str(_g(cand_row, "source", default="") or "")
        # 规则复检（含缺集）：未命中明确拒绝并给出原因
        tracking = await self.refresh_tracking(sub)
        explain = explain_rule_match(
            candidate, rule, sub,
            missing_pairs=tracking["missing"] if candidate.media_type == "tv" else None,
        )
        if not explain["matched"]:
            self._set_candidate_status(
                cand_row, "skipped", rule_explanation=explain["text"],
                rule_matched=False,
            )
            return {"ok": False, "action": "rule_rejected", "reason": explain["text"]}
        existing_unlock = self._find_ok_unlock(sub, candidate, cand_row)
        seen_rows = self._seen_rows(sub_id)
        pairs = candidate_episode_pairs(candidate, self._sub_season(sub))
        new_pairs = pairs & tracking["missing"] if pairs else set()
        new_reason = (
            f"新增{pairs_to_labels(new_pairs)[0]}" if new_pairs else "手动解锁"
        )
        self._run_unlocks = 0
        result = await self._unlock_and_transfer(
            sub, rule, candidate, source, cand_row, new_reason, seen_rows,
            manual=True, existing_unlock=existing_unlock,
        )
        transferred_pairs = result.get("transferred_pairs") or set()
        await self.refresh_tracking(
            sub,
            candidate_max_ep=max_episode_of(pairs, self._sub_season(sub)),
            seen_complete_candidate=candidate_is_complete(candidate),
            extra_owned=set(transferred_pairs),
            notify_completion=True,
        )
        ok = result.get("action") in ("transferred", "notified") or bool(result.get("unlocked"))
        return {"ok": ok, **result}

    def ignore_candidate(self, candidate_id: Any) -> bool:
        """忽略单条候选（落库，之后不再提示/处理）。"""
        models = _load_models()
        if models is not None and self.db is not None and callable(getattr(models, "update_candidate", None)):
            try:
                return models.update_candidate(self.db, int(candidate_id), status="ignored") > 0
            except Exception:
                pass
        return bool(_exec(
            self.db, "UPDATE tesee_candidates SET status = 'ignored' WHERE id = ?",
            (candidate_id,),
        ))

    async def send_daily_briefing(self, force: bool = False) -> dict:
        """组装并发送每日追更简报（开关 tg_notify_daily_briefing）。

        仿签到简报去重：settings 键 daily_briefing_sent_date 记录
        已发日期（本地日），发送成功才标记。定时/重启补跑
        （force=False）当日已发直接跳过；手动 force=True 照常
        重发并刷新标记。开关关/未配通知通道不发送也不标记
        （打开后当日仍可补发）；发送失败抛错如实报失败、
        不标记，下次补跑/手动可重试——不再失败报成功。"""
        from .briefing import build_daily_briefing, collect_briefing_stats

        try:
            from ...db import local_today_str

            today = local_today_str()
        except Exception:
            today = datetime.now().astimezone().date().isoformat()
        already_sent = str(
            _setting(self.settings, "daily_briefing_sent_date", "") or ""
        ) == today
        if already_sent and not force:
            return {"text": "", "stats": {}, "sent": False,
                    "skipped": "already_sent", "already_sent": True,
                    "message": "今日简报已发送，跳过"}
        points = None
        client = self._client("hdhaven")
        if client is not None:
            points = await self._profile_points(client)
        stats = collect_briefing_stats(self.db, points=points)
        text = build_daily_briefing(stats)
        if self.notify is None or not self._tg_enabled("daily_briefing"):
            return {"text": text, "stats": stats, "sent": False,
                    "skipped": "disabled",
                    "message": "跳过（简报通知未开启）"}
        try:
            await _await_maybe(self.notify(text))
        except Exception as exc:
            if getattr(exc, "kind", "") == "not_configured":
                # TG 未配置等同未开启：跳过不标记，配置好后当日可补发
                return {"text": text, "stats": stats, "sent": False,
                        "skipped": "disabled",
                        "message": "跳过（TG 未配置）"}
            log.exception("每日追更简报发送失败")
            raise RuntimeError(f"每日追更简报发送失败：{exc}") from exc
        _sset_util(self.settings, "daily_briefing_sent_date", today,
                   on_error="log")
        return {"text": text, "stats": stats, "sent": True}

    # -- 订阅轮询 --
    async def _send_new_candidate_summary(self):
        """本轮新候选合并一条 TG 汇总（开关 tg_notify_new_candidate）。"""
        if not self._round_new_candidates:
            return
        lines = [f"🔎 追更新候选汇总（{len(self._round_new_candidates)} 条待处理）"]
        for entry in self._round_new_candidates[:10]:
            source_label = SOURCE_LABELS.get(entry["source"], entry["source"])
            lines.append(
                f"· 《{entry['sub_title']}》{entry['title']}（{source_label}，{entry['reason']}）"
            )
        if len(self._round_new_candidates) > 10:
            lines.append(f"· ……另有 {len(self._round_new_candidates) - 10} 条")
        gate_reasons = {e["gate_reason"] for e in self._round_new_candidates if e["gate_reason"]}
        if gate_reasons:
            lines.append("；".join(sorted(gate_reasons)) + "，可在订阅详情页手动解锁。")
        await self._notify_event("new_candidate", "\n".join(lines))

    async def run_once(self, force: bool = False) -> dict:
        """订阅轮询一轮。force=True（手动触发）不受搜索退避影响。

        请求量治理：缺集签名未变且上轮搜索无候选的订阅按指数
        退避跳过本轮搜索（上限默认 6h），但待处理候选仍照常
        处理（解锁闭环不变）；同轮相同查询去重；TMDB 回填节流。
        summary 含按源实际搜索次数 searches 与退避跳过数。
        """
        summary: dict[str, Any] = {
            "subs_checked": 0, "candidates": 0, "matched": 0,
            "unlocked": 0, "transferred": 0, "skipped": 0, "errors": [],
            "new_candidates": 0, "retries": 0,
            "searches": {}, "search_skipped_backoff": 0,
            "search_dedup_hits": 0, "tmdb_requests": 0,
        }
        if self._license_blocked():
            summary["skipped"] = "license"
            summary["errors"] = ["授权未激活或已过期，订阅轮询已暂停"]
            return summary
        self._run_unlocks = 0
        self._notified_keys = set()
        self._merged_notified_sub_ids = set()
        self._round_new_candidates = []
        self._round_search_cache = {}
        self._round_tmdb_cache = {}
        self._round_search_stats = {}
        self._round_dedup_hits = 0
        self._round_tmdb_requests = 0
        search_interval = _setting_int(self.settings, "search_interval_sec", 3)

        # 先处理到期转存重试（解锁幂等，凭 unlock_log 链接重试）
        if self.transfer_engine is not None and callable(
            getattr(self.transfer_engine, "process_retry_queue", None)
        ):
            try:
                retry_summary = await _await_maybe(self.transfer_engine.process_retry_queue())
                if isinstance(retry_summary, dict):
                    summary["retries"] = int(retry_summary.get("checked") or 0)
            except Exception:
                log.exception("转存重试队列处理失败")

        weights = parse_weights(self.settings)
        priority = parse_source_priority(self.settings)

        for sub in self._list_subs():
            if not _truthy(_g(sub, "enabled"), default=True):
                continue
            summary["subs_checked"] += 1
            title = str(_g(sub, "title", default="") or "")
            try:
                rule = self._get_rule(sub)
                if rule is not None and not _truthy(_g(rule, "enabled"), default=True):
                    continue
                # 请求量治理：先本地刷新跟踪算缺集签名，退避期内的
                # 无变化订阅跳过本轮外部搜索（待处理候选仍在下方
                # 照常处理，解锁闭环不受影响）
                import time as _time

                now_epoch = _time.time()
                tracking = await self.refresh_tracking(sub)
                sig_before = self._search_signature(sub, tracking)
                skip_search = self._should_skip_search(
                    sub, sig_before, now_epoch, force)
                candidates: list[tuple[Any, str]] = []
                new_candidates_before = summary["new_candidates"]
                season = self._sub_season(sub)
                cand_max = int(_g(sub, "candidate_max_ep", default=0) or 0)
                seen_complete = False
                search_had_error = False
                if skip_search:
                    summary["search_skipped_backoff"] += 1
                else:
                    # TMDB 总集数回填（防污染的硬上限来源，失败不阻塞本轮）
                    await self._backfill_tmdb_total(sub)
                    for source_name in ("jying", "hdhaven", "re0"):
                        if self._client(source_name) is None:
                            continue
                        try:
                            found = await self._search_source(source_name, title, sub)
                        except Exception as exc:
                            if classify_error(exc) == "not_implemented":
                                self._log("info", f"{source_name} 搜索未实现，跳过")
                                continue
                            # 单源隔离：任一源报错只记 warning 并继续其余源，
                            # 不再整轮失败吞掉其他源已搜到的候选。
                            search_had_error = True
                            kind = classify_error(exc)
                            self._log("warning",
                                      f"{source_name} 搜索失败（{kind}），跳过该源：{exc}")
                            summary.setdefault("errors", []).append(
                                f"{source_name}: {exc}")
                            continue
                        for cand in found:
                            if not _g(cand, "source"):
                                try:
                                    cand.source = source_name  # type: ignore[attr-defined]
                                except Exception:
                                    pass
                            candidates.append((cand, source_name))
                        if search_interval > 0:
                            await asyncio.sleep(search_interval)
                    summary["candidates"] += len(candidates)

                    # 集数跟踪预刷新：候选最新集数 + 已入库（Emby/推算）→ 缺集
                    # 只有标题可信的候选能抬升集数上限/标记完结，防异名资源污染
                    for cand, _src in candidates:
                        trusted, _trust_reason = candidate_title_trusted(sub, cand)
                        if not trusted:
                            continue
                        cand_max = max(cand_max, max_episode_of(
                            candidate_episode_pairs(cand, season), season))
                        total = candidate_total_eps(cand)
                        if total:
                            cand_max = max(cand_max, total)
                        seen_complete = seen_complete or candidate_is_complete(cand)
                    tracking = await self.refresh_tracking(
                        sub, candidate_max_ep=cand_max,
                        seen_complete_candidate=seen_complete,
                    )

                # 同集多候选按评分取优：高分先处理，后处理者因缺集缩小被判非缺集
                ordered = sort_by_score(candidates, weights, priority)
                transferred_pairs: set = set()
                seen_candidate_ids: set = set()
                for cand, source_name, _score in ordered:
                    outcome = await self.process_candidate(
                        sub, rule, cand, source_name,
                        tracking=tracking, collect_new=True,
                    )
                    if outcome.get("candidate_id") is not None:
                        seen_candidate_ids.add(outcome["candidate_id"])
                    if outcome.get("candidate_created") and outcome.get("explanation", {}).get("matched"):
                        summary["new_candidates"] += 1
                    transferred_pairs |= set(outcome.get("transferred_pairs") or set())
                    # 缺集随转存缩小，后续候选按新缺集判定
                    if transferred_pairs:
                        tracking["missing"] = set(tracking["missing"]) - transferred_pairs
                        tracking["owned"] = set(tracking["owned"]) | transferred_pairs
                    action = outcome.get("action")
                    if action == "transferred":
                        summary["matched"] += 1
                        summary["transferred"] += 1
                    elif action in ("notified",):
                        summary["matched"] += 1
                    elif action == "skipped":
                        summary["skipped"] += 1
                    if outcome.get("unlocked"):
                        summary["unlocked"] += 1

                # 既有待处理候选（上轮门控关闭等遗留）一并处理
                pending_rows = _rows(
                    self.db,
                    "SELECT * FROM tesee_candidates WHERE sub_id = ? "
                    "AND status IN ('pending', 'unlocked') ORDER BY score DESC, id",
                    (_g(sub, "id"),),
                )
                for row in pending_rows:
                    if row.get("id") in seen_candidate_ids:
                        continue
                    cand = self._candidate_from_row(row)
                    cand.media_type = str(_g(sub, "media_type", default="tv") or "tv")
                    outcome = await self.process_candidate(
                        sub, rule, cand, str(row.get("source") or ""),
                        tracking=tracking, collect_new=True,
                    )
                    transferred_pairs |= set(outcome.get("transferred_pairs") or set())
                    if transferred_pairs:
                        tracking["missing"] = set(tracking["missing"]) - transferred_pairs
                        tracking["owned"] = set(tracking["owned"]) | transferred_pairs
                    action = outcome.get("action")
                    if action == "transferred":
                        summary["matched"] += 1
                        summary["transferred"] += 1
                    elif action in ("notified",):
                        summary["matched"] += 1
                    if outcome.get("unlocked"):
                        summary["unlocked"] += 1

                # 处理后刷新跟踪并做完成判定（完结时 TG 通知）
                final_tracking = await self.refresh_tracking(
                    sub, candidate_max_ep=cand_max,
                    seen_complete_candidate=seen_complete,
                    extra_owned=transferred_pairs, notify_completion=True,
                )
                if not skip_search:
                    # 「有候选」按有用候选计：本轮新建且匹配的候选
                    # 或实际转存；只有已见旧候选（如追平后源仍返回
                    # 已入库集数）不阻止退避——待处理候选每轮仍照常
                    # 处理，解锁闭环不受退避影响
                    useful_any = bool(transferred_pairs) or \
                        summary["new_candidates"] > new_candidates_before
                    self._record_search_outcome(
                        sub, sig_before,
                        self._search_signature(sub, final_tracking),
                        found_any=useful_any,
                        had_error=search_had_error,
                        now_epoch=now_epoch)
                self._update_sub_state(sub, None, None)
            except Exception as exc:
                summary["errors"].append(f"{title}: {exc}")
                self._log("error", f"订阅检查失败 《{title}》：{exc}")
                self._update_sub_state(sub, None, f"检查失败：{str(exc)[:80]}")

        summary["searches"] = dict(self._round_search_stats)
        summary["search_dedup_hits"] = self._round_dedup_hits
        summary["tmdb_requests"] = self._round_tmdb_requests
        await self._send_new_candidate_summary()
        return summary

    # -- 雷达轮询 --
    def _radar_channels(self) -> list[dict]:
        raw = _setting(self.settings, "radar_channels", None)
        channels: list[dict] = []
        if isinstance(raw, str) and raw.strip():
            try:
                raw = json.loads(raw)
            except Exception:
                raw = [{"name": n.strip()} for n in re.split(r"[,，\n]+", raw) if n.strip()]
        if isinstance(raw, list):
            for item in raw:
                if isinstance(item, dict):
                    name = str(item.get("name") or item.get("channel") or "").strip().lstrip("@")
                    if name:
                        channels.append({"name": name, "label": item.get("label") or name,
                                         "enabled": _truthy(item.get("enabled"), default=True)})
                elif isinstance(item, str) and item.strip():
                    channels.append({"name": item.strip().lstrip("@"), "label": item.strip(), "enabled": True})
        if not channels:
            channels = [{"name": "hdhavenpd", "label": "hdhavenpd", "enabled": True}]
        return [c for c in channels if c.get("enabled", True)]

    def _radar_last_id(self, channel: str) -> int:
        models = _load_models()
        if models is not None and self.db is not None:
            fn = getattr(models, "get_radar_last_id", None)
            if callable(fn):
                try:
                    return int(fn(self.db, channel) or 0)
                except Exception:
                    log.exception("models.get_radar_last_id 失败，退回 SQL")
        row = _row(self.db, "SELECT last_id FROM tesee_radar_state WHERE channel = ?", (channel,))
        try:
            return int(row.get("last_id") or 0) if row else 0
        except (TypeError, ValueError):
            return 0

    def _radar_set_last_id(self, channel: str, last_id: int):
        models = _load_models()
        if models is not None and self.db is not None:
            fn = getattr(models, "set_radar_last_id", None)
            if callable(fn):
                try:
                    fn(self.db, channel, int(last_id))
                    return
                except Exception:
                    log.exception("models.set_radar_last_id 失败，退回 SQL")
        _exec(
            self.db,
            "INSERT INTO tesee_radar_state(channel, last_id, updated) VALUES(?, ?, ?) "
            "ON CONFLICT(channel) DO UPDATE SET last_id = excluded.last_id, updated = excluded.updated",
            (channel, int(last_id), _now_iso()),
        )

    def _radar_dead_map(self) -> dict:
        raw = _setting(self.settings, "radar_dead_channels", None)
        if isinstance(raw, str) and raw.strip():
            try:
                raw = json.loads(raw)
            except Exception:
                raw = {}
        return raw if isinstance(raw, dict) else {}

    def _radar_mark_dead(self, channel: str) -> None:
        # 进程内记忆 + settings 落库双写：settings 回读异常时进程内
        # 标记仍能保证当日不再重复抓取/刷日志
        mem = getattr(self, "_radar_dead_mem", None)
        if mem is None:
            mem = self._radar_dead_mem = {}
        mem[channel] = _now_iso()[:10]
        dead = self._radar_dead_map()
        dead[channel] = _now_iso()[:10]
        try:
            setter = getattr(self.settings, "set", None)
            if callable(setter):
                setter("radar_dead_channels", json.dumps(dead))
        except Exception:
            log.exception("radar_dead_channels 写入失败")

    def _radar_channel_dead_today(self, channel: str) -> bool:
        today = _now_iso()[:10]
        mem = getattr(self, "_radar_dead_mem", None) or {}
        if mem.get(channel) == today:
            return True
        return self._radar_dead_map().get(channel) == today

    def _radar_log_error_once(self, channel: str, status: str, exc: Any) -> None:
        """同一频道同一错误状态每天至多记一条 ERROR，避免轮询刷屏。"""
        seen = getattr(self, "_radar_err_logged", None)
        if seen is None:
            seen = self._radar_err_logged = set()
        key = (channel, status, _now_iso()[:10])
        if key in seen:
            return
        seen.add(key)
        self._log("error", f"雷达抓取失败 {channel}（{status}）：{exc}")

    def _make_candidate(self, **fields: Any) -> Any:
        if ResourceCandidate is not None:
            dataclass_fields = getattr(ResourceCandidate, "__dataclass_fields__", None)
            try:
                if dataclass_fields:
                    return ResourceCandidate(**{k: v for k, v in fields.items() if k in dataclass_fields})  # type: ignore[operator]
                return ResourceCandidate(**fields)  # type: ignore[operator]
            except Exception:
                pass
        return SimpleNamespace(**fields)

    def _post_candidates(self, post: Any) -> list[Any]:
        candidates = []
        text = str(_g(post, "text", default="") or "")
        title = str(_g(post, "title_candidate", default="") or "")
        eps = set()
        try:
            eps = set(extract_episodes(text) or set())
        except Exception:
            pass
        ep_text = ""
        if eps:
            try:
                ep_text = str(format_episode_range(eps) or "")
            except Exception:
                ep_text = f"第{min(eps)}-{max(eps)}集" if len(eps) > 1 else f"第{min(eps)}集"
        season = None
        try:
            season = parse_season(text)
        except Exception:
            season = None
        first_line = text.splitlines()[0][:80] if text else ""
        res_match = re.search(r"(2160|1080|720|480)\s*[Pp]|4K", text, re.I)
        res_text = res_match.group(0).upper().replace(" ", "") if res_match else ""
        size_match = re.search(r"(\d+(?:\.\d+)?\s*(?:TB|GB|G|MB|M))\b", text, re.I)
        size_text = size_match.group(1) if size_match else ""
        complete = candidate_is_complete(
            SimpleNamespace(raw_text=text, episode_range=ep_text, title=title)
        )
        for idx, link in enumerate(_g(post, "links", default=[]) or []):
            candidates.append(
                self._make_candidate(
                    title=title or first_line,
                    source="radar",
                    slug=f"radar:{_g(post, 'channel')}:{_g(post, 'post_id')}:{idx}",
                    link=_link_url(link),
                    access_code=_link_code(link),
                    pan_type=_link_pan(link),
                    episode_range=ep_text,
                    res=res_text,
                    size_text=size_text,
                    size_bytes=0,
                    points=0,
                    uploader=str(_g(post, "channel", default="") or ""),
                    needs_unlock=False,
                    media_type="tv" if eps else "",
                    raw={
                        "text": text,
                        "channel": str(_g(post, "channel", default="") or ""),
                        "post_id": _g(post, "post_id"),
                        "season": season,
                        "complete": complete,
                        "share_link": link,
                    },
                    # 以下字段供 SimpleNamespace 兜底路径使用（dataclass 会过滤）
                    url=_link_url(link),
                    pan=_link_pan(link),
                    episodes=ep_text,
                    season=season,
                    raw_text=text,
                    complete=complete,
                )
            )
        return candidates

    async def _notify_unmatched_post(self, post: Any, candidates: list[Any]):
        # 与解锁通知共用开关：关闭时不发雷达新帖通知
        try:
            from ...notify import tg_event_enabled

            if not tg_event_enabled(self.settings, "unlock"):
                return
        except Exception:
            pass
        title = str(_g(post, "title_candidate", default="") or "雷达新帖")
        channel = str(_g(post, "channel", default="") or "")
        links = [_candidate_link(c) for c in candidates[:5]]
        lines = [f"📡 雷达新帖（{channel}）：{title}"]
        for link in links:
            pan = _link_pan(link)
            lines.append(f"· {PAN_LABELS.get(pan, pan or '链接')} {_link_url(link)}")
        text = "\n".join(lines)

        tg_client = self._client("tg") or self._client("telegram")
        if tg_client is not None and hasattr(tg_client, "send_message") and self.db is not None:
            try:
                from ..clients.tg import escape_html, store_pending_links, transfer_buttons

                indices = store_pending_links(self.db, links, source_text=str(_g(post, "text", default="") or ""))
                buttons = []
                for i in indices:
                    buttons.extend(transfer_buttons(i))
                safe_lines = [f"📡 雷达新帖（{escape_html(channel)}）：{escape_html(title)}"]
                for link in links:
                    pan = _link_pan(link)
                    safe_lines.append(
                        f"· {escape_html(PAN_LABELS.get(pan, pan or '链接'))} <code>{escape_html(_link_url(link))}</code>"
                    )
                await _await_maybe(tg_client.send_message("\n".join(safe_lines), buttons=buttons))
                return
            except Exception:
                log.exception("雷达未匹配通知（TG 按钮）失败，退回普通通知")

        buttons = None
        pending = links
        if self.notify is not None and self.db is not None:
            try:
                from ..clients.tg import store_pending_links, transfer_buttons

                indices = store_pending_links(self.db, pending, source_text=str(_g(post, "text", default="") or ""))
                buttons = []
                for i in indices:
                    buttons.extend(transfer_buttons(i))
            except Exception:
                buttons = None
        await self._notify(text, buttons=buttons, pending_links=pending)

    async def run_radar_once(self) -> dict:
        summary: dict[str, Any] = {
            "channels": 0, "posts": 0, "matched": 0,
            "transferred": 0, "unmatched": 0, "errors": [],
        }
        if self._license_blocked():
            summary["skipped"] = "license"
            summary["errors"] = ["授权未激活或已过期，雷达轮询已暂停"]
            return summary
        self._run_unlocks = 0
        self._notified_keys = set()
        self._merged_notified_sub_ids = set()

        radar_client = self._client("radar")
        if radar_client is None:
            from ..clients.radar import RadarClient

            radar_client = RadarClient(self.settings)

        subs = [s for s in self._list_subs() if _truthy(_g(s, "enabled"), default=True)]

        for channel_cfg in self._radar_channels():
            channel = channel_cfg["name"]
            if self._radar_channel_dead_today(channel):
                continue  # 无公开预览的频道当日已确认，跳过（次日重试一次）
            summary["channels"] += 1
            last_id = self._radar_last_id(channel)
            try:
                posts, max_id = await _await_maybe(radar_client.fetch_new(channel, last_id))
            except Exception as exc:
                status = classify_error(exc)
                if status == "invalid":
                    # 频道无公开预览属永久性问题：当日标记跳过，只记一条警告，避免每轮刷 ERROR
                    self._radar_mark_dead(channel)
                    summary["errors"].append(f"{channel}: {exc}（当日跳过）")
                    self._log("warning", f"雷达频道不可用 {channel}：{exc}，当日跳过")
                else:
                    summary["errors"].append(f"{channel}: {exc}")
                    self._radar_log_error_once(channel, status, exc)
                continue  # 不推进 radar_state
            summary["posts"] += len(posts or [])
            batch_ok = True
            for post in posts or []:
                try:
                    candidates = self._post_candidates(post)
                    if not candidates:
                        continue
                    matched_subs = [
                        s for s in subs
                        if titles_match(_g(s, "title"), _g(post, "title_candidate"), _g(post, "text"))
                    ]
                    if not matched_subs:
                        summary["unmatched"] += 1
                        await self._notify_unmatched_post(post, candidates)
                        continue
                    for sub in matched_subs:
                        rule = self._get_rule(sub)
                        for cand in candidates:
                            if not _g(cand, "media_type"):
                                try:
                                    cand.media_type = str(_g(sub, "media_type", default="") or "")  # type: ignore[attr-defined]
                                except Exception:
                                    pass
                            outcome = await self.process_candidate(sub, rule, cand, "radar")
                            if outcome.get("action") in ("transferred", "notified"):
                                # 雷达命中新候选：清搜索退避，下轮订阅
                                # 轮询立即恢复正常搜索（闭环及时性）
                                self._update_sub_fields(sub, {
                                    "search_backoff_streak": 0,
                                    "next_search_at": "",
                                })
                            if outcome.get("action") == "transferred":
                                summary["matched"] += 1
                                summary["transferred"] += 1
                                await self.refresh_tracking(
                                    sub,
                                    extra_owned=set(outcome.get("transferred_pairs") or set()),
                                    seen_complete_candidate=candidate_is_complete(cand),
                                    notify_completion=True,
                                )
                            elif outcome.get("action") == "notified":
                                summary["matched"] += 1
                except Exception as exc:
                    batch_ok = False
                    summary["errors"].append(f"{channel}/{_g(post, 'post_id')}: {exc}")
                    self._log("error", f"雷达帖处理失败 {channel}/{_g(post, 'post_id')}：{exc}")
            if batch_ok and max_id and int(max_id) > last_id:
                self._radar_set_last_id(channel, int(max_id))
        return summary
