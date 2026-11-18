from __future__ import annotations

"""附件上传端点 POST /v1/attachments（目标 #355 后端落地）。

独立于 api/ai.py 的 /files/{path} 静态下载路由，也不碰 /{full_path}
静态兜底；与 picture_v2 / 默认 PNG 图片生成通道零耦合。

契约：multipart 字段名 ``file``，响应 {id,name,size,mime,sha256}。
先 require_identity 鉴权，再校验白名单/体积/去重。
"""
from fastapi import APIRouter, File, Header, HTTPException, UploadFile
from fastapi.concurrency import run_in_threadpool

from api.support import require_identity
from services import attachment_store


def create_router() -> APIRouter:
    router = APIRouter()

    @router.post("/v1/attachments")
    async def upload_attachment(
            file: UploadFile = File(...),
            authorization: str | None = Header(default=None),
    ):
        require_identity(authorization)

        def _do() -> dict:
            data = file.file.read()
            return attachment_store.save(data, file.filename or "attachment.bin", file.content_type)

        try:
            return await run_in_threadpool(_do)
        except attachment_store.AttachmentError as exc:
            raise HTTPException(
                status_code=400,
                detail={"error": exc.message, "code": exc.code},
            ) from exc
        finally:
            try:
                await file.close()
            except Exception:
                pass

    return router
