"""转存/解锁记录删除（软删）：列表隐藏、台账保留防重复扣分/转存。"""

import pytest

from app.db import Database
from app.tesee import models


@pytest.fixture()
def db(tmp_path):
    database = Database(tmp_path / "test.db")
    database.init()
    return database


def test_hide_unlock_keeps_dedup_ledger(db):
    uid = models.add_unlock_log(db, source="hdhaven_direct", slug="abc",
                                title="片", status="ok")
    assert models.hide_unlock_log(db, uid) == 1
    assert models.hide_unlock_log(db, uid) == 0  # 幂等
    assert models.list_unlock_logs(db) == []
    assert db.count_tesee_unlock_logs() == 0
    # 台账保留：防重复解锁扣分仍命中
    found = models.find_ok_unlock(db, None, slug="abc", source="hdhaven_direct")
    assert found is not None and found.id == uid


def test_clear_unlock_logs(db):
    for i in range(3):
        models.add_unlock_log(db, slug=f"s{i}", status="ok")
    assert models.clear_unlock_logs(db) == 3
    assert models.clear_unlock_logs(db) == 0
    assert models.list_unlock_logs(db) == []


def test_hide_transfer_cancels_retry_and_hides(db):
    tid = models.add_transfer(db, pan="guangya", share_url="https://x/1",
                              status="failed", retry_count=1,
                              next_retry_at="2999-01-01T00:00:00")
    assert len(models.list_retry_queue(db, 3)) == 1
    assert models.hide_transfer(db, tid) == 1
    assert models.list_transfers(db) == []
    assert models.list_retry_queue(db, 3) == []
    assert models.list_due_retries(db, "2999-01-02T00:00:00", 3) == []
    assert models.count_visible_transfers(db) == 0
    # 台账行保留（转存去重凭 share_url 查表）
    row = db.query_one("SELECT hidden FROM tesee_transfers WHERE id=?", (tid,))
    assert row["hidden"] == 1


def test_clear_transfers_and_stats(db):
    models.add_transfer(db, pan="115", share_url="https://x/1", status="ok")
    models.add_transfer(db, pan="115", share_url="https://x/2", status="failed")
    models.add_unlock_log(db, slug="s", status="ok")
    assert models.clear_transfers(db) == 2
    stats = models.dashboard_stats(db)
    assert stats["transfers_total"] == 0
    assert stats["unlocks_total"] == 1
    assert stats["recent_transfers"] == []
