import { onBeforeUnmount, ref } from 'vue'
import { resolveGalleryFileUrl, type GalleryFile } from '@/api/gallery'
import { downloadUrlAsFile } from '@/lib/downloads'
import { errorMessage } from '@/lib/errorMessage'
import { writeClipboardImage, type ClipboardImageResult } from '@/lib/clipboard'
import { imageMimeFromUrl } from '@/lib/imageMime'
import { useToast } from '@/composables/useToast'

type GalleryFileActionsOptions = {
  resolveUrl?: (url: string) => string
  copyResetMs?: number
  copySuccessMessage?: string
  copyErrorMessage?: string
  copySuccessTitle?: string
  copyErrorTitle?: string
  /** Try to put the image bitmap on the clipboard first (falls back to the link). */
  copyAsImage?: boolean
  copyImageSuccessMessage?: string
  copyImageFallbackMessage?: string
  showDownloadSuccess?: boolean
  downloadSuccessMessage?: (file: GalleryFile) => string
  downloadErrorMessage?: (error: unknown, file: GalleryFile) => string
  downloadSuccessTitle?: string
  downloadErrorTitle?: string
}

function fallbackCopyText(value: string) {
  const input = document.createElement('input')
  input.value = value
  document.body.appendChild(input)
  input.select()
  document.execCommand('copy')
  document.body.removeChild(input)
}

async function copyTextToClipboard(value: string) {
  if (navigator.clipboard?.writeText) {
    await navigator.clipboard.writeText(value)
    return
  }
  fallbackCopyText(value)
}

/**
 * 判断文件是否应按「图片」复制。
 *
 * Gallery 的 media_type 只有 image，后端历史实现也可能把 GIF 标成 image/png，
 * 因此这里同时看 URL/缩略图扩展名，真正的 MIME 交给 clipboard 层按字节魔数嗅探。
 */
function isImageFile(file: GalleryFile) {
  if (file.media_type === 'image') return true
  const mime = imageMimeFromUrl(file.url || '') || imageMimeFromUrl(file.thumbnail_url || '')
  return Boolean(mime && mime.startsWith('image/'))
}

export function useGalleryFileActions(options: GalleryFileActionsOptions = {}) {
  const toast = useToast()
  const copiedFileKey = ref('')
  let copyResetTimer: number | null = null

  const resolveUrl = options.resolveUrl || resolveGalleryFileUrl
  const copyResetMs = options.copyResetMs ?? 1800
  const copyAsImage = options.copyAsImage ?? true

  function clearCopyState() {
    copiedFileKey.value = ''
    if (copyResetTimer !== null) {
      window.clearTimeout(copyResetTimer)
      copyResetTimer = null
    }
  }

  function markCopied(file: GalleryFile) {
    clearCopyState()
    copiedFileKey.value = file.path
    copyResetTimer = window.setTimeout(() => {
      copiedFileKey.value = ''
      copyResetTimer = null
    }, copyResetMs)
  }

  /**
   * Copy the image bitmap itself to the clipboard (PNG; GIF 降级为首帧)。
   * 资源 URL 需要先 fetch 成 blob（本地 /images 与 WebDAV 远端都要走浏览器读取）。
   */
  async function copyFileImage(file: GalleryFile | null): Promise<ClipboardImageResult | null> {
    if (!file) return null
    const url = resolveUrl(file.url || file.thumbnail_url)
    if (!url) throw new Error('missing image URL')
    return writeClipboardImage(url)
  }

  async function copyFileLink(file: GalleryFile | null) {
    if (!file) return

    let imageFailed = false
    if (copyAsImage && isImageFile(file)) {
      try {
        const result = await copyFileImage(file)
        markCopied(file)
        const message = result?.sourceMime === 'image/gif'
          ? (options.copyImageSuccessMessage || 'GIF 已按首帧转为 PNG 复制到剪贴板。')
          : (options.copyImageSuccessMessage || '图片已复制到剪贴板。')
        toast.success(message, options.copySuccessTitle || '复制成功')
        return
      } catch {
        // 非安全源 / 浏览器不支持图片剪贴板 / 跨域读取失败 → 退回复制链接。
        imageFailed = true
      }
    }

    try {
      await copyTextToClipboard(resolveUrl(file.url))
      markCopied(file)
      if (imageFailed) {
        toast.warning(
          options.copyImageFallbackMessage || '当前浏览器无法复制图片，已复制图片链接。',
          options.copySuccessTitle || '复制成功',
        )
      } else {
        toast.success(options.copySuccessMessage || '图片链接已复制。', options.copySuccessTitle || '复制成功')
      }
    } catch {
      clearCopyState()
      toast.error(options.copyErrorMessage || '复制链接失败。', options.copyErrorTitle || '复制失败')
    }
  }

  async function downloadFile(file: GalleryFile | null) {
    if (!file) return
    try {
      await downloadUrlAsFile(resolveUrl(file.url), file.filename, { localPath: file.path })
      if (options.showDownloadSuccess !== false) {
        toast.success(
          options.downloadSuccessMessage?.(file) || `已开始下载 ${file.filename}`,
          options.downloadSuccessTitle,
        )
      }
    } catch (error) {
      toast.error(
        options.downloadErrorMessage?.(error, file) || errorMessage(error, '') || '无法读取图片文件',
        options.downloadErrorTitle || '下载失败',
      )
    }
  }

  onBeforeUnmount(() => {
    clearCopyState()
  })

  return {
    copiedFileKey,
    clearCopyState,
    copyFileLink,
    copyFileImage,
    downloadFile,
  }
}
