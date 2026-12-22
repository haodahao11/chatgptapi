from __future__ import annotations

from typing import Literal

from pydantic import Field, field_validator, model_validator

from contracts.settings import (
    ImageStoragePatch, ImageStorageTargetCreateRequest, ProxyRuntimeClearancePatch,
    ProxyRuntimePatch, SettingsPatch, _StrictModel,
)
from contracts.proxy import ProxyGroupPatch, ProxyNodeInput


class BackupImageStorage(ImageStoragePatch):
    r2_account_id: str = ""
    r2_access_key_id: str = ""
    r2_secret_access_key: str = ""
    r2_bucket: str = ""
    r2_prefix: str = "images"
    r2_public_base_url: str = ""


class BackupClearance(ProxyRuntimeClearancePatch):
    browser: str = "chrome"


class BackupProxyRuntime(ProxyRuntimePatch):
    reset_session_status_codes: list[int] = Field(default_factory=lambda: [403])
    clearance: BackupClearance = Field(default_factory=BackupClearance)


class BackupModelCatalog(_StrictModel):
    enabled_chat_models: list[str] = Field(default_factory=list, max_length=500)
    enabled_image_models: list[str] = Field(default_factory=list, max_length=500)
    discovered_chat_models: list[str] = Field(default_factory=list, max_length=500)
    discovered_image_models: list[str] = Field(default_factory=list, max_length=500)

    @field_validator(
        "enabled_chat_models", "enabled_image_models",
        "discovered_chat_models", "discovered_image_models",
    )
    @classmethod
    def normalize_model_names(cls, value: list[str]) -> list[str]:
        models = list(dict.fromkeys(item.strip() for item in value if item.strip()))
        if any(len(model) > 128 for model in models):
            raise ValueError("模型名称长度不能超过 128 个字符")
        return models


class BackupSystemSettings(SettingsPatch):
    revision: str = "configuration-backup"
    image_storage: BackupImageStorage = Field(default_factory=BackupImageStorage)
    proxy_runtime: BackupProxyRuntime = Field(default_factory=BackupProxyRuntime)
    model_catalog: BackupModelCatalog = Field(default_factory=BackupModelCatalog)


class BackupStorageTarget(ImageStorageTargetCreateRequest):
    id: str = Field(pattern=r"^[a-z0-9][a-z0-9_-]{0,63}$")
    signed_url_expiry_minutes: int = Field(default=60, ge=1, le=10080)


class BackupRemoteConnection(_StrictModel):
    id: str = Field(min_length=1, max_length=128)
    name: str = Field(default="", max_length=512)
    base_url: str = Field(default="", max_length=2048)


class BackupCPAPool(BackupRemoteConnection):
    secret_key: str = Field(default="", max_length=8192)


class BackupSub2APIServer(BackupRemoteConnection):
    email: str = Field(default="", max_length=512)
    password: str = Field(default="", max_length=8192)
    api_key: str = Field(default="", max_length=8192)
    group_id: str = Field(default="", max_length=128)


class BackupRemoteImport(_StrictModel):
    cpa: list[BackupCPAPool] = Field(default_factory=list, max_length=1000)
    sub2api: list[BackupSub2APIServer] = Field(default_factory=list, max_length=1000)


class BackupPromptSource(_StrictModel):
    id: str = Field(pattern=r"^[a-z0-9-]+$", max_length=128)
    enabled: bool = True
    sort_order: int = Field(default=0, ge=0)


class BackupAccountGroup(_StrictModel):
    id: str = Field(min_length=1, max_length=128)
    name: str = Field(min_length=1, max_length=512)
    priority: int = Field(default=2, ge=1, le=10000)
    enabled: bool = True
    proxy: str = ""
    proxy_group_id: str = ""
    notes: str = ""


class BackupProxyGroup(ProxyGroupPatch):
    id: str = Field(min_length=1, max_length=64)
    name: str = ""
    strategy: Literal["request_random", "time_window", "round_robin"] = "request_random"
    rotation_interval_minutes: float = Field(default=0, ge=0, le=1440)
    enabled: bool = True
    notes: str = ""
    nodes: list[ProxyNodeInput] = Field(max_length=10000)


class BackupProxyConfiguration(_StrictModel):
    proxy: str = ""
    fallback_proxy: str = ""
    proxy_groups: list[BackupProxyGroup] = Field(default_factory=list, max_length=1000)


class ConfigurationBackupContents(_StrictModel):
    system_settings: BackupSystemSettings
    image_storage_targets: list[BackupStorageTarget] = Field(max_length=1000)
    remote_import: BackupRemoteImport
    prompt_sources: list[BackupPromptSource] = Field(max_length=1000)
    proxy_configuration: BackupProxyConfiguration
    account_groups: list[BackupAccountGroup] = Field(max_length=1000)

    @model_validator(mode="after")
    def unique_ids(self) -> "ConfigurationBackupContents":
        for items in (
            self.image_storage_targets, self.remote_import.cpa, self.remote_import.sub2api,
            self.prompt_sources, self.proxy_configuration.proxy_groups, self.account_groups,
            self.system_settings.image_storage.cfbed_endpoints,
        ):
            ids = [item.id for item in items]
            if len(ids) != len(set(ids)):
                raise ValueError("备份中存在重复配置标识")
        return self


class ConfigurationBackup(_StrictModel):
    format: Literal["chatgpt2api-system-settings"]
    version: Literal[1]
    generated_at: str
    app_version: str
    configuration: ConfigurationBackupContents
