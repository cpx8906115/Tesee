import os
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

# 授权门控默认在测试中旁路（既有功能测试不依赖授权状态）；
# tests/test_license.py 显式以 enforce 模式覆盖门控行为。
import app.license as _license_module  # noqa: E402

_license_module.DEFAULT_MODE = "off"
