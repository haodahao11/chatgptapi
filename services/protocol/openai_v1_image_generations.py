from __future__ import annotations

from typing import Any, Iterator

from services.protocol.conversation import (
    ConversationRequest,
    MISSING_IMAGE_OPTION,
    collect_image_outputs,
    count_text_tokens,
    stream_image_chunks,
    stream_image_outputs_with_pool,
    validate_image_output_request,
)
from utils.helper import parse_image_count, resolve_image_output_format
from utils.image_tokens import count_image_output_items_tokens, image_usage


def handle(body: dict[str, Any]) -> dict[str, Any] | Iterator[dict[str, Any]]:
    prompt = str(body.get("prompt") or "")
    model = str(body.get("model") or "gpt-image-2")
    n = parse_image_count(body.get("n"))
    size = body.get("size")
    quality = str(body.get("quality") or "auto")
    response_format = str(body.get("response_format") or "b64_json")
    base_url = str(body.get("base_url") or "") or None
    progress_callback = body.get("progress_callback")
    raw_output_format = body.get("output_format")
    resolved_output_format = (
        resolve_image_output_format(model, raw_output_format)
        if raw_output_format
        else None
    )
    validate_image_output_request(model, resolved_output_format, stream=bool(body.get("stream")))
    outputs = stream_image_outputs_with_pool(ConversationRequest(
        prompt=prompt,
        model=model,
        n=n,
        size=size,
        quality=quality,
        response_format=response_format,
        output_format=resolved_output_format,
        frame_count=body.get("frame_count", MISSING_IMAGE_OPTION),
        frame_duration_ms=body.get("frame_duration_ms", MISSING_IMAGE_OPTION),
        base_url=base_url,
        message_as_error=True,
        progress_callback=progress_callback,
        call_id=str(body.get("_call_id") or ""),
        trace_image_perf=bool(body.get("_trace_image_perf")),
        deadline_monotonic=float(body.get("_image_deadline_monotonic") or 0),
        slot_result_callback=body.get("_image_slot_result_callback"),
        execution_callback=body.get("_image_execution_callback"),
    ))
    if body.get("stream"):
        input_text_tokens = count_text_tokens(prompt, model)
        return stream_image_chunks(
            outputs,
            event_prefix="image_generation",
            partial_images=body.get("partial_images"),
            usage_builder=lambda data: image_usage(
                input_text_tokens=input_text_tokens,
                output_tokens=count_image_output_items_tokens(data, size, quality),
            ),
        )
    result = collect_image_outputs(outputs, result_callback=body.get("_image_result_callback"))
    result["usage"] = image_usage(
        input_text_tokens=count_text_tokens(prompt, model),
        output_tokens=count_image_output_items_tokens(result.get("data"), size, quality),
    )
    return result
