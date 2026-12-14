"""仪表盘海报区左滑加载更多回归。"""
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


def test_dashboard_poster_wall_swipe_load_more():
    dashboard = (ROOT / "app/templates/dashboard.html").read_text(encoding="utf-8")
    css = (ROOT / "app/static/app.css").read_text(encoding="utf-8")
    assert "data-poster-wall" in dashboard
    assert "/media/api/recent?start=" in dashboard
    assert "nearEnd" in dashboard and 'addEventListener("scroll"' in dashboard
    assert 'addEventListener("wheel"' in dashboard  # 桌面滚轮横滚
    assert "wall.scrollLeft = 0" in dashboard  # 首列不被裁切
    assert "scroll-padding-inline: 2px" in css
    assert "overscroll-behavior-x: contain" in css
