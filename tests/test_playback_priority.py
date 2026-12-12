"""播放优先级通道测试：插队顺序、防饿死、通道间隔、总量封顶、single-flight 合并。"""

from __future__ import annotations

import asyncio
import threading
import time

import pytest

from app.clients import p115 as p115_module
from app.clients.p115 import PRIORITY_BATCH as SYNC_BATCH
from app.clients.p115 import PRIORITY_PLAYBACK as SYNC_PLAYBACK
from app.clients.p115 import P115Client as SyncP115Client
from app.playback.cache import DirectUrlCache
from app.playback.drives.base import DirectUrl, SerialThrottle
from app.tesee.clients.common import (
    PRIORITY_BATCH,
    PRIORITY_PLAYBACK,
    PrioritySerialGate,
)


def _run(coro):
    return asyncio.run(coro)


# ---------------------------------------------------------------------------
# 异步优先级门（光鸭 / SerialThrottle 共用）
# ---------------------------------------------------------------------------
def test_gate_playback_jumps_ahead_of_batch():
    async def scenario():
        gate = PrioritySerialGate(batch_interval=0.0, playback_interval=0.0)
        order: list[str] = []
        started = asyncio.Event()
        release_first = asyncio.Event()

        async def first_batch():
            async def job():
                order.append("batch-0")
                started.set()
                await release_first.wait()
            await gate.run(job, PRIORITY_BATCH)

        async def queued_batch():
            async def job():
                order.append("batch-1")
            await gate.run(job, PRIORITY_BATCH)

        async def playback():
            async def job():
                order.append("playback")
            await gate.run(job, PRIORITY_PLAYBACK)

        t0 = asyncio.ensure_future(first_batch())
        await started.wait()
        t1 = asyncio.ensure_future(queued_batch())
        await asyncio.sleep(0.05)
        t2 = asyncio.ensure_future(playback())
        await asyncio.sleep(0.05)
        release_first.set()
        await asyncio.gather(t0, t1, t2)
        return order

    assert _run(scenario()) == ["batch-0", "playback", "batch-1"]


def test_gate_batch_not_starved_by_playback_burst():
    async def scenario():
        gate = PrioritySerialGate(
            batch_interval=0.0, playback_interval=0.0,
            batch_max_wait=60.0, batch_max_burst=3)
        order: list[str] = []
        started = asyncio.Event()
        release_first = asyncio.Event()

        async def first():
            async def job():
                order.append("first")
                started.set()
                await release_first.wait()
            await gate.run(job, PRIORITY_PLAYBACK)

        async def batch():
            async def job():
                order.append("batch")
            await gate.run(job, PRIORITY_BATCH)

        async def playback(index: int):
            async def job():
                order.append(f"pb-{index}")
            await gate.run(job, PRIORITY_PLAYBACK)

        t0 = asyncio.ensure_future(first())
        await started.wait()
        tb = asyncio.ensure_future(batch())
        await asyncio.sleep(0.03)
        tps = [asyncio.ensure_future(playback(i)) for i in range(6)]
        await asyncio.sleep(0.03)
        release_first.set()
        await asyncio.gather(t0, tb, *tps)
        return order

    order = _run(scenario())
    # batch 至多被 3 次播放放行插队（burst 上限），不会被 6 次全压
    assert order.index("batch") <= 4
    assert order[0] == "first"


def test_gate_batch_aging_by_wait_time():
    async def scenario():
        gate = PrioritySerialGate(
            batch_interval=0.0, playback_interval=0.0,
            batch_max_wait=0.1, batch_max_burst=100)
        order: list[str] = []
        started = asyncio.Event()
        release_first = asyncio.Event()

        async def first():
            async def job():
                order.append("first")
                started.set()
                await release_first.wait()
            await gate.run(job, PRIORITY_PLAYBACK)

        async def batch():
            async def job():
                order.append("batch")
            await gate.run(job, PRIORITY_BATCH)

        async def playback():
            async def job():
                order.append("playback")
            await gate.run(job, PRIORITY_PLAYBACK)

        t0 = asyncio.ensure_future(first())
        await started.wait()
        tb = asyncio.ensure_future(batch())
        await asyncio.sleep(0.2)  # batch 等待超老化阈值
        tp = asyncio.ensure_future(playback())
        await asyncio.sleep(0.03)
        release_first.set()
        await asyncio.gather(t0, tb, tp)
        return order

    assert _run(scenario()) == ["first", "batch", "playback"]


def test_gate_lane_intervals_and_window_cap():
    async def scenario():
        gate = PrioritySerialGate(
            batch_interval=0.2, playback_interval=0.02,
            window=1.0, burst=1)
        starts: list[tuple[str, float]] = []

        async def job(label: str, priority: int):
            async def _job():
                starts.append((label, time.monotonic()))
            await gate.run(_job, priority)

        t0 = time.monotonic()
        await job("batch-0", PRIORITY_BATCH)
        await job("pb-0", PRIORITY_PLAYBACK)
        await job("batch-1", PRIORITY_BATCH)
        elapsed = time.monotonic() - t0
        return starts, elapsed

    starts, elapsed = _run(scenario())
    times = {label: t for label, t in starts}
    # 播放通道间隔 0.02：pb-0 距 batch-0 应远小于批处理间隔 0.2
    assert times["pb-0"] - times["batch-0"] < 0.15
    # 批处理间隔 0.2：batch-1 距 pb-0 至少约 0.2
    assert times["batch-1"] - times["pb-0"] >= 0.15
    assert elapsed < 2.0


def test_gate_window_cap_bounds_total_rate():
    async def scenario():
        # batch_interval=0.5, window=1.0, burst=0 -> cap=2/窗口
        gate = PrioritySerialGate(
            batch_interval=0.5, playback_interval=0.0,
            window=1.0, burst=0)
        starts: list[float] = []

        async def job():
            async def _job():
                starts.append(time.monotonic())
            await gate.run(_job, PRIORITY_PLAYBACK)

        t0 = time.monotonic()
        await job()
        await job()
        await job()
        return starts, time.monotonic() - t0

    starts, elapsed = _run(scenario())
    # 第 3 个请求须等窗口滚动（约 1s），总量不突破批处理口径
    assert starts[2] - starts[0] >= 0.9
    assert elapsed < 3.0


def test_serial_throttle_priority_passthrough():
    async def scenario():
        throttle = SerialThrottle(0.0, playback_interval=0.0)
        order: list[str] = []
        started = asyncio.Event()
        release_first = asyncio.Event()

        async def first():
            async def job():
                order.append("first")
                started.set()
                await release_first.wait()
            await throttle.run(job)

        async def batch():
            async def job():
                order.append("batch")
            await throttle.run(job)

        async def playback():
            async def job():
                order.append("playback")
            await throttle.run(job, PRIORITY_PLAYBACK)

        t0 = asyncio.ensure_future(first())
        await started.wait()
        tb = asyncio.ensure_future(batch())
        await asyncio.sleep(0.03)
        tp = asyncio.ensure_future(playback())
        await asyncio.sleep(0.03)
        release_first.set()
        await asyncio.gather(t0, tb, tp)
        return order

    assert _run(scenario()) == ["first", "playback", "batch"]


# ---------------------------------------------------------------------------
# 115 同步客户端优先级门
# ---------------------------------------------------------------------------
class _OrderTransport:
    def __init__(self):
        self.calls: list[str] = []
        self.lock = threading.Lock()
        self.first_started = threading.Event()
        self.release_first = threading.Event()
        self.count = 0

    def __call__(self, method, url, headers, data=None, params=None, timeout=30):
        with self.lock:
            self.count += 1
            n = self.count
        if n == 1:
            self.first_started.set()
            self.release_first.wait(timeout=5)
        else:
            time.sleep(0.02)  # 模拟真实请求耗时，给调度留出交错窗口
        tag = (params or {}).get("tag", f"call-{n}")
        with self.lock:
            self.calls.append(str(tag))
        return 200, {}, b'{"state": true, "errno": 0, "data": {"userid": "10001"}}'


def _sync_client(transport, priority=SYNC_BATCH):
    return SyncP115Client(
        "UID=10001_1; CID=x; SEID=y; KID=z",
        transport=transport, min_interval=0.0,
        playback_min_interval=0.0, priority=priority)


def test_sync_p115_playback_jumps_queue():
    transport = _OrderTransport()
    batch_client = _sync_client(transport, SYNC_BATCH)
    playback_client = _sync_client(transport, SYNC_PLAYBACK)
    errors: list[BaseException] = []

    def call(client, tag):
        try:
            client._request_json("GET", "https://example.invalid/x",
                                 params={"tag": tag})
        except BaseException as exc:  # noqa: BLE001
            errors.append(exc)

    t0 = threading.Thread(target=call, args=(batch_client, "batch-0"))
    t0.start()
    assert transport.first_started.wait(timeout=5)
    t1 = threading.Thread(target=call, args=(batch_client, "batch-1"))
    t1.start()
    time.sleep(0.1)
    t2 = threading.Thread(target=call, args=(playback_client, "playback"))
    t2.start()
    time.sleep(0.1)
    transport.release_first.set()
    for t in (t0, t1, t2):
        t.join(timeout=10)
    assert not errors
    assert transport.calls == ["batch-0", "playback", "batch-1"]


def test_sync_p115_batch_not_starved():
    transport = _OrderTransport()
    batch_client = _sync_client(transport, SYNC_BATCH)
    playback_client = _sync_client(transport, SYNC_PLAYBACK)
    errors: list[BaseException] = []

    def call(client, tag):
        try:
            client._request_json("GET", "https://example.invalid/x",
                                 params={"tag": tag})
        except BaseException as exc:  # noqa: BLE001
            errors.append(exc)

    t0 = threading.Thread(target=call, args=(batch_client, "batch-0"))
    t0.start()
    assert transport.first_started.wait(timeout=5)
    tb = threading.Thread(target=call, args=(batch_client, "batch-1"))
    tb.start()
    time.sleep(0.05)
    threads = [
        threading.Thread(target=call, args=(playback_client, f"pb-{i}"))
        for i in range(6)
    ]
    for t in threads:
        t.start()
        time.sleep(0.02)
    transport.release_first.set()
    for t in [t0, tb, *threads]:
        t.join(timeout=15)
    assert not errors
    # batch-1 至多被 4 次播放插队（防饿死上限），不会排到最后
    assert transport.calls.index("batch-1") <= 5
    assert len(transport.calls) == 8


def test_sync_p115_playback_interval_shorter():
    class FakeClock:
        def __init__(self):
            self.now = 1000.0
            self.sleeps: list[float] = []

        def time(self):
            return self.now

        def sleep(self, seconds):
            self.sleeps.append(float(seconds))
            self.now += float(seconds)

    clock = FakeClock()
    transport = _OrderTransport()
    transport.release_first.set()
    client = SyncP115Client(
        "UID=10001_1; CID=x; SEID=y; KID=z",
        transport=transport, min_interval=0.8,
        playback_min_interval=0.15, sleeper=clock.sleep, clock=clock.time)
    client.check_login()  # 播放通道（check_login 默认播放优先）
    client.check_login()
    assert clock.sleeps == [pytest.approx(0.15)]
    clock.sleeps.clear()
    client._request_json("GET", "https://example.invalid/x",
                         priority=SYNC_BATCH)
    assert clock.sleeps == [pytest.approx(0.8)]


# ---------------------------------------------------------------------------
# 直链缓存 single-flight：预解析与 stream 同键合并
# ---------------------------------------------------------------------------
def test_cache_prefetch_and_stream_join_single_flight(tmp_path):
    from app.db import Database

    db = Database(str(tmp_path / "t.db"))
    cache = DirectUrlCache(db)
    fetch_calls = {"n": 0}
    fetch_started = asyncio.Event()
    release_fetch = asyncio.Event()

    async def fetch():
        fetch_calls["n"] += 1
        fetch_started.set()
        await release_fetch.wait()
        return DirectUrl(url="https://cdn.example/v.mkv", ttl_seconds=600)

    async def scenario():
        prefetch = asyncio.ensure_future(
            cache.get_or_fetch("115", "pc:ABC", "UA", fetch))
        await fetch_started.wait()
        stream = asyncio.ensure_future(
            cache.get_or_fetch("115", "pc:ABC", "UA", fetch))
        await asyncio.sleep(0.05)
        release_fetch.set()
        return await asyncio.gather(prefetch, stream)

    (url1, hit1), (url2, hit2) = _run(scenario())
    assert fetch_calls["n"] == 1
    assert url1 == url2 == "https://cdn.example/v.mkv"
    assert hit1 is False and hit2 is False
    # 完成后第三次直接命中缓存
    url3, hit3 = _run(cache.get_or_fetch("115", "pc:ABC", "UA", fetch))
    assert hit3 is True and url3 == url1
    assert fetch_calls["n"] == 1


def test_resolve_source_prefetch_stream_same_cache_key(tmp_path):
    """预解析与 stream 经 resolve_source_direct_url 同键合并（fetch 只跑一次）。"""
    from app.db import Database
    from app.playback.drives.base import FileRef
    from app.playback.resolve import resolve_source_direct_url

    db = Database(str(tmp_path / "t.db"))
    cache = DirectUrlCache(db)
    calls = {"resolve": 0, "direct": 0}
    started = asyncio.Event()
    release = asyncio.Event()

    class SlowDrive:
        name = "115"

        async def resolve(self, cloud_path, priority=0):
            calls["resolve"] += 1
            started.set()
            await release.wait()
            return FileRef(drive="115", cloud_path=cloud_path,
                           pickcode="PC1")

        async def direct_url(self, ref, ua="", priority=0):
            calls["direct"] += 1
            return DirectUrl(url="https://cdn.example/v.mkv",
                             ttl_seconds=600)

    drives = {"115": SlowDrive()}
    source = "/CloudNAS/115open/媒体/电影/A/A.mkv"

    async def scenario():
        prefetch = asyncio.ensure_future(resolve_source_direct_url(
            source, None, "UA", cache=cache, drives=drives))
        await started.wait()
        stream = asyncio.ensure_future(resolve_source_direct_url(
            source, None, "UA", cache=cache, drives=drives))
        await asyncio.sleep(0.05)
        release.set()
        return await asyncio.gather(prefetch, stream)

    d1, d2 = _run(scenario())
    assert d1.action == d2.action == "redirect"
    assert d1.url == d2.url == "https://cdn.example/v.mkv"
    assert calls == {"resolve": 1, "direct": 1}


def test_priority_constants_consistent():
    assert p115_module.PRIORITY_PLAYBACK == PRIORITY_PLAYBACK == 0
    assert p115_module.PRIORITY_BATCH == PRIORITY_BATCH == 1


def test_gate_and_limiter_shared_across_event_loops():
    """回归：同一门/限速器被两个事件循环并发共用不抛 bound-to-loop。

    2026-12-10 光鸭 TG 转存失败：旧实现按 loop 重建 Condition，
    跨线程竞态返回他 loop 的 cond，acquire/release 抛
    "Lock bound to a different event loop"。
    """
    from app.tesee.clients.common import RateLimiter

    gate = PrioritySerialGate(batch_interval=0.0, playback_interval=0.0)
    limiter = RateLimiter(0.01)
    errors: list[BaseException] = []
    done: list[str] = []
    lock = threading.Lock()

    async def worker(name: str, rounds: int) -> None:
        for _ in range(rounds):
            await limiter.acquire()
            await gate.acquire(PRIORITY_BATCH)
            try:
                await asyncio.sleep(0.005)
            finally:
                await gate.release()
        with lock:
            done.append(name)

    def run_loop(name: str) -> None:
        try:
            asyncio.run(worker(name, 12))
        except BaseException as exc:  # noqa: BLE001
            with lock:
                errors.append(exc)

    threads = [threading.Thread(target=run_loop, args=(f"loop-{i}",))
               for i in range(3)]
    for t in threads:
        t.start()
    for t in threads:
        t.join(timeout=30)
    assert not any(t.is_alive() for t in threads), "跨 loop 门等待死锁"
    assert errors == []
    assert sorted(done) == ["loop-0", "loop-1", "loop-2"]
