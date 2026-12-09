from pathlib import Path

from app.archiver import (
    VIDEO_EXTS,
    archive_file,
    build_target_relpath,
    category_for,
    default_category_rules,
    plan_rename_archived_file,
    rename_archived_file,
)
from app.parser import parse_filename
from app.recognize import Recognition
from app.tmdb import TMDBMatch

TV_MATCH = TMDBMatch(
    id=123456, title="示例动画", original_title="Example Animation",
    year=2023, media_type="tv", genre_ids=[16], origin_country=["CN"],
)
MOVIE_MATCH = TMDBMatch(
    id=630586, title="致命弯道：重启版", original_title="Wrong Turn",
    year=2021, media_type="movie", genre_ids=[27],
)


def _task(tmp_path, **overrides):
    task = {
        "id": 1,
        "name": "t",
        "watch_dir": str(tmp_path / "watch"),
        "target_root": str(tmp_path / "media"),
        "strm_root": str(tmp_path / "strm"),
        "category_rules": None,
        "enabled": 1,
        "use_ai": 1,
        "dry_run": 0,
        "delete_empty_dir": 1,
    }
    task.update(overrides)
    Path(task["watch_dir"]).mkdir(parents=True, exist_ok=True)
    return task


def _rec(match, season=1, episode=107):
    return Recognition(
        parsed=parse_filename("示例动画 第107集.mkv"),
        match=match,
        confidence=1.0 if match else 0.0,
        season=season,
        episode=episode,
        note="" if match else "未匹配",
    )


def _source(tmp_path, name="示例动画 第107集.mkv", subdir=""):
    folder = Path(tmp_path / "watch" / subdir)
    folder.mkdir(parents=True, exist_ok=True)
    src = folder / name
    src.write_bytes(b"fake-video")
    return src


def test_video_exts():
    assert ".mkv" in VIDEO_EXTS and ".mp4" in VIDEO_EXTS and ".rmvb" in VIDEO_EXTS


def test_build_relpath_tv():
    rel = build_target_relpath(TV_MATCH, 1, 107, ".mkv", "动漫")
    assert rel == "动漫/示例动画 (2023) {tmdb-123456}/Season 1/示例动画.S01E107.mkv"


def test_build_relpath_movie():
    rel = build_target_relpath(MOVIE_MATCH, None, None, ".mkv", "电影")
    # 标题中的全角冒号保留，半角非法字符才清洗；此处标题无半角非法字符
    assert rel == "电影/致命弯道：重启版 (2021) {tmdb-630586}/致命弯道：重启版(2021).mkv"


def test_build_relpath_cleans_illegal_chars():
    match = TMDBMatch(id=1, title='A/B:C*D?E"F<G>H|I\\J', year=2020, media_type="movie")
    rel = build_target_relpath(match, None, None, ".mp4", "电影")
    for ch in '/\\:*?"<>|':
        assert ch not in rel.split("/")[-1]
    assert "A B C D E F G H I J" in rel


def test_category_for_rules():
    rules = default_category_rules()
    assert category_for(TV_MATCH, rules) == "动漫"  # genre 16 优先
    plain_tv = TMDBMatch(id=2, title="某剧", year=2024, media_type="tv", genre_ids=[18])
    assert category_for(plain_tv, rules) == "电视剧"
    assert category_for(MOVIE_MATCH, rules) == "电影"


def test_archive_success_and_strm(tmp_path):
    task = _task(tmp_path)
    src = _source(tmp_path, subdir="incoming")
    result = archive_file(task, src, _rec(TV_MATCH), None)
    assert result["status"] == "success"
    assert not src.exists()
    target = Path(result["target_path"])
    assert target.exists()
    assert target.read_bytes() == b"fake-video"
    assert str(target).endswith("动漫/示例动画 (2023) {tmdb-123456}/Season 1/示例动画.S01E107.mkv")
    strm = Path(result["strm_path"])
    assert strm.exists()
    assert strm.read_text(encoding="utf-8") == str(target)
    assert strm.suffix == ".strm"
    # 源空目录被删，watch_dir 本身保留
    assert not (tmp_path / "watch" / "incoming").exists()
    assert (tmp_path / "watch").exists()


def test_archive_movie(tmp_path):
    task = _task(tmp_path)
    src = _source(tmp_path, name="Wrong.Turn.2021.mkv")
    result = archive_file(task, src, _rec(MOVIE_MATCH, season=None, episode=None), None)
    assert result["status"] == "success"
    assert "电影/致命弯道：重启版 (2021) {tmdb-630586}/" in result["target_path"]
    assert Path(result["target_path"]).exists()


def test_archive_conflict_skipped(tmp_path):
    task = _task(tmp_path)
    src = _source(tmp_path)
    existing = (
        tmp_path / "media" / "动漫" / "示例动画 (2023) {tmdb-123456}"
        / "Season 1" / "示例动画.S01E107.mkv"
    )
    existing.parent.mkdir(parents=True)
    existing.write_bytes(b"original")
    result = archive_file(task, src, _rec(TV_MATCH), None)
    assert result["status"] == "skipped_conflict"
    assert src.exists()  # 源文件不动
    assert existing.read_bytes() == b"original"  # 不覆盖


def test_archive_dry_run_no_touch(tmp_path):
    task = _task(tmp_path, dry_run=1)
    src = _source(tmp_path)
    result = archive_file(task, src, _rec(TV_MATCH), None)
    assert result["status"] == "dry_run"
    assert result["target_path"].endswith("示例动画.S01E107.mkv")
    assert src.exists()
    assert not Path(result["target_path"]).exists()
    assert not Path(result["strm_path"]).exists()


def test_archive_unmatched_no_touch(tmp_path):
    task = _task(tmp_path)
    src = _source(tmp_path)
    result = archive_file(task, src, _rec(None), None)
    assert result["status"] == "unmatched"
    assert src.exists()
    assert result["target_path"] == ""


def test_archive_target_escape_blocked(tmp_path):
    # 分类规则给出越界 subdir -> resolve 后不在 target_root 内 -> failed
    task = _task(
        tmp_path,
        category_rules=[{"media_type": "tv", "subdir": "../../evil"}],
    )
    src = _source(tmp_path)
    result = archive_file(task, src, _rec(TV_MATCH), None)
    assert result["status"] == "failed"
    assert "越界" in result["error"]
    assert src.exists()
    assert not (tmp_path / "evil").exists()


def test_archive_no_strm_root(tmp_path):
    task = _task(tmp_path, strm_root="")
    src = _source(tmp_path)
    result = archive_file(task, src, _rec(TV_MATCH), None)
    assert result["status"] == "success"
    assert result["strm_path"] == ""


def _archived_history(result):
    return {
        "status": "success",
        "target_path": result["target_path"],
        "strm_path": result["strm_path"],
    }


def test_rename_archived_file_moves_media_and_strm(tmp_path):
    task = _task(tmp_path)
    src = _source(tmp_path, subdir="incoming")
    archived = archive_file(task, src, _rec(TV_MATCH), None)
    assert archived["status"] == "success"
    old_target = Path(archived["target_path"])
    old_strm = Path(archived["strm_path"])

    corrected = TMDBMatch(
        id=999001, title="示例动画修正", original_title="Example Animation",
        year=2023, media_type="tv", genre_ids=[16], origin_country=["CN"],
    )
    plan = plan_rename_archived_file(task, _archived_history(archived), corrected, 1, 108)
    assert plan["status"] == "ready"
    assert plan["target_path"].endswith("动漫/示例动画修正 (2023) {tmdb-999001}/Season 1/示例动画修正.S01E108.mkv")

    result = rename_archived_file(task, _archived_history(archived), corrected, 1, 108)
    assert result["status"] == "success"
    assert not old_target.exists()
    assert not old_strm.exists()
    new_target = Path(result["target_path"])
    new_strm = Path(result["strm_path"])
    assert new_target.read_bytes() == b"fake-video"
    assert new_strm.read_text(encoding="utf-8") == str(new_target)


def test_rename_archived_file_conflict_and_unchanged(tmp_path):
    task = _task(tmp_path)
    src = _source(tmp_path)
    archived = archive_file(task, src, _rec(TV_MATCH), None)
    history = _archived_history(archived)

    unchanged = plan_rename_archived_file(task, history, TV_MATCH, 1, 107)
    assert unchanged["status"] == "unchanged"

    corrected = TMDBMatch(
        id=999001, title="示例动画修正", year=2023,
        media_type="tv", genre_ids=[16], origin_country=["CN"],
    )
    conflict = (
        tmp_path / "media" / "动漫" / "示例动画修正 (2023) {tmdb-999001}"
        / "Season 1" / "示例动画修正.S01E108.mkv"
    )
    conflict.parent.mkdir(parents=True)
    conflict.write_bytes(b"existing")
    result = rename_archived_file(task, history, corrected, 1, 108)
    assert result["status"] == "skipped_conflict"
    assert Path(archived["target_path"]).exists()
    assert conflict.read_bytes() == b"existing"


def test_rename_archived_file_rewrites_stale_strm(tmp_path):
    task = _task(tmp_path)
    src = _source(tmp_path)
    archived = archive_file(task, src, _rec(TV_MATCH), None)
    strm = Path(archived["strm_path"])
    strm.write_text("/stale/path.mkv", encoding="utf-8")

    result = rename_archived_file(task, _archived_history(archived), TV_MATCH, 1, 107)
    assert result["status"] == "success"
    assert strm.read_text(encoding="utf-8") == archived["target_path"]


def test_archive_keep_nonempty_source_dir(tmp_path):
    task = _task(tmp_path)
    src = _source(tmp_path, subdir="incoming")
    keep = tmp_path / "watch" / "incoming" / "keep.txt"
    keep.write_text("x", encoding="utf-8")
    result = archive_file(task, src, _rec(TV_MATCH), None)
    assert result["status"] == "success"
    assert (tmp_path / "watch" / "incoming").exists()  # 非空不删


def test_category_origin_rules():
    from app.archiver import category_for
    from app.tmdb import TMDBMatch
    rules = [
        {"media_type": "tv", "genre_id": 99, "subdir": "纪录片"},
        {"media_type": "tv", "genre_id": 16, "origin": ["CN"], "subdir": "电视剧/国漫"},
        {"media_type": "tv", "origin": ["CN"], "subdir": "电视剧/国产剧"},
        {"media_type": "tv", "subdir": "电视剧/欧美剧"},
        {"media_type": "movie", "genre_id": 99, "subdir": "纪录片"},
        {"media_type": "movie", "subdir": "电影"},
    ]
    cn_anime = TMDBMatch(id=1, media_type="tv", title="x", genre_ids=[16], origin_country=["CN"])
    cn_drama = TMDBMatch(id=2, media_type="tv", title="x", genre_ids=[18], origin_country=["CN"])
    us_drama = TMDBMatch(id=3, media_type="tv", title="x", genre_ids=[18], origin_country=["US"])
    jp_anime = TMDBMatch(id=4, media_type="tv", title="x", genre_ids=[16], origin_country=["JP"])
    doc = TMDBMatch(id=5, media_type="tv", title="x", genre_ids=[99], origin_country=["CN"])
    movie = TMDBMatch(id=6, media_type="movie", title="x", genre_ids=[28], origin_country=["US"])
    assert category_for(cn_anime, rules) == "电视剧/国漫"
    assert category_for(cn_drama, rules) == "电视剧/国产剧"
    assert category_for(us_drama, rules) == "电视剧/欧美剧"
    assert category_for(jp_anime, rules) == "电视剧/欧美剧"
    assert category_for(doc, rules) == "纪录片"
    assert category_for(movie, rules) == "电影"
