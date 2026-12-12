"""密码哈希统一实现（argon2 优先，pbkdf2 兜底）。

原 app.main 与 app.settings_center 各一份同格式实现，合并至此；
两处以 import 保留 hash_password/verify_password 名字供既有调用方。
"""

from __future__ import annotations

import secrets

try:
    from argon2 import PasswordHasher as _Argon2Hasher
    from argon2.exceptions import VerificationError as _Argon2VerificationError

    # 性能取舍：容器 CPU 限额较低，argon2 默认参数
    # （m=64MiB, t=3, p=4）单次验证要数秒且会长时间占满配额；
    # 改用 OWASP 认可的 argon2id 最低推荐档（m=19MiB, t=2, p=1），
    # 仍满足 OWASP Password Storage Cheat Sheet 下限。
    # 旧哈希按其存储参数验证（argon2 verify 天然兼容），登录成功后
    # 经 check_needs_rehash 渐进迁移到新档。
    _ph = _Argon2Hasher(memory_cost=19456, time_cost=2, parallelism=1)
except Exception:  # pragma: no cover - argon2 未安装时走 pbkdf2 兜底
    _ph = None
    _Argon2VerificationError = Exception  # type: ignore[assignment]

_PBKDF2_ITER = 260_000


def hash_password(password: str) -> str:
    if _ph is not None:
        return _ph.hash(password)
    import hashlib

    salt = secrets.token_hex(16)
    dk = hashlib.pbkdf2_hmac("sha256", password.encode(), bytes.fromhex(salt), _PBKDF2_ITER)
    return f"pbkdf2${_PBKDF2_ITER}${salt}${dk.hex()}"


def verify_password(password: str, stored: str | None) -> bool:
    if not stored:
        return False
    try:
        if stored.startswith("$argon2"):
            if _ph is None:
                return False
            try:
                return bool(_ph.verify(stored, password))
            except _Argon2VerificationError:
                return False
            except Exception:
                return False
        if stored.startswith("pbkdf2$"):
            import hashlib
            import hmac

            _, iters, salt, hexhash = stored.split("$", 3)
            dk = hashlib.pbkdf2_hmac("sha256", password.encode(), bytes.fromhex(salt), int(iters))
            return hmac.compare_digest(dk.hex(), hexhash)
        return False
    except Exception:
        return False


def password_needs_rehash(stored: str | None) -> bool:
    """存储哈希参数高于当前档（或为 pbkdf2 兜底格式）时建议迁移。"""
    if not stored or _ph is None:
        return False
    if stored.startswith("pbkdf2$"):
        return True
    if stored.startswith("$argon2"):
        try:
            return bool(_ph.check_needs_rehash(stored))
        except Exception:
            return False
    return False
