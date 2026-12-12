"""MP 功能测试共用 fake（全部 mock，不连真实服务）。"""
from __future__ import annotations

from app.mp.discover import DiscoverItem
from app.mp.subtitles import SubtitleCandidate


class FakeEmby:
    def __init__(self, items=None, episodes=None, folders=None):
        self._items = items or []
        self._episodes = episodes or {}
        self._folders = folders
        self.refreshed = []

    async def virtual_folders(self):
        if self._folders is not None:
            return self._folders
        return [{"ItemId": "lib-tv", "CollectionType": "tvshows", "Name": "剧集"}]

    async def items(self, item_types, parent_id="", fields="", page_size=200):
        wanted = {t.strip() for t in str(item_types).split(",")}
        return [i for i in self._items if i.get("Type") in wanted]

    async def get_item(self, item_id):
        for item in self._items:
            if str(item.get("Id")) == str(item_id):
                return item
        return None

    async def series_episodes(self, series_id):
        return self._episodes.get(str(series_id), [])

    async def tmdb_index(self):
        index = {}
        for item in self._items:
            tmdb_id = str((item.get("ProviderIds") or {}).get("Tmdb") or "")
            media_type = "tv" if item.get("Type") == "Series" else (
                "movie" if item.get("Type") == "Movie" else "")
            if tmdb_id and media_type:
                index[(media_type, tmdb_id)] = item
        return index

    async def refresh_item(self, item_id):
        self.refreshed.append(str(item_id))
        return True

    async def ping(self):
        return {"ServerName": "FakeEmby", "Version": "4.8"}


class FakeTMDBDiscover:
    def __init__(self, board_items=None, search_items=None, counts=None):
        self._board = board_items or []
        self._search = search_items or []
        self._counts = counts or {}
        self.board_calls = []

    async def board(self, media_type, board):
        self.board_calls.append((media_type, board))
        return list(self._board)

    async def search(self, title, media_type):
        return list(self._search)

    async def season_episode_counts(self, tmdb_id, media_type="tv"):
        return dict(self._counts.get(str(tmdb_id), {}))


class FakeDouban:
    def __init__(self, items=None, fail=False):
        self._items = items or []
        self._fail = fail
        self.board_calls = []

    async def board(self, media_type, board):
        self.board_calls.append((media_type, board))
        if self._fail:
            raise RuntimeError("豆瓣接口 403")
        return list(self._items)

    async def hot(self, media_type, limit=20):
        return await self.board(media_type, "hot")


class FakeQB:
    def __init__(self, torrents=None):
        self.torrents = torrents or []
        self.added = []
        self.actions = []

    async def list_torrents(self, category=None):
        if category:
            return [t for t in self.torrents if t.get("category") == category]
        return list(self.torrents)

    async def get_torrent(self, torrent_hash):
        for t in self.torrents:
            if t["hash"] == torrent_hash:
                return t
        return None

    async def add_magnet(self, url, category="tesee", savepath=""):
        self.added.append({"url": url, "category": category, "savepath": savepath})
        self.torrents.append({
            "hash": "newhash", "name": "新任务", "progress": 0.0, "progress_pct": 0.0,
            "dlspeed": 0, "upspeed": 0, "state": "downloading", "state_label": "下载中",
            "category": category, "save_path": savepath, "content_path": "",
            "size": 0, "eta": 0, "completed": False, "is_tesee": category == "tesee",
        })

    async def add_torrent_file(self, content, filename, category="tesee", savepath=""):
        self.added.append({"file": filename, "category": category, "savepath": savepath})

    async def pause(self, torrent_hash):
        self.actions.append(("pause", torrent_hash))

    async def resume(self, torrent_hash):
        self.actions.append(("resume", torrent_hash))

    async def delete(self, torrent_hash, delete_files=False):
        self.actions.append(("delete", torrent_hash, delete_files))
        self.torrents = [t for t in self.torrents if t["hash"] != torrent_hash]

    async def delete_many(self, hashes, delete_files=False):
        self.actions.append(("delete_many", list(hashes), delete_files))
        drop = set(hashes)
        self.torrents = [t for t in self.torrents if t["hash"] not in drop]

    async def version(self):
        return "v5.0.0-fake"


class FakeSubtitleProvider:
    name = "fake"

    def __init__(self, candidates=None, content=b"1\n00:00:01,000 --> 00:00:02,000\nhello\n"):
        self._candidates = candidates or []
        self._content = content
        self.searches = []

    async def search(self, query):
        self.searches.append(query)
        return list(self._candidates)

    async def download(self, candidate):
        return self._content


def make_torrent(hash="abc", name="任务", category="tesee", progress=1.0, content_path="", state=None):
    return {
        "hash": hash, "name": name, "progress": progress,
        "progress_pct": round(progress * 100, 1), "dlspeed": 0, "upspeed": 0,
        "state": state or ("uploading" if progress >= 1 else "downloading"),
        "state_label": "做种中" if progress >= 1 else "下载中",
        "category": category, "save_path": "/downloads",
        "content_path": content_path, "size": 100, "eta": 0,
        "completed": progress >= 1, "is_tesee": category == "tesee",
    }


def discover_item(title="示例电影", tmdb_id="100", media_type="movie", source="tmdb"):
    return DiscoverItem(
        source=source, media_type=media_type, title=title, tmdb_id=tmdb_id,
        year="2024", poster_path="/p.jpg", poster_url="https://image.tmdb.org/t/p/w342/p.jpg",
        vote_average=8.5, overview="简介",
    )


def subtitle_candidate(file_id="1", language="zh-cn", season=1, episode=2, release="Show.S01E02"):
    return SubtitleCandidate(
        provider="fake", file_id=file_id, language=language, release=release,
        feature_title="示例剧", season=season, episode=episode,
        download_count=100, file_name=f"{release}.srt",
    )
