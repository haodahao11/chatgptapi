from __future__ import annotations

from typing import Any

from contracts.models import (
    UpstreamModelAccountScope,
    UpstreamModelManagementView,
    UpstreamModelTestResult,
)
from services.account_service import account_service
from services.config import config
from services.model_catalog_service import get_model_catalog
from utils.helper import IMAGE_MODELS


_SOURCE_LABELS = {"web": "Web", "codex": "Codex"}
_PLAN_LABELS = {
    "free": "Free",
    "plus": "Plus",
    "pro": "Pro",
    "prolite": "ProLite",
    "team": "Team",
    "enterprise": "Enterprise",
    "unknown": "未知",
}


def _account_scope(account: dict[str, Any]) -> tuple[str, str]:
    source = account_service._normalize_source_type(account.get("source_type"))
    raw_plan = str(account.get("type") or "").strip()
    plan = account_service._normalize_account_type(raw_plan) or raw_plan or "unknown"
    return source, plan


def _is_image_model(model: str) -> bool:
    return model in IMAGE_MODELS or model.startswith("gpt-image-")


def _model_list(value: object) -> list[str]:
    if not isinstance(value, list):
        return []
    return list(dict.fromkeys(item.strip() for item in value if isinstance(item, str) and item.strip()))


class UpstreamModelManagementService:
    """管理员手动发现上游模型并维护站内可用模型清单。"""

    def view(self) -> UpstreamModelManagementView:
        scopes: dict[tuple[str, str], UpstreamModelAccountScope] = {}
        for account in account_service.list_accounts():
            token = str(account.get("access_token") or "").strip()
            if not token:
                continue
            source, plan = _account_scope(account)
            key = (source, plan)
            scopes[key] = UpstreamModelAccountScope(
                source=source,
                source_label=_SOURCE_LABELS[source],
                plan=plan,
                plan_label=_PLAN_LABELS.get(plan.lower(), plan),
            )

        catalog = get_model_catalog()
        settings = config.get()
        raw_model_catalog = settings.get("model_catalog")
        stored_catalog = raw_model_catalog if isinstance(raw_model_catalog, dict) else {}
        known_chat = list(dict.fromkeys([
            *catalog.chat_models,
            *_model_list(stored_catalog.get("discovered_chat_models")),
        ]))
        known_image = list(dict.fromkeys([
            *catalog.image_models,
            *_model_list(stored_catalog.get("discovered_image_models")),
        ]))
        return UpstreamModelManagementView(
            scopes=tuple(scopes[key] for key in sorted(scopes)),
            enabled_chat_models=catalog.chat_models,
            enabled_image_models=catalog.image_models,
            known_chat_models=tuple(known_chat),
            known_image_models=tuple(known_image),
        )

    def fetch(self, source: str, plan: str) -> UpstreamModelTestResult:
        normalized_source = account_service._normalize_source_type(source)
        normalized_plan = account_service._normalize_account_type(plan) or str(plan or "").strip() or "unknown"
        accounts = [
            account
            for account in account_service.list_accounts()
            if str(account.get("access_token") or "").strip()
            and account_service._is_account_selectable(account, allow_limited=True)
            and _account_scope(account)[0] == normalized_source
            and _account_scope(account)[1].casefold() == normalized_plan.casefold()
        ]
        accounts.sort(key=lambda account: str(account.get("management_id") or ""))
        if not accounts:
            raise ValueError("所选来源 / 套餐没有可用账号")

        from services.openai_backend_api import OpenAIBackendAPI

        with OpenAIBackendAPI(access_token=str(accounts[0]["access_token"])) as backend:
            upstream = backend.list_models()

        models = list(dict.fromkeys(
            str(item.get("id") or "").strip()
            for item in upstream.get("data", [])
            if isinstance(item, dict) and str(item.get("id") or "").strip()
        ))
        if not models:
            raise ValueError("上游没有返回模型")
        image_models = [model for model in models if _is_image_model(model)]
        chat_models = [model for model in models if not _is_image_model(model)]
        return UpstreamModelTestResult(
            chat_models=tuple(chat_models),
            image_models=tuple(image_models),
        )

    def save(
        self,
        chat_models: list[str],
        image_models: list[str],
        discovered_chat_models: list[str],
        discovered_image_models: list[str],
    ) -> UpstreamModelManagementView:
        normalized_chat = list(dict.fromkeys(item.strip() for item in chat_models if item.strip()))
        normalized_image = list(dict.fromkeys(item.strip() for item in image_models if item.strip()))
        if not normalized_chat or not normalized_image:
            raise ValueError("对话模型和生图模型都必须至少启用一个")

        with config.mutation_lock:
            current = config.get()
            current_catalog = current.get("model_catalog")
            merged_catalog = dict(current_catalog) if isinstance(current_catalog, dict) else {}
            merged_catalog["discovered_chat_models"] = list(dict.fromkeys([
                *_model_list(merged_catalog.get("discovered_chat_models")),
                *_model_list(merged_catalog.get("chat_models")),
                *_model_list(merged_catalog.get("enabled_chat_models")),
                *discovered_chat_models,
                *normalized_chat,
            ]))
            merged_catalog["discovered_image_models"] = list(dict.fromkeys([
                *_model_list(merged_catalog.get("discovered_image_models")),
                *_model_list(merged_catalog.get("image_api_models")),
                *_model_list(merged_catalog.get("enabled_image_models")),
                *discovered_image_models,
                *normalized_image,
            ]))
            merged_catalog["enabled_chat_models"] = normalized_chat
            merged_catalog["enabled_image_models"] = normalized_image
            config.update({"model_catalog": merged_catalog})
        return self.view()


upstream_model_management_service = UpstreamModelManagementService()
