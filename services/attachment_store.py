from __future__ import annotations

"""本地附件存储（目标 #355 后端落地）。

与主图片生成通道（picture_v2 / 默认 PNG / images_dir）完全解耦：
附件只落在 ``DATA_DIR/attachments``，绝不进 ``images/``，避免被
image_storage_service 索引或清理。命名统一用 attachment/附件，不复用
Studio 的 ``mode=='file'``（PPT/PSD 可编辑文件生成）语义。

对外契约（与前端 intent#390 对齐）：
    save(data, name) -> {id, name, size, mime, sha256}
    load(id)         -> (bytes, meta)   # 供对话时上传到上游
    get_meta(id)     -> meta
"""
import hashlib
import io
import json
import os
import re
import tempfile
from pathlib import Path
from typing import BinaryIO

from services.storage.file_lock import interprocess_lock

try:
    from services.config import DATA_DIR as _DATA_DIR
    DATA_DIR = Path(_DATA_DIR)
except Exception:  # 轻量兜底：config 未就绪时按项目根计算
    DATA_DIR = Path(__file__).resolve().parents[1] / "data"

ATTACHMENT_DIR = DATA_DIR / "attachments"

# 允许的文档扩展名 -> MIME（按扩展名推导，与上游 fact#381
# mime_resolution_source='filename_extension' 一致）
ALLOWED_EXTENSIONS: dict[str, str] = {
    "txt": "text/plain",
    "md": "text/markdown",
    "csv": "text/csv",
    "json": "application/json",
    "pdf": "application/pdf",
    "docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
}

# 单文件体积上限（20 MB）；与图片 8 张上限完全分开计。
MAX_ATTACHMENT_BYTES = 20 * 1024 * 1024

_ID_BODY = re.compile(r"^[0-9a-f]{32}$")
_UPLOAD_CHUNK_BYTES = 256 * 1024


class AttachmentError(Exception):
    """带明确错误码的附件异常，API 层映射为 400 + {error, code}。"""

    def __init__(self, code: str, message: str) -> None:
        super().__init__(message)
        self.code = code
        self.message = message


def _ext_of(name: str) -> str:
    tail = str(name or "").rsplit(".", 1)
    return tail[-1].strip().lower() if len(tail) == 2 else ""


def _validate_id(attachment_id: str) -> str:
    aid = str(attachment_id or "")
    if not aid.startswith("att_") or not _ID_BODY.match(aid[4:]):
        raise AttachmentError("invalid_id", "invalid attachment id")
    return aid


def ensure_dir() -> Path:
    ATTACHMENT_DIR.mkdir(parents=True, exist_ok=True)
    return ATTACHMENT_DIR


def resolve_mime(name: str, declared: str | None = None) -> str:
    """始终按扩展名白名单推导；未知扩展名回退声明值或 octet-stream。"""
    ext = _ext_of(name)
    if ext in ALLOWED_EXTENSIONS:
        return ALLOWED_EXTENSIONS[ext]
    return str(declared or "") or "application/octet-stream"


def save(data: bytes, name: str, mime: str | None = None) -> dict:
    """保留内联附件入口，落盘规则与文件流上传共用。"""
    if not isinstance(data, (bytes, bytearray)):
        raise AttachmentError("invalid_file", "file payload must be bytes")
    data = bytes(data)
    if not data:
        raise AttachmentError("empty_file", "file is empty")
    if len(data) > MAX_ATTACHMENT_BYTES:
        raise AttachmentError(
            "file_too_large",
            f"file exceeds {MAX_ATTACHMENT_BYTES} bytes limit",
        )
    return save_stream(io.BytesIO(data), name, mime)


def save_stream(source: BinaryIO, name: str, mime: str | None = None) -> dict:
    """分块校验并落盘，不将整个上传文件再次读入内存。"""
    ext = _ext_of(name)
    if ext not in ALLOWED_EXTENSIONS:
        raise AttachmentError(
            "unsupported_type",
            f"不支持附件扩展名 '.{ext}'",
        )
    resolved_mime = ALLOWED_EXTENSIONS[ext]  # 按扩展名推导，忽略客户端 content_type
    directory = ensure_dir()
    # 临时目录只属于本次上传，成功、超限或异常退出均由上下文回收。
    with tempfile.TemporaryDirectory(prefix=".upload-", dir=directory) as staging_dir:
        staged_blob = Path(staging_dir) / "content.bin"
        digest = hashlib.sha256()
        size = 0
        with staged_blob.open("wb") as output:
            while chunk := source.read(_UPLOAD_CHUNK_BYTES):
                size += len(chunk)
                if size > MAX_ATTACHMENT_BYTES:
                    raise AttachmentError("file_too_large", f"附件不能超过 {MAX_ATTACHMENT_BYTES} 字节")
                digest.update(chunk)
                output.write(chunk)
        if not size:
            raise AttachmentError("empty_file", "附件内容不能为空")
        sha256 = digest.hexdigest()
        attachment_id = "att_" + sha256[:32]
        # 哈希和文件复制在锁外完成；仅串行化去重和原子发布。
        with interprocess_lock(directory / ".write.lock"):
            meta_path = directory / f"{attachment_id}.json"
            blob_path = directory / f"{attachment_id}.bin"
            if meta_path.exists():
                meta = json.loads(meta_path.read_text(encoding="utf-8"))
                if meta.get("sha256") != sha256:
                    raise AttachmentError("hash_conflict", "附件标识与已有内容不一致")
                if not blob_path.is_file():
                    os.replace(staged_blob, blob_path)
            else:
                meta = {
                    "id": attachment_id,
                    "name": str(name),
                    "size": size,
                    "mime": resolved_mime,
                    "sha256": sha256,
                    "ext": ext,
                }
                staged_meta = Path(staging_dir) / "metadata.json"
                staged_meta.write_text(json.dumps(meta, ensure_ascii=False), encoding="utf-8")
                os.replace(staged_blob, blob_path)
                # 元数据最后发布，读者和备份不会看到只上传了一半的文件。
                os.replace(staged_meta, meta_path)
    return {
        "id": meta["id"],
        "name": meta["name"],
        "size": meta["size"],
        "mime": meta["mime"],
        "sha256": meta["sha256"],
    }


def get_meta(attachment_id: str) -> dict:
    aid = _validate_id(attachment_id)
    meta_path = ATTACHMENT_DIR / f"{aid}.json"
    if not meta_path.exists():
        raise AttachmentError("not_found", "attachment not found")
    return json.loads(meta_path.read_text(encoding="utf-8"))


def load(attachment_id: str) -> tuple[bytes, dict]:
    """读回附件字节与元数据，供上游四阶段上传使用。"""
    aid = _validate_id(attachment_id)
    meta = get_meta(aid)
    blob_path = ATTACHMENT_DIR / f"{aid}.bin"
    if not blob_path.exists():
        raise AttachmentError("not_found", "attachment blob not found")
    return blob_path.read_bytes(), meta
