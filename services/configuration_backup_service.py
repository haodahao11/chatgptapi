from __future__ import annotations

import copy
import json
from datetime import datetime, timezone
from typing import Any, get_args, get_origin

from pydantic import BaseModel

from contracts.configuration_backup import ConfigurationBackup, BackupSystemSettings
from contracts.settings import SettingsMutationResult
from services.config import (
    config, _normalize_genbox_push_settings, _normalize_image_storage_settings,
    _normalize_proxy_runtime_settings, _normalize_third_party_apps_settings,
    _validate_genbox_push_settings, _validate_image_storage_settings,
)
from services.proxy_management_service import ProxyManagementService, normalize_proxy_node_url
from services.prompt_library_service import prompt_library_service
from services.settings_management_service import _deep_merge, _path_value, settings_management_service
from services.storage.configuration_backup_repository import ConfigurationBackupRepository
from services.storage.image_storage_target_repository import ImageStorageTargetRepository


MAX_CONFIGURATION_BACKUP_BYTES = 2 * 1024 * 1024


class ConfigurationRestoreRefreshError(RuntimeError):
    """事务已提交；仅运行配置刷新失败，调用方不得提示重新导入。"""

    def __init__(self, stage: str) -> None:
        self.stage = stage
        super().__init__("配置已保存，但运行配置刷新失败；请检查服务日志并重启服务，不要重复导入")


def _pick_fields(model: type[BaseModel], source: dict[str, Any]) -> dict[str, Any]:
    """按配置契约白名单投影，排除运行状态和接口中的脱敏标记。"""
    result: dict[str, Any] = {}
    for key, field in model.model_fields.items():
        if key not in source or key == "revision":
            continue
        value = source[key]
        annotation = field.annotation
        if isinstance(annotation, type) and issubclass(annotation, BaseModel) and isinstance(value, dict):
            value = _pick_fields(annotation, value)
        elif get_origin(annotation) is list:
            item_type = get_args(annotation)[0]
            if isinstance(item_type, type) and issubclass(item_type, BaseModel) and isinstance(value, list):
                value = [_pick_fields(item_type, item) for item in value]
        result[key] = copy.deepcopy(value)
    return result


class ConfigurationBackupService:
    """管理员手动导出和恢复配置，不启动后台任务或访问远程服务。"""

    def __init__(self) -> None:
        self.repository = ConfigurationBackupRepository()

    def export(self) -> bytes:
        snapshot = self.repository.snapshot()
        stored = snapshot["system_settings"]
        if "image_storage" in stored:
            stored["image_storage"] = _normalize_image_storage_settings(stored["image_storage"])
        snapshot["system_settings"] = _pick_fields(
            BackupSystemSettings, settings_management_service.configuration_backup_values(stored),
        )
        # 节点的测速、健康状态，以及分组的引用计数不属于可恢复配置。
        proxy = snapshot["proxy_configuration"]
        snapshot["proxy_configuration"] = {
            key: proxy[key] for key in ("proxy", "fallback_proxy") if key in proxy
        }
        snapshot["proxy_configuration"]["proxy_groups"] = [
            {
                **{key: item[key] for key in (
                    "id", "name", "strategy", "rotation_interval_minutes", "enabled", "notes",
                ) if key in item},
                "nodes": [
                    {key: node[key] for key in ("id", "name", "url", "enabled", "image_concurrency_limit", "notes") if key in node}
                    for node in item.get("nodes", [])
                ],
            }
            for item in proxy.get("proxy_groups", [])
        ]
        snapshot["account_groups"] = [
            {key: item[key] for key in ("id", "name", "priority", "enabled", "proxy", "proxy_group_id", "notes") if key in item}
            for item in config.normalize_account_groups(snapshot["account_groups"])
        ]
        backup = ConfigurationBackup.model_validate({
            "format": "chatgpt2api-system-settings",
            "version": 1,
            "generated_at": datetime.now(timezone.utc).isoformat(),
            "app_version": config.app_version,
            "configuration": snapshot,
        })
        payload = backup.model_dump(mode="json", exclude_unset=True)
        encoded = json.dumps(payload, ensure_ascii=False, indent=2, allow_nan=False).encode("utf-8")
        if len(encoded) > MAX_CONFIGURATION_BACKUP_BYTES:
            raise ValueError("系统设置备份超过 2 MB，请先减少无用配置")
        return encoded

    @staticmethod
    def _prepare_settings(current: dict[str, Any], incoming: dict[str, Any]) -> dict[str, Any]:
        merged = _deep_merge(current, incoming)
        if "image_storage" in incoming:
            storage = merged["image_storage"]
            if "cfbed_endpoints" in incoming["image_storage"]:
                storage["cfbed_endpoints"] = ConfigurationBackupRepository._merge_items(
                    [item for item in current.get("image_storage", {}).get("cfbed_endpoints", [])
                     if item.get("api_url") or item.get("password")],
                    incoming["image_storage"]["cfbed_endpoints"],
                )
            storage = _normalize_image_storage_settings(storage)
            _validate_image_storage_settings(storage)
            merged["image_storage"] = storage
        if "genbox_push" in incoming:
            push = _normalize_genbox_push_settings(merged["genbox_push"])
            _validate_genbox_push_settings(push)
            merged["genbox_push"] = push
        if "proxy_runtime" in incoming:
            merged["proxy_runtime"] = _normalize_proxy_runtime_settings(merged["proxy_runtime"])
        if "third_party_apps" in incoming:
            merged["third_party_apps"] = _normalize_third_party_apps_settings(merged["third_party_apps"])
        return merged

    @staticmethod
    def _validate_references(proxy: dict[str, Any], groups: list[dict[str, Any]]) -> None:
        ids = {str(item["id"]) for item in proxy.get("proxy_groups", [])}
        references = [proxy.get("proxy", ""), proxy.get("fallback_proxy", "")]
        references.extend(item.get("proxy") or ("group:" + item["proxy_group_id"] if item.get("proxy_group_id") else "") for item in groups)
        for value in references:
            if not value or value in {"direct", "global"}:
                continue
            if value.startswith("group:"):
                if value.split(":", 1)[1] not in ids:
                    raise ValueError("备份引用的代理分组不存在")
            else:
                normalize_proxy_node_url(value)

    def restore(self, payload: bytes) -> SettingsMutationResult:
        backup = ConfigurationBackup.model_validate_json(payload)
        configuration = backup.configuration.model_dump(mode="python", exclude_unset=True)
        configuration["system_settings"].pop("revision", None)
        # 列表对象采用完整默认字段，空列表则保留目标环境的连接。
        configuration["remote_import"] = backup.configuration.remote_import.model_dump(mode="python")
        configuration["image_storage_targets"] = [
            {key: getattr(normalized, key) for key in type(item).model_fields}
            for item in backup.configuration.image_storage_targets
            for normalized in [ImageStorageTargetRepository._normalize(item.model_dump(mode="python"))]
        ]
        configuration["prompt_sources"] = [item.model_dump(mode="python") for item in backup.configuration.prompt_sources]
        configuration["account_groups"] = [item.model_dump(mode="python") for item in backup.configuration.account_groups]
        proxy = configuration["proxy_configuration"]
        proxy["proxy_groups"] = []
        for item in backup.configuration.proxy_configuration.proxy_groups:
            group = item.model_dump(mode="python", exclude={"create_only"})
            if group.get("nodes") is None:
                raise ValueError("代理分组备份缺少节点列表")
            group["nodes"] = ProxyManagementService._storage_nodes(group["nodes"])
            if not group["nodes"]:
                raise ValueError("代理分组必须包含节点")
            proxy["proxy_groups"].append(group)
        before, after = self.repository.restore(configuration, self._prepare_settings, self._validate_references)
        stage = "configuration_reload"
        try:
            config.reload_if_changed(force=True)
            stage = "prompt_configuration_reload"
            prompt_library_service.reload_configuration()
            stage = "settings_projection"
            view = settings_management_service.view()
            previous_values = settings_management_service.configuration_backup_values(before)
            restored_values = settings_management_service.configuration_backup_values(after)
            changed_fields = [
                path for path in view.fields
                if _path_value(previous_values, path.split(".")) != _path_value(restored_values, path.split("."))
            ]
            return SettingsMutationResult(
                **view.model_dump(mode="python"),
                changed_fields=changed_fields,
                restart_required=any(view.fields[path].restart_required for path in changed_fields),
            )
        except Exception as exc:
            raise ConfigurationRestoreRefreshError(stage) from exc


configuration_backup_service = ConfigurationBackupService()
