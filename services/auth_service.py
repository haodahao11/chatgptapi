from __future__ import annotations

import hashlib
import hmac
import secrets
import uuid
from datetime import datetime, timezone
from threading import Lock
from time import monotonic
from typing import Literal

from services.config import config
from services.key_cipher import decrypt_key, encrypt_key
from services.storage.base import (
    StorageBackend,
    StorageMutation,
    StorageRevisionConflictError,
)
from services.storage.user_key_concurrency_repository import UserKeyConcurrencyRepository

AuthRole = Literal["admin", "user"]
_CAS_ATTEMPTS = 4
_AUTH_SNAPSHOT_REFRESH_INTERVAL_SECONDS = 5.0
_AUTH_SNAPSHOT_MAX_STALE_SECONDS = 30.0


def _now_iso() -> str:
    return datetime.now(timezone.utc).isoformat()


def _hash_key(value: str) -> str:
    return hashlib.sha256(value.encode("utf-8")).hexdigest()


class AuthService:
    def __init__(self, storage: StorageBackend):
        self.storage = storage
        self._lock = Lock()
        self._snapshot_refresh_lock = Lock()
        self._items: list[dict[str, object]] = []
        self._revision: str | None = None
        self._last_used_flush_at: dict[str, datetime] = {}
        self._concurrency_repository = UserKeyConcurrencyRepository(getattr(self.storage, "database_url", None))
        self._last_snapshot_refresh_attempt_at = 0.0
        self._last_snapshot_refresh_success_at = 0.0
        self._reload_locked(suppress_errors=True)

    @staticmethod
    def _clean(value: object) -> str:
        return str(value or "").strip()

    @staticmethod
    def _nonnegative_int(value: object) -> int:
        try:
            return max(0, int(value or 0))
        except (TypeError, ValueError):
            return 0

    @staticmethod
    def _default_name(role: object) -> str:
        return "管理员密钥" if str(role or "").strip().lower() == "admin" else "普通用户"

    def _normalize_item(self, raw: object) -> dict[str, object] | None:
        if not isinstance(raw, dict):
            return None
        role = self._clean(raw.get("role")).lower()
        if role not in {"admin", "user"}:
            return None
        key_hash = self._clean(raw.get("key_hash"))
        if not key_hash:
            return None
        key_encrypted = self._clean(raw.get("key_encrypted")) or None
        item_id = self._clean(raw.get("id"))
        if not item_id:
            return None
        name = self._clean(raw.get("name")) or self._default_name(role)
        created_at = self._clean(raw.get("created_at")) or _now_iso()
        last_used_at = self._clean(raw.get("last_used_at")) or None
        return {
            "id": item_id,
            "name": name,
            "role": role,
            "key_hash": key_hash,
            "key_encrypted": key_encrypted,
            "enabled": bool(raw.get("enabled", True)),
            "allow_chat": bool(raw.get("allow_chat", True)),
            "allow_image": bool(raw.get("allow_image", True)),
            "chat_limit": self._nonnegative_int(raw.get("chat_limit", 0)),
            "image_limit": self._nonnegative_int(raw.get("image_limit", 0)),
            "chat_used": self._nonnegative_int(raw.get("chat_used", 0)),
            "image_used": self._nonnegative_int(raw.get("image_used", 0)),
            "concurrency_limit": self._nonnegative_int(raw.get("concurrency_limit", 0)),
            "created_at": created_at,
            "last_used_at": last_used_at,
        }

    def _load_snapshot(self) -> tuple[list[dict[str, object]], str]:
        snapshot = self.storage.load_auth_keys_snapshot()
        items = snapshot.items if isinstance(snapshot.items, list) else []
        normalized = [
            normalized_item
            for item in items
            if (normalized_item := self._normalize_item(item)) is not None
        ]
        return normalized, snapshot.revision

    def _reload_locked(self, *, suppress_errors: bool = False) -> bool:
        try:
            items, revision = self._load_snapshot()
        except Exception:
            if suppress_errors:
                return False
            raise
        self._items = items
        self._revision = revision
        refreshed_at = monotonic()
        self._last_snapshot_refresh_attempt_at = refreshed_at
        self._last_snapshot_refresh_success_at = refreshed_at
        return True

    def _snapshot_is_usable(self, now: float | None = None) -> bool:
        checked_at = monotonic() if now is None else now
        return (
            self._last_snapshot_refresh_success_at > 0
            and checked_at - self._last_snapshot_refresh_success_at
            <= _AUTH_SNAPSHOT_MAX_STALE_SECONDS
        )

    def _refresh_snapshot_if_due(self) -> bool:
        now = monotonic()
        if (
            now - self._last_snapshot_refresh_attempt_at
            < _AUTH_SNAPSHOT_REFRESH_INTERVAL_SECONDS
        ):
            return self._snapshot_is_usable(now)
        if not self._snapshot_refresh_lock.acquire(blocking=False):
            return self._snapshot_is_usable(now)
        try:
            now = monotonic()
            if (
                now - self._last_snapshot_refresh_attempt_at
                < _AUTH_SNAPSHOT_REFRESH_INTERVAL_SECONDS
            ):
                return self._snapshot_is_usable(now)
            self._last_snapshot_refresh_attempt_at = now
            with self._lock:
                expected_local_revision = self._revision
            try:
                items, revision = self._load_snapshot()
            except Exception:
                return self._snapshot_is_usable()
            with self._lock:
                if self._revision != expected_local_revision:
                    return self._snapshot_is_usable()
                self._items = items
                self._revision = revision
                self._last_snapshot_refresh_success_at = monotonic()
                active_ids = {self._clean(item.get("id")) for item in items}
                self._last_used_flush_at = {
                    item_id: flushed_at
                    for item_id, flushed_at in self._last_used_flush_at.items()
                    if item_id in active_ids
                }
                return True
        finally:
            self._snapshot_refresh_lock.release()

    def _set_cached_item_locked(self, item: dict[str, object], revision: str) -> None:
        item_id = self._clean(item.get("id"))
        self._items = [
            current
            for current in self._items
            if self._clean(current.get("id")) != item_id
        ]
        self._items.append(item)
        self._revision = revision

    def _delete_cached_item_locked(self, item_id: str, revision: str) -> None:
        self._items = [
            item
            for item in self._items
            if self._clean(item.get("id")) != item_id
        ]
        self._revision = revision

    def _find_item_index_locked(
        self,
        item_id: str,
        *,
        role: AuthRole | None = None,
    ) -> int | None:
        for index, item in enumerate(self._items):
            if self._clean(item.get("id")) != item_id:
                continue
            if role is not None and item.get("role") != role:
                return None
            return index
        return None

    def _find_hash_index_locked(self, candidate_hash: str) -> int | None:
        for index, item in enumerate(self._items):
            if not bool(item.get("enabled", True)):
                continue
            stored_hash = self._clean(item.get("key_hash"))
            if stored_hash and hmac.compare_digest(stored_hash, candidate_hash):
                return index
        return None

    @staticmethod
    def _public_item(item: dict[str, object], *, reveal_key: bool = False) -> dict[str, object]:
        result: dict[str, object] = {
            "id": item.get("id"),
            "name": item.get("name"),
            "role": item.get("role"),
            "enabled": bool(item.get("enabled", True)),
            "allow_chat": bool(item.get("allow_chat", True)),
            "allow_image": bool(item.get("allow_image", True)),
            "chat_limit": AuthService._nonnegative_int(item.get("chat_limit", 0)),
            "image_limit": AuthService._nonnegative_int(item.get("image_limit", 0)),
            "chat_used": AuthService._nonnegative_int(item.get("chat_used", 0)),
            "image_used": AuthService._nonnegative_int(item.get("image_used", 0)),
            "concurrency_limit": AuthService._nonnegative_int(item.get("concurrency_limit", 0)),
            "created_at": item.get("created_at"),
            "last_used_at": item.get("last_used_at"),
        }
        if reveal_key:
            encrypted = AuthService._clean(item.get("key_encrypted"))
            if encrypted:
                try:
                    result["key_value"] = decrypt_key(encrypted)
                except Exception:
                    result["key_value"] = ""
            else:
                result["key_value"] = ""
        return result

    def list_keys(self, role: AuthRole | None = None, *, keyword: str = "", reveal_key: bool = False) -> list[dict[str, object]]:
        query = self._clean(keyword).lower()
        with self._lock:
            self._reload_locked(suppress_errors=True)
            items = [item for item in self._items if role is None or item.get("role") == role]
            if query:
                matched = []
                for item in items:
                    fields = [item.get("name"), item.get("id"), item.get("key_hash")]
                    encrypted = self._clean(item.get("key_encrypted"))
                    if encrypted:
                        try:
                            fields.append(decrypt_key(encrypted))
                        except Exception:
                            pass
                    if any(query in self._clean(field).lower() for field in fields):
                        matched.append(item)
                items = matched
            return [self._public_item(item, reveal_key=reveal_key) for item in items]

    def _has_key_hash_locked(self, key_hash: str, *, exclude_id: str = "") -> bool:
        for item in self._items:
            item_id = self._clean(item.get("id"))
            if exclude_id and item_id == exclude_id:
                continue
            stored_hash = self._clean(item.get("key_hash"))
            if stored_hash and hmac.compare_digest(stored_hash, key_hash):
                return True
        return False

    def _build_key_hash_locked(self, raw_key: str, *, exclude_id: str = "") -> str:
        candidate = self._clean(raw_key)
        if not candidate:
            raise ValueError("请输入新的专用密钥")
        admin_key = self._clean(config.auth_key)
        if admin_key and hmac.compare_digest(candidate, admin_key):
            raise ValueError("这个密钥和管理员密钥冲突了，请换一个新的密钥")
        key_hash = _hash_key(candidate)
        if self._has_key_hash_locked(key_hash, exclude_id=exclude_id):
            raise ValueError("这个专用密钥已经存在，请换一个新的密钥")
        return key_hash

    def _has_name_locked(self, name: str, *, role: AuthRole | None = None, exclude_id: str = "") -> bool:
        candidate = self._clean(name)
        if not candidate:
            return False
        for item in self._items:
            item_id = self._clean(item.get("id"))
            if exclude_id and item_id == exclude_id:
                continue
            if role is not None and item.get("role") != role:
                continue
            if self._clean(item.get("name")) == candidate:
                return True
        return False

    def _build_default_name_locked(self, role: AuthRole, *, exclude_id: str = "") -> str:
        base_name = self._default_name(role)
        if not self._has_name_locked(base_name, role=role, exclude_id=exclude_id):
            return base_name
        suffix = 2
        while True:
            candidate = f"{base_name} {suffix}"
            if not self._has_name_locked(candidate, role=role, exclude_id=exclude_id):
                return candidate
            suffix += 1

    def _build_name_locked(self, name: str, *, role: AuthRole, exclude_id: str = "") -> str:
        candidate = self._clean(name)
        if not candidate:
            return self._build_default_name_locked(role, exclude_id=exclude_id)
        if self._has_name_locked(candidate, role=role, exclude_id=exclude_id):
            raise ValueError("这个名称已经在使用中了，换一个更容易区分的名称吧")
        return candidate

    def _build_user_item_locked(
        self,
        *,
        name: str = "",
        allow_chat: bool = True,
        allow_image: bool = True,
        chat_limit: int = 0,
        image_limit: int = 0,
        concurrency_limit: int = 0,
    ) -> tuple[dict[str, object], str]:
        normalized_name = self._build_name_locked(name, role="user")
        while True:
            raw_key = f"sk-{secrets.token_urlsafe(24)}"
            try:
                key_hash = self._build_key_hash_locked(raw_key)
                break
            except ValueError:
                continue
        existing_ids = {self._clean(item.get("id")) for item in self._items}
        while True:
            item_id = uuid.uuid4().hex[:12]
            if item_id not in existing_ids:
                break
        if normalized_name == self._default_name("user"):
            display_name = raw_key[:12] + "..."
        else:
            display_name = normalized_name
        item = {
            "id": item_id,
            "name": display_name,
            "role": "user",
            "key_hash": key_hash,
            "key_encrypted": encrypt_key(raw_key),
            "enabled": True,
            "allow_chat": bool(allow_chat),
            "allow_image": bool(allow_image),
            "chat_limit": max(0, int(chat_limit)),
            "image_limit": max(0, int(image_limit)),
            "chat_used": 0,
            "image_used": 0,
            "concurrency_limit": max(0, int(concurrency_limit)),
            "created_at": _now_iso(),
            "last_used_at": None,
        }
        return item, raw_key

    def create_keys(
        self,
        *,
        role: AuthRole,
        name: str = "",
        count: int = 1,
        allow_chat: bool = True,
        allow_image: bool = True,
        chat_limit: int = 0,
        image_limit: int = 0,
        concurrency_limit: int = 0,
    ) -> tuple[list[dict[str, object]], list[str]]:
        if role != "user":
            raise ValueError("批量创建仅支持普通用户密钥")
        total = max(1, min(int(count or 1), 100))
        with self._lock:
            for attempt in range(_CAS_ATTEMPTS):
                self._reload_locked()
                items: list[dict[str, object]] = []
                raw_keys: list[str] = []
                for index in range(total):
                    base_name = name if name else self._default_name("user")
                    item_name = base_name if len(base_name) > 0 and total == 1 else (f"{base_name} {index + 1}" if name else "")
                    item, raw_key = self._build_user_item_locked(
                        name=item_name,
                        allow_chat=allow_chat,
                        allow_image=allow_image,
                        chat_limit=chat_limit,
                        image_limit=image_limit,
                        concurrency_limit=concurrency_limit,
                    )
                    items.append(item)
                    raw_keys.append(raw_key)
                try:
                    result = self.storage.mutate_auth_keys(
                        StorageMutation(
                            upserts=tuple(items),
                            expected_revision=self._revision,
                        )
                    )
                except StorageRevisionConflictError:
                    if attempt + 1 >= _CAS_ATTEMPTS:
                        raise
                    continue
                for item in items:
                    self._set_cached_item_locked(item, result.revision)
                return [self._public_item(item) for item in items], raw_keys
        raise RuntimeError("auth key mutation retry exhausted")

    def create_key(self, *, role: AuthRole, name: str = "") -> tuple[dict[str, object], str]:
        items, raw_keys = self.create_keys(role=role, name=name, count=1)
        return items[0], raw_keys[0]

    def _apply_updates_locked(self, item: dict[str, object], updates: dict[str, object], *, exclude_id: str = "") -> dict[str, object]:
        next_item = dict(item)
        next_role = "admin" if str(next_item.get("role") or "").strip().lower() == "admin" else "user"
        if "name" in updates and updates.get("name") is not None:
            next_item["name"] = self._build_name_locked(
                str(updates.get("name") or ""), role=next_role, exclude_id=exclude_id,
            )
        if "enabled" in updates and updates.get("enabled") is not None:
            next_item["enabled"] = bool(updates.get("enabled"))
        if "key" in updates and updates.get("key") is not None:
            next_key = str(updates.get("key") or "").strip()
            next_item["key_hash"] = self._build_key_hash_locked(next_key, exclude_id=exclude_id)
            next_item["key_encrypted"] = encrypt_key(next_key)
        for field in ("allow_chat", "allow_image"):
            if field in updates and updates.get(field) is not None:
                next_item[field] = bool(updates.get(field))
        for field in ("chat_limit", "image_limit", "chat_used", "image_used", "concurrency_limit"):
            if field in updates and updates.get(field) is not None:
                next_item[field] = self._nonnegative_int(updates.get(field))
        return next_item

    def update_key(
        self,
        key_id: str,
        updates: dict[str, object],
        *,
        role: AuthRole | None = None,
    ) -> dict[str, object] | None:
        normalized_id = self._clean(key_id)
        if not normalized_id:
            return None
        with self._lock:
            for attempt in range(_CAS_ATTEMPTS):
                self._reload_locked()
                index = self._find_item_index_locked(normalized_id, role=role)
                if index is None:
                    return None
                next_item = self._apply_updates_locked(self._items[index], updates, exclude_id=normalized_id)
                try:
                    result = self.storage.mutate_auth_keys(
                        StorageMutation(upserts=(next_item,), expected_revision=self._revision)
                    )
                except StorageRevisionConflictError:
                    if attempt + 1 >= _CAS_ATTEMPTS:
                        raise
                    continue
                self._set_cached_item_locked(next_item, result.revision)
                return self._public_item(next_item)
        return None

    def batch_update_keys(
        self,
        *,
        ids: list[str],
        all_users: bool,
        updates: dict[str, object],
    ) -> list[dict[str, object]]:
        normalized_ids = [self._clean(value) for value in ids if self._clean(value)]
        with self._lock:
            for attempt in range(_CAS_ATTEMPTS):
                self._reload_locked()
                targets = [
                    index for index, item in enumerate(self._items)
                    if item.get("role") == "user"
                    and (all_users or self._clean(item.get("id")) in normalized_ids)
                ]
                if not targets:
                    return []
                next_items = [self._apply_updates_locked(self._items[index], updates, exclude_id=self._clean(self._items[index].get("id"))) for index in targets]
                try:
                    result = self.storage.mutate_auth_keys(
                        StorageMutation(upserts=tuple(next_items), expected_revision=self._revision)
                    )
                except StorageRevisionConflictError:
                    if attempt + 1 >= _CAS_ATTEMPTS:
                        raise
                    continue
                for item in next_items:
                    self._set_cached_item_locked(item, result.revision)
                return [self._public_item(item) for item in next_items]
        return []

    def delete_key(self, key_id: str, *, role: AuthRole | None = None) -> bool:
        return bool(self.batch_delete_keys(ids=[key_id], all_users=False, role=role))

    def batch_delete_keys(
        self,
        *,
        ids: list[str],
        all_users: bool,
        role: AuthRole | None = None,
    ) -> list[str]:
        normalized_ids = [self._clean(value) for value in ids if self._clean(value)]
        with self._lock:
            for attempt in range(_CAS_ATTEMPTS):
                self._reload_locked()
                targets = [
                    self._clean(item.get("id")) for item in self._items
                    if (role is None or item.get("role") == role)
                    and item.get("role") == "user"
                    and (all_users or self._clean(item.get("id")) in normalized_ids)
                ]
                targets = [value for value in targets if value]
                if not targets:
                    return []
                try:
                    result = self.storage.mutate_auth_keys(
                        StorageMutation(delete_keys=tuple(targets), expected_revision=self._revision)
                    )
                except StorageRevisionConflictError:
                    if attempt + 1 >= _CAS_ATTEMPTS:
                        raise
                    continue
                for item_id in targets:
                    self._delete_cached_item_locked(item_id, result.revision)
                    self._last_used_flush_at.pop(item_id, None)
                return targets
        return []

    def authenticate(self, raw_key: str) -> dict[str, object] | None:
        candidate = self._clean(raw_key)
        if not candidate:
            return None
        candidate_hash = _hash_key(candidate)
        if not self._refresh_snapshot_if_due():
            return None
        with self._lock:
            now = datetime.now(timezone.utc)
            for attempt in range(_CAS_ATTEMPTS):
                index = self._find_hash_index_locked(candidate_hash)
                if index is None:
                    return None
                next_item = dict(self._items[index])
                next_item["last_used_at"] = now.isoformat()
                item_id = self._clean(next_item.get("id"))
                last_flush_at = self._last_used_flush_at.get(item_id)
                if last_flush_at is not None and (now - last_flush_at).total_seconds() < 60:
                    self._items[index] = next_item
                    return self._public_item(next_item)
                if self._revision is None:
                    self._items[index] = next_item
                    return self._public_item(next_item)
                try:
                    result = self.storage.mutate_auth_keys(
                        StorageMutation(
                            upserts=(next_item,),
                            expected_revision=self._revision,
                        )
                    )
                except StorageRevisionConflictError:
                    try:
                        self._reload_locked()
                    except Exception:
                        return None
                    refreshed_index = self._find_hash_index_locked(candidate_hash)
                    if refreshed_index is None:
                        return None
                    if attempt + 1 >= _CAS_ATTEMPTS:
                        validated_item = dict(self._items[refreshed_index])
                        validated_item["last_used_at"] = now.isoformat()
                        self._items[refreshed_index] = validated_item
                        return self._public_item(validated_item)
                    continue
                except Exception:
                    self._items[index] = next_item
                    return self._public_item(next_item)
                self._set_cached_item_locked(next_item, result.revision)
                self._last_used_flush_at[item_id] = now
                return self._public_item(next_item)
        return None

    class AccessDenied(RuntimeError):
        def __init__(self, code: str, message: str):
            self.code = code
            self.message = message
            super().__init__(message)

    @staticmethod
    def _identity_is_admin(identity: dict[str, object]) -> bool:
        return bool(identity.get("is_admin")) or str(identity.get("role") or "") == "admin" or str(identity.get("id") or "") == "admin"

    def _find_identity_index_locked(self, identity: dict[str, object]) -> int | None:
        item_id = self._clean(identity.get("id"))
        if not item_id:
            return None
        return self._find_item_index_locked(item_id)

    def check_access(self, identity: dict[str, object], kind: str) -> dict[str, object]:
        """检查权限与剩余额度；管理员主密钥绕过。kind: chat/image。"""
        if self._identity_is_admin(identity):
            return identity
        if not self._refresh_snapshot_if_due():
            raise self.AccessDenied("auth_unavailable", "密钥状态暂不可用，请稍后重试")
        with self._lock:
            index = self._find_identity_index_locked(identity)
            if index is None:
                raise self.AccessDenied("key_invalid", "密钥无效或已失效，请重新登录")
            item = self._items[index]
            if not bool(item.get("enabled", True)):
                raise self.AccessDenied("key_disabled", "密钥已禁用")
            allow_field = "allow_chat" if kind == "chat" else "allow_image"
            if not bool(item.get(allow_field, True)):
                label = "对话" if kind == "chat" else "画图"
                raise self.AccessDenied(f"{kind}_not_allowed", f"当前密钥不支持{label}")
            limit = self._nonnegative_int(item.get(f"{kind}_limit", 0))
            used = self._nonnegative_int(item.get(f"{kind}_used", 0))
            if limit > 0 and used >= limit:
                label = "对话" if kind == "chat" else "画图"
                raise self.AccessDenied("quota_exhausted", f"{label}额度已用完")
            return self._public_item(item)

    def consume_success(self, identity: dict[str, object], kind: str, units: int = 1) -> None:
        """按成功结果扣减额度；管理员主密钥不计数。units 为图片张数或对话次数。"""
        if self._identity_is_admin(identity):
            return
        amount = max(0, int(units or 0))
        if amount <= 0:
            return
        with self._lock:
            for attempt in range(_CAS_ATTEMPTS):
                self._reload_locked(suppress_errors=True)
                index = self._find_identity_index_locked(identity)
                if index is None:
                    return
                item = dict(self._items[index])
                field = "chat_used" if kind == "chat" else "image_used"
                item[field] = self._nonnegative_int(item.get(field, 0)) + amount
                try:
                    result = self.storage.mutate_auth_keys(
                        StorageMutation(upserts=(item,), expected_revision=self._revision)
                    )
                except StorageRevisionConflictError:
                    if attempt + 1 >= _CAS_ATTEMPTS:
                        return
                    continue
                self._set_cached_item_locked(item, result.revision)
                return

    def acquire_concurrency(self, identity: dict[str, object]) -> str | None:
        """返回并发令牌（key_id）；超限返回 None。管理员绕过。并发计数共享于 Application Database。"""
        if self._identity_is_admin(identity):
            return ""
        if not self._refresh_snapshot_if_due():
            return None
        with self._lock:
            index = self._find_identity_index_locked(identity)
            if index is None:
                return None
            item = self._items[index]
            limit = self._nonnegative_int(item.get("concurrency_limit", 0))
            key_id = self._clean(item.get("id"))
        if limit <= 0 or not key_id:
            return ""
        if not self._concurrency_repository.acquire(key_id, limit):
            return None
        return key_id

    def release_concurrency(self, token: str) -> None:
        if not token or token == "":
            return
        self._concurrency_repository.release(token)


auth_service = AuthService(config.get_storage_backend())
