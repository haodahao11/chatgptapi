import apiClient from './client'

export interface ImageOutputFormatCapability {
  value: string
  label: string
  supports_edit: boolean
  supports_stream: boolean
}

export interface ModelCatalogResponse {
  object: 'model_catalog'
  schema_version: 1
  generated_at: string
  revision: string
  chat_models: string[]
  image_models: string[]
  all_models: string[]
  defaults: {
    chat_model: string
    image_model: string
  }
  capabilities: {
    image_upscale: boolean
    image_resolution_tiers: Array<'2K' | '4K'>
    high_resolution_image_models: string[]
    /** 后端配置的图片请求数量上限，缺省 4 */
    image_max_n: number
    /** 保留旧能力字段，格式选项统一使用 image_output_formats。 */
    gif_image_models?: string[]
    image_output_formats: Record<string, ImageOutputFormatCapability[]>
  }
  source: {
    chat: 'config' | 'accounts' | 'fallback'
    image: 'config' | 'accounts' | 'fallback'
  }
  openai_models_endpoint: '/v1/models'
}

export interface UpstreamModelScope {
  source: 'web' | 'codex'
  source_label: string
  plan: string
  plan_label: string
}

export interface UpstreamModelManagementView {
  scopes: UpstreamModelScope[]
  enabled_chat_models: string[]
  enabled_image_models: string[]
  known_chat_models: string[]
  known_image_models: string[]
}

export interface UpstreamModelTestResult {
  chat_models: string[]
  image_models: string[]
}

export interface UpstreamModelSelection {
  chat_models: string[]
  image_models: string[]
  discovered_chat_models: string[]
  discovered_image_models: string[]
}

export const modelsApi = {
  catalog: () => apiClient.get<never, ModelCatalogResponse>('/api/model-catalog'),
  management: () => apiClient.get<never, UpstreamModelManagementView>('/api/model-catalog/management'),
  testUpstream: (source: UpstreamModelScope['source'], plan: string) =>
    apiClient.post<{ source: UpstreamModelScope['source']; plan: string }, UpstreamModelTestResult>(
      '/api/model-catalog/management/test',
      { source, plan },
    ),
  saveManagement: (payload: UpstreamModelSelection) =>
    apiClient.put<UpstreamModelSelection, UpstreamModelManagementView>(
      '/api/model-catalog/management',
      payload,
    ),
}
