"""B 组 Emby/索引回归：大列表 Limit 封顶 + ms_items 冗余索引退役。

封顶口径：显式 Limit 尊重但不超过硬上限（Items/Persons 等 1000、
Episodes 2000），TotalRecordCount 报真实总数供客户端分页；
Limit<=0 的旧「全部」语义截到硬上限，其余端点回落默认（负数不得
直达 SQLite LIMIT -1 不限量）。
"""

from __future__ import annotations

import pytest
from fastapi.testclient import TestClient

from app.mediaserver.emby_api import (
    _MAX_EPISODES_LIMIT,
    _MAX_LIMIT,
    _capped_limit,
    make_emby_app,
)
from tests.test_mediaserver_helpers import (  # noqa: F401
    fake_image_downloader,
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
)

DROPPED_INDEXES = {
    "idx_ms_items_parent", "idx_ms_items_library_type",
    "idx_ms_items_type", "idx_ms_items_sort", "idx_ms_items_type_added",
}
KEPT_INDEXES = {
    "idx_ms_items_lib_path", "idx_ms_items_tmdb", "idx_ms_items_added",
    "idx_ms_items_emby", "idx_ms_items_lib_parent_sort",
    "idx_ms_items_type_added_id", "idx_ms_items_lib_type_sort",
    "idx_ms_items_parent_type_ep", "idx_ms_items_people_fetch",
    "idx_ms_items_collection", "idx_ms_items_backfill",
}


def test_capped_limit_semantics():
    assert _capped_limit({}, 100) == 100
    assert _capped_limit({"limit": "50"}, 100) == 50
    assert _capped_limit({"limit": "99999"}, 100) == _MAX_LIMIT
    assert _capped_limit({"limit": "abc"}, 100) == 100
    # 旧「全部」语义端点：0/负数截到硬上限，不再 10000/不限量
    assert _capped_limit(
        {"limit": "0"}, 100, zero_means_all=True) == _MAX_LIMIT
    assert _capped_limit(
        {"limit": "-1"}, 100, zero_means_all=True) == _MAX_LIMIT
    # 其余端点：0/负数回落默认
    assert _capped_limit({"limit": "0"}, 12) == 12
    assert _capped_limit({"limit": "-1"}, 12) == 12
    assert _capped_limit(
        {}, _MAX_EPISODES_LIMIT, hard=_MAX_EPISODES_LIMIT,
        zero_means_all=True) == _MAX_EPISODES_LIMIT


@pytest.fixture()
def big_library(ms_runtime):
    db = ms_runtime.db
    total = _MAX_LIMIT + 5
    db.executemany(
        "INSERT INTO ms_items (library_id, parent_id, type, name, "
        "sort_name, path) VALUES (NULL, NULL, 'movie', ?, ?, ?)",
        [(f"电影{i:04d}", f"电影{i:04d}", f"/m/{i}.mkv")
         for i in range(total)])
    admin = db.ms_create_user(
        {"name": "davide", "password": "secret123", "is_admin": 1})
    token = db.ms_create_token(admin)
    with TestClient(make_emby_app(ms_runtime)) as client:
        yield client, admin, {"X-Emby-Token": token}, total


def test_items_limit_capped_and_paging_intact(big_library):
    client, admin, headers, total = big_library
    base = f"/Users/{admin}/Items?Recursive=true&IncludeItemTypes=Movie"
    capped = client.get(f"{base}&Limit=99999", headers=headers).json()
    assert len(capped["Items"]) == _MAX_LIMIT
    assert capped["TotalRecordCount"] == total
    rest = client.get(
        f"{base}&Limit=99999&StartIndex={_MAX_LIMIT}",
        headers=headers).json()
    assert len(rest["Items"]) == total - _MAX_LIMIT
    assert rest["StartIndex"] == _MAX_LIMIT
    # 无 Limit 默认 100；Limit=0/-1 旧「全部」截到硬上限
    assert len(client.get(base, headers=headers).json()["Items"]) == 100
    for raw in ("0", "-1"):
        body = client.get(f"{base}&Limit={raw}", headers=headers).json()
        assert len(body["Items"]) == _MAX_LIMIT
    # 显式小 Limit 尊重
    small = client.get(f"{base}&Limit=2", headers=headers).json()
    assert len(small["Items"]) == 2
    # Latest 负数回落默认 16，不不限量
    latest = client.get(
        f"/Users/{admin}/Items/Latest?Limit=-1", headers=headers).json()
    assert len(latest) == 16


def _index_names(db):
    return {str(r["name"]) for r in db.query_all(
        "SELECT name FROM sqlite_master WHERE type='index' "
        "AND tbl_name='ms_items'")}


def test_redundant_indexes_retired_and_migration_drops_old(ms_db):
    names = _index_names(ms_db)
    assert not (names & DROPPED_INDEXES)
    assert KEPT_INDEXES <= names
    # 模拟旧库：手工建回冗余索引后重跑 init，迁移应逐个 DROP
    ms_db.execute(
        "CREATE INDEX idx_ms_items_parent ON ms_items(parent_id)")
    ms_db.execute(
        "CREATE INDEX idx_ms_items_type ON ms_items(type)")
    ms_db.init()
    names = _index_names(ms_db)
    assert not (names & DROPPED_INDEXES)
    assert KEPT_INDEXES <= names
