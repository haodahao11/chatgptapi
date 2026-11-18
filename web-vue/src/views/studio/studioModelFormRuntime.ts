import { computed, reactive, watch } from 'vue'
import {
  DEFAULT_IMAGE_MODEL,
  DEFAULT_IMAGE_OUTPUT_FORMAT,
  DEFAULT_IMAGE_QUALITY,
  DEFAULT_IMAGE_SIZE,
  IMAGE_MODEL_PRESETS,
  imageOutputFormatOptions,
  isImageSizeSupportedByModel,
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

export function useStudioModelFormRuntime() {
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
  /** 当前模型可选的输出格式：gif 仅在 gpt-image-2.6 等 GIF_IMAGE_MODELS 下出现 */
  const imageOutputFormats = computed(() => imageOutputFormatOptions(imageForm.model))
  const imageOutputFormat = computed(() => resolveImageOutputFormat(imageForm.model, imageForm.outputFormat))
  const imageMaxN = computed(() => {
    const configured = catalog.value?.capabilities.image_max_n
    return Number.isFinite(Number(configured)) ? Math.max(1, Math.trunc(Number(configured))) : 4
  })
  watch(imageMaxN, (maximum) => {
    if (imageForm.n > maximum) imageForm.n = maximum
  }, { immediate: true })

  function setImageOutputFormat(format: string) {
    imageForm.outputFormat = resolveImageOutputFormat(imageForm.model, format)
  }

  watch(() => imageForm.model, (model) => {
    setStringPreference(preferenceKeys.studioImageModel, model || DEFAULT_IMAGE_MODEL)
    // 切到不支持 gif 的模型时，已选 gif 自动回退 png
    if (!supportsImageOutputFormat(model, imageForm.outputFormat)) {
      imageForm.outputFormat = DEFAULT_IMAGE_OUTPUT_FORMAT
    }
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
    imageOutputFormat,
    imageMaxN,
    setImageOutputFormat,
    loadModelCatalog,
  }
}

function uniqueStrings(values: string[]) {
  return values.map((value) => String(value || '').trim()).filter((value, index, arr) => value && arr.indexOf(value) === index)
}
