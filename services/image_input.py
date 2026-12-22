from __future__ import annotations

import base64
import binascii
import io
import tempfile
from collections.abc import Iterable, Iterator
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, BinaryIO

from PIL import Image

from utils.svg import svg_dimensions

# 小于该阈值的输入图保留在内存，避免小图产生磁盘读写；大图落临时文件。
IMAGE_INPUT_MEMORY_THRESHOLD = 1024 * 1024
_TEMP_PREFIX = "chatgpt2api-image-input-"


def _new_temp_path(suffix: str = ".img") -> Path:
    with tempfile.NamedTemporaryFile(prefix=_TEMP_PREFIX, suffix=suffix, delete=False) as handle:
        return Path(handle.name)


@dataclass(slots=True)
class ImageInput:
    """图片输入：小图驻留内存，大图使用可重复读取的临时文件。"""

    filename: str
    mime_type: str
    _data: bytes | None = field(default=None, repr=False)
    _path: Path | None = field(default=None, repr=False)
    _size: int = field(default=0, repr=False)
    _owns_path: bool = field(default=False, repr=False)
    _dimensions: tuple[int, int] | None = field(default=None, repr=False)
    _probed: bool = field(default=False, repr=False)
    _closed: bool = field(default=False, repr=False)

    @classmethod
    def from_bytes(
        cls,
        data: bytes | bytearray | memoryview,
        filename: str = "image.png",
        mime_type: str = "image/png",
        *,
        threshold: int = IMAGE_INPUT_MEMORY_THRESHOLD,
    ) -> "ImageInput":
        raw = data if isinstance(data, bytes) else bytes(data)
        if len(raw) <= threshold:
            return cls(
                filename=filename or "image.png",
                mime_type=mime_type or "image/png",
                _data=raw,
                _size=len(raw),
            )
        path = _new_temp_path()
        try:
            path.write_bytes(raw)
        except BaseException:
            path.unlink(missing_ok=True)
            raise
        return cls.from_path(
            path,
            filename=filename or "image.png",
            mime_type=mime_type or "image/png",
            owns_path=True,
            size=len(raw),
        )

    @classmethod
    def from_path(
        cls,
        path: Path | str,
        filename: str = "image.png",
        mime_type: str = "image/png",
        *,
        owns_path: bool = False,
        size: int | None = None,
    ) -> "ImageInput":
        resolved = Path(path)
        actual_size = int(size) if size is not None else resolved.stat().st_size
        return cls(
            filename=filename or resolved.name or "image.png",
            mime_type=mime_type or "image/png",
            _path=resolved,
            _size=actual_size,
            _owns_path=owns_path,
        )

    @property
    def path(self) -> Path | None:
        return self._path

    @property
    def owns_path(self) -> bool:
        return self._owns_path

    @property
    def size(self) -> int:
        if self._size:
            return self._size
        if self._data is not None:
            return len(self._data)
        if self._path is not None:
            try:
                return self._path.stat().st_size
            except OSError:
                return 0
        return 0

    def detach_path(self) -> Path | None:
        """交出临时文件所有权，供队列任务接管目录清理。"""
        path = self._path
        self._path = None
        self._owns_path = False
        return path

    def read_bytes(self) -> bytes:
        if self._closed:
            raise ValueError("image input is closed")
        if self._data is not None:
            return self._data
        if self._path is None:
            raise ValueError("image input has no data")
        return self._path.read_bytes()

    def open_binary(self) -> BinaryIO:
        if self._closed:
            raise ValueError("image input is closed")
        if self._data is not None:
            return io.BytesIO(self._data)
        if self._path is None:
            raise ValueError("image input has no data")
        return self._path.open("rb")

    def iter_chunks(self, chunk_size: int = 64 * 1024) -> Iterator[bytes]:
        with self.open_binary() as stream:
            while True:
                chunk = stream.read(chunk_size)
                if not chunk:
                    break
                yield chunk

    def probe(self) -> tuple[int, int, str] | None:
        """读取图片头信息；不把大图完整读入内存。"""
        if self._probed:
            if self._dimensions is None:
                return None
            return self._dimensions[0], self._dimensions[1], self.mime_type
        self._probed = True
        try:
            if self.mime_type == "image/svg+xml" or str(self.filename).lower().endswith(".svg"):
                data = self.read_bytes()
                size = svg_dimensions(data)
                if size:
                    self._dimensions = size
                    self.mime_type = "image/svg+xml"
                    return size[0], size[1], self.mime_type
                return None
            with self.open_binary() as stream:
                with Image.open(stream) as image:
                    self._dimensions = (int(image.width), int(image.height))
                    self.mime_type = Image.MIME.get(image.format, self.mime_type or "image/png")
            return self._dimensions[0], self._dimensions[1], self.mime_type
        except Exception:
            return None

    def dimensions(self) -> tuple[int, int] | None:
        probed = self.probe()
        if probed is None:
            return self._dimensions
        return probed[0], probed[1]

    def cleanup(self) -> None:
        if self._closed:
            return
        self._closed = True
        if self._owns_path and self._path is not None:
            try:
                self._path.unlink(missing_ok=True)
            except OSError:
                pass
            self._path = None
            self._owns_path = False
        self._data = None

    def __len__(self) -> int:
        return self.size


def coerce_image_inputs(items: Iterable[Any] | None) -> list[Any]:
    """把旧式 (bytes, filename, mime) 输入兼容转换为 ImageInput。"""
    if not items:
        return []
    result: list[Any] = []
    try:
        for item in items:
            if isinstance(item, ImageInput):
                result.append(item)
            elif isinstance(item, tuple) and len(item) >= 3 and isinstance(item[0], (bytes, bytearray, memoryview)):
                result.append(ImageInput.from_bytes(
                    item[0],
                    str(item[1] or "image.png"),
                    str(item[2] or "image/png"),
                ))
            else:
                result.append(item)
    except BaseException:
        cleanup_image_inputs(result)
        raise
    return result


def cleanup_image_inputs(items: Iterable[Any] | None) -> None:
    if not items:
        return
    seen: set[int] = set()
    for item in items:
        if not isinstance(item, ImageInput) or id(item) in seen:
            continue
        seen.add(id(item))
        item.cleanup()


def image_input_bytes(item: Any) -> bytes:
    """读取单个输入用于必须使用字节的旧路径；调用方随后即可释放。"""
    if isinstance(item, ImageInput):
        return item.read_bytes()
    if isinstance(item, tuple) and item and isinstance(item[0], (bytes, bytearray, memoryview)):
        return bytes(item[0])
    if isinstance(item, str):
        text = item.strip()
        if text.startswith("data:") and "," in text:
            text = text.split(",", 1)[1]
        try:
            return base64.b64decode(text, validate=True)
        except (binascii.Error, ValueError) as exc:
            raise ValueError("invalid image input") from exc
    raise ValueError("invalid image input")
class ImageInputWriter:
    """边读取上传流边写入：小图留内存，大图直接落盘，避免整图二次复制。"""

    def __init__(
        self,
        filename: str = "image.png",
        mime_type: str = "image/png",
        *,
        threshold: int = IMAGE_INPUT_MEMORY_THRESHOLD,
    ) -> None:
        self.filename = filename or "image.png"
        self.mime_type = mime_type or "image/png"
        self.threshold = max(0, int(threshold))
        self._buffer = bytearray()
        self._file: BinaryIO | None = None
        self._path: Path | None = None
        self.size = 0

    def write(self, chunk: bytes) -> None:
        if not chunk:
            return
        self.size += len(chunk)
        if self._file is None and self.size > self.threshold:
            self._path = _new_temp_path()
            self._file = self._path.open("wb")
            if self._buffer:
                self._file.write(self._buffer)
                self._buffer.clear()
        if self._file is not None:
            self._file.write(chunk)
        else:
            self._buffer.extend(chunk)

    def finish(self) -> ImageInput:
        if self._file is None:
            data = bytes(self._buffer)
            self._buffer.clear()
            return ImageInput.from_bytes(
                data,
                self.filename,
                self.mime_type,
                threshold=self.threshold,
            )
        self._file.flush()
        self._file.close()
        self._file = None
        path = self._path
        self._path = None
        if path is None:
            raise RuntimeError("image input temp path missing")
        return ImageInput.from_path(
            path,
            filename=self.filename,
            mime_type=self.mime_type,
            owns_path=True,
            size=self.size,
        )

    def abort(self) -> None:
        self._buffer.clear()
        if self._file is not None:
            try:
                self._file.close()
            finally:
                self._file = None
        if self._path is not None:
            try:
                self._path.unlink(missing_ok=True)
            finally:
                self._path = None
