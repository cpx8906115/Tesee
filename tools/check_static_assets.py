#!/usr/bin/env python3
"""静态二进制资产校验：图标必须是真 PNG（魔数 + IHDR 尺寸 + IEND）。

背景：eos 部署时 icon-180/512 曾被写成 base64 文本冒充 PNG，favicon/
PWA/侧栏 Logo 裂图且被 immutable 缓存一年。构建/部署前跑本脚本，
任一图标不是真 PNG 或尺寸不符即非零退出，阻断发布。

用法：python3 tools/check_static_assets.py [--fix] [static 目录]
--fix：图标若是 base64 文本（文本渠道分发所致）先解码还原为真 PNG 再校验，
供 Docker 构建期使用；无 --fix 时 base64 文本仍判失败。
默认校验仓库内 app/static（Docker builder 内为 /app/app/static）。
"""
import base64
import struct
import sys
from pathlib import Path

PNG_MAGIC = b"\x89PNG\r\n\x1a\n"
EXPECTED = {"icon-180.png": (180, 180), "icon-512.png": (512, 512)}


def check_png(path: Path, expected: tuple[int, int]) -> str:
    data = path.read_bytes()
    if not data.startswith(PNG_MAGIC):
        return f"{path}: 不是真 PNG（魔数不符，疑似 base64 文本）"
    if len(data) < 33 or data[12:16] != b"IHDR":
        return f"{path}: PNG 缺 IHDR"
    width, height = struct.unpack(">II", data[16:24])
    if (width, height) != expected:
        return f"{path}: PNG 尺寸 {width}x{height} != 期望 {expected[0]}x{expected[1]}"
    if b"IEND" not in data[-32:]:
        return f"{path}: PNG 缺 IEND（文件截断）"
    return ""


def fix_base64_icons(static_dir: Path) -> None:
    for path in sorted(static_dir.glob("*.png")):
        data = path.read_bytes()
        if data.startswith(PNG_MAGIC):
            continue
        try:
            decoded = base64.b64decode(data, validate=False)
        except Exception:
            continue
        if decoded.startswith(PNG_MAGIC):
            path.write_bytes(decoded)
            print(f"check_static_assets: {path} base64 文本已解码为真 PNG")


def main(argv: list[str]) -> int:
    args = [a for a in argv[1:] if a != "--fix"]
    if args:
        static_dir = Path(args[0])
    else:
        static_dir = Path(__file__).resolve().parent.parent / "app" / "static"
    if "--fix" in argv[1:]:
        fix_base64_icons(static_dir)
    errors = []
    for name, expected in EXPECTED.items():
        path = static_dir / name
        if not path.is_file():
            errors.append(f"{path}: 图标文件缺失")
            continue
        err = check_png(path, expected)
        if err:
            errors.append(err)
    # static 下其余 .png 一并验魔数，防同类损坏混入
    for path in sorted(static_dir.glob("*.png")):
        if path.name not in EXPECTED and not path.read_bytes().startswith(PNG_MAGIC):
            errors.append(f"{path}: 不是真 PNG（魔数不符）")
    if errors:
        for err in errors:
            print(f"check_static_assets: {err}", file=sys.stderr)
        return 1
    print(f"check_static_assets: OK ({static_dir})")
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
