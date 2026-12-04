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

export const modelsApi = {
  catalog: () => apiClient.get<never, ModelCatalogResponse>('/api/model-catalog'),
}
