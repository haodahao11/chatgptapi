from __future__ import annotations

import ipaddress
import socket
import threading
from urllib.parse import ParseResult, urljoin, urlparse

from curl_cffi import CurlOpt, requests
from fastapi import HTTPException

MAX_REDIRECTS = 3
MAX_CONCURRENT_FETCHES = 8
_FETCH_SLOTS = threading.BoundedSemaphore(MAX_CONCURRENT_FETCHES)


def _validate_public_url(source: str) -> tuple[ParseResult, tuple[str, ...]]:
    parsed = urlparse(source)
    if parsed.scheme not in {"http", "https"} or not parsed.netloc:
        raise HTTPException(status_code=400, detail={"error": "image_url must be an http or https URL"})
    if parsed.username or parsed.password:
        raise HTTPException(status_code=400, detail={"error": "image_url must not include credentials"})
    try:
        hostname = parsed.hostname
        port = parsed.port
    except ValueError as exc:
        raise HTTPException(status_code=400, detail={"error": "invalid image_url host"}) from exc
    if not hostname:
        raise HTTPException(status_code=400, detail={"error": "invalid image_url host"})

    normalized_host = hostname.rstrip(".").lower()
    if normalized_host in {"localhost", "localhost.localdomain"} or normalized_host.endswith(".local"):
        raise HTTPException(status_code=400, detail={"error": "image_url host is not publicly reachable"})
    try:
        literal = ipaddress.ip_address(normalized_host)
    except ValueError:
        literal = None
    if literal is not None:
        addresses = [str(literal)]
    else:
        try:
            addresses = [item[4][0] for item in socket.getaddrinfo(normalized_host, port, type=socket.SOCK_STREAM)]
        except OSError as exc:
            raise HTTPException(status_code=400, detail={"error": "image_url host could not be resolved"}) from exc

    if not addresses or any(not ipaddress.ip_address(address).is_global for address in addresses):
        raise HTTPException(status_code=400, detail={"error": "image_url host is not publicly reachable"})
    return parsed, tuple(dict.fromkeys(addresses))


def _pinned_curl_options(parsed: ParseResult, addresses: tuple[str, ...]) -> dict[CurlOpt, object]:
    hostname = parsed.hostname or ""
    try:
        ipaddress.ip_address(hostname.rstrip("."))
    except ValueError:
        port = parsed.port or (443 if parsed.scheme == "https" else 80)
        resolved = [
            f"{hostname}:{port}:{f'[{address}]' if ':' in address else address}"
            for address in addresses
        ]
    else:
        resolved = []
    options: dict[CurlOpt, object] = {CurlOpt.NOPROXY: "*"}
    if resolved:
        options[CurlOpt.RESOLVE] = resolved
    return options


def _read_limited(response: requests.Response, max_bytes: int) -> bytes:
    chunks = bytearray()
    try:
        iterator = getattr(response, "iter_content", None)
        if callable(iterator):
            try:
                for chunk in iterator(chunk_size=64 * 1024):
                    if not chunk:
                        continue
                    chunks.extend(chunk)
                    if len(chunks) > max_bytes:
                        raise HTTPException(status_code=400, detail={"error": f"image URL exceeds {max_bytes // (1024 * 1024)}MB limit"})
            except TypeError:
                chunks = bytearray(bytes(response.content))
        else:
            chunks = bytearray(bytes(response.content))
        if len(chunks) > max_bytes:
            raise HTTPException(status_code=400, detail={"error": f"image URL exceeds {max_bytes // (1024 * 1024)}MB limit"})
    except HTTPException:
        raise
    except Exception as exc:
        raise HTTPException(status_code=400, detail={"error": f"image_url fetch failed: {exc}"}) from exc
    return bytes(chunks)


def fetch_public_image_url(
    source: str,
    *,
    max_bytes: int,
    timeout: int,
    user_agent: str,
) -> tuple[bytes, str, str]:
    """逐跳校验公网图片 URL，固定 DNS 解析并限制响应体积与并发。"""
    current = source.strip()
    for redirect_count in range(MAX_REDIRECTS + 1):
        parsed, addresses = _validate_public_url(current)
        if not _FETCH_SLOTS.acquire(timeout=timeout):
            raise HTTPException(status_code=400, detail={"error": "image fetch concurrency limit reached"})
        response = None
        try:
            response = requests.get(
                current,
                headers={"Accept": "image/*,*/*;q=0.8", "User-Agent": user_agent},
                timeout=timeout,
                allow_redirects=False,
                stream=True,
                curl_options=_pinned_curl_options(parsed, addresses),
            )
            if 300 <= response.status_code < 400:
                if redirect_count >= MAX_REDIRECTS:
                    raise HTTPException(status_code=400, detail={"error": "image_url has too many redirects"})
                location = str(response.headers.get("location") or "").strip()
                if not location:
                    raise HTTPException(status_code=400, detail={"error": "image_url redirect is missing a location"})
                current = urljoin(current, location)
                continue
            if not 200 <= response.status_code < 300:
                raise HTTPException(status_code=400, detail={"error": f"image_url fetch failed: HTTP {response.status_code}"})
            content_length = str(response.headers.get("content-length") or "").strip()
            if content_length.isdigit() and int(content_length) > max_bytes:
                raise HTTPException(status_code=400, detail={"error": f"image URL exceeds {max_bytes // (1024 * 1024)}MB limit"})
            data = _read_limited(response, max_bytes)
            if not data:
                raise HTTPException(status_code=400, detail={"error": "image_url returned empty content"})
            return data, str(response.headers.get("content-type") or ""), current
        except HTTPException:
            raise
        except Exception as exc:
            raise HTTPException(status_code=400, detail={"error": f"image_url fetch failed: {exc}"}) from exc
        finally:
            try:
                if response is not None:
                    response.close()
            finally:
                _FETCH_SLOTS.release()
    raise HTTPException(status_code=400, detail={"error": "image_url has too many redirects"})
