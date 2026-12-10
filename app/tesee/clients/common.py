"""客户端层共享类型与工具：候选资源、转存结果、限速、大小/分辨率解析。

所有资源站/网盘客户端都把站点私有结构归一成这里的 dataclass，
引擎层只面对这些类型，不感知站点细节。

纪律：``raw`` 里可能含站点返回的会话相关字段，落日志前必须过
:func:`redact_secrets` 或只取需要的字段，绝不整包打印。
"""

from __future__ import annotations

import asyncio
import re
import time
import unicodedata
from dataclasses import dataclass, field

from ..errors import ClientError  # noqa: F401  (再导出，方便客户端统一引用)


# ----------------------------------------------------------------------
# 数据类型
# ----------------------------------------------------------------------
@dataclass
class ResourceCandidate:
    """一条待评估的资源候选（来自资源站搜索或雷达命中）。"""

    source: str
    slug: str
    title: str
    media_type: str = ""
    tmdb_id: str = ""
    year: str = ""
    episode_range: str = ""
    res: str = ""
    size_bytes: int = 0
    size_text: str = ""
    uploader: str = ""
    pan_type: str = ""
    points: int = 0
    link: str = ""
    access_code: str = ""
    resource_id: str = ""
    ticket: str = ""
    needs_unlock: bool = False
    raw: dict = field(default_factory=dict)

    @property
    def is_free(self) -> bool:
        """是否免费（0 积分且无需解锁）。"""
        return self.points <= 0 and not self.needs_unlock

    def dedupe_key(self) -> tuple[str, str]:
        """去重键：(来源, slug 或链接)。"""
        return (self.source, self.slug or self.link)


@dataclass
class UnlockResult:
    """解锁（花积分换分享链接）的结果。"""

    link: str
    pan_type: str
    points_before: int | None = None
    points_after: int | None = None
    status: str = "ok"


@dataclass
class FileEntry:
    """网盘目录中的一个条目（转存前后核对用）。"""

    id: str
    name: str
    size: int = 0
    is_dir: bool = False
    parent_id: str = ""
    # 修改时间（秒级 epoch；接口未提供时为 0.0）。增量扫描/归档稳定性
    # 判断用，不保证各网盘都有值。
    modified: float = 0.0
    raw: dict = field(default_factory=dict)


@dataclass
class TransferResult:
    """一次分享转存（或离线添加）的结果。

    ``status`` 取值示例：``ok`` / ``failed`` / ``exists`` /
    ``needs_login`` / ``needs_manual`` / ``invalid_link`` / ``pending``。
    """

    ok: bool
    status: str
    detail: str = ""
    error: str = ""
    target_dir: str = ""
    landed_names: list = field(default_factory=list)


@dataclass
class QRSession:
    """扫码登录会话。``status``：waiting/scanned/confirmed/expired/failed。"""

    session_id: str
    qr_content: str
    status: str = "waiting"
    message: str = ""
    expires_at: float = 0.0
    extra: dict = field(default_factory=dict)


@dataclass
class AccountStatus:
    """客户端账号/登录态状态（设置页与仪表盘展示）。"""

    ok: bool
    configured: bool
    message: str = ""
    needs_login: bool = False
    needs_manual: bool = False


# ----------------------------------------------------------------------
# 限速
# ----------------------------------------------------------------------
#: 请求优先级：播放通道（直链解析/登录校验等起播路径）优先于批处理
#: 通道（扫描/归档/回填）。数值越小越优先。
PRIORITY_PLAYBACK = 0
PRIORITY_BATCH = 1


class PrioritySerialGate:
    """串行 + 双通道优先级的请求门（播放插队、批处理不饿死、总量封顶）。

    语义：
    - 同一时刻至多一个请求在执行（串行，风控口径与旧串行锁一致）；
    - 等待者按优先级放行：播放通道优先于批处理通道，同通道 FIFO；
    - 防饿死：批处理等待 ≥ ``batch_max_wait`` 秒、或其等待期间播放
      通道已被放行 ≥ ``batch_max_burst`` 次时，该批处理请求升级为
      最高优先（老化），保证批处理持续有进展；
    - 间隔：请求开始时刻与上次开始时刻的间距按本请求通道取
      （播放 ``playback_interval``、批处理 ``batch_interval``）；
    - 总量封顶：任意 ``window`` 秒窗口内请求开始数 ≤
      ``ceil(window / batch_interval) + burst``，播放插队只改变顺序、
      不突破批处理口径的总请求率（仅允许小额突发额度）。

    事件循环感知：同一实例被不同事件循环共用时自动重建同步状态
    （与 RateLimiter / 光鸭客户端锁的既有处理一致）。
    """

    def __init__(
        self,
        batch_interval: float = 0.35,
        playback_interval: float = 0.1,
        *,
        batch_max_wait: float = 2.0,
        batch_max_burst: int = 4,
        window: float = 10.0,
        burst: int = 4,
    ) -> None:
        self.batch_interval = max(0.0, float(batch_interval))
        self.playback_interval = max(0.0, float(playback_interval))
        self.batch_max_wait = max(0.0, float(batch_max_wait))
        self.batch_max_burst = max(1, int(batch_max_burst))
        self.window = max(0.0, float(window))
        self.burst = max(0, int(burst))
        self._loop: asyncio.AbstractEventLoop | None = None
        self._cond: asyncio.Condition | None = None
        self._busy = False
        self._seq = 0
        # 等待票据：(priority, seq, enqueued_at, playback_grants_at_enqueue)
        self._waiters: list[tuple[int, int, float, int]] = []
        self._playback_grants = 0
        self._last_start = 0.0
        self._starts: list[float] = []

    # -- 内部 -------------------------------------------------------------
    def _ensure_loop(self) -> asyncio.Condition:
        loop = asyncio.get_running_loop()
        if self._cond is None or self._loop is not loop:
            self._loop = loop
            self._cond = asyncio.Condition()
            self._busy = False
            self._waiters = []
        return self._cond

    def _window_cap(self) -> int:
        if self.window <= 0 or self.batch_interval <= 0:
            return 0  # 0 = 不封顶
        import math

        return math.ceil(self.window / self.batch_interval) + self.burst

    def _spacing_wait(self, priority: int, now: float) -> float:
        """距可开始执行的等待秒数（间隔 + 窗口封顶取大）。"""
        interval = (self.playback_interval if priority == PRIORITY_PLAYBACK
                    else self.batch_interval)
        wait = 0.0
        if self._last_start > 0 and interval > 0:
            wait = max(wait, self._last_start + interval - now)
        cap = self._window_cap()
        if cap > 0:
            cutoff = now - self.window
            recent = [t for t in self._starts if t > cutoff]
            self._starts = recent
            if len(recent) >= cap:
                wait = max(wait, recent[0] + self.window - now)
        return wait

    def _chosen(self, now: float) -> tuple[int, int, float, int] | None:
        """选下一个放行的票据：老化批处理 > 播放 > 批处理（各 FIFO）。"""
        if not self._waiters:
            return None
        boosted = [
            w for w in self._waiters
            if w[0] == PRIORITY_BATCH and (
                now - w[2] >= self.batch_max_wait
                or self._playback_grants - w[3] >= self.batch_max_burst
            )
        ]
        if boosted:
            return min(boosted, key=lambda w: w[1])
        playback = [w for w in self._waiters if w[0] == PRIORITY_PLAYBACK]
        if playback:
            return min(playback, key=lambda w: w[1])
        return min(self._waiters, key=lambda w: w[1])

    async def acquire(self, priority: int = PRIORITY_BATCH) -> None:
        """等待放行并占用执行槽（含间隔等待）；须与 release 配对。"""
        cond = self._ensure_loop()
        priority = (PRIORITY_PLAYBACK if int(priority) == PRIORITY_PLAYBACK
                    else PRIORITY_BATCH)
        async with cond:
            self._seq += 1
            ticket = (priority, self._seq, time.monotonic(),
                      self._playback_grants)
            self._waiters.append(ticket)
            try:
                while True:
                    now = time.monotonic()
                    if not self._busy and self._chosen(now) is ticket:
                        wait = self._spacing_wait(priority, now)
                        if wait <= 1e-6:
                            break
                        # 间隔未到：释放条件锁睡一小段再复查（期间
                        # 更高优先票据可改选，但间隔按本票据通道计，
                        # 复查时重新选票保证播放仍可插队）。
                        try:
                            await asyncio.wait_for(
                                cond.wait(), timeout=min(wait, 0.05))
                        except asyncio.TimeoutError:
                            pass
                        continue
                    try:
                        await asyncio.wait_for(cond.wait(), timeout=0.05)
                    except asyncio.TimeoutError:
                        pass
            except BaseException:
                if ticket in self._waiters:
                    self._waiters.remove(ticket)
                cond.notify_all()
                raise
            self._waiters.remove(ticket)
            self._busy = True
            if priority == PRIORITY_PLAYBACK:
                self._playback_grants += 1
            now = time.monotonic()
            self._last_start = now
            self._starts.append(now)

    async def release(self) -> None:
        cond = self._ensure_loop()
        async with cond:
            self._busy = False
            cond.notify_all()

    async def run(self, coro_factory, priority: int = PRIORITY_BATCH):
        """占用执行槽运行 ``coro_factory()`` 并返回其结果。"""
        await self.acquire(priority)
        try:
            return await coro_factory()
        finally:
            await self.release()


class RateLimiter:
    """异步最小间隔限速器：两次 ``acquire`` 之间至少间隔 ``min_interval`` 秒。

    用法::

        limiter = RateLimiter(3.0)
        await limiter.acquire()
        resp = await client.get(...)

    也可 ``async with limiter:``。同步代码用 :meth:`wait_sync`。
    """

    def __init__(self, min_interval: float = 3.0) -> None:
        self.min_interval = max(0.0, float(min_interval))
        self._last: float = 0.0
        self._lock: asyncio.Lock | None = None
        self._lock_loop: asyncio.AbstractEventLoop | None = None

    def _get_lock(self) -> asyncio.Lock:
        loop = asyncio.get_running_loop()
        if self._lock is None or self._lock_loop is not loop:
            self._lock = asyncio.Lock()
            self._lock_loop = loop
        return self._lock

    async def acquire(self) -> None:
        """等待到允许发起下一次请求的时刻，并占用该时刻。"""
        if self.min_interval <= 0:
            return
        async with self._get_lock():
            now = time.monotonic()
            wait = self._last + self.min_interval - now
            if wait > 0:
                await asyncio.sleep(wait)
                now = time.monotonic()
            self._last = now

    async def __aenter__(self) -> "RateLimiter":
        await self.acquire()
        return self

    async def __aexit__(self, *exc: object) -> None:
        return None

    def wait_sync(self) -> None:
        """同步版等待（非 async 客户端用）。"""
        if self.min_interval <= 0:
            return
        now = time.monotonic()
        wait = self._last + self.min_interval - now
        if wait > 0:
            time.sleep(wait)
            now = time.monotonic()
        self._last = now


# ----------------------------------------------------------------------
# 大小 / 分辨率 / 标题归一
# ----------------------------------------------------------------------
_SIZE_RE = re.compile(
    r"(\d+(?:\.\d+)?)\s*([KMGTPE]?I?B?|字节)?",
    re.IGNORECASE,
)
_SIZE_UNITS = {
    "": 1,
    "B": 1,
    "字节": 1,
    "K": 1024,
    "KB": 1024,
    "KIB": 1024,
    "M": 1024**2,
    "MB": 1024**2,
    "MIB": 1024**2,
    "G": 1024**3,
    "GB": 1024**3,
    "GIB": 1024**3,
    "T": 1024**4,
    "TB": 1024**4,
    "TIB": 1024**4,
    "P": 1024**5,
    "PB": 1024**5,
    "PIB": 1024**5,
    "E": 1024**6,
    "EB": 1024**6,
    "EIB": 1024**6,
}


def parse_size_to_bytes(text: str | int | float | None) -> int:
    """把 ``"1.5GB"`` / ``"500 MB"`` / ``"2GiB"`` / 纯数字解析成字节数。

    单位按 1024 进制（与资源站标注习惯一致）；无法解析返回 0。
    文本中取第一个“数字+单位”组合，如 ``"约 1.2GB"`` -> 1.2GiB。
    """
    if text is None:
        return 0
    if isinstance(text, (int, float)):
        return int(text)
    cleaned = str(text).replace(",", "").strip()
    if not cleaned:
        return 0
    match = _SIZE_RE.search(cleaned)
    if not match:
        return 0
    try:
        number = float(match.group(1))
    except ValueError:
        return 0
    unit = (match.group(2) or "").upper()
    return int(number * _SIZE_UNITS.get(unit, 1))


def resolution_rank(text: str | None) -> int:
    """分辨率排名（数值越大越清晰）：8K=4320、4K=2160、1080p=1080…

    未知返回 0。识别 ``2160p`` / ``4K`` / ``UHD`` / ``1080P`` /
    ``720p`` / ``蓝光``（按 1080）等常见写法。
    """
    if not text:
        return 0
    lowered = str(text).lower()
    match = re.search(r"(\d{3,4})\s*[pi]\b", lowered)
    if match:
        return int(match.group(1))
    if "8k" in lowered:
        return 4320
    if "4k" in lowered or "uhd" in lowered or "2160" in lowered:
        return 2160
    if "2k" in lowered or "1440" in lowered:
        return 1440
    if "1080" in lowered or "蓝光" in lowered or "bluray" in lowered or "blu-ray" in lowered:
        return 1080
    if "720" in lowered:
        return 720
    if "480" in lowered:
        return 480
    if "360" in lowered:
        return 360
    return 0


_PUNCT_RE = re.compile(r"[\s\-_·・:：;；,，.。!！?？'\"“”‘’()（）\[\]【】{}<>《》/\\|~～+*=&%$#@^`]+")


def normalize_title(text: str | None) -> str:
    """标题归一化（订阅/雷达标题匹配用）：NFKC、小写、去空白与标点。

    只保留字母数字与 CJK 字符本身，不删括号内文字（年份等信息保留为数字）。
    """
    if not text:
        return ""
    normalized = unicodedata.normalize("NFKC", str(text)).lower()
    normalized = _PUNCT_RE.sub("", normalized)
    return normalized.strip()


# ----------------------------------------------------------------------
# 脱敏
# ----------------------------------------------------------------------
_SECRET_PATTERNS = (
    re.compile(r"(?i)(authorization\s*[:=]\s*(?:bearer\s+)?)[^\s,;\"']+"),
    re.compile(r"(?i)((?:token|cookie|password|passwd|secret|session|api[_-]?key|refresh[_-]?token)\s*[:=]\s*)[^\s,;\"'&]+"),
    re.compile(r"(?i)(bearer\s+)[A-Za-z0-9._\-]{8,}"),
)


def redact_secrets(text: str | None) -> str:
    """把文本里形似凭据的片段替换为 ``***``（落日志前的安全网）。"""
    if not text:
        return ""
    out = str(text)
    for pattern in _SECRET_PATTERNS:
        out = pattern.sub(r"\1***", out)
    return out


def mask_secret(value: str | None) -> str:
    """有值返回 ``********``，无值返回 ``""``（展示“是否已配置”用）。"""
    return "********" if value else ""
