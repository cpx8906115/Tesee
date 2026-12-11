"""集数跟踪与候选评分：缺集计算、完成判定、同集多候选评分取优。

纯函数模块（不访问 DB/网络），供订阅引擎与 Web 详情页共用，方便单测。

集数表示：内部用 ``(season, episode)`` 元组集合；落库 JSON 用
``["S01E05", ...]`` 字符串列表，详情页直接展示 SxxExx 清单。

完成判定口径：
- 目标集数：TMDB 总集数 ``total_eps``（>0 时）为硬上限，候选最新集数
  ``candidate_max_ep`` 不得超过它（防异名资源污染出幻影缺集）；
  两者都已知时目标 = min(候选最新, 总集数)，避免把连载剧未播集算进缺集；
- ``completed``（完成标记）：已入库集数覆盖目标集数以内全部集，
  且没有待处理新候选覆盖缺集（即已追平且无新候选待处理）；
- ``finished``（已完结）：completed 且（TMDB 状态 Ended/Canceled，
  或见过完结候选），引擎据此把订阅状态置为 done 并发 TG 完成通知；
  仅追平连载剧 completed=True 但 finished=False，状态仍为追更中。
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
# 候选标题可信度（防异名资源污染缺集口径）
# ----------------------------------------------------------------------
_TITLE_NOISE_RE = re.compile(
    r"(19|20)\d{2}|s\d{1,2}e\d{1,4}|ep?\d{1,4}|第\s*\d+\s*[季集话期]"
    r"|更新至|全\s*\d+\s*[集话]|完结|全集|2160p|1080p|720p|480p|4k|uhd"
    r"|web-?dl|bluray|h\.?26[45]|x26[45]|hevc|aac|dts|中字|国语|双语"
    r"|简中|繁中|内封|内嵌|字幕|高清|超清|蓝光",
    re.IGNORECASE,
)
_TITLE_PUNCT_RE = re.compile(r"[\s\-_·・:：,，.。!！?？'\"“”‘’()（）\[\]【】{}<>《》/\\|]+")


def normalize_title(text: Any) -> str:
    """标题归一化：小写、去集数/年份/画质等噪声词与标点，留可比对主体。"""
    s = str(text or "").lower()
    s = _TITLE_NOISE_RE.sub(" ", s)
    s = _TITLE_PUNCT_RE.sub("", s)
    return s.strip()


def _bigrams(s: str) -> set[str]:
    return {s[i:i + 2] for i in range(len(s) - 1)} if len(s) >= 2 else ({s} if s else set())


def title_similarity(a: Any, b: Any) -> float:
    """归一化标题相似度 0~1：包含关系记 1，否则字符二元组 Jaccard。"""
    na, nb = normalize_title(a), normalize_title(b)
    if not na or not nb:
        return 0.0
    if na in nb or nb in na:
        return 1.0
    ba, bb = _bigrams(na), _bigrams(nb)
    if not ba or not bb:
        return 0.0
    return len(ba & bb) / len(ba | bb)


def _candidate_title_texts(candidate: Any) -> list[str]:
    texts = [
        str(_g(candidate, "title", default="") or ""),
        str(_g(candidate, "raw_text", default="") or ""),
    ]
    raw = _g(candidate, "raw")
    if isinstance(raw, dict):
        texts += [str(raw.get(k) or "") for k in ("title", "name", "text", "description")]
    return [t for t in texts if t.strip()]


def candidate_title_trusted(sub: Any, candidate: Any) -> tuple[bool, str]:
    """候选是否可信地属于该订阅（决定能否抬升 candidate_max_ep/参与缺集）。

    可信信号（任一命中即放行，宁可放行真资源）：
    - 候选 TMDB id 与订阅一致（不一致则硬判异名）；
    - 归一化标题包含关系或二元组相似度 ≥0.4；
    - 相似度 ≥0.25 且年份一致（别名/英文名资源的宽松通道）。
    硬否决（优先于相似度放行）：候选标题年份与订阅年份不一致、
    订阅带续作序号而候选标题无此序号——包含式相似度会把
    《复仇者联盟》误判为《复仇者联盟5》的同名资源（实测误解锁）。
    订阅无标题时无法判定，放行。
    """
    sub_title = str(_g(sub, "title", default="") or "").strip()
    if not sub_title:
        return True, "订阅无标题，无法判定异名，放行"
    sub_tmdb = str(_g(sub, "tmdb_id", default="") or "").strip()
    cand_tmdb = str(_g(candidate, "tmdb_id", default="") or "").strip()
    if not cand_tmdb:
        raw = _g(candidate, "raw")
        if isinstance(raw, dict):
            cand_tmdb = str(raw.get("tmdb_id") or "").strip()
    if sub_tmdb and cand_tmdb:
        if cand_tmdb == sub_tmdb:
            return True, "TMDB id 一致"
        return False, f"TMDB id 不一致（候选 {cand_tmdb} ≠ 订阅 {sub_tmdb}），疑似异名资源"
    # 硬否决 1：标题年份不一致（只看候选标题本身的年份，
    # 原始文本里的年份可能是简介噪声，不参与硬否决）
    sub_year = str(_g(sub, "year", default="") or "").strip()[:4]
    cand_title_text = str(_g(candidate, "title", default="") or "")
    cand_year_field = str(_g(candidate, "year", default="") or "").strip()[:4]
    year_match = re.search(r"(19|20)\d{2}", cand_title_text)
    cand_title_year = year_match.group(0) if year_match else cand_year_field
    if sub_year and cand_title_year and sub_year != cand_title_year:
        return False, (
            f"年份不一致（候选 {cand_title_year} ≠ 订阅 {sub_year}），"
            "疑似异名/异年资源")
    # 硬否决 2：订阅标题带续作序号（如「复仇者联盟5」）而候选
    # 标题归一化后不含该序号（无序号的前作/同名短标题不是续作）
    sub_norm = normalize_title(sub_title)
    sequel = re.search(r"(\d{1,2})$", sub_norm)
    if sequel and len(sub_norm) > len(sequel.group(1)):
        cand_norm = normalize_title(cand_title_text)
        num = sequel.group(1)
        # 剧集「第X季/S0X」写法在归一化时会被噪声规则吃掉序号，
        # 原标题带对应季号标记（阿拉伯或中文数字）时视为含序号
        cn = {"1": "一", "2": "二", "3": "三", "4": "四", "5": "五",
              "6": "六", "7": "七", "8": "八", "9": "九", "10": "十"}
        num_alt = num + (f"|{cn[num]}" if num in cn else "")
        season_marker = bool(re.search(
            rf"第\s*(?:{num_alt})\s*季|s0?{num}\b",
            cand_title_text, re.IGNORECASE))
        if cand_norm and num not in cand_norm and not season_marker:
            return False, (
                f"续作序号不一致（订阅含序号 {num}、"
                "候选标题无此序号），疑似前作/异名资源")
    best = 0.0
    for text in _candidate_title_texts(candidate):
        best = max(best, title_similarity(sub_title, text))
    if best >= 0.4:
        return True, f"标题相似度 {best:.2f}"
    sub_year = str(_g(sub, "year", default="") or "").strip()[:4]
    cand_year = str(_g(candidate, "year", default="") or "").strip()[:4]
    if not cand_year:
        m = re.search(r"(19|20)\d{2}", " ".join(_candidate_title_texts(candidate)))
        cand_year = m.group(0) if m else ""
    if best >= 0.25 and sub_year and cand_year and sub_year == cand_year:
        return True, f"标题相似度 {best:.2f} 且年份一致（{sub_year}）"
    return False, f"标题与订阅「{sub_title}」不匹配（相似度 {best:.2f}），疑似异名资源"


# ----------------------------------------------------------------------
# 缺集与完成判定
# ----------------------------------------------------------------------
def clamp_candidate_max(candidate_max_ep: int, total_eps: int = 0) -> int:
    """候选最新集数钳制：TMDB 总集数已知时不得超过它（防污染幻影缺集）。"""
    cand = max(int(candidate_max_ep or 0), 0)
    total = int(total_eps or 0)
    if total > 0:
        return min(cand, total)
    return cand


def episode_target(candidate_max_ep: int, total_eps: int = 0) -> int:
    """缺集/完成判定的目标集数上限。

    - 总集数未知：候选最新集数；
    - 总集数已知且尚无候选：总集数（新订阅缺集=全集）；
    - 两者都已知：min(候选最新, 总集数)——连载剧未播集不算缺集，
      污染候选抬高的集数被总集数钳住。
    """
    total = int(total_eps or 0)
    cand = max(int(candidate_max_ep or 0), 0)
    if total <= 0:
        return cand
    if cand <= 0:
        return total
    return min(cand, total)


def compute_missing(
    owned: set[EpisodePair],
    candidate_max_ep: int,
    *,
    season: int = 1,
    total_eps: int = 0,
) -> set[EpisodePair]:
    """缺集 = 目标集数以内未入库的集，只在 [1..目标] 内计算。

    目标为 0（尚无候选也无总集数）时无缺集。只计算订阅所属季；
    已入库超出目标的集数不产生负缺集，其他季集数不影响本季缺集。
    """
    target = episode_target(candidate_max_ep, total_eps)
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
    series_ended: bool = False,
    seen_complete_candidate: bool = False,
    pending_new_count: int = 0,
) -> dict[str, Any]:
    """完成判定：已入库覆盖目标集数且无新候选待处理 → completed。

    返回 {completed, finished, missing, target_eps, reason}。
    ``pending_new_count`` 为仍待处理且覆盖缺集的候选数（>0 时不算完成）。
    ``finished`` 需 TMDB 状态 Ended/Canceled（series_ended）或见过完结
    候选；仅总集数已知但仍在连载时只算追平，不算完结。
    """
    season = int(season or 1)
    target = episode_target(candidate_max_ep, total_eps)
    missing = compute_missing(owned, candidate_max_ep, season=season, total_eps=total_eps)
    owned_in_season = {e for s, e in owned if s == season}
    owned_count = min(len(owned_in_season), target) if target > 0 else len(owned_in_season)
    if target <= 0:
        return {
            "completed": False, "finished": False, "missing": missing,
            "target_eps": 0, "reason": "尚无候选集数",
        }
    if missing:
        return {
            "completed": False, "finished": False, "missing": missing,
            "target_eps": target,
            "reason": f"还缺 {len(missing)} 集（已入库 {owned_count}/{target}）",
        }
    if pending_new_count > 0:
        return {
            "completed": False, "finished": False, "missing": missing,
            "target_eps": target,
            "reason": f"已入库 {owned_count} 集，仍有 {pending_new_count} 条新候选待处理",
        }
    finished = bool(series_ended or seen_complete_candidate)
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
DEFAULT_SOURCE_PRIORITY = ("hdhaven", "re0", "jying", "radar")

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
    elif isinstance(raw, str) and raw.strip():
        order = tuple(s.strip().lower() for s in re.split(r"[,，\s]+", raw) if s.strip())
    else:
        order = ()
    if not order:
        return DEFAULT_SOURCE_PRIORITY
    # 旧设置可能不含新增来源（如 re0）：未列出的已知来源补到末尾，
    # 保持用户已列顺序不变，避免新来源被当未知来源打低分。
    missing = tuple(s for s in DEFAULT_SOURCE_PRIORITY if s not in order)
    return order + missing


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
