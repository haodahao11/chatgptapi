from __future__ import annotations

import hashlib
import hmac
import logging
import secrets
import uuid
from collections import OrderedDict
from datetime import date, datetime, timedelta, timezone
from threading import Lock
from time import monotonic
from typing import Literal

from sqlalchemy.exc import SQLAlchemyError

from services.config import config
from services.key_quota_recovery import UserKeyRecovery, recovery_metadata
from services.quota_settlement_retry import quota_settlement_retry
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
_SATURATED_KEY_CACHE_TTL_SECONDS = 1.0
_SATURATED_KEY_CACHE_MAX_ENTRIES = 1024
_MAX_QUOTA_RESOLUTION_RECEIPTS = 2048
logger = logging.getLogger(__name__)


def _now_iso() -> str:
    return datetime.now(timezone.utc).isoformat()


def _hash_key(value: str) -> str:
    return hashlib.sha256(value.encode("utf-8")).hexdigest()


class QuotaReservation:
    """一次跨进程可见的额度预占；结算或退回在本对象内幂等。"""

    def __init__(
        self,
        service: AuthService,
        key_id: str,
        kind: str,
        reservation_id: str,
        *,
        bypass: bool = False,
        completed: bool = False,
        units: int = 0,
    ) -> None:
        self._service = service
        self._key_id = key_id
        self._kind = kind
        self.reservation_id = reservation_id
        self._lock = Lock()
        self._resolved = bypass or completed
        self._actual_units: int | None = None
        self._policy_failure: dict | None = None
        self._last_renewed_at = monotonic()

    def settle(self, actual_units: int, *, policy_failure: dict | None = None) -> bool:
        actual = max(0, int(actual_units or 0))
        with self._lock:
            if self._resolved:
                return True
            # 一旦开始结算，后续清理只能补偿同一结果，不能误退成功用量。
            if self._actual_units is None:
                self._actual_units = actual
                self._policy_failure = dict(policy_failure) if policy_failure else None
            try:
                resolved = self._service._resolve_quota_reservation(
                    self._key_id, self.reservation_id, self._kind, self._actual_units,
                    policy_failure=self._policy_failure,
                )
            except Exception:
                logger.error("用户密钥额度预占结算失败，已尝试安排补偿")
                return False
            self._resolved = resolved
            return resolved

    def renew(self) -> None:
        with self._lock:
            if self._resolved or monotonic() - self._last_renewed_at < 60:
                return
            # 实例心跳统一维护租约，进度事件不再逐请求写入数据库。
            self._last_renewed_at = monotonic()
            self._service.quota_recovery.assert_active()

    def release(self) -> bool:
        return self.settle(0)


class AuthService:
    def __init__(self, storage: StorageBackend):
        self.storage = storage
        self._lock = Lock()
        self._snapshot_refresh_lock = Lock()
        self._saturated_key_lock = Lock()
        self._saturated_keys: OrderedDict[str, float] = OrderedDict()
        self._items: list[dict[str, object]] = []
        self._id_index: dict[str, int] = {}
        self._hash_index: dict[str, int] = {}
        self._revision: str | None = None
        self._concurrency_repository = UserKeyConcurrencyRepository(getattr(self.storage, "database_url", None))
        self.quota_recovery = UserKeyRecovery(
            self.storage, self._concurrency_repository, "_quota_reservations",
            self._resolve_quota_reservation,
        )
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

    @classmethod
    def _image_cooldown_fields(cls, raw: dict[str, object]) -> dict[str, object]:
        state = raw.get("image_cooldown_state")
        state = state if isinstance(state, dict) else {}
        return {
            "image_cooldown_enabled": bool(raw.get("image_cooldown_enabled", False)),
            "image_policy_epoch": cls._clean(raw.get("image_policy_epoch")),
            "image_cooldown_state": {
                "violations": cls._nonnegative_int(state.get("violations")),
                "blocked_until": min(253402300799, cls._nonnegative_int(state.get("blocked_until"))),
                "triggered_at": cls._clean(state.get("triggered_at")),
                "last_failure_code": cls._clean(state.get("last_failure_code")),
                "last_failure_reason": cls._clean(state.get("last_failure_reason"))[:500],
                "last_request_id": cls._clean(state.get("last_request_id")),
            },
        }

    @classmethod
    def _image_cooldown_view(cls, item: dict[str, object]) -> dict[str, object]:
        state = cls._image_cooldown_fields(item)["image_cooldown_state"]
        enabled = config.image_policy_cooldown_enabled
        until = state["blocked_until"]
        cooling = enabled and until > datetime.now(timezone.utc).timestamp()
        expired = bool(until) and not cooling
        return {
            "status": "violating" if cooling else "normal",
            "label": "违规中" if cooling else "未违规",
            "tone": "danger" if cooling else "muted",
            "violations": state["violations"] if enabled and not expired else 0,
            "blocked_until": datetime.fromtimestamp(until, timezone.utc).isoformat() if cooling else None,
            "last_failure_code": state["last_failure_code"],
            "last_failure_reason": state["last_failure_reason"],
            "last_request_id": state["last_request_id"],
            "triggered_at": state["triggered_at"] or None,
            "can_clear": enabled and (cooling or (not expired and state["violations"] > 0)),
        }

    def _check_image_cooldown_locked(self, item: dict[str, object], kind: str) -> None:
        if kind != "image" or not config.image_policy_cooldown_enabled:
            return
        state = self._image_cooldown_fields(item)["image_cooldown_state"]
        until = state["blocked_until"]
        remaining = until - datetime.now(timezone.utc).timestamp()
        if remaining > 0:
            raise self.AccessDenied(
                "image_policy_cooldown",
                f"由于连续生成不合规，将限制您调用{max(1, (int(remaining) + 59) // 60)}分钟！",
                retry_after=max(1, int(remaining) + 1),
                blocked_until=datetime.fromtimestamp(until, timezone.utc).isoformat(),
            )

    def _apply_image_policy_settlement(
        self, item: dict[str, object], reservation: dict[str, object], actual: int, request_id: str,
    ) -> None:
        # 与额度结算共享 CAS；预占被移除后无法重复累计，无需额外查询或定时解封。
        reservation_epoch = reservation.get("image_policy_epoch")
        if (reservation.get("kind") != "image" or not config.image_policy_cooldown_enabled
                or not reservation_epoch or reservation_epoch != item.get("image_policy_epoch")):
            return
        state = self._image_cooldown_fields(item)["image_cooldown_state"]
        now = int(datetime.now(timezone.utc).timestamp())
        if state["blocked_until"] > now:
            return
        if state["blocked_until"]:
            state = {}
        if actual > 0:
            state["violations"] = 0
            state["blocked_until"] = 0
        else:
            failure = reservation.get("image_policy_failure")
            if not isinstance(failure, dict):
                return
            state["violations"] = self._nonnegative_int(state.get("violations")) + 1
            state["last_failure_code"] = "content_policy_violation"
            state["last_failure_reason"] = self._clean(failure.get("reason"))[:500]
            state["last_request_id"] = self._clean(failure.get("request_id")) or request_id
            if state["violations"] >= config.image_policy_violation_threshold:
                state["triggered_at"] = _now_iso()
                state["blocked_until"] = now + config.image_policy_cooldown_minutes * 60
                # 同一批已在途请求不延长冷却，也不会在到期后重新触发。
                item["image_policy_epoch"] = uuid.uuid4().hex
        item["image_cooldown_state"] = state

    def _normalize_quota_reservations(self, value: object) -> dict[str, dict[str, object]]:
        if not isinstance(value, dict):
            return {}
        reservations: dict[str, dict[str, object]] = {}
        for raw_id, raw_reservation in value.items():
            reservation_id = self._clean(raw_id)
            if not reservation_id or not isinstance(raw_reservation, dict):
                continue
            kind = self._clean(raw_reservation.get("kind"))
            units = self._nonnegative_int(raw_reservation.get("units"))
            created_at = self._clean(raw_reservation.get("created_at"))
            if kind not in {"chat", "image"} or units <= 0 or not created_at:
                continue
            try:
                datetime.fromisoformat(created_at.replace("Z", "+00:00"))
            except ValueError:
                continue
            reservations[reservation_id] = {
                "kind": kind,
                "units": units,
                "created_at": created_at,
                **recovery_metadata(raw_reservation),
            }
        return reservations

    def _normalize_quota_resolutions(
        self, value: object
    ) -> dict[str, dict[str, object]]:
        if not isinstance(value, dict):
            return {}
        receipts: dict[str, dict[str, object]] = {}
        for raw_id, raw_receipt in value.items():
            receipt_id = self._clean(raw_id)
            if not receipt_id or not isinstance(raw_receipt, dict):
                continue
            kind = self._clean(raw_receipt.get("kind"))
            state = self._clean(raw_receipt.get("state"))
            resolved_at = self._clean(raw_receipt.get("resolved_at"))
            if (
                kind not in {"chat", "image"}
                or state not in {"settled", "released", "expired"}
                or not resolved_at
            ):
                continue
            receipts[receipt_id] = {
                "kind": kind,
                "state": state,
                "actual_units": self._nonnegative_int(
                    raw_receipt.get("actual_units")
                ),
                "resolved_at": resolved_at,
            }
        return dict(list(receipts.items())[-_MAX_QUOTA_RESOLUTION_RECEIPTS:])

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
        first_used_at = self._clean(raw.get("first_used_at")) or None
        return {
            "id": item_id,
            "name": name,
            "role": role,
            "key_hash": key_hash,
            "key_encrypted": key_encrypted,
            "enabled": bool(raw.get("enabled", True)),
            "allow_chat": bool(raw.get("allow_chat", True)),
            "allow_image": bool(raw.get("allow_image", True)),
            **self._image_cooldown_fields(raw),
            "chat_limit": self._nonnegative_int(raw.get("chat_limit", 0)),
            "image_limit": self._nonnegative_int(raw.get("image_limit", 0)),
            "chat_used": self._nonnegative_int(raw.get("chat_used", 0)),
            "image_used": self._nonnegative_int(raw.get("image_used", 0)),
            "_quota_reservations": self._normalize_quota_reservations(
                raw.get("_quota_reservations")
            ),
            "_quota_resolutions": self._normalize_quota_resolutions(
                raw.get("_quota_resolutions")
            ),
            "concurrency_limit": self._nonnegative_int(raw.get("concurrency_limit", 0)),
            "created_at": created_at,
            "first_used_at": first_used_at,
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
        self._replace_cached_items_locked(items)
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
                self._replace_cached_items_locked(items)
                self._revision = revision
                self._last_snapshot_refresh_success_at = monotonic()
                return True
        finally:
            self._snapshot_refresh_lock.release()

    def _replace_cached_items_locked(self, items: list[dict[str, object]]) -> None:
        self._items = items
        self._id_index = {self._clean(item.get("id")): index for index, item in enumerate(items)}
        self._hash_index = {self._clean(item.get("key_hash")): index for index, item in enumerate(items)}

    def _set_cached_item_locked(self, item: dict[str, object], revision: str | None) -> None:
        item_id = self._clean(item.get("id"))
        index = self._id_index.get(item_id)
        if index is None:
            index = len(self._items)
            self._items.append(item)
            self._id_index[item_id] = index
        else:
            old_hash = self._clean(self._items[index].get("key_hash"))
            self._hash_index.pop(old_hash, None)
            self._items[index] = item
        self._hash_index[self._clean(item.get("key_hash"))] = index
        self._revision = revision

    def _find_item_index_locked(
        self,
        item_id: str,
        *,
        role: AuthRole | None = None,
    ) -> int | None:
        index = self._id_index.get(item_id)
        if index is None or (role is not None and self._items[index].get("role") != role):
            return None
        return index

    def _find_hash_index_locked(self, candidate_hash: str) -> int | None:
        index = self._hash_index.get(candidate_hash)
        if index is not None:
            item = self._items[index]
            if bool(item.get("enabled", True)) and hmac.compare_digest(self._clean(item.get("key_hash")), candidate_hash):
                return index
        return None

    @staticmethod
    def _key_is_invalid(item: dict[str, object]) -> bool:
        return not bool(item.get("enabled", True)) or all(
            AuthService._nonnegative_int(item.get(f"{kind}_limit")) > 0
            and AuthService._nonnegative_int(item.get(f"{kind}_used")) >= AuthService._nonnegative_int(item.get(f"{kind}_limit"))
            for kind in ("chat", "image")
        )

    @staticmethod
    def _public_item(item: dict[str, object], *, reveal_key: bool = False) -> dict[str, object]:
        chat_limit = AuthService._nonnegative_int(item.get("chat_limit", 0))
        image_limit = AuthService._nonnegative_int(item.get("image_limit", 0))
        chat_used = AuthService._nonnegative_int(item.get("chat_used", 0))
        image_used = AuthService._nonnegative_int(item.get("image_used", 0))
        invalid = AuthService._key_is_invalid(item)
        result: dict[str, object] = {
            "id": item.get("id"),
            "name": item.get("name"),
            "role": item.get("role"),
            "enabled": bool(item.get("enabled", True)),
            "allow_chat": bool(item.get("allow_chat", True)),
            "allow_image": bool(item.get("allow_image", True)),
            "image_cooldown": AuthService._image_cooldown_view(item),
            "chat_limit": chat_limit,
            "image_limit": image_limit,
            "chat_used": chat_used,
            "image_used": image_used,
            "concurrency_limit": AuthService._nonnegative_int(item.get("concurrency_limit", 0)),
            "created_at": item.get("created_at"),
            "first_used_at": item.get("first_used_at"),
            "status": "invalid" if invalid else "normal",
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

    def _filtered_user_items_locked(
        self, *, keyword: str = "", status: str = "all", created_date: date | None = None,
        timezone_offset_minutes: int = 0,
    ) -> list[dict[str, object]]:
        query = self._clean(keyword).lower()
        local_timezone = timezone(timedelta(minutes=-timezone_offset_minutes))
        matched = []
        for item in self._items:
            if item.get("role") != "user":
                continue
            invalid = self._key_is_invalid(item)
            if status != "all" and (status == "invalid") != invalid:
                continue
            if created_date is not None:
                try:
                    timestamp = datetime.fromisoformat(self._clean(item.get("created_at")).replace("Z", "+00:00"))
                    if timestamp.tzinfo is None:
                        timestamp = timestamp.replace(tzinfo=local_timezone)
                    if timestamp.astimezone(local_timezone).date() != created_date:
                        continue
                except ValueError:
                    continue
            if query and not any(query in self._clean(item.get(field)).lower() for field in ("name", "id", "key_hash")):
                encrypted = self._clean(item.get("key_encrypted"))
                try:
                    if not encrypted or query not in decrypt_key(encrypted).lower():
                        continue
                except Exception:
                    continue
            matched.append(item)
        return matched

    def list_key_page(
        self, *, page: int, page_size: int, keyword: str = "", status: str = "all",
        created_date: date | None = None, timezone_offset_minutes: int = 0,
    ) -> dict[str, object]:
        with self._lock:
            # 列表读取失败时明确报错，不把旧快照误当作最新管理状态。
            self._reload_locked()
            items = self._filtered_user_items_locked(
                keyword=keyword, status=status, created_date=created_date,
                timezone_offset_minutes=timezone_offset_minutes,
            )
            total = len(items)
            page = min(max(1, page), max(1, (total + page_size - 1) // page_size))
            start = (page - 1) * page_size
            selected = [dict(item) for item in items[start:start + page_size]]
            chat_remaining = sum(max(0, int(item["chat_limit"]) - int(item["chat_used"])) for item in items if int(item["chat_limit"]) > 0)
            image_remaining = sum(max(0, int(item["image_limit"]) - int(item["image_used"])) for item in items if int(item["image_limit"]) > 0)
        # 当前页取稳定快照后释放鉴权锁，解密和响应投影不阻塞其他 Key 查找。
        public_items = [self._public_item(item, reveal_key=True) for item in selected]
        limited_ids = [str(item["id"]) for item in public_items if int(item["concurrency_limit"]) > 0]
        counts: dict[str, int] | None
        try:
            counts = self._concurrency_repository.active_counts(limited_ids)
        except SQLAlchemyError as exc:
            # 展示读取失败不影响密钥管理，也不能伪装成零占用；日志不包含连接或密钥。
            logger.warning("读取用户密钥并发占用失败：%s", type(exc).__name__)
            counts = None
        for item in public_items:
            limit = int(item["concurrency_limit"])
            if limit <= 0:
                item["concurrency"] = {"current": None, "label": "不限", "tone": "muted"}
            elif counts is None:
                item["concurrency"] = {"current": None, "label": "读取失败", "tone": "danger"}
            else:
                current = counts.get(str(item["id"]), 0)
                full = current >= limit
                item["concurrency"] = {
                    "current": current,
                    "label": f"{current} / {limit}" + (" · 已满" if full else ""),
                    "tone": "warning" if full else "muted",
                }
        return {
            "items": public_items,
            "total": total, "page": page, "page_size": page_size,
            "total_chat_remaining": chat_remaining, "total_image_remaining": image_remaining,
            "image_policy_cooldown_enabled": config.image_policy_cooldown_enabled,
        }

    def _has_key_hash_locked(self, key_hash: str, *, exclude_id: str = "") -> bool:
        index = self._hash_index.get(key_hash)
        return index is not None and self._clean(self._items[index].get("id")) != exclude_id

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
        image_cooldown_enabled: bool = False,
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
            "image_cooldown_enabled": bool(image_cooldown_enabled),
            "image_policy_epoch": uuid.uuid4().hex,
            "image_cooldown_state": {},
            "chat_limit": max(0, int(chat_limit)),
            "image_limit": max(0, int(image_limit)),
            "chat_used": 0,
            "image_used": 0,
            "_quota_reservations": {},
            "_quota_resolutions": {},
            "concurrency_limit": max(0, int(concurrency_limit)),
            "created_at": _now_iso(),
            "first_used_at": None,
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
        image_cooldown_enabled: bool = False,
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
                        image_cooldown_enabled=image_cooldown_enabled,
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

    def import_user_keys(self, rows: list[dict[str, str]]) -> list[dict[str, object]]:
        if not rows or len(rows) > 2000:
            raise ValueError("导入文件必须包含 1 到 2000 条密钥")
        with self._lock:
            for attempt in range(_CAS_ATTEMPTS):
                self._reload_locked()
                next_items = [dict(item) for item in self._items]
                by_hash = {self._clean(item.get("key_hash")): index for index, item in enumerate(next_items)}
                existing_ids = {self._clean(item.get("id")) for item in next_items}
                imported_hashes: set[str] = set()
                matched_indices: set[int] = set()
                for row in rows:
                    raw_key = self._clean(row.get("key"))
                    if not raw_key:
                        raise ValueError("导入文件包含空 Key")
                    key_hash = _hash_key(raw_key)
                    if key_hash in imported_hashes:
                        raise ValueError("导入文件包含重复 Key")
                    imported_hashes.add(key_hash)
                    matched_index = by_hash.get(key_hash)
                    if matched_index is not None:
                        if next_items[matched_index].get("role") != "user":
                            raise ValueError("导入 Key 与现有管理员密钥冲突")
                        matched_indices.add(matched_index)
                imported_items: list[dict[str, object]] = []
                reserved_names = {
                    self._clean(item.get("name"))
                    for item in next_items
                    if item.get("role") == "user" and self._clean(item.get("name"))
                }
                reserved_names.difference_update(
                    self._clean(next_items[index].get("name"))
                    for index in matched_indices
                )
                for row in rows:
                    raw_key = self._clean(row.get("key"))
                    key_hash = _hash_key(raw_key)
                    admin_key = self._clean(config.auth_key)
                    if admin_key and hmac.compare_digest(raw_key, admin_key):
                        raise ValueError("导入 Key 与管理员密钥冲突")
                    existing_index = by_hash.get(key_hash)
                    existing = next_items[existing_index] if existing_index is not None else None
                    if existing is not None and existing.get("role") != "user":
                        raise ValueError("导入 Key 与现有管理员密钥冲突")
                    name = self._clean(row.get("name"))
                    if not name:
                        name = self._default_name("user")
                        suffix = 2
                        while name in reserved_names:
                            name = f"{self._default_name('user')} {suffix}"
                            suffix += 1
                    elif name in reserved_names:
                        raise ValueError(f"名称「{name}」已被其他密钥使用")
                    reserved_names.add(name)
                    status_value = self._clean(row.get("status"))
                    status = {"正常": "normal", "失效": "invalid"}.get(status_value)
                    if status is None:
                        raise ValueError("导入文件中的状态值无效")
                    try:
                        created_at = self._clean(row.get("created_at"))
                        first_used_at = self._clean(row.get("first_used_at")) or None
                        if not created_at:
                            raise ValueError
                        datetime.fromisoformat(created_at.replace("Z", "+00:00"))
                        if first_used_at:
                            datetime.fromisoformat(first_used_at.replace("Z", "+00:00"))
                        values = {}
                        for field in ("chat_limit", "chat_used", "image_limit", "image_used", "concurrency_limit"):
                            raw_value = row.get(field, "")
                            if not raw_value.isdigit():
                                raise ValueError
                            values[field] = int(raw_value)
                        if values["concurrency_limit"] > 100:
                            raise ValueError
                        for field in ("allow_chat", "allow_image"):
                            if row.get(field) not in {"true", "false"}:
                                raise ValueError
                    except (TypeError, ValueError) as exc:
                        raise ValueError("导入文件包含无效的时间或额度字段") from exc
                    if existing:
                        item = dict(existing)
                    else:
                        item_id = uuid.uuid4().hex[:12]
                        while item_id in existing_ids:
                            item_id = uuid.uuid4().hex[:12]
                        existing_ids.add(item_id)
                        item = {
                            "id": item_id,
                            "role": "user",
                            "_quota_reservations": {},
                            "_quota_resolutions": {},
                        }
                    item.update({
                        "name": name,
                        "key_hash": key_hash,
                        "key_encrypted": encrypt_key(raw_key),
                        "enabled": status == "normal",
                        "allow_chat": row["allow_chat"] == "true",
                        "allow_image": row["allow_image"] == "true",
                        **values,
                        "created_at": created_at,
                        "first_used_at": first_used_at,
                    })
                    if existing_index is None:
                        existing_index = len(next_items)
                        next_items.append(item)
                        by_hash[key_hash] = existing_index
                    else:
                        next_items[existing_index] = item
                    imported_items.append(item)
                try:
                    result = self.storage.mutate_auth_keys(
                        StorageMutation(upserts=tuple(imported_items), expected_revision=self._revision)
                    )
                except StorageRevisionConflictError:
                    if attempt + 1 >= _CAS_ATTEMPTS:
                        raise
                    continue
                for item in imported_items:
                    self._set_cached_item_locked(item, result.revision)
                return [self._public_item(item) for item in imported_items]
        raise RuntimeError("用户密钥导入重试次数已用尽")

    def _apply_updates_locked(self, item: dict[str, object], updates: dict[str, object], *, exclude_id: str = "") -> dict[str, object]:
        next_item = dict(item)
        if updates.get("clear_image_cooldown"):
            next_item["image_cooldown_state"] = {}
            next_item["image_policy_epoch"] = uuid.uuid4().hex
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
        filters: dict[str, object] | None = None,
        excluded_ids: list[str] | None = None,
    ) -> list[dict[str, object]]:
        normalized_ids = {self._clean(value) for value in ids if self._clean(value)}
        excluded = set(excluded_ids or ())
        with self._lock:
            for attempt in range(_CAS_ATTEMPTS):
                self._reload_locked()
                matching_ids = {self._clean(item.get("id")) for item in self._filtered_user_items_locked(**(filters or {}))} if all_users else normalized_ids
                targets = [
                    index for index, item in enumerate(self._items)
                    if item.get("role") == "user"
                    and self._clean(item.get("id")) in matching_ids
                    and self._clean(item.get("id")) not in excluded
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
        filters: dict[str, object] | None = None,
        excluded_ids: list[str] | None = None,
    ) -> list[str]:
        normalized_ids = {self._clean(value) for value in ids if self._clean(value)}
        excluded = set(excluded_ids or ())
        with self._lock:
            for attempt in range(_CAS_ATTEMPTS):
                self._reload_locked()
                matching_ids = {self._clean(item.get("id")) for item in self._filtered_user_items_locked(**(filters or {}))} if all_users else normalized_ids
                targets = [
                    self._clean(item.get("id")) for item in self._items
                    if (role is None or item.get("role") == role)
                    and item.get("role") == "user"
                    and self._clean(item.get("id")) in matching_ids
                    and self._clean(item.get("id")) not in excluded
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
                removed = set(targets)
                self._replace_cached_items_locked([item for item in self._items if self._clean(item.get("id")) not in removed])
                self._revision = result.revision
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
                if next_item.get("first_used_at"):
                    return self._public_item(next_item)
                next_item["first_used_at"] = now.isoformat()
                if self._revision is None:
                    self._set_cached_item_locked(next_item, self._revision)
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
                        self._set_cached_item_locked(validated_item, self._revision)
                        return self._public_item(validated_item)
                    continue
                except Exception:
                    self._set_cached_item_locked(next_item, self._revision)
                    return self._public_item(next_item)
                self._set_cached_item_locked(next_item, result.revision)
                return self._public_item(next_item)
        return None

    class AccessDenied(RuntimeError):
        def __init__(self, code: str, message: str, *, retry_after: int | None = None, blocked_until: str = ""):
            self.code = code
            self.message = message
            self.retry_after = retry_after
            self.blocked_until = blocked_until
            super().__init__(message)

    @staticmethod
    def _identity_is_admin(identity: dict[str, object]) -> bool:
        return bool(identity.get("is_admin")) or str(identity.get("role") or "") == "admin" or str(identity.get("id") or "") == "admin"

    def _find_identity_index_locked(self, identity: dict[str, object]) -> int | None:
        item_id = self._clean(identity.get("id"))
        if not item_id:
            return None
        return self._find_item_index_locked(item_id)

    def check_image_cooldown(self, identity: dict[str, object]) -> None:
        """排队任务启动时只核验冷却，不能把其自身额度预占当成额度耗尽。"""
        if self._identity_is_admin(identity):
            return
        if not self._refresh_snapshot_if_due():
            raise self.AccessDenied("auth_unavailable", "密钥状态暂不可用，请稍后重试")
        with self._lock:
            index = self._find_identity_index_locked(identity)
            if index is None:
                raise self.AccessDenied("key_invalid", "密钥无效或已失效，请重新登录")
            item = dict(self._items[index])
        if not item.get("enabled", True):
            raise self.AccessDenied("key_disabled", "密钥已禁用")
        self._check_image_cooldown_locked(item, "image")

    def image_cooldown_notice(self, identity: dict[str, object]) -> dict[str, object] | None:
        """只读取本进程刚结算的快照，用于第三次拒绝后立即提示；不能用于鉴权。"""
        if self._identity_is_admin(identity):
            return None
        with self._lock:
            index = self._find_identity_index_locked(identity)
            if index is None:
                return None
            try:
                self._check_image_cooldown_locked(self._items[index], "image")
            except self.AccessDenied as exc:
                return {
                    "message": exc.message, "code": exc.code, "type": "rate_limit_error",
                    "retry_after": exc.retry_after, "blocked_until": exc.blocked_until,
                }
        return None

    def check_access(self, identity: dict[str, object], kind: str) -> dict[str, object]:
        """检查权限与剩余额度；管理员主密钥绕过。kind: chat/image。"""
        if self._identity_is_admin(identity):
            return identity
        with self._lock:
            if not self._reload_locked(suppress_errors=True):
                raise self.AccessDenied("auth_unavailable", "密钥状态暂不可用，请稍后重试")
            index = self._find_identity_index_locked(identity)
            if index is None:
                raise self.AccessDenied("key_invalid", "密钥无效或已失效，请重新登录")
            item = self._items[index]
            item = self._disable_if_dual_quota_exhausted_locked(item)
            self._ensure_access_locked(item, kind, 1)
            return self._public_item(item)

    def _ensure_access_locked(
        self,
        item: dict[str, object],
        kind: str,
        units: int,
        *,
        exclude_reservation_id: str = "",
    ) -> None:
        if kind not in {"chat", "image"}:
            raise ValueError("kind must be chat or image")
        if not bool(item.get("enabled", True)):
            raise self.AccessDenied("key_disabled", "密钥已禁用")
        self._check_image_cooldown_locked(item, kind)
        allow_field = "allow_chat" if kind == "chat" else "allow_image"
        label = "对话" if kind == "chat" else "画图"
        if not bool(item.get(allow_field, True)):
            raise self.AccessDenied(f"{kind}_not_allowed", f"当前密钥不支持{label}")
        limit = self._nonnegative_int(item.get(f"{kind}_limit", 0))
        used = self._nonnegative_int(item.get(f"{kind}_used", 0))
        reservations = item.get("_quota_reservations")
        reserved = (
            sum(
                self._nonnegative_int(reservation.get("units"))
                for reservation_id, reservation in reservations.items()
                if reservation_id != exclude_reservation_id
                and isinstance(reservation, dict)
                and reservation.get("kind") == kind
            )
            if isinstance(reservations, dict)
            else 0
        )
        if limit > 0 and used + reserved + units > limit:
            raise self.AccessDenied("quota_exhausted", f"{label}额度已用完")

    def _disable_if_dual_quota_exhausted_locked(
        self, item: dict[str, object]
    ) -> dict[str, object]:
        candidate = item
        for attempt in range(_CAS_ATTEMPTS):
            chat_limit = self._nonnegative_int(candidate.get("chat_limit", 0))
            image_limit = self._nonnegative_int(candidate.get("image_limit", 0))
            if (
                chat_limit <= 0
                or image_limit <= 0
                or self._nonnegative_int(candidate.get("chat_used", 0)) < chat_limit
                or self._nonnegative_int(candidate.get("image_used", 0)) < image_limit
                or not bool(candidate.get("enabled", True))
            ):
                return candidate
            disabled_item = dict(candidate)
            disabled_item["enabled"] = False
            try:
                result = self.storage.mutate_auth_keys(
                    StorageMutation(
                        upserts=(disabled_item,), expected_revision=self._revision
                    )
                )
            except StorageRevisionConflictError:
                if attempt + 1 >= _CAS_ATTEMPTS or not self._reload_locked(
                    suppress_errors=True
                ):
                    break
                index = self._find_item_index_locked(
                    self._clean(candidate.get("id"))
                )
                if index is None:
                    raise self.AccessDenied(
                        "key_invalid", "密钥无效或已失效，请重新登录"
                    )
                candidate = self._items[index]
                continue
            except Exception as exc:
                raise self.AccessDenied(
                    "auth_unavailable", "密钥状态暂不可用，请稍后重试"
                ) from exc
            self._set_cached_item_locked(disabled_item, result.revision)
            return disabled_item
        raise self.AccessDenied("auth_unavailable", "密钥状态暂不可用，请稍后重试")

    def reserve_quota(
        self,
        identity: dict[str, object],
        kind: str,
        units: int = 1,
        *,
        reservation_id: str | None = None,
        queued: bool = False,
    ) -> QuotaReservation:
        """在调用上游前以 CAS 预占额度，避免多进程争用最后额度。"""
        if self._identity_is_admin(identity):
            return QuotaReservation(self, "", kind, "", bypass=True)
        if kind not in {"chat", "image"}:
            raise ValueError("kind must be chat or image")
        amount = max(1, int(units or 1))
        try:
            metadata = self.quota_recovery.reservation_metadata(queued=queued)
        except RuntimeError as exc:
            raise self.AccessDenied("auth_unavailable", "实例租约不可用，请稍后重试") from exc
        token = self._clean(reservation_id) or uuid.uuid4().hex
        with self._lock:
            for attempt in range(_CAS_ATTEMPTS):
                if not self._reload_locked(suppress_errors=True):
                    raise self.AccessDenied("auth_unavailable", "密钥状态暂不可用，请稍后重试")
                index = self._find_identity_index_locked(identity)
                if index is None:
                    raise self.AccessDenied("key_invalid", "密钥无效或已失效，请重新登录")
                item = self._items[index]
                item = self._disable_if_dual_quota_exhausted_locked(item)
                reservations = item.get("_quota_reservations")
                reservations = dict(reservations) if isinstance(reservations, dict) else {}
                resolutions = self._normalize_quota_resolutions(
                    item.get("_quota_resolutions")
                )
                existing = reservations.get(token)
                if isinstance(existing, dict):
                    if existing.get("instance_id") != metadata["instance_id"]:
                        raise self.AccessDenied(
                            "auth_unavailable", "旧请求预占尚未核对，不能重复执行",
                        )
                    if "settlement_units" in existing:
                        raise RuntimeError("该额度预占已进入结算，不能重复执行")
                    if (
                        existing.get("kind") != kind
                        or self._nonnegative_int(existing.get("units")) != amount
                    ):
                        raise RuntimeError("额度预占标识重复")
                    self._ensure_access_locked(
                        item, kind, amount, exclude_reservation_id=token
                    )
                    if existing.get("execution_state") == "queued" and not queued:
                        self.quota_recovery.begin_execution(self._clean(item.get("id")), token)
                    return QuotaReservation(
                        self, self._clean(item.get("id")), kind, token, units=amount
                    )
                receipt = resolutions.get(token)
                if isinstance(receipt, dict):
                    if receipt.get("kind") != kind:
                        raise RuntimeError("额度预占标识重复")
                    if receipt.get("state") == "settled":
                        return QuotaReservation(
                            self, self._clean(item.get("id")), kind, token,
                            completed=True, units=amount,
                        )
                    raise RuntimeError("额度预占标识已结束")
                self._ensure_access_locked(item, kind, amount)
                next_item = dict(item)
                resolutions.pop(token, None)
                next_item["_quota_resolutions"] = resolutions
                reservations[token] = {
                    "kind": kind, "units": amount, "created_at": _now_iso(), **metadata,
                    **({"image_policy_epoch": item.get("image_policy_epoch")} if config.image_policy_cooldown_enabled else {}),
                }
                next_item["_quota_reservations"] = reservations
                try:
                    result = self.storage.mutate_auth_keys(
                        StorageMutation(
                            upserts=(next_item,), expected_revision=self._revision
                        )
                    )
                except StorageRevisionConflictError:
                    if attempt + 1 >= _CAS_ATTEMPTS:
                        raise self.AccessDenied("auth_unavailable", "额度预占冲突，请稍后重试")
                    continue
                except Exception as exc:
                    raise self.AccessDenied("auth_unavailable", "额度预占失败，请稍后重试") from exc
                self._set_cached_item_locked(next_item, result.revision)
                reservation = QuotaReservation(
                    self, self._clean(next_item.get("id")), kind, token, units=amount
                )
                break
            else:
                raise self.AccessDenied("auth_unavailable", "额度预占失败，请稍后重试")
        try:
            self.quota_recovery.assert_active()
        except RuntimeError as exc:
            reservation.release()
            raise self.AccessDenied("auth_unavailable", "实例租约已失效，请稍后重试") from exc
        return reservation

    def _resolve_quota_reservation(
        self, key_id: str, reservation_id: str, kind: str, actual_units: int,
        *, policy_failure: dict | None = None,
    ) -> bool:
        actual = max(0, int(actual_units or 0))

        def settle() -> bool:
            recorded = self.quota_recovery.record_intent(
                key_id, reservation_id, actual, policy_failure=policy_failure,
            )
            return self._resolve_quota_reservation_once(key_id, reservation_id, kind, recorded)

        return quota_settlement_retry.execute(
            (key_id, reservation_id),
            settle,
        )

    def _resolve_quota_reservation_once(
        self, key_id: str, reservation_id: str, kind: str, actual_units: int
    ) -> bool:
        with self._lock:
            for attempt in range(_CAS_ATTEMPTS):
                if not self._reload_locked(suppress_errors=True):
                    raise RuntimeError("额度结算时无法读取密钥状态")
                index = self._find_item_index_locked(key_id)
                if index is None:
                    return False
                item = self._items[index]
                reservations = item.get("_quota_reservations")
                reservations = dict(reservations) if isinstance(reservations, dict) else {}
                resolutions = self._normalize_quota_resolutions(
                    item.get("_quota_resolutions")
                )
                reservation = reservations.get(reservation_id)
                receipt = resolutions.get(reservation_id)
                if reservation is None:
                    if not isinstance(receipt, dict) or receipt.get("kind") != kind:
                        return False
                    if receipt.get("state") == "settled":
                        return True
                    if receipt.get("state") in {"released", "expired"} and actual_units <= 0:
                        return True
                    return False
                elif not isinstance(reservation, dict) or reservation.get("kind") != kind:
                    raise RuntimeError("额度预占状态不一致")
                next_item = dict(item)
                next_reservations = dict(reservations)
                next_reservations.pop(reservation_id, None)
                next_item["_quota_reservations"] = next_reservations
                self._apply_image_policy_settlement(next_item, reservation, actual_units, reservation_id)
                resolutions[reservation_id] = {
                    "kind": kind,
                    "state": "settled" if actual_units > 0 else "released",
                    "actual_units": actual_units,
                    "resolved_at": _now_iso(),
                }
                next_item["_quota_resolutions"] = dict(
                    list(resolutions.items())[-_MAX_QUOTA_RESOLUTION_RECEIPTS:]
                )
                used_field = f"{kind}_used"
                if actual_units > 0:
                    next_item[used_field] = (
                        self._nonnegative_int(item.get(used_field, 0)) + actual_units
                    )
                chat_limit = self._nonnegative_int(item.get("chat_limit", 0))
                image_limit = self._nonnegative_int(item.get("image_limit", 0))
                if (
                    chat_limit > 0
                    and image_limit > 0
                    and self._nonnegative_int(next_item.get("chat_used", 0)) >= chat_limit
                    and self._nonnegative_int(next_item.get("image_used", 0)) >= image_limit
                ):
                    next_item["enabled"] = False
                try:
                    result = self.storage.mutate_auth_keys(
                        StorageMutation(upserts=(next_item,), expected_revision=self._revision)
                    )
                except StorageRevisionConflictError:
                    if attempt + 1 >= _CAS_ATTEMPTS:
                        raise RuntimeError("额度结算冲突，请稍后重试")
                    continue
                self._set_cached_item_locked(next_item, result.revision)
                return True
            raise RuntimeError("额度结算失败")

    def release_quota_reservation(self, key_id: str, reservation_id: str) -> bool:
        token = self._clean(reservation_id)
        if not token:
            return True
        with self._lock:
            if not self._reload_locked(suppress_errors=True):
                raise RuntimeError("无法读取密钥额度预占状态")
            index = self._find_item_index_locked(key_id)
            if index is None:
                return True
            item = self._items[index]
            reservations = item.get("_quota_reservations")
            reservation = reservations.get(token) if isinstance(reservations, dict) else None
            resolutions = self._normalize_quota_resolutions(
                item.get("_quota_resolutions")
            )
            receipt = resolutions.get(token)
            kind = (
                self._clean(reservation.get("kind"))
                if isinstance(reservation, dict)
                else self._clean(receipt.get("kind"))
                if isinstance(receipt, dict)
                else ""
            )
        if reservation is None and receipt is None:
            return True
        if kind not in {"chat", "image"}:
            return False
        return self._resolve_quota_reservation(key_id, token, kind, 0)

    def settle_quota_reservation(
        self,
        key_id: str,
        reservation_id: str,
        actual_units: int,
        *,
        kind: str = "image",
    ) -> bool:
        token = self._clean(reservation_id)
        if not token:
            return False
        with self._lock:
            if not self._reload_locked(suppress_errors=True):
                raise RuntimeError("无法读取密钥额度预占状态")
            index = self._find_item_index_locked(key_id)
            if index is None:
                return False
            item = self._items[index]
            reservations = item.get("_quota_reservations")
            reservation = reservations.get(token) if isinstance(reservations, dict) else None
            resolutions = self._normalize_quota_resolutions(
                item.get("_quota_resolutions")
            )
            receipt = resolutions.get(token)
            stored_kind = (
                self._clean(reservation.get("kind"))
                if isinstance(reservation, dict)
                else self._clean(receipt.get("kind"))
                if isinstance(receipt, dict)
                else ""
            )
        if stored_kind != kind or kind not in {"chat", "image"}:
            return False
        return self._resolve_quota_reservation(
            key_id, token, kind, max(0, int(actual_units or 0))
        )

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
                chat_limit = self._nonnegative_int(item.get("chat_limit", 0))
                image_limit = self._nonnegative_int(item.get("image_limit", 0))
                if (
                    chat_limit > 0
                    and image_limit > 0
                    and self._nonnegative_int(item.get("chat_used", 0)) >= chat_limit
                    and self._nonnegative_int(item.get("image_used", 0)) >= image_limit
                ):
                    item["enabled"] = False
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
        """返回请求独占的并发令牌，仅真实超限返回 None；管理员绕过。"""
        if self._identity_is_admin(identity):
            return ""
        if not self._refresh_snapshot_if_due():
            raise self.AccessDenied("auth_unavailable", "密钥状态暂不可用，请稍后重试")
        with self._lock:
            index = self._find_identity_index_locked(identity)
            if index is None:
                raise self.AccessDenied("key_invalid", "密钥无效或已失效，请重新登录")
            item = self._items[index]
            limit = self._nonnegative_int(item.get("concurrency_limit", 0))
            key_id = self._clean(item.get("id"))
        if not key_id:
            raise self.AccessDenied("key_invalid", "密钥无效或已失效，请重新登录")
        if limit <= 0:
            self._clear_saturated_key(key_id)
            return ""
        try:
            token = self.quota_recovery.acquire_concurrency(key_id, limit)
            if token is None:
                self._mark_saturated_key(key_id)
            else:
                self._clear_saturated_key(key_id)
            return token
        except RuntimeError as exc:
            raise self.AccessDenied("auth_unavailable", "实例租约不可用，请稍后重试") from exc

    def release_concurrency(self, token: str) -> bool:
        released = self.quota_recovery.release_concurrency(token)
        if released and token.startswith("user-key-slot:"):
            key_id = token[len("user-key-slot:"):].rsplit(":", 1)[0]
            self._clear_saturated_key(key_id)
        return released

    def is_concurrency_saturated(self, identity: dict[str, object]) -> bool:
        """只查询短期缓存的已满 Key；缓存有界且按访问惰性过期。"""
        if self._identity_is_admin(identity):
            return False
        key_id = self._clean(identity.get("id"))
        if not key_id:
            return False
        now = monotonic()
        with self._saturated_key_lock:
            expires_at = self._saturated_keys.get(key_id)
            if expires_at is None:
                return False
            if expires_at <= now:
                self._saturated_keys.pop(key_id, None)
                return False
            self._saturated_keys.move_to_end(key_id)
            return True

    def _mark_saturated_key(self, key_id: str) -> None:
        with self._saturated_key_lock:
            self._saturated_keys[key_id] = monotonic() + _SATURATED_KEY_CACHE_TTL_SECONDS
            self._saturated_keys.move_to_end(key_id)
            while len(self._saturated_keys) > _SATURATED_KEY_CACHE_MAX_ENTRIES:
                self._saturated_keys.popitem(last=False)

    def _clear_saturated_key(self, key_id: str) -> None:
        with self._saturated_key_lock:
            self._saturated_keys.pop(key_id, None)


auth_service = AuthService(config.get_storage_backend())
