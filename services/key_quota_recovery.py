from __future__ import annotations

import logging
import threading
import time
import uuid
from collections.abc import Callable

from services.quota_settlement_retry import quota_settlement_retry
from services.storage.base import StorageMutation, StorageRevisionConflictError
from services.storage.user_key_concurrency_repository import InstanceLeaseLostError


logger = logging.getLogger(__name__)
_LEASE_SECONDS = 120.0
_HEARTBEAT_SECONDS = 30.0
_RECOVERY_SECONDS = 60.0
_BATCH_SIZE = 64


def recovery_metadata(reservation: dict) -> dict:
    """两种历史预占格式共同保留的内部恢复元数据。"""
    result = {}
    owner = reservation.get("instance_id")
    if isinstance(owner, str) and owner:
        result["instance_id"] = owner
    if "settlement_units" in reservation:
        actual = reservation["settlement_units"]
        if isinstance(actual, bool) or not isinstance(actual, int) or actual < 0:
            raise ValueError("额度结算意图数量无效")
        result["settlement_units"] = actual
    if reservation.get("recovery_state") == "needs_review":
        result["recovery_state"] = "needs_review"
    if reservation.get("execution_state") in {"queued", "started"}:
        result["execution_state"] = reservation["execution_state"]
    if isinstance(reservation.get("image_policy_epoch"), str):
        result["image_policy_epoch"] = reservation["image_policy_epoch"]
    failure = reservation.get("image_policy_failure")
    if isinstance(failure, dict) and failure.get("code") == "content_policy_violation":
        result["image_policy_failure"] = {
            "code": "content_policy_violation", "reason": str(failure.get("reason") or "")[:500],
            "request_id": str(failure.get("request_id") or "")[:64],
        }
    return result


class UserKeyRecovery:
    """AuthService 的恢复编排：实例租约、不可变结算意图及分批对账。"""

    def __init__(self, storage, concurrency, field: str, settle: Callable) -> None:
        self.storage = storage
        self.concurrency = concurrency
        self.field = field
        self.settle = settle
        self.instance_id = ""
        self._deadline = 0.0
        self._stop = threading.Event()
        self._thread: threading.Thread | None = None
        self._recovery_thread: threading.Thread | None = None
        self._cursor = 0
        self._slot_lock = threading.Lock()
        self._active_slots: set[str] = set()
        self._slot_cursor = ""

    def start(self) -> None:
        if self._thread is not None:
            return
        self.instance_id = uuid.uuid4().hex
        started = time.monotonic()
        self.concurrency.register_instance(self.instance_id, _LEASE_SECONDS)
        # 留出数据库时钟精度和事务提交耗时，失效后旧实例不能续租复活。
        self._deadline = started + _LEASE_SECONDS - 2
        self._stop.clear()
        self._thread = threading.Thread(
            target=self._run, name="user-key-recovery", daemon=True,
        )
        self._thread.start()

    def assert_active(self) -> str:
        if not self.instance_id or self._stop.is_set() or time.monotonic() >= self._deadline:
            raise RuntimeError("实例租约不可用，已停止接收新的密钥额度请求")
        return self.instance_id

    def reservation_metadata(self, *, queued: bool = False) -> dict:
        return {
            "instance_id": self.assert_active(),
            "execution_state": "queued" if queued else "started",
        }

    def acquire_concurrency(self, key_id: str, limit: int) -> str | None:
        # 数据库占位和本机登记不可被对账穿插，防止刚接收的请求被误释放。
        with self._slot_lock:
            token = self.concurrency.acquire(key_id, limit, self.assert_active())
            if token:
                self._active_slots.add(token)
            return token

    def release_concurrency(self, token: str) -> bool:
        if not token:
            return True
        if not token.startswith("user-key-slot:"):
            raise ValueError("并发占位令牌无效")
        with self._slot_lock:
            self._active_slots.discard(token)

        def release() -> bool:
            self.concurrency.release(token)
            return True

        try:
            return quota_settlement_retry.execute(("concurrency_release", token), release)
        except Exception as exc:
            # 业务已经结束，不能让清理故障覆盖返回结果；失败有补偿和定期对账。
            logger.error({
                "event": "key_concurrency_release_failed",
                "slot_id": token, "error_type": type(exc).__name__,
            })
            return False

    def record_intent(
        self, key_id: str, reservation_id: str, actual: int, *, queued_only: bool = False,
        policy_failure: dict | None = None,
    ) -> int | None:
        """先持久化实际数量，再允许扣量；第一份结算意图不可被退款覆盖。"""
        for _ in range(4):
            snapshot = self.storage.load_auth_keys_snapshot()
            item = next((row for row in snapshot.items if row.get("id") == key_id), None)
            reservations = dict(item.get(self.field) or {}) if item else {}
            reservation = reservations.get(reservation_id)
            if not isinstance(reservation, dict) or reservation.get("settled"):
                return None if queued_only else actual
            if "settlement_units" in reservation:
                return recovery_metadata(reservation)["settlement_units"]
            if queued_only and reservation.get("execution_state") != "queued":
                return None
            reservations[reservation_id] = {**reservation, "settlement_units": actual}
            if actual == 0 and policy_failure is not None:
                reservations[reservation_id]["image_policy_failure"] = policy_failure
            reservations[reservation_id].pop("recovery_state", None)
            updated = {**item, self.field: reservations}
            try:
                self.storage.mutate_auth_keys(StorageMutation(
                    upserts=(updated,), expected_revision=snapshot.revision,
                ))
                return actual
            except StorageRevisionConflictError:
                continue
        raise RuntimeError("额度结算意图保存持续冲突")

    def begin_execution(self, key_id: str, reservation_id: str) -> None:
        """只有排队图片需要额外一次写入，先原子确认启动再调用上游。"""
        owner = self.assert_active()
        for _ in range(4):
            snapshot = self.storage.load_auth_keys_snapshot()
            item = next((row for row in snapshot.items if row.get("id") == key_id), None)
            reservations = dict(item.get(self.field) or {}) if item else {}
            reservation = reservations.get(reservation_id)
            if (not isinstance(reservation, dict) or reservation.get("instance_id") != owner
                    or "settlement_units" in reservation):
                raise RuntimeError("额度预占不可执行，禁止重复调用上游")
            if reservation.get("execution_state") == "started":
                self.assert_active()
                return
            if reservation.get("execution_state") != "queued":
                raise RuntimeError("额度预占缺少排队状态，不能自动执行")
            reservations[reservation_id] = {**reservation, "execution_state": "started"}
            try:
                self.storage.mutate_auth_keys(StorageMutation(
                    upserts=({**item, self.field: reservations},),
                    expected_revision=snapshot.revision,
                ))
            except StorageRevisionConflictError:
                self.assert_active()
                continue
            self.assert_active()
            return
        raise RuntimeError("图片任务启动预占持续冲突")

    def recover_task(
        self, key_id: str, reservation_id: str, known_units: int | None,
        *, confirmed_result: bool = False,
        policy_failure: dict | None = None,
    ) -> bool:
        """任务状态只作为已保存结果的补充证据，不能推断未知请求应退款。"""
        snapshot = self.storage.load_auth_keys_snapshot()
        item = next((row for row in snapshot.items if row.get("id") == key_id), None)
        reservation = (item.get(self.field) or {}).get(reservation_id) if item else None
        if not isinstance(reservation, dict) or reservation.get("settled"):
            return True
        owner = reservation.get("instance_id")
        if owner and owner in self.concurrency.live_instances():
            # 图片已保存的终态可先补齐意图，仍不触碰存活实例的占位。
            if confirmed_result and known_units is not None:
                self.record_intent(key_id, reservation_id, known_units, policy_failure=policy_failure)
            return False
        actual = reservation.get("settlement_units", known_units)
        if actual is None:
            logger.warning({
                "event": "key_quota_recovery_needs_review",
                "reservation_id": reservation_id,
            })
            return False
        if "settlement_units" not in reservation and policy_failure is not None:
            actual = self.record_intent(key_id, reservation_id, actual, policy_failure=policy_failure)
        return self.settle(key_id, reservation_id, str(reservation.get("kind")), actual)

    def _recover(self) -> None:
        if not self.concurrency.claim_recovery(self.instance_id, _RECOVERY_SECONDS - 5):
            return
        released = self.concurrency.recover_expired_slots()
        snapshot = self.storage.load_auth_keys_snapshot()
        # 必须先读预占、后读存活实例：新预占只能在其所属实例注册后提交，
        # 否则旧存活列表会把扫描过程中刚启动的实例误判为失效。
        live = self.concurrency.live_instances()
        candidates = []
        for item in snapshot.items:
            for token, reservation in (item.get(self.field) or {}).items():
                if not isinstance(reservation, dict) or reservation.get("settled"):
                    continue
                metadata = recovery_metadata(reservation)
                owner = metadata.get("instance_id")
                # 已有不可变意图表示已进入结算，可补偿运行期重试耗尽的记录；
                # 存活实例尚未产出结果的预占始终保留。
                if owner in live and "settlement_units" not in metadata:
                    continue
                if "settlement_units" in metadata or (owner and metadata.get("recovery_state") != "needs_review"):
                    candidates.append((item, token, reservation))
        # 失败记录轮转，避免排在前面的故障阻塞后续恢复。
        if candidates:
            offset = self._cursor % len(candidates)
            batch = (candidates[offset:] + candidates[:offset])[:_BATCH_SIZE]
            self._cursor = offset + len(batch)
        else:
            batch = []
        unknown = {}
        unknown_tokens = []
        known = []
        for item, token, reservation in batch:
            if self._stop.is_set():
                return
            if "settlement_units" not in reservation:
                if reservation.get("execution_state") == "queued":
                    # 即使任务文件已标记中断，Key 中的排队证据仍可安全退款。
                    known.append((item, token, reservation))
                    continue
                updated = unknown.setdefault(item["id"], {**item, self.field: dict(item[self.field])})
                updated[self.field][token] = {**reservation, "recovery_state": "needs_review"}
                unknown_tokens.append(token)
                continue
            known.append((item, token, reservation))
        if unknown:
            try:
                # 合并未知记录的标记写入；版本冲突留待下轮，不能覆盖新结果。
                self.storage.mutate_auth_keys(StorageMutation(
                    upserts=tuple(unknown.values()), expected_revision=snapshot.revision,
                ))
            except StorageRevisionConflictError:
                pass
            else:
                for token in unknown_tokens:
                    logger.warning({
                        "event": "key_quota_recovery_needs_review",
                        "reservation_id": token,
                    })
        for item, token, reservation in known:
            if self._stop.is_set():
                return
            try:
                actual = reservation.get("settlement_units")
                if actual is None:
                    actual = self.record_intent(item["id"], token, 0, queued_only=True)
                    if actual is None:
                        continue
                if not self.settle(item["id"], token, reservation["kind"], actual):
                    logger.error({
                        "event": "key_quota_recovery_unconfirmed", "reservation_id": token,
                    })
            except Exception as exc:
                logger.error({
                    "event": "key_quota_recovery_failed",
                    "reservation_id": token, "error_type": type(exc).__name__,
                })
        if released:
            logger.info({
                "event": "key_concurrency_recovered", "released_slots": released,
            })

    def _recover_safely(self) -> None:
        try:
            # 每个实例都核对自身占位，不能被跨实例恢复锁的获胜者独占。
            with self._slot_lock:
                self._slot_cursor, released = self.concurrency.recover_finished_slots(
                    self.assert_active(), self._active_slots, after=self._slot_cursor,
                )
            if released:
                logger.info({
                    "event": "key_concurrency_finished_recovered",
                    "released_slots": released,
                })
        except Exception as exc:
            logger.error({
                "event": "key_concurrency_recovery_scan_failed",
                "error_type": type(exc).__name__,
            })
        try:
            self._recover()
        except Exception as exc:
            logger.error({
                "event": "key_quota_recovery_scan_failed",
                "error_type": type(exc).__name__,
            })

    def _run(self) -> None:
        next_recovery = 0.0
        while not self._stop.is_set():
            try:
                started = time.monotonic()
                self.assert_active()
                self.concurrency.heartbeat(self.instance_id, _LEASE_SECONDS)
                self._deadline = started + _LEASE_SECONDS - 2
            except Exception as exc:
                logger.error({
                    "event": "key_instance_heartbeat_failed",
                    "error_type": type(exc).__name__,
                })
                if isinstance(exc, InstanceLeaseLostError):
                    self._deadline = 0.0
                if time.monotonic() >= self._deadline:
                    # 不恢复已丢失的租约；新请求会快速失败。
                    return
            if time.monotonic() >= next_recovery:
                # 恢复 I/O 不占用心跳线程；单实例最多一个恢复工作线程。
                if self._recovery_thread is None or not self._recovery_thread.is_alive():
                    self._recovery_thread = threading.Thread(
                        target=self._recover_safely, name="user-key-recovery-scan", daemon=True,
                    )
                    self._recovery_thread.start()
                next_recovery = time.monotonic() + _RECOVERY_SECONDS
            if self._stop.wait(_HEARTBEAT_SECONDS):
                return

    def shutdown(self) -> None:
        self._stop.set()
        thread = self._thread
        if thread is not None:
            thread.join()
            self._thread = None
        if self._recovery_thread is not None:
            self._recovery_thread.join()
            self._recovery_thread = None
        if self.instance_id:
            try:
                self.concurrency.retire_instance(self.instance_id)
            except Exception as exc:
                logger.error({
                    "event": "key_instance_retirement_failed",
                    "error_type": type(exc).__name__,
                })
