from __future__ import annotations

import base64
import hashlib
import hmac
import os
import secrets
import threading
from pathlib import Path


class KeyCipherError(RuntimeError):
    pass


_PROJECT_ROOT = Path(__file__).resolve().parents[1]
_SECRET_FILE = _PROJECT_ROOT / "data" / "key_encryption_secret"
_SECRET_CACHE: str | None = None
_SECRET_LOCK = threading.Lock()


def _load_or_create_secret_file() -> str:
    global _SECRET_CACHE
    if _SECRET_CACHE is not None:
        return _SECRET_CACHE
    with _SECRET_LOCK:
        if _SECRET_CACHE is not None:
            return _SECRET_CACHE
        try:
            existing = _SECRET_FILE.read_text(encoding="utf-8").strip()
        except FileNotFoundError:
            existing = ""
        if len(existing) >= 32:
            _SECRET_CACHE = existing
            return _SECRET_CACHE
        value = secrets.token_hex(32)
        _SECRET_FILE.parent.mkdir(parents=True, exist_ok=True)
        _SECRET_FILE.write_text(value, encoding="utf-8")
        try:
            os.chmod(_SECRET_FILE, 0o600)
        except OSError:
            pass
        _SECRET_CACHE = value
        return value


def _secret() -> bytes:
    value = os.getenv("CHATGPT2API_KEY_ENCRYPTION_SECRET", "").strip()
    if value:
        if len(value) < 32:
            raise KeyCipherError("CHATGPT2API_KEY_ENCRYPTION_SECRET 至少需要 32 个字符")
        return value.encode("utf-8")
    return _load_or_create_secret_file().encode("utf-8")


def _derive(secret: bytes, salt: bytes) -> bytes:
    return hashlib.sha256(b"chatgpt2api-user-key-v1\0" + salt + secret).digest()


def encrypt_key(plain: str) -> str:
    value = str(plain or "").strip()
    if not value:
        raise KeyCipherError("密钥不能为空")
    secret = _secret()
    salt = os.urandom(16)
    stream_key = _derive(secret, salt)
    data = value.encode("utf-8")
    mask = bytearray()
    counter = 0
    while len(mask) < len(data):
        mask.extend(hmac.new(stream_key, counter.to_bytes(4, "big"), hashlib.sha256).digest())
        counter += 1
    cipher = bytes(a ^ b for a, b in zip(data, mask))
    tag = hmac.new(_derive(secret, salt + b"\x01"), cipher, hashlib.sha256).digest()[:16]
    raw = b"v1\0" + salt + tag + cipher
    return base64.urlsafe_b64encode(raw).decode("ascii")


def decrypt_key(payload: str) -> str:
    value = str(payload or "").strip()
    if not value:
        raise KeyCipherError("加密密钥为空")
    secret = _secret()
    try:
        raw = base64.urlsafe_b64decode(value.encode("ascii"))
    except Exception as exc:
        raise KeyCipherError("加密密钥格式无效") from exc
    if len(raw) < 3 + 16 + 16 or not raw.startswith(b"v1\0"):
        raise KeyCipherError("加密密钥格式无效")
    salt = raw[3:19]
    tag = raw[19:35]
    cipher = raw[35:]
    expected = hmac.new(_derive(secret, salt + b"\x01"), cipher, hashlib.sha256).digest()[:16]
    if not hmac.compare_digest(tag, expected):
        raise KeyCipherError("加密密钥校验失败，请检查 CHATGPT2API_KEY_ENCRYPTION_SECRET")
    stream_key = _derive(secret, salt)
    mask = bytearray()
    counter = 0
    while len(mask) < len(cipher):
        mask.extend(hmac.new(stream_key, counter.to_bytes(4, "big"), hashlib.sha256).digest())
        counter += 1
    return bytes(a ^ b for a, b in zip(cipher, mask)).decode("utf-8")
