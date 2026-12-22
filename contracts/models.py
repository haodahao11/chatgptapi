from __future__ import annotations

from typing import Literal

from pydantic import BaseModel, ConfigDict, Field, field_validator, model_validator


ModelCatalogSourceKind = Literal["config", "accounts", "fallback"]


class _StrictModel(BaseModel):
    model_config = ConfigDict(extra="forbid", frozen=True)


class ModelCatalogDefaults(_StrictModel):
    chat_model: str = Field(min_length=1)
    image_model: str = Field(min_length=1)


class ImageOutputFormatCapability(_StrictModel):
    value: str = Field(min_length=1)
    label: str = Field(min_length=1)
    supports_edit: bool
    supports_stream: bool


class ModelCatalogCapabilities(_StrictModel):
    image_upscale: bool = False
    image_resolution_tiers: tuple[Literal["2K", "4K"], ...] = ()
    high_resolution_image_models: tuple[str, ...] = ()
    image_max_n: int = Field(default=4, ge=1, le=99)
    # 从统一格式能力派生的 GIF/SVG 模型名单。
    gif_image_models: tuple[str, ...] = ()
    image_output_formats: dict[str, tuple[ImageOutputFormatCapability, ...]]


class ModelCatalogSource(_StrictModel):
    chat: ModelCatalogSourceKind
    image: ModelCatalogSourceKind


class ModelCatalogView(_StrictModel):
    object: Literal["model_catalog"] = "model_catalog"
    schema_version: Literal[1] = 1
    generated_at: str = Field(min_length=1)
    revision: str = Field(min_length=1, max_length=64)
    chat_models: tuple[str, ...]
    image_models: tuple[str, ...]
    all_models: tuple[str, ...]
    defaults: ModelCatalogDefaults
    capabilities: ModelCatalogCapabilities
    source: ModelCatalogSource
    openai_models_endpoint: Literal["/v1/models"] = "/v1/models"

    @model_validator(mode="after")
    def validate_catalog(self) -> "ModelCatalogView":
        if not self.chat_models:
            raise ValueError("chat_models must not be empty")
        if not self.image_models:
            raise ValueError("image_models must not be empty")
        if len(self.chat_models) != len(set(self.chat_models)):
            raise ValueError("chat_models must be unique")
        if len(self.image_models) != len(set(self.image_models)):
            raise ValueError("image_models must be unique")

        expected_all = tuple(dict.fromkeys((*self.chat_models, *self.image_models)))
        if self.all_models != expected_all:
            raise ValueError("all_models must be the ordered union of chat_models and image_models")
        if self.defaults.chat_model not in self.chat_models:
            raise ValueError("default chat model must be listed in chat_models")
        if self.defaults.image_model not in self.image_models:
            raise ValueError("default image model must be listed in image_models")

        image_models = set(self.image_models)
        if set(self.capabilities.image_output_formats) != image_models:
            raise ValueError("图片格式能力必须覆盖目录中的全部图片模型")
        for formats in self.capabilities.image_output_formats.values():
            values = [item.value for item in formats]
            if not values or len(values) != len(set(values)):
                raise ValueError("图片输出格式不能为空或重复")
        if any(
            model not in image_models
            for model in self.capabilities.high_resolution_image_models
        ):
            raise ValueError("high resolution models must be listed in image_models")
        return self


class UpstreamModelAccountScope(_StrictModel):
    source: Literal["web", "codex"]
    source_label: str
    plan: str
    plan_label: str


class UpstreamModelManagementView(_StrictModel):
    scopes: tuple[UpstreamModelAccountScope, ...]
    enabled_chat_models: tuple[str, ...]
    enabled_image_models: tuple[str, ...]
    known_chat_models: tuple[str, ...]
    known_image_models: tuple[str, ...]


class UpstreamModelTestRequest(_StrictModel):
    source: Literal["web", "codex"]
    plan: str = Field(min_length=1, max_length=40)


class UpstreamModelTestResult(_StrictModel):
    chat_models: tuple[str, ...]
    image_models: tuple[str, ...]


class UpstreamModelSelectionRequest(_StrictModel):
    chat_models: list[str] = Field(min_length=1, max_length=500)
    image_models: list[str] = Field(min_length=1, max_length=500)
    discovered_chat_models: list[str] = Field(default_factory=list, max_length=500)
    discovered_image_models: list[str] = Field(default_factory=list, max_length=500)

    @field_validator("chat_models", "image_models", "discovered_chat_models", "discovered_image_models")
    @classmethod
    def normalize_models(cls, value: list[str]) -> list[str]:
        result = list(dict.fromkeys(item.strip() for item in value if item.strip()))
        if any(len(item) > 128 for item in result):
            raise ValueError("模型名称长度不能超过 128 个字符")
        return result

    @model_validator(mode="after")
    def require_enabled_models(self) -> "UpstreamModelSelectionRequest":
        if not self.chat_models or not self.image_models:
            raise ValueError("对话模型和生图模型都必须至少启用一个")
        return self
