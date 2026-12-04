from __future__ import annotations

import ipaddress
import io
import json
import socket
import time
from pathlib import PurePosixPath
from urllib.parse import SplitResult, urljoin, urlsplit, urlunsplit

from curl_cffi import CurlMime, CurlOpt, requests
from curl_cffi.curl import CURL_WRITEFUNC_ERROR


CFBED_MAX_FILE_BYTES = 100 * 1024 * 1024 - 64 * 1024
CFBED_MAX_RESPONSE_BYTES = 64 * 1024
CFBED_REQUEST_TIMEOUT_SECS = 60.0


class CFBedError(RuntimeError):
    pass


def _parse_public_url(value: str) -> SplitResult:
    try:
        parsed = urlsplit(value)
        if (
            parsed.scheme not in {"http", "https"}
            or not parsed.hostname
            or parsed.username is not None
            or parsed.password is not None
            or parsed.fragment
            or any(ord(char) <= 32 or ord(char) == 127 for char in value)
            or "\\" in value
        ):
            raise ValueError
        _ = parsed.port
        try:
            address = ipaddress.ip_address(parsed.hostname)
        except ValueError:
            if parsed.hostname.lower() == "localhost":
                raise ValueError
        else:
            if not address.is_global:
                raise ValueError
        return parsed
    except ValueError:
        raise CFBedError("CF 图床地址必须是有效的公网 HTTP(S) 地址") from None


def normalize_cfbed_api_url(value: str) -> str:
    parsed = _parse_public_url(value.strip())
    if parsed.query:
        raise CFBedError("CF 图床 API 地址不能包含查询参数，请单独填写认证码")
    path = parsed.path.rstrip("/")
    if path.endswith("/upload"):
        path = path[:-7]
    return urlunsplit((parsed.scheme, parsed.netloc, path, "", ""))


def _connection_options(url: str) -> dict[CurlOpt, object]:
    parsed = _parse_public_url(url)
    host = parsed.hostname.encode("idna").decode("ascii")
    port = parsed.port or (443 if parsed.scheme == "https" else 80)
    try:
        addresses = list(dict.fromkeys(
            entry[4][0] for entry in socket.getaddrinfo(host, port, type=socket.SOCK_STREAM)
        ))
    except OSError:
        raise CFBedError("CF 图床域名解析失败") from None
    if not addresses or any(not ipaddress.ip_address(address).is_global for address in addresses):
        raise CFBedError("CF 图床地址不能指向内网或保留地址")
    # 关闭环境代理并固定实际连接地址，避免 DNS 校验与实际连接脱节。
    options = {CurlOpt.PROXY: "", CurlOpt.NOPROXY: "*"}
    if ":" not in host:
        resolved = ",".join(f"[{address}]" if ":" in address else address for address in addresses)
        options[CurlOpt.RESOLVE] = [f"{host}:{port}:{resolved}"]
    return options


class CFBedClient:
    def __init__(self, settings: dict[str, object]):
        self.base_url = normalize_cfbed_api_url(str(
            settings.get("api_url") or settings.get("cfbed_api_url") or ""
        ))
        self.auth_code = str(settings.get("password") or settings.get("cfbed_password") or "").strip()

    @staticmethod
    def _request(
        method: str,
        url: str,
        *,
        limit: int,
        timeout: float,
        payload: tuple[str, bytes, str] | None = None,
        **kwargs,
    ):
        content = io.BytesIO()
        size_exceeded = False

        def receive(chunk: bytes) -> int:
            nonlocal size_exceeded
            if content.tell() + len(chunk) > limit:
                size_exceeded = True
                return CURL_WRITEFUNC_ERROR
            return content.write(chunk)

        deadline = time.monotonic() + timeout
        options = _connection_options(url)
        remaining = deadline - time.monotonic()
        if remaining < 0.001:
            raise CFBedError("CF 图床请求超时")
        with requests.Session(trust_env=False, curl_options=options) as session:
            multipart = None
            try:
                if payload is not None:
                    filename, image_data, mime_type = payload
                    multipart = CurlMime(session.curl)
                    multipart.addpart("file", filename=filename, content_type=mime_type, data=image_data)
                response = session.request(
                    method, url, timeout=remaining, allow_redirects=False,
                    content_callback=receive, multipart=multipart, **kwargs,
                )
                return response.status_code, response.headers, content.getvalue()
            except CFBedError:
                raise
            except Exception:
                # curl 异常包含完整请求 URL，不能将带认证码的地址带入日志。
                if size_exceeded:
                    raise CFBedError("CF 图床响应超过大小限制") from None
                raise CFBedError("CF 图床请求失败，请检查网络、地址及上传限制") from None
            finally:
                if multipart is not None:
                    multipart.close()

    def upload(self, rel: str, payload: bytes, mime_type: str, *, timeout: float = CFBED_REQUEST_TIMEOUT_SECS) -> str:
        if not self.auth_code:
            raise CFBedError("请填写 CF 图床上传认证码")
        if not payload or len(payload) > CFBED_MAX_FILE_BYTES:
            raise CFBedError("CF 图床上传文件为空或超过单次上传大小限制（约 100 MB）")
        status, _, content = self._request(
            "POST", f"{self.base_url}/upload", limit=CFBED_MAX_RESPONSE_BYTES, timeout=timeout,
            params={
                "authCode": self.auth_code,
                "returnFormat": "full",
                "serverCompress": "false",
                "uploadFolder": str(PurePosixPath("chatgpt2api") / PurePosixPath(rel).parent),
            },
            payload=(PurePosixPath(rel).name, payload, mime_type),
        )
        if status in {401, 403}:
            raise CFBedError("CF 图床拒绝上传，请检查上传认证码及访问限制")
        if not 200 <= status < 300:
            raise CFBedError(f"CF 图床上传失败：HTTP {status}，请检查格式和渠道限制")
        try:
            result = json.loads(content)
            item = result[0] if isinstance(result, list) and len(result) == 1 else result
            link = item.get("src") if isinstance(item, dict) else None
            if not isinstance(link, str) or not link.strip():
                raise ValueError
        except (ValueError, UnicodeError):
            raise CFBedError("CF 图床未返回有效的文件地址") from None
        remote_url = urljoin(f"{self.base_url}/", link.strip())
        _parse_public_url(remote_url)
        return remote_url

    @classmethod
    def get_bytes(cls, url: str) -> bytes:
        deadline = time.monotonic() + CFBED_REQUEST_TIMEOUT_SECS
        for redirect in range(4):
            remaining = deadline - time.monotonic()
            if remaining < 0.001:
                raise CFBedError("CF 图床读取超时")
            status, headers, content = cls._request(
                "GET", url, limit=CFBED_MAX_FILE_BYTES, timeout=remaining,
            )
            if status in {301, 302, 303, 307, 308}:
                location = headers.get("Location")
                if not location or redirect == 3:
                    raise CFBedError("CF 图床读取重定向无效或次数过多")
                target = urljoin(url, location)
                if urlsplit(url).scheme == "https" and urlsplit(target).scheme != "https":
                    raise CFBedError("CF 图床读取不能重定向到非 HTTPS 地址")
                url = target
                continue
            if status != 200 or not content:
                raise CFBedError(f"CF 图床图片读取失败：HTTP {status}")
            return content
        raise CFBedError("CF 图床读取重定向次数过多")
