from __future__ import annotations

import base64
import os
import hashlib
import io
import json
import re
import time
import threading
import traceback
from concurrent.futures import (
    ThreadPoolExecutor,
    TimeoutError as FuturesTimeoutError,
    as_completed,
    wait,
)
from dataclasses import dataclass, field, replace
from typing import Any, Callable, Iterable, Iterator
from uuid import uuid4

import tiktoken
from curl_cffi.requests import exceptions as curl_exceptions
from fastapi import HTTPException
from PIL import Image, ImageOps

from services.account_service import ImageAccountSelectionError, account_service
from services.config import config
from services.image_failure import (
    ImageDownloadError,
    ImageFailure,
    ImageFailureError,
    ImageGenerationError,
    ImagePollTimeoutError,
    classify_conversation_failure,
    classify_image_exception,
    classify_message_facts,
    classify_task_failure,
    classify_upstream_message,
    extract_message_facts,
    image_failure,
    is_terminal_message_status,
    image_failure_priority,
    merge_message_failure,
    public_image_error_message,
    terminal_assistant_text,
)
from services.image_storage_service import image_storage_service
from services.image_upscale_service import upscale_image_if_needed
from services.openai_backend_api import OpenAIBackendAPI
from services.proxy_service import ImageEgressDeadlineError, proxy_settings
from services.realtime_monitor_service import realtime_monitor_service
from utils.helper import (
    close_iterator,
    IMAGE_MODELS,
    UpstreamHTTPError,
    extract_image_from_message_content,
    image_format_from_mime,
    image_mime_from_bytes,
    image_output_format_capabilities,
    is_codex_image_model,
    is_supported_image_model,
    normalize_image_output_format,
    resolve_image_output_format,
    split_image_model,
)
from utils.image_tokens import count_image_content_tokens, image_output_metadata, image_size_from_bytes
from utils.log import logger
from utils.diagnostics import diagnostic_excerpt, scrub_diagnostic_value
from utils.svg import svg_dimensions


MISSING_IMAGE_OPTION = object()


def _image_output_format(value: object) -> str | None:
    return normalize_image_output_format(value)


def validate_image_output_request(
        model: object,
        output_format: object = None,
        *,
        stream: bool = False,
        has_references: bool = False,
) -> None:
    """按统一格式能力校验模型、编辑和流式约束，非法请求返回 400。"""
    raw = str(output_format or "").strip()
    if not raw:
        return
    normalized = resolve_image_output_format(model, raw)
    capability = next(
        (item for item in image_output_format_capabilities(model) if item["value"] == normalized),
        None,
    )
    if capability is None:
        raise HTTPException(
            status_code=400,
            detail={"error": f"模型 {model} 当前不支持 {normalized.upper()} 输出"},
        )
    if stream and not capability["supports_stream"]:
        raise HTTPException(
            status_code=400,
            detail={"error": f"{normalized.upper()} 输出不支持 stream=true"},
        )
    if has_references and not capability["supports_edit"]:
        raise HTTPException(
            status_code=400,
            detail={"error": f"{normalized.upper()} 输出仅支持文生图"},
        )


def _monitor_image_stage(request: "ConversationRequest", event: str, **data: Any) -> None:
    if request.trace_image_perf and request.call_id:
        if request.monitor_attempt > 0 and "attempt" not in data:
            data["attempt"] = request.monitor_attempt
        realtime_monitor_service.stage(request.call_id, event, model=request.model, **data)


def _capture_failed_image_attempts(request: "ConversationRequest", exc: Exception) -> None:
    if not request.trace_image_perf or not request.call_id:
        return
    realtime_monitor_service.capture_image_attempts(
        request.call_id,
        getattr(exc, "image_attempts", None),
    )


def _elapsed_ms(started: float) -> int:
    return int((time.perf_counter() - started) * 1000)


def _proxy_hash(proxy_url: object) -> str:
    value = str(proxy_url or "").strip()
    if not value:
        return "direct"
    return hashlib.sha1(value.encode("utf-8")).hexdigest()[:8]


def _backend_egress_data(backend: OpenAIBackendAPI) -> dict[str, Any]:
    profile = getattr(backend, "proxy_profile", None)
    proxy_url = getattr(profile, "proxy_url", "") if profile else ""
    return {
        "proxy_source": str(getattr(profile, "proxy_source", "") or "direct"),
        "proxy_hash": _proxy_hash(proxy_url),
        "egress_key": str(getattr(profile, "egress_key", "") or "direct"),
        "egress_label": str(getattr(profile, "egress_label", "") or ""),
        "proxy_group_id": str(getattr(profile, "proxy_group_id", "") or ""),
        "proxy_node_id": str(getattr(profile, "proxy_node_id", "") or ""),
        "proxy_node_name": str(getattr(profile, "proxy_node_name", "") or ""),
        "image_egress_limit": int(getattr(profile, "image_concurrency_limit", 0) or 0),
        "has_proxy": bool(proxy_url),
        "egress_mode": str(getattr(profile, "egress_mode", "") or "direct"),
    }


def _backend_http_timing_data(backend: OpenAIBackendAPI | None, name: str = "image_generation_stream") -> dict[str, Any]:
    if backend is None or not hasattr(backend, "pop_http_timing"):
        return {}
    try:
        return backend.pop_http_timing(name)
    except Exception:
        return {}


def _backend_image_result_timing_data(
        backend: OpenAIBackendAPI | None,
        fallback_resolve_ms: int,
) -> dict[str, int]:
    if backend is not None and hasattr(backend, "pop_image_result_timing"):
        try:
            timing = backend.pop_image_result_timing()
        except Exception:
            timing = {}
        if isinstance(timing, dict):
            normalized = {
                str(key): max(0, int(value or 0))
                for key, value in timing.items()
                if str(key).endswith("_ms") and int(value or 0) > 0
            }
            if normalized:
                return normalized
    return {"resolve_ms": max(0, int(fallback_resolve_ms))}


_IMAGE_PROGRESS_STAGE_EVENTS = {
    "uploading": "image_uploading",
    "bootstrapping": "image_bootstrapping",
    "getting_token": "image_getting_token",
    "preparing_conversation": "image_preparing_conversation",
    "starting_generation": "image_starting_generation",
    "generating": "image_generating",
    "waiting_result": "image_poll_waiting",
    "querying_result": "image_poll_querying",
    "query_failed": "image_poll_query_failed",
    "query_completed": "image_poll_query_done",
    "resolving": "image_resolving",
}

_IMAGE_PROGRESS_DURATION_KEYS = {
    "uploading": "upload_ms",
    "bootstrapping": "bootstrap_ms",
    "getting_token": "requirements_ms",
    "preparing_conversation": "prepare_conversation_ms",
    "starting_generation": "generation_start_ms",
}


def _image_progress_callback_with_monitor(
        request: "ConversationRequest",
        index: int,
        total: int,
        account_email_getter: Callable[[], str],
) -> Callable[..., None]:
    original_callback = request.progress_callback
    last_step = ""
    last_step_started = time.perf_counter()

    def report(step: str, **diagnostic: Any) -> None:
        nonlocal last_step, last_step_started
        now = time.perf_counter()
        step_name = str(step or "").strip()
        if step_name == last_step and not diagnostic:
            return
        data: dict[str, Any] = {
            "index": index,
            "total": total,
        }
        data.update(diagnostic)
        account_email = account_email_getter()
        if account_email:
            data["account_email"] = account_email
        duration_key = _IMAGE_PROGRESS_DURATION_KEYS.get(last_step)
        if duration_key:
            data[duration_key] = int((now - last_step_started) * 1000)
        stage_event = _IMAGE_PROGRESS_STAGE_EVENTS.get(step_name)
        if stage_event:
            _monitor_image_stage(request, stage_event, **data)
        last_step = step_name
        last_step_started = now
        # 查询细分阶段只供诊断使用，避免额外更新用户任务进度和触发无效刷新。
        if original_callback and step_name not in {"waiting_result", "querying_result", "query_failed", "query_completed", "resolving"}:
            original_callback(step_name)

    return report


def _resolve_image_urls_with_monitor(
        backend: OpenAIBackendAPI,
        request: "ConversationRequest",
        conversation_id: str,
        file_ids: list[str],
        sediment_ids: list[str],
        index: int,
        total: int,
        path: str = "",
        **kwargs: Any,
) -> list[str]:
    resolve_started = time.perf_counter()
    try:
        image_urls = backend.resolve_conversation_image_urls(
            conversation_id,
            file_ids,
            sediment_ids,
            **kwargs,
        )
    except Exception as exc:
        if request.trace_image_perf:
            result_timing = _backend_image_result_timing_data(
                backend,
                _elapsed_ms(resolve_started),
            )
            _monitor_image_stage(
                request,
                "image_resolve_failed",
                conversation_id=conversation_id,
                index=index,
                total=total,
                status="failed",
                upstream_error=diagnostic_excerpt(repr(exc), 1000),
                **result_timing,
            )
            log_payload: dict[str, Any] = {
                "event": "image_resolve_failed",
                "call_id": request.call_id,
                "conversation_id": conversation_id,
                "error": repr(exc)[:300],
                **result_timing,
            }
            if path:
                log_payload["path"] = path
            logger.warning(log_payload)
        raise
    if request.trace_image_perf:
        result_timing = _backend_image_result_timing_data(
            backend,
            _elapsed_ms(resolve_started),
        )
        _monitor_image_stage(
            request,
            "image_resolve_done",
            conversation_id=conversation_id,
            url_count=len(image_urls),
            index=index,
            total=total,
            **result_timing,
        )
        log_payload = {
            "event": "image_resolve_done",
            "call_id": request.call_id,
            "conversation_id": conversation_id,
            "url_count": len(image_urls),
            **result_timing,
        }
        if path:
            log_payload["path"] = path
        logger.info(log_payload)
    return image_urls


def _download_image_bytes_with_monitor(
        backend: OpenAIBackendAPI,
        request: "ConversationRequest",
        conversation_id: str,
        image_urls: list[str],
        index: int,
        total: int,
        path: str = "",
) -> list[bytes]:
    download_started = time.perf_counter()
    if image_urls:
        backend.image_generation_completed = True
    _monitor_image_stage(request, "image_downloading", index=index, total=total)
    try:
        downloaded_images = backend.download_image_bytes(image_urls)
    except Exception as exc:
        if not getattr(exc, "conversation_id", ""):
            setattr(exc, "conversation_id", conversation_id)
        if request.trace_image_perf:
            download_ms = _elapsed_ms(download_started)
            _monitor_image_stage(
                request,
                "image_download_failed",
                conversation_id=conversation_id,
                download_ms=download_ms,
                url_count=len(image_urls),
                index=index,
                total=total,
                status="failed",
                upstream_error=diagnostic_excerpt(repr(exc), 1000),
            )
            log_payload: dict[str, Any] = {
                "event": "image_download_failed",
                "call_id": request.call_id,
                "conversation_id": conversation_id,
                "download_ms": download_ms,
                "url_count": len(image_urls),
                "error": repr(exc)[:300],
            }
            if path:
                log_payload["path"] = path
            logger.warning(log_payload)
        raise
    if request.trace_image_perf:
        download_ms = _elapsed_ms(download_started)
        download_bytes = sum(len(image) for image in downloaded_images)
        download_kbps = int((download_bytes / 1024) / (download_ms / 1000)) if download_ms > 0 else 0
        _monitor_image_stage(
            request,
            "image_download_done",
            conversation_id=conversation_id,
            download_ms=download_ms,
            download_bytes=download_bytes,
            download_kbps=download_kbps,
            url_count=len(image_urls),
            image_count=len(downloaded_images),
            index=index,
            total=total,
        )
        log_payload = {
            "event": "image_download_done",
            "call_id": request.call_id,
            "conversation_id": conversation_id,
            "download_ms": download_ms,
            "download_bytes": download_bytes,
            "download_kbps": download_kbps,
            "url_count": len(image_urls),
            "image_count": len(downloaded_images),
        }
        if path:
            log_payload["path"] = path
        logger.info(log_payload)
    return downloaded_images


def is_token_invalid_error(message: str) -> bool:
    text = str(message or "").lower()
    return (
        "token_invalidated" in text
        or "token_revoked" in text
        or "authentication token has been invalidated" in text
        or "invalidated oauth token" in text
    )


def encode_images(images: Iterable[tuple[bytes, str, str]]) -> list[str]:
    return [base64.b64encode(data).decode("ascii") for data, _, _ in images if data]


def save_image_bytes(
        image_data: bytes,
        base_url: str | None = None,
        *,
        mime_type: str | None = None,
        deadline_monotonic: float | None = None,
) -> str:
    """落盘图片字节并把真实 MIME 传给存储层（GIF 保存为 .gif / image/gif）。"""
    last_error: Exception | None = None
    for attempt in range(2):
        try:
            return image_storage_service.save(
                image_data,
                base_url,
                mime_type=mime_type,
                deadline_monotonic=deadline_monotonic,
            ).url
        except ImageFailureError as exc:
            if exc.failure.code == "task_interrupted":
                raise
            last_error = exc
        except Exception as exc:
            last_error = exc
        logger.warning({
            "event": "image_result_storage_retry" if attempt == 0 else "image_result_storage_failed",
            "attempt": attempt + 1,
            "error": diagnostic_excerpt(repr(last_error), 500),
        })
    raise ImageDownloadError(
        f"image result storage failed: {diagnostic_excerpt(last_error, 500)}"
    ) from last_error


def message_text(content: Any) -> str:
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        parts = []
        for item in content:
            if isinstance(item, str):
                parts.append(item)
            elif isinstance(item, dict) and str(item.get("type") or "") in {"text", "input_text", "output_text"}:
                parts.append(str(item.get("text") or ""))
        return "".join(parts)
    return ""


# --- 目标#355 文档附件解析（与图片链解耦）---------------------------------
# 外部三种常见 part 写法统一归一成内部 {type:'attachment', ...} 引用对象：
#   {type:'file',       file:{file_id|id, name|filename, size, mime|mime_type}}
#   {type:'input_file', filename, file_data:'data:...;base64,...'|base64|bytes}
#   {type:'document',   ...}
# 内联数据落 attachment_store（白名单/体积/去重），只保留引用、不把大 bytes
# 带进压缩/缓存链；带 file_id 的引用直接沿用；未知 part 原样保留不静默丢弃。
_ATTACHMENT_PART_TYPES = {"file", "input_file", "document"}
_TEXT_PART_TYPES = {"text", "input_text", "output_text", "image", "input_image"}
_HISTORICAL_MEDIA_PART_TYPES = {
    "attachment", "document", "file", "image", "image_url", "input_file", "input_image",
}


def strip_historical_media(messages: object) -> list[dict[str, Any]]:
    """移除当前用户消息之前的图片与文件载荷，保留历史文字和消息结构。"""
    if not isinstance(messages, list):
        return []
    last_user_index = next(
        (
            index
            for index in range(len(messages) - 1, -1, -1)
            if isinstance(messages[index], dict)
            and str(messages[index].get("role") or "user").strip().lower() == "user"
        ),
        None,
    )
    if last_user_index is None:
        return messages

    result = list(messages)
    for index, message in enumerate(messages[:last_user_index]):
        if not isinstance(message, dict):
            continue
        content = message.get("content")
        if isinstance(content, str):
            if content.lstrip().lower().startswith("data:"):
                result[index] = {**message, "content": "[historical media omitted]"}
            continue
        if not isinstance(content, list):
            continue

        retained_parts = []
        changed = False
        for part in content:
            if not isinstance(part, dict):
                retained_parts.append(part)
                continue
            part_type = str(part.get("type") or "").strip().lower()
            data = part.get("data")
            image_url = part.get("image_url")
            has_file_payload = any(
                key in part for key in ("file_data", "file_id", "attachment_id", "base64")
            )
            has_inline_media = isinstance(data, (bytes, bytearray)) or (
                isinstance(data, str) and data.lstrip().lower().startswith("data:")
            ) or (isinstance(image_url, str) and image_url.lstrip().lower().startswith("data:"))
            if part_type in _HISTORICAL_MEDIA_PART_TYPES or has_file_payload or has_inline_media:
                changed = True
                continue
            if part_type in {"text", "input_text", "output_text"}:
                text = str(part.get("text") or "")
                if text.lstrip().lower().startswith("data:"):
                    changed = True
                    continue
            retained_parts.append(part)

        if changed:
            result[index] = {
                **message,
                "content": retained_parts or "[historical media omitted]",
            }
    return result


def _as_attachment_int(value: Any, default: int = 0) -> int:
    try:
        return int(value)
    except (TypeError, ValueError):
        return default


def _decode_inline_file_data(value: Any) -> bytes | None:
    """data URL / 纯 base64 / bytes -> bytes；非内联数据返回 None。"""
    if isinstance(value, (bytes, bytearray)):
        return bytes(value)
    if not isinstance(value, str) or not value:
        return None
    raw = value
    if raw.startswith("data:"):
        head, _, payload = raw.partition(",")
        if ";base64" not in head.lower():
            return None
        raw = payload
    try:
        return base64.b64decode(raw, validate=True)
    except Exception:
        return None


def _coerce_attachment_part(part: Any) -> dict[str, Any] | None:
    """把 file/input_file/document/attachment part 归一成附件引用对象。
    非附件 part 返回 None（调用方据此把未知 part 原样保留，绝不静默丢弃）。"""
    if not isinstance(part, dict):
        return None
    ptype = str(part.get("type") or "").strip().lower()
    if ptype == "attachment":
        return dict(part)  # 已归一，幂等（conversation_events 会二次 normalize）
    if ptype not in _ATTACHMENT_PART_TYPES:
        return None
    inner = part.get("file") if isinstance(part.get("file"), dict) else {}

    def pick(*keys: str) -> Any:
        for key in keys:
            for src in (inner, part):
                value = src.get(key)
                if value not in (None, ""):
                    return value
        return None

    name = str(pick("name", "filename", "file_name") or "attachment.bin")
    size = _as_attachment_int(pick("size", "file_size", "size_bytes"), 0)
    mime = str(pick("mime", "mime_type", "mimetype", "content_type") or "")
    file_id = str(pick("file_id", "id", "attachment_id") or "")
    sha256 = str(pick("sha256", "content_hash") or "")
    inline = _decode_inline_file_data(
        inner.get("file_data") or inner.get("data")
        or part.get("file_data") or part.get("data") or part.get("base64")
    )
    if inline is not None:
        # 局部 import 避免 protocol 层与 services 层的加载期循环依赖。
        from services import attachment_store
        meta = attachment_store.save(inline, name, mime or None)
        return {
            "type": "attachment",
            "id": meta["id"],
            "name": meta["name"],
            "size": meta["size"],
            "mime": meta["mime"],
            "sha256": meta["sha256"],
            "source": "local",
        }
    if file_id:
        return {
            "type": "attachment",
            "id": file_id,
            "name": name,
            "size": size,
            "mime": mime or "application/octet-stream",
            "sha256": sha256 or file_id,
            "source": "local" if file_id.startswith("att_") else "upstream",
        }
    # 无法解析也产出引用对象（带 error），由上游层给明确错误，绝不静默吞掉。
    return {
        "type": "attachment",
        "id": "",
        "name": name,
        "size": size,
        "mime": mime or "application/octet-stream",
        "sha256": sha256,
        "error": "attachment payload missing (no file_id and no inline data)",
    }


def normalize_messages(messages: object, system: Any = None) -> list[dict[str, Any]]:
    normalized = []
    if config.global_system_prompt:
        normalized.append({"role": "system", "content": config.global_system_prompt})
    system_text = message_text(system)
    if system_text:
        normalized.append({"role": "system", "content": system_text})
    if isinstance(messages, list):
        for message in messages:
            if not isinstance(message, dict):
                continue
            role = message.get("role", "user")
            content = message.get("content", "")
            text = message_text(content)
            images: list[tuple[bytes, str]] = []
            if role == "user":
                images.extend(extract_image_from_message_content(content))
                if isinstance(content, list):
                    for part in content:
                        if not isinstance(part, dict) or part.get("type") != "image":
                            continue
                        data = part.get("data")
                        if isinstance(data, (bytes, bytearray)) and all(existing[0] != bytes(data) for existing in images):
                            images.append((bytes(data), str(part.get("mime") or "image/png")))
            attachments: list[dict[str, Any]] = []
            unknown_parts: list[Any] = []
            if role == "user" and isinstance(content, list):
                for part in content:
                    att = _coerce_attachment_part(part)
                    if att is not None:
                        attachments.append(att)
                    elif isinstance(part, dict) and str(part.get("type") or "") not in _TEXT_PART_TYPES:
                        unknown_parts.append(part)  # 未知 part 原样保留
            if images or attachments:
                parts: list[Any] = []
                if text:
                    parts.append({"type": "text", "text": text})
                for data, mime in images:
                    parts.append({"type": "image", "data": data, "mime": mime})
                for att in attachments:
                    parts.append(att)
                # 仅在含附件的消息里保留未知 part：纯图片/纯文本消息形态逐字不变。
                if attachments:
                    for unk in unknown_parts:
                        parts.append(unk)
                normalized.append({"role": role, "content": parts})
            else:
                normalized.append({"role": role, "content": text})
    return normalized


def prompt_with_global_system(prompt: str) -> str:
    return f"{config.global_system_prompt}\n\n{prompt}" if config.global_system_prompt else prompt


def assistant_history_text(messages: list[dict[str, Any]]) -> str:
    return "".join(str(item.get("content") or "") for item in messages if item.get("role") == "assistant")


def assistant_history_messages(messages: list[dict[str, Any]]) -> list[str]:
    return [str(item.get("content") or "") for item in messages if item.get("role") == "assistant" and item.get("content")]


# 上游 conversation 请求体有大小限制；超长历史会直接返回 413。
MAX_UPSTREAM_TEXT_CHARS = 24_000
MAX_UPSTREAM_MESSAGE_CHARS = 12_000


def _message_char_count(message: dict[str, Any]) -> int:
    content = message.get("content")
    if isinstance(content, str):
        return len(content)
    if isinstance(content, list):
        total = 0
        for part in content:
            if isinstance(part, dict):
                if str(part.get("type") or "") == "attachment":
                    # 目标#355：附件按其 size 计入字符预算，绝不当作「空文本可丢历史」；
                    # 引用对象本身（id/name/sha256）也计入，压缩时整条原子保留。
                    total += _as_attachment_int(part.get("size"), 64) + len(str(part.get("id") or ""))
                    total += len(str(part.get("name") or "")) + len(str(part.get("sha256") or ""))
                else:
                    total += len(str(part.get("text") or ""))
            else:
                total += len(str(part))
        return total
    return 0


def _truncate_message_content(message: dict[str, Any], limit: int) -> dict[str, Any]:
    content = message.get("content")
    if not isinstance(content, str) or len(content) <= limit:
        return message
    role = str(message.get("role") or "").strip().lower()
    # 助手历史保留尾部，通常是最近一次有效回答；用户输入保留开头。
    clipped = content[-limit:] if role == "assistant" else content[:limit]
    return {**message, "content": clipped}


# ---------------------------------------------------------------------------
# token 预算上下文压缩（仅 conversation_events 的 `if not image_model` 分支使用）
# 复用本文件已有 encoding_for_model / count_message_text_tokens /
# count_message_tokens / count_text_tokens 做 tiktoken token 预算。
# ---------------------------------------------------------------------------


def _env_int(name: str, default: int, floor: int, ceiling: int) -> int:
    try:
        value = int(os.environ.get(name, default))
    except (TypeError, ValueError):
        value = default
    return max(floor, min(ceiling, value))


CONTEXT_TOKEN_BUDGET = _env_int("CHATGPT2API_CONTEXT_TOKEN_BUDGET", 28_000, 2_000, 200_000)
KEEP_RECENT_TURNS = _env_int("CHATGPT2API_CONTEXT_KEEP_RECENT_TURNS", 6, 1, 50)
MIN_BUDGET_FLOOR = 2_000
# 超长 system 单条限额（保留全部 system，不丢任何一条）
MAX_SYSTEM_MESSAGE_CHARS = MAX_UPSTREAM_MESSAGE_CHARS
_COMPACT_MARKER = "[context compacted:"
_CLIP_MARKER = "\n…[content clipped]…\n"


def _clip_text_head_tail(text: str, limit: int) -> str:
    """头尾等半保留 + marker；仅用于旧消息 / system 的单条字符兜底，绝不作用于 content 数组。"""
    if len(text) <= limit:
        return text
    keep = max(0, limit - len(_CLIP_MARKER))
    head = keep // 2
    tail = keep - head
    return text[:head] + _CLIP_MARKER + (text[-tail:] if tail else "")


def _coerce_legal_message(message: dict[str, Any]) -> dict[str, Any]:
    """浅拷贝并保证 content ∈ str | list[dict]，禁止 None；多模态数组原子保护
    （整条留或占位替换，禁止 parts[:k] 半切片）；保留 tool_calls/tool_call_id 等字段。"""
    if not isinstance(message, dict):
        return {"role": "user", "content": str(message)}
    item = dict(message)
    content = item.get("content")
    if content is None:
        item["content"] = ""
    elif isinstance(content, str):
        pass
    elif isinstance(content, list):
        if content and all(isinstance(part, dict) for part in content):
            item["content"] = list(content)  # 原子保留，不切片、不丢 image/file part
        else:
            item["content"] = "[attachment omitted]"  # 整条占位替换
    else:
        item["content"] = str(content)
    return item


def _group_into_turns(conversation: list[dict[str, Any]]) -> list[list[dict[str, Any]]]:
    """压缩单元 = 完整轮：以 role=user 起新轮，其后连续 assistant/tool/其它消息归入同组。
    assistant.tool_calls 与其后 role=tool 结果天然成组留 / 成组丢，绝不留孤儿 tool。"""
    groups: list[list[dict[str, Any]]] = []
    current: list[dict[str, Any]] | None = None
    for item in conversation:
        role = str(item.get("role") or "").strip().lower()
        if role == "user" or current is None:
            if current:
                groups.append(current)
            current = [item]
        else:
            current.append(item)
    if current:
        groups.append(current)
    return groups


def _flatten_groups(groups: list[list[dict[str, Any]]]) -> list[dict[str, Any]]:
    return [item for group in groups for item in group]


def _log_compaction(tokens_before: int, tokens_after: int, dropped_turns: int, kept_recent: int) -> None:
    # 结构化日志只记统计，绝不打印正文 / base64
    try:
        logger.info({
            "event": "context_compact",
            "compacted": True,
            "tokens_before": tokens_before,
            "tokens_after": tokens_after,
            "dropped_turns": dropped_turns,
            "kept_recent": kept_recent,
            "reason": "token_budget",
        })
    except Exception:
        pass


def compact_text_messages(
    messages: list[dict[str, Any]], model: str = "auto"
) -> list[dict[str, Any]]:
    """按 token 预算裁剪 / 纯离线确定性滚动摘要，压缩发往上游的纯文本 messages。
    - 短对话 tokens<=预算：原样 return，零行为变化。
    - 只作用于 conversation_events 的 `if not image_model` 分支（调用点保持 gate）。
    - 纯函数 / 浅拷贝 / 幂等；不改 SSE / 用量 / 缓存 / system_hints。
    """
    if not messages:
        return messages
    # 幂等：识别本函数生成的摘要标记，避免二次压缩造成摘要套摘要 / 震荡。
    if any(
        isinstance(item, dict)
        and isinstance(item.get("content"), str)
        and item["content"].startswith(_COMPACT_MARKER)
        for item in messages
    ):
        return [_coerce_legal_message(item) for item in messages]  # 只做确定性合法性净化
    tokens_before = count_message_tokens(messages, model)
    if tokens_before <= CONTEXT_TOKEN_BUDGET:
        return messages  # 短对话零行为变化

    prepared = [_coerce_legal_message(item) for item in messages]
    system_messages = [item for item in prepared if str(item.get("role") or "").strip().lower() == "system"]
    for item in system_messages:
        if isinstance(item.get("content"), str) and len(item["content"]) > MAX_SYSTEM_MESSAGE_CHARS:
            item["content"] = _clip_text_head_tail(item["content"], MAX_SYSTEM_MESSAGE_CHARS)
    conversation = [item for item in prepared if str(item.get("role") or "").strip().lower() != "system"]
    if not conversation:
        return system_messages

    groups = _group_into_turns(conversation)
    keep = min(KEEP_RECENT_TURNS, len(groups))
    pinned = groups[len(groups) - keep:]  # 最近 N 轮 + 当前轮（最后一组）逐字保留
    older = groups[: len(groups) - keep]

    system_tokens = count_message_tokens(system_messages, model)
    pinned_tokens = count_message_tokens(_flatten_groups(pinned), model)
    system_chars = sum(_message_char_count(item) for item in system_messages)
    pinned_chars = sum(_message_char_count(item) for item in _flatten_groups(pinned))
    token_budget = max(MIN_BUDGET_FLOOR, CONTEXT_TOKEN_BUDGET - system_tokens - pinned_tokens)
    char_budget = max(2_000, MAX_UPSTREAM_TEXT_CHARS - system_chars - pinned_chars)

    kept: list[list[dict[str, Any]]] = []
    dropped_turns = 0
    for group in reversed(older):  # 从较新到较旧决定整组留 / 整组丢
        t = count_message_tokens(group, model)
        c = sum(_message_char_count(item) for item in group)
        if t <= token_budget and c <= char_budget:
            kept.append(group)
            token_budget -= t
            char_budget -= c
        else:
            dropped_turns += 1  # 整组丢，绝不半裁一轮 / 绝不拆 tool 配对
    kept.reverse()

    summary: list[dict[str, Any]] = []
    if dropped_turns:
        summary = [{
            "role": "user",
            "content": (
                f"{_COMPACT_MARKER} {dropped_turns} earlier turns omitted; "
                f"retained system + last {len(pinned)} turns]"
            ),
        }]

    # 字符硬上限兜底：仅对「旧轮 / 被保留的非当前轮」的超长单条 str 做头尾保留；
    # 当前轮（最后一组）与多模态 content 数组一律逐字保留、不裁、不切片。
    protected_last = pinned[-1] if pinned else []
    protected_ids = {id(item) for item in protected_last}
    trimmed_kept: list[dict[str, Any]] = []
    for item in _flatten_groups(kept):
        content = item.get("content")
        if (
            isinstance(content, str)
            and len(content) > MAX_UPSTREAM_MESSAGE_CHARS
            and id(item) not in protected_ids
        ):
            item = {**item, "content": _clip_text_head_tail(content, MAX_UPSTREAM_MESSAGE_CHARS)}
        trimmed_kept.append(item)

    out = system_messages + summary + trimmed_kept + _flatten_groups(pinned)
    # 首非 system 必须是 user（不重排、不合并相邻同 role）
    first_non_system = next(
        (i for i, m in enumerate(out) if str(m.get("role") or "").strip().lower() != "system"),
        None,
    )
    if first_non_system is not None and str(out[first_non_system].get("role") or "").strip().lower() != "user":
        out.insert(first_non_system, {"role": "user", "content": "[context]"})
    out = [_coerce_legal_message(item) for item in out]
    tokens_after = count_message_tokens(out, model)
    _log_compaction(tokens_before, tokens_after, dropped_turns, len(pinned))
    return out


def _prompt_option_value(value: object) -> str:
    if value is None:
        return "null"
    if isinstance(value, bool):
        return "true" if value else "false"
    return str(value)


def build_image_prompt(
        prompt: str,
        size: str | None,
        quality: str = "auto",
        output_format: object = None,
        frame_count: object = MISSING_IMAGE_OPTION,
        frame_duration_ms: object = MISSING_IMAGE_OPTION,
) -> str:
    hints = []
    option_hints = []
    if size:
        hints.append(f"输出图片尺寸为 {size}。")
    if quality:
        hints.append(f"输出图片质量为 {quality}。")
    normalized_format = _image_output_format(output_format)
    if normalized_format:
        option_hints.append(f"生成格式为 {normalized_format}。")
        if normalized_format == "svg":
            option_hints.append(
                "请直接返回完整的 SVG XML（从 <svg 开始到 </svg> 结束），"
                "禁止脚本、外部资源和嵌入式位图，并包含有效的 width/height 或 viewBox。"
            )
    if frame_count is not MISSING_IMAGE_OPTION:
        option_hints.append(f"frame_count: {_prompt_option_value(frame_count)}")
    if frame_duration_ms is not MISSING_IMAGE_OPTION:
        option_hints.append(f"frame_duration_ms: {_prompt_option_value(frame_duration_ms)}")
    suffix = "".join(hints)
    if option_hints:
        suffix += ("\n" if suffix else "") + "\n".join(option_hints)
    return f"{prompt.strip()}\n\n{suffix}" if suffix else prompt


def append_svg_prompt(prompt: str) -> str:
    """为文字模型补充 SVG 输出要求，不修改调用方原始 prompt。"""
    return (
        f"{str(prompt or '').rstrip()}\n\n"
        "生成格式为 svg。\n"
        "请在回复正文中直接包含完整的 SVG XML（从 <svg 开始到 </svg> 结束），"
        "不要只返回下载链接、下载按钮或文字说明；禁止脚本、外部资源和嵌入式位图，"
        "必须包含有效的 width/height 或 viewBox。"
    )


def extract_svg_document_from_text(text: str) -> bytes | None:
    """提取并校验回复中的第一个完整静态 SVG 文档。"""
    source = str(text or "")
    lower = source.lower()
    offset = 0
    while True:
        start = lower.find("<svg", offset)
        if start < 0:
            return None
        end_marker = lower.find("</svg>", start)
        if end_marker < 0:
            return None
        candidate = source[start:end_marker + len("</svg>")].strip().encode("utf-8")
        if svg_dimensions(candidate) is not None:
            return candidate
        offset = start + len("<svg")


def encoding_for_model(model: str):
    try:
        return tiktoken.encoding_for_model(model)
    except KeyError:
        try:
            return tiktoken.get_encoding("o200k_base")
        except KeyError:
            return tiktoken.get_encoding("cl100k_base")


def count_message_image_tokens(messages: list[dict[str, Any]], model: str) -> int:
    return sum(count_image_content_tokens(message.get("content"), model) for message in messages)


def count_message_text_tokens(messages: list[dict[str, Any]], model: str) -> int:
    encoding = encoding_for_model(model)
    total = 0
    for message in messages:
        total += 3
        for key, value in message.items():
            if key == "content" and isinstance(value, list):
                total += len(encoding.encode(message_text(value)))
            elif isinstance(value, str):
                total += len(encoding.encode(value))
            else:
                continue
            if key == "name":
                total += 1
    return total + 3


def count_message_tokens(messages: list[dict[str, Any]], model: str) -> int:
    return count_message_text_tokens(messages, model) + count_message_image_tokens(messages, model)


def count_text_tokens(text: str, model: str) -> int:
    return len(encoding_for_model(model).encode(text))


def convert_image_bytes(image_data: bytes, output_format: object) -> bytes:
    """按请求格式重新编码静态图片，JPEG 的透明区域使用白色背景。"""
    normalized = normalize_image_output_format(output_format)
    if normalized not in {"png", "jpeg", "webp"}:
        return image_data
    try:
        with Image.open(io.BytesIO(image_data)) as source:
            source.seek(0)
            image = ImageOps.exif_transpose(source)
        output = io.BytesIO()
        if normalized == "jpeg":
            if image.mode in {"RGBA", "LA", "PA"} or "transparency" in image.info:
                rgba = image.convert("RGBA")
                background = Image.new("RGB", rgba.size, (255, 255, 255))
                background.paste(rgba, mask=rgba.getchannel("A"))
                image = background
            elif image.mode not in {"RGB", "L"}:
                image = image.convert("RGB")
            image.save(output, format="JPEG", quality=95, subsampling=0)
        elif normalized == "webp":
            if image.mode not in {"RGB", "RGBA"}:
                image = image.convert("RGBA" if "transparency" in image.info or "A" in image.getbands() else "RGB")
            image.save(output, format="WEBP", quality=95, method=4)
        else:
            if image.mode not in {"1", "L", "LA", "P", "RGB", "RGBA", "I", "I;16"}:
                image = image.convert("RGBA" if "A" in image.getbands() else "RGB")
            image.save(output, format="PNG", optimize=True)
        return output.getvalue()
    except Exception as exc:
        raise ImageDownloadError(f"图片转换为 {normalized.upper()} 失败") from exc


def format_image_result(
    items: list[dict[str, Any]],
    prompt: str,
    response_format: str,
    base_url: str | None = None,
    created: int | None = None,
    message: str = "",
    requested_size: str | None = None,
    deadline_monotonic: float | None = None,
    output_format: object = None,
) -> dict[str, Any]:
    data: list[dict[str, Any]] = []
    image_urls: list[str] = []
    normalized_format = _image_output_format(output_format)
    candidates: list[tuple[bytes, str, str]] = []
    rejected_images: list[dict[str, Any]] = []
    rejected_image_count = 0
    for item_index, item in enumerate(items, start=1):
        # 下载和 SVG 生成路径已有原始字节，避免内部 Base64 编码后立即解码。
        image_bytes = item.get("image_bytes")
        if not isinstance(image_bytes, bytes):
            b64_json = str(item.get("b64_json") or "").strip()
            if not b64_json:
                continue
            image_bytes = base64.b64decode(b64_json)
        revised_prompt = str(item.get("revised_prompt") or prompt).strip() or prompt
        # 文件头优先，避免沿用上游错误或转换前的 MIME。
        item_mime = str(item.get("mime_type") or "").strip().lower()
        image_mime = image_mime_from_bytes(
            image_bytes,
            fallback="" if normalized_format == "gif" else item_mime or "image/png",
        )
        # 同一结果可能同时包含 GIF 和其他图片；先筛选完毕，再开始落盘。
        if normalized_format == "gif" and image_mime != "image/gif":
            rejected_image_count += 1
            # 只记录格式和字节数，限制诊断条数，不记录图片内容或下载地址。
            if len(rejected_images) < 10:
                rejected_images.append({
                    "index": item_index,
                    "actual_format": image_format_from_mime(image_mime) or "unknown",
                    "actual_mime_type": image_mime or "unknown",
                    "size_bytes": len(image_bytes),
                })
            continue
        candidates.append((image_bytes, image_mime, revised_prompt))

    if normalized_format == "gif" and not candidates:
        raise ImageGenerationError(
            "上游未返回 GIF 图片",
            failure=image_failure(
                "image_output_format_mismatch",
                raw_detail={
                    "expected_format": normalized_format,
                    "expected_mime_type": "image/gif",
                    "received_image_count": rejected_image_count,
                    "received_images": rejected_images,
                    "diagnostic_truncated": rejected_image_count > len(rejected_images),
                },
            ),
        )

    for image_bytes, image_mime, revised_prompt in candidates:
        if image_mime == "image/svg+xml" or normalized_format == "svg":
            # SVG 保留模型返回的原始 XML 字节，不能经过 Pillow 或 XML 重序列化。
            image_mime = "image/svg+xml"
            if svg_dimensions(image_bytes) is None:
                raise ImageGenerationError(
                    "上游未返回有效的静态 SVG 文档",
                    failure=image_failure("upstream_error"),
                )
            if normalized_format and normalized_format != "svg":
                raise ImageDownloadError("上游返回 SVG，无法转换为请求的图片格式")
        elif image_mime == "image/gif" and normalized_format in {"", "gif"}:
            # 保留 GIF 原始字节，避免放大或重新编码将动图转成单帧。
            pass
        else:
            image_bytes = upscale_image_if_needed(image_bytes, requested_size)
            # 最后编码，防止放大引擎再次改变目标格式。
            image_bytes = convert_image_bytes(image_bytes, normalized_format)
            image_mime = image_mime_from_bytes(image_bytes)
        stored_url = save_image_bytes(
            image_bytes,
            base_url,
            mime_type=image_mime,
            deadline_monotonic=deadline_monotonic,
        )
        if stored_url:
            image_urls.append(stored_url)
        asset: dict[str, Any] = {"revised_prompt": revised_prompt}
        if response_format == "b64_json":
            asset["b64_json"] = base64.b64encode(image_bytes).decode("ascii")
        else:
            asset["url"] = stored_url
        dimensions = image_size_from_bytes(image_bytes)
        if dimensions:
            asset["width"], asset["height"] = dimensions
        data.append(asset)
    result: dict[str, Any] = {"created": created or int(time.time()), "data": data}
    if image_urls:
        result["_image_urls"] = image_urls
    if message and not data:
        result["message"] = message
    return result


@dataclass
class ConversationRequest:
    model: str = "auto"
    prompt: str = ""
    messages: list[dict[str, Any]] | None = None
    thinking_effort: str = ""
    images: list[str] | None = None
    n: int = 1
    size: str | None = None
    quality: str = "auto"
    response_format: str = "b64_json"
    base_url: str | None = None
    message_as_error: bool = False
    progress_callback: Any = None  # Callable[[str], None] | None
    call_id: str = ""
    trace_image_perf: bool = False
    monitor_attempt: int = 0
    deadline_monotonic: float = 0.0
    slot_result_callback: Callable | None = field(default=None, repr=False)
    execution_callback: Callable[[int], None] | None = field(default=None, repr=False)
    cancel_event: threading.Event | None = field(default=None, repr=False)
    final_text: str = ""
    # 图片输出格式；缺省 None 保持既有 PNG 链路提示词不变。
    output_format: str | None = None
    frame_count: object = MISSING_IMAGE_OPTION
    frame_duration_ms: object = MISSING_IMAGE_OPTION


@dataclass
class ConversationState:
    text: str = ""
    raw_text: str = ""
    conversation_id: str = ""
    file_ids: list[str] = field(default_factory=list)
    sediment_ids: list[str] = field(default_factory=list)
    blocked: bool = False
    tool_invoked: bool | None = None
    turn_use_case: str = ""
    async_task_type: str = ""
    message_type: str = ""
    message_facts: dict[str, Any] = field(default_factory=dict)
    terminal_tool_arguments: dict[str, Any] | None = None
    failure: ImageFailure | None = None


@dataclass
class ImageOutput:
    kind: str
    model: str
    index: int
    total: int
    created: int = field(default_factory=lambda: int(time.time()))
    text: str = ""
    upstream_event_type: str = ""
    data: list[dict[str, Any]] = field(default_factory=list)
    image_urls: list[str] = field(default_factory=list)
    image_attempts: list[dict[str, Any]] = field(default_factory=list)
    account_email: str = ""
    conversation_id: str = ""
    failure: ImageFailure | None = field(default=None, repr=False)

    def to_chunk(self) -> dict[str, Any]:
        chunk: dict[str, Any] = {
            "object": "image.generation.chunk",
            "created": self.created,
            "model": self.model,
            "index": self.index,
            "total": self.total,
            "progress_text": self.text,
            "upstream_event_type": self.upstream_event_type,
            "data": [],
        }
        if self.account_email:
            chunk["_account_email"] = self.account_email
        if self.conversation_id:
            chunk["_conversation_id"] = self.conversation_id
        if self.image_urls:
            chunk["_image_urls"] = list(self.image_urls)
        if self.image_attempts:
            chunk["_image_attempts"] = [dict(item) for item in self.image_attempts]
        if self.kind == "message":
            chunk.update({
                "object": "image.generation.message",
                "message": self.text,
            })
            chunk.pop("progress_text", None)
            chunk.pop("upstream_event_type", None)
        elif self.kind == "result":
            chunk.update({
                "object": "image.generation.result",
                "data": self.data,
            })
            chunk.pop("progress_text", None)
            chunk.pop("upstream_event_type", None)
        return chunk


def assistant_message_text(message: dict[str, Any]) -> str:
    content = message.get("content") or {}
    parts = content.get("parts") or []
    if isinstance(parts, list) and parts:
        text = "".join(part for part in parts if isinstance(part, str))
        if text:
            return text
    # Fallback: content_type "code" stores text in the "text" field instead of "parts"
    text_field = str(content.get("text") or "")
    if text_field:
        return text_field
    return ""


def is_image_generation_arguments(
        text: str,
        *,
        role: str = "",
        content_type: str = "",
) -> bool:
    """Return whether an assistant code message contains image tool arguments."""
    if str(role or "").strip().lower() != "assistant":
        return False
    if str(content_type or "").strip().lower() != "code":
        return False
    try:
        arguments = json.loads(str(text or "").strip())
    except (TypeError, ValueError):
        return False
    if not isinstance(arguments, dict):
        return False
    prompt = arguments.get("prompt")
    instructions = arguments.get("instructions")
    has_prompt = any(
        isinstance(value, str) and bool(value.strip())
        for value in (prompt, instructions)
    )
    has_image_options = any(
        field in arguments
        for field in (
            "size",
            "n",
            "transparent_background",
            "is_style_transfer",
            "referenced_image_ids",
        )
    )
    # Some upstream responses omit the prompt and only retain these two tool arguments.
    return bool(
        (has_prompt and has_image_options)
        or ("size" in arguments and "n" in arguments)
    )


def strip_history(text: str, history_text: str = "") -> str:
    text = str(text or "")
    history_text = str(history_text or "")
    while history_text and text.startswith(history_text):
        text = text[len(history_text):]
    return text


_GENUI_TAGS = frozenset({
    "asyncimage",
    "badge",
    "box",
    "button",
    "cite",
    "codeblock",
    "divider",
    "entity",
    "icon",
    "radio",
    "radio-group",
    "row",
    "text",
})
_GENUI_DROP_TAGS = frozenset({"cite", "divider", "icon"})
_GENUI_CONTAINER_DROP_TAGS = frozenset({"button"})


def _common_prefix_length(left: str, right: str) -> int:
    limit = min(len(left), len(right))
    index = 0
    while index < limit and left[index] == right[index]:
        index += 1
    return index


def merge_stream_text(current: str, incoming: str) -> str:
    """合并同一轮回复的累计快照，保留最长版本。"""
    current = str(current or "")
    incoming = str(incoming or "")
    if not incoming:
        return current
    if not current:
        return incoming
    if incoming.startswith(current):
        return incoming
    if current.startswith(incoming):
        return current
    return incoming if len(incoming) >= len(current) else current


def stream_text_delta(previous: str, current: str) -> str:
    """计算应追加给客户端的文本，不重复累计快照的旧前缀。"""
    previous = str(previous or "")
    current = str(current or "")
    if not previous:
        return current
    if current.startswith(previous):
        return current[len(previous):]
    # 累计快照因清理组件标记而与旧文本不同。只追加新尾部，
    # 不能把整段快照再次发送；找不到共同前缀时视为没有新增内容。
    common = _common_prefix_length(previous, current)
    if common >= 8:
        return current[common:]
    return ""


def _find_markup_tag_end(text: str, start: int) -> int:
    """找到 JSX 风格标签的结束位置，跳过属性中的引号和花括号表达式。"""
    quote = ""
    brace_depth = 0
    index = start
    while index < len(text):
        char = text[index]
        if quote:
            if char == "\\":
                index += 2
                continue
            if char == quote:
                quote = ""
        elif char in {'"', "'", '`'}:
            quote = char
        elif char == "{":
            brace_depth += 1
        elif char == "}" and brace_depth:
            brace_depth -= 1
        elif char == ">" and not brace_depth:
            return index
        index += 1
    return -1


def _tag_name(tag_text: str) -> tuple[str, bool]:
    match = re.match(r"</?\s*([A-Za-z][\w-]*)", tag_text)
    if not match:
        return "", False
    return match.group(1).lower(), tag_text.lstrip().startswith("</")


def _tag_attribute(tag_text: str, name: str) -> str:
    match = re.search(
        rf"\b{re.escape(name)}\s*=\s*(?:\"([^\"]*)\"|'([^']*)')",
        tag_text,
    )
    return (match.group(1) or match.group(2) or "").strip() if match else ""


def _find_container_close(text: str, tag: str, start: int) -> int:
    """返回指定容器结束标签之后的位置；未闭合时返回 -1。"""
    index = start
    depth = 1
    while True:
        opening = text.find("<", index)
        if opening < 0:
            return -1
        end = _find_markup_tag_end(text, opening)
        if end < 0:
            return -1
        tag_text = text[opening:end + 1]
        name, closing = _tag_name(tag_text)
        if name == tag:
            if closing:
                depth -= 1
                if depth == 0:
                    return end + 1
            elif not tag_text.rstrip().endswith("/>"):
                depth += 1
        index = end + 1


def _strip_genui_line(text: str) -> str:
    output: list[str] = []
    index = 0
    while index < len(text):
        opening = text.find("<", index)
        if opening < 0:
            output.append(text[index:])
            break
        output.append(text[index:opening])
        name_match = re.match(r"</?\s*([A-Za-z][\w-]*)", text[opening:opening + 64])
        name = name_match.group(1).lower() if name_match else ""
        if name not in _GENUI_TAGS:
            output.append("<")
            index = opening + 1
            continue
        # 用户正文中的比较符号（如 a < b、x <= 10）不是组件标签。
        if not re.match(r"</?\s*[A-Za-z][\w-]*(?:\s|/?>)", text[opening:opening + 80]):
            output.append("<")
            index = opening + 1
            continue
        end = _find_markup_tag_end(text, opening)
        if end < 0:
            break
        tag_text = text[opening:end + 1]
        _, closing = _tag_name(tag_text)
        if name == "codeblock" and not closing:
            close = _find_container_close(text, name, end + 1)
            if close >= 0:
                inner = text[end + 1:close - len("</CodeBlock>")]
                inner = inner.strip("\n")
                language = _tag_attribute(tag_text, "language")
                fence = "```"
                output.append(f"\n{fence}{language}\n{inner}\n{fence}\n")
                index = close
                continue
            index = end + 1
            continue
        if closing:
            index = end + 1
            continue
        if name in _GENUI_CONTAINER_DROP_TAGS:
            close = _find_container_close(text, name, end + 1)
            index = close if close >= 0 else end + 1
            continue
        if name == "radio":
            close = _find_container_close(text, name, end + 1)
            if close >= 0:
                inner = text[end + 1:close - len("</radio>")].strip()
                if inner:
                    output.append(f"- {inner}\n")
                index = close
                continue
            index = end + 1
            continue
        if name == "cite":
            index = end + 1
            # 自闭合的 <Cite .../> 已结束；显式闭合时跳过对应结束标签。
            if tag_text.rstrip().endswith("/>"):
                continue
            close = _find_container_close(text, "cite", index)
            index = close if close >= 0 else index
            continue
        if name in _GENUI_DROP_TAGS or name in {"asyncimage", "box", "row"}:
            index = end + 1
            continue
        if name == "entity":
            value = _tag_attribute(tag_text, "value")
            if value:
                output.append(value)
            index = end + 1
            continue
        if name in {"text", "badge"}:
            close = _find_container_close(text, name, end + 1)
            if close >= 0:
                inner = text[end + 1:close - len(f"</{name}>")].strip()
                # 组件可以嵌套，例如 <text>来源：<Cite .../></text>。
                inner = _strip_genui_line(inner).strip()
                if inner:
                    output.append(inner)
                index = close
                continue
            index = end + 1
            continue
        index = end + 1
    return "".join(output)


def _strip_genui_markup(text: str) -> str:
    """移除 ChatGPT 网页 GenUI 组件，只保留可读文本；代码块不处理。"""
    lines = text.splitlines(keepends=True)
    output: list[str] = []
    buffer: list[str] = []
    fence = ""

    def flush_buffer() -> None:
        if buffer:
            output.append(_strip_genui_line("".join(buffer)))
            buffer.clear()

    for line in lines:
        stripped = line.lstrip()
        marker = stripped[:3]
        if marker in {"```", "~~~"}:
            if not fence:
                flush_buffer()
                output.append(line)
                fence = marker
            elif fence == marker:
                output.append(line)
                fence = ""
            continue
        if fence:
            output.append(line)
            continue
        buffer.append(line)
    flush_buffer()
    text = "".join(output)
    text = re.sub(r"(?m)^[ \t]*\{@[^\n]*(?:\n|$)", "", text)
    text = re.sub(r"\{@[^{}\n]*\}", "", text)
    text = re.sub(r"(?m)^[ \t]*/>[ \t]*$", "", text)
    text = re.sub(r"(?m)^[ \t]+$", "", text)
    # GenUI 容器的缩进不是正文缩进，统一去掉每行前导空格。
    text = re.sub(r"(?m)^[ \t]+", "", text)
    text = re.sub(r"\n{3,}", "\n\n", text)
    return text.strip("\n")


def dedupe_repeated_prefix(text: str) -> str:
    """折叠重复累计快照，只保留最后一次完整内容。"""
    text = str(text or "").strip()
    if len(text) < 64:
        return text
    lines = [line.strip() for line in text.splitlines() if line.strip()]
    if not lines:
        return text
    first_line = lines[0]
    heading = re.match(r"^(#{1,6}\s+[^\s#]{1,20})", first_line)
    marker = heading.group(1) if heading else first_line
    if len(marker) < 2 or len(marker) > 80 or marker.startswith(("```", "~~~")):
        return text
    count = text.count(marker)
    if count < 5:
        return text
    last = text.rfind(marker)
    if last <= len(text) // 2:
        return text
    candidate = text[last:].strip()
    return candidate if len(candidate) >= 32 else text


def sanitize_output_text(text: str) -> str:
    text = str(text or "")

    def is_internal_annotation_part(part: str) -> bool:
        value = part.strip()
        if not value:
            return True
        lower = value.lower()
        return bool(
            re.fullmatch(r"turn\d+[a-z]*\d*", lower)
            or re.fullmatch(r"turn\d+\w*", lower)
            or lower.startswith(("turn", "source", "sources"))
        )

    def readable_annotation_part(parts: list[str]) -> str:
        for part in parts:
            value = part.strip()
            if value and not is_internal_annotation_part(value):
                return value
        return ""

    def replace_annotation(match: re.Match[str]) -> str:
        payload = match.group(1)
        parts = [part.strip() for part in payload.split("\ue202")]
        kind = (parts[0] if parts else "").lower()
        data = parts[1:]
        if kind == "url":
            label = data[0] if data else ""
            url = data[1] if len(data) > 1 else ""
            if label and url.startswith(("http://", "https://")):
                return f"{label} ({url})"
            return label or url
        return readable_annotation_part(data)

    # ChatGPT 网页会返回私有注解字符和 GenUI 组件语法，API 客户端不能渲染。
    text = re.sub(r"\ue200([^\ue201]*)\ue201", replace_annotation, text)
    text = re.sub(r"\ue200[^\ue201]*$", "", text)
    text = re.sub(r"\s+([.,;:!?])", r"\1", text)
    return dedupe_repeated_prefix(_strip_genui_markup(text))


def assistant_raw_text(event: dict[str, Any], current_text: str = "", history_text: str = "") -> str:
    for candidate in (event, event.get("v")):
        if not isinstance(candidate, dict):
            continue
        message = candidate.get("message")
        if not isinstance(message, dict):
            continue
        role = str((message.get("author") or {}).get("role") or "").strip().lower()
        if role != "assistant":
            continue
        text = assistant_message_text(message)
        if text:
            return strip_history(text, history_text)
    return apply_text_patch(event, current_text, history_text)


def assistant_text(event: dict[str, Any], current_text: str = "", history_text: str = "") -> str:
    return sanitize_output_text(assistant_raw_text(event, current_text, history_text))


def event_assistant_text(event: dict[str, Any], history_text: str = "") -> str:
    for candidate in (event, event.get("v")):
        if not isinstance(candidate, dict):
            continue
        message = candidate.get("message")
        if isinstance(message, dict) and (message.get("author") or {}).get("role") == "assistant":
            return strip_history(assistant_message_text(message), history_text)
    return ""


def apply_text_patch(event: dict[str, Any], current_text: str = "", history_text: str = "") -> str:
    if event.get("p") in {"/message/content/parts/0", "/message/content/text"}:
        return apply_patch_op(event, current_text, history_text)

    operations = event.get("v")
    if isinstance(operations, str) and current_text and not event.get("p") and not event.get("o"):
        return current_text + operations

    if event.get("o") == "patch" and isinstance(operations, list):
        text = current_text
        for item in operations:
            if isinstance(item, dict):
                text = apply_text_patch(item, text, history_text)
        return text

    if not isinstance(operations, list):
        return current_text

    text = current_text
    for item in operations:
        if isinstance(item, dict):
            text = apply_text_patch(item, text, history_text)
    return text


def apply_patch_op(operation: dict[str, Any], current_text: str, history_text: str = "") -> str:
    op = operation.get("o")
    value = str(operation.get("v") or "")
    if op == "append":
        return current_text + value
    if op == "replace":
        return strip_history(value, history_text)
    return current_text


def add_unique(values: list[str], candidates: list[str]) -> None:
    for candidate in candidates:
        if candidate and candidate not in values:
            values.append(candidate)


FILE_SERVICE_ID_RE = re.compile(r"file-service://([A-Za-z0-9_-]+)")
FILE_ID_RE = re.compile(r"\b(file[-_](?!service\b)[A-Za-z0-9_-]+)\b")
# 真正的图片文件 ID 格式：file_00000000 + 24位十六进制字符（共32字符）
# 用于过滤非图片文件 ID（如 file_upload_business_upsell）
REAL_IMAGE_FILE_ID_RE = re.compile(r"\bfile_00000000[a-f0-9]{24}\b")
SEDIMENT_ID_RE = re.compile(r"sediment://([A-Za-z0-9_-]+)")


def extract_conversation_ids(payload: str) -> tuple[str, list[str], list[str]]:
    conversation_match = re.search(r'"conversation_id"\s*:\s*"([^"]+)"', payload)
    conversation_id = conversation_match.group(1) if conversation_match else ""
    file_ids: list[str] = []
    # Negative lookahead excludes "file-service" (URI prefix, not a real id).
    add_unique(file_ids, FILE_SERVICE_ID_RE.findall(payload))
    # 只提取真正的图片文件 ID（file_00000000... 格式），过滤非图片文件 ID（如 file_upload_business_upsell）
    add_unique(file_ids, REAL_IMAGE_FILE_ID_RE.findall(payload))
    sediment_ids = SEDIMENT_ID_RE.findall(payload)
    return conversation_id, file_ids, sediment_ids


def is_image_tool_event(event: dict[str, Any]) -> bool:
    value = event.get("v")
    message = event.get("message") or (value.get("message") if isinstance(value, dict) else None)
    if not isinstance(message, dict):
        return False
    metadata = message.get("metadata") or {}
    author = message.get("author") or {}
    content = message.get("content") or {}
    if author.get("role") != "tool":
        return False
    if metadata.get("async_task_type") == "image_gen":
        return True
    if content.get("content_type") != "multimodal_text":
        return False
    return any(
        isinstance(part, dict) and (
                part.get("content_type") == "image_asset_pointer"
                or str(part.get("asset_pointer") or "").startswith(("file-service://", "sediment://"))
        )
        for part in content.get("parts") or []
    )


def _is_user_message_event(event: dict[str, Any]) -> bool:
    """检查事件是否来自 user 角色消息。"""
    value = event.get("v")
    message = event.get("message") or (value.get("message") if isinstance(value, dict) else None)
    if isinstance(message, dict):
        author = message.get("author") or {}
        if str(author.get("role") or "").strip().lower() == "user":
            return True
    return False


def update_conversation_state(
        state: ConversationState,
        payload: str,
        event: dict[str, Any] | None = None,
        message_text: str = "",
        classify_terminal_text_as_image_failure: bool = True,
) -> None:
    conversation_id, file_ids, sediment_ids = extract_conversation_ids(payload)
    if conversation_id and not state.conversation_id:
        state.conversation_id = conversation_id
    # Generated ids must come from an explicit tool message or a tool patch.
    # tool_invoked also covers later assistant references, so it is not an
    # output boundary by itself.
    is_patch_event = isinstance(event, dict) and event.get("o") == "patch"
    is_user_msg = isinstance(event, dict) and _is_user_message_event(event)
    event_facts = extract_message_facts(event) if isinstance(event, dict) else {}
    event_role = str(event_facts.get("role") or state.message_facts.get("role") or "").strip().lower()
    has_asset_pointer = (
        "asset_pointer" in payload
        or "file-service://" in payload
        or "sediment://" in payload
    )
    image_context = (
        (isinstance(event, dict) and is_image_tool_event(event))
        or (is_patch_event and not is_user_msg and event_role == "tool" and has_asset_pointer)
    )
    if image_context:
        add_unique(state.file_ids, file_ids)
        add_unique(state.sediment_ids, sediment_ids)
    if not isinstance(event, dict):
        return
    state.conversation_id = str(event.get("conversation_id") or state.conversation_id)
    value = event.get("v")
    if isinstance(value, dict):
        state.conversation_id = str(value.get("conversation_id") or state.conversation_id)
    if event.get("type") == "moderation":
        moderation = event.get("moderation_response")
        if isinstance(moderation, dict) and moderation.get("blocked") is True:
            state.blocked = True
    if event.get("type") == "server_ste_metadata":
        metadata = event.get("metadata")
        if isinstance(metadata, dict):
            if isinstance(metadata.get("tool_invoked"), bool):
                state.tool_invoked = metadata["tool_invoked"]
            state.turn_use_case = str(metadata.get("turn_use_case") or state.turn_use_case)

    facts = event_facts
    if facts.get("blocked") is True:
        state.blocked = True
    if facts.get("turn_use_case"):
        state.turn_use_case = str(facts["turn_use_case"])
    if facts.get("async_task_type"):
        state.async_task_type = str(facts["async_task_type"])
    if facts.get("message_type"):
        state.message_type = str(facts["message_type"])
    role = str(facts.get("role") or "").strip().lower()
    current_role = str(state.message_facts.get("role") or "").strip().lower()
    message_id = str(facts.get("message_id") or "").strip()
    current_message_id = str(state.message_facts.get("message_id") or "").strip()
    should_update_facts = False
    if role == "user":
        # 用户回显及其后续补丁不能继承工具消息的限流证据。
        state.message_facts = {"role": "user"}
        return
    if role in {"assistant", "tool"}:
        if (
            (current_role and current_role != role)
            or (message_id and current_message_id and message_id != current_message_id)
        ):
            state.message_facts = {}
        should_update_facts = True
    elif not role and current_role in {"assistant", "tool"}:
        should_update_facts = True
    if should_update_facts:
        accumulated_codes = set(state.message_facts.get("codes") or ())
        timing = {**state.message_facts.get("rate_limit_data", {}), **facts.get("rate_limit_data", {})}
        state.message_facts.update({key: value for key, value in facts.items() if key != "text_updates"})
        state.message_facts.setdefault("message_created_at", time.time())
        if timing:
            state.message_facts["rate_limit_data"] = timing
        if state.message_facts.get("role") == "tool":
            for operation, text in facts.get("text_updates", ()):
                if operation == "replace":
                    state.message_facts["tool_text"] = text
                elif operation == "append":
                    state.message_facts["tool_text"] = str(state.message_facts.get("tool_text") or "") + text
        incoming_codes = set(facts.get("codes") or ())
        if accumulated_codes or incoming_codes:
            state.message_facts["codes"] = accumulated_codes.union(incoming_codes)

    current_role = str(state.message_facts.get("role") or "").strip().lower()
    current_content_type = str(state.message_facts.get("content_type") or "").strip().lower()
    current_status = str(state.message_facts.get("status") or "").strip().lower()
    current_end_turn = state.message_facts.get("end_turn")
    is_terminal = current_end_turn is True or (
        current_end_turn is None and is_terminal_message_status(current_status)
    )
    if is_terminal and is_image_generation_arguments(
        message_text,
        role=current_role,
        content_type=current_content_type,
    ):
        state.terminal_tool_arguments = {
            "text": str(message_text or "").strip(),
            "content_type": current_content_type,
            "status": current_status,
            "end_turn": current_end_turn is True,
        }

    if image_context or state.tool_invoked is True:
        state.terminal_tool_arguments = None

    has_image_output = bool(state.file_ids or state.sediment_ids)
    if has_image_output:
        state.failure = None
        state.terminal_tool_arguments = None
        return

    candidate_failure = classify_message_facts(
        role=str(state.message_facts.get("role") or ""),
        content_type=str(state.message_facts.get("content_type") or ""),
        status=str(state.message_facts.get("status") or ""),
        end_turn=bool(state.message_facts.get("end_turn")),
        is_error=bool(state.message_facts.get("is_error")),
        blocked=state.blocked,
        has_image_output=False,
        has_text=bool(state.message_facts.get("has_text")),
        turn_use_case=str(state.message_facts.get("turn_use_case") or state.turn_use_case),
        async_task_type=str(state.message_facts.get("async_task_type") or ""),
        message_type=str(state.message_facts.get("message_type") or ""),
        codes=state.message_facts.get("codes") or (),
        raw_detail=(
            str(state.message_facts.get("tool_text") or "")
            if current_role == "tool" else message_text or state.raw_text
        ),
        message_created_at=state.message_facts.get("message_created_at"),
        rate_limit_data=state.message_facts.get("rate_limit_data"),
    )
    if (
        candidate_failure is not None
        and candidate_failure.code == "upstream_text_reply"
        and not classify_terminal_text_as_image_failure
    ):
        candidate_failure = None
    if candidate_failure is not None:
        # Explicit codes outrank terminal text; terminal text only replaces a
        # generic tool error from the same turn.
        state.failure = merge_message_failure(state.failure, candidate_failure)


def conversation_base_event(event_type: str, state: ConversationState, **extra: Any) -> dict[str, Any]:
    return {
        "type": event_type,
        "text": state.text,
        "conversation_id": state.conversation_id,
        "file_ids": list(state.file_ids),
        "sediment_ids": list(state.sediment_ids),
        "blocked": state.blocked,
        "tool_invoked": state.tool_invoked,
        "turn_use_case": state.turn_use_case,
        "async_task_type": state.async_task_type,
        "message_type": state.message_type,
        "message_role": str(state.message_facts.get("role") or ""),
        "content_type": str(state.message_facts.get("content_type") or ""),
        "_terminal_tool_arguments": (
            dict(state.terminal_tool_arguments)
            if state.terminal_tool_arguments is not None else None
        ),
        "_image_failure": state.failure,
        **extra,
    }


def iter_conversation_payloads(
        payloads: Iterator[str],
        history_text: str = "",
        history_messages: list[str] | None = None,
        *,
        classify_terminal_text_as_image_failure: bool = True,
) -> Iterator[dict[str, Any]]:
    state = ConversationState()
    history_messages = history_messages or []
    history_index = 0
    for payload in payloads:
        # print(f"[upstream_sse] {payload}", flush=True)
        if not payload:
            continue
        if payload == "[DONE]":
            state.text = dedupe_repeated_prefix(state.text)
            yield conversation_base_event("conversation.done", state, done=True)
            break
        try:
            event = json.loads(payload)
        except json.JSONDecodeError:
            update_conversation_state(state, payload)
            yield conversation_base_event("conversation.raw", state, payload=payload)
            continue
        if not isinstance(event, dict):
            yield conversation_base_event("conversation.event", state, raw=event)
            continue
        next_raw_text = assistant_raw_text(event, state.raw_text, history_text)
        update_conversation_state(
            state,
            payload,
            event,
            next_raw_text,
            classify_terminal_text_as_image_failure=classify_terminal_text_as_image_failure,
        )
        event_text = sanitize_output_text(event_assistant_text(event, history_text))
        # 上游回显的历史 assistant 可能含 \ue200..\ue201 私有注解 / <box><cite> GenUI：
        # event_text 已过 sanitize_output_text 净化，而 history_messages 仍是原始 content，
        # 二者逐字比较必然 miss，使该回显 assistant 经 delta 泄漏成本轮 answer。
        # 对去重键施加同一净化做对称比较；图片链 history_messages 恒为空，本分支不受影响。
        if history_index < len(history_messages) and event_text == sanitize_output_text(history_messages[history_index]):
            history_index += 1
            state.raw_text = ""
            state.text = ""
            continue
        next_text = sanitize_output_text(next_raw_text)
        state.raw_text = next_raw_text
        merged_text = merge_stream_text(state.text, next_text)
        delta = stream_text_delta(state.text, merged_text)
        state.text = merged_text
        if delta:
            yield conversation_base_event("conversation.delta", state, raw=event, delta=delta)
            continue
        yield conversation_base_event("conversation.event", state, raw=event)


def conversation_events(
    backend: OpenAIBackendAPI,
    messages: list[dict[str, Any]] | None = None,
    model: str = "auto",
    prompt: str = "",
    images: list[str] | None = None,
    size: str | None = None,
    quality: str = "auto",
    output_format: object = None,
    frame_count: object = MISSING_IMAGE_OPTION,
    frame_duration_ms: object = MISSING_IMAGE_OPTION,
    thinking_effort: str = "",
) -> Iterator[dict[str, Any]]:
    normalized = normalize_messages(messages or ([{"role": "user", "content": prompt}] if prompt else []))
    image_model = is_supported_image_model(model)
    history_text = "" if image_model else assistant_history_text(normalized)
    history_messages = [] if image_model else assistant_history_messages(normalized)
    # 每次请求都使用官方「新会话首轮」形态：上游不绑定任何账号会话，跨账号轮训时
    # 不会读取账号 A/B 的历史记忆；上下文仅由本项目 messages 全量提供。
    fresh_conversation = True
    if not image_model:
        normalized = compact_text_messages(normalized, model)
        # 去重键必须与实际发给上游的 messages 对齐：压缩会改变 transcript，
        # 若仍沿用压缩前的 history_text/history_messages，iter_conversation_payloads
        # 的顺序去重会匹配失败，把「压缩后 transcript 首个 assistant」当本轮 completion
        # 逐字回显（Step C 根因）。此处基于压缩后的 normalized 重算两个派生量。
        history_text = assistant_history_text(normalized)
        history_messages = assistant_history_messages(normalized)
        # fresh_conversation 恒为 True：所有请求都去除 conversation_id 并使用根节点，禁止上游记忆。
    final_prompt = prompt_with_global_system(
        build_image_prompt(
            prompt,
            size,
            quality,
            output_format,
            frame_count,
            frame_duration_ms,
        )
    ) if image_model else prompt
    payloads = backend.stream_conversation(
        messages=normalized,
        model=model,
        prompt=final_prompt,
        images=images if image_model else None,
        system_hints=["picture_v2"] if image_model else None,
        thinking_effort=thinking_effort if not image_model else "",
        fresh_conversation=fresh_conversation,
    )
    yield from iter_conversation_payloads(
        payloads,
        history_text,
        history_messages,
        classify_terminal_text_as_image_failure=image_model,
    )


def _text_account_email(access_token: str) -> str:
    account = account_service.get_account(access_token)
    if not account:
        return ""
    return str(account.get("email") or "").strip()


def _remember_text_account(backend: OpenAIBackendAPI, access_token: str) -> str:
    email = _text_account_email(access_token)
    setattr(backend, "account_email", email)
    return email


def text_backend() -> OpenAIBackendAPI:
    access_token = account_service.get_text_access_token()
    try:
        backend = OpenAIBackendAPI(access_token=access_token)
        _remember_text_account(backend, access_token)
    except Exception:
        account_service.release_text_account(access_token)
        raise
    return backend


def stream_text_deltas(backend: OpenAIBackendAPI, request: ConversationRequest) -> Iterator[str]:
    request.messages = strip_historical_media(request.messages)
    attempted_tokens: set[str] = set()
    acquired_tokens: set[str] = set()
    token = getattr(backend, "access_token", "")
    requires_file_upload = _request_has_local_file_upload(request.messages)
    max_account_attempts = max(1, int(config.image_max_account_attempts or 1))
    if token:
        acquired_tokens.add(token)
    emitted = False
    final_text = ""
    auth_failures = 0
    try:
        if token and requires_file_upload and not account_service.is_file_upload_available(
            account_service.get_account(token) or {},
        ):
            account_service.release_text_account(token)
            acquired_tokens.discard(token)
            attempted_tokens.add(token)
            token = account_service.get_text_access_token(
                attempted_tokens, require_file_upload=True,
            )
            if not token:
                raise RuntimeError("没有文件上传可用的账号")
            acquired_tokens.add(token)
        while True:
            if token and token in attempted_tokens:
                raise RuntimeError("no available text account")
            if token:
                attempted_tokens.add(token)
            account_snapshot = account_service.get_account(token) or {}
            active_backend: OpenAIBackendAPI | None = None
            try:
                _remember_text_account(backend, token)
                active_backend = OpenAIBackendAPI(access_token=token)
                _remember_text_account(active_backend, token)
                for event in conversation_events(
                    active_backend,
                    messages=request.messages,
                    model=request.model,
                    prompt=request.prompt,
                    size=request.size,
                    quality=request.quality,
                    output_format=request.output_format,
                    frame_count=request.frame_count,
                    frame_duration_ms=request.frame_duration_ms,
                    thinking_effort=request.thinking_effort,
                ):
                    event_text = str(event.get("text") or "")
                    if event_text:
                        final_text = event_text
                    structured_failure = event.get("_image_failure")
                    if isinstance(structured_failure, ImageFailure):
                        raise ImageFailureError(failure=structured_failure)
                    if event.get("type") != "conversation.delta":
                        continue
                    delta = str(event.get("delta") or "")
                    if delta:
                        emitted = True
                        yield delta
                request.final_text = dedupe_repeated_prefix(final_text)
                account_service.mark_text_used(token)
                return
            except Exception as exc:
                failure = classify_image_exception(exc)
                if (
                    requires_file_upload
                    and failure.code == "file_upload_throttled"
                    and not emitted
                ):
                    account_service.record_file_upload_throttled(
                        token,
                        limited_at=failure.limited_at,
                        restore_at=failure.restore_at,
                    )
                    account_service.release_text_account(token)
                    acquired_tokens.discard(token)
                    if len(attempted_tokens) < max_account_attempts:
                        next_token = account_service.get_text_access_token(
                            attempted_tokens, require_file_upload=True,
                        )
                        if next_token:
                            token = next_token
                            acquired_tokens.add(token)
                            continue
                auth_failure = bool(token and _is_account_auth_failure(exc))
                if auth_failure:
                    try:
                        account_service.schedule_auth_verification(
                            token,
                            "text_stream",
                            expected_access_token=token,
                            expected_refresh_token=str(
                                account_snapshot.get("refresh_token") or ""
                            ),
                            expected_last_token_refresh_at=account_snapshot.get(
                                "last_token_refresh_at"
                            ),
                        )
                    except Exception as schedule_error:
                        logger.warning({
                            "event": "auth_verification_schedule_failed",
                            "source": "text_stream",
                            "error": diagnostic_excerpt(schedule_error, 300),
                        })
                    auth_failures += 1
                if auth_failure and not emitted and auth_failures < 2:
                    account_service.release_text_account(token)
                    acquired_tokens.discard(token)
                    token = account_service.get_text_access_token(attempted_tokens)
                    if token:
                        acquired_tokens.add(token)
                        continue
                if token and not getattr(exc, "account_email", ""):
                    setattr(exc, "account_email", _text_account_email(token))
                raise
            finally:
                if active_backend is not None:
                    active_backend.close()
    finally:
        for acquired_token in acquired_tokens:
            account_service.release_text_account(acquired_token)


def collect_text(backend: OpenAIBackendAPI, request: ConversationRequest) -> str:
    return "".join(stream_text_deltas(backend, request))


def _failure_raw_text(failure: ImageFailure | None, fallback: str = "") -> str:
    if failure is None:
        return str(fallback or "").strip()
    raw_detail = failure.raw_detail
    if isinstance(raw_detail, str):
        return raw_detail.strip() or str(fallback or "").strip()
    if raw_detail not in (None, ""):
        try:
            return json.dumps(raw_detail, ensure_ascii=False, default=str)
        except (TypeError, ValueError):
            return repr(raw_detail)
    return str(fallback or "").strip()


def _is_account_auth_failure(exc: Exception) -> bool:
    failure = classify_image_exception(exc)
    if failure.capability != "auth":
        return False
    setattr(exc, "failure", failure)
    return True


def _request_has_local_file_upload(messages: list[dict[str, Any]] | None) -> bool:
    for message in messages or []:
        content = message.get("content") if isinstance(message, dict) else None
        if not isinstance(content, list):
            continue
        for part in content:
            if not isinstance(part, dict):
                continue
            kind = str(part.get("type") or "").strip().lower()
            inner = part.get("file") if isinstance(part.get("file"), dict) else {}
            if kind in {"image", "input_image", "image_url"}:
                return True
            file_id = str(
                inner.get("file_id")
                or part.get("file_id")
                or inner.get("id")
                or part.get("id")
                or inner.get("attachment_id")
                or part.get("attachment_id")
                or ""
            )
            if kind == "attachment" and file_id.startswith("att_"):
                return True
            if kind in {"file", "input_file", "document"} and (
                file_id.startswith("att_")
                or any(key in part or key in inner for key in ("file_data", "data", "base64"))
            ):
                return True
    return False


def _get_detailed_failure_from_tasks(
    backend: OpenAIBackendAPI,
    conversation_id: str,
    timeout_secs: float = 10.0,
    wait_secs: float = 2.0,
) -> tuple[ImageFailure | None, str]:
    """Return the most specific structured task failure and its diagnostic text."""
    import time as _time
    try:
        if wait_secs > 0:
            _time.sleep(wait_secs)
        tasks = backend._query_backend_tasks(conversation_id=conversation_id, timeout_secs=timeout_secs)
        if not tasks:
            return None, ""

        selected_failure: ImageFailure | None = None
        for task in tasks:
            candidate = classify_task_failure(task)
            if candidate is None:
                continue
            error_msg, metadata = backend.image_task_diagnostics(task)
            raw_error = error_msg or _failure_raw_text(candidate)
            if raw_error:
                candidate = candidate.with_raw_detail(raw_error)
            logger.info({
                "event": "image_task_structured_error",
                "conversation_id": conversation_id,
                "failure_code": candidate.code,
                "error_msg": diagnostic_excerpt(raw_error, 1000),
                "metadata": metadata,
            })
            selected_failure = merge_message_failure(selected_failure, candidate)
        if selected_failure is None:
            return None, ""
        selected_error = _failure_raw_text(selected_failure)
        return (
            selected_failure.with_raw_detail(selected_error or selected_failure.raw_detail),
            selected_error,
        )
    except Exception as exc:
        if _is_account_auth_failure(exc):
            raise
        logger.warning({
            "event": "image_task_error_query_failed",
            "conversation_id": conversation_id,
            "error": diagnostic_excerpt(exc, 300),
        })
        return None, ""


def _recover_image_conversation_id(
        backend: OpenAIBackendAPI,
        request: ConversationRequest,
        *,
        reason: str,
        message: str = "",
        started_at: float | None = None,
) -> str:
    """从最近对话中补救 conversation_id；只做一次，失败不影响主流程。"""
    if not request.prompt:
        return ""
    try:
        recovered_id = backend.find_conversation_by_prompt(
            request.prompt,
            started_at or time.time(),
            timeout_secs=5.0,
        )
        if recovered_id:
            logger.info({
                "event": "image_conversation_id_recovered",
                "reason": reason,
                "conversation_id": recovered_id,
                "message_preview": message[:200],
            })
            return recovered_id
    except Exception as exc:
        if _is_account_auth_failure(exc):
            raise
        logger.warning({
            "event": "image_conversation_id_recovery_failed",
            "reason": reason,
            "error": repr(exc)[:300],
        })
    return ""


def _image_stream_timeout_task_diagnostics(
        backend: OpenAIBackendAPI,
        conversation_id: str,
) -> tuple[ImageFailure | None, str, list[dict[str, Any]], str]:
    """Collect a small task summary after an upstream SSE timeout."""
    try:
        tasks = backend._query_backend_tasks(conversation_id=conversation_id, timeout_secs=5.0)
    except Exception as exc:
        if _is_account_auth_failure(exc):
            raise
        return None, "", [], diagnostic_excerpt(repr(exc), 1000)

    summaries: list[dict[str, Any]] = []
    task_failure: ImageFailure | None = None
    task_error = ""
    for task in tasks[:5]:
        if not isinstance(task, dict):
            continue
        error_msg, metadata = backend.image_task_diagnostics(task)
        failure = classify_task_failure(task)
        if failure is not None:
            if error_msg:
                failure = failure.with_raw_detail(error_msg)
            task_failure = merge_message_failure(task_failure, failure)
            task_error = _failure_raw_text(task_failure, task_error)
        summary: dict[str, Any] = {
            "id": str(task.get("id") or task.get("task_id") or "")[:80],
            "status": str(task.get("status") or metadata.get("status") or "")[:80],
            "type": str(task.get("type") or metadata.get("async_task_type") or "")[:80],
            "is_error": failure is not None,
        }
        for key in ("conversation_id", "original_conversation_id"):
            value = task.get(key)
            if value not in (None, ""):
                summary[key] = str(value)[:80]
        if failure is not None and error_msg:
            summary["error_preview"] = diagnostic_excerpt(error_msg, 500)
        summaries.append({key: value for key, value in summary.items() if value not in (None, "")})
    return task_failure, task_error, summaries, ""


def _image_stream_timeout_error(
        raw_error: str,
        conversation_id: str,
        followup: dict[str, Any],
        conversation_snapshot: dict[str, Any] | None = None,
        upstream_error: str = "",
        raw_upstream_message: str = "",
        failure_code: str = "image_stream_timeout",
) -> ImageGenerationError:
    exc = ImageGenerationError(
        raw_error,
        code=failure_code,
        conversation_id=conversation_id,
        raw_error=raw_error,
        upstream_error=diagnostic_excerpt(upstream_error, 4000),
        raw_upstream_message=diagnostic_excerpt(raw_upstream_message, 4000),
    )
    if failure_code == "image_stream_timeout":
        setattr(exc, "stream_timeout_secs", config.image_stream_timeout_secs)
    setattr(exc, "stream_timeout_followup", followup)
    if followup.get("task_error"):
        setattr(exc, "last_task_error", followup["task_error"])
    if conversation_snapshot:
        setattr(exc, "last_conversation_snapshot", conversation_snapshot)
    return exc


def _recover_after_image_stream_timeout(
        backend: OpenAIBackendAPI,
        request: ConversationRequest,
        last: dict[str, Any],
        timeout_error: Exception,
        index: int,
        total: int,
        stream_started_at: float,
        *,
        failure_code: str = "image_stream_timeout",
) -> ImageOutput:
    is_timeout = failure_code == "image_stream_timeout"
    recovery_reason = "stream_timeout" if is_timeout else "stream_interrupted"
    recovery_path = f"{recovery_reason}_followup"
    followup_reason = "sse_timeout" if is_timeout else "sse_interrupted"
    raw_error = str(timeout_error) or (
        f"SSE stream exceeded {config.image_stream_timeout_secs}s"
        if is_timeout else "SSE stream interrupted"
    )
    conversation_id = str(last.get("conversation_id") or "")
    file_ids = [str(item) for item in last.get("file_ids") or []]
    sediment_ids = [str(item) for item in last.get("sediment_ids") or []]
    message = str(last.get("text") or "").strip()

    _monitor_image_stage(
        request, "image_stream_failed", index=index, total=total,
        conversation_id=conversation_id, raw_error=raw_error,
        **image_failure(failure_code).diagnostic_fields(),
    )
    if not conversation_id and not file_ids:
        conversation_id = _recover_image_conversation_id(
            backend,
            request,
            reason=recovery_reason,
            message=message or raw_error,
            started_at=stream_started_at,
        )

    followup: dict[str, Any] = {
        "reason": followup_reason,
        "conversation_id": conversation_id,
        "stream_error": raw_error,
        "last_stream_state": {
            "conversation_id": str(last.get("conversation_id") or ""),
            "file_ids": file_ids,
            "sediment_ids": sediment_ids,
            "blocked": bool(last.get("blocked")),
            "tool_invoked": last.get("tool_invoked"),
            "turn_use_case": str(last.get("turn_use_case") or ""),
            "async_task_type": str(last.get("async_task_type") or ""),
            "message_type": str(last.get("message_type") or ""),
            "text_preview": diagnostic_excerpt(message, 1000),
        },
    }
    if is_timeout:
        followup["timeout_secs"] = config.image_stream_timeout_secs
    stream_failure = last.get("_image_failure")
    stream_failure = stream_failure if isinstance(stream_failure, ImageFailure) else None
    task_failure: ImageFailure | None = None
    task_error = ""
    task_summaries: list[dict[str, Any]] = []
    task_probe_error = ""
    conversation_snapshot: dict[str, Any] = {}
    latest_assistant_text = ""
    conversation_failure: ImageFailure | None = None
    conversation_probe_error = ""

    if conversation_id and not (file_ids or sediment_ids):
        task_failure, task_error, task_summaries, task_probe_error = _image_stream_timeout_task_diagnostics(
            backend,
            conversation_id,
        )
        try:
            conversation = backend._get_conversation(conversation_id, timeout_secs=10)
            conversation_snapshot, snapshot_assistant_text = backend._conversation_poll_snapshot(conversation)
            latest_assistant_text = terminal_assistant_text(conversation) or snapshot_assistant_text
            for record in backend._extract_image_tool_records(conversation):
                add_unique(file_ids, [str(item) for item in record.get("file_ids") or []])
                add_unique(sediment_ids, [str(item) for item in record.get("sediment_ids") or []])
            conversation_failure = classify_conversation_failure(conversation)
            terminal_message = next(
                (
                    item
                    for item in reversed(conversation_snapshot.get("messages") or [])
                    if (
                        isinstance(item, dict)
                        and str(item.get("role") or "").strip().lower() == "assistant"
                        and str(item.get("content_type") or "").strip().lower() in {"text", "code"}
                        and bool(item.get("text_preview"))
                    )
                ),
                None,
            )
            if (
                terminal_message is not None
                and str(terminal_message.get("content_type") or "").strip().lower() == "code"
                and is_image_generation_arguments(
                    latest_assistant_text,
                    role="assistant",
                    content_type="code",
                )
            ):
                conversation_failure = merge_message_failure(
                    conversation_failure,
                    image_failure("image_tool_error", raw_detail=latest_assistant_text),
                )
        except Exception as exc:
            if _is_account_auth_failure(exc):
                raise
            conversation_probe_error = diagnostic_excerpt(repr(exc), 1000)

    terminal_failure: ImageFailure | None = None
    for failure in (stream_failure, task_failure, conversation_failure):
        terminal_failure = merge_message_failure(terminal_failure, failure)
    failure_detail = _failure_raw_text(terminal_failure, message)

    followup.update({
        "failure_code": terminal_failure.code if terminal_failure else "",
        "task_error": diagnostic_excerpt(task_error, 2000),
        "task_count": len(task_summaries),
        "tasks": task_summaries,
        "task_probe_error": task_probe_error,
        "conversation_probe_error": conversation_probe_error,
        "conversation_message_count": len(conversation_snapshot.get("messages") or []) if conversation_snapshot else 0,
        "latest_assistant_text": diagnostic_excerpt(latest_assistant_text, 2000),
        "conversation_failure": diagnostic_excerpt(_failure_raw_text(conversation_failure), 2000),
        "recovered_file_ids": file_ids,
        "recovered_sediment_ids": sediment_ids,
    })

    if file_ids or sediment_ids:
        try:
            image_urls = _resolve_image_urls_with_monitor(
                backend,
                request,
                conversation_id,
                file_ids,
                sediment_ids,
                index=index,
                total=total,
                path=recovery_path,
                poll=False,
            )
            result_output = _image_result_output_from_urls(
                backend,
                request,
                conversation_id,
                image_urls,
                index,
                total,
                path=recovery_path,
            )
            if result_output:
                logger.info({
                    "event": f"image_{recovery_reason}_recovered_result",
                    "call_id": request.call_id,
                    "conversation_id": conversation_id,
                    "file_ids": file_ids,
                    "sediment_ids": sediment_ids,
                    "url_count": len(image_urls),
                })
                return result_output
        except ImageDownloadError:
            raise
        except Exception as exc:
            followup["result_recovery_error"] = diagnostic_excerpt(repr(exc), 1000)
            raise

    if terminal_failure is not None:
        terminal_upstream_text = latest_assistant_text
        if (
            not terminal_upstream_text
            and stream_failure is not None
            and str(last.get("message_role") or "").strip().lower() == "assistant"
            and str(last.get("content_type") or "").strip().lower() in {"text", "code"}
        ):
            terminal_upstream_text = message
        terminal_exc = ImageGenerationError(
            failure_detail or raw_error,
            failure=terminal_failure.with_raw_detail(failure_detail or terminal_failure.raw_detail),
            conversation_id=conversation_id,
            raw_error=raw_error,
            upstream_error=(
                "" if terminal_failure.code == "upstream_text_reply" else failure_detail
            ),
            raw_upstream_message=terminal_upstream_text,
        )
        if is_timeout:
            setattr(terminal_exc, "stream_timeout_secs", config.image_stream_timeout_secs)
        setattr(terminal_exc, "stream_timeout_followup", followup)
        if conversation_snapshot:
            setattr(terminal_exc, "last_conversation_snapshot", conversation_snapshot)
        raise terminal_exc

    logger.warning({
        "event": f"image_{recovery_reason}_followup",
        "call_id": request.call_id,
        "conversation_id": conversation_id,
        "task_error": diagnostic_excerpt(task_error, 500),
        "task_count": len(task_summaries),
        "file_ids": file_ids,
        "sediment_ids": sediment_ids,
        "conversation_probe_error": conversation_probe_error,
        "task_probe_error": task_probe_error,
    })
    timeout_upstream_text = latest_assistant_text
    if (
        not timeout_upstream_text
        and str(last.get("message_role") or "").strip().lower() == "assistant"
        and str(last.get("content_type") or "").strip().lower() in {"text", "code"}
    ):
        timeout_upstream_text = message
    raise _image_stream_timeout_error(
        raw_error,
        conversation_id,
        followup,
        conversation_snapshot,
        upstream_error=task_error,
        raw_upstream_message=timeout_upstream_text,
        failure_code=failure_code,
    )


def _cleanup_image_conversations_after_success(backend: OpenAIBackendAPI, outputs: Iterable[ImageOutput]) -> None:
    if not config.image_remove_conversation_after_result:
        return
    conversation_ids: list[str] = []
    seen: set[str] = set()
    for output in outputs:
        conversation_id = str(getattr(output, "conversation_id", "") or "").strip()
        if output.kind != "result" or not conversation_id or conversation_id in seen:
            continue
        seen.add(conversation_id)
        conversation_ids.append(conversation_id)
    for conversation_id in conversation_ids:
        try:
            backend.delete_conversation(conversation_id)
            logger.info({"event": "image_conversation_removed", "conversation_id": conversation_id})
        except Exception as exc:
            logger.warning({
                "event": "image_conversation_remove_failed",
                "conversation_id": conversation_id,
                "error": diagnostic_excerpt(exc, 500),
            })


def _image_result_output_from_urls(
        backend: OpenAIBackendAPI,
        request: ConversationRequest,
        conversation_id: str,
        image_urls: list[str],
        index: int,
        total: int,
        *,
        path: str = "",
) -> ImageOutput | None:
    if not image_urls:
        return None
    if request.progress_callback:
        request.progress_callback("receiving_image")
    downloaded_images = _download_image_bytes_with_monitor(
        backend,
        request,
        conversation_id,
        image_urls,
        index,
        total,
        path=path,
    )
    image_items = [
        {"image_bytes": image_data}
        for image_data in downloaded_images
    ]
    delivery_started = time.perf_counter()
    _monitor_image_stage(request, "image_delivering", index=index, total=total)
    formatted = format_image_result(
        image_items,
        request.prompt,
        request.response_format,
        request.base_url,
        int(time.time()),
        requested_size=request.size,
        deadline_monotonic=request.deadline_monotonic or None,
        output_format=request.output_format,
    )
    data = formatted["data"]
    _monitor_image_stage(
        request, "image_delivery_done", index=index, total=total,
        delivery_ms=_elapsed_ms(delivery_started),
    )
    if not data:
        return None
    return ImageOutput(
        kind="result",
        model=request.model,
        index=index,
        total=total,
        data=data,
        image_urls=list(formatted.get("_image_urls") or []),
        conversation_id=conversation_id,
    )


def stream_image_outputs(
        backend: OpenAIBackendAPI,
        request: ConversationRequest,
        index: int = 1,
        total: int = 1,
) -> Iterator[ImageOutput]:
    """执行一张 ChatGPT 图片任务。

    统一原则：上游 SSE 只负责启动/生成阶段；SSE 结束后只进入一次结果解析/轮询。
    不再在文本回复、空结果、轮询超时后叠加多轮长重试，避免一个配置的 300 秒被隐式放大到十几分钟。
    """
    last: dict[str, Any] = {}
    conversation_stream_started = time.perf_counter()
    conversation_wall_started = time.time()
    try:
        for event in conversation_events(
                backend,
                prompt=request.prompt,
                model=request.model,
                images=request.images or [],
                size=request.size,
                quality=request.quality,
                output_format=request.output_format,
                frame_count=request.frame_count,
                frame_duration_ms=request.frame_duration_ms,
        ):
            last = event
            if event.get("type") == "conversation.delta":
                yield ImageOutput(
                    kind="progress",
                    model=request.model,
                    index=index,
                    total=total,
                    text=str(event.get("delta") or ""),
                    upstream_event_type="conversation.delta",
                )
                continue
            if event.get("type") == "conversation.event":
                raw = event.get("raw")
                raw_type = str(raw.get("type") or "") if isinstance(raw, dict) else ""
                yield ImageOutput(
                    kind="progress",
                    model=request.model,
                    index=index,
                    total=total,
                    upstream_event_type=raw_type,
                )
    except (TimeoutError, curl_exceptions.Timeout) as exc:
        yield _recover_after_image_stream_timeout(
            backend,
            request,
            last,
            exc,
            index,
            total,
            conversation_wall_started,
        )
        return
    except curl_exceptions.RequestException as exc:
        if not any((
            last.get("conversation_id"),
            last.get("file_ids"),
            last.get("sediment_ids"),
        )):
            raise
        yield _recover_after_image_stream_timeout(
            backend,
            request,
            last,
            exc,
            index,
            total,
            conversation_wall_started,
            failure_code="image_stream_interrupted",
        )
        return

    conversation_id = str(last.get("conversation_id") or "")
    file_ids = [str(item) for item in last.get("file_ids") or []]
    sediment_ids = [str(item) for item in last.get("sediment_ids") or []]
    message = str(last.get("text") or "").strip()
    stream_failure = last.get("_image_failure")
    stream_failure = stream_failure if isinstance(stream_failure, ImageFailure) else None
    terminal_tool_arguments = last.get("_terminal_tool_arguments")
    terminal_tool_arguments = (
        terminal_tool_arguments if isinstance(terminal_tool_arguments, dict) else None
    )
    turn_use_case = str(last.get("turn_use_case") or "").strip().lower()
    async_task_type = str(last.get("async_task_type") or "").strip().lower()
    message_type = str(last.get("message_type") or "").strip().lower()
    has_image_arguments = is_image_generation_arguments(
        message,
        role=str(last.get("message_role") or ""),
        content_type=str(last.get("content_type") or ""),
    )
    should_poll_for_image = bool(
        (
            request.images
            or turn_use_case == "image gen"
            or async_task_type == "image_gen"
            or message_type in {"image_gen", "image_generation"}
            or has_image_arguments
        )
        and stream_failure is None
    )
    is_text_reply = bool(
        stream_failure is not None
        and stream_failure.code == "upstream_text_reply"
    )
    conversation_stream_ms = int((time.perf_counter() - conversation_stream_started) * 1000)
    http_timing = _backend_http_timing_data(backend)
    if stream_failure is not None and stream_failure.code != "upstream_text_reply":
        _monitor_image_stage(
            request, "image_stream_failed", index=index, total=total,
            conversation_id=conversation_id,
            upstream_error=diagnostic_excerpt(_failure_raw_text(stream_failure), 1000),
            **stream_failure.diagnostic_fields(),
        )
    _monitor_image_stage(
        request,
        "image_stream_resolve_start",
        conversation_id=conversation_id,
        conversation_stream_ms=conversation_stream_ms,
        index=index,
        total=total,
        **http_timing,
    )
    logger.info({
        "event": "image_stream_resolve_start",
        "call_id": request.call_id,
        "conversation_id": conversation_id,
        "file_ids": file_ids,
        "sediment_ids": sediment_ids,
        "tool_invoked": last.get("tool_invoked"),
        "turn_use_case": turn_use_case,
        "async_task_type": async_task_type,
        "message_type": message_type,
        "has_image_arguments": has_image_arguments,
        "has_terminal_tool_arguments": terminal_tool_arguments is not None,
        "is_text_reply": is_text_reply,
        "should_poll_for_image": should_poll_for_image,
        "conversation_stream_ms": conversation_stream_ms,
        **http_timing,
    })
    if request.progress_callback:
        request.progress_callback("image_stream_resolve_start")

    if is_text_reply:
        logger.info({
            "event": "image_stream_text_reply_detected",
            "conversation_id": conversation_id,
            "message_preview": message[:200],
        })

    if terminal_tool_arguments is not None and not file_ids and not sediment_ids and stream_failure is None:
        argument_text = str(terminal_tool_arguments.get("text") or message).strip()
        terminal_failure = image_failure(
            "image_tool_error",
            raw_detail=argument_text,
        )
        _monitor_image_stage(
            request, "image_stream_failed", index=index, total=total,
            conversation_id=conversation_id,
            upstream_error=diagnostic_excerpt(argument_text, 1000),
            **terminal_failure.diagnostic_fields(),
        )
        yield ImageOutput(
            kind="message",
            model=request.model,
            index=index,
            total=total,
            text=argument_text,
            conversation_id=conversation_id,
            failure=terminal_failure,
        )
        return
    if not conversation_id and not file_ids and (
        sediment_ids or should_poll_for_image
        or (stream_failure is not None and stream_failure.code != "upstream_rate_limited")
    ):
        conversation_id = _recover_image_conversation_id(
            backend,
            request,
            reason="stream_result",
            message=message,
            started_at=conversation_wall_started,
        )

    if not file_ids and not sediment_ids and last.get("blocked"):
        _task_failure, detailed_error = _get_detailed_failure_from_tasks(backend, conversation_id)
        policy_failure = image_failure(
            "content_policy_violation",
            raw_detail=detailed_error or message,
        )
        yield ImageOutput(
            kind="message",
            model=request.model,
            index=index,
            total=total,
            text=detailed_error or message or public_image_error_message(policy_failure),
            conversation_id=conversation_id,
            failure=policy_failure,
        )
        return

    if is_text_reply and conversation_id and not file_ids and not sediment_ids:
        task_failure, task_error = _get_detailed_failure_from_tasks(
            backend,
            conversation_id,
            timeout_secs=5.0,
            wait_secs=0.0,
        )
        previous_code = stream_failure.code
        merged_failure = merge_message_failure(stream_failure, task_failure)
        stream_failure = merged_failure
        if task_failure is not None and merged_failure.code != previous_code:
            stream_failure = merged_failure.with_raw_detail(
                task_error or merged_failure.raw_detail or message
            )
            message = task_error or message
            logger.info({
                "event": "image_text_reply_structured_failure",
                "conversation_id": conversation_id,
                "failure_code": stream_failure.code,
                "error": diagnostic_excerpt(message, 1000),
            })

    if stream_failure is not None and not file_ids and not sediment_ids:
        yield ImageOutput(
            kind="message",
            model=request.model,
            index=index,
            total=total,
            text=_failure_raw_text(stream_failure, message),
            conversation_id=conversation_id,
            failure=stream_failure,
        )
        return

    if message and not file_ids and not sediment_ids and not should_poll_for_image and not is_text_reply:
        yield ImageOutput(
            kind="message",
            model=request.model,
            index=index,
            total=total,
            text=message,
            conversation_id=conversation_id,
            failure=image_failure("no_image_generated", raw_detail=message),
        )
        return

    image_urls = _resolve_image_urls_with_monitor(
        backend,
        request,
        conversation_id,
        file_ids,
        sediment_ids,
        poll_timeout_secs=config.image_poll_timeout_secs,
        index=index,
        total=total,
    )
    result_output = _image_result_output_from_urls(
        backend,
        request,
        conversation_id,
        image_urls,
        index,
        total,
    )
    if result_output:
        yield result_output
        return

    if message and not should_poll_for_image:
        yield ImageOutput(
            kind="message",
            model=request.model,
            index=index,
            total=total,
            text=message,
            conversation_id=conversation_id,
            failure=stream_failure or image_failure("no_image_generated", raw_detail=message),
        )
        return

    if conversation_id:
        failure = image_failure("no_image_generated")
        yield ImageOutput(
            kind="message",
            model=request.model,
            index=index,
            total=total,
            text=public_image_error_message(failure),
            conversation_id=conversation_id,
            failure=failure,
        )
        return

    failure = image_failure("no_image_generated")
    yield ImageOutput(
        kind="message",
        model=request.model,
        index=index,
        total=total,
        text=public_image_error_message(failure),
        conversation_id=conversation_id,
        failure=failure,
    )

def _codex_response_images(value: Any) -> list[tuple[str, str]]:
    """从 Codex 响应里抽取图片，返回 (base64 数据, data URL 中的 MIME)。

    data URL 自带 image/gif 时必须透传，否则 GIF 会被当 PNG 落盘/返回。
    第二项为空串表示未知，由调用方按字节魔数识别。
    """
    if isinstance(value, dict):
        if value.get("type") == "image_generation_call" and isinstance(value.get("result"), str):
            result = value["result"].strip()
            if not result:
                return []
            if result.startswith("data:image/"):
                header, _, payload = result.partition(",")
                mime = header[len("data:"):].split(";", 1)[0].strip().lower()
                return [(payload, mime)]
            return [(result, "")]
        images: list[tuple[str, str]] = []
        for item in value.values():
            images.extend(_codex_response_images(item))
        return images
    if isinstance(value, list):
        images: list[tuple[str, str]] = []
        for item in value:
            images.extend(_codex_response_images(item))
        return images
    return []


def stream_codex_image_outputs(
        backend: OpenAIBackendAPI,
        request: ConversationRequest,
        index: int = 1,
        total: int = 1,
) -> Iterator[ImageOutput]:
    codex_started = time.perf_counter()
    _monitor_image_stage(request, "image_codex_response_start", index=index, total=total)
    events = list(backend.iter_codex_image_response_events(
        prompt=request.prompt,
        images=request.images or [],
        size=request.size,
        quality=request.quality,
    ))
    images = _codex_response_images(events)
    if images:
        backend.image_generation_completed = True
    failure: ImageFailure | None = None
    for event in events:
        candidate = classify_upstream_message(event)
        failure = merge_message_failure(
            failure,
            candidate,
        )
    if images and failure is not None and failure.capability == "auth":
        backend._schedule_auth_recovery("codex_image_response_after_success")
    if request.trace_image_perf:
        _monitor_image_stage(
            request,
            "image_codex_response_done",
            response_ms=int((time.perf_counter() - codex_started) * 1000),
            image_count=len(images),
            index=index,
            total=total,
        )
        logger.info({
            "event": "image_codex_response_done",
            "call_id": request.call_id,
            "model": request.model,
            "index": index,
            "total": total,
            "response_ms": int((time.perf_counter() - codex_started) * 1000),
            "image_count": len(images),
        })
    if not images:
        if failure is not None:
            raise ImageGenerationError(
                "",
                failure=failure,
                raw_error="",
                upstream_error=diagnostic_excerpt(
                    _failure_raw_text(failure), 4000
                ),
                raw_upstream_message=diagnostic_excerpt(failure.public_detail, 4000),
            )
        raise ImageGenerationError(
            "No image result found in response",
            failure=image_failure("no_image_generated"),
        )
    delivery_started = time.perf_counter()
    _monitor_image_stage(request, "image_delivering", index=index, total=total)
    formatted = format_image_result(
        [
            {"b64_json": data, "mime_type": mime, "revised_prompt": request.prompt}
            for data, mime in images
        ],
        request.prompt,
        request.response_format,
        request.base_url,
        int(time.time()),
        requested_size=request.size,
        deadline_monotonic=request.deadline_monotonic or None,
        output_format=request.output_format,
    )
    data = formatted["data"]
    _monitor_image_stage(
        request, "image_delivery_done", index=index, total=total,
        delivery_ms=_elapsed_ms(delivery_started),
    )
    if data:
        yield ImageOutput(
            kind="result",
            model=request.model,
            index=index,
            total=total,
            data=data,
            image_urls=list(formatted.get("_image_urls") or []),
        )
        return
    raise ImageGenerationError(
        "No image result found in response",
        failure=image_failure("no_image_generated"),
    )


def _generate_single_svg(
        request: ConversationRequest,
        index: int,
        total: int,
) -> list[ImageOutput]:
    backend: OpenAIBackendAPI | None = None
    started = time.perf_counter()
    try:
        backend = text_backend()
        response = collect_text(
            backend,
            ConversationRequest(
                model="auto",
                prompt=append_svg_prompt(request.prompt),
                deadline_monotonic=request.deadline_monotonic,
            ),
        )
        document = extract_svg_document_from_text(response)
        if document is None:
            raise ImageGenerationError(
                "upstream did not return a valid SVG document",
                failure=image_failure("upstream_error", raw_detail=response[:2000]),
            )
        formatted = format_image_result(
            [{
                "image_bytes": document,
                "mime_type": "image/svg+xml",
            }],
            request.prompt,
            request.response_format,
            request.base_url,
            int(time.time()),
            deadline_monotonic=request.deadline_monotonic or None,
            output_format="svg",
        )
        return [ImageOutput(
            kind="result",
            model=request.model,
            index=index,
            total=total,
            data=formatted["data"],
            image_urls=list(formatted.get("_image_urls") or []),
            account_email=str(getattr(backend, "account_email", "") or ""),
        )]
    except ImageGenerationError:
        raise
    except Exception as exc:
        raise ImageGenerationError(
            str(exc) or "SVG generation failed",
            failure=classify_image_exception(exc),
        ) from exc
    finally:
        if backend is not None:
            backend.close()
        logger.debug({
            "event": "svg_generation_slot_done",
            "model": request.model,
            "index": index,
            "total": total,
            "duration_ms": int((time.perf_counter() - started) * 1000),
        })


def _generate_single_image(
        request: ConversationRequest,
        index: int,
        total: int,
) -> list[ImageOutput]:
    # 逻辑图片槽持有同一个标识；包括账号选择、日志回调和取消在内的所有出口统一释放。
    reservation_id = uuid4().hex
    try:
        return _generate_single_image_attempts(request, index, total, reservation_id=reservation_id)
    finally:
        account_service.release_image_slot("", reservation_id=reservation_id, quota_consumed=None)


def _generate_single_image_attempts(
        request: ConversationRequest,
        index: int,
        total: int,
        *,
        reservation_id: str,
) -> list[ImageOutput]:
    """为单张图片执行生成逻辑（含重试），返回结果列表。

    该函数在独立线程中运行，每个线程使用不同的账号，
    实现并行生图，避免串行超时阻塞。
    """
    account_email = ""
    retry_token = ""
    attempted_tokens: set[str] = set()
    fallback_retry_pending = False
    fallback_retry_used = False
    fallback_from_egress: dict[str, Any] = {}
    image_attempts: list[dict[str, Any]] = []
    retry_error: ImageGenerationError | None = None
    pending_switch_attempt_index: int | None = None
    account_attempt_started = 0.0
    max_account_attempts = (
        config.image_max_account_attempts
        if config.image_account_retry_enabled
        else 1
    )
    single_started = time.perf_counter()

    def attach_attempts(value: Any) -> Any:
        value.image_attempts = [dict(item) for item in image_attempts]
        return value

    def attach_attempts_to_outputs(outputs: list[ImageOutput]) -> None:
        attempts = [dict(item) for item in image_attempts]
        for output in outputs:
            output.image_attempts = attempts

    def retry_with_different_account(
        failure: ImageFailure,
        error: ImageGenerationError | None = None,
    ) -> bool:
        nonlocal retry_token, fallback_retry_pending, retry_error, pending_switch_attempt_index
        if (
            failure.code == "task_interrupted"
            or (request.cancel_event is not None and request.cancel_event.is_set())
            or (
                request.deadline_monotonic > 0
                and time.monotonic() >= request.deadline_monotonic
            )
            or not failure.switch_account
            or len(image_attempts) >= max_account_attempts
        ):
            return False
        retry_token = ""
        fallback_retry_pending = False
        retry_error = attach_attempts(error or ImageGenerationError(
            public_image_error_message(failure),
            failure=failure,
            account_email=account_email,
            raw_error="",
        ))
        pending_switch_attempt_index = len(image_attempts) - 1
        return True

    while True:
        request.monitor_attempt = len(image_attempts) + 1
        if request.cancel_event is not None and request.cancel_event.is_set():
            if retry_token:
                account_service.release_image_slot(token, reservation_id=reservation_id, quota_consumed=None)
            raise ImageGenerationError("图片响应已关闭，停止继续尝试", failure=image_failure("task_interrupted"))
        account_wait_started = time.perf_counter()
        stream_started = 0.0
        try:
            if retry_token:
                token = retry_token
                retry_token = ""
            else:
                if request.progress_callback:
                    request.progress_callback("getting_account")
                _monitor_image_stage(
                    request,
                    "image_getting_account",
                    max_account_attempts=max_account_attempts,
                    index=index,
                    total=total,
                )
                plan_type, _ = split_image_model(request.model)
                codex_model = is_codex_image_model(request.model)
                token = account_service.get_available_access_token(
                    plan_type=plan_type,
                    source_type="codex" if codex_model else None,
                    plan_types=("plus", "team", "pro") if codex_model and not plan_type else None,
                    excluded_tokens=attempted_tokens,
                    deadline_monotonic=request.deadline_monotonic or None,
                    reservation_id=reservation_id,
                )
                attempted_tokens.add(token)
                account_attempt_started = account_wait_started
                fallback_retry_pending = False
                fallback_retry_used = False
                fallback_from_egress = {}
        except ImageAccountSelectionError as exc:
            _monitor_image_stage(
                request,
                "image_local_rejected",
                local_reason="account_pool",
                status="failed",
                index=index,
                total=total,
            )
            if retry_error is not None:
                raise attach_attempts(retry_error) from exc
            raise ImageGenerationError(
                str(exc) or "image generation failed",
                failure=image_failure(exc.code, retry_after=exc.retry_after, raw_detail=str(exc)),
                account_email=account_email,
                image_attempts=image_attempts,
            ) from exc
        except RuntimeError as exc:
            _monitor_image_stage(
                request,
                "image_local_rejected",
                local_reason="account_pool",
                status="failed",
                index=index,
                total=total,
            )
            if retry_error is not None:
                raise attach_attempts(retry_error) from exc
            raise ImageGenerationError(
                str(exc) or "image generation failed",
                failure=image_failure("no_available_account"),
                account_email=account_email,
                image_attempts=image_attempts,
            ) from exc

        emitted_for_token = False
        returned_message = False
        returned_result = False
        image_slot_finalized = False
        attempt_started = account_attempt_started or account_wait_started
        attempt_conversation_id = ""
        attempt_access_token = token
        attempt_refresh_token = ""
        attempt_last_token_refresh_at = None

        def finalize_image_slot(
            success: bool,
            *,
            failure: ImageFailure | None = None,
            error: ImageGenerationError | None = None,
            quota_consumed: bool | None = None,
        ) -> None:
            nonlocal image_slot_finalized
            if image_slot_finalized:
                return
            image_slot_finalized = True
            if success or (backend is not None and backend.image_generation_completed):
                quota_consumed = True
            elif quota_consumed is None and (
                backend is None or not backend.image_generation_submitted
                or (failure is not None and failure.outcome == "text")
                or (
                    failure is not None and failure.code == "upstream_rate_limited"
                    and failure.restore_source in {"tool_text", "tool_text_estimate"}
                )
            ):
                quota_consumed = False
            try:
                if failure is not None and failure.code == "task_interrupted":
                    account_service.release_image_slot(
                        token, reservation_id=reservation_id, quota_consumed=quota_consumed,
                    )
                else:
                    account_service.mark_image_result(
                        token,
                        success,
                        failure=failure,
                        quota_consumed=quota_consumed,
                        capabilities={"auth", "image_generation"}
                        | ({"file_upload"} if request.images else set()),
                        expected_access_token=attempt_access_token,
                        expected_refresh_token=attempt_refresh_token,
                        expected_last_token_refresh_at=attempt_last_token_refresh_at,
                        reservation_id=reservation_id,
                    )
            except Exception as exc:
                logger.warning({
                    "event": "image_account_result_update_failed",
                    "account_email": account_email,
                    "success": success,
                    "failure_code": failure.code if failure is not None else "",
                    "error": diagnostic_excerpt(exc, 500),
                })
                try:
                    account_service.release_image_slot(
                        token, reservation_id=reservation_id, quota_consumed=quota_consumed,
                    )
                except Exception as release_exc:
                    logger.warning({
                        "event": "image_account_slot_release_failed",
                        "account_email": account_email,
                        "error": diagnostic_excerpt(release_exc, 500),
                    })
            attempt: dict[str, Any] = {
                "slot": index,
                "attempt": len(image_attempts) + 1,
                "account_email": account_email,
                "status": (
                    "success"
                    if success
                    else "text_review"
                    if failure is not None and failure.outcome == "text"
                    else "failed"
                ),
                "duration_ms": max(0, int((time.perf_counter() - attempt_started) * 1000)),
            }
            if attempt_conversation_id:
                attempt["conversation_id"] = attempt_conversation_id
            if failure is not None:
                raw_error = str(getattr(error, "raw_error", "") or "").strip()
                if failure.code == "image_poll_timeout":
                    raw_error = ""
                upstream_error = str(
                    getattr(error, "upstream_error", "")
                    or getattr(error, "last_task_error", "")
                    or ""
                ).strip()
                raw_upstream_message = str(
                    getattr(error, "raw_upstream_message", "")
                    or getattr(error, "upstream_message_preview", "")
                    or getattr(error, "last_assistant_text", "")
                    or ""
                ).strip()
                public_error = (
                    error.public_error
                    if error is not None
                    else public_image_error_message(failure)
                )
                failure_fields = {
                    **failure.diagnostic_fields(),
                    "public_error": public_error,
                    "account_failure": failure.verify_account,
                    "switched_account": False,
                }
                if raw_error:
                    failure_fields["raw_error"] = raw_error
                if upstream_error:
                    failure_fields["upstream_error"] = upstream_error
                if raw_upstream_message:
                    failure_fields["raw_upstream_message"] = raw_upstream_message
                if error is not None and getattr(error, "exception_detail", ""):
                    failure_fields["exception_detail"] = error.exception_detail
                attempt.update(failure_fields)
            image_attempts.append(attempt)
            if failure is not None and request.trace_image_perf:
                _monitor_image_stage(
                    request,
                    "image_attempt_failed",
                    status="text_review" if failure.outcome == "text" else "failed",
                    **failure.diagnostic_fields(),
                    public_error=attempt.get("public_error", ""),
                    raw_error=attempt.get("raw_error", ""),
                    upstream_error=attempt.get("upstream_error", ""),
                    account_failure=failure.verify_account,
                    account_email=account_email,
                    conversation_id=attempt_conversation_id,
                    stream_error_ms=(
                        int((time.perf_counter() - stream_started) * 1000)
                        if stream_started > 0
                        and failure.code in {"image_stream_timeout", "image_stream_interrupted"}
                        else 0
                    ),
                    index=index,
                    total=total,
                )

        account_wait_ms = int((time.perf_counter() - account_wait_started) * 1000)
        account = account_service.get_account(token) or {}
        attempt_refresh_token = str(account.get("refresh_token") or "").strip()
        attempt_last_token_refresh_at = account.get("last_token_refresh_at")
        account_email = str(account.get("email") or "").strip()
        if pending_switch_attempt_index is not None:
            previous_attempt = image_attempts[pending_switch_attempt_index]
            previous_attempt["switched_account"] = True
            logger.warning({
                "event": "image_cross_account_retry",
                "call_id": request.call_id,
                "failure_code": previous_attempt.get("failure_code", ""),
                "account_email": previous_attempt.get("account_email", ""),
                "next_account_email": account_email,
                "attempted_account_count": len(image_attempts) + 1,
                "max_account_attempts": max_account_attempts,
                "index": index,
            })
            if request.trace_image_perf:
                _monitor_image_stage(
                    request,
                    "image_cross_account_retry",
                    status="retrying",
                    failure_code=previous_attempt.get("failure_code", ""),
                    account_email=account_email,
                    previous_account_email=previous_attempt.get("account_email", ""),
                    account_switch_count=len(image_attempts),
                    max_account_attempts=max_account_attempts,
                    index=index,
                    total=total,
                )
            pending_switch_attempt_index = None
        retry_error = None
        _monitor_image_stage(
            request,
            "image_account_lookup",
            account_wait_ms=account_wait_ms,
            account_email=account_email,
            account_found=bool(account),
            max_account_attempts=max_account_attempts,
            index=index,
            total=total,
        )
        if account_wait_ms >= 5000:
            logger.warning({
                "event": "image_account_wait_slow",
                "call_id": request.call_id,
                "account_wait_ms": account_wait_ms,
                "account_email": account_email,
                "index": index,
            })
        logger.debug({
            "event": "image_account_lookup",
            "call_id": request.call_id,
            "token_prefix": token[:12] + "..." if len(token) > 12 else token,
            "account_email": account_email,
            "account_found": bool(account),
            "account_wait_ms": account_wait_ms,
            "index": index,
        })
        backend: OpenAIBackendAPI | None = None
        egress_acquired = False
        try:
            egress_started = time.perf_counter()
            fallback_profile = None
            using_fallback_profile = fallback_retry_pending
            fallback_retry_pending = False
            if using_fallback_profile:
                fallback_profile = proxy_settings.get_fallback_profile(
                    upstream=True,
                    reserve_image_egress=True,
                    deadline_monotonic=request.deadline_monotonic or None,
                )
                if fallback_profile is None:
                    raise ImageGenerationError(
                        "fallback proxy is not configured",
                        failure=image_failure("upstream_connection_failed"),
                        account_email=account_email,
                    )
            backend = OpenAIBackendAPI(
                access_token=token,
                proxy_profile=fallback_profile,
                reserve_image_egress=fallback_profile is None,
                deadline_monotonic=request.deadline_monotonic or None,
            )
            backend.before_image_submit = lambda: account_service.mark_image_request_submitted(reservation_id)
            if request.trace_image_perf:
                egress_data = _backend_egress_data(backend)
                if using_fallback_profile:
                    egress_data.update({
                        "fallback_retry": True,
                        "fallback_from_egress_key": fallback_from_egress.get("egress_key", ""),
                        "fallback_from_egress_label": fallback_from_egress.get("egress_label", ""),
                    })
                _monitor_image_stage(
                    request,
                    "image_egress_waiting",
                    account_email=account_email,
                    index=index,
                    total=total,
                    **egress_data,
                )
            egress_acquired = bool(
                getattr(backend.proxy_profile, "image_egress_reserved", False)
            )
            egress_acquire_ms = proxy_settings.acquire_image_egress(
                backend.proxy_profile,
                deadline_monotonic=request.deadline_monotonic or None,
            )
            egress_acquired = (
                int(getattr(backend.proxy_profile, "image_concurrency_limit", 0) or 0) > 0
            )
            egress_wait_ms = int((time.perf_counter() - egress_started) * 1000)
            if request.trace_image_perf:
                egress_data = _backend_egress_data(backend)
                if using_fallback_profile:
                    egress_data.update({
                        "fallback_retry": True,
                        "fallback_from_egress_key": fallback_from_egress.get("egress_key", ""),
                        "fallback_from_egress_label": fallback_from_egress.get("egress_label", ""),
                    })
                _monitor_image_stage(
                    request,
                    "image_egress_ready",
                    egress_wait_ms=egress_wait_ms,
                    egress_acquire_ms=egress_acquire_ms,
                    account_email=account_email,
                    index=index,
                    total=total,
                    **egress_data,
                )
                logger.debug({
                    "event": "image_egress_ready",
                    "call_id": request.call_id,
                    "model": request.model,
                    "index": index,
                    "total": total,
                    "account_email": account_email,
                    "egress_wait_ms": egress_wait_ms,
                    "egress_acquire_ms": egress_acquire_ms,
                    **egress_data,
                })
            if request.progress_callback or request.trace_image_perf:
                backend.progress_callback = _image_progress_callback_with_monitor(
                    request,
                    index,
                    total,
                    lambda: account_email,
                )
            stream_fn = stream_codex_image_outputs if is_codex_image_model(request.model) else stream_image_outputs
            outputs: list[ImageOutput] = []
            stream_started = time.perf_counter()
            for output in stream_fn(backend, request, index, total):
                if account_email and not output.account_email:
                    output.account_email = account_email
                if output.conversation_id:
                    attempt_conversation_id = output.conversation_id
                if output.kind == "message" and request.message_as_error:
                    failure = output.failure or image_failure(
                        "no_image_generated",
                        raw_detail=output.text,
                    )
                    raise ImageGenerationError(
                        output.text,
                        failure=failure,
                        account_email=account_email,
                        conversation_id=output.conversation_id,
                        raw_error="",
                        raw_upstream_message=output.text or "",
                    )
                emitted_for_token = True
                returned_message = output.kind == "message"
                returned_result = returned_result or output.kind == "result"
                outputs.append(output)
            stream_ms = int((time.perf_counter() - stream_started) * 1000)
            if request.trace_image_perf:
                _monitor_image_stage(
                    request,
                    "image_single_stream_done",
                    stream_ms=stream_ms,
                    returned_message=returned_message,
                    returned_result=returned_result,
                    account_email=account_email,
                    index=index,
                    total=total,
                )
                logger.info({
                    "event": "image_single_stream_done",
                    "call_id": request.call_id,
                    "model": request.model,
                    "index": index,
                    "total": total,
                    "stream_ms": stream_ms,
                    "returned_message": returned_message,
                    "returned_result": returned_result,
                    "account_email": account_email,
                })
            if returned_message:
                message_output = outputs[-1] if outputs else None
                message_failure = (
                    message_output.failure
                    if message_output is not None and message_output.failure is not None
                    else image_failure(
                        "no_image_generated",
                        raw_detail=message_output.text if message_output is not None else "",
                    )
                )
                message_error = ImageGenerationError(
                    message_output.text if message_output is not None else "image generation failed",
                    failure=message_failure,
                    account_email=account_email,
                    conversation_id=attempt_conversation_id,
                    raw_error="",
                    raw_upstream_message=message_output.text if message_output is not None else "",
                    image_attempts=image_attempts,
                )
                finalize_image_slot(False, failure=message_failure, error=message_error)
                attach_attempts_to_outputs(outputs)
                if retry_with_different_account(message_failure, message_error):
                    continue
                if request.trace_image_perf:
                    _monitor_image_stage(
                        request,
                        "image_single_done",
                        total_ms=int((time.perf_counter() - single_started) * 1000),
                        status="message",
                        account_email=account_email,
                        index=index,
                        total=total,
                    )
                    logger.info({
                        "event": "image_single_done",
                        "call_id": request.call_id,
                        "model": request.model,
                        "index": index,
                        "total": total,
                        "total_ms": int((time.perf_counter() - single_started) * 1000),
                        "status": "message",
                        "account_email": account_email,
                    })
                return outputs
            if not returned_result:
                missing_result_failure = image_failure("no_image_generated")
                if emitted_for_token:
                    attempt_conversation_id = outputs[-1].conversation_id if outputs else ""
                raise ImageGenerationError(
                    "upstream completed without generating images",
                    failure=missing_result_failure,
                    account_email=account_email,
                    conversation_id=attempt_conversation_id,
                    image_attempts=image_attempts,
                )
            _cleanup_image_conversations_after_success(backend, outputs)
            finalize_image_slot(True)
            attach_attempts_to_outputs(outputs)
            if request.slot_result_callback is not None:
                request.slot_result_callback(index, outputs)
            if request.trace_image_perf:
                result_images = image_output_metadata([
                    item for output in outputs if output.kind == "result" for item in output.data
                ])
                _monitor_image_stage(
                    request,
                    "image_single_done",
                    total_ms=int((time.perf_counter() - single_started) * 1000),
                    status="success",
                    account_email=account_email,
                    index=index,
                    total=total,
                )
                logger.info({
                    "event": "image_single_done",
                    "call_id": request.call_id,
                    "model": request.model,
                    "index": index,
                    "total": total,
                    "total_ms": int((time.perf_counter() - single_started) * 1000),
                    "status": "success",
                    "account_email": account_email,
                    "requested_size": request.size or "auto",
                    "quality": request.quality,
                    "response_format": request.response_format,
                    "image_count": len(result_images),
                    "result_images": result_images,
                })
            return outputs
        except Exception as exc:
            failure = (
                image_failure("task_interrupted", raw_detail=str(exc))
                if isinstance(exc, ImageEgressDeadlineError)
                else classify_image_exception(exc)
            )
            attempt_conversation_id = str(getattr(exc, "conversation_id", "") or attempt_conversation_id)
            # 尝试耗时用于重试判断，不代表发生了 SSE 断流。
            attempt_error_ms = int((time.perf_counter() - stream_started) * 1000) if stream_started > 0 else 0
            http_timing = _backend_http_timing_data(backend)
            quick_timeout_retry_ms = min(30000, max(5000, int(config.image_stream_timeout_secs * 1000 * 0.2)))
            early_connection_failure = (
                not emitted_for_token
                and (backend is None or not backend.image_generation_submitted)
                and (attempt_error_ms == 0 or attempt_error_ms <= quick_timeout_retry_ms)
                and failure.code in {
                    "upstream_connection_failed",
                    "upstream_connection_timeout",
                    "upstream_unavailable",
                }
            )
            fallback_reference = proxy_settings.get_fallback_proxy_reference()
            if early_connection_failure and fallback_reference and not fallback_retry_used:
                fallback_retry_used = True
                fallback_retry_pending = True
                retry_token = token
                fallback_from_egress = _backend_egress_data(backend) if backend is not None else {}
                logger.warning({
                    "event": "image_stream_fallback_retry",
                    "request_token": token,
                    "account_email": account_email,
                    "index": index,
                    "fallback_proxy_configured": True,
                    "fallback_from_egress_key": fallback_from_egress.get("egress_key", ""),
                    "fallback_from_egress_label": fallback_from_egress.get("egress_label", ""),
                    "attempt_error_ms": attempt_error_ms,
                    "error": str(exc)[:200],
                })
                if request.trace_image_perf:
                    _monitor_image_stage(
                        request,
                        "image_egress_fallback_retry",
                        account_email=account_email,
                        index=index,
                        total=total,
                        status="retrying",
                        fallback_from_egress_key=fallback_from_egress.get("egress_key", ""),
                        fallback_from_egress_label=fallback_from_egress.get("egress_label", ""),
                    )
                continue

            if isinstance(exc, ImageGenerationError):
                image_error = exc
                if account_email and not image_error.account_email:
                    image_error.account_email = account_email
            else:
                upstream_http_error = isinstance(exc, UpstreamHTTPError)
                explicit_raw_error = getattr(exc, "raw_error", None)
                raw_error = (
                    ""
                    if upstream_http_error
                    else str(explicit_raw_error or "").strip()
                    if explicit_raw_error is not None
                    else (
                        ""
                        if failure.code == "image_poll_timeout"
                        else str(exc).strip() or "image generation failed"
                    )
                )
                upstream_error = str(
                    getattr(exc, "upstream_error", "")
                    or getattr(exc, "last_task_error", "")
                    or (str(exc) if upstream_http_error else "")
                )
                raw_upstream_message = str(
                    getattr(exc, "raw_upstream_message", "")
                    or ""
                )
                image_error = ImageGenerationError(
                    raw_error,
                    failure=failure,
                    account_email=account_email,
                    conversation_id=attempt_conversation_id,
                    raw_error=raw_error,
                    upstream_error=upstream_error,
                    raw_upstream_message=raw_upstream_message,
                    image_attempts=image_attempts,
                )
                for attr in (
                    "conversation_id",
                    "poll_attempts",
                    "poll_timeout_secs",
                    "last_task_error",
                    "last_conversation_snapshot",
                    "last_assistant_text",
                    "stream_timeout_secs",
                    "stream_timeout_followup",
                ):
                    if hasattr(exc, attr):
                        setattr(image_error, attr, getattr(exc, attr))

            # 仅在失败时采集原始异常，不包含局部变量；诊断只随内部尝试记录保存。
            image_error.exception_detail = json.dumps(
                scrub_diagnostic_value(
                    {
                        "exception_type": type(exc).__name__,
                        "message": diagnostic_excerpt(exc, 4000),
                        "original_status_code": getattr(exc, "status_code", None),
                        "upstream_error_type": getattr(exc, "upstream_error_type", ""),
                        "upstream_request_id": getattr(exc, "upstream_request_id", ""),
                        **(
                            {"image_output": failure.raw_detail}
                            if failure.code == "image_output_format_mismatch" else {}
                        ),
                        "traceback": diagnostic_excerpt(
                            "".join(traceback.format_exception(exc, limit=12)), 12000,
                        ),
                    },
                    sensitive_values=(attempt_access_token, attempt_refresh_token, token),
                ),
                ensure_ascii=False, indent=2,
            )

            # 图片数据已完成下载与格式化后，后置清理/遥测异常不能抹掉可交付结果。
            if any(output.kind == "result" and output.data for output in outputs):
                finalize_image_slot(True)
                attach_attempts(image_error)
                if request.slot_result_callback is not None:
                    request.slot_result_callback(index, outputs)
                outputs.append(ImageOutput(
                    kind="message",
                    model=request.model,
                    index=index,
                    total=total,
                    text=public_image_error_message(failure),
                    failure=failure,
                    account_email=account_email,
                    conversation_id=attempt_conversation_id,
                    image_attempts=list(image_attempts),
                ))
                return outputs

            logger.warning({
                "event": "image_attempt_failed",
                "request_token": token,
                "account_email": account_email,
                "error": diagnostic_excerpt(image_error.raw_error or str(image_error), 1000),
                "public_error": diagnostic_excerpt(image_error.public_error, 1000),
                "failure_code": failure.code,
                "status_code": failure.status_code,
                "account_failure": failure.verify_account,
                "attempt_error_ms": attempt_error_ms,
                "index": index,
                **http_timing,
            })
            finalize_image_slot(
                False,
                failure=failure,
                error=image_error,
                quota_consumed=True if failure.code == "image_download_failed" else None,
            )
            attach_attempts(image_error)
            if retry_with_different_account(failure, image_error):
                continue
            if image_error is exc:
                raise
            raise image_error from exc
        finally:
            # BaseException、取消和出口重试都必须收口；出口重试保留同一预占。
            if not image_slot_finalized and not retry_token:
                account_service.release_image_slot(
                    token, reservation_id=reservation_id, quota_consumed=None,
                )
            if egress_acquired and backend is not None:
                proxy_settings.release_image_egress(backend.proxy_profile)
            if backend is not None:
                _monitor_image_stage(request, "image_backend_closing", index=index, total=total)
                backend.close()
                _monitor_image_stage(request, "image_backend_closed", index=index, total=total)


def _select_image_pool_error(errors: dict[int, Exception]) -> Exception | None:
    """Select one deterministic failure and retain every slot's attempts."""
    if not errors:
        return None

    def score(item: tuple[int, Exception]) -> tuple[int, int]:
        slot, exc = item
        failure = classify_image_exception(exc)
        return (
            image_failure_priority(failure),
            -slot,
        )

    _, selected = max(errors.items(), key=score)
    selected_failure = classify_image_exception(selected)
    setattr(selected, "failure", selected_failure)

    attempts: list[dict[str, Any]] = []
    for slot, exc in sorted(errors.items()):
        raw_attempts = getattr(exc, "image_attempts", None)
        if not isinstance(raw_attempts, (list, tuple)):
            continue
        for attempt_number, raw_attempt in enumerate(raw_attempts, start=1):
            if not isinstance(raw_attempt, dict):
                continue
            attempt = dict(raw_attempt)
            attempt.setdefault("slot", slot)
            attempt.setdefault("attempt", attempt_number)
            if attempt not in attempts:
                attempts.append(attempt)

    attempts.sort(
        key=lambda item: (
            int(item.get("slot") or 0),
            int(item.get("attempt") or 0),
        )
    )
    if attempts:
        setattr(selected, "image_attempts", attempts)
    return selected


def stream_image_outputs_with_pool(request: ConversationRequest) -> Iterator[ImageOutput]:
    """并行生成多张图片，每张图片使用独立线程和账号，互不阻塞。"""
    validate_image_output_request(
        request.model,
        request.output_format,
        has_references=bool(request.images),
    )
    if not is_supported_image_model(request.model):
        _monitor_image_stage(
            request,
            "image_local_rejected",
            local_reason="unsupported_model",
            status="failed",
        )
        raise ImageGenerationError(
            "unsupported image model,supported models: " + ", ".join(sorted(IMAGE_MODELS)),
            failure=image_failure("unsupported_model"),
        )

    if request.deadline_monotonic <= 0:
        request.deadline_monotonic = (
            time.monotonic() + max(0.001, float(config.image_request_timeout_secs))
        )
    if request.cancel_event is None:
        request.cancel_event = threading.Event()

    if _image_output_format(request.output_format) == "svg":
        errors: dict[int, Exception] = {}
        succeeded = False
        for index in range(1, request.n + 1):
            try:
                outputs = _generate_single_svg(replace(request), index, request.n)
            except Exception as exc:
                errors[index] = exc
                logger.warning({
                    "event": "svg_generation_slot_error",
                    "index": index,
                    "error": diagnostic_excerpt(exc, 300),
                })
                continue
            if any(output.kind == "result" and output.data for output in outputs):
                succeeded = True
                if request.slot_result_callback is not None:
                    request.slot_result_callback(index, outputs)
            for output in outputs:
                yield output
        if succeeded:
            return
        if selected_error := _select_image_pool_error(errors):
            raise selected_error
        raise ImageGenerationError(
            "no text account could generate SVG output",
            failure=image_failure("no_available_account"),
        )

    if request.n <= 1:
        # 单张图片，直接执行（无需线程池开销）
        outputs = _generate_single_image(replace(request), 1, 1)
        if not outputs:
            raise ImageGenerationError(
                "image generation completed without output",
                failure=image_failure("no_image_generated"),
            )
        for output in outputs:
            yield output
        return

    # 多张图片：根据配置选择并行或串行执行
    if not config.image_parallel_generation:
        logger.info({
            "event": "image_serial_generation_start",
            "n": request.n,
            "model": request.model,
        })
        successful_slots: set[int] = set()
        errors: dict[int, Exception] = {}
        for index in range(1, request.n + 1):
            try:
                outputs = _generate_single_image(replace(request), index, request.n)
            except Exception as exc:
                _capture_failed_image_attempts(request, exc)
                errors[index] = exc
                logger.warning({
                    "event": "image_serial_generation_error",
                    "index": index,
                    "error": str(exc)[:300],
                })
                if time.monotonic() >= request.deadline_monotonic:
                    break
                continue
            if any(output.kind == "result" and output.data for output in outputs):
                successful_slots.add(index)
            for output in outputs:
                yield output
        if successful_slots:
            for index, exc in errors.items():
                failure = getattr(exc, "failure", None) or classify_image_exception(exc)
                logger.warning({
                    "event": "image_serial_partial_failure",
                    "failed_index": index,
                    "error": str(exc)[:200],
                })
                yield ImageOutput(
                    kind="message",
                    model=request.model,
                    index=index,
                    total=request.n,
                    text=public_image_error_message(failure, exc),
                    failure=failure,
                    image_attempts=list(getattr(exc, "image_attempts", None) or []),
                )
            return
        if selected_error := _select_image_pool_error(errors):
            raise selected_error
        raise ImageGenerationError(
            "no account in the pool could generate images",
            failure=image_failure("no_available_account"),
        )

    logger.info({
        "event": "image_parallel_generation_start",
        "n": request.n,
        "model": request.model,
    })
    # 每张图片一个线程，同时启动
    futures = {}
    errors: dict[int, Exception] = {}
    successful_slots: set[int] = set()
    processed_futures = set()
    executor = ThreadPoolExecutor(max_workers=request.n)

    def consume_future(future: Any) -> list[ImageOutput]:
        index = futures[future]
        processed_futures.add(future)
        try:
            outputs = future.result()
        except Exception as exc:
            _capture_failed_image_attempts(request, exc)
            errors[index] = exc
            error_text = str(exc)
            logger.warning({
                "event": "image_parallel_generation_error",
                "index": index,
                "error": error_text[:300],
            })
            if not successful_slots:
                logger.warning({
                    "event": "image_parallel_failure_before_success",
                    "failed_index": index,
                    "error": error_text[:200],
                })
            return []
        if any(output.kind == "result" and output.data for output in outputs):
            successful_slots.add(index)
        return outputs

    try:
        for index in range(1, request.n + 1):
            if request.execution_callback is not None:
                request.execution_callback(1)
            try:
                future = executor.submit(_generate_single_image, replace(request), index, request.n)
            except BaseException:
                if request.execution_callback is not None:
                    request.execution_callback(-1)
                raise
            if request.execution_callback is not None:
                future.add_done_callback(lambda _: request.execution_callback(-1))
            futures[future] = index

        # yield 结果：按完成顺序立即输出，不再等所有图片都结束后才返回成功结果。
        try:
            remaining = max(0.0, request.deadline_monotonic - time.monotonic())
            for future in as_completed(futures, timeout=remaining):
                for output in consume_future(future):
                    yield output
        except FuturesTimeoutError:
            pending = [future for future in futures if future not in processed_futures]
            done, _ = wait(pending, timeout=0.05)
            for future in done:
                for output in consume_future(future):
                    yield output
            for future in pending:
                if future in processed_futures:
                    continue
                index = futures[future]
                future.cancel()
                errors[index] = ImageGenerationError(
                    f"image slot {index} exceeded the request deadline",
                    failure=image_failure("task_interrupted"),
                )
    finally:
        request.cancel_event.set()
        for future in futures:
            if not future.done():
                future.cancel()
        executor.shutdown(wait=False, cancel_futures=True)

    # 如果有失败但也有成功，记录警告
    if successful_slots:
        for index in range(1, request.n + 1):
            if index in errors:
                error = errors[index]
                failure = getattr(error, "failure", None) or classify_image_exception(error)
                logger.warning({
                    "event": "image_parallel_partial_failure",
                    "failed_index": index,
                    "error": str(error)[:200],
                })
                yield ImageOutput(
                    kind="message",
                    model=request.model,
                    index=index,
                    total=request.n,
                    text=public_image_error_message(failure, error),
                    failure=failure,
                    image_attempts=list(getattr(error, "image_attempts", None) or []),
                )
        return

    if selected_error := _select_image_pool_error(errors):
        raise selected_error
    raise ImageGenerationError(
        "no account in the pool could generate images",
        failure=image_failure("no_available_account"),
    )


def _image_stream_payload(output: ImageOutput, event_type: str, payload: dict[str, Any]) -> dict[str, Any]:
    item = {"type": event_type, **payload}
    if output.account_email:
        item["_account_email"] = output.account_email
    if output.conversation_id:
        item["_conversation_id"] = output.conversation_id
    if output.image_attempts:
        item["_image_attempts"] = [dict(attempt) for attempt in output.image_attempts]
    return item


def stream_image_chunks(
    outputs: Iterable[ImageOutput],
    event_prefix: str = "image_generation",
    usage_builder: Callable[[list[dict[str, Any]]], dict[str, Any]] | None = None,
    partial_images: object = 0,
) -> Iterator[dict[str, Any]]:
    try:
        prefix = str(event_prefix or "image_generation").strip() or "image_generation"
        has_completed_image = False
        # ChatGPT Web only gives us final image bytes here. Emitting those bytes as a
        # synthetic partial_image makes some clients display the same image twice.
        for output in outputs:
            if output.kind == "result":
                for item_index, item in enumerate(output.data):
                    if not isinstance(item, dict):
                        continue
                    b64_json = str(item.get("b64_json") or "").strip()
                    if not b64_json:
                        continue
                    completed: dict[str, Any] = {"b64_json": b64_json}
                    if usage_builder:
                        usage = usage_builder([item])
                        if usage:
                            completed["usage"] = usage
                    completed_payload = _image_stream_payload(output, f"{prefix}.completed", completed)
                    completed_payload["_image_metadata"] = image_output_metadata([item])
                    if output.image_urls:
                        completed_payload["_image_urls"] = list(output.image_urls)
                    yield completed_payload
                    has_completed_image = True
            elif output.kind == "message" and output.text:
                if has_completed_image and output.failure is not None:
                    partial_payload = _image_stream_payload(
                        output,
                        f"{prefix}.partial_success",
                        {
                            "partial_success": True,
                            "warning": "部分图片生成失败，已返回可用图片；失败详情已记录。",
                            "error": {
                                "message": public_image_error_message(output.failure),
                                "type": "image_generation_error",
                                "code": output.failure.code,
                            },
                        },
                    )
                    partial_payload["_image_failure"] = output.failure.diagnostic_fields()
                    yield partial_payload
                else:
                    yield _image_stream_payload(
                        output,
                        f"{prefix}.failed",
                        {"error": {"message": output.text, "type": "image_generation_error"}},
                    )
    finally:
        close_iterator(outputs)


def collect_image_outputs(
        outputs: Iterable[ImageOutput],
        result_callback: Callable[[list[dict[str, Any]]], None] | None = None,
) -> dict[str, Any]:
    created = None
    data: list[dict[str, Any]] = []
    message = ""
    progress_parts: list[str] = []
    account_email = ""
    conversation_id = ""
    image_urls: list[str] = []
    image_attempts: list[dict[str, Any]] = []
    failed_output: ImageOutput | None = None
    for output in outputs:
        created = created or output.created
        if output.account_email and not account_email:
            account_email = output.account_email
        if output.conversation_id and not conversation_id:
            conversation_id = output.conversation_id
        for attempt in output.image_attempts:
            if isinstance(attempt, dict) and attempt not in image_attempts:
                image_attempts.append(dict(attempt))
        if output.kind == "progress" and output.text:
            progress_parts.append(output.text)
        elif output.kind == "message":
            message = output.text
            if output.failure is not None and failed_output is None:
                failed_output = output
        elif output.kind == "result":
            data.extend(output.data)
            image_urls.extend(output.image_urls)
            if callable(result_callback) and output.data:
                result_callback([dict(item) for item in data])

    if failed_output is not None:
        failure = failed_output.failure or image_failure(
            "no_image_generated",
            raw_detail=failed_output.text,
        )
        if data:
            result: dict[str, Any] = {
                "created": created or int(time.time()),
                "data": data,
                "partial_success": True,
                "warning": "部分图片生成失败，已返回可用图片；失败详情已记录。",
                "_call_status": "partial_success",
                "_call_error": public_image_error_message(failure),
                "error_code": failure.code,
                "_image_failure": failure.diagnostic_fields(),
            }
            if account_email:
                result["_account_email"] = account_email
            if conversation_id:
                result["_conversation_id"] = conversation_id
            if image_urls:
                result["_image_urls"] = list(dict.fromkeys(image_urls))
            if image_attempts:
                result["_image_attempts"] = image_attempts
            return result
        raise ImageGenerationError(
            failed_output.text or public_image_error_message(failure),
            failure=failure,
            account_email=failed_output.account_email or account_email,
            conversation_id=failed_output.conversation_id or conversation_id,
            image_attempts=image_attempts,
        )

    result: dict[str, Any] = {"created": created or int(time.time()), "data": data}
    if not data:
        text = message or "".join(progress_parts).strip()
        if text:
            result["message"] = text
    if account_email:
        result["_account_email"] = account_email
    if conversation_id:
        result["_conversation_id"] = conversation_id
    if image_urls:
        result["_image_urls"] = list(dict.fromkeys(image_urls))
    if image_attempts:
        result["_image_attempts"] = image_attempts
    return result
