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
import json
import re
import threading
from pathlib import Path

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
_lock = threading.Lock()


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
    """校验白名单 + 体积上限，按 sha256 去重落盘，返回附件契约字典。"""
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
    ext = _ext_of(name)
    if ext not in ALLOWED_EXTENSIONS:
        raise AttachmentError(
            "unsupported_type",
            f"file extension '.{ext}' is not in the attachment whitelist",
        )
    resolved_mime = ALLOWED_EXTENSIONS[ext]  # 按扩展名推导，忽略客户端 content_type
    sha256 = hashlib.sha256(data).hexdigest()
    attachment_id = "att_" + sha256[:32]
    ensure_dir()
    with _lock:
        meta_path = ATTACHMENT_DIR / f"{attachment_id}.json"
        blob_path = ATTACHMENT_DIR / f"{attachment_id}.bin"
        if not meta_path.exists():
            blob_path.write_bytes(data)
            meta = {
                "id": attachment_id,
                "name": str(name),
                "size": len(data),
                "mime": resolved_mime,
                "sha256": sha256,
                "ext": ext,
            }
            meta_path.write_text(json.dumps(meta, ensure_ascii=False), encoding="utf-8")
        else:  # sha256 去重：内容相同直接复用，不重复写盘
            meta = json.loads(meta_path.read_text(encoding="utf-8"))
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
