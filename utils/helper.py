import base64
import binascii
import hashlib
import json
import math
import mimetypes
import queue
import re
import threading
import time
import uuid
from concurrent.futures import TimeoutError as FutureTimeoutError
from datetime import timezone
from email.utils import parsedate_to_datetime
from pathlib import Path
from typing import Any, Callable, Iterator
from urllib.parse import urlparse

from curl_cffi import requests
from curl_cffi.requests.exceptions import RequestException
from curl_cffi.requests.models import STREAM_END
from fastapi import HTTPException
from services.proxy_service import proxy_settings
from utils.log import logger
from utils.svg import svg_dimensions

WEB_IMAGE_MODELS = (
    "gpt-image-2",
    "gpt-image-2.5",
    "gpt-image-2.5-flare",
    "gpt-image-2.5-sunburst",
    # gpt-image-2.6 系列默认开放 GIF/SVG，实际能力由设置决定。
    "gpt-image-2.6",
    "gpt-image-2.6-flare",
    "gpt-image-2.6-sunburst",
)
BASE_IMAGE_MODELS = {*WEB_IMAGE_MODELS, "codex-gpt-image-2"}
IMAGE_MODEL_PLAN_TYPES = ("plus", "team", "pro")
CODEX_IMAGE_MODEL = "codex-gpt-image-2"
PREFIXED_CODEX_IMAGE_MODELS = {
    f"{plan_type}-{CODEX_IMAGE_MODEL}"
    for plan_type in IMAGE_MODEL_PLAN_TYPES
}
IMAGE_MODELS = BASE_IMAGE_MODELS | PREFIXED_CODEX_IMAGE_MODELS
PUBLIC_IMAGE_MODELS = BASE_IMAGE_MODELS | PREFIXED_CODEX_IMAGE_MODELS
OUTPUT_DIR = Path(__file__).resolve().parent / "output"

SUPPORTED_JSON_IMAGE_MIME_TYPES = {"image/png", "image/jpeg", "image/jpg", "image/webp", "image/gif"}
MAX_JSON_IMAGE_BYTES = 10 * 1024 * 1024
MAX_JSON_EDIT_IMAGES = 10
DATA_URL_IMAGE_RE = re.compile(r"^data:(?P<mime>[-+./\w]+);base64,(?P<data>.*)$", re.DOTALL)
REMOTE_IMAGE_TIMEOUT_SECONDS = 20

# 图片输出格式（response_format/输出文件格式）相关常量。
# GIF/SVG 共用模型开关；SVG 由文字模型生成。
DEFAULT_IMAGE_OUTPUT_FORMAT = "png"
IMAGE_OUTPUT_FORMATS = ("png", "jpeg", "webp", "gif", "svg")
DEFAULT_GIF_MODELS = (
    "gpt-image-2.6",
    "gpt-image-2.6-flare",
    "gpt-image-2.6-sunburst",
)

_IMAGE_FORMAT_TO_MIME = {
    "png": "image/png",
    "jpg": "image/jpeg",
    "jpeg": "image/jpeg",
    "webp": "image/webp",
    "gif": "image/gif",
    "svg": "image/svg+xml",
}
_IMAGE_MIME_TO_FORMAT = {
    "image/png": "png",
    "image/jpeg": "jpeg",
    "image/jpg": "jpeg",
    "image/webp": "webp",
    "image/gif": "gif",
    "image/svg+xml": "svg",
}


def normalize_image_output_format(value: object, default: str = "") -> str:
    """归一化输出格式：jpg/jpeg 统一为 jpeg，未知值回退到 default（默认空串）。"""
    text = str(value or "").strip().lower()
    if not text:
        return default
    if text in {"jpg", "jpeg"}:
        return "jpeg"
    if text in {"png", "webp", "gif", "svg"}:
        return text
    return default


def image_mime_type_for_format(value: object, default: str = "image/png") -> str:
    fmt = normalize_image_output_format(value)
    return _IMAGE_FORMAT_TO_MIME.get(fmt, default)


def image_format_from_mime(mime_type: object) -> str | None:
    text = str(mime_type or "").split(";", 1)[0].strip().lower()
    return _IMAGE_MIME_TO_FORMAT.get(text)


def image_mime_from_bytes(image_data: bytes, fallback: str = "image/png") -> str:
    """按文件头魔数识别图片真实 MIME。

    GIF 动图必须是 image/gif，SVG 必须是 image/svg+xml；它们不能被当作 PNG
    处理，否则下载、存储和图库会得到错误的 Content-Type 与扩展名。
    识别失败时回退 fallback。
    """
    if not image_data:
        return fallback
    if image_data[:6] in (b"GIF87a", b"GIF89a"):
        return "image/gif"
    if image_data[:8] == b"\x89PNG\r\n\x1a\n":
        return "image/png"
    if image_data[:3] == b"\xff\xd8\xff":
        return "image/jpeg"
    if image_data[:4] == b"RIFF" and image_data[8:12] == b"WEBP":
        return "image/webp"
    head = image_data[:512].lstrip(b"\xef\xbb\xbf \t\r\n").lower()
    if (head.startswith(b"<svg") or head.startswith(b"<?xml")) and svg_dimensions(image_data) is not None:
        return "image/svg+xml"
    return fallback


def image_extension_for_mime(mime_type: object) -> str:
    fmt = image_format_from_mime(mime_type) or "png"
    return "jpg" if fmt == "jpeg" else fmt


def normalize_gif_models(value: object) -> list[str]:
    """校验并去重 GIF/SVG 模型名单；空数组表示全部关闭。"""
    if not isinstance(value, list):
        raise ValueError("GIF/SVG 模型配置必须为数组")
    models: list[str] = []
    for item in value:
        if not isinstance(item, str) or item.strip().lower() not in PUBLIC_IMAGE_MODELS:
            raise ValueError("GIF/SVG 模型配置包含不支持的图片模型")
        model = item.strip().lower()
        if model not in models:
            models.append(model)
    return models


def is_gif_image_model(model: object) -> bool:
    from services.config import config

    return str(model or "").strip().lower() in config.gif_models


def supports_image_output_format(model: object, output_format: object) -> bool:
    """GIF/SVG 仅对设置中启用的模型开放。"""
    fmt = normalize_image_output_format(output_format)
    if not fmt:
        return True
    if fmt in {"gif", "svg"}:
        return is_gif_image_model(model)
    return True


def image_output_format_capabilities(model: object) -> tuple[dict[str, Any], ...]:
    """统一投影模型的输出格式及编辑、流式请求能力。"""
    # 每次投影只读取一次开关，保证 GIF 与 SVG 在同一配置快照中。
    gif_enabled = is_gif_image_model(model)
    labels = {
        "png": "PNG",
        "jpeg": "JPEG",
        "webp": "WebP",
        "gif": "GIF 动图",
        "svg": "SVG 矢量图",
    }
    return tuple(
        {
            "value": fmt,
            "label": labels[fmt],
            "supports_edit": fmt != "svg",
            "supports_stream": fmt not in {"gif", "svg"},
        }
        for fmt in IMAGE_OUTPUT_FORMATS
        if fmt not in {"gif", "svg"} or gif_enabled
    )


def resolve_image_output_format(model: object, output_format: object) -> str:
    """解析并校验请求里的图片输出格式。

    - 缺省（空值）→ DEFAULT_IMAGE_OUTPUT_FORMAT（png）
    - 未知格式 → 400
    - GIF/SVG 仅对设置中启用的模型开放，其它模型 → 400
    """
    raw = str(output_format or "").strip().lower()
    if not raw:
        return DEFAULT_IMAGE_OUTPUT_FORMAT
    fmt = normalize_image_output_format(raw)
    if not fmt:
        raise HTTPException(
            status_code=400,
            detail={"error": f"unsupported output_format: {raw}"},
        )
    if not supports_image_output_format(model, fmt):
        raise HTTPException(
            status_code=400,
            detail={"error": f"model {model} does not support output_format: {fmt}"},
        )
    return fmt


def _image_extension(mime_type: str) -> str:
    image_type = mime_type.split("/", 1)[1].split(";", 1)[0].lower() if "/" in mime_type else "png"
    return "jpg" if image_type == "jpeg" else image_type or "png"


def _decode_json_image_string(value: str, index: int, filename: str | None = None, mime_type: str | None = None) -> tuple[bytes, str, str]:
    text = value.strip()
    if not text:
        raise HTTPException(status_code=400, detail={"error": "image file is empty"})
    match = DATA_URL_IMAGE_RE.match(text)
    if match:
        resolved_mime = (match.group("mime") or "image/png").lower()
        encoded = match.group("data")
    else:
        if text.startswith(("http://", "https://")):
            raise HTTPException(status_code=400, detail={"error": "remote image URLs are not supported"})
        resolved_mime = (mime_type or "image/png").lower()
        encoded = text
    if resolved_mime == "image/jpg":
        resolved_mime = "image/jpeg"
    if resolved_mime not in SUPPORTED_JSON_IMAGE_MIME_TYPES:
        raise HTTPException(status_code=400, detail={"error": "unsupported image mime type"})
    try:
        image_data = base64.b64decode(encoded, validate=True)
    except Exception as exc:
        raise HTTPException(status_code=400, detail={"error": "invalid base64 image data"}) from exc
    if not image_data:
        raise HTTPException(status_code=400, detail={"error": "image file is empty"})
    if len(image_data) > MAX_JSON_IMAGE_BYTES:
        raise HTTPException(status_code=400, detail={"error": "image file is too large"})
    return image_data, filename or f"image_{index}.{_image_extension(resolved_mime)}", resolved_mime


def _extract_json_image_value(item: object) -> tuple[str, str | None, str | None]:
    if isinstance(item, str):
        return item, None, None
    if not isinstance(item, dict):
        raise HTTPException(status_code=400, detail={"error": "image entry must be a base64 string or object"})
    filename = str(item.get("filename") or item.get("file_name") or "").strip() or None
    mime_type = str(item.get("mime_type") or item.get("mimeType") or "").strip() or None
    value = item.get("b64_json") or item.get("base64")
    if not value:
        image_url = item.get("image_url") or item.get("url")
        if isinstance(image_url, dict):
            filename = filename or str(image_url.get("filename") or image_url.get("file_name") or "").strip() or None
            mime_type = mime_type or str(image_url.get("mime_type") or image_url.get("mimeType") or "").strip() or None
            value = image_url.get("url") or image_url.get("image_url")
        else:
            value = image_url
    if not isinstance(value, str) or not value.strip():
        raise HTTPException(status_code=400, detail={"error": "image entry must include image data"})
    return value, filename, mime_type


def normalize_json_edit_images(image: object = None, images: object = None) -> list[tuple[bytes, str, str]]:
    raw_images = images if images is not None else image
    if raw_images is None:
        raise HTTPException(status_code=400, detail={"error": "image file is required"})
    entries = raw_images if isinstance(raw_images, list) else [raw_images]
    if not entries:
        raise HTTPException(status_code=400, detail={"error": "image file is required"})
    if len(entries) > MAX_JSON_EDIT_IMAGES:
        raise HTTPException(status_code=400, detail={"error": f"images supports up to {MAX_JSON_EDIT_IMAGES} items"})
    normalized = []
    for index, item in enumerate(entries, start=1):
        value, filename, mime_type = _extract_json_image_value(item)
        normalized.append(_decode_json_image_string(value, index, filename, mime_type))
    return normalized


def new_uuid() -> str:
    return str(uuid.uuid4())


def split_image_model(model: object) -> tuple[str | None, str | None]:
    normalized = str(model or "").strip().lower()
    if not normalized:
        return None, None
    if normalized in BASE_IMAGE_MODELS:
        return None, normalized
    for plan_type in IMAGE_MODEL_PLAN_TYPES:
        prefix = f"{plan_type}-"
        if normalized.startswith(prefix):
            base_model = normalized[len(prefix):]
            if base_model == CODEX_IMAGE_MODEL:
                return plan_type, base_model
    return None, None


def is_supported_image_model(model: object) -> bool:
    _, base_model = split_image_model(model)
    return base_model is not None


def is_codex_image_model(model: object) -> bool:
    _, base_model = split_image_model(model)
    return base_model == CODEX_IMAGE_MODEL


def is_image_chat_request(body: dict[str, object]) -> bool:
    model = str(body.get("model") or "").strip()
    modalities = body.get("modalities")
    if is_supported_image_model(model):
        return True
    return isinstance(modalities, list) and "image" in {str(item or "").strip().lower() for item in modalities}


_UPSTREAM_BODY_LOG_LIMIT = 500


def parse_retry_after(value: Any, *, now: float | None = None) -> int | None:
    """解析 Retry-After 的秒数或 HTTP 日期；无效值保持未知。"""
    raw = str(value if value is not None else "").strip()
    if not raw:
        return None
    if raw.isascii() and raw.isdigit():
        try:
            return int(raw)
        except ValueError:
            return None
    try:
        parsed = parsedate_to_datetime(raw)
        if parsed.tzinfo is None:
            parsed = parsed.replace(tzinfo=timezone.utc)
        return max(0, math.ceil(parsed.timestamp() - (time.time() if now is None else now)))
    except (TypeError, ValueError, OverflowError, OSError):
        return None


class UpstreamHTTPError(RuntimeError):
    """Raised when an upstream HTTP call returns a non-2xx status.

    Carries structured fields (status_code, body, retry_after) so callers can
    branch on status code instead of string-matching on str(exc). The full
    body is preserved on the instance; the formatted message truncates it
    to keep log lines reasonable.
    """

    def __init__(
        self,
        context: str,
        status_code: int,
        body: Any,
        retry_after: int | None = None,
        credential_scope: str = "account",
    ) -> None:
        self.context = context
        self.status_code = status_code
        self.body = body
        self.retry_after = retry_after
        self.observed_at = time.time()
        self.credential_scope = (
            credential_scope
            if credential_scope in {"account", "signed_asset", "public"}
            else "account"
        )
        if isinstance(body, (dict, list)):
            try:
                body_str = json.dumps(body, ensure_ascii=False)
            except (TypeError, ValueError):
                body_str = repr(body)
        else:
            body_str = str(body)
        if len(body_str) > _UPSTREAM_BODY_LOG_LIMIT:
            body_str = body_str[:_UPSTREAM_BODY_LOG_LIMIT] + "…[truncated]"
        super().__init__(f"{context} failed: status={status_code}, body={body_str}")


def ensure_ok(
    response: requests.Response,
    context: str,
    *,
    credential_scope: str = "account",
) -> None:
    if 200 <= response.status_code < 300:
        return
    body: Any = response.text
    try:
        body = response.json()
    except Exception:
        pass
    retry_after_header = response.headers.get("Retry-After") if hasattr(response, "headers") else None
    retry_after = parse_retry_after(retry_after_header)
    raise UpstreamHTTPError(
        context,
        response.status_code,
        body,
        retry_after=retry_after,
        credential_scope=credential_scope,
    )


def _stream_error_payload(
    exc: Exception,
    error_builder: Callable[[Exception], dict[str, Any]] | None,
) -> dict[str, Any]:
    # 显式投影优先，图片响应才能附带刚触发的 Key 冷却提示。
    if error_builder is not None:
        return error_builder(exc)
    if hasattr(exc, "to_openai_error"):
        return exc.to_openai_error()
    return {"error": {"message": str(exc), "type": exc.__class__.__name__}}


def sse_json_stream(
    items,
    error_builder: Callable[[Exception], dict[str, Any]] | None = None,
) -> Iterator[str]:
    try:
        yield ": stream-open\n\n"
        for item in items:
            yield f"data: {json.dumps(item, ensure_ascii=False)}\n\n"
    except Exception as exc:
        logger.warning({
            "event": "sse_stream_error",
            "error_type": exc.__class__.__name__,
            "error": str(exc),
        })
        error = _stream_error_payload(exc, error_builder)
        yield f"data: {json.dumps(error, ensure_ascii=False)}\n\n"
    finally:
        close_iterator(items)
    yield "data: [DONE]\n\n"


def image_sse_stream(
    items,
    error_builder: Callable[[Exception], dict[str, Any]] | None = None,
) -> Iterator[str]:
    try:
        for item in items:
            event = str(item.get("type") or "message") if isinstance(item, dict) else "message"
            yield f"event: {event}\n"
            yield f"data: {json.dumps(item, ensure_ascii=False)}\n\n"
    except Exception as exc:
        logger.warning({
            "event": "image_sse_stream_error",
            "error_type": exc.__class__.__name__,
            "error": str(exc),
        })
        error = _stream_error_payload(exc, error_builder)
        yield "event: error\n"
        yield f"data: {json.dumps(error, ensure_ascii=False)}\n\n"
    finally:
        close_iterator(items)


def anthropic_sse_stream(items) -> Iterator[str]:
    try:
        for item in items:
            event = str(item.get("type") or "message_delta") if isinstance(item, dict) else "message_delta"
            yield f"event: {event}\n"
            yield f"data: {json.dumps(item, ensure_ascii=False)}\n\n"
    except Exception as exc:
        logger.warning({
            "event": "anthropic_sse_stream_error",
            "error_type": exc.__class__.__name__,
            "error": str(exc),
        })
        error = {"type": "error", "error": {"type": exc.__class__.__name__, "message": str(exc)}}
        yield "event: error\n"
        yield f"data: {json.dumps(error, ensure_ascii=False)}\n\n"
    finally:
        close_iterator(items)


def close_iterator(items) -> None:
    """显式传递关闭，避免外层响应结束后内层生成器继续持有资源。"""
    close = getattr(items, "close", None)
    if close is not None:
        close()


def prepend_stream_item(first, items):
    """首项预读后仍保留内层迭代器的关闭语义。"""
    try:
        yield first
        yield from items
    finally:
        close_iterator(items)


def close_sse_response(response, timeout_secs: float = 5.0) -> None:
    """限时等待上游流退出；仍在执行的 curl 由原工作线程结束后回收。"""
    if getattr(response, "_stream_closed", False):
        return
    quit_now = getattr(response, "quit_now", None)
    if quit_now is not None:
        quit_now.set()
    task = getattr(response, "stream_task", None)
    if task is None:
        response.close()
        return

    curl = getattr(response, "curl", None)

    def finish_close(_task=None) -> None:
        if curl is not None:
            try:
                curl.close()
            except Exception as exc:
                logger.warning({"event": "upstream_stream_cleanup_failed",
                                "error_type": type(exc).__name__})

    try:
        task.result(timeout=max(0.0, timeout_secs))
    except FutureTimeoutError:
        if not task.done():
            response._stream_closed = True
            task.add_done_callback(finish_close)
            logger.warning({"event": "upstream_stream_cleanup_deferred",
                            "wait_secs": timeout_secs})
            return
    except Exception as exc:
        logger.warning({"event": "upstream_stream_cleanup_failed",
                        "error_type": type(exc).__name__})
    response._stream_closed = True
    finish_close()


def _format_timeout_secs(value: float) -> str:
    if value >= 10:
        return f"{value:.0f}s"
    if value >= 1:
        return f"{value:.1f}s"
    return f"{value:.3f}s"


def iter_sse_payloads(
    response: requests.Response,
    max_duration_secs: float | None = None,
) -> Iterator[str]:
    started_at = time.monotonic()
    timeout_secs = float(max_duration_secs or 0)
    pending: bytes | None = None
    aborted = False

    def _timeout_error() -> TimeoutError:
        return TimeoutError(f"SSE stream exceeded {_format_timeout_secs(timeout_secs)}")

    def _remaining_secs() -> float | None:
        if timeout_secs <= 0:
            return None
        return timeout_secs - (time.monotonic() - started_at)

    def _raise_if_timeout() -> None:
        remaining = _remaining_secs()
        if remaining is not None and remaining <= 0:
            _abort_stream_nonblocking()
            raise _timeout_error()

    def _abort_stream_nonblocking() -> None:
        """只发出停止信号，避免等待线程或跨线程关闭仍在执行的 curl 句柄。"""
        nonlocal aborted
        aborted = True
        close_sse_response(response, timeout_secs=0.0)

    def _iter_chunks() -> Iterator[bytes]:
        stream_queue = getattr(response, "queue", None)
        if stream_queue is None:
            yield from _iter_response_content_with_deadline()
            return
        while True:
            _raise_if_timeout()
            remaining = _remaining_secs()
            wait_secs = 1.0 if remaining is None else max(0.001, min(1.0, remaining))
            try:
                chunk = stream_queue.get(timeout=wait_secs)
            except queue.Empty:
                _raise_if_timeout()
                continue
            if isinstance(chunk, RequestException):
                try:
                    close_sse_response(response)
                except Exception:
                    pass
                raise chunk
            if chunk is STREAM_END:
                break
            yield chunk

    def _iter_response_content_with_deadline() -> Iterator[bytes]:
        """Iterate response.iter_content() without letting a blocking read bypass our deadline.

        Most curl_cffi streaming responses expose ``response.queue`` and are handled above.
        Some proxy/transport combinations do not, and a direct ``iter_content()`` call can
        block past ``max_duration_secs``. Move the blocking read to a daemon producer so the
        consumer can keep checking cancellation/timeout and close the underlying stream.
        """
        item_queue: queue.Queue[object] = queue.Queue()
        done = object()

        def _produce() -> None:
            try:
                for item in response.iter_content():
                    item_queue.put(item)
            except Exception as exc:
                item_queue.put(exc)
            finally:
                item_queue.put(done)

        threading.Thread(target=_produce, name="sse-response-reader", daemon=True).start()
        while True:
            _raise_if_timeout()
            remaining = _remaining_secs()
            wait_secs = 1.0 if remaining is None else max(0.001, min(1.0, remaining))
            try:
                item = item_queue.get(timeout=wait_secs)
            except queue.Empty:
                _raise_if_timeout()
                continue
            if item is done:
                break
            if isinstance(item, Exception):
                raise item
            yield item

    try:
        for chunk in _iter_chunks():
            if pending is not None:
                chunk = pending + chunk
            lines = chunk.splitlines()
            pending = lines.pop() if lines and chunk and lines[-1] and lines[-1][-1] == chunk[-1] else None
            for raw_line in lines:
                _raise_if_timeout()
                if not raw_line:
                    continue
                line = raw_line.decode("utf-8", errors="ignore") if isinstance(raw_line, bytes) else str(raw_line)
                if not line.startswith("data:"):
                    continue
                payload = line[5:].strip()
                if payload:
                    yield payload
        if pending:
            line = pending.decode("utf-8", errors="ignore") if isinstance(pending, bytes) else str(pending)
            if line.startswith("data:"):
                payload = line[5:].strip()
                if payload:
                    yield payload
    except Exception as exc:
        if timeout_secs > 0 and _remaining_secs() is not None and _remaining_secs() <= 0 and not isinstance(exc, TimeoutError):
            _abort_stream_nonblocking()
            raise _timeout_error() from exc
        raise
    finally:
        if not aborted:
            try:
                remaining = _remaining_secs()
                close_sse_response(response, min(5.0, max(0.0, remaining)) if remaining is not None else 5.0)
            except Exception:
                pass


def save_images_from_text(text: str, prefix: str) -> list[Path]:
    OUTPUT_DIR.mkdir(parents=True, exist_ok=True)
    matches = re.findall(r"data:image/[^;]+;base64,[A-Za-z0-9+/=]+", text or "")
    saved_paths: list[Path] = []
    timestamp = int(time.time() * 1000)
    for index, data_url in enumerate(matches, start=1):
        header, encoded = data_url.split(",", 1)
        image_type = header.split(";")[0].removeprefix("data:image/").strip() or "png"
        extension = "jpg" if image_type == "jpeg" else image_type
        output_path = OUTPUT_DIR / f"{prefix}_{timestamp}_{index}.{extension}"
        output_path.write_bytes(base64.b64decode(encoded))
        saved_paths.append(output_path)
    return saved_paths


def anonymize_token(token: object) -> str:
    value = str(token or "").strip()
    if not value:
        return "token:empty"
    digest = hashlib.sha256(value.encode("utf-8")).hexdigest()[:10]
    return f"token:{digest}"


def extract_response_prompt(input_value: object) -> str:
    if isinstance(input_value, str):
        return input_value.strip()
    if isinstance(input_value, dict):
        role = str(input_value.get("role") or "").strip().lower()
        if role and role != "user":
            return ""
        return extract_prompt_from_message_content(input_value.get("content"))
    if not isinstance(input_value, list):
        return ""
    prompt_parts: list[str] = []
    for item in input_value:
        if isinstance(item, dict) and str(item.get("type") or "").strip() == "input_text":
            text = str(item.get("text") or "").strip()
            if text:
                prompt_parts.append(text)
            continue
        if not isinstance(item, dict):
            continue
        role = str(item.get("role") or "").strip().lower()
        if role and role != "user":
            continue
        prompt = extract_prompt_from_message_content(item.get("content"))
        if prompt:
            prompt_parts.append(prompt)
    return "\n".join(prompt_parts).strip()


def has_response_image_generation_tool(body: dict[str, object]) -> bool:
    tools = body.get("tools")
    if isinstance(tools, list):
        for tool in tools:
            if isinstance(tool, dict) and str(tool.get("type") or "").strip() == "image_generation":
                return True
    tool_choice = body.get("tool_choice")
    return isinstance(tool_choice, dict) and str(tool_choice.get("type") or "").strip() == "image_generation"


def extract_prompt_from_message_content(content: object) -> str:
    if isinstance(content, str):
        return content.strip()
    if not isinstance(content, list):
        return ""
    parts: list[str] = []
    for item in content:
        if not isinstance(item, dict):
            continue
        item_type = str(item.get("type") or "").strip()
        if item_type == "text":
            text = str(item.get("text") or "").strip()
            if text:
                parts.append(text)
        elif item_type == "input_text":
            text = str(item.get("text") or item.get("input_text") or "").strip()
            if text:
                parts.append(text)
    return "\n".join(parts).strip()


def _message_image_url(value: object) -> str:
    if isinstance(value, dict):
        return str(value.get("url") or value.get("image_url") or "").strip()
    return str(value or "").strip()


def _decode_message_image_url(value: object) -> tuple[bytes, str] | None:
    source = _message_image_url(value)
    if source.startswith("data:"):
        header, _, data = source.partition(",")
        mime = header.split(";")[0].removeprefix("data:") or "image/png"
        return base64.b64decode(data), mime
    if not source.startswith(("http://", "https://")):
        return None
    parsed = urlparse(source)
    if parsed.scheme not in {"http", "https"} or not parsed.netloc:
        return None

    try:
        response = requests.get(
            source,
            headers={"Accept": "image/*,*/*;q=0.8", "User-Agent": "chatgpt2api vision fetcher"},
            timeout=REMOTE_IMAGE_TIMEOUT_SECONDS,
            allow_redirects=True,
            **proxy_settings.build_session_kwargs(),
        )
    except Exception as exc:
        raise HTTPException(status_code=400, detail={"error": f"image_url fetch failed: {exc}"}) from exc
    if not 200 <= response.status_code < 300:
        raise HTTPException(status_code=400, detail={"error": f"image_url fetch failed: HTTP {response.status_code}"})
    content_length = str(response.headers.get("content-length") or "").strip()
    if content_length.isdigit() and int(content_length) > MAX_JSON_IMAGE_BYTES:
        raise HTTPException(status_code=400, detail={"error": "image_url exceeds 10MB limit"})
    image_data = response.content
    if not image_data:
        raise HTTPException(status_code=400, detail={"error": "image_url returned empty content"})
    if len(image_data) > MAX_JSON_IMAGE_BYTES:
        raise HTTPException(status_code=400, detail={"error": "image_url exceeds 10MB limit"})
    mime = str(response.headers.get("content-type") or "image/png").split(";", 1)[0].lower()
    guessed_mime = mimetypes.guess_type(parsed.path)[0] or ""
    if mime and not mime.startswith("image/") and mime not in {"application/octet-stream", "binary/octet-stream"}:
        raise HTTPException(status_code=400, detail={"error": "image_url must point to an image"})
    if not mime.startswith("image/") and guessed_mime.startswith("image/"):
        mime = guessed_mime
    if not mime.startswith("image/"):
        mime = "image/png"
    return image_data, mime


def _decode_message_image_object(item: dict[str, object]) -> tuple[bytes, str] | None:
    data = item.get("data")
    if isinstance(data, (bytes, bytearray)):
        return bytes(data), str(item.get("mime") or item.get("mime_type") or "image/png")
    for key in ("image_url", "url"):
        image = _decode_message_image_url(item.get(key))
        if image:
            return image
    value = item.get("b64_json") or item.get("base64")
    if isinstance(value, str) and value.strip():
        image_data, _, mime = _decode_json_image_string(
            value,
            1,
            mime_type=str(item.get("mime") or item.get("mime_type") or item.get("mimeType") or "image/png"),
        )
        return image_data, mime
    source = item.get("source")
    if isinstance(source, dict) and str(source.get("type") or "") == "base64":
        encoded = str(source.get("data") or "")
        mime = str(source.get("media_type") or source.get("mime_type") or "image/png")
        image_data, _, resolved_mime = _decode_json_image_string(encoded, 1, mime_type=mime)
        return image_data, resolved_mime
    return None


def extract_image_from_message_content(content: object) -> list[tuple[bytes, str]]:
    if not isinstance(content, list):
        return []
    images = []
    for item in content:
        if not isinstance(item, dict):
            continue
        item_type = str(item.get("type") or "").strip()
        if item_type == "image_url":
            image = _decode_message_image_url(item.get("image_url") or item.get("url") or item)
            if image:
                images.append(image)
        elif item_type in {"input_image", "image"}:
            image = _decode_message_image_object(item)
            if image:
                images.append(image)
    return images


def extract_chat_image(body: dict[str, object]) -> list[tuple[bytes, str]]:
    messages = body.get("messages")
    if not isinstance(messages, list):
        return []
    for message in reversed(messages):
        if not isinstance(message, dict):
            continue
        if str(message.get("role") or "").strip().lower() != "user":
            continue
        images = extract_image_from_message_content(message.get("content"))
        if images:
            return images
    return []


def extract_chat_prompt(body: dict[str, object]) -> str:
    direct_prompt = str(body.get("prompt") or "").strip()
    if direct_prompt:
        return direct_prompt
    messages = body.get("messages")
    if not isinstance(messages, list):
        return ""
    prompt_parts: list[str] = []
    for message in messages:
        if not isinstance(message, dict):
            continue
        if str(message.get("role") or "").strip().lower() != "user":
            continue
        prompt = extract_prompt_from_message_content(message.get("content"))
        if prompt:
            prompt_parts.append(prompt)
    return "\n".join(prompt_parts).strip()


def parse_image_count(raw_value: object) -> int:
    """按运行时 image_max_n 校验图片数量；空值按 1，越界返回 400。"""
    from services.config import config

    missing = raw_value is None or (isinstance(raw_value, str) and not raw_value.strip())
    try:
        value = 1 if missing else int(raw_value)
    except (TypeError, ValueError) as exc:
        raise HTTPException(status_code=400, detail={"error": "n must be an integer"}) from exc
    maximum = config.image_max_n
    if value < 1 or value > maximum:
        raise HTTPException(
            status_code=400,
            detail={"error": f"n must be between 1 and {maximum}"},
        )
    return value


def build_chat_image_markdown_content(image_result: dict[str, object]) -> str:
    image_items = image_result.get("data") if isinstance(image_result.get("data"), list) else []
    markdown_images: list[str] = []
    for index, item in enumerate(image_items, start=1):
        if not isinstance(item, dict):
            continue
        image_url = str(item.get("url") or item.get("image_url") or "").strip()
        if image_url:
            markdown_images.append(f"![image_{index}]({image_url})")
            continue
        b64_json = str(item.get("b64_json") or "").strip()
        if b64_json:
            mime_type = str(item.get("mime_type") or "").strip() or "image/png"
            payload = b64_json
            if b64_json.startswith("data:") and "," in b64_json:
                header, payload = b64_json.split(",", 1)
                if header.startswith("data:"):
                    mime_type = header[5:].split(";", 1)[0].strip() or mime_type
            elif mime_type == "image/png":
                try:
                    detected = image_mime_from_bytes(base64.b64decode(payload, validate=True), "")
                    if detected:
                        mime_type = detected
                except (ValueError, binascii.Error):
                    pass
            markdown_images.append(f"![image_{index}](data:{mime_type};base64,{payload})")
    return "\n\n".join(markdown_images) if markdown_images else "Image generation completed."
