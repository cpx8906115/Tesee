"""AI 辅助解析客户端：OpenAI 兼容 chat/completions（httpx）。

注意：千问网关（maas.qianwenaiapi.com）对 Python-urllib 返回 401，
必须用 httpx 发送请求（本模块只用 httpx）。

容错：从回复文本中提取第一个 ``{...}`` JSON 块；解析失败或任何异常
一律返回 None，绝不抛异常。
"""

from __future__ import annotations

import json
import re

import httpx

_SYSTEM_PROMPT = (
    "你是一个影视文件名解析器。用户给你一个视频文件名，你只返回一个 JSON 对象，"
    "不要输出任何解释、不要用 markdown 代码块包裹。JSON 字段："
    "type（\"tv\" 或 \"movie\"）、title（中文标题，无法确定时用原标题）、"
    "original_title（原始语言标题，没有则为 null）、year（年份整数或 null）、"
    "season（季数整数或 null）、episode（集数整数或 null）、"
    "resolution（如 \"2160p\" 或 null）、source（如 \"WEB-DL\" 或 null）、"
    "release_group（制作组或 null）。无法确定的字段填 null。"
)

_KNOWN_KEYS = (
    "type",
    "title",
    "original_title",
    "year",
    "season",
    "episode",
    "resolution",
    "source",
    "release_group",
)


def _coerce_int(value: object) -> int | None:
    if value is None:
        return None
    if isinstance(value, bool):
        return None
    if isinstance(value, int):
        return value
    if isinstance(value, float):
        return int(value)
    if isinstance(value, str):
        m = re.search(r"\d+", value)
        return int(m.group(0)) if m else None
    return None


def _normalize_result(data: dict) -> dict:
    out: dict = {}
    media_type = str(data.get("type") or "").strip().lower()
    out["type"] = media_type if media_type in ("tv", "movie") else None
    for key in ("title", "original_title", "resolution", "source", "release_group"):
        value = data.get(key)
        out[key] = str(value).strip() if value not in (None, "") else None
    for key in ("year", "season", "episode"):
        out[key] = _coerce_int(data.get(key))
    return out


def _extract_json_object(text: str) -> dict | None:
    """从文本中提取第一个 JSON 对象（容忍 markdown 包裹与前后噪声）。"""
    if not text:
        return None
    start = text.find("{")
    if start < 0:
        return None
    decoder = json.JSONDecoder()
    try:
        obj, _ = decoder.raw_decode(text[start:])
        return obj if isinstance(obj, dict) else None
    except (json.JSONDecodeError, ValueError):
        pass
    # 兜底：贪婪匹配最后一个 } 再试一次
    end = text.rfind("}")
    if end > start:
        try:
            obj = json.loads(text[start:end + 1])
            return obj if isinstance(obj, dict) else None
        except (json.JSONDecodeError, ValueError):
            return None
    return None


def _extract_content(payload: dict) -> str:
    choices = payload.get("choices") or []
    if not choices or not isinstance(choices[0], dict):
        return ""
    message = choices[0].get("message") or {}
    content = message.get("content")
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        parts = []
        for part in content:
            if isinstance(part, dict) and isinstance(part.get("text"), str):
                parts.append(part["text"])
            elif isinstance(part, str):
                parts.append(part)
        return "".join(parts)
    return ""


class AIClient:
    """OpenAI 兼容 AI 解析客户端。可注入 httpx.AsyncClient（测试用 MockTransport）。"""

    def __init__(
        self,
        base_url: str,
        model: str,
        api_key: str,
        client: httpx.AsyncClient | None = None,
    ) -> None:
        self.base_url = (base_url or "").rstrip("/")
        self.model = (model or "").strip()
        self.api_key = (api_key or "").strip()
        self._client = client

    async def parse(self, name: str) -> dict | None:
        """解析文件名，返回结构化 dict 或 None（失败不抛）。"""
        if not self.base_url or not self.model or not self.api_key:
            return None
        url = f"{self.base_url}/chat/completions"
        payload = {
            "model": self.model,
            "messages": [
                {"role": "system", "content": _SYSTEM_PROMPT},
                {"role": "user", "content": str(name or "")},
            ],
            "temperature": 0,
        }
        headers = {
            "Authorization": f"Bearer {self.api_key}",
            "Content-Type": "application/json",
        }
        try:
            if self._client is not None:
                resp = await self._client.post(url, json=payload, headers=headers)
            else:
                # 共享连接池复用连接（低频调用也不必每次握手）
                from .http_pool import get_shared_client

                client = get_shared_client("ai-parse", timeout=30.0)
                resp = await client.post(url, json=payload, headers=headers,
                                         timeout=30.0)
            if resp.status_code != 200:
                return None
            data = resp.json()
            if not isinstance(data, dict):
                return None
            content = _extract_content(data)
            parsed = _extract_json_object(content)
            if parsed is None:
                return None
            return _normalize_result(parsed)
        except Exception:
            return None
