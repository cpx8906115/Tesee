"""全局日志：聚合各子系统已有日志/记录表，统一时间倒序展示。

只读聚合，不新建表、不删数据。来源分类：
应用(tesee_app_logs) / 追更(解锁+转存) / 归档(history) / 下载(qB归档日志) /
签到(云盘+PT) / PT(推送记录) / 秒传同步 / 字幕 / 播放 / 系统(慢请求)。
慢请求量大易刷屏：默认视图（全部/级别筛选）排除，系统分类或勾选
「显示慢请求」才看。一键清理只清 tesee_app_logs，其余来源是业务记录不清。
"""

from __future__ import annotations

import logging
from typing import Any

from fastapi import APIRouter, Request
from fastapi.responses import RedirectResponse

from .web_util import redirect_to, render_page as _render

logger = logging.getLogger("mymedia.global_logs")
router = APIRouter()

CATEGORIES = [
    ("", "全部"), ("app", "应用"), ("subs", "追更"), ("archive", "归档"),
    ("download", "下载"), ("checkin", "签到"), ("pt", "PT"),
    ("rapid", "秒传同步"), ("subtitle", "字幕"), ("play", "播放"),
    ("system", "系统"),
]
PAGE_SIZE = 50

# 每段: (category, SQL) 统一列 ts/category/level/source/message
_SEGMENTS: list[tuple[str, str]] = [
    ("app", """
        SELECT ts, 'app' AS category, UPPER(level) AS level,
               COALESCE(NULLIF(source,''),'应用') AS source, message
        FROM tesee_app_logs"""),
    ("subs", """
        SELECT ts AS ts, 'subs' AS category, CASE WHEN status IN ('failed','error') OR error<>''
               THEN 'ERROR' ELSE 'INFO' END,
               '解锁·' || COALESCE(NULLIF(source,''),'—'),
               TRIM(COALESCE(NULLIF(title,''),'解锁') || ' ' || status ||
                    CASE WHEN error<>'' THEN '：' || error ELSE '' END)
        FROM tesee_unlock_log WHERE hidden=0"""),
    ("subs", """
        SELECT ts AS ts, 'subs' AS category, CASE WHEN status IN ('failed','error','needs_login')
               OR error<>'' THEN 'ERROR'
               WHEN status IN ('pending','running') THEN 'WARNING' ELSE 'INFO' END,
               '转存·' || COALESCE(NULLIF(pan,''),'—'),
               TRIM(status || CASE WHEN detail<>'' THEN ' ' || detail ELSE '' END ||
                    CASE WHEN error<>'' THEN '：' || error ELSE '' END)
        FROM tesee_transfers WHERE hidden=0"""),
    ("archive", """
        SELECT created AS ts, 'archive' AS category,
               CASE WHEN status LIKE '%fail%' OR status LIKE '%error%' OR COALESCE(error,'')<>''
               THEN 'ERROR' WHEN status LIKE '%skip%' THEN 'WARNING' ELSE 'INFO' END,
               '归档',
               TRIM(COALESCE(NULLIF(title,''),NULLIF(file_name,''),'归档') || ' ' ||
                    COALESCE(status,'') ||
                    CASE WHEN COALESCE(error,'')<>'' THEN '：' || error ELSE '' END)
        FROM history"""),
    ("download", """
        SELECT COALESCE(NULLIF(updated,''),created) AS ts, 'download' AS category,
               CASE WHEN status LIKE '%fail%' OR status LIKE '%error%' THEN 'ERROR'
               WHEN status LIKE '%skip%' OR status LIKE '%conflict%' THEN 'WARNING'
               ELSE 'INFO' END,
               '下载归档',
               TRIM(COALESCE(NULLIF(name,''),'下载') || ' ' || status ||
                    CASE WHEN detail<>'' THEN '：' || detail ELSE '' END)
        FROM mp_download_archive_log"""),
    ("checkin", """
        SELECT ts AS ts, 'checkin' AS category, CASE WHEN ok=1 THEN 'INFO' ELSE 'ERROR' END,
               '签到·' || site,
               TRIM(CASE WHEN message<>'' THEN message
                    WHEN ok=1 THEN '签到成功' ELSE '签到失败' END ||
                    CASE WHEN points<>0 THEN '（+' || points || '）' ELSE '' END)
        FROM tesee_checkin_log"""),
    ("checkin", """
        SELECT COALESCE(NULLIF(checked_at,''),created) AS ts, 'checkin' AS category,
               CASE WHEN status IN ('ok','success','already') THEN 'INFO' ELSE 'ERROR' END,
               'PT签到·' || COALESCE((SELECT name FROM pt_sites WHERE id=pt_checkins.site_id),'站点'),
               TRIM(COALESCE(NULLIF(message,''),status) ||
                    CASE WHEN COALESCE(bonus,'')<>'' THEN '（' || bonus || '）' ELSE '' END)
        FROM pt_checkins"""),
    ("pt", """
        SELECT created AS ts, 'pt' AS category,
               CASE WHEN status LIKE '%fail%' OR status LIKE '%error%' OR error<>''
               THEN 'ERROR' ELSE 'INFO' END,
               'PT·' || COALESCE((SELECT name FROM pt_sites WHERE id=pt_downloads.site_id),'站点'),
               TRIM(COALESCE(NULLIF(title,''),'PT下载') || ' ' || status ||
                    CASE WHEN error<>'' THEN '：' || error ELSE '' END)
        FROM pt_downloads"""),
    ("rapid", """
        SELECT created_at AS ts, 'rapid' AS category,
               CASE WHEN status LIKE '%fail%' OR status LIKE '%error%' OR COALESCE(error,'')<>''
               THEN 'ERROR' WHEN status LIKE '%skip%' THEN 'WARNING' ELSE 'INFO' END,
               '秒传',
               TRIM(COALESCE(NULLIF(file_name,''),NULLIF(rel_path,''),'秒传') || ' ' ||
                    COALESCE(status,'') ||
                    CASE WHEN COALESCE(error,'')<>'' THEN '：' || error ELSE '' END)
        FROM rapid_history"""),
    ("rapid", """
        SELECT COALESCE(NULLIF(finished_at,''),started_at) AS ts, 'rapid' AS category,
               CASE WHEN status LIKE '%fail%' OR status LIKE '%error%' OR COALESCE(error,'')<>''
               THEN 'ERROR' ELSE 'INFO' END,
               'STRM同步',
               TRIM('同步 ' || COALESCE(status,'') ||
                    CASE WHEN COALESCE(error,'')<>'' THEN '：' || error ELSE '' END)
        FROM sync_runs"""),
    ("subtitle", """
        SELECT created AS ts, 'subtitle' AS category,
               CASE WHEN status LIKE '%fail%' OR status LIKE '%error%' OR error<>''
               THEN 'ERROR' ELSE 'INFO' END,
               '字幕·' || COALESCE(NULLIF(provider,''),'—'),
               TRIM(COALESCE(NULLIF(title,''),'字幕') || ' ' || status ||
                    CASE WHEN error<>'' THEN '：' || error ELSE '' END)
        FROM mp_subtitle_records"""),
    ("play", """
        SELECT created AS ts, 'play' AS category,
               CASE WHEN result IN ('failed','error') OR COALESCE(error,'')<>'' THEN 'ERROR'
               ELSE 'INFO' END,
               '播放·' || COALESCE(NULLIF(drive,''),'—'),
               TRIM(COALESCE(NULLIF(item_name,''),NULLIF(cloud_path,''),'播放') || ' ' ||
                    COALESCE(result,'') ||
                    CASE WHEN COALESCE(error,'')<>'' THEN '：' || error ELSE '' END)
        FROM play_records"""),
    ("system", """
        SELECT created AS ts, 'system' AS category, 'WARNING' AS level, '慢请求' AS source,
               TRIM(COALESCE(method,'') || ' ' || COALESCE(path,'') || ' ' ||
                    CAST(CAST(COALESCE(duration_ms,0) AS INTEGER) AS TEXT) || 'ms ' ||
                    CAST(COALESCE(status_code,'') AS TEXT))
        FROM slow_requests"""),
]


def _union_sql(category: str, include_slow: bool = False) -> str:
    # 慢请求（system 段）默认排除，避免刷屏淹没业务日志；
    # 选系统分类或显式 include_slow 时才纳入。
    show_slow = include_slow or category == "system"
    parts = [sql for cat, sql in _SEGMENTS
             if (not category or cat == category)
             and (show_slow or cat != "system")]
    return " UNION ALL ".join(parts)


def query_global_logs(db: Any, category: str = "", level: str = "",
                      q: str = "", page: int = 1,
                      page_size: int = PAGE_SIZE,
                      include_slow: bool = False) -> tuple[list[dict], int]:
    """返回 (本页行, 总数)。表不存在等异常按空处理，不拖垮页面。"""
    where, params = [], []
    if level:
        where.append("level=?")
        params.append(level.upper())
    if q:
        where.append("(message LIKE ? OR source LIKE ?)")
        params += [f"%{q}%", f"%{q}%"]
    cond = (" WHERE " + " AND ".join(where)) if where else ""
    base = f"SELECT * FROM ({_union_sql(category, include_slow)}){cond}"
    try:
        row = db.query_one(f"SELECT COUNT(*) AS c FROM ({base})", params)
        total = int(row["c"]) if row else 0
        # 各表时间格式不一（带时区 ISO / 本地串），datetime() 归一化后
        # 再倒序，避免文本排序把新日志压下去。
        rows = db.query_all(
            base + " ORDER BY datetime(ts) DESC, ts DESC LIMIT ? OFFSET ?",
            [*params, int(page_size), max(0, (page - 1) * page_size)])
    except Exception:
        logger.exception("全局日志查询失败")
        return [], 0
    keys = ("ts", "category", "level", "source", "message")
    return [dict(zip(keys, r.values())) for r in rows], total


def count_app_logs(db: Any) -> int:
    try:
        from .tesee.models import count_logs

        return count_logs(db)
    except Exception:
        return 0


def count_slow_requests(db: Any) -> int:
    try:
        row = db.query_one("SELECT COUNT(*) AS c FROM slow_requests")
        return int(row["c"]) if row else 0
    except Exception:
        return 0


@router.get("/logs")
async def global_logs_page(request: Request):
    category = request.query_params.get("category") or ""
    if category not in {c for c, _ in CATEGORIES}:
        category = ""
    level = (request.query_params.get("level") or "").upper()
    if level not in ("INFO", "WARNING", "ERROR", "DEBUG"):
        level = ""
    q = (request.query_params.get("q") or "").strip()[:100]
    slow = (request.query_params.get("slow") or "") in ("1", "true", "on")
    try:
        page = max(1, int(request.query_params.get("page") or 1))
    except ValueError:
        page = 1
    db = request.app.state.db
    rows, total = query_global_logs(db, category, level, q, page,
                                    include_slow=slow)
    total_pages = max(1, (total + PAGE_SIZE - 1) // PAGE_SIZE)
    if page > total_pages and total:
        page = total_pages
        rows, total = query_global_logs(db, category, level, q, page,
                                        include_slow=slow)
    badges = {"ERROR": "err", "WARNING": "warn", "INFO": "muted", "DEBUG": "muted"}
    level_labels = {"ERROR": "错误", "WARNING": "警告", "INFO": "信息",
                    "DEBUG": "调试", "CRITICAL": "严重"}
    labels = dict(CATEGORIES)
    for r in rows:
        r["badge"] = badges.get(str(r.get("level") or "").upper(), "muted")
        r["level_label"] = level_labels.get(
            str(r.get("level") or "").upper(), str(r.get("level") or ""))
        r["category_label"] = labels.get(r.get("category"), r.get("category"))
    lo = max(1, page - 2)
    hi = min(total_pages, lo + 4)
    query = "&".join(f"{k}={v}" for k, v in
                     (("category", category), ("level", level), ("q", q),
                      ("slow", "1" if slow else "")) if v)
    return _render(request, "global_logs.html", logs=rows, total=total,
                   category=category, level=level, q=q, categories=CATEGORIES,
                   slow=slow, slow_total=count_slow_requests(db),
                   app_total=count_app_logs(db), page=page,
                   total_pages=total_pages, has_prev=page > 1,
                   has_next=page < total_pages,
                   page_numbers=list(range(lo, hi + 1)), pager_query=query)


@router.post("/logs/clear")
async def global_logs_clear(request: Request):
    """一键清理：只清应用日志 tesee_app_logs，业务记录（归档/签到/播放等）不清。"""
    db = request.app.state.db
    try:
        from .tesee.models import clear_logs

        deleted = clear_logs(db)
    except Exception:
        logger.exception("清理应用日志失败")
        deleted = 0
    return redirect_to("/logs", msg=f"已清理 {deleted} 条应用日志")


@router.get("/tesee/logs")
async def old_tesee_logs_redirect(request: Request):
    """旧追更日志入口重定向到全局日志（保留筛选参数）。"""
    qs = request.url.query
    return RedirectResponse("/logs" + (f"?{qs}" if qs else ""), status_code=303)


@router.post("/tesee/logs/clear")
async def old_tesee_logs_clear(request: Request):
    return await global_logs_clear(request)
