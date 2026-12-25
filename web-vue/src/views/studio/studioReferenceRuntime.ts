import { ref } from 'vue'
import type { StudioPreviewImage, StudioReference, StudioReferenceImage } from '@/components/studio/types'
import { sniffImageBlobMime } from '@/lib/imageMime'
import { createStudioId } from './studioConversationState'

const DEFAULT_MAX_REFERENCE_FILES = 10
export const MAX_REFERENCE_IMAGE_BYTES = 10 * 1024 * 1024
export const MAX_TOTAL_REFERENCE_IMAGE_BYTES = 100 * 1024 * 1024
const SUPPORTED_REFERENCE_MIMES = new Set(['image/png', 'image/jpeg', 'image/gif'])

export const STUDIO_REFERENCE_IMAGE_ACCEPT = '.png,.jpg,.jpeg,.gif,image/png,image/jpeg,image/gif'

export type StudioReferenceRuntimeOptions = {
  maxFiles?: number
}

function readFileAsDataUrl(file: Blob) {
  return new Promise<string>((resolve, reject) => {
    const reader = new FileReader()
    reader.onload = () => resolve(String(reader.result || ''))
    reader.onerror = () => reject(new Error('读取参考图失败'))
    reader.readAsDataURL(file)
  })
}

function ensureReferenceImageSize(file: File) {
  if (file.size > MAX_REFERENCE_IMAGE_BYTES) {
    throw new Error('参考图过大，请压缩在 10MB 以内再使用')
  }
}

export async function snapshotStudioImageFile(file: File, mime = file.type || 'image/png'): Promise<File> {
  ensureReferenceImageSize(file)
  try {
    const bytes = await file.arrayBuffer()
    if (!bytes.byteLength) throw new Error('参考图内容为空')
    return new File([bytes], file.name || 'reference-image', { type: mime })
  } catch {
    throw new Error('读取参考图失败，请重新选择图片后重试')
  }
}

async function supportedReferenceMime(file: File) {
  const image = await sniffImageBlobMime(file)
  return image && SUPPORTED_REFERENCE_MIMES.has(image.mime) ? image.mime : ''
}

async function createStudioReferenceFromSnapshot(snapshot: File): Promise<StudioReference> {
  const dataUrl = await readFileAsDataUrl(snapshot)
  return {
    id: createStudioId('source'),
    name: snapshot.name || '参考图',
    type: snapshot.type || 'image/png',
    size: snapshot.size,
    dataUrl,
  }
}

export async function createStudioReferenceFromFile(file: File): Promise<StudioReference> {
  ensureReferenceImageSize(file)
  const mime = await supportedReferenceMime(file)
  if (!mime) throw new Error('参考图格式不支持或文件内容无效，请使用 PNG、JPEG 或 GIF 图片')
  return createStudioReferenceFromSnapshot(await snapshotStudioImageFile(file, mime))
}

export function toStudioMessageReferenceImage(reference: StudioReference): StudioReferenceImage {
  return {
    id: reference.id,
    name: reference.name,
    type: reference.type,
    size: reference.size,
    dataUrl: reference.dataUrl,
  }
}

export function useStudioReferenceRuntime(options: StudioReferenceRuntimeOptions = {}) {
  const maxFiles = options.maxFiles || DEFAULT_MAX_REFERENCE_FILES
  const files = ref<File[]>([])
  const references = ref<StudioReference[]>([])
  const preview = ref<StudioPreviewImage | null>(null)

  function attachmentNames() {
    return references.value.map((reference) => reference.name)
  }

  function messageReferenceImages(): StudioReferenceImage[] {
    return references.value
      .map(toStudioMessageReferenceImage)
      .filter((reference) => reference.dataUrl)
      .slice(0, maxFiles)
  }

  function selectedFiles() {
    return files.value.slice(0, maxFiles)
  }

  async function append(nextFiles: File[]) {
    const remaining = Math.max(0, maxFiles - files.value.length)
    const candidates = nextFiles.slice(0, remaining)
    const rejected: string[] = []
    let added = false
    let totalBytes = files.value.reduce((total, item) => total + item.size, 0)

    for (const file of candidates) {
      try {
        ensureReferenceImageSize(file)
        if (totalBytes + file.size > MAX_TOTAL_REFERENCE_IMAGE_BYTES) {
          throw new Error('参考图总大小超过 100MB，请减少图片数量或压缩后再使用')
        }
        const mime = await supportedReferenceMime(file)
        if (!mime) {
          rejected.push(`${file.name || '图片'}：格式不支持或内容无效，仅支持 PNG、JPEG、GIF`)
          continue
        }
        const snapshot = await snapshotStudioImageFile(file, mime)
        const reference = await createStudioReferenceFromSnapshot(snapshot)
        files.value.push(snapshot)
        references.value.push(reference)
        totalBytes += snapshot.size
        added = true
      } catch (error) {
        rejected.push(`${file.name || '图片'}：${error instanceof Error ? error.message : '读取失败'}`)
      }
    }
    return { added, rejected }
  }

  function remove(index: number) {
    files.value.splice(index, 1)
    references.value.splice(index, 1)
  }

  function clear() {
    files.value = []
    references.value = []
  }

  function open(reference: StudioReference) {
    if (!reference.dataUrl) return
    preview.value = {
      src: reference.dataUrl,
      name: reference.name,
    }
  }

  function openPreview(src: string, name: string, localPath = '') {
    if (!src) return
    preview.value = { src, name, localPath }
  }

  function closePreview() {
    preview.value = null
  }

  return {
    files,
    references,
    preview,
    selectedFiles,
    attachmentNames,
    messageReferenceImages,
    append,
    remove,
    clear,
    open,
    openPreview,
    closePreview,
  }
}
