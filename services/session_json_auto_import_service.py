from __future__ import annotations

import copy
import json
import threading
import urllib.request
from datetime import datetime, timezone
from typing import Any
from urllib.parse import urlencode, urlsplit

from services.account_service import account_service
from services.config import config
from services.log_service import LOG_TYPE_ACCOUNT, log_service
from utils.diagnostics import sanitize_diagnostic_text
from utils.log import logger


_DEFAULT_POOL_API_BASE_URL = "http://127.0.0.1:5000"
_POOL_API_TIMEOUT_SECONDS = 10
_POOL_API_MAX_RESPONSE_BYTES = 5 * 1024 * 1024
_CREDENTIAL_CONTAINER_KEYS = ("credentials", "credential", "tokens", "auth")


class _NoRedirectHandler(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def _now_iso() -> str:
    return datetime.now(timezone.utc).isoformat()


def _text(value: object) -> str:
    return str(value or "").strip()


def _normalize_session_account(value: object) -> dict[str, Any] | None:
    if not isinstance(value, dict):
        return None
    sources = [value]
    for key in _CREDENTIAL_CONTAINER_KEYS:
        nested = value.get(key)
        if isinstance(nested, dict):
            sources.append(nested)

    def credential(keys: tuple[str, ...]) -> str:
        for source in sources:
            for key in keys:
                candidate = _text(source.get(key))
                if candidate:
                    return candidate
        return ""

    access_token = credential(("access_token", "accessToken", "token"))
    if not access_token:
        return None
    payload = dict(value)
    payload.pop("accessToken", None)
    payload.pop("refreshToken", None)
    payload.pop("idToken", None)
    payload["access_token"] = access_token
    refresh_token = credential(("refresh_token", "refreshToken"))
    id_token = credential(("id_token", "idToken"))
    if refresh_token:
        payload["refresh_token"] = refresh_token
    if id_token:
        payload["id_token"] = id_token
    payload["source_type"] = _text(payload.get("source_type")) or "web"
    return payload


def _validate_pool_api_base_url(base_url: str = "") -> str:
    settings = config.get_session_json_auto_import_settings()
    candidate = str(base_url or settings.get("base_url") or _DEFAULT_POOL_API_BASE_URL).strip().rstrip("/")
    parsed = urlsplit(candidate)
    if parsed.scheme not in {"http", "https"} or parsed.hostname not in {"127.0.0.1", "localhost", "::1"}:
        raise RuntimeError("Session JSON 账号池 API 必须使用本机 HTTP 地址")
    if parsed.path not in {"", "/"} or parsed.query or parsed.fragment:
        raise RuntimeError("Session JSON 账号池 API 地址不能包含路径或参数")
    return candidate


def _fetch_pool_accounts(limit: int) -> list[dict[str, Any]]:
    base_url = _validate_pool_api_base_url()
    url = f"{base_url}/api/pool/accounts?{urlencode({'limit': max(1, int(limit))})}"
    request = urllib.request.Request(
        url,
        headers={
            "Accept": "application/json",
            "User-Agent": "chatgpt2api-session-auto-import/1.0",
        },
        method="GET",
    )
    opener = urllib.request.build_opener(
        urllib.request.ProxyHandler({}),
        _NoRedirectHandler(),
    )
    with opener.open(request, timeout=_POOL_API_TIMEOUT_SECONDS) as response:
        status_code = int(getattr(response, "status", 0) or response.getcode() or 0)
        if status_code != 200:
            raise RuntimeError(f"Session JSON 账号池 API 返回 HTTP {status_code}")
        raw = response.read(_POOL_API_MAX_RESPONSE_BYTES + 1)
    if len(raw) > _POOL_API_MAX_RESPONSE_BYTES:
        raise RuntimeError("Session JSON 账号池 API 响应超过大小限制")
    try:
        payload = json.loads(raw.decode("utf-8-sig"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise RuntimeError("Session JSON 账号池 API 返回的不是有效 JSON") from exc
    if not isinstance(payload, dict) or payload.get("ok") is not True:
        raise RuntimeError("Session JSON 账号池 API 返回 ok=false")
    accounts = payload.get("accounts")
    if not isinstance(accounts, list):
        raise RuntimeError("Session JSON 账号池 API 响应缺少 accounts 数组")
    return [item for item in accounts if isinstance(item, dict)]


class SessionJsonAutoImportService:
    def __init__(self) -> None:
        self._lock = threading.RLock()
        self._stop_event = threading.Event()
        self._wake_event = threading.Event()
        self._thread: threading.Thread | None = None
        self._running = False
        self._last_run: dict[str, Any] | None = None

    def start(self) -> None:
        with self._lock:
            if self._thread is not None and self._thread.is_alive():
                return
            self._stop_event.clear()
            self._wake_event.clear()
            self._thread = threading.Thread(
                target=self._run,
                name="session-json-auto-import",
                daemon=True,
            )
            self._thread.start()

    def stop(self) -> None:
        with self._lock:
            thread = self._thread
            self._thread = None
            self._stop_event.set()
            self._wake_event.set()
        if thread is not None:
            thread.join(timeout=2)

    def notify_settings_changed(self) -> None:
        self._wake_event.set()

    def status(self) -> dict[str, Any]:
        settings = config.get_session_json_auto_import_settings()
        with self._lock:
            return {
                **settings,
                "running": self._running,
                "last_run": copy.deepcopy(self._last_run),
            }

    def update_settings(self, payload: dict[str, object]) -> dict[str, Any]:
        current = config.get_session_json_auto_import_settings()
        next_settings = dict(current)
        for key in ("base_url", "enabled", "limit", "interval_seconds"):
            if key in payload:
                next_settings[key] = payload[key]
        if "base_url" in payload:
            _validate_pool_api_base_url(str(payload.get("base_url") or ""))
        config.update({"session_json_auto_import": next_settings})
        self.notify_settings_changed()
        return self.status()

    def run_once(self) -> dict[str, Any] | None:
        settings = config.get_session_json_auto_import_settings()
        if self._stop_event.is_set() or not bool(settings.get("enabled")):
            return None
        with self._lock:
            if self._running:
                return None
            self._running = True
        started_at = _now_iso()
        result: dict[str, Any] = {
            "started_at": started_at,
            "ended_at": "",
            "fetched": 0,
            "added": 0,
            "skipped": 0,
            "synced": 0,
            "failed": 0,
            "error": "",
        }
        sensitive_values: list[str] = []
        try:
            raw_accounts = _fetch_pool_accounts(int(settings["limit"]))
            payloads = [
                payload
                for item in raw_accounts
                if (payload := _normalize_session_account(item)) is not None
            ]
            if raw_accounts and not payloads:
                raise RuntimeError("Session JSON 账号池 API 返回的账号中没有 accessToken")
            sensitive_values = [str(item["access_token"]) for item in payloads]
            result["fetched"] = len(payloads)
            if payloads:
                add_result = account_service.add_account_items(payloads, return_items=False)
                result["added"] = max(0, int(add_result.get("added") or 0))
                result["skipped"] = max(0, int(add_result.get("skipped") or 0))
                active_tokens: list[str] = []
                for payload in payloads:
                    token = str(payload.get("access_token") or "").strip()
                    account = account_service.get_account(token) or {}
                    active_token = str(account.get("access_token") or token).strip()
                    if active_token:
                        active_tokens.append(active_token)
                active_tokens = list(dict.fromkeys(active_tokens))
                if active_tokens:
                    sync_result = account_service.sync_accounts_and_quota(
                        active_tokens,
                        remove_invalid=False,
                    )
                    result["synced"] = max(0, int(sync_result.get("synced") or 0))
                    errors = sync_result.get("errors") or []
                    if errors:
                        result["failed"] = len(errors)
                        result["error"] = sanitize_diagnostic_text(
                            errors[0],
                            sensitive_values=sensitive_values,
                            limit=500,
                        )
            if result["fetched"] or result["failed"]:
                try:
                    log_service.add(
                        LOG_TYPE_ACCOUNT,
                        "Session JSON 自动导入完成",
                        {
                            "fetched": result["fetched"],
                            "added": result["added"],
                            "skipped": result["skipped"],
                            "synced": result["synced"],
                            "failed": result["failed"],
                        },
                    )
                except Exception as log_error:
                    logger.warning({
                        "event": "session_json_auto_import_log_failed",
                        "error": sanitize_diagnostic_text(log_error, limit=300),
                    })
        except Exception as exc:
            result["failed"] = 1
            result["error"] = sanitize_diagnostic_text(
                exc,
                sensitive_values=sensitive_values,
                limit=500,
            )
            logger.error({
                "event": "session_json_auto_import_failed",
                "error": result["error"],
            })
        finally:
            result["ended_at"] = _now_iso()
            with self._lock:
                self._running = False
                self._last_run = result
        return result

    def _run(self) -> None:
        while not self._stop_event.is_set():
            try:
                settings = config.get_session_json_auto_import_settings()
                if not bool(settings.get("enabled")):
                    self._wake_event.wait(timeout=1.0)
                    self._wake_event.clear()
                    continue
                self.run_once()
                interval_seconds = max(1, int(settings.get("interval_seconds") or 300))
                self._wake_event.wait(timeout=interval_seconds)
                self._wake_event.clear()
            except Exception as exc:
                logger.error({
                    "event": "session_json_auto_import_loop_failed",
                    "error": sanitize_diagnostic_text(exc, limit=300),
                })
                self._wake_event.wait(timeout=5.0)
                self._wake_event.clear()


session_json_auto_import_service = SessionJsonAutoImportService()