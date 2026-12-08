from app.parser import extract_tmdb_hint, parse_filename


def test_xianni_s01e170():
    p = parse_filename("仙逆.2023.S01E170.2160p.WEB-DL.H.265.mkv")
    assert p.title == "仙逆"
    assert p.year == 2023
    assert p.season == 1
    assert p.episode == 170
    assert p.media_type_hint == "tv"
    assert p.resolution == "2160p"
    assert p.source == "WEB-DL"


def test_exampleanimation_ep107():
    p = parse_filename("ExampleAnimation.EP107.2160p.WEB-DL.H.265.mkv")
    assert p.title == "ExampleAnimation"
    assert p.season == 1
    assert p.episode == 107
    assert p.media_type_hint == "tv"
    assert p.resolution == "2160p"
    assert p.source == "WEB-DL"


def test_exampleanimation_cn_episode_4k():
    p = parse_filename("示例动画 第107集 4K.mkv")
    assert p.title == "示例动画"
    assert p.season == 1
    assert p.episode == 107
    assert p.resolution == "2160p"


def test_tunshi_s01e253():
    p = parse_filename("吞噬星空.S01E253.mkv")
    assert p.title == "吞噬星空"
    assert p.season == 1
    assert p.episode == 253


def test_dream_2026():
    p = parse_filename(
        "Dream.2026.S01E01.2160p.WEB-DL.60fps.H.265.10bit.SDR.DDP Atmos 5.1.mkv"
    )
    assert p.title == "Dream"
    assert p.year == 2026
    assert p.season == 1
    assert p.episode == 1
    assert p.resolution == "2160p"
    assert p.source == "WEB-DL"


def test_movie_cn_paren_year():
    p = parse_filename("致命弯道：重启版 (2021).mkv")
    assert p.title == "致命弯道：重启版"
    assert p.year == 2021
    assert p.episode is None
    assert p.media_type_hint == "movie"


def test_movie_wrong_turn():
    p = parse_filename("Wrong.Turn.2021.2160p.WEB-DL.mkv")
    assert p.title == "Wrong Turn"
    assert p.year == 2021
    assert p.media_type_hint == "movie"
    assert p.resolution == "2160p"
    assert p.source == "WEB-DL"
    assert p.release_group is None


def test_release_group_bracket_prefix():
    p = parse_filename("[XXX] 仙逆 S01E01 1080p.mkv")
    assert p.title == "仙逆"
    assert p.episode == 1
    assert p.release_group == "XXX"
    assert p.resolution == "1080p"


def test_release_group_bracket_suffix():
    p = parse_filename("仙逆 S01E02 1080p [ABC].mkv")
    assert p.title == "仙逆"
    assert p.episode == 2
    assert p.release_group == "ABC"


def test_s1e7():
    p = parse_filename("某剧 S1E7.mkv")
    assert p.title == "某剧"
    assert p.season == 1
    assert p.episode == 7


def test_season2_episode5():
    p = parse_filename("某剧 Season 2 Episode 5.mkv")
    assert p.title == "某剧"
    assert p.season == 2
    assert p.episode == 5
    assert p.media_type_hint == "tv"


def test_cn_season_episode():
    p = parse_filename("某剧 第3季第12话.mkv")
    assert p.title == "某剧"
    assert p.season == 3
    assert p.episode == 12


def test_pure_cn_no_episode():
    p = parse_filename("示例动画.mkv")
    assert p.title == "示例动画"
    assert p.season is None
    assert p.episode is None
    assert p.year is None
    assert p.media_type_hint is None


def test_cn_title_trailing_episode_number():
    p = parse_filename("示例动画107.mkv")
    assert p.title == "示例动画"
    assert p.episode == 107
    assert p.season == 1
    assert p.media_type_hint == "tv"


def test_release_group_hyphen():
    p = parse_filename("仙逆 S01E170-GROUP.mkv")
    assert p.title == "仙逆"
    assert p.episode == 170
    assert p.release_group == "GROUP"


def test_release_group_at():
    p = parse_filename("仙逆 S01E01 @XXX.mkv")
    assert p.title == "仙逆"
    assert p.episode == 1
    assert p.release_group == "XXX"


def test_bare_e107():
    p = parse_filename("仙逆 E107.mkv")
    assert p.title == "仙逆"
    assert p.episode == 107
    assert p.season == 1


def test_cn_hua():
    p = parse_filename("仙逆 第107话.mkv")
    assert p.title == "仙逆"
    assert p.episode == 107


def test_cn_season_only():
    p = parse_filename("仙逆 第3季.mkv")
    assert p.title == "仙逆"
    assert p.season == 3
    assert p.episode is None
    assert p.media_type_hint == "tv"


def test_season1_only():
    p = parse_filename("仙逆 Season 1.mkv")
    assert p.title == "仙逆"
    assert p.season == 1
    assert p.episode is None


def test_movie_bluray():
    p = parse_filename("某电影 2024 BluRay 1080p.mkv")
    assert p.title == "某电影"
    assert p.year == 2024
    assert p.source == "BluRay"
    assert p.resolution == "1080p"
    assert p.media_type_hint == "movie"


def test_hdtv_source():
    p = parse_filename("某剧 S02E03 HDTV 720p.mkv")
    assert p.season == 2
    assert p.episode == 3
    assert p.source == "HDTV"
    assert p.resolution == "720p"


def test_release_group_bracket_middle():
    p = parse_filename("示例动画 [XXX] S01E107 1080p.mkv")
    assert p.title == "示例动画"
    assert p.episode == 107
    assert p.release_group == "XXX"


def test_bracket_resolution_kept():
    p = parse_filename("示例动画 [1080p] 第107集.mkv")
    assert p.title == "示例动画"
    assert p.episode == 107
    assert p.resolution == "1080p"
    assert p.release_group is None


def test_cn_numeral_episode():
    p = parse_filename("仙逆 第一百零七集.mkv")
    assert p.title == "仙逆"
    assert p.episode == 107


def test_year_before_title_fallback():
    p = parse_filename("2023 仙逆 S01E01.mkv")
    assert p.title == "仙逆"
    assert p.year == 2023
    assert p.episode == 1


def test_raw_preserved():
    name = "仙逆.2023.S01E170.2160p.WEB-DL.H.265.mkv"
    assert parse_filename(name).raw == name


def test_extract_hint_simple():
    hint = extract_tmdb_hint("/media/示例动画 (2023) {tmdb-123456}/Season 1/a.mkv")
    assert hint == {"tmdb_id": 123456, "media_type": None, "season": None}


def test_extract_hint_bracket():
    hint = extract_tmdb_hint("/media/{[tmdbid=654321;type=tv;s=1]}/a.mkv")
    assert hint == {"tmdb_id": 654321, "media_type": "tv", "season": 1}


def test_extract_hint_none():
    assert extract_tmdb_hint("/media/示例动画/a.mkv") is None
