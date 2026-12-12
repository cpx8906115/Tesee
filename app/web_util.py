"""Web 层样板统一实现：模板渲染与 303 跳转（原各 web 模块各一份）。"""

from __future__ import annotations

from typing import Any
from urllib.parse import urlencode

from fastapi import Request
from fastapi.responses import RedirectResponse
from .settings_util import sget


def redirect_to(path: str, msg: str | None = None, err: str | None = None,
                *, anchor: str | None = None,
                extra: dict[str, str] | None = None) -> RedirectResponse:
    """303 跳转到 path，msg/err 进查询串；anchor 非 None 时拼 #anchor
    （空串也拼，与设置中心历史行为一致），extra 为额外查询参数。"""
    qs: dict[str, str] = dict(extra or {})
    if msg:
        qs["msg"] = msg
    if err:
        qs["err"] = err
    url = path + (("?" + urlencode(qs)) if qs else "")
    if anchor is not None:
        url += f"#{anchor}"
    return RedirectResponse(url, status_code=303)


def render_page(request: Request, name: str, status_code: int = 200, *,
                username: str | None = None,
                extra_base: dict[str, Any] | None = None,
                **ctx: Any):
    """统一模板渲染：注入 username/current_path/msg/err/ui_status。

    username 缺省从 settings 读 web_username（回落 admin）；显式传入时
    原样使用（mediaserver 面板的历史回落是空串）。extra_base 为模块级
    固定上下文（如 playback 的 result_labels），ctx 优先级最高。
    """
    templates = request.app.state.templates
    from .status import ui_status_context

    if username is None:
        username = sget(request.app.state.settings,
                        "web_username", "admin") or "admin"
    base: dict[str, Any] = {
        "username": username,
        "current_path": request.url.path,
        "msg": request.query_params.get("msg", ""),
        "err": request.query_params.get("err", ""),
        "ui_status": ui_status_context(request),
    }
    if extra_base:
        base.update(extra_base)
    base.update(ctx)
    return templates.TemplateResponse(request, name, base,
                                      status_code=status_code)
