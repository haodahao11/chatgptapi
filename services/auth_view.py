from __future__ import annotations

from collections.abc import Mapping

from contracts.auth import AuthCapabilities, AuthQuotaView, AuthSubject, AuthView


def _clean(value: object) -> str:
    return str(value or "").strip()


def build_auth_view(app_version: str, identity: Mapping[str, object] | None = None) -> AuthView:
    if identity is None:
        return AuthView(
            authenticated=False,
            version=app_version,
            subject=None,
            capabilities=AuthCapabilities(),
            home_route="/login",
        )

    raw_role = _clean(identity.get("role")).lower()
    role = raw_role if raw_role in {"admin", "user"} else "unknown"
    is_admin = role == "admin"
    subject_id = _clean(identity.get("id")) or "authenticated"
    subject_name = _clean(identity.get("name")) or subject_id

    quota = None
    if not is_admin:
        def _limit_remaining(kind: str) -> int:
            limit = int(identity.get(f"{kind}_limit") or 0)
            used = int(identity.get(f"{kind}_used") or 0)
            return max(0, limit - used) if limit > 0 else -1

        quota = AuthQuotaView(
            allow_chat=bool(identity.get("allow_chat", True)),
            allow_image=bool(identity.get("allow_image", True)),
            chat_remaining=_limit_remaining("chat"),
            image_remaining=_limit_remaining("image"),
            concurrency_limit=int(identity.get("concurrency_limit") or 0),
        )

    return AuthView(
        authenticated=True,
        version=app_version,
        subject=AuthSubject(id=subject_id, name=subject_name, role=role),
        capabilities=AuthCapabilities(admin_console=is_admin, studio=True),
        quota=quota,
        home_route="/" if is_admin else "/studio",
    )
