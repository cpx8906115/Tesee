"""STRM 解析与路径映射。

- Emby 条目 Path / MediaSources[].Path 以 ``.strm`` 结尾时为 STRM 条目；
  读取 STRM 文件首行得源地址：可能是 FUSE 绝对路径（如
  ``/CloudNAS/115open/媒体/x.mkv``）、http(s) 直链或本地路径。
- 映射规则（服务器配置 ``mappings_json``）：每条
  ``{"from": "/CloudNAS/115open/", "to": "", "drive": "115"}``，
  源路径命中 ``from`` 前缀时，云盘路径 = ``to`` + 剩余部分，
  网盘类型取 ``drive``（``115`` / ``guangya``）。
  与 Redia 的 filepath_mapping 对应（Redia 的 ``115open/`` 别名前缀
  在本实现中等价于 drive=115、to=""）。
"""

from __future__ import annotations

import json
from dataclasses import dataclass
from pathlib import Path

DRIVES = ("115", "guangya")


@dataclass
class MappingRule:
    from_prefix: str
    to_prefix: str
    drive: str


@dataclass
class MappedPath:
    drive: str
    cloud_path: str


def parse_mappings(raw: str | list | None) -> list[MappingRule]:
    """解析 mappings_json；非法条目跳过。"""
    data: object = raw
    if isinstance(raw, str):
        try:
            data = json.loads(raw) if raw.strip() else []
        except (TypeError, ValueError):
            data = []
    rules: list[MappingRule] = []
    if isinstance(data, list):
        for item in data:
            if not isinstance(item, dict):
                continue
            from_prefix = str(item.get("from") or "")
            drive = str(item.get("drive") or "")
            if not from_prefix or drive not in DRIVES:
                continue
            rules.append(MappingRule(
                from_prefix=from_prefix,
                to_prefix=str(item.get("to") or ""),
                drive=drive,
            ))
    return rules


def default_mappings() -> list[dict]:
    """默认路径映射：CD2 挂载形态与媒体库 /media 形态都覆盖。

    - ``/CloudNAS/115open/`` -> 115 根；``/media/115open/`` 同。
    - ``/CloudNAS/光鸭云盘/`` -> 光鸭 API 根（media/来自：分享…）；
      ``/media/光鸭云盘/`` 是光鸭 media 文件夹的挂载别名，
      映射时补 ``media/`` 前缀；``/CloudNAS/光鸭云盘/媒体/``
      为历史中文名形态，同样归一到 ``media/``。
    """
    return [
        {"from": "/CloudNAS/115open/", "to": "", "drive": "115"},
        {"from": "/media/115open/", "to": "", "drive": "115"},
        {"from": "/CloudNAS/光鸭云盘/媒体/", "to": "media/", "drive": "guangya"},
        {"from": "/CloudNAS/光鸭云盘/", "to": "", "drive": "guangya"},
        {"from": "/media/光鸭云盘/", "to": "media/", "drive": "guangya"},
    ]


def is_strm_path(path: str) -> bool:
    return str(path or "").strip().lower().endswith(".strm")


def read_strm_source(strm_path: str) -> str:
    """读 STRM 文件首个非空行；读不到返回空串。"""
    try:
        text = Path(strm_path).read_text(encoding="utf-8", errors="ignore")
    except OSError:
        return ""
    for line in text.splitlines():
        stripped = line.strip()
        if stripped:
            return stripped
    return ""


def is_http_url(value: str) -> bool:
    return str(value or "").strip().lower().startswith(("http://", "https://"))


def map_source_path(source_path: str, rules: list[MappingRule]) -> MappedPath | None:
    """源路径按规则映射为 (网盘, 云盘路径)；最长前缀优先；无命中返回 None。"""
    source = str(source_path or "").strip().replace("\\", "/")
    if not source:
        return None
    best: MappingRule | None = None
    for rule in rules:
        prefix = rule.from_prefix.replace("\\", "/")
        if source.startswith(prefix):
            if best is None or len(prefix) > len(best.from_prefix.replace("\\", "/")):
                best = rule
    if best is None:
        return None
    prefix = best.from_prefix.replace("\\", "/")
    rest = source[len(prefix):].lstrip("/")
    cloud_path = (best.to_prefix.replace("\\", "/") + rest).strip("/")
    if not cloud_path:
        return None
    return MappedPath(drive=best.drive, cloud_path=cloud_path)
