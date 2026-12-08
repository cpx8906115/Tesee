"""集数解析测试。"""

from app.tesee.engine.episodes import (
    cn_to_int,
    episode_coverage,
    extract_episodes,
    format_episode_range,
    is_newer_episode,
    merge_episode_texts,
    missing_episodes,
    parse_episode_range,
    parse_season,
)


def test_sxxexx_single_and_range():
    parsed = parse_episode_range("某剧 S01E05 1080p")
    assert parsed.season == 1
    assert parsed.episodes == {5}
    assert parsed.start == 5 and parsed.end == 5

    parsed = parse_episode_range("S01E01-E12 合集")
    assert parsed.episodes == set(range(1, 13))
    assert parsed.season == 1

    parsed = parse_episode_range("S02E03~E08")
    assert parsed.episodes == set(range(3, 9))
    assert parsed.season == 2


def test_ep_and_e_forms():
    assert extract_episodes("EP05") == {5}
    assert extract_episodes("E05 720p") == {5}
    assert extract_episodes("E01-E12") == set(range(1, 13))
    assert extract_episodes("E01 E02") == {1, 2}


def test_chinese_episode_forms():
    assert extract_episodes("第5集") == {5}
    assert extract_episodes("第1-18集") == set(range(1, 19))
    assert extract_episodes("第1集-第18集") == set(range(1, 19))
    assert extract_episodes("第1至18集") == set(range(1, 19))
    assert extract_episodes("1-18集") == set(range(1, 19))
    parsed = parse_episode_range("第1季第5集")
    assert parsed.season == 1 and parsed.episodes == {5}
    assert extract_episodes("第5集 第6集") == {5, 6}


def test_updated_to_and_complete():
    assert extract_episodes("更新至18集") == set(range(1, 19))
    parsed = parse_episode_range("36集全")
    assert parsed.complete and parsed.episodes == set(range(1, 37))
    parsed = parse_episode_range("全36集")
    assert parsed.complete and parsed.count == 36
    parsed = parse_episode_range("全集 1080p")
    assert parsed.complete and parsed.episodes == set()


def test_chinese_numerals():
    assert cn_to_int("五") == 5
    assert cn_to_int("十") == 10
    assert cn_to_int("十八") == 18
    assert cn_to_int("二十三") == 23
    assert cn_to_int("九十九") == 99
    assert extract_episodes("第五集") == {5}
    assert extract_episodes("第一集至第十八集") == set(range(1, 19))
    assert extract_episodes("更新至十八集") == set(range(1, 19))
    assert parse_season("第二季") == 2


def test_parse_season():
    assert parse_season("S03E01") == 3
    assert parse_season("Season 2") == 2
    assert parse_season("第2季") == 2
    assert parse_season("没有季信息") is None


def test_coverage_and_newer():
    assert episode_coverage("S01E01-E12") == (1, 12, 12)
    assert episode_coverage("电影") == (0, 0, 0)
    assert is_newer_episode("更新至18集", "更新至12集")
    assert is_newer_episode("S01E13", "S01E01-E12")
    assert not is_newer_episode("S01E05", "S01E01-E12")
    assert is_newer_episode("第5集", "")
    assert not is_newer_episode("电影", "第5集")
    # 连载 -> 全集视为更新
    assert is_newer_episode("12集全", "更新至12集")


def test_merge_missing_format():
    merged = merge_episode_texts(["S01E01-E05", "第6-8集", "全集"])
    assert merged.episodes == set(range(1, 9))
    assert merged.complete
    assert merged.season == 1
    assert missing_episodes({1, 2, 4}, 5) == {3, 5}
    assert missing_episodes(set(), 0) == set()
    assert format_episode_range({5}, season=1) == "S01E05"
    assert format_episode_range(set(range(1, 13)), season=1) == "S01E01-E12"
    assert format_episode_range({1, 2, 3, 5}) == "第1-3、5集"
    assert format_episode_range(set()) == ""


def test_empty_and_movie():
    assert parse_episode_range("").is_empty
    assert parse_episode_range(None).is_empty
    assert parse_episode_range("某电影 2024 1080p").episodes == set()
