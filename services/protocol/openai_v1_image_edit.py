from __future__ import annotations

from io import BytesIO
from typing import Any, Iterator

from PIL import Image

from services.image_failure import image_failure
from services.image_input import (
    ImageInput,
    cleanup_image_inputs,
    coerce_image_inputs,
    image_input_bytes,
)
from services.protocol.conversation import (
    ConversationRequest,
    ImageGenerationError,
    MISSING_IMAGE_OPTION,
    collect_image_outputs,
    count_text_tokens,
    stream_image_chunks,
    stream_image_outputs_with_pool,
    validate_image_output_request,
)
from utils.helper import parse_image_count
from utils.image_tokens import count_image_inputs_tokens, count_image_output_items_tokens, image_usage


def _input_filename(item: object) -> str:
    if isinstance(item, ImageInput):
        return item.filename or "image.png"
    if isinstance(item, tuple) and len(item) >= 2:
        return str(item[1] or "image.png")
    return "image.png"


def _composite_mask(
    images: list[object],
    masks: list[object],
) -> list[object]:
    """将 mask 的 alpha 通道合成到图片中；逐张处理，避免同时保留全部图片字节。"""
    if not masks:
        return images
    result: list[ImageInput] = []
    try:
        for i, image in enumerate(images):
            mask_item = masks[i] if i < len(masks) else masks[-1]
            image_data = image_input_bytes(image)
            mask_data = image_input_bytes(mask_item)
            with Image.open(BytesIO(image_data)) as source:
                img = source.convert("RGBA")
            with Image.open(BytesIO(mask_data)) as mask_img:
                if mask_img.mode == "RGBA":
                    alpha = mask_img.split()[3]
                elif mask_img.mode == "L":
                    alpha = mask_img
                else:
                    alpha = mask_img.convert("L")
                alpha = alpha.resize(img.size, Image.LANCZOS)
            img.putalpha(alpha)
            buf = BytesIO()
            img.save(buf, format="PNG")
            result.append(ImageInput.from_bytes(
                buf.getvalue(),
                _input_filename(image),
                "image/png",
            ))
        return result
    except BaseException:
        cleanup_image_inputs(result)
        raise


def handle(body: dict[str, Any]) -> dict[str, Any] | Iterator[dict[str, Any]]:
    prompt = str(body.get("prompt") or "")
    images = coerce_image_inputs(body.get("images") or [])
    try:
        masks = coerce_image_inputs(body.get("mask") or [])
    except BaseException:
        cleanup_image_inputs(images)
        raise
    if masks:
        original_images = images
        try:
            images = _composite_mask(images, masks)
        except BaseException:
            cleanup_image_inputs(original_images)
            cleanup_image_inputs(masks)
            raise
        cleanup_image_inputs(original_images)
        cleanup_image_inputs(masks)
    model = str(body.get("model") or "gpt-image-2")
    n = parse_image_count(body.get("n"))
    size = body.get("size")
    quality = str(body.get("quality") or "auto")
    response_format = str(body.get("response_format") or "b64_json")
    output_format = body.get("output_format")
    base_url = str(body.get("base_url") or "") or None
    progress_callback = body.get("progress_callback")
    try:
        validate_image_output_request(
            model,
            output_format,
            stream=bool(body.get("stream")),
            has_references=True,
        )
        if not images:
            raise ImageGenerationError(
                "image is required",
                failure=image_failure("invalid_image_input"),
            )
        input_image_tokens = count_image_inputs_tokens(images, model)
    except BaseException:
        cleanup_image_inputs(images)
        raise
    input_text_tokens = count_text_tokens(prompt, model)
    outputs = stream_image_outputs_with_pool(ConversationRequest(
        prompt=prompt,
        model=model,
        n=n,
        size=size,
        quality=quality,
        response_format=response_format,
        output_format=output_format,
        frame_count=body.get("frame_count", MISSING_IMAGE_OPTION),
        frame_duration_ms=body.get("frame_duration_ms", MISSING_IMAGE_OPTION),
        base_url=base_url,
        images=images,
        message_as_error=True,
        progress_callback=progress_callback,
        call_id=str(body.get("_call_id") or ""),
        trace_image_perf=bool(body.get("_trace_image_perf")),
        deadline_monotonic=float(body.get("_image_deadline_monotonic") or 0),
        slot_result_callback=body.get("_image_slot_result_callback"),
        execution_callback=body.get("_image_execution_callback"),
    ))
    if body.get("stream"):
        return stream_image_chunks(
            outputs,
            event_prefix="image_edit",
            partial_images=body.get("partial_images"),
            usage_builder=lambda data: image_usage(
                input_text_tokens=input_text_tokens,
                input_image_tokens=input_image_tokens,
                output_tokens=count_image_output_items_tokens(data, size, quality),
            ),
        )
    result = collect_image_outputs(outputs, result_callback=body.get("_image_result_callback"))
    result["usage"] = image_usage(
        input_text_tokens=input_text_tokens,
        input_image_tokens=input_image_tokens,
        output_tokens=count_image_output_items_tokens(result.get("data"), size, quality),
    )
    return result
