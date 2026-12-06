from __future__ import annotations

import copy
from contextlib import contextmanager
from typing import Any, Callable, Iterator

from services.storage.configuration_repository import (
    account_group_repository, proxy_configuration_repository, system_settings_repository,
)
from services.storage.image_storage_target_repository import image_storage_target_repository
from services.storage.prompt_library_repository import PromptLibraryRepository
from services.storage.remote_import_configuration_repository import RemoteImportConfigurationRepository


class ConfigurationBackupRepository:
    """只编排配置仓库的事务，不读取账号、Key、日志或图片内容。"""

    def __init__(self) -> None:
        self.settings = system_settings_repository
        self.groups = account_group_repository
        self.proxy = proxy_configuration_repository
        self.targets = image_storage_target_repository
        self.remote = RemoteImportConfigurationRepository()
        self.prompts = PromptLibraryRepository()

    @contextmanager
    def _transaction(self) -> Iterator[Any]:
        session = self.settings.Session()
        try:
            # SQLite 只开启一次写事务；PostgreSQL 复用各配置域原有的事务锁。
            self.settings._lock(session)
            if self.settings.engine.dialect.name == "postgresql":
                self.groups._lock(session)
                self.proxy._lock(session)
                self.remote._lock(session, "")
                self.prompts._lock(session)
            yield session
            session.commit()
        except Exception:
            session.rollback()
            raise
        finally:
            session.close()

    def snapshot(self) -> dict[str, Any]:
        with self._transaction() as session:
            return {
                "system_settings": self.settings.read_in_session(session),
                "account_groups": self.groups.read_in_session(session).get("items", []),
                "proxy_configuration": self.proxy.read_in_session(session),
                "image_storage_targets": self.targets.configuration_in_session(session),
                "remote_import": self.remote.configuration_in_session(session),
                "prompt_sources": self.prompts.configuration_in_session(session),
            }

    @staticmethod
    def _merge_items(current: object, incoming: list[dict[str, Any]]) -> list[dict[str, Any]]:
        items = copy.deepcopy(current) if isinstance(current, list) else []
        index = {str(item.get("id")): item for item in items}
        for item in incoming:
            existing = index.get(str(item["id"]))
            if existing is None:
                items.append(copy.deepcopy(item))
            else:
                existing.update(copy.deepcopy(item))
        return items

    def restore(
        self,
        configuration: dict[str, Any],
        prepare_settings: Callable[[dict[str, Any], dict[str, Any]], dict[str, Any]],
        validate_references: Callable[[dict[str, Any], list[dict[str, Any]]], None],
    ) -> tuple[dict[str, Any], dict[str, Any]]:
        with self._transaction() as session:
            current_settings = self.settings.read_in_session(session)
            settings = prepare_settings(current_settings, configuration["system_settings"])
            group_state = self.groups.read_in_session(session)
            groups = self._merge_items(group_state.get("items"), configuration["account_groups"])
            proxy = self.proxy.read_in_session(session)
            incoming_proxy = configuration["proxy_configuration"]
            proxy["proxy_groups"] = self._merge_items(proxy.get("proxy_groups"), incoming_proxy["proxy_groups"])
            for key in ("proxy", "fallback_proxy"):
                if key in incoming_proxy:
                    proxy[key] = incoming_proxy[key]
            validate_references(proxy, groups)
            self.settings.replace_in_session(session, settings)
            self.groups.replace_in_session(session, {**group_state, "items": groups})
            self.proxy.replace_in_session(session, proxy)
            self.targets.restore_in_session(session, configuration["image_storage_targets"])
            self.remote.restore_in_session(session, configuration["remote_import"])
            self.prompts.restore_in_session(session, configuration["prompt_sources"])
        return current_settings, settings
