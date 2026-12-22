from __future__ import annotations

from fastapi import APIRouter, Header, HTTPException, Query, Request
from fastapi.concurrency import run_in_threadpool
from pydantic import BaseModel, Field

from api.image_inputs import parse_image_edit_request, read_image_sources
from api.image_task_contract import ImageTaskPage, ImageTaskRow
from api.support import (
    UserKeyAdmissionRoute,
    auth_access_http_error,
    require_identity,
    resolve_image_base_url,
)
from services.auth_service import AuthService, auth_service
from services.content_filter import check_request
from services.image_input import cleanup_image_inputs
from services.image_task_service import ImageTaskQueueFullError, image_task_service
from services.log_service import LoggedCall
from services.protocol.conversation import MISSING_IMAGE_OPTION, validate_image_output_request
from utils.helper import parse_image_count, resolve_image_output_format


class ImageGenerationTaskRequest(BaseModel):
    client_task_id: str = Field(..., min_length=1)
    prompt: str = Field(..., min_length=1)
    model: str = "gpt-image-2"
    n: int = Field(default=1, ge=1)
    size: str | None = None
    quality: str = "auto"
    output_format: str | None = None
    frame_count: object = None
    frame_duration_ms: object = None


class ResumePollRequest(BaseModel):
    extra_timeout_secs: float = Field(default=30.0, ge=5.0, le=120.0)


def _parse_task_ids(value: str) -> list[str]:
    return [item.strip() for item in value.split(",") if item.strip()]


def _quota_access_http_error(exc: AuthService.AccessDenied) -> HTTPException:
    if exc.code == "image_policy_cooldown":
        return auth_access_http_error(exc)
    status_code = (
        429 if exc.code in {"quota_exhausted", "concurrency_exceeded"}
        else 503 if exc.code == "auth_unavailable"
        else 403
    )
    return HTTPException(
        status_code=status_code,
        detail={"code": exc.code, "error": exc.message},
    )


def _queue_full_http_error(exc: ImageTaskQueueFullError) -> HTTPException:
    return HTTPException(
        status_code=503,
        detail={"code": exc.code, "error": str(exc)},
    )


async def filter_or_log(call: LoggedCall, text: str) -> None:
    try:
        await run_in_threadpool(auth_service.check_image_cooldown, call.identity)
    except AuthService.AccessDenied as exc:
        raise _quota_access_http_error(exc) from exc
    try:
        await run_in_threadpool(check_request, text)
    except HTTPException as exc:
        call.log("调用失败", status="failed", error=str(exc.detail))
        raise


def create_router() -> APIRouter:
    router = APIRouter(route_class=UserKeyAdmissionRoute)

    @router.get("/api/image-tasks", response_model=ImageTaskPage)
    async def list_image_tasks(
        ids: str = Query(default=""),
        authorization: str | None = Header(default=None),
    ):
        identity = require_identity(authorization)
        return await run_in_threadpool(image_task_service.list_tasks, identity, _parse_task_ids(ids))

    @router.post("/api/image-tasks/generations", response_model=ImageTaskRow)
    async def create_generation_task(
        body: ImageGenerationTaskRequest,
        request: Request,
        authorization: str | None = Header(default=None),
    ):
        identity = require_identity(authorization)
        n = parse_image_count(body.n)
        output_format = (
            resolve_image_output_format(body.model, body.output_format)
            if body.output_format
            else None
        )
        validate_image_output_request(body.model, output_format)
        await filter_or_log(LoggedCall(identity, "/api/image-tasks/generations", body.model, "文生图任务", request_text=body.prompt), body.prompt)
        try:
            return await run_in_threadpool(
                image_task_service.submit_generation,
                identity,
                client_task_id=body.client_task_id,
                prompt=body.prompt,
                model=body.model,
                n=n,
                size=body.size,
                quality=body.quality,
                base_url=resolve_image_base_url(request),
                output_format=output_format,
                frame_count=(
                    body.frame_count
                    if "frame_count" in body.model_fields_set
                    else MISSING_IMAGE_OPTION
                ),
                frame_duration_ms=(
                    body.frame_duration_ms
                    if "frame_duration_ms" in body.model_fields_set
                    else MISSING_IMAGE_OPTION
                ),
            )
        except AuthService.AccessDenied as exc:
            raise _quota_access_http_error(exc) from exc
        except ImageTaskQueueFullError as exc:
            raise _queue_full_http_error(exc) from exc
        except ValueError as exc:
            raise HTTPException(status_code=400, detail={"error": str(exc)}) from exc

    @router.post("/api/image-tasks/edits", response_model=ImageTaskRow)
    async def create_edit_task(
        request: Request,
        authorization: str | None = Header(default=None),
    ):
        identity = require_identity(authorization)
        payload, image_sources, mask_sources = await parse_image_edit_request(request)
        try:
            client_task_id = str(payload.get("client_task_id") or "").strip()
            if not client_task_id:
                raise HTTPException(status_code=400, detail={"error": "client_task_id is required"})
            prompt = str(payload["prompt"])
            model = str(payload["model"])
            if payload.get("output_format"):
                payload["output_format"] = resolve_image_output_format(model, payload["output_format"])
            validate_image_output_request(
                model,
                payload.get("output_format"),
                stream=bool(payload.get("stream")),
                has_references=True,
            )
            await filter_or_log(LoggedCall(identity, "/api/image-tasks/edits", model, "图生图任务", request_text=prompt), prompt)
        except BaseException:
            cleanup_image_inputs(image_sources)
            cleanup_image_inputs(mask_sources)
            raise
        reservation = None
        images = None
        masks = None
        try:
            reservation = await run_in_threadpool(image_task_service.reserve_submission)
            images = await read_image_sources(image_sources)
            masks = await read_image_sources(mask_sources) if mask_sources else None
            return await run_in_threadpool(
                image_task_service.submit_edit,
                identity,
                client_task_id=client_task_id,
                prompt=prompt,
                model=model,
                n=payload.get("n", 1),
                size=payload["size"],
                quality=payload["quality"],
                base_url=resolve_image_base_url(request),
                images=images,
                masks=masks,
                reservation=reservation,
                output_format=payload.get("output_format") or None,
                frame_count=payload.get("frame_count", MISSING_IMAGE_OPTION),
                frame_duration_ms=payload.get("frame_duration_ms", MISSING_IMAGE_OPTION),
            )
        except AuthService.AccessDenied as exc:
            raise _quota_access_http_error(exc) from exc
        except ImageTaskQueueFullError as exc:
            raise _queue_full_http_error(exc) from exc
        except ValueError as exc:
            raise HTTPException(status_code=400, detail={"error": str(exc)}) from exc
        finally:
            if reservation is not None:
                reservation.rollback()
            cleanup_image_inputs(images)
            cleanup_image_inputs(masks)

    @router.post("/api/image-tasks/{task_id}/resume-poll", response_model=ImageTaskRow)
    async def resume_image_poll(
        task_id: str,
        body: ResumePollRequest,
        request: Request,
        authorization: str | None = Header(default=None),
    ):
        identity = require_identity(authorization)
        try:
            return await run_in_threadpool(
                image_task_service.resume_poll,
                identity,
                task_id,
                body.extra_timeout_secs,
            )
        except AuthService.AccessDenied as exc:
            raise _quota_access_http_error(exc) from exc
        except ImageTaskQueueFullError as exc:
            raise _queue_full_http_error(exc) from exc
        except ValueError as exc:
            raise HTTPException(status_code=400, detail={"error": str(exc)}) from exc

    return router
