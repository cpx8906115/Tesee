#!/usr/bin/env python3
"""Regenerate the migrate test fixture (source.db + source.db-wal +
secret.key) with a real SQLite writer, so the pure-Go reader is
tested against the genuine file format: 512-byte pages (interior
b-tree pages), an overflowing overview text, and a WAL file holding
committed-but-not-checkpointed frames.

Fernet tokens are built by hand (AES-128-CBC via openssl + HMAC)
because the cryptography package may not be installed. The key is a
fixed test key (bytes 0..31); all values are fake.

Usage: python3 make_fixture.py
"""
import base64
import hashlib
import hmac
import json
import os
import shutil
import sqlite3
import subprocess
import time

HERE = os.path.dirname(os.path.abspath(__file__))
KEY = bytes(range(32))  # sign=0..15, enc=16..31


def fernet_encrypt(plain: str) -> str:
    iv = bytes(range(16, 32))
    # PKCS7 pad then AES-128-CBC via openssl (no padding of its own).
    data = plain.encode()
    pad = 16 - len(data) % 16
    data += bytes([pad]) * pad
    ct = subprocess.run(
        ["openssl", "enc", "-aes-128-cbc", "-K", KEY[16:].hex(),
         "-iv", iv.hex(), "-nopad"],
        input=data, capture_output=True, check=True).stdout
    body = b"\x80" + int(time.time()).to_bytes(8, "big") + iv + ct
    mac = hmac.new(KEY[:16], body, hashlib.sha256).digest()
    return "enc:" + base64.urlsafe_b64encode(body + mac).decode()


DDL = """
CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT, updated TEXT);
CREATE TABLE ms_users (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE,
  password_hash TEXT NOT NULL DEFAULT '', is_admin INTEGER NOT NULL DEFAULT 0,
  created_at TEXT, updated_at TEXT);
CREATE TABLE ms_libraries (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL DEFAULT '',
  path TEXT NOT NULL DEFAULT '', root_paths TEXT NOT NULL DEFAULT '[]',
  lib_type TEXT NOT NULL DEFAULT 'mixed', image_policy_json TEXT NOT NULL DEFAULT '{}',
  scan_schedule TEXT NOT NULL DEFAULT '', watch_enabled INTEGER NOT NULL DEFAULT 0,
  scan_next_at TEXT NOT NULL DEFAULT '', scan_last_at TEXT NOT NULL DEFAULT '',
  created_at TEXT, updated_at TEXT);
CREATE TABLE ms_items (id INTEGER PRIMARY KEY AUTOINCREMENT, library_id INTEGER,
  parent_id INTEGER, type TEXT NOT NULL DEFAULT 'movie', name TEXT NOT NULL DEFAULT '',
  sort_name TEXT NOT NULL DEFAULT '', year INTEGER, tmdb_id INTEGER,
  overview TEXT NOT NULL DEFAULT '', poster_path TEXT NOT NULL DEFAULT '',
  backdrop_path TEXT NOT NULL DEFAULT '', logo_path TEXT NOT NULL DEFAULT '',
  thumb_path TEXT NOT NULL DEFAULT '', path TEXT NOT NULL DEFAULT '',
  source_path TEXT NOT NULL DEFAULT '', season_no INTEGER, episode_no INTEGER,
  runtime_ticks INTEGER NOT NULL DEFAULT 0, added_at TEXT, updated_at TEXT,
  genres_json TEXT NOT NULL DEFAULT '[]', community_rating REAL,
  official_rating TEXT NOT NULL DEFAULT '', file_size INTEGER,
  missing_rounds INTEGER NOT NULL DEFAULT 0, match_confidence REAL,
  locked_fields_json TEXT NOT NULL DEFAULT '[]',
  manual_group_key TEXT NOT NULL DEFAULT '', collection_name TEXT NOT NULL DEFAULT '',
  keywords_json TEXT NOT NULL DEFAULT '[]', custom_tags_json TEXT NOT NULL DEFAULT '[]',
  people_fetched_at TEXT);
CREATE TABLE ms_playstate (user_id INTEGER NOT NULL, item_id INTEGER NOT NULL,
  position_ticks INTEGER NOT NULL DEFAULT 0, play_count INTEGER NOT NULL DEFAULT 0,
  played INTEGER NOT NULL DEFAULT 0, favorite INTEGER NOT NULL DEFAULT 0,
  last_played_at TEXT, PRIMARY KEY (user_id, item_id));
CREATE TABLE play_records (id INTEGER PRIMARY KEY AUTOINCREMENT, server_id INTEGER,
  item_id TEXT, item_name TEXT, user_name TEXT, client TEXT, result TEXT,
  drive TEXT, cloud_path TEXT, duration_ms INTEGER, error TEXT,
  prefetch_hit INTEGER DEFAULT 0, cache_hit INTEGER DEFAULT 0, created TEXT);
CREATE TABLE tesee_subs (id INTEGER PRIMARY KEY AUTOINCREMENT,
  media_type TEXT NOT NULL DEFAULT 'tv', tmdb_id TEXT NOT NULL DEFAULT '',
  title TEXT NOT NULL, year TEXT NOT NULL DEFAULT '', poster_path TEXT NOT NULL DEFAULT '',
  enabled INTEGER NOT NULL DEFAULT 1, rule_id INTEGER, pan_pref TEXT NOT NULL DEFAULT 'guangya',
  state TEXT NOT NULL DEFAULT 'following', last_check TEXT NOT NULL DEFAULT '',
  created TEXT NOT NULL DEFAULT '', missing_eps_json TEXT NOT NULL DEFAULT '[]',
  total_eps INTEGER NOT NULL DEFAULT 0, season INTEGER NOT NULL DEFAULT 1,
  search_backoff_streak INTEGER NOT NULL DEFAULT 0, next_search_at TEXT NOT NULL DEFAULT '');
CREATE TABLE tesee_candidates (id INTEGER PRIMARY KEY AUTOINCREMENT,
  sub_id INTEGER NOT NULL, source TEXT NOT NULL DEFAULT '', slug TEXT NOT NULL DEFAULT '',
  resource_id TEXT NOT NULL DEFAULT '', title TEXT NOT NULL DEFAULT '',
  episode_range TEXT NOT NULL DEFAULT '', episodes_json TEXT NOT NULL DEFAULT '[]',
  season INTEGER NOT NULL DEFAULT 1, res TEXT NOT NULL DEFAULT '',
  size_text TEXT NOT NULL DEFAULT '', size_bytes INTEGER NOT NULL DEFAULT 0,
  points INTEGER NOT NULL DEFAULT 0, pan_type TEXT NOT NULL DEFAULT '',
  needs_unlock INTEGER NOT NULL DEFAULT 0, link TEXT NOT NULL DEFAULT '',
  access_code TEXT NOT NULL DEFAULT '', link_hash TEXT NOT NULL DEFAULT '',
  score REAL NOT NULL DEFAULT 0, rule_explanation TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'pending', first_seen TEXT NOT NULL DEFAULT '',
  last_seen TEXT NOT NULL DEFAULT '');
CREATE TABLE tesee_unlock_log (id INTEGER PRIMARY KEY AUTOINCREMENT,
  ts TEXT NOT NULL DEFAULT '', source TEXT NOT NULL DEFAULT '', sub_id INTEGER,
  title TEXT NOT NULL DEFAULT '', slug TEXT NOT NULL DEFAULT '',
  pan_type TEXT NOT NULL DEFAULT '', points_before INTEGER, points_after INTEGER,
  link TEXT NOT NULL DEFAULT '', episode_range TEXT NOT NULL DEFAULT '',
  size_text TEXT NOT NULL DEFAULT '', res TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '',
  hidden INTEGER NOT NULL DEFAULT 0);
CREATE TABLE tesee_transfers (id INTEGER PRIMARY KEY AUTOINCREMENT,
  ts TEXT NOT NULL DEFAULT '', unlock_id INTEGER, pan TEXT NOT NULL DEFAULT '',
  share_url TEXT NOT NULL DEFAULT '', target_dir TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '',
  detail TEXT NOT NULL DEFAULT '', retry_count INTEGER NOT NULL DEFAULT 0,
  hidden INTEGER NOT NULL DEFAULT 0);
CREATE TABLE history (id INTEGER PRIMARY KEY AUTOINCREMENT, task_id INTEGER,
  source_path TEXT, file_name TEXT, status TEXT, tmdb_id INTEGER, title TEXT,
  season INTEGER, episode INTEGER, target_path TEXT, strm_path TEXT,
  error TEXT, created TEXT);
CREATE TABLE mp_download_archive_log (id INTEGER PRIMARY KEY AUTOINCREMENT,
  hash TEXT NOT NULL UNIQUE, name TEXT NOT NULL DEFAULT '',
  category TEXT NOT NULL DEFAULT '', content_path TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT '', detail TEXT NOT NULL DEFAULT '',
  attempts INTEGER NOT NULL DEFAULT 0, created TEXT NOT NULL DEFAULT '',
  updated TEXT NOT NULL DEFAULT '');
CREATE TABLE pt_sites (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL DEFAULT '',
  base_url TEXT NOT NULL DEFAULT '', enabled INTEGER NOT NULL DEFAULT 1,
  priority INTEGER NOT NULL DEFAULT 100, category TEXT NOT NULL DEFAULT 'tesee',
  cat_movie TEXT NOT NULL DEFAULT '', cat_tv TEXT NOT NULL DEFAULT '',
  last_stats_json TEXT NOT NULL DEFAULT '{}', created TEXT NOT NULL DEFAULT '',
  updated TEXT NOT NULL DEFAULT '');
CREATE TABLE pt_subs (id INTEGER PRIMARY KEY AUTOINCREMENT, title TEXT NOT NULL DEFAULT '',
  media_type TEXT NOT NULL DEFAULT 'tv', tmdb_id TEXT NOT NULL DEFAULT '',
  year TEXT NOT NULL DEFAULT '', season INTEGER NOT NULL DEFAULT 1,
  total_eps INTEGER NOT NULL DEFAULT 0, keywords TEXT NOT NULL DEFAULT '',
  min_seeders INTEGER NOT NULL DEFAULT 0, site_ids TEXT NOT NULL DEFAULT '',
  enabled INTEGER NOT NULL DEFAULT 1, state TEXT NOT NULL DEFAULT 'following',
  last_check TEXT NOT NULL DEFAULT '', search_backoff_streak INTEGER NOT NULL DEFAULT 0,
  next_search_at TEXT NOT NULL DEFAULT '', created TEXT NOT NULL DEFAULT '',
  updated TEXT NOT NULL DEFAULT '');
CREATE TABLE pt_checkins (id INTEGER PRIMARY KEY AUTOINCREMENT,
  site_id INTEGER NOT NULL DEFAULT 0, date TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT '', bonus TEXT NOT NULL DEFAULT '',
  message TEXT NOT NULL DEFAULT '', checked_at TEXT NOT NULL DEFAULT '',
  attempts INTEGER NOT NULL DEFAULT 0, created TEXT NOT NULL DEFAULT '',
  updated TEXT NOT NULL DEFAULT '', UNIQUE(site_id, date));
CREATE TABLE tesee_checkin_log (id INTEGER PRIMARY KEY AUTOINCREMENT,
  site TEXT NOT NULL, day TEXT NOT NULL DEFAULT '', ts TEXT NOT NULL DEFAULT '',
  ok INTEGER NOT NULL DEFAULT 0, points INTEGER NOT NULL DEFAULT 0,
  message TEXT NOT NULL DEFAULT '', total INTEGER NOT NULL DEFAULT 0);
CREATE TABLE url_cache (cache_key TEXT PRIMARY KEY, drive TEXT, cloud_path TEXT,
  url TEXT, ua TEXT, created TEXT, expires_at REAL);
CREATE TABLE tesee_tasks (name TEXT PRIMARY KEY, last_run TEXT NOT NULL DEFAULT '',
  next_run TEXT NOT NULL DEFAULT '', ok INTEGER NOT NULL DEFAULT 1,
  message TEXT NOT NULL DEFAULT '');
CREATE TABLE ms_item_people (item_id INTEGER NOT NULL, person_id INTEGER NOT NULL,
  role TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL DEFAULT 'Actor',
  sort_order INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (item_id, person_id, kind, role));
CREATE TABLE ms_media_streams (item_id INTEGER PRIMARY KEY,
  streams_json TEXT NOT NULL DEFAULT '[]', size_bytes INTEGER,
  container TEXT NOT NULL DEFAULT '', bitrate INTEGER, probed_at TEXT,
  source TEXT NOT NULL DEFAULT '', updated_at TEXT);
CREATE TABLE ms_subtitles (id INTEGER PRIMARY KEY AUTOINCREMENT,
  item_id INTEGER NOT NULL, path TEXT NOT NULL DEFAULT '',
  language TEXT NOT NULL DEFAULT '', codec TEXT NOT NULL DEFAULT '',
  index_no INTEGER NOT NULL DEFAULT 0, UNIQUE (item_id, path));
CREATE TABLE tesee_sub_rules (id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL, sort INTEGER NOT NULL DEFAULT 0,
  enabled INTEGER NOT NULL DEFAULT 1, media_type TEXT NOT NULL DEFAULT '',
  include_words TEXT NOT NULL DEFAULT '', exclude_words TEXT NOT NULL DEFAULT '',
  resolution TEXT NOT NULL DEFAULT '', uploader TEXT NOT NULL DEFAULT '',
  sources TEXT NOT NULL DEFAULT '', min_size TEXT NOT NULL DEFAULT '',
  max_size TEXT NOT NULL DEFAULT '', max_points INTEGER NOT NULL DEFAULT 0,
  free_only INTEGER NOT NULL DEFAULT 0, pans TEXT NOT NULL DEFAULT 'guangya',
  min_eps INTEGER NOT NULL DEFAULT 0, auto_unlock INTEGER NOT NULL DEFAULT 1,
  auto_transfer INTEGER NOT NULL DEFAULT 1, wait_upgrade INTEGER NOT NULL DEFAULT 0,
  target_res TEXT NOT NULL DEFAULT '', ep_min INTEGER NOT NULL DEFAULT 0,
  ep_max INTEGER NOT NULL DEFAULT 0, min_resolution TEXT NOT NULL DEFAULT '',
  subtitle_req TEXT NOT NULL DEFAULT '', max_points_per_ep INTEGER NOT NULL DEFAULT 0);
CREATE TABLE mp_subtitle_records (id INTEGER PRIMARY KEY AUTOINCREMENT,
  item_id TEXT NOT NULL DEFAULT '', title TEXT NOT NULL DEFAULT '',
  season INTEGER, episode INTEGER, language TEXT NOT NULL DEFAULT '',
  provider TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '',
  saved_path TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '',
  created TEXT NOT NULL DEFAULT '');
CREATE TABLE pt_downloads (id INTEGER PRIMARY KEY AUTOINCREMENT,
  sub_id INTEGER, site_id INTEGER NOT NULL DEFAULT 0,
  torrent_id TEXT NOT NULL DEFAULT '', title TEXT NOT NULL DEFAULT '',
  episodes_json TEXT NOT NULL DEFAULT '[]', size_bytes INTEGER NOT NULL DEFAULT 0,
  free INTEGER NOT NULL DEFAULT 0, seeders INTEGER NOT NULL DEFAULT 0,
  status TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '',
  created TEXT NOT NULL DEFAULT '', updated TEXT NOT NULL DEFAULT '',
  UNIQUE(site_id, torrent_id));
CREATE TABLE sessions (id TEXT PRIMARY KEY, username TEXT, created_at TEXT);
CREATE TABLE foo_custom (id INTEGER PRIMARY KEY, note TEXT);
"""

TS = "2026-12-01T10:00:00+00:00"


def main():
    for name in ("source.db", "source.db-wal", "source.db-shm", "secret.key"):
        p = os.path.join(HERE, name)
        if os.path.exists(p):
            os.remove(p)
    with open(os.path.join(HERE, "secret.key"), "w") as fh:
        fh.write(base64.urlsafe_b64encode(KEY).decode() + "\n")

    con = sqlite3.connect(os.path.join(HERE, "source.db"))
    con.execute("PRAGMA page_size=512")
    con.execute("PRAGMA journal_mode=WAL")
    con.execute("PRAGMA wal_autocheckpoint=0")
    con.executescript(DDL)
    c = con.cursor()

    settings = [
        ("media_auto_scan_hours", "24"),
        ("tmdb_api_key", fernet_encrypt("fake-tmdb-key")),
        ("p115_cookie", fernet_encrypt("UID=fake; CID=fake")),
        ("pt_site_cookie_1", fernet_encrypt("pt-cookie-fake")),
        ("pt_site_cookie_99", fernet_encrypt("orphan-cookie")),
        ("session_secret", fernet_encrypt("do-not-import")),
        ("web_password_hash", "$argon2id$fake"),
        ("cloud_write_enabled", "1"),
        ("tg_poll_enabled", "1"),
        ("tg_bot_token", fernet_encrypt("123:fake-bot-token")),
        ("tg_chat_id", "424242"),
        ("tg_admin_ids", "424242,777"),
        ("empty_setting", ""),
    ]
    c.executemany("INSERT INTO settings(key,value,updated) VALUES(?,?,?)",
                  [(k, v, TS) for k, v in settings])

    c.executemany("INSERT INTO ms_users(id,name,password_hash,is_admin,created_at) VALUES(?,?,?,?,?)",
                  [(1, "admin", "$argon2id$fakehash", 1, TS),
                   (2, "bob", "$2a$10$fakebcrypthashfakebcrypthashfakebcrypthashfakebc", 0, TS)])

    c.executemany(
        "INSERT INTO ms_libraries(id,name,path,root_paths,lib_type,created_at,updated_at)"
        " VALUES(?,?,?,?,?,?,?)",
        [(1, "电视剧", "/media/剧集", json.dumps(["/media/剧集", "/media/光鸭/剧集"]), "tvshows", TS, TS),
         (2, "电影", "/media/电影", json.dumps(["/media/电影"]), "movies", TS, TS)])

    long_overview = "长简介" * 400  # overflow pages at 512B page size
    items = [
        # id, lib, parent, type, name, year, tmdb, overview, path, season, ep
        (1, 1, None, "series", "示例剧", 2026, 1001, long_overview, "/media/剧集/示例剧", None, None),
        (2, 1, 1, "season", "第 1 季", 2026, 1001, "", "/media/剧集/示例剧/Season 1", 1, None),
        (3, 1, 2, "episode", "第 1 集", 2026, 1001, "首集", "/media/剧集/示例剧/Season 1/S01E01.strm", 1, 1),
        (4, 1, 2, "episode", "第 2 集", 2026, 1001, "", "/media/光鸭/剧集/示例剧/S01E02.strm", 1, 2),
        (5, 2, None, "movie", "示例电影", 2025, 2002, "电影简介", "/media/电影/示例电影.mkv", None, None),
        (6, None, None, "person", "某演员", None, 3003, "", "", None, None),
    ]
    for (i, lib, parent, typ, name, year, tmdb, ov, path, season, ep) in items:
        c.execute(
            "INSERT INTO ms_items(id,library_id,parent_id,type,name,sort_name,year,tmdb_id,"
            "overview,path,season_no,episode_no,runtime_ticks,added_at,updated_at,genres_json,"
            "community_rating,file_size,match_confidence,locked_fields_json)"
            " VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
            (i, lib, parent, typ, name, name, year, tmdb, ov, path, season, ep,
             36000000000, TS, TS, '["剧情"]', 8.5, 123456, 0.97, '["name"]'))
    # Filler movies: force interior b-tree pages.
    for i in range(300):
        c.execute(
            "INSERT INTO ms_items(library_id,type,name,sort_name,path,added_at,updated_at)"
            " VALUES(2,'movie',?,?,?, ?,?)",
            (f"填充电影{i}", f"填充电影{i}", f"/media/电影/filler/{i}.mkv", TS, TS))

    c.execute("UPDATE ms_items SET people_fetched_at=? WHERE id IN (1,5)", (TS,))
    c.execute("UPDATE ms_items SET poster_path='/actor.jpg', overview='演员简介' WHERE id=6")
    # People links: 3 valid + 2 orphans (missing person / missing item).
    c.executemany("INSERT INTO ms_item_people VALUES(?,?,?,?,?)",
                  [(5, 6, "主角", "Actor", 0), (1, 6, "导演", "Director", 1),
                   (3, 6, "客串", "Actor", 2), (5, 9999, "幽灵", "Actor", 3),
                   (9998, 6, "幽灵", "Actor", 0)])
    streams5 = json.dumps([
        {"Type": "Video", "Codec": "HEVC", "Index": 0, "Width": 3840,
         "Height": 2160, "IsDefault": True},
        {"Type": "Audio", "Codec": "eac3", "Index": 1, "Channels": 6,
         "Language": "chi", "IsDefault": True},
        {"Type": "Subtitle", "Codec": "srt", "Index": 2, "Language": "chi",
         "IsExternal": True, "Path": "/media/电影/示例电影.zh.srt"}])
    c.executemany("INSERT INTO ms_media_streams VALUES(?,?,?,?,?,?,?,?)",
                  [(5, streams5, 987654321, "mkv", 20000000, TS, "ffprobe", TS),
                   (3, "[]", None, "", None, TS, "probe_failed", TS),
                   (9999, "[]", None, "", None, TS, "ffprobe", TS),
                   (4, "not-json", None, "", None, TS, "ffprobe", TS)])
    c.executemany("INSERT INTO ms_subtitles(item_id,path,language,codec,index_no)"
                  " VALUES(?,?,?,?,?)",
                  [(5, "/media/电影/示例电影.zh.srt", "chi", "srt", 2),
                   (5, "/media/电影/示例电影.en.ass", "eng", "ass", 3),
                   (3, "/media/剧集/示例剧/Season 1/S01E01.zh.srt", "chi", "srt", 2),
                   (9999, "/media/幽灵.srt", "chi", "srt", 2)])
    c.executemany("INSERT INTO ms_playstate VALUES(?,?,?,?,?,?,?)",
                  [(1, 3, 6000000000, 2, 1, 1, TS), (1, 9999, 0, 1, 1, 0, TS)])
    c.executemany(
        "INSERT INTO play_records(item_id,item_name,user_name,client,result,created)"
        " VALUES(?,?,?,?,?,?)",
        [("3", "第 1 集", "admin", "SenPlayer", "redirect", TS),
         ("5", "示例电影", "ghost", "Infuse", "redirect", TS),
         ("8888", "已删条目", "admin", "SenPlayer", "redirect", TS)])

    c.execute("INSERT INTO tesee_subs(id,media_type,tmdb_id,title,year,state,created,"
              "total_eps,season) VALUES(1,'tv','1001','示例剧','2026','following',?,12,1)", (TS,))
    c.executemany(
        "INSERT INTO tesee_candidates(sub_id,source,slug,title,episodes_json,season,points,"
        "link,score,status,first_seen,last_seen) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)",
        [(1, "hdhaven", "slug-abc", "示例剧 S01E03", "[3]", 1, 0,
          "https://example.invalid/share", 91.5, "pending", TS, TS),
         (1, "jying", "slug-def", "示例剧 S01E04", "[4]", 1, 5, "", 40.0, "vetoed", TS, TS)])

    c.executemany(
        "INSERT INTO tesee_unlock_log(ts,source,sub_id,title,slug,pan_type,points_before,"
        "points_after,link,status) VALUES(?,?,?,?,?,?,?,?,?,?)",
        [(TS, "hdhaven", 1, "示例剧", "slug-abc", "guangya", 100, 100,
          "https://example.invalid/share", "success"),
         (TS, "jying", 1, "示例剧", "slug-def", "115", 100, 95, "", "failed: timeout")])
    c.execute("INSERT INTO tesee_transfers(ts,unlock_id,pan,share_url,target_dir,status)"
              " VALUES(?,1,'guangya','https://example.invalid/share','来自：分享','success')", (TS,))
    c.execute("INSERT INTO history(source_path,file_name,status,tmdb_id,title,target_path,"
              "strm_path,created) VALUES('/dl/a.mkv','a.mkv','archived',2002,'示例电影',"
              "'/media/电影/示例电影.mkv','/media/电影/示例电影.strm',?)", (TS,))
    c.execute("INSERT INTO mp_download_archive_log(hash,name,category,content_path,status,"
              "attempts,created,updated) VALUES('abc123','示例电影','movie','/dl/示例电影',"
              "'archived',1,?,?)", (TS, TS))

    c.execute("INSERT INTO pt_sites(id,name,base_url,enabled,category,created,updated)"
              " VALUES(1,'PT站A','https://pta.example.invalid',1,'tesee',?,?)", (TS, TS))
    c.execute("INSERT INTO pt_subs(id,title,tmdb_id,season,total_eps,state,created,updated)"
              " VALUES(1,'示例剧','1001',1,12,'following',?,?)", (TS, TS))
    c.execute("INSERT INTO pt_checkins(site_id,date,status,bonus,message,checked_at)"
              " VALUES(1,'2026-12-01','success','+10','签到成功',?)", (TS,))
    c.executemany("INSERT INTO tesee_checkin_log(site,day,ts,ok,message) VALUES(?,?,?,?,?)",
                  [("jying", "2026-12-01", TS, 0, "失败"),
                   ("jying", "2026-12-01", TS, 1, "已签到")])

    # Far future: the committed fixture must not become a time bomb
    # when test-pg runs without regenerating it first.
    future = time.time() + 10 * 365 * 86400
    past = time.time() - 86400
    c.executemany("INSERT INTO url_cache VALUES(?,?,?,?,?,?,?)",
                  [("k1", "115", "/a", "https://example.invalid/direct", "UA", TS, future),
                   ("k2", "115", "/b", "https://example.invalid/old", "UA", TS, past)])
    # v11 extra tables: 2 seeded-style rules (one with non-default
    # filters), subtitle records (resolved movie / episode / external
    # Emby id), PT ledger (pushed / failed without sub / orphan refs).
    c.executemany(
        "INSERT INTO tesee_sub_rules(id,name,sort,enabled,media_type,include_words,"
        "exclude_words,resolution,sources,min_size,max_size,max_points,free_only,pans,"
        "min_eps,auto_unlock,auto_transfer,wait_upgrade,target_res,ep_min,ep_max,"
        "min_resolution,subtitle_req,max_points_per_ep)"
        " VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
        [(1, "电影规则", 1, 1, "movie", "", "枪版", "", "", "", "", 0, 0,
          "guangya", 0, 1, 1, 0, "", 0, 0, "", "", 0),
         (2, "剧集规则", 2, 1, "tv", "国语", "", "1080p", "hdhaven,jying",
          "500MB", "18.6G", 8, 1, "guangya,115", 3, 1, 0, 1, "1080p",
          1, 24, "720p", "chi", 2)])
    c.executemany(
        "INSERT INTO mp_subtitle_records(item_id,title,season,episode,language,"
        "provider,status,saved_path,error,created) VALUES(?,?,?,?,?,?,?,?,?,?)",
        [("5", "示例电影", None, None, "chi", "opensubtitles", "ok",
          "/media/电影/示例电影.chi.srt", "", TS),
         ("3", "第 1 集", 1, 1, "chi", "opensubtitles", "failed",
          "", "字幕源未找到匹配字幕", TS),
         ("external-emby-42", "外部条目", None, None, "eng", "opensubtitles",
          "not_found", "", "", TS)])
    c.executemany(
        "INSERT INTO pt_downloads(sub_id,site_id,torrent_id,title,episodes_json,"
        "size_bytes,free,seeders,status,error,created,updated)"
        " VALUES(?,?,?,?,?,?,?,?,?,?,?,?)",
        [(1, 1, "101", "示例剧 S01E01-E02", "[1, 2]", 2147483648, 1, 88,
          "pushed", "", TS, TS),
         (None, 1, "102", "示例电影 2160p", "[]", 10737418240, 0, 5,
          "failed", "qB 推送失败", TS, TS),
         (999, 999, "103", "孤儿引用种子", "[7]", 0, 0, 0,
          "pushed", "", TS, TS)])
    c.execute("INSERT INTO tesee_tasks(name,last_run,ok,message) VALUES('checkin',?,1,'')", (TS,))
    c.execute("INSERT INTO sessions(id,username,created_at) VALUES('s1','admin',?)", (TS,))
    c.execute("INSERT INTO foo_custom(note) VALUES('unknown table')")
    con.commit()
    con.execute("PRAGMA wal_checkpoint(TRUNCATE)")

    # One more committed transaction that stays only in the WAL:
    # copy db+wal while the connection is open (close would
    # checkpoint and delete the wal).
    c.execute("INSERT INTO settings(key,value,updated) VALUES('wal_only_setting','from-wal',?)", (TS,))
    c.execute("UPDATE ms_items SET name='示例电影（WAL改名）' WHERE id=5")
    con.commit()
    for name in ("source.db", "source.db-wal"):
        shutil.copyfile(os.path.join(HERE, name), os.path.join(HERE, name + ".keep"))
    con.close()
    for name in ("source.db", "source.db-wal"):
        os.replace(os.path.join(HERE, name + ".keep"), os.path.join(HERE, name))
    shm = os.path.join(HERE, "source.db-shm")
    if os.path.exists(shm):
        os.remove(shm)
    print("fixture written:",
          {n: os.path.getsize(os.path.join(HERE, n))
           for n in ("source.db", "source.db-wal", "secret.key")})


if __name__ == "__main__":
    main()
