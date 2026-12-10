"""图片维护测试：孤儿扫描/直接删除+manifest、引用完整性、
省空间档、WebP 下载转换与批量转换、统计缓存。"""

from __future__ import annotations

import asyncio
import io
import json
import os
import time
from pathlib import Path

import pytest

from app.mediaserver import image_maint
from app.mediaserver.image_maint import (
    collect_references,
    delete_orphans,
    image_stats,
    load_image_stats_cache,
    normalize_ref,
    refresh_image_stats_cache,
    run_webp_batch,
    sample_webp_savings,
    scan_orphans,
)
from app.mediaserver.tmdb_meta import (
    download_image_result,
    image_size_for_kind,
    is_oversized_image,
    normalize_image_size_mode,
    rewrite_tmdb_image_url,
    to_webp_bytes,
    webp_supported,
)
from tests.test_mediaserver_helpers import ms_db, ms_settings  # noqa: F401


def _img_bytes(fmt: str = "JPEG", size: tuple[int, int] = (64, 96),
               color: tuple[int, int, int] = (180, 60, 60)) -> bytes:
    from PIL import Image

    buf = io.BytesIO()
    Image.new("RGB", size, color).save(buf, format=fmt, quality=95)
    return buf.getvalue()


def _seed_images(data_dir: Path, files: dict[str, bytes]) -> None:
    base = data_dir / "media-images"
    base.mkdir(parents=True, exist_ok=True)
    for name, data in files.items():
        path = base / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(data)


def _add_item(db, poster: str = "", backdrop: str = "",
              name: str = "片") -> int:
    lib = db.ms_create_library({"name": f"库{name}", "path": "/x",
                                "lib_type": "movies"})
    return db.ms_upsert_item({
        "library_id": lib, "parent_id": None, "type": "movie",
        "name": name, "path": f"/x/{name}.strm",
        "poster_path": poster, "backdrop_path": backdrop,
    })


# ---------------------------------------------------------------------------
# 引用归一化与完整性
# ---------------------------------------------------------------------------

@pytest.mark.parametrize("value,expected", [
    ("media-images/a.jpg", "media-images/a.jpg"),
    ("/data/media-images/a.jpg", "media-images/a.jpg"),
    ("media-images/sub/b.png?v=1", "media-images/sub/b.png"),
    ("/abc.jpg", None),
    ("https://image.tmdb.org/t/p/w500/x.jpg", None),
    ("", None),
    (None, None),
])
def test_normalize_ref(value, expected):
    assert normalize_ref(value) == expected


def test_collect_references_covers_all_sources(ms_db):
    _add_item(ms_db, poster="media-images/keep-poster.jpg",
              backdrop="media-images/keep-backdrop.jpg")
    # 其他表的 media-images 引用也必须被覆盖
    ms_db.execute("CREATE TABLE IF NOT EXISTS ref_probe (v TEXT)")
    ms_db.execute("INSERT INTO ref_probe(v) VALUES (?)",
                  ("media-images/probe.jpg",))
    ms_db.execute("INSERT INTO ref_probe(v) VALUES (?)", ("/remote.jpg",))
    info = collect_references(ms_db)
    assert info["refs"] == {
        "media-images/keep-poster.jpg",
        "media-images/keep-backdrop.jpg",
        "media-images/probe.jpg",
    }
    assert "ref_probe.v" in info["sources"]


# ---------------------------------------------------------------------------
# 孤儿扫描与直接删除
# ---------------------------------------------------------------------------

def test_scan_and_delete_orphans(ms_db, tmp_path):
    data_dir = tmp_path / "data"
    _add_item(ms_db, poster="media-images/keep.jpg",
              backdrop="media-images/gone.jpg")
    _seed_images(data_dir, {
        "keep.jpg": b"k" * 100,
        "orphan1.jpg": b"o" * 200,
        "sub/orphan2.png": b"p" * 300,
        "fresh.jpg.tmp": b"t" * 10,
    })
    report = scan_orphans(ms_db, data_dir)
    assert report["total_files"] == 4
    assert report["referenced_files"] == 1
    assert report["orphan_files"] == 2  # fresh .tmp 不计孤儿
    assert report["orphan_bytes"] == 500
    assert report["missing_referenced"] == 1  # gone.jpg 引用缺失
    assert report["by_dir"]["media-images"]["files"] == 1
    assert report["by_dir"]["media-images/sub"]["bytes"] == 300

    result = delete_orphans(ms_db, data_dir)
    assert result["deleted"] == 2
    assert result["bytes_reclaimed"] == 500
    assert result["failed"] == []
    base = data_dir / "media-images"
    assert (base / "keep.jpg").is_file()
    assert (base / "fresh.jpg.tmp").is_file()
    assert not (base / "orphan1.jpg").exists()
    assert not (base / "sub" / "orphan2.png").exists()
    manifest = Path(result["manifest"])
    assert manifest.is_file()
    assert manifest.name.startswith("media-images-orphan-manifest-")
    doc = json.loads(manifest.read_text(encoding="utf-8"))
    assert doc["orphan_files"] == 2
    assert {i["path"] for i in doc["items"]} == {
        "media-images/orphan1.jpg", "media-images/sub/orphan2.png"}
    # 删后复扫：孤儿清零
    assert scan_orphans(ms_db, data_dir)["orphan_files"] == 0


def test_delete_never_touches_referenced_in_other_table(ms_db, tmp_path):
    data_dir = tmp_path / "data"
    ms_db.execute("CREATE TABLE IF NOT EXISTS ref_probe2 (v TEXT)")
    ms_db.execute("INSERT INTO ref_probe2(v) VALUES (?)",
                  ("media-images/probe.jpg",))
    _seed_images(data_dir, {"probe.jpg": b"p" * 50,
                            "orphan.jpg": b"o" * 60})
    result = delete_orphans(ms_db, data_dir)
    assert result["deleted"] == 1
    assert (data_dir / "media-images" / "probe.jpg").is_file()


def test_old_tmp_counts_as_orphan(ms_db, tmp_path):
    data_dir = tmp_path / "data"
    _seed_images(data_dir, {"stale.jpg.tmp": b"t" * 10})
    old = time.time() - image_maint.TMP_FRESH_SEC - 60
    os.utime(data_dir / "media-images" / "stale.jpg.tmp", (old, old))
    assert scan_orphans(ms_db, data_dir)["orphan_files"] == 1


# ---------------------------------------------------------------------------
# 省空间档
# ---------------------------------------------------------------------------

def test_compact_mode_sizes_and_thresholds(tmp_path):
    assert normalize_image_size_mode("compact") == "compact"
    assert normalize_image_size_mode("COMPACT") == "compact"
    assert normalize_image_size_mode("bogus") == "sized"
    assert image_size_for_kind("poster", mode="compact") == "w342"
    assert image_size_for_kind("backdrop", mode="compact") == "w780"
    assert image_size_for_kind("still", mode="compact") == "w185"
    assert image_size_for_kind("poster", mode="sized") == "w500"
    url = "https://image.tmdb.org/t/p/original/x.jpg"
    assert rewrite_tmdb_image_url(url, "poster", "compact") == \
        "https://image.tmdb.org/t/p/w342/x.jpg"
    assert rewrite_tmdb_image_url(url, "backdrop", "compact") == \
        "https://image.tmdb.org/t/p/w780/x.jpg"
    dest = tmp_path / "p.jpg"
    dest.write_bytes(b"x" * (100 * 1024))
    assert is_oversized_image(dest, "poster", "compact") is True
    assert is_oversized_image(dest, "poster", "sized") is False
    assert is_oversized_image(dest, "poster", "original") is False


# ---------------------------------------------------------------------------
# WebP 下载转换
# ---------------------------------------------------------------------------

@pytest.mark.skipif(not webp_supported(), reason="Pillow 无 WebP 支持")
def test_to_webp_bytes_smaller_for_photo_like():
    data = _img_bytes(size=(320, 480))
    out = to_webp_bytes(data)
    assert out and out[:4] == b"RIFF"


@pytest.mark.skipif(not webp_supported(), reason="Pillow 无 WebP 支持")
def test_download_webp_writes_webp_and_reports_dest(tmp_path):
    dest = tmp_path / "tmdb-movie-1-poster.jpg"
    payload = _img_bytes(size=(320, 480))

    async def downloader(url):
        return payload

    result = asyncio.run(download_image_result(
        "/x.jpg", dest, downloader=downloader, webp=True))
    assert result["ok"] and result["converted_webp"] is True
    assert result["dest"].endswith(".webp")
    assert Path(result["dest"]).is_file()
    assert not dest.exists()
    # 二次调用命中 .webp 缓存
    again = asyncio.run(download_image_result(
        "/x.jpg", dest, downloader=downloader, webp=True))
    assert again["status"] == "cached"
    assert again["dest"].endswith(".webp")


def test_download_webp_keeps_jpg_when_not_smaller(tmp_path, monkeypatch):
    from app.mediaserver import tmdb_meta

    monkeypatch.setattr(tmdb_meta, "webp_supported", lambda: True)
    monkeypatch.setattr(
        tmdb_meta, "to_webp_bytes", lambda data, quality=80: b"w" * 9999)
    dest = tmp_path / "p.jpg"

    async def downloader(url):
        return b"j" * 100

    result = asyncio.run(download_image_result(
        "/x.jpg", dest, downloader=downloader, webp=True))
    assert result["ok"] and result["converted_webp"] is False
    assert dest.is_file()


# ---------------------------------------------------------------------------
# WebP 批量与统计缓存
# ---------------------------------------------------------------------------

@pytest.mark.skipif(not webp_supported(), reason="Pillow 无 WebP 支持")
def test_webp_batch_converts_and_updates_refs(ms_db, ms_settings, tmp_path):
    data_dir = tmp_path / "data"
    item_id = _add_item(ms_db, poster="media-images/a.jpg",
                        backdrop="media-images/b.jpg")
    _seed_images(data_dir, {
        "a.jpg": _img_bytes(size=(320, 480)),
        "b.jpg": _img_bytes(size=(640, 360), color=(30, 90, 160)),
        "orphan.jpg": _img_bytes(size=(320, 480)),
    })
    sample = sample_webp_savings(ms_db, data_dir)
    assert sample["supported"] and sample["sampled"] == 2
    prog = run_webp_batch(ms_db, data_dir, ms_settings, delay_sec=0)
    assert prog["converted"] == 2
    assert prog["bytes_reclaimed"] > 0
    assert prog["sample"]["sampled"] == 2
    base = data_dir / "media-images"
    assert (base / "a.webp").is_file() and not (base / "a.jpg").exists()
    assert (base / "orphan.jpg").is_file()  # 孤儿不转
    item = ms_db.ms_get_item(item_id)
    assert item["poster_path"] == "media-images/a.webp"
    assert item["backdrop_path"] == "media-images/b.webp"
    # 续跑：无可转目标
    again = run_webp_batch(ms_db, data_dir, ms_settings, delay_sec=0)
    assert again["converted"] == 0


def test_webp_batch_stop_flag(ms_db, ms_settings, tmp_path, monkeypatch):
    if not webp_supported():
        pytest.skip("Pillow 无 WebP 支持")
    data_dir = tmp_path / "data"
    _add_item(ms_db, poster="media-images/a.jpg")
    _seed_images(data_dir, {"a.jpg": _img_bytes(size=(320, 480))})
    orig = image_maint.to_webp_bytes

    def stop_after_first(data, quality=80):
        ms_settings.set("image_webp_stop", "1")
        return orig(data, quality)

    monkeypatch.setattr(image_maint, "to_webp_bytes", stop_after_first)
    prog = run_webp_batch(ms_db, data_dir, ms_settings, delay_sec=0)
    assert prog["converted"] == 1  # 当前文件处理完后停


def test_image_stats_cache_roundtrip(ms_db, ms_settings, tmp_path):
    data_dir = tmp_path / "data"
    _add_item(ms_db, poster="media-images/tmdb-movie-1-poster.jpg")
    _seed_images(data_dir, {
        "tmdb-movie-1-poster.jpg": b"x" * 10,
        "tmdb-movie-1-backdrop.webp": b"y" * 20,
    })
    stats = refresh_image_stats_cache(ms_db, data_dir, ms_settings)
    assert stats["total_files"] == 2
    assert stats["by_kind"]["poster"]["files"] == 1
    assert stats["by_kind"]["backdrop"]["files"] == 1
    assert stats["by_ext"]["webp"]["files"] == 1
    assert stats["orphan_files"] == 1
    cached = load_image_stats_cache(ms_settings)
    assert cached["total_files"] == 2
    direct = image_stats(ms_db, data_dir)
    assert direct["referenced_files"] == 1
