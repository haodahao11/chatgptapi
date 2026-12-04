from __future__ import annotations

from anyio.to_thread import current_default_thread_limiter

from services.realtime_monitor_service import realtime_monitor_service
from utils.log import logger


def apply_threadpool_capacity(tokens: int) -> int:
    """更新当前事件循环的 AnyIO 线程池容量及其监控投影。"""
    limiter = current_default_thread_limiter()
    previous = int(getattr(limiter, "total_tokens", 0) or 0)
    if previous != tokens:
        limiter.total_tokens = tokens
    realtime_monitor_service.set_threadpool(tokens=tokens, previous_tokens=previous)
    logger.info({
        "event": "runtime_threadpool_capacity_configured",
        "previous_tokens": previous,
        "tokens": tokens,
    })
    return previous
