"""115 秒传文件哈希：流式 SHA1、preid（前 128KiB 的 SHA1）与范围哈希。

- ``sha1``：全文 SHA1（大写 hex），initupload 的 ``fileid``。
- ``preid``：文件前 128KiB 内容的 SHA1（大写 hex）；文件不足 128KiB 时
  即全文 SHA1。秒传码与部分快速校验用。
- ``sha1_range``：闭区间字节的 SHA1，initupload status 7 二次验证的
  ``sign_val``（服务端给出 ``start-end`` 区间）。
"""

from __future__ import annotations

import hashlib
import os

PREID_SIZE = 131072  # 128KiB


def hash_file(path, progress_cb=None, chunk_size: int = 1024 * 1024) -> dict:
    """流式计算文件哈希，返回 ``{"sha1", "preid", "size"}``（hex 大写）。

    ``progress_cb(done_bytes, total_bytes)`` 可选，每读一块调用一次。
    只读一遍文件：全文哈希与 preid 哈希并行喂数。
    """
    total = os.path.getsize(path)
    full = hashlib.sha1()
    pre = hashlib.sha1()
    pre_left = PREID_SIZE
    done = 0
    with open(path, "rb") as fh:
        while True:
            chunk = fh.read(chunk_size)
            if not chunk:
                break
            full.update(chunk)
            if pre_left > 0:
                pre.update(chunk[:pre_left])
                pre_left -= min(pre_left, len(chunk))
            done += len(chunk)
            if progress_cb is not None:
                progress_cb(done, total)
    return {
        "sha1": full.hexdigest().upper(),
        "preid": pre.hexdigest().upper(),
        "size": total,
    }


def sha1_range(path, start: int, end_inclusive: int) -> str:
    """返回文件 ``[start, end_inclusive]`` 闭区间字节的 SHA1（大写 hex）。

    ``end_inclusive`` 超出文件末尾时钳制到最后一字节；``start`` 为负、
    ``end < start`` 或 ``start`` 已达文件末尾时抛 ``ValueError``。
    """
    start = int(start)
    end = int(end_inclusive)
    if start < 0 or end < start:
        raise ValueError("sha1_range 区间非法")
    size = os.path.getsize(path)
    if start >= size:
        raise ValueError("sha1_range 起始位置超出文件范围")
    end = min(end, size - 1)
    remaining = end - start + 1
    digest = hashlib.sha1()
    with open(path, "rb") as fh:
        fh.seek(start)
        while remaining > 0:
            chunk = fh.read(min(1024 * 1024, remaining))
            if not chunk:
                break
            digest.update(chunk)
            remaining -= len(chunk)
    return digest.hexdigest().upper()
