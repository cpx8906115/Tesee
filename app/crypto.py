"""凭据加密：Fernet 对称加密，密钥存 ``<data_dir>/secret.key``（0600）。

存储格式：``enc:<fernet-token>``。settings 表里的敏感值一律以该格式落库。

纪律：
- 密钥与明文凭据永不打印、永不进日志。
- 解密失败只抛不含原文的异常。
"""

from __future__ import annotations

import os
from pathlib import Path

from cryptography.fernet import Fernet, InvalidToken

ENC_PREFIX = "enc:"


class CredentialCipher:
    """基于数据目录密钥文件的凭据加解密器。

    首次使用时在 ``data_dir/secret.key`` 生成新密钥（权限 0600）；
    密钥文件已存在则复用。密钥丢失意味着已加密凭据不可恢复（需重新填写）。
    """

    def __init__(self, data_dir: str | Path) -> None:
        self.data_dir = Path(data_dir)
        self.key_path = self.data_dir / "secret.key"
        self._fernet = Fernet(self._load_or_create_key())

    # -- 密钥管理 ------------------------------------------------------
    def _load_or_create_key(self) -> bytes:
        self.data_dir.mkdir(parents=True, exist_ok=True)
        if self.key_path.exists():
            key = self.key_path.read_bytes().strip()
            if key:
                try:
                    os.chmod(self.key_path, 0o600)
                except OSError:
                    pass
                return key
        key = Fernet.generate_key()
        # O_EXCL 避免并发下两个进程各写一把密钥。
        try:
            fd = os.open(self.key_path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        except FileExistsError:
            return self.key_path.read_bytes().strip()
        with os.fdopen(fd, "wb") as fh:
            fh.write(key)
        try:
            os.chmod(self.key_path, 0o600)
        except OSError:
            pass
        return key

    # -- 值加解密 ------------------------------------------------------
    @staticmethod
    def is_encrypted(value: str | None) -> bool:
        """判断字符串是否为 ``enc:`` 前缀的密文。"""
        return bool(value) and isinstance(value, str) and value.startswith(ENC_PREFIX)

    def encrypt_value(self, value: str | None) -> str:
        """加密单个凭据值，返回 ``enc:...``；空值原样返回 ``""``。"""
        if not value:
            return ""
        token = self._fernet.encrypt(value.encode("utf-8"))
        return ENC_PREFIX + token.decode("ascii")

    def decrypt_value(self, value: str | None) -> str:
        """解密单个凭据值。

        - ``None`` / ``""`` -> ``""``
        - 无 ``enc:`` 前缀的明文 -> 原样返回（兼容迁移期的明文存量，
          调用方应在下次写入时加密）
        - 密文损坏/密钥不符 -> 抛 ``ValueError``（消息不含原文）
        """
        if not value:
            return ""
        if not self.is_encrypted(value):
            return value
        token = value[len(ENC_PREFIX):].encode("ascii")
        try:
            return self._fernet.decrypt(token).decode("utf-8")
        except (InvalidToken, ValueError, UnicodeDecodeError) as exc:
            raise ValueError("凭据解密失败（密钥不匹配或数据损坏）") from exc

    def try_decrypt_value(self, value: str | None) -> str:
        """解密失败时返回 ``""`` 的宽松版本（设置页展示「是否已配置」时用）。"""
        try:
            return self.decrypt_value(value)
        except ValueError:
            return ""
