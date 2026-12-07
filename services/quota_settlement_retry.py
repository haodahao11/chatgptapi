from __future__ import annotations

import logging
from collections.abc import Callable
from threading import Event, Lock

from services.bounded_task_runner import BoundedTaskRunner


logger = logging.getLogger(__name__)


class QuotaSettlementRetry:
    """共用有界执行器补偿运行期间的额度结算和并发释放，不承担重启恢复。"""

    def __init__(self) -> None:
        self._lock = Lock()
        self._stop = Event()
        self._runner: BoundedTaskRunner | None = None
        self._pending: set[tuple[str, str]] = set()

    def start(self) -> None:
        # 正常请求不启动线程；首次结算或并发释放失败时才创建执行器。
        with self._lock:
            self._stop.clear()

    def execute(self, key: tuple[str, str], settle: Callable[[], bool]) -> bool:
        with self._lock:
            if key in self._pending:
                return False
            self._pending.add(key)
        queued = False
        try:
            return settle()
        except (TypeError, ValueError):
            # 输入或预占结构错误不能靠重试修复。
            raise
        except Exception as exc:
            with self._lock:
                if not self._stop.is_set():
                    if self._runner is None:
                        self._runner = BoundedTaskRunner(
                            name="key-quota-settlement", max_workers=1, queue_size=255,
                        )
                    slot = self._runner.reserve()
                    if slot is not None:
                        queued = slot.commit(
                            self._retry, key, settle,
                            on_cancel=lambda _: self._cancel(key),
                        )
                        if not queued:
                            slot.rollback()
                            logger.error({
                                "event": "key_operation_retry_enqueue_failed",
                                "operation": self._operation(key), "reservation_id": key[1],
                            })
                        else:
                            logger.warning({
                                "event": "key_quota_settlement_retry_queued",
                                "operation": self._operation(key),
                                "reservation_id": key[1],
                                "error_type": type(exc).__name__,
                            })
                    else:
                        logger.error({
                            "event": "key_operation_retry_queue_full",
                            "operation": self._operation(key), "reservation_id": key[1],
                        })
            raise
        finally:
            if not queued:
                self._discard(key)

    @staticmethod
    def _operation(key: tuple[str, str]) -> str:
        return "concurrency_release" if key[0] == "concurrency_release" else "quota_settlement"

    def _discard(self, key: tuple[str, str]) -> None:
        with self._lock:
            self._pending.discard(key)
            runner = None
            if not self._pending:
                runner, self._runner = self._runner, None
        if runner is not None:
            # 队列清空后退出，避免失败发生过一次便常驻一个轮询线程。
            runner.shutdown(wait=False)

    def _cancel(self, key: tuple[str, str]) -> None:
        logger.error({
            "event": "key_quota_settlement_retry_cancelled",
            "operation": self._operation(key),
            "reservation_id": key[1],
        })
        self._discard(key)

    def _retry(self, key: tuple[str, str], settle: Callable[[], bool]) -> None:
        try:
            # 单个工作线程、最多三次退避重试，避免数据库故障时放大负载。
            error_type = ""
            for delay in (1.0, 2.0, 4.0):
                if self._stop.wait(delay):
                    return
                try:
                    if settle():
                        return
                except (TypeError, ValueError):
                    logger.error({
                        "event": "key_operation_retry_invalid",
                        "operation": self._operation(key), "reservation_id": key[1],
                    })
                    return
                except Exception as exc:
                    error_type = type(exc).__name__
                    continue
                # 明确无法结算（如预占已失效）时，继续重试没有意义。
                logger.error({
                    "event": "key_operation_retry_unconfirmed",
                    "operation": self._operation(key), "reservation_id": key[1],
                })
                return
            logger.error({
                "event": "key_quota_settlement_retry_exhausted",
                "operation": self._operation(key),
                "reservation_id": key[1],
                "error_type": error_type,
            })
        finally:
            self._discard(key)

    def shutdown(self) -> None:
        with self._lock:
            self._stop.set()
            runner, self._runner = self._runner, None
            pending = len(self._pending)
        if runner is not None:
            runner.shutdown_cancel_pending_and_wait()
        with self._lock:
            self._pending.clear()
        if pending:
            logger.error("停止密钥清理补偿时仍有 %s 个待处理操作", pending)


quota_settlement_retry = QuotaSettlementRetry()
