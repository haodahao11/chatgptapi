from __future__ import annotations

from datetime import date
from typing import Literal

from pydantic import BaseModel, ConfigDict, Field, model_validator


AuthRole = Literal["admin", "user", "unknown"]
AuthHomeRoute = Literal["/login", "/", "/studio"]
USER_KEY_BACKUP_COLUMNS = (
    "key", "name", "created_at", "first_used_at", "status",
    "allow_chat", "allow_image", "chat_limit", "chat_used",
    "image_limit", "image_used", "concurrency_limit",
)


class _StrictModel(BaseModel):
    model_config = ConfigDict(extra="forbid")


class AuthSubject(_StrictModel):
    id: str
    name: str
    role: AuthRole


class AuthCapabilities(_StrictModel):
    admin_console: bool = False
    studio: bool = False


class AuthQuotaView(_StrictModel):
    allow_chat: bool = True
    allow_image: bool = True
    chat_remaining: int = -1
    image_remaining: int = -1
    concurrency_limit: int = 0


class AuthView(_StrictModel):
    schema_version: Literal[1] = 1
    authenticated: bool
    version: str
    subject: AuthSubject | None
    capabilities: AuthCapabilities = Field(default_factory=AuthCapabilities)
    quota: AuthQuotaView | None = None
    home_route: AuthHomeRoute

    @model_validator(mode="after")
    def validate_session_shape(self) -> "AuthView":
        if self.authenticated:
            if self.subject is None:
                raise ValueError("authenticated sessions require a subject")
            if self.home_route == "/login":
                raise ValueError("authenticated sessions require an authenticated home route")
        else:
            if self.subject is not None:
                raise ValueError("anonymous sessions must not expose a subject")
            if self.capabilities.admin_console or self.capabilities.studio:
                raise ValueError("anonymous sessions must not expose capabilities")
            if self.home_route != "/login":
                raise ValueError("anonymous sessions must use the login route")
        if self.capabilities.admin_console and self.subject and self.subject.role != "admin":
            raise ValueError("admin console capability requires the admin role")
        return self


class UserKeyCreateRequest(_StrictModel):
    name: str = ""
    count: int = Field(default=1, ge=1, le=100)
    allow_chat: bool = True
    allow_image: bool = True
    image_cooldown_enabled: bool = False
    chat_limit: int = Field(default=0, ge=0)
    image_limit: int = Field(default=0, ge=0)
    concurrency_limit: int = Field(default=0, ge=0, le=100)


class UserKeyUpdateRequest(_StrictModel):
    name: str | None = None
    enabled: bool | None = None
    key: str | None = None
    allow_chat: bool | None = None
    allow_image: bool | None = None
    image_cooldown_enabled: bool | None = None
    clear_image_cooldown: bool | None = None
    chat_limit: int | None = Field(default=None, ge=0)
    image_limit: int | None = Field(default=None, ge=0)
    concurrency_limit: int | None = Field(default=None, ge=0, le=100)


class UserKeyImportRequest(_StrictModel):
    content: str = Field(min_length=1, max_length=2_000_000)


class UserKeyConcurrencyView(_StrictModel):
    current: int | None = Field(default=None, ge=0)
    label: str
    tone: Literal["muted", "warning", "danger"]


class UserKeyImageCooldownView(_StrictModel):
    status: Literal["off", "monitoring", "cooling"]
    label: str
    tone: Literal["muted", "warning", "danger"]
    violations: int = 0
    blocked_until: str | None = None
    last_failure_code: str = ""
    last_failure_reason: str = ""
    last_request_id: str = ""
    triggered_at: str | None = None
    can_clear: bool = False


class UserKeyView(_StrictModel):
    id: str
    name: str
    role: Literal["admin", "user"]
    enabled: bool
    allow_chat: bool = True
    allow_image: bool = True
    image_cooldown_enabled: bool = False
    image_cooldown: UserKeyImageCooldownView | None = None
    chat_limit: int = 0
    image_limit: int = 0
    chat_used: int = 0
    image_used: int = 0
    concurrency_limit: int = 0
    concurrency: UserKeyConcurrencyView | None = None
    key_value: str | None = None
    created_at: str | None = None
    first_used_at: str | None = None
    status: Literal["normal", "invalid"] = "normal"

    @property
    def remaining_chat(self) -> int:
        return max(0, self.chat_limit - self.chat_used) if self.chat_limit > 0 else -1

    @property
    def remaining_image(self) -> int:
        return max(0, self.image_limit - self.image_used) if self.image_limit > 0 else -1

    @property
    def exhausted(self) -> bool:
        return self.status == "invalid"


class UserKeyListView(_StrictModel):
    items: list[UserKeyView] = Field(default_factory=list)


class UserKeyPageView(UserKeyListView):
    total: int
    page: int
    page_size: int
    total_chat_remaining: int
    total_image_remaining: int


class UserKeyFilter(_StrictModel):
    keyword: str = ""
    status: Literal["all", "normal", "invalid"] = "all"
    created_date: date | None = None
    timezone_offset_minutes: int = Field(default=0, ge=-840, le=840)


class UserKeyCreateResult(_StrictModel):
    items: list[UserKeyView]
    raw_keys: list[str]


class UserKeyUpdateResult(_StrictModel):
    item: UserKeyView


class UserKeyDeleteResult(_StrictModel):
    deleted_ids: list[str]


class UserKeyBatchUpdateRequest(_StrictModel):
    ids: list[str] = Field(default_factory=list)
    all: bool = False
    filter: UserKeyFilter | None = None
    excluded_ids: list[str] = Field(default_factory=list)
    updates: UserKeyUpdateRequest


class UserKeyBatchDeleteRequest(_StrictModel):
    ids: list[str] = Field(default_factory=list)
    all: bool = False
    filter: UserKeyFilter | None = None
    excluded_ids: list[str] = Field(default_factory=list)


class UserKeyBatchResult(_StrictModel):
    items: list[UserKeyView] = Field(default_factory=list)
    deleted_ids: list[str] = Field(default_factory=list)
