"""分享链接解析测试：115 / 123 / 光鸭 / 磁力 / ed2k 与提取码配对。"""

from app.tesee.engine.links import (
    detect_pan,
    extract_access_code,
    fold_code_into_url,
    make_share_link,
    parse_share_links,
)

MAGNET = "magnet:?xt=urn:btih:0123456789ABCDEF0123456789ABCDEF01234567&dn=test"


def test_115_with_password_param():
    links = parse_share_links("链接：https://115.com/s/swabc123?password=xy99 好资源")
    assert len(links) == 1
    link = links[0]
    assert link.pan == "115"
    assert link.key == "swabc123"
    assert link.code == "xy99"
    assert "password=xy99" in fold_code_into_url(link)


def test_115_code_on_same_line_after():
    text = "115分享 https://share.115.com/s/AbC123 提取码：z9x8 快下"
    links = parse_share_links(text)
    assert len(links) == 1
    assert links[0].code == "z9x8"


def test_115_receive_code_param_and_anxia():
    links = parse_share_links("https://anxia.com/s/qwer12?receive_code=ab12")
    assert links[0].pan == "115"
    assert links[0].code == "ab12"


def test_123_code_separate():
    text = "123盘 https://www.123pan.com/s/AbCd1234 提取码：wxyz"
    links = parse_share_links(text)
    assert len(links) == 1
    link = links[0]
    assert link.pan == "123"
    assert link.key == "AbCd1234"
    assert link.code == "wxyz"
    # 123 提取码不折进 URL
    assert fold_code_into_url(link) == link.url
    assert "wxyz" not in fold_code_into_url(link)


def test_123_domains_and_pwd_param():
    for host in ("123684.com", "123865.com", "123912.com"):
        links = parse_share_links(f"https://www.{host}/s/Key99?pwd=zz11")
        assert links[0].pan == "123"
        assert links[0].code == "zz11"


def test_guangya_case_sensitive_key_and_code_param():
    links = parse_share_links("光鸭 https://www.guangyapan.com/s/AbC_dEf-123?code=Qw12")
    assert len(links) == 1
    link = links[0]
    assert link.pan == "guangya"
    assert link.key == "AbC_dEf-123"  # 大小写保留
    assert link.code == "Qw12"
    assert "code=Qw12" in fold_code_into_url(link)


def test_guangya_h5_and_access_code_variants():
    links = parse_share_links("https://h5.guangyapan.com/s/XyZ9?accessCode=mn34")
    assert links[0].pan == "guangya"
    assert links[0].code == "mn34"
    links = parse_share_links("https://app.guangyapan.com/s/XyZ9 访问码: pp88")
    assert links[0].code == "pp88"


def test_code_before_link():
    text = "提取码：ab12 链接 https://115.com/s/key123"
    links = parse_share_links(text)
    assert links[0].code == "ab12"


def test_two_links_codes_do_not_cross():
    text = (
        "A https://115.com/s/aaa111 提取码：aa11\n"
        "B https://www.guangyapan.com/s/Bbb222 提取码：bb22"
    )
    links = parse_share_links(text)
    assert len(links) == 2
    by_pan = {link.pan: link for link in links}
    assert by_pan["115"].code == "aa11"
    assert by_pan["guangya"].code == "bb22"


def test_url_truncation_at_chinese_punctuation():
    links = parse_share_links("看这个（https://115.com/s/abc123）。好用！")
    assert len(links) == 1
    assert links[0].url == "https://115.com/s/abc123"
    links = parse_share_links("链接 https://115.com/s/abc123# 结束")
    assert links[0].url == "https://115.com/s/abc123"


def test_magnet_dedupe_case_insensitive():
    lower = MAGNET.replace("0123456789ABCDEF", "0123456789abcdef")
    links = parse_share_links(f"{MAGNET}\n{lower}")
    assert len(links) == 1
    assert links[0].pan == "magnet"
    assert links[0].key == "0123456789abcdef0123456789abcdef01234567"


def test_ed2k():
    ed2k = "ed2k://|file|movie.mkv|123456789|ABCDEF0123456789ABCDEF0123456789|/"
    links = parse_share_links(f"电驴 {ed2k} 完")
    assert len(links) == 1
    assert links[0].pan == "ed2k"
    assert links[0].key == "abcdef0123456789abcdef0123456789"


def test_schemeless_and_hrefs():
    links = parse_share_links("115.com/s/noscheme1 提取码：qq11")
    assert links[0].pan == "115"
    assert links[0].url.startswith("https://")
    assert links[0].code == "qq11"

    links = parse_share_links(
        "点这里下载",
        hrefs=["https://www.guangyapan.com/s/HrefKey1?code=hh11", "https://example.com/about"],
    )
    assert len(links) == 1
    assert links[0].key == "HrefKey1"
    assert links[0].code == "hh11"


def test_detect_pan_and_helpers():
    assert detect_pan("https://115cdn.com/s/x") == "115"
    assert detect_pan("https://yun.123pan.com/s/x") == "123"
    assert detect_pan("https://example.com/s/x") is None
    assert detect_pan(MAGNET) == "magnet"
    assert extract_access_code("密码：ab12") == "ab12"
    assert extract_access_code("没有码") == ""
    assert make_share_link("https://example.com/about") is None


def test_dedupe_same_link_twice():
    text = "https://115.com/s/dup123 提取码：dd11 再次 https://115.com/s/dup123"
    links = parse_share_links(text)
    assert len(links) == 1
    assert links[0].code == "dd11"


def test_code_glued_by_chinese_comma():
    # 无空格：URL 后紧跟中文逗号与提取码，token 不应把提取码吞掉
    links = parse_share_links("链接https://115.com/s/glue123，提取码：g123快下")
    assert len(links) == 1
    assert links[0].key == "glue123"
    assert links[0].code == "g123"


def test_code_not_stolen_from_other_link_params():
    text = "A https://115.com/s/aaa111 B https://www.guangyapan.com/s/Bbb222?code=bb22"
    links = parse_share_links(text)
    by_pan = {link.pan: link for link in links}
    assert by_pan["115"].code == ""
    assert by_pan["guangya"].code == "bb22"


def test_no_links():
    assert parse_share_links("纯文本，没有链接") == []
    assert parse_share_links("") == []
    assert parse_share_links(None) == []
