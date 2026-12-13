"""数据模型与仓储函数：订阅、规则、台账、日志、任务状态。

所有 SQL 均参数化；更新函数只允许白名单列，防止拼错列名或注入。
布尔字段在库中存 0/1，对外以 ``bool`` 暴露。
"""

from __future__ import annotations

import hashlib
from dataclasses import asdict, dataclass
from typing import Any, Sequence

from ..db import Database, local_today_str, now_iso, today_str


def _bool(value: Any) -> bool:
    return bool(int(value)) if isinstance(value, (int, float)) else bool(value)


def _int(value: Any, default: int = 0) -> int:
    try:
        return int(value)
    except (TypeError, ValueError):
        return default


def _opt_int(value: Any) -> int | None:
    if value is None or value == "":
        return None
    try:
        return int(value)
    except (TypeError, ValueError):
        return None


def link_hash_of(link: str) -> str:
    """分享链接的台账哈希（sha256 十六进制）。"""
    return hashlib.sha256((link or "").strip().encode("utf-8")).hexdigest()


# ----------------------------------------------------------------------
# 数据类
# ----------------------------------------------------------------------
@dataclass
class SubRule:
    id: int = 0
    name: str = ""
    sort: int = 0
    enabled: bool = True
    media_type: str = ""
    include_words: str = ""
    exclude_words: str = ""
    resolution: str = ""
    uploader: str = ""
    sources: str = ""
    min_size: str = ""
    max_size: str = ""
    max_points: int = 0
    free_only: bool = False
    pans: str = "guangya"
    min_eps: int = 0
    auto_unlock: bool = True
    auto_transfer: bool = True
    wait_upgrade: bool = False
    target_res: str = ""
    # 规则增强（空/0 = 不限，旧规则兼容）
    ep_min: int = 0
    ep_max: int = 0
    min_resolution: str = ""
    subtitle_req: str = ""
    max_points_per_ep: int = 0

    @classmethod
    def from_row(cls, row: dict) -> "SubRule":
        return cls(
            id=_int(row.get("id")),
            name=row.get("name") or "",
            sort=_int(row.get("sort")),
            enabled=_bool(row.get("enabled", 1)),
            media_type=row.get("media_type") or "",
            include_words=row.get("include_words") or "",
            exclude_words=row.get("exclude_words") or "",
            resolution=row.get("resolution") or "",
            uploader=row.get("uploader") or "",
            sources=row.get("sources") or "",
            min_size=row.get("min_size") or "",
            max_size=row.get("max_size") or "",
            max_points=_int(row.get("max_points")),
            free_only=_bool(row.get("free_only", 0)),
            pans=row.get("pans") or "guangya",
            min_eps=_int(row.get("min_eps")),
            auto_unlock=_bool(row.get("auto_unlock", 1)),
            auto_transfer=_bool(row.get("auto_transfer", 1)),
            wait_upgrade=_bool(row.get("wait_upgrade", 0)),
            target_res=row.get("target_res") or "",
            ep_min=_int(row.get("ep_min")),
            ep_max=_int(row.get("ep_max")),
            min_resolution=row.get("min_resolution") or "",
            subtitle_req=row.get("subtitle_req") or "",
            max_points_per_ep=_int(row.get("max_points_per_ep")),
        )

    def to_dict(self) -> dict:
        return asdict(self)


@dataclass
class Sub:
    id: int = 0
    media_type: str = "tv"
    tmdb_id: str = ""
    title: str = ""
    year: str = ""
    poster_path: str = ""
    enabled: bool = True
    rule_id: int | None = None
    pan_pref: str = "guangya"
    wait_upgrade: bool = False
    target_res: str = ""
    state: str = "following"
    state_reason: str = ""
    last_check: str = ""
    created: str = ""
    # 集数跟踪（缺集计算/完成判定）
    owned_eps_count: int = 0
    owned_eps_json: str = "[]"
    candidate_max_ep: int = 0
    missing_eps_json: str = "[]"
    completed: bool = False
    completed_at: str = ""
    total_eps: int = 0
    tmdb_status: str = ""
    season: int = 1
    emby_item_id: str = ""
    # 订阅请求量治理：搜索退避状态与 TMDB 回填时刻
    search_backoff_streak: int = 0
    next_search_at: str = ""
    last_search_sig: str = ""
    last_search_at: str = ""
    tmdb_checked_at: str = ""

    @classmethod
    def from_row(cls, row: dict) -> "Sub":
        return cls(
            id=_int(row.get("id")),
            media_type=row.get("media_type") or "tv",
            tmdb_id=row.get("tmdb_id") or "",
            title=row.get("title") or "",
            year=row.get("year") or "",
            poster_path=row.get("poster_path") or "",
            enabled=_bool(row.get("enabled", 1)),
            rule_id=_opt_int(row.get("rule_id")),
            pan_pref=row.get("pan_pref") or "guangya",
            wait_upgrade=_bool(row.get("wait_upgrade", 0)),
            target_res=row.get("target_res") or "",
            state=row.get("state") or "following",
            state_reason=row.get("state_reason") or "",
            last_check=row.get("last_check") or "",
            created=row.get("created") or "",
            owned_eps_count=_int(row.get("owned_eps_count")),
            owned_eps_json=row.get("owned_eps_json") or "[]",
            candidate_max_ep=_int(row.get("candidate_max_ep")),
            missing_eps_json=row.get("missing_eps_json") or "[]",
            completed=_bool(row.get("completed", 0)),
            completed_at=row.get("completed_at") or "",
            total_eps=_int(row.get("total_eps")),
            tmdb_status=row.get("tmdb_status") or "",
            season=_int(row.get("season"), 1) or 1,
            emby_item_id=row.get("emby_item_id") or "",
            search_backoff_streak=_int(row.get("search_backoff_streak")),
            next_search_at=row.get("next_search_at") or "",
            last_search_sig=row.get("last_search_sig") or "",
            last_search_at=row.get("last_search_at") or "",
            tmdb_checked_at=row.get("tmdb_checked_at") or "",
        )

    def to_dict(self) -> dict:
        return asdict(self)


@dataclass
class SubSeen:
    id: int = 0
    sub_id: int = 0
    source: str = ""
    slug: str = ""
    episode_range: str = ""
    res: str = ""
    size_text: str = ""
    link_hash: str = ""
    ts: str = ""

    @classmethod
    def from_row(cls, row: dict) -> "SubSeen":
        return cls(
            id=_int(row.get("id")),
            sub_id=_int(row.get("sub_id")),
            source=row.get("source") or "",
            slug=row.get("slug") or "",
            episode_range=row.get("episode_range") or "",
            res=row.get("res") or "",
            size_text=row.get("size_text") or "",
            link_hash=row.get("link_hash") or "",
            ts=row.get("ts") or "",
        )

    def to_dict(self) -> dict:
        return asdict(self)


#: 候选状态：pending 待处理 / unlocked 已解锁 / ignored 已忽略 /
#: transferred 已转存 / skipped 未命中（规则或非缺集，解释见 rule_explanation）
CANDIDATE_STATUSES = ("pending", "unlocked", "ignored", "transferred", "skipped", "invalid")
CANDIDATE_STATUS_LABELS = {
    "pending": "待处理",
    "unlocked": "已解锁",
    "ignored": "已忽略",
    "transferred": "已转存",
    "skipped": "未命中",
    "invalid": "链接失效",
}


@dataclass
class Candidate:
    id: int = 0
    sub_id: int = 0
    source: str = ""
    slug: str = ""
    resource_id: str = ""
    ticket: str = ""
    tmdb_id: str = ""
    title: str = ""
    episode_range: str = ""
    episodes_json: str = "[]"
    season: int = 1
    res: str = ""
    size_text: str = ""
    size_bytes: int = 0
    points: int = 0
    pan_type: str = ""
    needs_unlock: bool = False
    link: str = ""
    access_code: str = ""
    link_hash: str = ""
    score: float = 0.0
    rule_id: int | None = None
    rule_matched: bool = False
    rule_explanation: str = ""
    status: str = "pending"
    unlock_id: int | None = None
    first_seen: str = ""
    last_seen: str = ""

    @classmethod
    def from_row(cls, row: dict) -> "Candidate":
        try:
            score = float(row.get("score") or 0)
        except (TypeError, ValueError):
            score = 0.0
        return cls(
            id=_int(row.get("id")),
            sub_id=_int(row.get("sub_id")),
            source=row.get("source") or "",
            slug=row.get("slug") or "",
            resource_id=row.get("resource_id") or "",
            ticket=row.get("ticket") or "",
            tmdb_id=row.get("tmdb_id") or "",
            title=row.get("title") or "",
            episode_range=row.get("episode_range") or "",
            episodes_json=row.get("episodes_json") or "[]",
            season=_int(row.get("season"), 1) or 1,
            res=row.get("res") or "",
            size_text=row.get("size_text") or "",
            size_bytes=_int(row.get("size_bytes")),
            points=_int(row.get("points")),
            pan_type=row.get("pan_type") or "",
            needs_unlock=_bool(row.get("needs_unlock", 0)),
            link=row.get("link") or "",
            access_code=row.get("access_code") or "",
            link_hash=row.get("link_hash") or "",
            score=score,
            rule_id=_opt_int(row.get("rule_id")),
            rule_matched=_bool(row.get("rule_matched", 0)),
            rule_explanation=row.get("rule_explanation") or "",
            status=row.get("status") or "pending",
            unlock_id=_opt_int(row.get("unlock_id")),
            first_seen=row.get("first_seen") or "",
            last_seen=row.get("last_seen") or "",
        )

    def to_dict(self) -> dict:
        data = asdict(self)
        # ticket/access_code 是解锁凭据材料，不进页面/日志的 dict 展示
        data.pop("ticket", None)
        return data


@dataclass
class UnlockLog:
    id: int = 0
    ts: str = ""
    source: str = ""
    sub_id: int | None = None
    title: str = ""
    slug: str = ""
    pan_type: str = ""
    points_before: int | None = None
    points_after: int | None = None
    link: str = ""
    episode_range: str = ""
    size_text: str = ""
    res: str = ""
    status: str = ""
    error: str = ""

    @classmethod
    def from_row(cls, row: dict) -> "UnlockLog":
        return cls(
            id=_int(row.get("id")),
            ts=row.get("ts") or "",
            source=row.get("source") or "",
            sub_id=_opt_int(row.get("sub_id")),
            title=row.get("title") or "",
            slug=row.get("slug") or "",
            pan_type=row.get("pan_type") or "",
            points_before=_opt_int(row.get("points_before")),
            points_after=_opt_int(row.get("points_after")),
            link=row.get("link") or "",
            episode_range=row.get("episode_range") or "",
            size_text=row.get("size_text") or "",
            res=row.get("res") or "",
            status=row.get("status") or "",
            error=row.get("error") or "",
        )

    def to_dict(self) -> dict:
        return asdict(self)


@dataclass
class TransferRecord:
    id: int = 0
    ts: str = ""
    unlock_id: int | None = None
    pan: str = ""
    share_url: str = ""
    target_dir: str = ""
    status: str = ""
    error: str = ""
    detail: str = ""
    retry_count: int = 0
    next_retry_at: str = ""

    @classmethod
    def from_row(cls, row: dict) -> "TransferRecord":
        return cls(
            id=_int(row.get("id")),
            ts=row.get("ts") or "",
            unlock_id=_opt_int(row.get("unlock_id")),
            pan=row.get("pan") or "",
            share_url=row.get("share_url") or "",
            target_dir=row.get("target_dir") or "",
            status=row.get("status") or "",
            error=row.get("error") or "",
            detail=row.get("detail") or "",
            retry_count=_int(row.get("retry_count")),
            next_retry_at=row.get("next_retry_at") or "",
        )

    def to_dict(self) -> dict:
        return asdict(self)


@dataclass
class CheckinLog:
    id: int = 0
    site: str = ""
    day: str = ""
    ts: str = ""
    ok: bool = False
    points: int = 0
    message: str = ""
    total: int = 0

    @classmethod
    def from_row(cls, row: dict) -> "CheckinLog":
        return cls(
            id=_int(row.get("id")),
            site=row.get("site") or "",
            day=row.get("day") or "",
            ts=row.get("ts") or "",
            ok=_bool(row.get("ok", 0)),
            points=_int(row.get("points")),
            message=row.get("message") or "",
            total=_int(row.get("total")),
        )

    def to_dict(self) -> dict:
        return asdict(self)


@dataclass
class TaskState:
    name: str = ""
    last_run: str = ""
    next_run: str = ""
    ok: bool = True
    message: str = ""

    @classmethod
    def from_row(cls, row: dict) -> "TaskState":
        return cls(
            name=row.get("name") or "",
            last_run=row.get("last_run") or "",
            next_run=row.get("next_run") or "",
            ok=_bool(row.get("ok", 1)),
            message=row.get("message") or "",
        )

    def to_dict(self) -> dict:
        return asdict(self)


@dataclass
class AppLog:
    id: int = 0
    ts: str = ""
    level: str = "INFO"
    source: str = ""
    message: str = ""

    @classmethod
    def from_row(cls, row: dict) -> "AppLog":
        return cls(
            id=_int(row.get("id")),
            ts=row.get("ts") or "",
            level=row.get("level") or "INFO",
            source=row.get("source") or "",
            message=row.get("message") or "",
        )

    def to_dict(self) -> dict:
        return asdict(self)


# ----------------------------------------------------------------------
# 通用更新
# ----------------------------------------------------------------------
_BOOL_COLUMNS = {
    "enabled",
    "free_only",
    "auto_unlock",
    "auto_transfer",
    "wait_upgrade",
    "ok",
    "completed",
    "needs_unlock",
    "rule_matched",
}


def _update(db: Database, table: str, row_id: int, fields: dict, allowed: set[str]) -> int:
    clean = {k: v for k, v in fields.items() if k in allowed}
    if not clean:
        return 0
    assignments = []
    params: list[Any] = []
    for key, value in clean.items():
        assignments.append(f"{key}=?")
        if key in _BOOL_COLUMNS and isinstance(value, bool):
            params.append(1 if value else 0)
        else:
            params.append(value)
    params.append(row_id)
    return db.execute(f"UPDATE {table} SET {', '.join(assignments)} WHERE id=?", params)


def _insert_bool_safe(data: dict) -> dict:
    return {
        k: (1 if v else 0) if k in _BOOL_COLUMNS and isinstance(v, bool) else v
        for k, v in data.items()
    }


# ----------------------------------------------------------------------
# 订阅
# ----------------------------------------------------------------------
_SUB_COLUMNS = {
    "media_type",
    "tmdb_id",
    "title",
    "year",
    "poster_path",
    "enabled",
    "rule_id",
    "pan_pref",
    "wait_upgrade",
    "target_res",
    "state",
    "state_reason",
    "last_check",
    "owned_eps_count",
    "owned_eps_json",
    "candidate_max_ep",
    "missing_eps_json",
    "completed",
    "completed_at",
    "total_eps",
    "tmdb_status",
    "season",
    "emby_item_id",
    "search_backoff_streak",
    "next_search_at",
    "last_search_sig",
    "last_search_at",
    "tmdb_checked_at",
}


def list_subs(db: Database, enabled_only: bool = False) -> list[Sub]:
    sql = "SELECT * FROM tesee_subs"
    if enabled_only:
        sql += " WHERE enabled=1"
    sql += " ORDER BY id"
    return [Sub.from_row(r) for r in db.query_all(sql)]


def get_sub(db: Database, sub_id: int) -> Sub | None:
    row = db.query_one("SELECT * FROM tesee_subs WHERE id=?", (sub_id,))
    return Sub.from_row(row) if row else None


def create_sub(
    db: Database,
    *,
    title: str,
    media_type: str = "tv",
    tmdb_id: str = "",
    year: str = "",
    poster_path: str = "",
    enabled: bool = True,
    rule_id: int | None = None,
    pan_pref: str = "guangya",
    wait_upgrade: bool = False,
    target_res: str = "",
    state: str = "following",
    state_reason: str = "",
    owned_eps_count: int = 0,
    owned_eps_json: str = "[]",
    candidate_max_ep: int = 0,
    missing_eps_json: str = "[]",
    total_eps: int = 0,
    tmdb_status: str = "",
    season: int = 1,
    emby_item_id: str = "",
) -> int:
    return db.insert(
        "tesee_subs",
        _insert_bool_safe(
            {
                "media_type": media_type,
                "tmdb_id": str(tmdb_id or ""),
                "title": title,
                "year": str(year or ""),
                "poster_path": poster_path,
                "enabled": enabled,
                "rule_id": rule_id,
                "pan_pref": pan_pref,
                "wait_upgrade": wait_upgrade,
                "target_res": target_res,
                "state": state,
                "state_reason": state_reason,
                "created": now_iso(),
                "owned_eps_count": int(owned_eps_count or 0),
                "owned_eps_json": owned_eps_json or "[]",
                "candidate_max_ep": int(candidate_max_ep or 0),
                "missing_eps_json": missing_eps_json or "[]",
                "total_eps": int(total_eps or 0),
                "tmdb_status": str(tmdb_status or ""),
                "season": int(season or 1),
                "emby_item_id": str(emby_item_id or ""),
            }
        ),
    )


def update_sub(db: Database, sub_id: int, **fields: Any) -> int:
    return _update(db, "tesee_subs", sub_id, fields, _SUB_COLUMNS)


def delete_sub(db: Database, sub_id: int) -> int:
    return db.execute("DELETE FROM tesee_subs WHERE id=?", (sub_id,))


# ----------------------------------------------------------------------
# 规则
# ----------------------------------------------------------------------
_RULE_COLUMNS = {
    "name",
    "sort",
    "enabled",
    "media_type",
    "include_words",
    "exclude_words",
    "resolution",
    "uploader",
    "sources",
    "min_size",
    "max_size",
    "max_points",
    "free_only",
    "pans",
    "min_eps",
    "auto_unlock",
    "auto_transfer",
    "wait_upgrade",
    "target_res",
    "ep_min",
    "ep_max",
    "min_resolution",
    "subtitle_req",
    "max_points_per_ep",
}


def list_rules(db: Database, enabled_only: bool = False) -> list[SubRule]:
    sql = "SELECT * FROM tesee_sub_rules"
    if enabled_only:
        sql += " WHERE enabled=1"
    sql += " ORDER BY sort, id"
    return [SubRule.from_row(r) for r in db.query_all(sql)]


def get_rule(db: Database, rule_id: int) -> SubRule | None:
    row = db.query_one("SELECT * FROM tesee_sub_rules WHERE id=?", (rule_id,))
    return SubRule.from_row(row) if row else None


def create_rule(db: Database, *, name: str, **fields: Any) -> int:
    data = {k: v for k, v in fields.items() if k in _RULE_COLUMNS}
    data["name"] = name
    return db.insert("tesee_sub_rules", _insert_bool_safe(data))


def update_rule(db: Database, rule_id: int, **fields: Any) -> int:
    return _update(db, "tesee_sub_rules", rule_id, fields, _RULE_COLUMNS)


def delete_rule(db: Database, rule_id: int) -> int:
    return db.execute("DELETE FROM tesee_sub_rules WHERE id=?", (rule_id,))


# ----------------------------------------------------------------------
# 已处理台账（防重复解锁）
# ----------------------------------------------------------------------
def record_seen(
    db: Database,
    sub_id: int,
    *,
    source: str = "",
    slug: str = "",
    episode_range: str = "",
    res: str = "",
    size_text: str = "",
    link: str = "",
    link_hash: str = "",
) -> int:
    """记录一条已处理资源；同 (sub_id, link_hash) 已存在时返回已有 id。"""
    digest = link_hash or (link_hash_of(link) if link else "")
    if digest:
        existing = db.query_one(
            "SELECT id FROM tesee_sub_seen WHERE sub_id=? AND link_hash=?", (sub_id, digest)
        )
        if existing:
            return _int(existing["id"])
    return db.insert(
        "tesee_sub_seen",
        {
            "sub_id": sub_id,
            "source": source,
            "slug": slug,
            "episode_range": episode_range,
            "res": res,
            "size_text": size_text,
            "link_hash": digest,
            "ts": now_iso(),
        },
    )


def has_seen(
    db: Database,
    sub_id: int,
    *,
    source: str | None = None,
    slug: str | None = None,
    link: str | None = None,
    link_hash: str | None = None,
    episode_range: str | None = None,
) -> bool:
    """是否已处理过该资源：优先按链接哈希，其次 (source, slug[, 集数])。"""
    digest = link_hash or (link_hash_of(link) if link else "")
    if digest:
        row = db.query_one(
            "SELECT id FROM tesee_sub_seen WHERE sub_id=? AND link_hash=?", (sub_id, digest)
        )
        if row:
            return True
    if source is not None and slug:
        sql = "SELECT id FROM tesee_sub_seen WHERE sub_id=? AND source=? AND slug=?"
        params: list[Any] = [sub_id, source, slug]
        if episode_range is not None:
            sql += " AND episode_range=?"
            params.append(episode_range)
        return db.query_one(sql, params) is not None
    return False


def list_seen(db: Database, sub_id: int, limit: int = 200) -> list[SubSeen]:
    rows = db.query_all(
        "SELECT * FROM tesee_sub_seen WHERE sub_id=? ORDER BY id DESC LIMIT ?",
        (sub_id, int(limit)),
    )
    return [SubSeen.from_row(r) for r in rows]


# ----------------------------------------------------------------------
# 候选资源（轮询命中落库：待处理/已解锁/已忽略/已转存/未命中）
# ----------------------------------------------------------------------
_CANDIDATE_COLUMNS = {
    "source",
    "slug",
    "resource_id",
    "ticket",
    "tmdb_id",
    "title",
    "episode_range",
    "episodes_json",
    "season",
    "res",
    "size_text",
    "size_bytes",
    "points",
    "pan_type",
    "needs_unlock",
    "link",
    "access_code",
    "link_hash",
    "score",
    "rule_id",
    "rule_matched",
    "rule_explanation",
    "status",
    "unlock_id",
    "last_seen",
}

#: upsert 时保留既有状态的终态/进行态（忽略、已转存、链接失效不被新一轮搜索复活）
_CANDIDATE_STICKY_STATUSES = ("ignored", "transferred", "unlocked", "invalid")


def get_candidate(db: Database, candidate_id: int) -> Candidate | None:
    row = db.query_one("SELECT * FROM tesee_candidates WHERE id=?", (candidate_id,))
    return Candidate.from_row(row) if row else None


def find_candidate(
    db: Database,
    sub_id: int,
    *,
    source: str = "",
    slug: str = "",
    link: str = "",
    link_hash: str = "",
) -> Candidate | None:
    """按 (source, slug) 或链接哈希找既有候选（upsert 去重键）。"""
    if slug:
        row = db.query_one(
            "SELECT * FROM tesee_candidates WHERE sub_id=? AND source=? AND slug=?",
            (sub_id, source, slug),
        )
        if row:
            return Candidate.from_row(row)
    digest = link_hash or (link_hash_of(link) if link else "")
    if digest:
        row = db.query_one(
            "SELECT * FROM tesee_candidates WHERE sub_id=? AND link_hash=?",
            (sub_id, digest),
        )
        if row:
            return Candidate.from_row(row)
    return None


def upsert_candidate(
    db: Database,
    sub_id: int,
    *,
    source: str = "",
    slug: str = "",
    resource_id: str = "",
    ticket: str = "",
    tmdb_id: str = "",
    title: str = "",
    episode_range: str = "",
    episodes_json: str = "[]",
    season: int = 1,
    res: str = "",
    size_text: str = "",
    size_bytes: int = 0,
    points: int = 0,
    pan_type: str = "",
    needs_unlock: bool = False,
    link: str = "",
    access_code: str = "",
    score: float = 0.0,
    rule_id: int | None = None,
    rule_matched: bool = False,
    rule_explanation: str = "",
    status: str = "pending",
) -> tuple[int, bool]:
    """插入或更新一条候选，返回 (id, 是否新建)。

    去重键：(sub_id, source, slug)，无 slug 时用链接哈希。既有候选为
    ignored/transferred/unlocked 时保留状态（只刷新 last_seen 与元数据），
    其余状态按本次评估更新（规则改动后 skipped 可回到 pending）。
    """
    digest = link_hash_of(link) if link else ""
    existing = find_candidate(db, sub_id, source=source, slug=slug, link_hash=digest)
    now = now_iso()
    if existing is not None:
        fields: dict[str, Any] = {
            "title": title or existing.title,
            "episode_range": episode_range or existing.episode_range,
            "episodes_json": episodes_json or existing.episodes_json,
            "season": int(season or existing.season or 1),
            "res": res or existing.res,
            "size_text": size_text or existing.size_text,
            "size_bytes": int(size_bytes or existing.size_bytes or 0),
            "points": int(points or 0),
            "pan_type": pan_type or existing.pan_type,
            "needs_unlock": bool(needs_unlock),
            "score": float(score or 0),
            "rule_id": rule_id,
            "rule_matched": bool(rule_matched),
            "rule_explanation": rule_explanation,
            "last_seen": now,
        }
        if resource_id:
            fields["resource_id"] = resource_id
        if ticket:
            fields["ticket"] = ticket
        if tmdb_id:
            fields["tmdb_id"] = str(tmdb_id)
        if link:
            fields["link"] = link
            fields["link_hash"] = digest
        if access_code:
            fields["access_code"] = access_code
        if existing.status not in _CANDIDATE_STICKY_STATUSES:
            fields["status"] = status if status in CANDIDATE_STATUSES else "pending"
        _update(db, "tesee_candidates", existing.id, fields, _CANDIDATE_COLUMNS)
        return existing.id, False
    new_id = db.insert(
        "tesee_candidates",
        _insert_bool_safe(
            {
                "sub_id": int(sub_id),
                "source": source,
                "slug": slug,
                "resource_id": resource_id,
                "ticket": ticket,
                "tmdb_id": str(tmdb_id or ""),
                "title": title,
                "episode_range": episode_range,
                "episodes_json": episodes_json or "[]",
                "season": int(season or 1),
                "res": res,
                "size_text": size_text,
                "size_bytes": int(size_bytes or 0),
                "points": int(points or 0),
                "pan_type": pan_type,
                "needs_unlock": bool(needs_unlock),
                "link": link,
                "access_code": access_code,
                "link_hash": digest,
                "score": float(score or 0),
                "rule_id": rule_id,
                "rule_matched": bool(rule_matched),
                "rule_explanation": rule_explanation,
                "status": status if status in CANDIDATE_STATUSES else "pending",
                "first_seen": now,
                "last_seen": now,
            }
        ),
    )
    return new_id, True


def update_candidate(db: Database, candidate_id: int, **fields: Any) -> int:
    return _update(db, "tesee_candidates", candidate_id, fields, _CANDIDATE_COLUMNS)


def list_candidates(
    db: Database, sub_id: int, status: str | None = None, limit: int = 200
) -> list[Candidate]:
    if status:
        rows = db.query_all(
            "SELECT * FROM tesee_candidates WHERE sub_id=? AND status=? "
            "ORDER BY score DESC, id DESC LIMIT ?",
            (sub_id, status, int(limit)),
        )
    else:
        rows = db.query_all(
            "SELECT * FROM tesee_candidates WHERE sub_id=? ORDER BY score DESC, id DESC LIMIT ?",
            (sub_id, int(limit)),
        )
    return [Candidate.from_row(r) for r in rows]


# ----------------------------------------------------------------------
# 解锁 / 转存 / 签到日志
# ----------------------------------------------------------------------
def add_unlock_log(
    db: Database,
    *,
    source: str = "",
    sub_id: int | None = None,
    title: str = "",
    slug: str = "",
    pan_type: str = "",
    points_before: int | None = None,
    points_after: int | None = None,
    link: str = "",
    episode_range: str = "",
    size_text: str = "",
    res: str = "",
    status: str = "ok",
    error: str = "",
) -> int:
    return db.insert(
        "tesee_unlock_log",
        {
            "ts": now_iso(),
            "source": source,
            "sub_id": sub_id,
            "title": title,
            "slug": slug,
            "pan_type": pan_type,
            "points_before": points_before,
            "points_after": points_after,
            "link": link,
            "episode_range": episode_range,
            "size_text": size_text,
            "res": res,
            "status": status,
            "error": error,
        },
    )


def list_unlock_logs(
    db: Database, limit: int = 100, sub_id: int | None = None
) -> list[UnlockLog]:
    """解锁记录（id 降序）；sub_id 给定时只取该订阅的记录（SQL 过滤）。"""
    if sub_id is not None:
        rows = db.query_all(
            "SELECT * FROM tesee_unlock_log WHERE hidden=0 AND sub_id=? ORDER BY id DESC LIMIT ?",
            (int(sub_id), int(limit)),
        )
    else:
        rows = db.query_all(
            "SELECT * FROM tesee_unlock_log WHERE hidden=0 ORDER BY id DESC LIMIT ?", (int(limit),)
        )
    return [UnlockLog.from_row(r) for r in rows]


def get_unlock_log(db: Database, unlock_id: int) -> UnlockLog | None:
    row = db.query_one("SELECT * FROM tesee_unlock_log WHERE id=?", (unlock_id,))
    return UnlockLog.from_row(row) if row else None


def update_unlock_log(db: Database, unlock_id: int, **fields: Any) -> int:
    """更新解锁记录（转存终态时同步标记，如 invalid_link，避免凭旧 ok 记录重试死链接）。"""
    return _update(db, "tesee_unlock_log", unlock_id, fields, {"status", "error"})


def find_ok_unlock(
    db: Database, sub_id: int | None, *, slug: str = "", source: str = ""
) -> UnlockLog | None:
    """找某候选已有的成功解锁（重试转存时凭此幂等，不重复解锁扣分）。"""
    if slug:
        sql = "SELECT * FROM tesee_unlock_log WHERE slug=? AND status='ok'"
        params: list[Any] = [slug]
        if sub_id is not None:
            sql += " AND sub_id=?"
            params.append(sub_id)
        if source:
            sql += " AND source=?"
            params.append(source)
        sql += " ORDER BY id DESC LIMIT 1"
        row = db.query_one(sql, params)
        if row:
            return UnlockLog.from_row(row)
    return None


def successful_transfer_episodes(db: Database, sub_id: int) -> list[str]:
    """该订阅转存成功记录对应的集数文本（无 Emby 时推算已入库集数）。"""
    rows = db.query_all(
        "SELECT u.episode_range AS episode_range FROM tesee_transfers t "
        "JOIN tesee_unlock_log u ON u.id = t.unlock_id "
        "WHERE u.sub_id=? AND t.status IN ('ok', 'exists') "
        "AND u.episode_range <> '' ORDER BY t.id",
        (sub_id,),
    )
    return [str(r["episode_range"]) for r in rows if r.get("episode_range")]


def add_transfer(
    db: Database,
    *,
    unlock_id: int | None = None,
    pan: str = "",
    share_url: str = "",
    target_dir: str = "",
    status: str = "pending",
    error: str = "",
    detail: str = "",
    retry_count: int = 0,
    next_retry_at: str = "",
) -> int:
    return db.insert(
        "tesee_transfers",
        {
            "ts": now_iso(),
            "unlock_id": unlock_id,
            "pan": pan,
            "share_url": share_url,
            "target_dir": target_dir,
            "status": status,
            "error": error,
            "detail": detail,
            "retry_count": int(retry_count or 0),
            "next_retry_at": next_retry_at or "",
        },
    )


_TRANSFER_COLUMNS = {
    "unlock_id", "pan", "share_url", "target_dir", "status", "error", "detail",
    "retry_count", "next_retry_at", "ts",
}


def update_transfer(db: Database, transfer_id: int, **fields: Any) -> int:
    return _update(db, "tesee_transfers", transfer_id, fields, _TRANSFER_COLUMNS)


def get_transfer(db: Database, transfer_id: int) -> TransferRecord | None:
    row = db.query_one("SELECT * FROM tesee_transfers WHERE id=?", (transfer_id,))
    return TransferRecord.from_row(row) if row else None


def list_retry_queue(db: Database, max_retries: int, limit: int = 100) -> list[TransferRecord]:
    """重试队列：失败且未达重试上限、已排定下次重试时间的转存记录。"""
    rows = db.query_all(
        "SELECT * FROM tesee_transfers WHERE hidden=0 AND status='failed' AND retry_count < ? "
        "AND next_retry_at <> '' ORDER BY next_retry_at, id LIMIT ?",
        (int(max_retries), int(limit)),
    )
    return [TransferRecord.from_row(r) for r in rows]


def list_due_retries(
    db: Database, now_text: str, max_retries: int, limit: int = 50
) -> list[TransferRecord]:
    """到期可自动重试的记录（next_retry_at <= now，时间文本同格式可比）。"""
    rows = db.query_all(
        "SELECT * FROM tesee_transfers WHERE hidden=0 AND status='failed' AND retry_count < ? "
        "AND next_retry_at <> '' AND next_retry_at <= ? ORDER BY next_retry_at, id LIMIT ?",
        (int(max_retries), now_text, int(limit)),
    )
    return [TransferRecord.from_row(r) for r in rows]


def list_transfers(
    db: Database,
    limit: int = 100,
    status: str | None = None,
    pan: str | None = None,
    unlock_ids: Sequence[int] | None = None,
) -> list[TransferRecord]:
    """转存记录（id 降序）；status/pan/unlock_ids 均在 SQL 层过滤。

    unlock_ids 为空序列时直接返回 []（无解锁记录即无转存）。
    """
    where: list[str] = ["hidden=0"]
    params: list[Any] = []
    if status:
        where.append("status=?")
        params.append(status)
    if pan:
        where.append("pan=?")
        params.append(pan)
    if unlock_ids is not None:
        ids = [int(i) for i in unlock_ids]
        if not ids:
            return []
        where.append(f"unlock_id IN ({', '.join('?' for _ in ids)})")
        params.extend(ids)
    sql = "SELECT * FROM tesee_transfers"
    if where:
        sql += " WHERE " + " AND ".join(where)
    sql += " ORDER BY id DESC LIMIT ?"
    params.append(int(limit))
    rows = db.query_all(sql, params)
    return [TransferRecord.from_row(r) for r in rows]


# 记录删除 = 软删（hidden=1）：列表/统计/全局日志不再显示，待重试转存不再重试；
# 台账行保留，find_ok_unlock / 转存去重 / 已入库推算仍凭它防重复扣分与重复转存。
def hide_unlock_log(db: Database, unlock_id: int) -> int:
    return db.execute(
        "UPDATE tesee_unlock_log SET hidden=1 WHERE id=? AND hidden=0",
        (int(unlock_id),))


def clear_unlock_logs(db: Database) -> int:
    return db.execute("UPDATE tesee_unlock_log SET hidden=1 WHERE hidden=0")


def hide_transfer(db: Database, transfer_id: int) -> int:
    return db.execute(
        "UPDATE tesee_transfers SET hidden=1 WHERE id=? AND hidden=0",
        (int(transfer_id),))


def clear_transfers(db: Database) -> int:
    return db.execute("UPDATE tesee_transfers SET hidden=1 WHERE hidden=0")


def count_visible_transfers(db: Database) -> int:
    return _count(db, "SELECT COUNT(*) AS c FROM tesee_transfers WHERE hidden=0")


def add_checkin(
    db: Database,
    *,
    site: str,
    day: str | None = None,
    ok: bool = False,
    points: int = 0,
    message: str = "",
    total: int = 0,
) -> int:
    return db.insert(
        "tesee_checkin_log",
        {
            "site": site,
            "day": day or local_today_str(),
            "ts": now_iso(),
            "ok": 1 if ok else 0,
            "points": int(points),
            "message": message,
            "total": int(total),
        },
    )


def has_checkin(db: Database, site: str, day: str | None = None) -> bool:
    row = db.query_one(
        "SELECT id FROM tesee_checkin_log WHERE site=? AND day=? AND ok=1",
        (site, day or local_today_str()),
    )
    return row is not None


def list_checkins(db: Database, limit: int = 100, site: str | None = None) -> list[CheckinLog]:
    if site:
        rows = db.query_all(
            "SELECT * FROM tesee_checkin_log WHERE site=? ORDER BY id DESC LIMIT ?",
            (site, int(limit)),
        )
    else:
        rows = db.query_all("SELECT * FROM tesee_checkin_log ORDER BY id DESC LIMIT ?", (int(limit),))
    return [CheckinLog.from_row(r) for r in rows]


def latest_checkin_total(db: Database, site: str) -> int | None:
    """某站点最近一次成功签到的总积分（仪表盘展示）。"""
    row = db.query_one(
        "SELECT total FROM tesee_checkin_log WHERE site=? AND ok=1 ORDER BY id DESC LIMIT 1",
        (site,),
    )
    return _opt_int(row["total"]) if row else None


# ----------------------------------------------------------------------
# 雷达 / TG / 任务状态
# ----------------------------------------------------------------------
def get_radar_last_id(db: Database, channel: str) -> int:
    row = db.query_one("SELECT last_id FROM tesee_radar_state WHERE channel=?", (channel,))
    return _int(row["last_id"]) if row else 0


def set_radar_last_id(db: Database, channel: str, last_id: int) -> None:
    db.execute(
        "INSERT INTO tesee_radar_state (channel, last_id, updated) VALUES (?, ?, ?) "
        "ON CONFLICT(channel) DO UPDATE SET last_id=excluded.last_id, updated=excluded.updated",
        (channel, int(last_id), now_iso()),
    )


def list_radar_state(db: Database) -> list[dict]:
    return db.query_all("SELECT channel, last_id, updated FROM tesee_radar_state ORDER BY channel")


def get_tg_state(db: Database, key: str, default: str = "") -> str:
    row = db.query_one("SELECT value FROM tesee_tg_state WHERE key=?", (key,))
    return str(row["value"]) if row else default


def set_tg_state(db: Database, key: str, value: Any) -> None:
    db.execute(
        "INSERT INTO tesee_tg_state (key, value) VALUES (?, ?) "
        "ON CONFLICT(key) DO UPDATE SET value=excluded.value",
        (key, "" if value is None else str(value)),
    )


def get_task(db: Database, name: str) -> TaskState | None:
    row = db.query_one("SELECT * FROM tesee_tasks WHERE name=?", (name,))
    return TaskState.from_row(row) if row else None


def set_task(
    db: Database,
    name: str,
    *,
    last_run: str | None = None,
    next_run: str | None = None,
    ok: bool | None = None,
    message: str | None = None,
) -> None:
    """upsert 任务状态；未传的字段保持原值（新任务用默认值）。"""
    existing = get_task(db, name)
    db.execute(
        "INSERT INTO tesee_tasks (name, last_run, next_run, ok, message) VALUES (?, ?, ?, ?, ?) "
        "ON CONFLICT(name) DO UPDATE SET last_run=excluded.last_run, "
        "next_run=excluded.next_run, ok=excluded.ok, message=excluded.message",
        (
            name,
            last_run if last_run is not None else (existing.last_run if existing else ""),
            next_run if next_run is not None else (existing.next_run if existing else ""),
            (1 if ok else 0) if ok is not None else (1 if (existing.ok if existing else True) else 0),
            message if message is not None else (existing.message if existing else ""),
        ),
    )


def list_tasks(db: Database) -> list[TaskState]:
    return [TaskState.from_row(r) for r in db.query_all("SELECT * FROM tesee_tasks ORDER BY name")]


# ----------------------------------------------------------------------
# 应用日志
# ----------------------------------------------------------------------
def add_log(db: Database, level: str = "INFO", source: str = "", message: str = "") -> int:
    """写一条应用日志。落库前统一脱敏（不经 logging 链路，过滤器覆盖不到）。"""
    from ..logredact import redact_text

    return db.insert(
        "tesee_app_logs",
        {
            "ts": now_iso(),
            "level": (level or "INFO").upper(),
            "source": source,
            "message": redact_text(message or ""),
        },
    )


def list_logs(
    db: Database,
    limit: int = 200,
    level: str | None = None,
    source: str | None = None,
) -> list[AppLog]:
    sql = "SELECT * FROM tesee_app_logs WHERE 1=1"
    params: list[Any] = []
    if level:
        sql += " AND level=?"
        params.append(level.upper())
    if source:
        sql += " AND source=?"
        params.append(source)
    sql += " ORDER BY id DESC LIMIT ?"
    params.append(int(limit))
    return [AppLog.from_row(r) for r in db.query_all(sql, params)]


def count_logs(db: Database) -> int:
    """应用日志总条数（日志页一键清理确认文案用）。"""
    row = db.query_one("SELECT COUNT(*) AS c FROM tesee_app_logs")
    return _int(row["c"]) if row else 0


def clear_logs(db: Database) -> int:
    """清空全部应用日志（日志页一键清理），返回删除条数。

    只删日志页展示的 tesee_app_logs；慢请求表 slow_requests 不在此页
    展示，不在清理范围。90 天自动保留清理逻辑不受影响。
    """
    return db.execute("DELETE FROM tesee_app_logs")


# ----------------------------------------------------------------------
# 仪表盘
# ----------------------------------------------------------------------
def _count(db: Database, sql: str, params: tuple = ()) -> int:
    row = db.query_one(sql, params)
    return _int(row["c"]) if row else 0


def dashboard_stats(db: Database) -> dict:
    """仪表盘聚合数据（JSON 友好：记录以 dict 形式给出）。"""
    today = today_str()
    stats: dict[str, Any] = {
        "subs_total": _count(db, "SELECT COUNT(*) AS c FROM tesee_subs"),
        "subs_enabled": _count(db, "SELECT COUNT(*) AS c FROM tesee_subs WHERE enabled=1"),
        "subs_following": _count(
            db, "SELECT COUNT(*) AS c FROM tesee_subs WHERE state='following'"
        ),
        "subs_done": _count(db, "SELECT COUNT(*) AS c FROM tesee_subs WHERE state='done'"),
        "rules_total": _count(db, "SELECT COUNT(*) AS c FROM tesee_sub_rules"),
        "unlocks_total": _count(db, "SELECT COUNT(*) AS c FROM tesee_unlock_log WHERE hidden=0"),
        "unlocks_today": _count(
            db, "SELECT COUNT(*) AS c FROM tesee_unlock_log WHERE hidden=0 AND substr(ts,1,10)=?", (today,)
        ),
        "transfers_total": _count(db, "SELECT COUNT(*) AS c FROM tesee_transfers WHERE hidden=0"),
        "transfers_ok": _count(db, "SELECT COUNT(*) AS c FROM tesee_transfers WHERE hidden=0 AND status='ok'"),
        "transfers_failed": _count(
            db,
            "SELECT COUNT(*) AS c FROM tesee_transfers WHERE hidden=0 AND status NOT IN ('ok','pending','exists')",
        ),
        "transfers_today": _count(
            db, "SELECT COUNT(*) AS c FROM tesee_transfers WHERE hidden=0 AND substr(ts,1,10)=?", (today,)
        ),
        "checkins_today": _count(
            db, "SELECT COUNT(*) AS c FROM tesee_checkin_log WHERE day=? AND ok=1",
            (local_today_str(),),
        ),
        "recent_transfers": [t.to_dict() for t in list_transfers(db, limit=10)],
        "recent_unlocks": [u.to_dict() for u in list_unlock_logs(db, limit=10)],
        "recent_checkins": [c.to_dict() for c in list_checkins(db, limit=10)],
        "radar": list_radar_state(db),
        "tesee_tasks": [t.to_dict() for t in list_tasks(db)],
        "points": {},
    }
    sites = db.query_all("SELECT DISTINCT site FROM tesee_checkin_log")
    for row in sites:
        site = row["site"]
        total = latest_checkin_total(db, site)
        if total is not None:
            stats["points"][site] = total
    return stats
