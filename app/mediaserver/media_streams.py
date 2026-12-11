"""真实媒体流工具：文件名兜底解析与 ffprobe 输出转换。

流数组统一为 Emby DTO 风格（Type/Codec/Index/Width/Height/BitRate/
Channels/...），供 dto.media_source 直接使用。真实流来源优先级：
Emby 导入 / ffprobe 探测（落 ms_media_streams）> 文件名解析 > 占位。
"""

from __future__ import annotations

import re
from fractions import Fraction
from functools import lru_cache
from pathlib import Path
from typing import Any

_VIDEO_CODECS = (
    (r"hevc|h\.?265|x265", "hevc"),
    (r"avc|h\.?264|x264", "h264"),
    (r"av1", "av1"),
    (r"vp9", "vp9"),
    (r"vc-?1", "vc1"),
    (r"mpeg-?4|divx|xvid", "mpeg4"),
    (r"mpeg-?2", "mpeg2video"),
)
_AUDIO_CODECS = (
    (r"truehd|true-hd", "truehd"),
    (r"dts-?hd|dts:x|dtsx", "dts"),
    (r"dts", "dts"),
    (r"eac3|e-ac-?3|ddp|dolby\s*digital\s*plus", "eac3"),
    (r"ac3|ac-?3|dolby\s*digital", "ac3"),
    (r"aac", "aac"),
    (r"flac", "flac"),
    (r"opus", "opus"),
    (r"mp3", "mp3"),
    (r"pcm|lpcm", "pcm"),
)
_RESOLUTIONS = (
    (r"2160p|4k|uhd", 3840, 2160, "4K"),
    (r"1440p|2k|qhd", 2560, 1440, "1440p"),
    (r"1080p|fhd", 1920, 1080, "1080p"),
    (r"720p", 1280, 720, "720p"),
    (r"576p", 1024, 576, "576p"),
    (r"480p", 854, 480, "480p"),
)
_CHANNELS = (
    (r"7\.1", 8, "7.1"),
    (r"5\.1", 6, "5.1"),
    (r"2\.0|stereo", 2, "stereo"),
    (r"1\.0|mono", 1, "mono"),
)


def _token_search(pattern: str, text: str) -> bool:
    return re.search(
        rf"(?<![a-z0-9]){pattern}(?![a-z0-9])", text, re.IGNORECASE) is not None


def _filename_text(item: dict) -> str:
    parts = []
    for key in ("source_path", "path"):
        raw = str(item.get(key) or "")
        if raw:
            parts.append(Path(raw.split("?")[0]).name)
    return " ".join(parts).lower()


def parse_filename_streams(item: dict) -> list[dict]:
    """从文件名解析媒体流兜底（分辨率/编码/声道/HDR 标记）。

    解析不到的字段不写；完全解析不到时返回 h264/aac 占位两流，
    与历史行为一致。DisplayTitle 供播放器直接展示（如 1080p HEVC）。
    结果按文件名文本缓存（调用方会改写流字典，故返回副本）。
    """
    return [dict(s) for s in _parse_filename_streams_text(
        _filename_text(item))]


@lru_cache(maxsize=8192)
def _parse_filename_streams_text(text: str) -> list[dict]:
    width = height = 0
    res_label = ""
    dim = re.search(r"(?<![0-9])(\d{3,4})x(\d{3,4})(?![0-9])", text)
    if dim:
        width, height = int(dim.group(1)), int(dim.group(2))
        res_label = f"{height}p" if height else ""
    else:
        for pattern, w, h, label in _RESOLUTIONS:
            if _token_search(pattern, text):
                width, height, res_label = w, h, label
                break
    video_codec = ""
    for pattern, codec in _VIDEO_CODECS:
        if _token_search(pattern, text):
            video_codec = codec
            break
    audio_codec = ""
    for pattern, codec in _AUDIO_CODECS:
        if _token_search(pattern, text):
            audio_codec = codec
            break
    channels = 0
    layout = ""
    for pattern, count, name in _CHANNELS:
        if _token_search(pattern, text):
            channels, layout = count, name
            break
    hdr_label = ""
    video_range = ""
    if _token_search(r"dolby\s*vision|dovi|dv", text):
        hdr_label, video_range = "Dolby Vision", "DolbyVision"
    elif _token_search(r"hdr10\+|hdr10plus", text):
        hdr_label, video_range = "HDR10+", "HDR10"
    elif _token_search(r"hdr10|hdr", text):
        hdr_label, video_range = "HDR10", "HDR10"
    elif _token_search(r"hlg", text):
        hdr_label, video_range = "HLG", "HLG"

    video: dict[str, Any] = {
        "Type": "Video", "Codec": video_codec or "h264",
        "Index": 0, "IsDefault": True,
    }
    if width and height:
        video["Width"] = width
        video["Height"] = height
    if video_range:
        video["VideoRangeType"] = video_range
    title_parts = [p for p in (
        res_label, (video_codec or "h264").upper(), hdr_label) if p]
    video["DisplayTitle"] = " ".join(title_parts)

    audio: dict[str, Any] = {
        "Type": "Audio", "Codec": audio_codec or "aac",
        "Index": 1, "IsDefault": True,
    }
    if channels:
        audio["Channels"] = channels
        audio["ChannelLayout"] = layout
    audio_title = (audio_codec or "aac").upper()
    if layout:
        audio_title = f"{audio_title} {layout}"
    audio["DisplayTitle"] = audio_title
    return [video, audio]


def _to_int(value: Any) -> int:
    try:
        return int(float(value))
    except (TypeError, ValueError):
        return 0


def _to_float(value: Any) -> float:
    try:
        return float(value)
    except (TypeError, ValueError):
        return 0.0


def _frame_rate(value: Any) -> float:
    text = str(value or "").strip()
    if not text or text in ("0/0", "0"):
        return 0.0
    try:
        return float(Fraction(text))
    except (TypeError, ValueError, ZeroDivisionError):
        return _to_float(text)


def _video_display_title(stream: dict) -> str:
    parts = []
    height = _to_int(stream.get("Height"))
    width = _to_int(stream.get("Width"))
    if width >= 3800 or height >= 2100:
        parts.append("4K")
    elif height:
        parts.append(f"{height}p")
    codec = str(stream.get("Codec") or "").upper()
    if codec:
        parts.append(codec)
    video_range = str(stream.get("VideoRangeType") or "")
    if video_range == "DolbyVision":
        parts.append("Dolby Vision")
    elif video_range:
        parts.append(video_range)
    return " ".join(parts)


def _audio_display_title(stream: dict) -> str:
    codec = str(stream.get("Codec") or "").upper()
    layout = str(stream.get("ChannelLayout") or "")
    language = str(stream.get("Language") or "")
    parts = [p for p in (codec, layout, language) if p]
    return " ".join(parts)


def streams_from_ffprobe(payload: Any) -> dict:
    """ffprobe -show_streams -show_format JSON -> 媒体信息 dict。

    返回 {streams, size_bytes, container, bitrate, duration_ticks}；
    无有效流时 streams 为空列表（调用方按失败处理）。
    """
    result: dict[str, Any] = {
        "streams": [], "size_bytes": None, "container": "",
        "bitrate": None, "duration_ticks": 0,
    }
    if not isinstance(payload, dict):
        return result
    streams: list[dict] = []
    type_map = {"video": "Video", "audio": "Audio", "subtitle": "Subtitle"}
    for raw in payload.get("streams") or []:
        if not isinstance(raw, dict):
            continue
        stream_type = type_map.get(str(raw.get("codec_type") or "").lower())
        if stream_type is None:
            continue
        if stream_type == "Video" and _to_int(
                (raw.get("disposition") or {}).get("attached_pic")):
            continue  # 封面图流不是视频轨
        tags = raw.get("tags") or {}
        disposition = raw.get("disposition") or {}
        stream: dict[str, Any] = {
            "Type": stream_type,
            "Codec": str(raw.get("codec_name") or "").lower(),
            "Index": _to_int(raw.get("index")),
            "IsDefault": bool(_to_int(disposition.get("default"))),
            "IsForced": bool(_to_int(disposition.get("forced"))),
            "IsExternal": False,
        }
        language = str(tags.get("language") or "").strip()
        if language and language.lower() != "und":
            stream["Language"] = language
        title = str(tags.get("title") or "").strip()
        if title:
            stream["Title"] = title
        profile = str(raw.get("profile") or "").strip()
        if profile and profile.lower() != "unknown":
            stream["Profile"] = profile
        bit_rate = _to_int(raw.get("bit_rate"))
        if bit_rate > 0:
            stream["BitRate"] = bit_rate
        if stream_type == "Video":
            width, height = _to_int(raw.get("width")), _to_int(raw.get("height"))
            if width > 0:
                stream["Width"] = width
            if height > 0:
                stream["Height"] = height
            aspect = str(raw.get("display_aspect_ratio") or "").strip()
            if aspect and aspect != "N/A":
                stream["AspectRatio"] = aspect
            rate = _frame_rate(raw.get("avg_frame_rate")) or _frame_rate(
                raw.get("r_frame_rate"))
            if rate > 0:
                stream["AverageFrameRate"] = round(rate, 3)
            bit_depth = _to_int(raw.get("bits_per_raw_sample")) or _to_int(
                raw.get("bits_per_coded_sample"))
            if bit_depth <= 0:
                match = re.search(
                    r"p(\d+)", str(raw.get("pix_fmt") or "").lower())
                bit_depth = int(match.group(1)) if match else 0
            if bit_depth > 0:
                stream["BitDepth"] = bit_depth
            transfer = str(raw.get("color_transfer") or "").lower()
            side_data = raw.get("side_data_list") or []
            has_dovi = any(
                "dolby vision" in str(
                    (sd or {}).get("side_data_type") or "").lower()
                or "dovi" in str(
                    (sd or {}).get("side_data_type") or "").lower()
                for sd in side_data if isinstance(sd, dict))
            if has_dovi:
                stream["VideoRangeType"] = "DolbyVision"
            elif transfer == "smpte2084":
                stream["VideoRangeType"] = "HDR10"
            elif transfer == "arib-std-b67":
                stream["VideoRangeType"] = "HLG"
            stream["DisplayTitle"] = _video_display_title(stream)
        elif stream_type == "Audio":
            channels = _to_int(raw.get("channels"))
            if channels > 0:
                stream["Channels"] = channels
            layout = str(raw.get("channel_layout") or "").strip()
            if layout:
                stream["ChannelLayout"] = layout
            sample_rate = _to_int(raw.get("sample_rate"))
            if sample_rate > 0:
                stream["SampleRate"] = sample_rate
            stream["DisplayTitle"] = _audio_display_title(stream)
        streams.append(stream)
    if streams and not any(s.get("IsDefault") for s in streams):
        for stream in streams:
            if stream["Type"] in ("Video", "Audio"):
                stream["IsDefault"] = True
    fmt = payload.get("format") or {}
    if isinstance(fmt, dict):
        size = _to_int(fmt.get("size"))
        if size > 0:
            result["size_bytes"] = size
        bitrate = _to_int(fmt.get("bit_rate"))
        if bitrate > 0:
            result["bitrate"] = bitrate
        format_name = str(fmt.get("format_name") or "").split(",")[0].strip()
        if format_name:
            result["container"] = {
                "matroska": "mkv", "mov": "mp4", "mpegts": "ts",
            }.get(format_name.lower(), format_name.lower())
        duration = _to_float(fmt.get("duration"))
        if duration > 0:
            result["duration_ticks"] = int(duration * 10_000_000)
    if result["bitrate"] is None and streams:
        total = sum(_to_int(s.get("BitRate")) for s in streams)
        if total > 0:
            result["bitrate"] = total
    result["streams"] = streams
    return result
