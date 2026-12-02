import { computed, reactive, watch, type Ref } from 'vue'
import {
  DEFAULT_IMAGE_MODEL,
  DEFAULT_IMAGE_OUTPUT_FORMAT,
  DEFAULT_IMAGE_QUALITY,
  DEFAULT_IMAGE_SIZE,
  IMAGE_MODEL_PRESETS,
  isImageSizeSupportedByModel,
  normalizeImageCount,
  normalizeImageOutputFormat,
  resolveImageOutputFormat,
  supportsImageOutputFormat,
} from '@/api/imageTasks'
import { useModelCatalog } from '@/composables/useModelCatalog'
import {
  getStringPreference,
  preferenceKeys,
  setStringPreference,
} from '@/lib/preferences'
import type { StudioImageForm } from '@/components/studio/types'

export function useStudioModelFormRuntime(hasReferences: Readonly<Ref<boolean>>) {
  const { catalog, imageModels, loadModelCatalog } = useModelCatalog()
  const imageForm = reactive<StudioImageForm>({
    model: getStringPreference(preferenceKeys.studioImageModel, DEFAULT_IMAGE_MODEL) || DEFAULT_IMAGE_MODEL,
    size: DEFAULT_IMAGE_SIZE,
    quality: DEFAULT_IMAGE_QUALITY,
    n: 1,
    outputFormat: DEFAULT_IMAGE_OUTPUT_FORMAT,
    frameCount: '',
    frameDurationMs: '',
  })

  // 模型目录不可用时回退到内置预设（含新增的 gpt-image-2.6），保证新模型可选
  const imageModelOptions = computed(() => (
    catalog.value && imageModels.value.length ? [...imageModels.value] : uniqueStrings([imageForm.model, ...IMAGE_MODEL_PRESETS])
  ))
  const imageHighResolutionEnabled = computed(() => {
    const capabilities = catalog.value?.capabilities
    return Boolean(
      capabilities?.image_upscale
      || capabilities?.high_resolution_image_models.includes(imageForm.model),
    )
  })
  function outputFormatsForRequest(model: string, withReferences: boolean) {
    const formatsByModel = catalog.value?.capabilities.image_output_formats
    const formats = formatsByModel && Object.hasOwn(formatsByModel, model) ? formatsByModel[model] : []
    return formats.filter((item) => !withReferences || item.supports_edit)
  }
  const imageOutputFormats = computed(() => outputFormatsForRequest(imageForm.model, hasReferences.value))
  const imageMaxN = computed(() => {
    const configured = catalog.value?.capabilities.image_max_n
    return Number.isFinite(Number(configured)) ? Math.max(1, Math.trunc(Number(configured))) : 4
  })
  function setImageCount(value: unknown) {
    imageForm.n = normalizeImageCount(value, imageMaxN.value)
  }

  watch([() => imageForm.n, imageMaxN], () => {
    setImageCount(imageForm.n)
  }, { immediate: true, flush: 'sync' })

  function setImageOutputFormat(format: string) {
    imageForm.outputFormat = resolveImageOutputFormat(imageOutputFormats.value, format)
  }

  async function resolveImageOutputFormatForRequest(model: string, format: string, withReferences: boolean) {
    await loadModelCatalog()
    return resolveImageOutputFormat(outputFormatsForRequest(model, withReferences), format)
  }

  // 草稿随模型、参考图和目录变化调整；实际发送仍严格校验快照。
  watch([imageOutputFormats, () => imageForm.outputFormat], ([formats]) => {
    if (!formats.length) return
    imageForm.outputFormat = supportsImageOutputFormat(formats, imageForm.outputFormat)
      ? normalizeImageOutputFormat(imageForm.outputFormat)
      : (formats.find((item) => item.value === DEFAULT_IMAGE_OUTPUT_FORMAT) || formats[0]).value
  }, { immediate: true, flush: 'sync' })

  watch(() => imageForm.model, (model) => {
    setStringPreference(preferenceKeys.studioImageModel, model || DEFAULT_IMAGE_MODEL)
  })
  watch(catalog, (value) => {
    if (!value) return
    if (!value.image_models.includes(imageForm.model)) {
      imageForm.model = value.defaults.image_model
    }
  }, { immediate: true })
  watch([() => imageForm.model, imageHighResolutionEnabled], ([, highResolutionEnabled]) => {
    // 尺寸校验：新增的 gpt-image-2.6 与既有模型共用同一套尺寸预设
    if (!isImageSizeSupportedByModel(imageForm.size, highResolutionEnabled)) imageForm.size = DEFAULT_IMAGE_SIZE
  })

  return {
    imageForm,
    imageModelOptions,
    imageHighResolutionEnabled,
    imageOutputFormats,
    imageMaxN,
    setImageCount,
    setImageOutputFormat,
    resolveImageOutputFormatForRequest,
    loadModelCatalog,
  }
}

function uniqueStrings(values: string[]) {
  return values.map((value) => String(value || '').trim()).filter((value, index, arr) => value && arr.indexOf(value) === index)
}
