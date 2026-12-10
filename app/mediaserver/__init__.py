"""Tesee 媒体服务端（Emby 协议兼容）：扫描 STRM/本地库并以 Emby
协议对外服务，替代 embyserver 容器。

模块：runtime（运行时/监听/播放解析/时长探测）、scanner（扫描器）、
emby_api（8140 Emby 协议应用）、web（网页端 JSON API）、dto（DTO
组装）、tmdb_meta（TMDB 元数据适配）、emby_import（Emby 数据迁移）。
"""

from .runtime import MediaServerRuntime, build_runtime

__all__ = ["MediaServerRuntime", "build_runtime"]
