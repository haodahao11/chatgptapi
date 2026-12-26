import { computed, ref } from 'vue'
import { modelsApi } from '@/api/models'
import type { ModelCatalogResponse } from '@/api/models'

const sharedCatalog = ref<ModelCatalogResponse | null>(null)
const loadError = ref<Error | null>(null)
const isLoading = ref(false)

const MODEL_CATALOG_TTL_MS = 5 * 60_000
let hasAuthoritativeCatalog = false
let catalogGeneration = 0
let loadedAt = 0
let inflight: {
  generation: number
  promise: Promise<ModelCatalogResponse | null>
} | null = null

function validateCatalog(payload: ModelCatalogResponse | null | undefined): ModelCatalogResponse {
  if (
    !payload
    || payload.object !== 'model_catalog'
    || payload.schema_version !== 1
    || !Array.isArray(payload.chat_models)
    || !Array.isArray(payload.image_models)
    || !Array.isArray(payload.all_models)
    || !payload.defaults
    || !payload.capabilities
    || !Array.isArray(payload.capabilities.image_resolution_tiers)
    || payload.capabilities.image_resolution_tiers.some((tier) => tier !== '2K' && tier !== '4K')
    || !Number.isInteger(payload.capabilities.image_max_n)
    || payload.capabilities.image_max_n < 1
    || payload.capabilities.image_max_n > 99
    || !payload.capabilities.image_output_formats
    || typeof payload.capabilities.image_output_formats !== 'object'
    || Array.isArray(payload.capabilities.image_output_formats)
    || !payload.source
  ) {
    throw new Error('模型目录响应无效')
  }
  const formatsByModel = payload.capabilities.image_output_formats
  if (
    Object.keys(formatsByModel).length !== payload.image_models.length
    || payload.image_models.some((model) => {
      const formats = Object.hasOwn(formatsByModel, model) ? formatsByModel[model] : undefined
      return !Array.isArray(formats)
        || !formats.length
        || formats.some((item) => (
          !item
          || typeof item.value !== 'string'
          || !item.value.trim()
          || item.value !== item.value.trim().toLowerCase()
          || typeof item.label !== 'string'
          || !item.label.trim()
          || typeof item.supports_edit !== 'boolean'
          || typeof item.supports_stream !== 'boolean'
        ))
        || new Set(formats.map((item) => item.value)).size !== formats.length
    })
  ) {
    throw new Error('模型目录缺少有效的图片格式能力')
  }
  return payload
}

export function useModelCatalog() {
  const chatModels = computed(() => sharedCatalog.value?.chat_models || [])
  const imageModels = computed(() => sharedCatalog.value?.image_models || [])

  return {
    catalog: sharedCatalog,
    chatModels,
    imageModels,
    isLoading,
    loadError,
    loadModelCatalog,
  }
}

export async function loadModelCatalog(force = false) {
  if (force) invalidateModelCatalog()
  if (
    hasAuthoritativeCatalog
    && Date.now() - loadedAt < MODEL_CATALOG_TTL_MS
  ) return sharedCatalog.value
  if (inflight?.generation === catalogGeneration) return inflight.promise

  const generation = catalogGeneration
  isLoading.value = true
  const request = (async () => {
    try {
      const catalog = validateCatalog(await modelsApi.catalog())
      if (generation === catalogGeneration) {
        sharedCatalog.value = catalog
        loadError.value = null
        hasAuthoritativeCatalog = true
        loadedAt = Date.now()
      }
      return generation === catalogGeneration ? catalog : sharedCatalog.value
    } catch (error) {
      if (generation === catalogGeneration) {
        loadError.value = error instanceof Error ? error : new Error('Failed to load model catalog')
        hasAuthoritativeCatalog = false
        console.error('Failed to load model catalog:', error)
      }
      return sharedCatalog.value
    }
  })()
  inflight = { generation, promise: request }

  try {
    return await request
  } finally {
    if (inflight?.promise === request) {
      isLoading.value = false
      inflight = null
    }
  }
}

export function invalidateModelCatalog() {
  catalogGeneration += 1
  hasAuthoritativeCatalog = false
  loadedAt = 0
  loadError.value = null
}
