from __future__ import annotations

import copy
import hashlib
import json
import threading
import time
from dataclasses import dataclass, field
from typing import Any, Callable, Iterable, Iterator

from services.config import config

CACHEABLE_TEXT_KEYS = {
    "frequency_penalty",
    "max_completion_tokens",
    "max_tokens",
    "metadata",
    "model",
    "presence_penalty",
    "reasoning",
    "reasoning_effort",
    "response_format",
    "seed",
    "stop",
    "temperature",
    "tool_choice",
    "tools",
    "top_p",
    "thinking_effort",
    "user",
}
INTERNAL_RESPONSE_KEYS = {
    "_account_email",
    "_conversation_id",
    "_call_id",
    "_image_urls",
    "_image_attempts",
}


@dataclass
class CacheEntry:
    expires_at: float
    value: Any


@dataclass
class InflightCall:
    condition: threading.Condition = field(default_factory=lambda: threading.Condition(threading.RLock()))
    done: bool = False
    value: Any = None
    error: BaseException | None = None


def _json_safe(value: Any) -> Any:
    if isinstance(value, bytes):
        return {"__bytes_sha256__": hashlib.sha256(value).hexdigest(), "length": len(value)}
    if isinstance(value, bytearray):
        data = bytes(value)
        return {"__bytes_sha256__": hashlib.sha256(data).hexdigest(), "length": len(data)}
    if isinstance(value, dict):
        return {str(key): _json_safe(item) for key, item in value.items()}
    if isinstance(value, (list, tuple)):
        return [_json_safe(item) for item in value]
    return value


def canonical_body(body: dict[str, Any], messages: list[dict[str, Any]], *, protocol: str, stream: bool) -> dict[str, Any]:
    payload = {key: body.get(key) for key in CACHEABLE_TEXT_KEYS if key in body}
    payload["protocol"] = protocol
    payload["messages"] = messages
    payload["stream"] = bool(stream)
    # 目标#355：显式把消息里附件的内容哈希并入 cache key，保证不同附件内容
    # 一定得到不同 key（_json_safe 已能哈希 bytes，但附件归一为引用对象后，
    # 内容哈希落在 sha256/id 字段，此处显式收集以防结构变化漏算）。
    attachment_hashes: list[str] = []
    for message in messages or []:
        content = message.get("content") if isinstance(message, dict) else None
        if not isinstance(content, list):
            continue
        for part in content:
            if not isinstance(part, dict):
                continue
            if str(part.get("type") or "") == "attachment":
                digest = str(part.get("sha256") or part.get("id") or "")
                if digest:
                    attachment_hashes.append(digest)
            for key in ("data", "file_data"):
                value = part.get(key)
                if isinstance(value, (bytes, bytearray)):
                    attachment_hashes.append(hashlib.sha256(bytes(value)).hexdigest())
    if attachment_hashes:
        payload["attachment_hashes"] = sorted(attachment_hashes)
    return payload


def cache_key(body: dict[str, Any], messages: list[dict[str, Any]], *, protocol: str, stream: bool) -> str:
    encoded = json.dumps(
        _json_safe(canonical_body(body, messages, protocol=protocol, stream=stream)),
        ensure_ascii=False,
        sort_keys=True,
        separators=(",", ":"),
    ).encode("utf-8")
    return hashlib.sha256(encoded).hexdigest()


def _message_signature(message: dict[str, Any]) -> str:
    return json.dumps(_json_safe(message), ensure_ascii=False, sort_keys=True, separators=(",", ":"))


def normalize_text_messages(messages: list[dict[str, Any]]) -> list[dict[str, Any]]:
    settings = config.get_chat_completion_cache_settings()
    if not settings.get("normalize_messages"):
        return messages

    normalized: list[dict[str, Any]] = []
    previous_signature = ""
    for message in messages:
        if settings.get("drop_assistant_history") and str(message.get("role") or "") == "assistant":
            continue
        signature = _message_signature(message)
        if settings.get("drop_adjacent_duplicates") and signature == previous_signature:
            continue
        normalized.append(message)
        previous_signature = signature
    return normalized


def _strip_internal_response_fields(value: Any) -> Any:
    if isinstance(value, dict):
        return {
            key: _strip_internal_response_fields(item)
            for key, item in value.items()
            if key not in INTERNAL_RESPONSE_KEYS
        }
    if isinstance(value, list):
        return [_strip_internal_response_fields(item) for item in value]
    return value


class ChatCompletionCache:
    def __init__(self) -> None:
        self._lock = threading.RLock()
        self._entries: dict[str, CacheEntry] = {}
        self._inflight: dict[str, InflightCall] = {}

    def clear(self) -> None:
        with self._lock:
            self._entries.clear()
            self._inflight.clear()

    def _settings(self) -> dict[str, object]:
        return config.get_chat_completion_cache_settings()

    def _prune_locked(self, now: float, max_entries: int) -> None:
        expired = [key for key, item in self._entries.items() if item.expires_at <= now]
        for key in expired:
            self._entries.pop(key, None)
        while len(self._entries) > max_entries:
            oldest_key = min(self._entries, key=lambda key: self._entries[key].expires_at)
            self._entries.pop(oldest_key, None)

    @staticmethod
    def _copy(value: Any) -> Any:
        return copy.deepcopy(value)

    def get_or_compute_response(self, key: str, compute: Callable[[], dict[str, Any]]) -> dict[str, Any]:
        settings = self._settings()
        if not settings.get("enabled") or int(settings.get("ttl_seconds") or 0) <= 0:
            return compute()

        now = time.time()
        max_entries = int(settings.get("max_entries") or 1)
        with self._lock:
            self._prune_locked(now, max_entries)
            entry = self._entries.get(key)
            if entry and entry.expires_at > now:
                return self._copy(entry.value)
            inflight = self._inflight.get(key) if settings.get("dedupe_inflight") else None
            if inflight is None:
                inflight = InflightCall()
                if settings.get("dedupe_inflight"):
                    self._inflight[key] = inflight
                owner = True
            else:
                owner = False

        if not owner:
            with inflight.condition:
                while not inflight.done:
                    inflight.condition.wait()
                if inflight.error:
                    raise inflight.error
                return self._copy(inflight.value)

        try:
            value = compute()
        except BaseException as exc:
            with self._lock:
                self._inflight.pop(key, None)
            with inflight.condition:
                inflight.error = exc
                inflight.done = True
                inflight.condition.notify_all()
            raise

        expires_at = time.time() + int(settings.get("ttl_seconds") or 0)
        with self._lock:
            cached_value = _strip_internal_response_fields(value)
            self._entries[key] = CacheEntry(expires_at=expires_at, value=self._copy(cached_value))
            self._prune_locked(time.time(), max_entries)
            self._inflight.pop(key, None)
        with inflight.condition:
            inflight.value = self._copy(cached_value)
            inflight.done = True
            inflight.condition.notify_all()
        return value

    def get_or_compute_stream(self, key: str, compute: Callable[[], Iterable[dict[str, Any]]]) -> Iterator[dict[str, Any]]:
        settings = self._settings()
        if (
            not settings.get("enabled")
            or not settings.get("stream_cache")
            or int(settings.get("ttl_seconds") or 0) <= 0
        ):
            yield from compute()
            return

        now = time.time()
        max_entries = int(settings.get("max_entries") or 1)
        cached_chunks: list[dict[str, Any]] | None = None
        with self._lock:
            self._prune_locked(now, max_entries)
            entry = self._entries.get(key)
            if entry and entry.expires_at > now:
                cached_chunks = self._copy(entry.value)
            else:
                inflight = self._inflight.get(key) if settings.get("dedupe_inflight") else None
                if inflight is None:
                    inflight = InflightCall()
                    if settings.get("dedupe_inflight"):
                        self._inflight[key] = inflight
                    owner = True
                else:
                    owner = False

        # 生成器可能暂停或由另一线程继续读取，输出数据时不能持有线程锁。
        if cached_chunks is not None:
            yield from cached_chunks
            return

        if not owner:
            with inflight.condition:
                while not inflight.done:
                    inflight.condition.wait()
                if inflight.error:
                    raise inflight.error
                cached_chunks = self._copy(inflight.value)
            yield from cached_chunks
            return

        chunks: list[dict[str, Any]] = []
        try:
            for chunk in compute():
                chunks.append(_strip_internal_response_fields(chunk))
                yield chunk
        except BaseException as exc:
            with self._lock:
                self._inflight.pop(key, None)
            with inflight.condition:
                inflight.error = exc
                inflight.done = True
                inflight.condition.notify_all()
            raise

        expires_at = time.time() + int(settings.get("ttl_seconds") or 0)
        with self._lock:
            self._entries[key] = CacheEntry(expires_at=expires_at, value=self._copy(chunks))
            self._prune_locked(time.time(), max_entries)
            self._inflight.pop(key, None)
        with inflight.condition:
            inflight.value = self._copy(chunks)
            inflight.done = True
            inflight.condition.notify_all()


chat_completion_cache = ChatCompletionCache()
