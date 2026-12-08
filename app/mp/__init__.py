"""MoviePilot 同类功能（云盘路线适配版）：发现 / 字幕 / 下载 / 缺集 / 助手。

子模块：
- ``common``：设置读取与通用小工具
- ``models``：mp_* 表与仓储函数
- ``subs_service``：订阅创建服务（复用 tesee.models.create_sub）
- ``emby``：Emby API 客户端（复用 emby_url/emby_api_key 设置）
- ``discover``：TMDB/豆瓣榜单发现
- ``subtitles``：字幕扫描/匹配/补全（OpenSubtitles 已实现，射手网占位）
- ``qbittorrent``：qBittorrent WebUI API 客户端
- ``downloads``：下载联动服务（tesee 分类写操作限定 + 完成自动归档）
- ``library_scan``：全库缺集扫描
- ``assistant``：AI 助手（工具白名单硬编码，写工具需页面二次确认）
- ``runtime``：后台调度线程（字幕每日补全 / 下载完成监控）
- ``web``：FastAPI 页面层（/mp/*）
"""

from . import models  # noqa: F401
