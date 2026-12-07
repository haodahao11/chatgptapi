from __future__ import annotations

import json
import re
import threading
import time
from dataclasses import dataclass, field
from typing import Any, Callable
from uuid import uuid4

from anyio import CancelScope, fail_after
from fastapi import HTTPException
from fastapi.concurrency import run_in_threadpool
from starlette.background import BackgroundTask
from fastapi.responses import JSONResponse, StreamingResponse

from services.call_record_service import CallRecordService
from services.storage.call_record_repository import CallRecordCursorMismatch

from services.image_failure import (
    ImageFailure,
    ImageGenerationError,
    classify_image_exception,
    confirmed_image_policy_failure,
    is_text_review_failure_code,
    public_image_error_message,
)
from services.protocol.error_response import anthropic_error_response, openai_error_response
from services.realtime_monitor_service import realtime_monitor_service
from utils.diagnostics import (
    diagnostic_excerpt,
    exception_diagnostic_fields,
    scrub_diagnostic_value,
)
from utils.helper import (
    anthropic_sse_stream, close_iterator, image_sse_stream,
    prepend_stream_item, sse_json_stream,
)
from utils.image_tokens import image_output_metadata
from utils.log import logger
from utils.timezone import beijing_from_timestamp, beijing_now_str

LOG_TYPE_CALL = "call"
LOG_TYPE_ACCOUNT = "account"
INTERNAL_RESPONSE_KEYS = {
    "_account_email",
    "_call_error",
    "_conversation_id",
    "_call_id",
    "_call_status",
    "_image_urls",
    "_image_attempts",
    "_image_failure",
    "_image_metadata",
}
LOG_IMAGE_URL_RE = re.compile(r"(?:!\[[^\]]*\]\()(?P<url>(?:https?://|/images/|/image-thumbnails/)[^\s)\"']+)\)")
PERF_WAIT_WARN_MS = 1000
REQUEST_TEXT_EXCERPT_LIMIT = 1000
REQUEST_TEXT_FULL_LIMIT = 50000

LogService = CallRecordService
LogCursorMismatch = CallRecordCursorMismatch
log_service = LogService()


def cleanup_old_logs() -> dict[str, int | bool]:
    from services.config import config
    from services.retention_cleanup_service import retention_cleanup_coordinator

    return retention_cleanup_coordinator.run_logs(config.log_retention_hours)


def _auto_cleanup_worker(stop_event: threading.Event) -> None:
    from services.retention_cleanup_service import retention_cleanup_coordinator

    retention_cleanup_coordinator.scheduler_worker(stop_event)


def start_log_cleanup_scheduler(stop_event: threading.Event) -> threading.Thread:
    from services.retention_cleanup_service import start_retention_cleanup_scheduler

    return start_retention_cleanup_scheduler(stop_event)


def _collect_urls(value: object) -> list[str]:
    urls: list[str] = []
    if isinstance(value, dict):
        for key, item in value.items():
            if key == "url" and isinstance(item, str):
                urls.append(item)
            elif key in {"urls", "_image_urls"} and isinstance(item, list):
                urls.extend(str(url) for url in item if isinstance(url, str))
            else:
                urls.extend(_collect_urls(item))
    elif isinstance(value, list):
        for item in value:
            urls.extend(_collect_urls(item))
    elif isinstance(value, str):
        urls.extend(match.group("url").rstrip(".,;") for match in LOG_IMAGE_URL_RE.finditer(value))
    return urls


def _collect_account_emails(value: object) -> list[str]:
    emails: list[str] = []
    if isinstance(value, dict):
        for key, item in value.items():
            if key in {"_account_email", "account_email"} and isinstance(item, str) and item.strip():
                emails.append(item.strip())
            else:
                emails.extend(_collect_account_emails(item))
    elif isinstance(value, list):
        for item in value:
            emails.extend(_collect_account_emails(item))
    return emails


def _collect_conversation_ids(value: object) -> list[str]:
    ids: list[str] = []
    if isinstance(value, dict):
        for key, item in value.items():
            if key == "_conversation_id" and isinstance(item, str) and item.strip():
                ids.append(item.strip())
            else:
                ids.extend(_collect_conversation_ids(item))
    elif isinstance(value, list):
        for item in value:
            ids.extend(_collect_conversation_ids(item))
    return ids


IMAGE_ATTEMPT_KEYS = {
    "slot",
    "attempt",
    "account_email",
    "status",
    "failure_code",
    "failure_scope",
    "failure_capability",
    "failure_retryable",
    "failure_account_failure",
    "failure_retry_after",
    "status_code",
    "error_type",
    "public_error",
    "raw_error",
    "upstream_error",
    "raw_upstream_message",
    "exception_detail",
    "account_failure",
    "switched_account",
    "conversation_id",
    "duration_ms",
    "monitor",
}
IMAGE_ATTEMPT_INTEGER_KEYS = {
    "slot", "attempt", "duration_ms", "status_code", "failure_retry_after",
}
IMAGE_ATTEMPT_BOOLEAN_KEYS = {
    "failure_retryable", "failure_account_failure", "account_failure", "switched_account",
}


def _normalize_image_attempt_bool(value: object) -> bool | None:
    if isinstance(value, bool):
        return value
    if isinstance(value, str):
        normalized = value.strip().lower()
        if normalized == "true":
            return True
        if normalized == "false":
            return False
    return None


def _normalize_image_attempt_int(key: str, value: object) -> int | None:
    try:
        parsed = int(value)
    except (TypeError, ValueError):
        return None
    return max(1 if key in {"slot", "attempt"} else 0, parsed)


def _normalize_image_attempt_monitor(value: object) -> dict[str, object] | None:
    if not isinstance(value, dict):
        return None
    monitor: dict[str, object] = {}
    raw_metrics = value.get("metrics")
    if isinstance(raw_metrics, dict):
        metrics: dict[str, int] = {}
        for key, item in raw_metrics.items():
            if not str(key).endswith("_ms"):
                continue
            try:
                parsed = max(0, int(item))
            except (TypeError, ValueError):
                continue
            if parsed > 0:
                metrics[str(key)] = parsed
        if metrics:
            monitor["metrics"] = metrics
    raw_events = value.get("events")
    if isinstance(raw_events, list):
        events: list[dict[str, object]] = []
        for raw_event in raw_events[-40:]:
            if not isinstance(raw_event, dict):
                continue
            event: dict[str, object] = {}
            for key, item in raw_event.items():
                if str(key).endswith("_ms"):
                    try:
                        parsed = max(0, int(item))
                    except (TypeError, ValueError):
                        continue
                    if parsed > 0:
                        event[str(key)] = parsed
                elif key in IMAGE_ATTEMPT_INTEGER_KEYS:
                    parsed = _normalize_image_attempt_int(key, item)
                    if parsed is not None:
                        event[key] = parsed
                elif key in IMAGE_ATTEMPT_BOOLEAN_KEYS:
                    parsed = _normalize_image_attempt_bool(item)
                    if parsed is not None:
                        event[key] = parsed
                elif key in {
                    "time", "event", "label", "status",
                    "failure_code", "failure_scope", "failure_capability",
                    "error_type", "public_error",
                }:
                    text = str(item or "").strip()
                    if text:
                        event[key] = text
            if event:
                events.append(event)
        if events:
            monitor["events"] = events
    return monitor or None


def _normalize_image_attempt(value: object) -> dict[str, object] | None:
    if not isinstance(value, dict):
        return None
    if not ({"slot", "attempt", "status"} <= value.keys()):
        return None
    attempt: dict[str, object] = {}
    for key in IMAGE_ATTEMPT_KEYS:
        item = value.get(key)
        if item in (None, ""):
            continue
        if key == "monitor":
            monitor = _normalize_image_attempt_monitor(item)
            if monitor:
                attempt[key] = monitor
        elif key in IMAGE_ATTEMPT_INTEGER_KEYS:
            parsed = _normalize_image_attempt_int(key, item)
            if parsed is not None:
                attempt[key] = parsed
        elif key in IMAGE_ATTEMPT_BOOLEAN_KEYS:
            parsed = _normalize_image_attempt_bool(item)
            if parsed is not None:
                attempt[key] = parsed
        else:
            text = str(item).strip()
            if text:
                attempt[key] = text
    if not ({"slot", "attempt", "status"} <= attempt.keys()):
        return None
    return attempt


def collect_image_attempts(value: object) -> list[dict[str, object]]:
    attempts: list[dict[str, object]] = []
    seen: set[str] = set()
    pending: list[object] = [value]
    visited: set[int] = set()
    while pending:
        item = pending.pop()
        if isinstance(item, BaseException):
            pending.append(getattr(item, "image_attempts", None))
            continue
        if isinstance(item, dict):
            identity = id(item)
            if identity in visited:
                continue
            visited.add(identity)
            normalized = _normalize_image_attempt(item)
            if normalized is not None:
                signature = json.dumps(normalized, ensure_ascii=False, sort_keys=True)
                if signature not in seen:
                    seen.add(signature)
                    attempts.append(normalized)
                continue
            for key, child in item.items():
                if key in {"_image_attempts", "image_attempts"} or isinstance(child, (dict, list, tuple)):
                    pending.append(child)
        elif isinstance(item, (list, tuple)):
            pending.extend(reversed(item))
    return attempts


IMAGE_TRACE_REQUEST_KEYS = {
    "n",
    "size",
    "quality",
    "response_format",
    "stream",
    "partial_images",
}


def image_request_metadata(body: dict[str, Any]) -> dict[str, object]:
    metadata: dict[str, object] = {}
    source = body
    for tool in body.get("tools") or []:
        if isinstance(tool, dict) and tool.get("type") == "image_generation":
            source = {**body, **tool}
            break
    for key in IMAGE_TRACE_REQUEST_KEYS:
        if key not in source:
            continue
        value = source.get(key)
        if value in (None, ""):
            continue
        if isinstance(value, (str, int, float, bool)):
            metadata[key] = value
    images = body.get("images")
    if isinstance(images, list) and images:
        metadata["input_image_count"] = len(images)
    return metadata


def image_result_metrics(value: object) -> dict[str, object]:
    metrics: dict[str, Any] = {
        "result_data_count": 0,
        "result_url_count": 0,
        "result_b64_count": 0,
        "result_b64_chars": 0,
    }
    images: list[dict[str, int]] = []

    def visit(item: object) -> None:
        if isinstance(item, dict):
            internal_images = item.get("_image_metadata")
            if isinstance(internal_images, list):
                images.extend(internal_images)
            else:
                images.extend(image_output_metadata(item.get("data")))
            if "data" in item and isinstance(item.get("data"), list):
                metrics["result_data_count"] = max(
                    int(metrics["result_data_count"]),
                    len(item.get("data") or []),
                )
            url = item.get("url")
            if isinstance(url, str) and url.strip():
                metrics["result_url_count"] = int(metrics["result_url_count"]) + 1
            b64_json = item.get("b64_json")
            if isinstance(b64_json, str) and b64_json.strip():
                metrics["result_b64_count"] = int(metrics["result_b64_count"]) + 1
                metrics["result_b64_chars"] = int(metrics["result_b64_chars"]) + len(b64_json)
            for key, nested in item.items():
                if key == "_image_metadata":
                    continue
                if isinstance(nested, (dict, list)):
                    visit(nested)
        elif isinstance(item, list):
            for nested in item:
                visit(nested)

    visit(value)
    if images:
        metrics["result_images"] = images
        metrics["result_data_count"] = max(metrics["result_data_count"], len(images))
    return {
        key: value
        for key, value in metrics.items()
        if value
    }


def _strip_internal_response_fields(value: object) -> object:
    if isinstance(value, dict):
        return {
            key: _strip_internal_response_fields(item)
            for key, item in value.items()
            if key not in INTERNAL_RESPONSE_KEYS
        }
    if isinstance(value, list):
        return [_strip_internal_response_fields(item) for item in value]
    return value


def _request_excerpt(text: object, limit: int = REQUEST_TEXT_EXCERPT_LIMIT) -> str:
    value = str(text or "").strip()
    if not value:
        return ""
    normalized = " ".join(value.split())
    if len(normalized) <= limit:
        return normalized
    return normalized[: limit - 1].rstrip() + "…"


def _request_full_text(text: object, limit: int = REQUEST_TEXT_FULL_LIMIT) -> tuple[str, bool]:
    value = str(text or "").strip()
    if not value:
        return "", False
    normalized = " ".join(value.split())
    if len(normalized) <= limit:
        return normalized, False
    return normalized[: limit - 1].rstrip() + "…", True


def _exception_log_fields(exc: Exception, *, image: bool = False) -> dict[str, object]:
    fields = exception_diagnostic_fields(exc, include_status_code=True)
    attempts = collect_image_attempts(exc)
    if attempts:
        fields["image_attempts"] = attempts
    failure = getattr(exc, "failure", None)
    if image or failure is not None:
        failure = _final_image_failure(exc)
        fields.update(failure.diagnostic_fields())
        fields["error_code"] = failure.code
        fields["public_error"] = _public_image_exception_message(exc, failure)
        if failure.code == "image_poll_timeout":
            fields.pop("raw_error", None)
        elif "raw_error" not in fields and not hasattr(exc, "raw_error"):
            fields["raw_error"] = diagnostic_excerpt(str(exc), 4000)
    return fields


def _final_image_failure(exc: Exception) -> ImageFailure:
    failure = getattr(exc, "failure", None)
    if isinstance(failure, ImageFailure):
        return failure
    return classify_image_exception(exc)


def _public_image_exception_message(
    exc: Exception,
    failure: ImageFailure | None = None,
) -> str:
    public_error = getattr(exc, "public_error", "")
    if isinstance(public_error, str) and public_error.strip():
        return public_error.strip()
    return public_image_error_message(failure or _final_image_failure(exc), exc)


def _image_error_payload(exc: Exception) -> dict[str, object]:
    failure = _final_image_failure(exc)
    return {
        "error": {
            "message": _public_image_exception_message(exc, failure),
            "type": failure.error_type,
            "param": getattr(exc, "param", None),
            "code": failure.code,
        }
    }


def _image_error_response(exc: Exception) -> JSONResponse:
    failure = _final_image_failure(exc)
    return openai_error_response(_image_error_payload(exc), failure.status_code)


def _protocol_error_response(exc: Exception, status_code: int, sse: str) -> JSONResponse:
    message = str(exc)
    if sse == "anthropic":
        return anthropic_error_response(message, status_code)
    return openai_error_response(message, status_code)


def _next_item(items):
    try:
        return True, next(items)
    except StopIteration:
        return False, None


class _CallStreamingResponse(StreamingResponse):
    """发送失败或连接取消也执行清理，避免跳过普通后台回调。"""

    def __init__(self, content, *, call, **kwargs):
        super().__init__(content, **kwargs)
        self._content = content
        self._call = call

    async def __call__(self, scope, receive, send) -> None:
        completion, self.background = self.background, None
        image_request = self._call._is_image_request()
        if image_request:
            from services.config import config

            # 使用现有图片超时预算，不新增配置、轮询或看门狗线程。
            send_timeout = float(config.image_poll_timeout_secs)
            send_deadline = time.monotonic() + config.image_request_timeout_secs

        async def bounded_send(message):
            if not image_request:
                await send(message)
                return
            if message["type"] == "http.response.body" and message.get("body"):
                realtime_monitor_service.stage(self._call.call_id, "response_sending")
            remaining = min(send_timeout, send_deadline - time.monotonic())
            try:
                with fail_after(max(0.001, remaining)):
                    await send(message)
            except TimeoutError as exc:
                self._call._response_error = TimeoutError("图片响应发送超时，连接未能及时接收数据")
                raise self._call._response_error from exc

        try:
            await super().__call__(scope, receive, bounded_send)
        except BaseException as exc:
            if self._call._response_error is None:
                self._call._response_error = exc
            raise
        finally:
            with CancelScope(shield=True):
                def close_content():
                    try:
                        close_iterator(self._content)
                    finally:
                        self._call._finish_stream()

                try:
                    if image_request:
                        realtime_monitor_service.stage(self._call.call_id, "response_closing")
                    # Starlette 不保证关闭同步 content，显式关闭整个生成器链。
                    await run_in_threadpool(close_content)
                finally:
                    if completion is not None and not self._call._call_completed:
                        await completion()


@dataclass
class LoggedCall:
    identity: dict[str, object]
    endpoint: str
    model: str
    summary: str
    started: float = field(default_factory=time.time)
    request_text: str = ""
    request_shape: dict[str, int] | None = None
    image_request: bool = False
    call_id: str = field(default_factory=lambda: uuid4().hex[:16])
    perf_timings: dict[str, int] = field(default_factory=dict)
    trace_metadata: dict[str, object] = field(default_factory=dict)
    on_success: Callable[[dict[str, object]], None] | None = field(default=None, repr=False)
    on_failure: Callable[[], None] | None = field(default=None, repr=False)
    on_progress: Callable[[], None] | None = field(default=None, repr=False)
    on_complete: Callable[[], bool | None] | None = field(default=None, repr=False)
    _quota_terminal: bool = field(default=False, init=False, repr=False)
    _call_completed: bool = field(default=False, init=False, repr=False)

    _stream_finalized: bool = field(default=False, init=False, repr=False)
    _response_error: BaseException | None = field(default=None, init=False, repr=False)
    image_policy_failure: dict[str, str] | None = field(default=None, init=False, repr=False)
    _image_results: dict[int, dict[str, Any]] = field(default_factory=dict, init=False, repr=False)
    _image_result_lock: Any = field(default_factory=threading.Lock, init=False, repr=False)
    _image_workers: int = field(default=0, init=False, repr=False)
    _pending_stream_finish: dict | None = field(default=None, init=False, repr=False)
    _stream_finalizing: bool = field(default=False, init=False, repr=False)
    _deferred_complete: bool = field(default=False, init=False, repr=False)

    def _image_worker_changed(self, delta: int) -> None:
        with self._image_result_lock:
            self._image_workers += delta
            pending = self._pending_stream_finish if self._image_workers == 0 else None
            if pending is not None:
                self._pending_stream_finish = None
                self._stream_finalizing = True
            complete = self._image_workers == 0 and self._deferred_complete
        # Future 回调复用原执行线程；实际任务结束前不伪造并发释放或退款。
        if pending is not None:
            self._finish_stream(**pending)
        elif complete:
            self._notify_complete()

    def _capture_image_result(self, index: int, outputs) -> None:
        images = [item for output in outputs if output.kind == "result" for item in output.data]
        if not images:
            return
        summary = {
            "images": image_output_metadata(images),
            "count": len(images),
            "urls": [url for output in outputs for url in output.image_urls],
            "account_email": next((output.account_email for output in outputs if output.account_email), ""),
            "conversation_id": next((output.conversation_id for output in outputs if output.conversation_id), ""),
            "image_attempts": collect_image_attempts([output.image_attempts for output in outputs]),
        }
        # 仅保留轻量结算信息，不保留图片字节或 base64。多图按槽覆盖，防止重复计量。
        with self._image_result_lock:
            self._image_results[index] = summary

    def _generated_image_metrics(self) -> dict[str, Any]:
        with self._image_result_lock:
            results = list(self._image_results.values())
        return {
            "result_images": [image for result in results for image in result["images"]],
            "result_data_count": sum(result["count"] for result in results),
        }

    def _finish_stream(self, *, completed=False, metrics=None, urls=None, account_emails=None,
                       conversation_ids=None, image_attempts=None, error=None, partial_failure=None) -> None:
        with self._image_result_lock:
            if self._stream_finalized:
                return
            if self._image_workers:
                realtime_monitor_service.stage(self.call_id, "image_workers_finishing")
                if self._pending_stream_finish is None:
                    self._pending_stream_finish = dict(
                        completed=completed, metrics=metrics, urls=urls, account_emails=account_emails,
                        conversation_ids=conversation_ids, image_attempts=image_attempts,
                        error=error, partial_failure=partial_failure,
                    )
                return
            self._stream_finalized = True
            self._stream_finalizing = True
        try:
            extra = dict(metrics or {})
            urls = list(urls or [])
            account_emails = list(account_emails or [])
            conversation_ids = list(conversation_ids or [])
            attempts = list(image_attempts or [])
            with self._image_result_lock:
                results = list(self._image_results.values())
                self._image_results.clear()
            if results:
                extra["result_images"] = [image for result in results for image in result["images"]]
                extra["result_data_count"] = sum(result["count"] for result in results)
                for result in results:
                    urls.extend(result["urls"])
                    account_emails.append(result["account_email"])
                    conversation_ids.append(result["conversation_id"])
                    attempts = collect_image_attempts([attempts, result["image_attempts"]])
            has_images = bool(extra.get("result_images") or extra.get("result_data_count"))
            interrupted = self._response_error or error
            if self._is_image_request() and not has_images:
                self._record_image_policy_failure(error if error is not None else partial_failure)
            status = "success"
            public_error = ""
            if interrupted is not None or not completed:
                status = "partial_success" if has_images else "failed"
                public_error = "响应传输中断" if has_images else "客户端中断了流式响应"
                if self._response_error is None and isinstance(error, Exception):
                    public_error = _public_image_exception_message(error) if self._is_image_request() else str(error)
                if isinstance(interrupted, Exception):
                    extra.update(_exception_log_fields(interrupted, image=self._is_image_request()))
                extra.update({
                    "error_code": "response_send_timeout" if isinstance(self._response_error, TimeoutError)
                    else "response_interrupted" if self._response_error is not None or error is None
                    else str(extra.get("error_code") or "upstream_error"),
                    "raw_error": extra.get("raw_error") or (
                        diagnostic_excerpt(scrub_diagnostic_value(str(interrupted) or type(interrupted).__name__), 4000)
                        if interrupted is not None else "客户端中断了流式响应"
                    ),
                })
            elif partial_failure:
                status = "partial_success"
                partial_error = partial_failure.get("error") or {}
                public_error = str(partial_error.get("message") or "部分图片生成失败")
                extra["error_code"] = str(partial_error.get("code") or "upstream_error")
                if partial_failure.get("image_failure"):
                    extra["image_failure"] = partial_failure["image_failure"]
            if attempts:
                extra["image_attempts"] = attempts
            # 图片已经生成，即使客户端没有读完，也按实际成功数量结算。
            if has_images or (completed and interrupted is None):
                self._notify_success({"metrics": dict(extra)})
            else:
                self._release_quota_reservation()
            self.log(
                "流式调用结束" if status == "success" else "调用部分成功" if status == "partial_success" else "流式调用中断",
                status=status, error=public_error, urls=urls,
                account_email=next((email for email in account_emails if email), ""),
                conversation_id=next((cid for cid in conversation_ids if cid), ""), extra=extra,
            )
        finally:
            with self._image_result_lock:
                self._stream_finalizing = False
            self._notify_complete()

    def _release_quota_reservation(self) -> None:
        with self._image_result_lock:
            if self._image_workers:
                self._deferred_complete = True
                return
        if self._quota_terminal:
            return
        metrics = self._generated_image_metrics()
        if metrics["result_data_count"]:
            self._notify_success({"metrics": metrics})
            return
        self._quota_terminal = True
        try:
            if self.on_failure is not None:
                self.on_failure()
        except Exception as exc:
            logger.error({"event": "quota_reservation_release_failed", "error": str(exc)})

    def _record_image_policy_failure(self, value: object) -> None:
        self.image_policy_failure = confirmed_image_policy_failure(value) if self._is_image_request() else None
        if self.image_policy_failure is not None:
            self.image_policy_failure["request_id"] = self.call_id

    def _image_error_payload(self, exc: Exception) -> dict[str, object]:
        if self.image_policy_failure is not None:
            from services.auth_service import auth_service

            if notice := auth_service.image_cooldown_notice(self.identity):
                return {"error": notice}
        return _image_error_payload(exc)

    def _image_error_response(self, exc: Exception) -> JSONResponse:
        payload = self._image_error_payload(exc)
        if payload.get("error", {}).get("code") == "image_policy_cooldown":
            response = openai_error_response(payload, 429)
            response.headers["Retry-After"] = str(payload["error"]["retry_after"])
            return response
        return _image_error_response(exc)

    def _notify_success(self, payload: dict[str, object]) -> None:
        with self._image_result_lock:
            if self._image_workers:
                self._deferred_complete = True
                return
        if self._quota_terminal:
            return
        self._quota_terminal = True
        if self.on_success is not None:
            try:
                self.on_success(payload)
            except Exception:
                logger.error({"event": "call_quota_settlement_failed", "call_id": self.call_id})

    def _notify_complete(self) -> None:
        with self._image_result_lock:
            if self._image_workers or self._stream_finalizing:
                self._deferred_complete = True
                return
        if self._call_completed:
            return
        if not self._quota_terminal:
            self._release_quota_reservation()
        if self.on_complete is not None:
            try:
                if self.on_complete() is False:
                    return
            except Exception:
                logger.error({"event": "call_lifecycle_cleanup_failed", "call_id": self.call_id})
                return
        self._call_completed = True

    def _renew_quota_reservation(self) -> None:
        if self.on_progress is None:
            return
        try:
            self.on_progress()
        except Exception as exc:
            logger.error({"event": "quota_reservation_renew_failed", "error": str(exc)})

    async def run(self, handler, *args, sse: str = "openai"):
        if args and isinstance(args[0], dict):
            self.attach_trace_metadata(args[0])
        image_request = self._is_image_request()
        trace_perf = self._trace_image_perf()
        if trace_perf:
            realtime_monitor_service.start(
                self.call_id,
                endpoint=self.endpoint,
                model=self.model,
                summary=self.summary,
                role=str(self.identity.get("role") or ""),
                key_name=str(self.identity.get("name") or ""),
            )
        handler_submitted = time.perf_counter()

        def _call_handler():
            handler_started = time.perf_counter()
            queue_ms = int((handler_started - handler_submitted) * 1000)
            if trace_perf:
                self.perf_timings["handler_queue_ms"] = queue_ms
                realtime_monitor_service.stage(
                    self.call_id,
                    "handler_started",
                    handler_queue_ms=queue_ms,
                    endpoint=self.endpoint,
                    model=self.model,
                )
            if trace_perf and queue_ms >= PERF_WAIT_WARN_MS:
                logger.warning({
                    "event": "api_handler_threadpool_wait_slow",
                    "call_id": self.call_id,
                    "endpoint": self.endpoint,
                    "model": self.model,
                    "queue_ms": queue_ms,
                })
            try:
                if self.on_failure is not None:
                    from services.auth_service import auth_service

                    if not auth_service._identity_is_admin(self.identity):
                        auth_service.quota_recovery.assert_active()
                return handler(*args)
            finally:
                if trace_perf:
                    self.perf_timings["handler_exec_ms"] = int((time.perf_counter() - handler_started) * 1000)

        try:
            result = await run_in_threadpool(_call_handler)
        except ImageGenerationError as exc:
            self._record_image_policy_failure(exc)
            self._release_quota_reservation()
            self.log("调用失败", status="failed", error=_public_image_exception_message(exc), account_email=getattr(exc, "account_email", ""),
                     conversation_id=getattr(exc, "conversation_id", ""),
                     extra=_exception_log_fields(exc, image=image_request))
            self._notify_complete()
            return self._image_error_response(exc)
        except HTTPException as exc:
            self._release_quota_reservation()
            self.log("调用失败", status="failed", error=str(exc.detail))
            self._notify_complete()
            raise
        except Exception as exc:
            self._record_image_policy_failure(exc)
            self._release_quota_reservation()
            self.log("调用失败", status="failed", error=(
                _public_image_exception_message(exc) if image_request else str(exc)
            ), account_email=getattr(exc, "account_email", ""),
                     extra=_exception_log_fields(exc, image=image_request))
            self._notify_complete()
            if image_request:
                return self._image_error_response(exc)
            return _protocol_error_response(exc, 502, sse)

        if isinstance(result, dict):
            projected_status = str(result.get("_call_status") or "success").strip().lower()
            if projected_status not in {"success", "failed", "text_review", "partial_success"}:
                projected_status = "success"
            projected_error = str(result.get("_call_error") or "").strip()
            if image_request and projected_status not in {"success", "partial_success"}:
                self._record_image_policy_failure(result)
            projected_extra: dict[str, object] = {}
            if projected_status != "success" and result.get("error_code"):
                projected_extra["error_code"] = result["error_code"]
            if isinstance(result.get("_image_failure"), dict):
                projected_extra["image_failure"] = result["_image_failure"]
            self.log(
                "调用失败" if projected_status == "failed" else "调用部分成功" if projected_status == "partial_success" else "调用完成",
                result,
                status=projected_status,
                error=projected_error,
                account_email=str(result.get("_account_email") or ""),
                conversation_id=str(result.get("_conversation_id") or ""),
                extra=projected_extra or None,
            )
            if projected_status in {"success", "partial_success"}:
                self._notify_success({"result": result})
            elif projected_status not in {"success", "partial_success"}:
                self._release_quota_reservation()
            try:
                if self.image_policy_failure is not None and projected_status not in {"success", "partial_success"}:
                    from services.auth_service import auth_service

                    if notice := auth_service.image_cooldown_notice(self.identity):
                        response = openai_error_response({"error": notice}, 429)
                        response.headers["Retry-After"] = str(notice["retry_after"])
                        return response
                return _strip_internal_response_fields(result)
            finally:
                self._notify_complete()

        if self.endpoint.startswith("/v1/images"):
            sender = lambda items: image_sse_stream(items, error_builder=self._image_error_payload)
        else:
            if sse == "anthropic":
                sender = anthropic_sse_stream
            elif image_request:
                sender = lambda items: sse_json_stream(items, error_builder=self._image_error_payload)
            else:
                sender = sse_json_stream
        first_item_submitted = time.perf_counter()

        def _next_item_with_timing():
            first_item_started = time.perf_counter()
            queue_ms = int((first_item_started - first_item_submitted) * 1000)
            if trace_perf:
                self.perf_timings["stream_first_queue_ms"] = queue_ms
                realtime_monitor_service.stage(
                    self.call_id,
                    "stream_first_item",
                    stream_first_queue_ms=queue_ms,
                    endpoint=self.endpoint,
                    model=self.model,
                )
            if trace_perf and queue_ms >= PERF_WAIT_WARN_MS:
                logger.warning({
                    "event": "api_stream_first_item_threadpool_wait_slow",
                    "call_id": self.call_id,
                    "endpoint": self.endpoint,
                    "model": self.model,
                    "queue_ms": queue_ms,
                })
            try:
                return _next_item(result)
            finally:
                if trace_perf:
                    self.perf_timings["stream_first_exec_ms"] = int((time.perf_counter() - first_item_started) * 1000)

        try:
            has_first, first = await run_in_threadpool(_next_item_with_timing)
        except ImageGenerationError as exc:
            self._record_image_policy_failure(exc)
            self._release_quota_reservation()
            self.log("调用失败", status="failed", error=_public_image_exception_message(exc), account_email=getattr(exc, "account_email", ""),
                     conversation_id=getattr(exc, "conversation_id", ""),
                     extra=_exception_log_fields(exc, image=image_request))
            self._notify_complete()
            return self._image_error_response(exc)
        except HTTPException as exc:
            self._release_quota_reservation()
            self.log("调用失败", status="failed", error=str(exc.detail))
            self._notify_complete()
            raise
        except Exception as exc:
            self._record_image_policy_failure(exc)
            self._release_quota_reservation()
            self.log("调用失败", status="failed", error=(
                _public_image_exception_message(exc) if image_request else str(exc)
            ), account_email=getattr(exc, "account_email", ""),
                     extra=_exception_log_fields(exc, image=image_request))
            self._notify_complete()
            if image_request:
                return self._image_error_response(exc)
            return _protocol_error_response(exc, 502, sse)
        if not has_first:
            self._release_quota_reservation()
            self.log("流式调用结束")
            self._stream_finalized = True
            return _CallStreamingResponse(
                sender(()), call=self, media_type="text/event-stream",
                background=BackgroundTask(self._notify_complete),
            )
        return _CallStreamingResponse(
            sender(self.stream(prepend_stream_item(first, result))), call=self, media_type="text/event-stream",
            background=BackgroundTask(self._notify_complete),
        )

    def _is_image_request(self) -> bool:
        if self.image_request or self.endpoint.startswith("/v1/images"):
            return True
        model = str(self.model or "").strip().lower()
        if self.endpoint in {"/v1/chat/completions", "/v1/responses"}:
            return "image" in model
        return False

    def _trace_image_perf(self) -> bool:
        return self._is_image_request()

    def attach_trace_metadata(self, body: dict[str, Any]) -> None:
        if not isinstance(body, dict):
            return
        if not self._trace_image_perf():
            return
        body["_call_id"] = self.call_id
        body["_trace_image_perf"] = True
        if "_image_deadline_monotonic" not in body:
            from services.config import config

            body["_image_deadline_monotonic"] = time.monotonic() + config.image_request_timeout_secs
        body["_image_slot_result_callback"] = self._capture_image_result
        body["_image_execution_callback"] = self._image_worker_changed
        self.trace_metadata.update(image_request_metadata(body))

    def stream(self, items):
        urls: list[str] = []
        account_emails: list[str] = []
        conversation_ids: list[str] = []
        image_attempts: list[dict[str, object]] = []
        result_metrics: dict[str, Any] = {}
        completed = False
        failure = None
        partial_failure = None
        image_request = self._is_image_request()
        try:
            for item in items:
                self._renew_quota_reservation()
                if image_request:
                    for key, value in image_result_metrics(item).items():
                        if key == "result_images":
                            result_metrics.setdefault(key, []).extend(value)
                        else:
                            result_metrics[key] = result_metrics.get(key, 0) + value
                urls.extend(_collect_urls(item))
                account_emails.extend(_collect_account_emails(item))
                conversation_ids.extend(_collect_conversation_ids(item))
                image_attempts = collect_image_attempts([image_attempts, item])
                if isinstance(item, dict) and str(item.get("type") or "").endswith(".partial_success"):
                    partial_failure = {
                        "error": item.get("error") if isinstance(item.get("error"), dict) else {},
                        "image_failure": item.get("_image_failure")
                        if isinstance(item.get("_image_failure"), dict) else {},
                    }
                yield _strip_internal_response_fields(item)
            completed = True
        except Exception as exc:
            failure = exc
            image_attempts = collect_image_attempts([image_attempts, exc])
            account_emails.append(getattr(exc, "account_email", ""))
            conversation_ids.append(getattr(exc, "conversation_id", ""))
            if image_request and not hasattr(exc, "to_openai_error"):
                from services.image_failure import ImageGenerationError, classify_image_exception

                raw_error = str(exc) or "image generation failed"
                raise ImageGenerationError(
                    raw_error,
                    failure=classify_image_exception(exc),
                    raw_error=raw_error,
                ) from exc
            raise
        except BaseException as exc:
            failure = exc
            raise
        finally:
            try:
                close_iterator(items)
            except Exception as exc:
                failure = failure or exc
                logger.warning({"event": "call_stream_cleanup_failed", "call_id": self.call_id,
                                "error_type": type(exc).__name__})
            finally:
                self._finish_stream(
                    completed=completed, metrics=result_metrics, urls=urls,
                    account_emails=account_emails, conversation_ids=conversation_ids,
                    image_attempts=image_attempts, error=failure, partial_failure=partial_failure,
                )

    def log(self, suffix: str, result: object = None, status: str = "success", error: str = "",
            urls: list[str] | None = None, account_email: str = "", conversation_id: str = "",
            extra: dict[str, object] | None = None) -> None:
        failure_code = (extra or {}).get("error_code") or (extra or {}).get("failure_code")
        if is_text_review_failure_code(failure_code):
            status = "text_review"
            suffix = "文本"
        detail = {
            "key_id": self.identity.get("id"),
            "key_name": self.identity.get("name"),
            "role": self.identity.get("role"),
            "endpoint": self.endpoint,
            "model": self.model,
            "call_id": self.call_id,
            "started_at": beijing_from_timestamp(self.started),
            "ended_at": beijing_now_str(),
            "duration_ms": int((time.time() - self.started) * 1000),
            "status": status,
            "image_request": self._is_image_request(),
        }
        if self.perf_timings:
            detail["perf"] = dict(self.perf_timings)
        request_excerpt = _request_excerpt(self.request_text)
        if request_excerpt:
            detail["request_text"] = request_excerpt
            request_full, request_full_truncated = _request_full_text(self.request_text)
            if request_full and request_full != request_excerpt:
                detail["request_text_full"] = request_full
                detail["request_text_truncated"] = request_full_truncated
        if self.request_shape:
            detail["request_shape"] = self.request_shape
        if self.trace_metadata:
            detail["request_meta"] = dict(self.trace_metadata)
        if error:
            detail["error"] = error
        if extra:
            for key, value in extra.items():
                if value in (None, ""):
                    continue
                detail[key] = value
        attempts = collect_image_attempts([result, extra])
        if attempts:
            detail["image_attempts"] = attempts
        email = str(account_email or "").strip()
        if not email:
            emails = _collect_account_emails(result)
            email = emails[0] if emails else ""
        if email:
            detail["account_email"] = email
        conv_id = str(conversation_id or "").strip()
        if not conv_id:
            conv_ids = _collect_conversation_ids(result)
            conv_id = conv_ids[0] if conv_ids else ""
        if conv_id:
            detail["conversation_id"] = conv_id
        collected_urls = [*(urls or []), *_collect_urls(result)]
        if collected_urls and not self.endpoint.startswith("/v1/search"):
            detail["urls"] = list(dict.fromkeys(collected_urls))
        if self._trace_image_perf():
            image_metrics = image_result_metrics(result)
            if image_metrics:
                detail.update(image_metrics)
        if self.image_policy_failure is not None:
            from services.auth_service import auth_service

            if notice := auth_service.image_cooldown_notice(self.identity):
                detail["public_error"] = notice["message"]
                detail["error"] = notice["message"]
        if self._trace_image_perf():
            realtime_monitor_service.finish(detail)
        log_service.add(LOG_TYPE_CALL, f"{self.summary}{suffix}", detail)
