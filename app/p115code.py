"""115 秒传码：``name|size|sha1|preid`` 的生成与批量解析。

生成侧把文件名中的 ``|`` 与换行替换为 ``_`` 以免破坏字段分隔；
解析侧逐行容忍 ``115://`` 前缀、无 preid 的三段式与字段间多余空格，
校验失败的行原样收集到错误列表（不抛异常），空行跳过。
"""

from __future__ import annotations

import re

_HEX40 = re.compile(r"^[0-9a-fA-F]{40}$")
_LINK_PREFIX = "115://"


def make_code(name, size, sha1, preid) -> str:
    """生成秒传码 ``name|size|SHA1|PREID``（hash 大写）。"""
    safe_name = (
        str(name).replace("|", "_").replace("\r", "_").replace("\n", "_").strip()
    )
    return f"{safe_name}|{int(size)}|{str(sha1).upper()}|{str(preid).upper()}"


def make_link(name, size, sha1, preid) -> str:
    """生成 ``115://`` 形式的秒传链接。"""
    return _LINK_PREFIX + make_code(name, size, sha1, preid)


def parse_codes(text) -> tuple[list[dict], list[str]]:
    """逐行解析秒传码文本，返回 ``(成功列表, 错误行列表)``。

    成功项为 ``{"name", "size", "sha1", "preid"}``（size 为 int，hash 大写，
    无 preid 时 preid 为空串）。支持四段式、``115://`` 前缀与三段式
    （无 preid）；sha1/preid 须为 40 位 hex，size 须为非负整数，
    文件名不能为空。错误列表保留原行文本。
    """
    ok: list[dict] = []
    errors: list[str] = []
    for line in str(text or "").splitlines():
        stripped = line.strip()
        if not stripped:
            continue
        body = stripped
        if body.lower().startswith(_LINK_PREFIX):
            body = body[len(_LINK_PREFIX) :].strip()
        parts = [part.strip() for part in body.split("|")]
        if len(parts) not in (3, 4):
            errors.append(line)
            continue
        name, size_text, sha1 = parts[0], parts[1], parts[2]
        preid = parts[3] if len(parts) == 4 else ""
        if not name or not _HEX40.match(sha1):
            errors.append(line)
            continue
        if preid and not _HEX40.match(preid):
            errors.append(line)
            continue
        if not re.fullmatch(r"\+?\d+", size_text):
            errors.append(line)
            continue
        size = int(size_text)
        ok.append(
            {
                "name": name,
                "size": size,
                "sha1": sha1.upper(),
                "preid": preid.upper(),
            }
        )
    return ok, errors
