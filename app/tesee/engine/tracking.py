"""集数跟踪与候选评分：缺集计算、完成判定、同集多候选评分取优。

纯函数模块（不访问 DB/网络），供订阅引擎与 Web 详情页共用，方便单测。

集数表示：内部用 ``(season, episode)`` 元组集合；落库 JSON 用
``["S01E05", ...]`` 字符串列表，详情页直接展示 SxxExx 清单。

完成判定口径：
- 目标集数 = 已知总集数 ``total_eps``（>0 时），否则候选最新集数
  ``candidate_max_ep``（本季追更上限）；
- ``completed``（完成标记）：已入库集数覆盖目标集数以内全部集，
  且没有待处理新候选覆盖缺集（即已追平且无新候选待处理）；
- ``finished``（已完结）：completed 且（总集数已知，或见过完结候选），
  引擎据此把订阅状态置为 done 并发 TG 完成通知；仅追平连载剧
  completed=True 但 finished=False，状态仍为追更中。
"""

from __future__ import annotations

import json
import math
import re
from typing import Any, Iterable

from .episodes import extract_episodes, parse_episode_range, parse_season

EpisodePair = tuple[int, int]

_SXXEXX_RE = re.compile(r"^S(\d{1,2})E(\d{1,4})$", re.IGNORECASE)


def _g(obj: Any, *names: str, default: Any = None) -> Any:
    for name in names:
        if isinstance(obj, dict) and obj.get(name) not in (None, ""):
            return obj[name]
        val = getattr(obj, name, None)
        if val not in (None, ""):
            return val
    return default


# ----------------------------------------------------------------------
# SxxExx 表示
# ----------------------------------------------------------------------
def format_sxxexx(season: int, episode: int) -> str:
    return f"S{int(season):02d}E{int(episode):02d}"


def parse_sxxexx(text: Any) -> EpisodePair | None:
    match = _SXXEXX_RE.match(str(text or "").strip())
    if not match:
        return None
    return int(match.group(1)), int(match.group(2))


def pairs_to_json(pairs: Iterable[EpisodePair]) -> str:
    items = sorted({(int(s), int(e)) for s, e in pairs if int(e) > 0})
    return json.dumps([format_sxxexx(s, e) for s, e in items], ensure_ascii=False)


def pairs_from_json(text: Any) -> set[EpisodePair]:
    if not text:
        return set()
    if isinstance(text, (list, tuple, set)):
        items = list(text)
    else:
        try:
            items = json.loads(str(text))
        except (TypeError, ValueError):
            return set()
    out: set[EpisodePair] = set()
    for item in items or []:
        if isinstance(item, (list, tuple)) and len(item) == 2:
            try:
                out.add((int(item[0]), int(item[1])))
            except (TypeError, ValueError):
                continue
        elif isinstance(item, int):
            out.add((1, item))
        else:
            pair = parse_sxxexx(item)
            if pair:
                out.add(pair)
    return out


def pairs_to_labels(pairs: Iterable[EpisodePair]) -> list[str]:
    return [format_sxxexx(s, e) for s, e in sorted(pairs)]


def episode_pairs_from_text(text: Any, default_season: int = 1) -> set[EpisodePair]:
    """从集数文本（S01E05 / 第1-42集 / 更新至18集）提取 (季, 集) 集合。"""
    if text is None or text == "":
        return set()
    if isinstance(text, (set, list, tuple)):
        out: set[EpisodePair] = set()
        for item in text:
            if isinstance(item, (list, tuple)) and len(item) == 2:
                out.add((int(item[0]), int(item[1])))
            elif isinstance(item, int):
                out.add((int(default_season or 1), item))
            else:
                out |= episode_pairs_from_text(item, default_season)
        return out
    parsed = parse_episode_range(str(text))
    season = parsed.season or parse_season(str(text)) or int(default_season or 1)
    return {(int(season), int(ep)) for ep in parsed.episodes}


def candidate_episode_pairs(candidate: Any, default_season: int = 1) -> set[EpisodePair]:
    """候选覆盖的 (季, 集) 集合：优先 episode_range，其次标题/原始文本。"""
    season_hint = _g(candidate, "season")
    try:
        season_hint = int(season_hint) if season_hint else int(default_season or 1)
    except (TypeError, ValueError):
        season_hint = int(default_season or 1)
    for field in ("episode_range", "episodes", "episode"):
        value = _g(candidate, field)
        if value:
            pairs = episode_pairs_from_text(value, season_hint)
            if pairs:
                return pairs
    text = f"{_g(candidate, 'title', default='')} {_g(candidate, 'raw_text', default='')}"
    raw = _g(candidate, "raw")
    if isinstance(raw, dict):
        text += " " + " ".join(
            str(raw.get(k) or "") for k in ("text", "title", "description", "name")
        )
    return episode_pairs_from_text(text, season_hint)


def max_episode_of(pairs: Iterable[EpisodePair], season: int | None = None) -> int:
    eps = [e for s, e in pairs if season is None or s == season]
    return max(eps) if eps else 0


# ----------------------------------------------------------------------
# 缺集与完成判定
# ----------------------------------------------------------------------
def compute_missing(
    owned: set[EpisodePair],
    candidate_max_ep: int,
    *,
    season: int = 1,
    total_eps: int = 0,
) -> set[EpisodePair]:
    """缺集 = 目标集数（总集数优先，否则候选最新集数）以内未入库的集。

    目标为 0（尚无候选也无总集数）时无缺集。只计算订阅所属季；
    已入库的其他季集数不影响本季缺集。
    """
    target = int(total_eps or 0) or int(candidate_max_ep or 0)
    if target <= 0:
        return set()
    season = int(season or 1)
    return {(season, ep) for ep in range(1, target + 1) if (season, ep) not in owned}


def evaluate_completion(
    owned: set[EpisodePair],
    candidate_max_ep: int,
    *,
    season: int = 1,
    total_eps: int = 0,
    seen_complete_candidate: bool = False,
    pending_new_count: int = 0,
) -> dict[str, Any]:
    """完成判定：候选集数=已入库且无新候选待处理 → completed。

    返回 {completed, finished, missing, target_eps, reason}。
    ``pending_new_count`` 为仍待处理且覆盖缺集的候选数（>0 时不算完成）。
    """
    season = int(season or 1)
    target = int(total_eps or 0) or int(candidate_max_ep or 0)
    missing = compute_missing(owned, candidate_max_ep, season=season, total_eps=total_eps)
    owned_in_season = {e for s, e in owned if s == season}
    if target <= 0:
        return {
            "completed": False, "finished": False, "missing": missing,
            "target_eps": 0, "reason": "尚无候选集数",
        }
    if missing:
        return {
            "completed": False, "finished": False, "missing": missing,
            "target_eps": target,
            "reason": f"还缺 {len(missing)} 集（已入库 {len(owned_in_season)}/{target}）",
        }
    if pending_new_count > 0:
        return {
            "completed": False, "finished": False, "missing": missing,
            "target_eps": target,
            "reason": f"已入库 {len(owned_in_season)} 集，仍有 {pending_new_count} 条新候选待处理",
        }
    finished = bool(int(total_eps or 0) > 0 or seen_complete_candidate)
    return {
        "completed": True,
        "finished": finished,
        "missing": missing,
        "target_eps": target,
        "reason": f"已完结（共 {target} 集）" if finished else f"已追至第 {target} 集",
    }


def owned_from_episode_texts(texts: Iterable[Any], default_season: int = 1) -> set[EpisodePair]:
    """从多段集数文本（转存成功记录的 episode_range 等）推算已入库集数。"""
    out: set[EpisodePair] = set()
    for text in texts or []:
        out |= episode_pairs_from_text(text, default_season)
    return out


# ----------------------------------------------------------------------
# 候选评分（同集多候选按评分取优）
# ----------------------------------------------------------------------
DEFAULT_WEIGHTS = {"resolution": 40.0, "subtitle": 20.0, "size": 15.0, "source": 25.0}
DEFAULT_SOURCE_PRIORITY = ("hdhaven", "jying", "radar")

_ZH_SUBTITLE_WORDS = ("中字", "中文", "国语", "双语", "简中", "繁中", "中英")
_SUBTITLE_WORDS = ("字幕", "外挂", "内封", "内嵌")
_NO_SUBTITLE_WORDS = ("无字幕", "生肉", "raw", "无字")


def res_rank(res: Any) -> int:
    """分辨率等级：480p=1, 720p=2, 1080p=3, 2160p/4K=4，未知=0。"""
    s = str(res or "").lower()
    if not s:
        return 0
    if "2160" in s or "4k" in s or "uhd" in s:
        return 4
    if "1080" in s:
        return 3
    if "720" in s:
        return 2
    if "480" in s or "360" in s:
        return 1
    return 0


def _candidate_text(candidate: Any) -> str:
    parts = [
        str(_g(candidate, "title", default="") or ""),
        str(_g(candidate, "raw_text", default="") or ""),
        str(_g(candidate, "res", "resolution", default="") or ""),
        str(_g(candidate, "episode_range", default="") or ""),
        str(_g(candidate, "subtitle", "subtitles", default="") or ""),
    ]
    raw = _g(candidate, "raw")
    if isinstance(raw, dict):
        parts += [str(raw.get(k) or "") for k in ("text", "title", "description", "name")]
    return " ".join(parts)


def subtitle_score(candidate: Any) -> float:
    """字幕分（0~1）：中字/国语/双语=1，有字幕提及=0.7，未知=0.3，无字幕=0。"""
    explicit = _g(candidate, "has_subtitle", "subtitle", "subtitles")
    if isinstance(explicit, bool):
        return 1.0 if explicit else 0.0
    text = _candidate_text(candidate).lower()
    if any(w in text for w in _NO_SUBTITLE_WORDS):
        return 0.0
    if any(w in text for w in _ZH_SUBTITLE_WORDS):
        return 1.0
    if any(w in text for w in _SUBTITLE_WORDS):
        return 0.7
    return 0.3


def _size_gb(candidate: Any) -> float | None:
    size_bytes = _g(candidate, "size_bytes", "size")
    if isinstance(size_bytes, (int, float)) and size_bytes > 0:
        return float(size_bytes) / 1e9
    text = str(_g(candidate, "size_text", default="") or "")
    if not text:
        text = str(_g(candidate, "title", default="") or "")
    match = re.search(r"(\d+(?:\.\d+)?)\s*(TB|GB|G|MB|M)\b", text, re.I)
    if not match:
        return None
    val, unit = float(match.group(1)), match.group(2).upper()
    if unit == "TB":
        return val * 1000
    if unit in ("GB", "G"):
        return val
    return val / 1000


def size_score(candidate: Any) -> float:
    """大小分（0~1）：按单集体积归一（约 2GB/集封顶），未知=0.3。"""
    size_gb = _size_gb(candidate)
    if size_gb is None:
        return 0.3
    eps = extract_episodes(str(_g(candidate, "episode_range", default="") or ""))
    per_ep = size_gb / max(len(eps), 1)
    if per_ep <= 0:
        return 0.0
    return min(1.0, math.log1p(per_ep) / math.log1p(2.0))


def source_score(source: Any, priority: Iterable[str] = DEFAULT_SOURCE_PRIORITY) -> float:
    """来源分（0~1）：按优先级列表位置，越靠前越高；未知来源=0.2。"""
    order = [str(s).strip().lower() for s in priority if str(s).strip()]
    name = str(source or "").strip().lower()
    if not order or not name:
        return 0.2
    if name in order:
        return (len(order) - order.index(name)) / len(order)
    return 0.2


def parse_weights(settings: Any) -> dict[str, float]:
    """从设置读评分权重（candidate_score_weight_*），缺失/非法回落默认。"""
    weights = dict(DEFAULT_WEIGHTS)
    if settings is None:
        return weights

    def _read(key: str) -> Any:
        if isinstance(settings, dict):
            return settings.get(key)
        fn = getattr(settings, "get", None)
        if callable(fn):
            try:
                return fn(key, "")
            except TypeError:
                try:
                    return fn(key)
                except Exception:
                    return None
            except Exception:
                return None
        return getattr(settings, key, None)

    for name, key in (
        ("resolution", "candidate_score_weight_resolution"),
        ("subtitle", "candidate_score_weight_subtitle"),
        ("size", "candidate_score_weight_size"),
        ("source", "candidate_score_weight_source"),
    ):
        raw = _read(key)
        if raw in (None, ""):
            continue
        try:
            weights[name] = max(0.0, float(raw))
        except (TypeError, ValueError):
            continue
    return weights


def parse_source_priority(settings: Any) -> tuple[str, ...]:
    raw = None
    if isinstance(settings, dict):
        raw = settings.get("candidate_source_priority")
    elif settings is not None:
        fn = getattr(settings, "get", None)
        if callable(fn):
            try:
                raw = fn("candidate_source_priority", "")
            except Exception:
                raw = None
    if isinstance(raw, (list, tuple)):
        order = tuple(str(s).strip().lower() for s in raw if str(s).strip())
        return order or DEFAULT_SOURCE_PRIORITY
    if isinstance(raw, str) and raw.strip():
        order = tuple(s.strip().lower() for s in re.split(r"[,，\s]+", raw) if s.strip())
        return order or DEFAULT_SOURCE_PRIORITY
    return DEFAULT_SOURCE_PRIORITY


def score_candidate(
    candidate: Any,
    weights: dict[str, float] | None = None,
    source_priority: Iterable[str] = DEFAULT_SOURCE_PRIORITY,
    *,
    source: str = "",
) -> tuple[float, dict[str, float]]:
    """候选总分与分项：分辨率/字幕/大小/来源四项加权（权重可配）。"""
    w = dict(DEFAULT_WEIGHTS)
    if weights:
        w.update({k: float(v) for k, v in weights.items() if k in w})
    rank = res_rank(_g(candidate, "res", "resolution", "quality", default=""))
    if not rank:
        rank = res_rank(_candidate_text(candidate))
    breakdown = {
        "resolution": rank / 4.0,
        "subtitle": subtitle_score(candidate),
        "size": size_score(candidate),
        "source": source_score(source or _g(candidate, "source", default=""), source_priority),
    }
    total = sum(breakdown[k] * w[k] for k in breakdown)
    return round(total, 4), breakdown


def candidate_points(candidate: Any) -> int:
    val = _g(candidate, "points", "cost", "price", "point_cost")
    try:
        return int(float(val)) if val not in (None, "") else 0
    except (TypeError, ValueError):
        return 0


def sort_by_score(
    items: list[tuple[Any, str]],
    weights: dict[str, float] | None = None,
    source_priority: Iterable[str] = DEFAULT_SOURCE_PRIORITY,
) -> list[tuple[Any, str, float]]:
    """把 (候选, 来源) 列表按评分降序排（同分时积分低者优先，再按原序）。"""
    scored = []
    for idx, (cand, source) in enumerate(items):
        score, _ = score_candidate(cand, weights, source_priority, source=source)
        scored.append((cand, source, score, candidate_points(cand), idx))
    scored.sort(key=lambda x: (-x[2], x[3], x[4]))
    return [(cand, source, score) for cand, source, score, _pts, _idx in scored]
