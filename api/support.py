from __future__ import annotations

from pathlib import Path
from threading import Event, Thread

from fastapi import HTTPException, Request
from fastapi.concurrency import run_in_threadpool
from fastapi.routing import APIRoute

from services.account_service import account_service
from services.auth_service import AuthService, auth_service
from services.config import config

BASE_DIR = Path(__file__).resolve().parents[1]
WEB_DIST_DIR = BASE_DIR / "web_dist"

_EARLY_CONCURRENCY_PATHS = frozenset({
    "/v1/images/generations",
    "/v1/images/edits",
    "/v1/chat/completions",
    "/v1/responses",
    "/v1/messages",
    "/v1/editable-file-tasks",
    "/v1/ppt/generations",
    "/v1/psd/generations",
    "/api/image-tasks/generations",
    "/api/image-tasks/edits",
})
_EARLY_IMAGE_COOLDOWN_PATHS = frozenset({
    "/v1/images/generations",
    "/v1/images/edits",
    "/api/image-tasks/generations",
    "/api/image-tasks/edits",
})


class UserKeyAdmissionRoute(APIRoute):
    """在解析大请求体前，拒绝已确认并发满或违规冷却的请求。"""

    def get_route_handler(self):
        original_handler = super().get_route_handler()
        if not (self.methods or set()).intersection({"POST"}) or self.path not in _EARLY_CONCURRENCY_PATHS:
            return original_handler

        async def admission_handler(request: Request):
            authorization = request.headers.get("authorization")
            if self.path == "/v1/messages" and not authorization:
                api_key = request.headers.get("x-api-key")
                authorization = f"Bearer {api_key}" if api_key else None
            identity = await run_in_threadpool(require_identity, authorization)
            if await run_in_threadpool(auth_service.is_concurrency_saturated, identity):
                raise HTTPException(status_code=429, detail={"error": "并发限制，请等待~"})
            if self.path in _EARLY_IMAGE_COOLDOWN_PATHS:
                try:
                    await run_in_threadpool(auth_service.check_image_cooldown, identity)
                except AuthService.AccessDenied as exc:
                    raise auth_access_http_error(exc) from exc
            return await original_handler(request)

        return admission_handler


def extract_bearer_token(authorization: str | None) -> str:
    scheme, _, value = str(authorization or "").partition(" ")
    if scheme.lower() != "bearer" or not value.strip():
        return ""
    return value.strip()


def _legacy_admin_identity(token: str) -> dict[str, object] | None:
    auth_key = str(config.auth_key or "").strip()
    if auth_key and token == auth_key:
        return {"id": "admin", "name": "管理员", "role": "admin"}
    return None


def require_identity(authorization: str | None) -> dict[str, object]:
    token = extract_bearer_token(authorization)
    identity = _legacy_admin_identity(token) or auth_service.authenticate(token)
    if identity is None:
        raise HTTPException(status_code=401, detail={"error": "密钥无效或已失效，请重新登录"})
    return identity


def auth_access_http_error(exc: AuthService.AccessDenied) -> HTTPException:
    status_code = (
        429 if exc.code in {"quota_exhausted", "concurrency_exceeded", "image_policy_cooldown"}
        else 503 if exc.code == "auth_unavailable"
        else 403
    )
    detail = {"error": exc.message, "code": exc.code}
    headers = None
    if exc.code == "image_policy_cooldown":
        detail.update({"retry_after": exc.retry_after, "blocked_until": exc.blocked_until})
        headers = {"Retry-After": str(exc.retry_after)}
    return HTTPException(status_code=status_code, detail=detail, headers=headers)


def require_auth_key(authorization: str | None) -> None:
    require_identity(authorization)


def require_admin(authorization: str | None) -> dict[str, object]:
    identity = require_identity(authorization)
    if identity.get("role") != "admin":
        raise HTTPException(status_code=403, detail={"error": "需要管理员权限才能执行这个操作"})
    return identity


def resolve_image_base_url(request: Request) -> str:
    return config.base_url or f"{request.url.scheme}://{request.headers.get('host', request.url.netloc)}"


def sanitize_cpa_pool(pool: dict | None) -> dict | None:
    if not isinstance(pool, dict):
        return None
    return {key: value for key, value in pool.items() if key != "secret_key"}


def sanitize_cpa_pools(pools: list[dict]) -> list[dict]:
    return [sanitized for pool in pools if (sanitized := sanitize_cpa_pool(pool)) is not None]


def sanitize_sub2api_server(server: dict | None) -> dict | None:
    if not isinstance(server, dict):
        return None
    sanitized = {key: value for key, value in server.items() if key not in {"password", "api_key"}}
    sanitized["has_api_key"] = bool(str(server.get("api_key") or "").strip())
    return sanitized


def sanitize_sub2api_servers(servers: list[dict]) -> list[dict]:
    return [sanitized for server in servers if (sanitized := sanitize_sub2api_server(server)) is not None]


def start_account_lifecycle_watcher(stop_event: Event) -> Thread:
    def worker() -> None:
        while not stop_event.is_set():
            try:
                pending_auth = account_service.list_pending_auth_verification_tokens()
                if pending_auth:
                    account_service.resume_pending_auth_verifications()
                expiring_tokens = account_service.list_expiring_access_tokens()
                if expiring_tokens:
                    print(
                        "[account-watcher] renewing "
                        f"{len(expiring_tokens)} expiring access tokens"
                    )
                    result = account_service.renew_expiring_access_tokens(expiring_tokens)
                    if result.get("errors"):
                        print(f"[account-watcher] renewal errors: {result['errors']}")

                limited_tokens = account_service.list_limited_tokens()
                normal_tokens = account_service.list_normal_tokens()
                if limited_tokens:
                    print(
                        "[account-watcher] syncing "
                        f"{len(limited_tokens)} limited accounts "
                        f"(skipping {len(normal_tokens)} healthy accounts, "
                        f"recovering {len(pending_auth)} pending auth accounts)"
                    )
                    account_service.sync_accounts_and_quota(limited_tokens)
            except Exception as exc:
                print(f"[account-watcher] fail {exc}")
            stop_event.wait(config.refresh_account_interval_minute * 60)

    thread = Thread(target=worker, name="account-lifecycle-watcher", daemon=True)
    thread.start()
    return thread


def start_limited_account_watcher(stop_event: Event) -> Thread:
    """Compatibility alias for integrations importing the old watcher name."""
    return start_account_lifecycle_watcher(stop_event)


def resolve_web_asset(requested_path: str) -> Path | None:
    if not WEB_DIST_DIR.exists():
        return None
    clean_path = requested_path.strip("/")
    base_dir = WEB_DIST_DIR.resolve()
    candidates = [base_dir / "index.html"] if not clean_path else [
        base_dir / Path(clean_path),
        base_dir / clean_path / "index.html",
        base_dir / f"{clean_path}.html",
    ]
    for candidate in candidates:
        try:
            candidate.resolve().relative_to(base_dir)
        except ValueError:
            continue
        if candidate.is_file():
            return candidate
    return None
