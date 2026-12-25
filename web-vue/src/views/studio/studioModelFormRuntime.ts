import { computed, reactive, ref, watch, type Ref } from 'vue'
import {
  DEFAULT_IMAGE_MODEL,
  DEFAULT_IMAGE_OUTPUT_FORMAT,
  DEFAULT_IMAGE_QUALITY,
  DEFAULT_IMAGE_SIZE,
  IMAGE_MODEL_PRESETS,
  resolveImageSizePresets,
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
  const { catalog, chatModels, imageModels, loadModelCatalog } = useModelCatalog()
  const imageForm = reactive<StudioImageForm>({
    model: getStringPreference(preferenceKeys.studioImageModel, DEFAULT_IMAGE_MODEL) || DEFAULT_IMAGE_MODEL,
    size: DEFAULT_IMAGE_SIZE,
    quality: DEFAULT_IMAGE_QUALITY,
    n: 1,
    outputFormat: DEFAULT_IMAGE_OUTPUT_FORMAT,
    frameCount: '',
    frameDurationMs: '',
  })

  // 对话默认使用 auto，其他选项遵循系统设置中已保存的上游模型顺序。
  const chatModel = ref(getStringPreference(preferenceKeys.studioChatModel, 'auto') || 'auto')
  const chatModelOptions = computed(() => uniqueStrings(['auto', ...chatModels.value]))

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
  const imageResolutionTiers = computed(() => catalog.value?.capabilities.image_resolution_tiers || [])
  const imageSizePresets = computed(() => resolveImageSizePresets(
    imageHighResolutionEnabled.value,
    imageResolutionTiers.value,
    imageForm.outputFormat,
  ))
  function outputFormatsForRequest(model: string, withReferences: boolean) {
    const formatsByModel = catalog.value?.capabilities.image_output_formats
    const formats = formatsByModel && Object.hasOwn(formatsByModel, model) ? formatsByModel[model] : []
    const displayFormats = [
      { value: 'png', label: 'PNG' },
      { value: 'webp', label: 'WebP' },
      { value: 'jpeg', label: 'JPEG' },
      { value: 'gif', label: 'GIF' },
      { value: 'svg', label: 'SVG' },
    ]
    return formats
      .filter((item) => !withReferences || item.supports_edit)
      .map((item) => ({
        ...item,
        label: displayFormats.find((format) => format.value === item.value)?.label || item.label,
      }))
      .sort((left, right) => {
        const rank = (value: string) => {
          const index = displayFormats.findIndex((format) => format.value === value)
          return index < 0 ? displayFormats.length : index
        }
        return rank(left.value) - rank(right.value)
      })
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

  watch(chatModel, (model) => {
    setStringPreference(preferenceKeys.studioChatModel, model || 'auto')
  })
  watch(catalog, (value) => {
    if (value && !chatModelOptions.value.includes(chatModel.value)) chatModel.value = 'auto'
  }, { immediate: true })
  watch(() => imageForm.model, (model) => {
    setStringPreference(preferenceKeys.studioImageModel, model || DEFAULT_IMAGE_MODEL)
  })
  watch(catalog, (value) => {
    if (!value) return
    if (!value.image_models.includes(imageForm.model)) {
      imageForm.model = value.defaults.image_model
    }
  }, { immediate: true })
  watch([imageSizePresets, () => imageForm.size], ([presets]) => {
    // 格式、配置或历史草稿变化后，禁止继续提交已隐藏的大尺寸。
    if (!presets.some((preset) => preset.value === imageForm.size)) imageForm.size = DEFAULT_IMAGE_SIZE
  }, { immediate: true, flush: 'sync' })

  return {
    chatModel,
    chatModelOptions,
    imageForm,
    imageModelOptions,
    imageHighResolutionEnabled,
    imageResolutionTiers,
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
