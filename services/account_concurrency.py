from __future__ import annotations

from typing import Any, Mapping

from services.config import config


ACCOUNT_CONCURRENCY_MIN = 1
ACCOUNT_CONCURRENCY_MAX = 10
DEFAULT_ACCOUNT_CONCURRENCY = 1


def normalize_account_concurrency(
    value: object,
    default: int = DEFAULT_ACCOUNT_CONCURRENCY,
) -> int:
    """把账号并发值收敛到允许范围。"""
    try:
        parsed = int(float(str(value).strip()))
    except (TypeError, ValueError):
        parsed = int(default)
    return min(ACCOUNT_CONCURRENCY_MAX, max(ACCOUNT_CONCURRENCY_MIN, parsed))


def effective_account_concurrency(account: Mapping[str, Any]) -> int:
    """账号显式并发优先，未设置时使用全局默认并发。"""
    raw = account.get("concurrency")
    if raw is None or str(raw).strip() == "":
        raw = config.image_account_concurrency
    return normalize_account_concurrency(raw)
