import asyncio

import httpx

from app.ai import AIClient


def _run(coro):
    return asyncio.run(coro)


def _client(handler):
    transport = httpx.MockTransport(handler)
    return httpx.AsyncClient(transport=transport)


def _chat_response(content: str):
    return {"choices": [{"message": {"role": "assistant", "content": content}}]}


def _make_ai(handler):
    client = _client(handler)
    return AIClient("https://example.invalid/v1", "fake-model", "fake-key", client=client), client


def test_parse_pure_json():
    def handler(request: httpx.Request) -> httpx.Response:
        assert str(request.url) == "https://example.invalid/v1/chat/completions"
        assert request.headers.get("authorization") == "Bearer fake-key"
        return httpx.Response(
            200,
            json=_chat_response(
                '{"type": "tv", "title": "示例动画", "original_title": "Example Animation", '
                '"year": 2023, "season": 1, "episode": 107, "resolution": "2160p", '
                '"source": "WEB-DL", "release_group": null}'
            ),
        )

    async def main():
        ai, client = _make_ai(handler)
        result = await ai.parse("ExampleAnimation.EP107.2160p.WEB-DL.H.265.mkv")
        await client.aclose()
        return result

    result = _run(main())
    assert result is not None
    assert result["type"] == "tv"
    assert result["title"] == "示例动画"
    assert result["year"] == 2023
    assert result["season"] == 1
    assert result["episode"] == 107


def test_parse_markdown_wrapped_json():
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            200,
            json=_chat_response(
                '```json\n{"type": "movie", "title": "致命弯道：重启版", "year": "2021", '
                '"season": null, "episode": null}\n```'
            ),
        )

    async def main():
        ai, client = _make_ai(handler)
        result = await ai.parse("Wrong.Turn.2021.mkv")
        await client.aclose()
        return result

    result = _run(main())
    assert result is not None
    assert result["type"] == "movie"
    assert result["year"] == 2021  # 字符串年份被强制转 int
    assert result["season"] is None


def test_parse_json_with_noise_around():
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            200,
            json=_chat_response('解析结果如下：{"title": "仙逆", "episode": 170} 希望有帮助'),
        )

    async def main():
        ai, client = _make_ai(handler)
        result = await ai.parse("仙逆 S01E170.mkv")
        await client.aclose()
        return result

    result = _run(main())
    assert result is not None
    assert result["title"] == "仙逆"
    assert result["episode"] == 170


def test_parse_garbage_returns_none():
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, json=_chat_response("我无法解析这个文件名。"))

    async def main():
        ai, client = _make_ai(handler)
        result = await ai.parse("????.mkv")
        await client.aclose()
        return result

    assert _run(main()) is None


def test_parse_http_500_returns_none():
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(500, json={"error": "internal"})

    async def main():
        ai, client = _make_ai(handler)
        result = await ai.parse("仙逆 S01E01.mkv")
        await client.aclose()
        return result

    assert _run(main()) is None


def test_parse_network_error_returns_none():
    def handler(request: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("boom", request=request)

    async def main():
        ai, client = _make_ai(handler)
        result = await ai.parse("仙逆 S01E01.mkv")
        await client.aclose()
        return result

    assert _run(main()) is None


def test_parse_missing_key_returns_none_without_request():
    called = {"n": 0}

    def handler(request: httpx.Request) -> httpx.Response:
        called["n"] += 1
        return httpx.Response(200, json=_chat_response("{}"))

    async def main():
        client = _client(handler)
        ai = AIClient("https://example.invalid/v1", "fake-model", "", client=client)
        result = await ai.parse("仙逆 S01E01.mkv")
        await client.aclose()
        return result

    assert _run(main()) is None
    assert called["n"] == 0
