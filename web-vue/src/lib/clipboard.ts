import { normalizeImageMime, sniffImageBlobMime } from './imageMime'

export type ClipboardImageResult = {
  /** MIME actually written into the clipboard (always image/png today). */
  mime: string
  /** MIME sniffed from the source bytes (image/gif for GIF results, ...). */
  sourceMime: string
  /** true when a non-PNG source (e.g. GIF) was rasterised to a PNG frame. */
  converted: boolean
}

const CLIPBOARD_IMAGE_MIME = 'image/png'

/**
 * Whether the current browser exposes the async image clipboard API.
 * Note: even when this returns true, `navigator.clipboard.write` can still
 * reject (permissions / unsupported image types), so callers must try/catch.
 */
export function canWriteClipboardImage() {
  return typeof navigator !== 'undefined'
    && typeof navigator.clipboard !== 'undefined'
    && typeof navigator.clipboard.write === 'function'
    && typeof ClipboardItem !== 'undefined'
}

function absoluteImageUrl(value: string) {
  if (/^(data|blob):/i.test(value)) return value
  if (/^https?:\/\//i.test(value)) return value
  if (typeof window === 'undefined') return value
  return new URL(value, window.location.origin).toString()
}

/** Fetch an image URL (data:/blob:/http(s)/same-origin relative) into a Blob. */
export async function fetchImageBlob(url: string, init?: RequestInit): Promise<Blob> {
  const value = String(url || '').trim()
  if (!value) throw new Error('missing image URL')

  const response = await fetch(absoluteImageUrl(value), { mode: 'cors', ...init })
  if (!response.ok) throw new Error(`HTTP ${response.status}`)

  const blob = await response.blob()
  if (!blob.size) throw new Error('empty image payload')
  return blob
}

function loadImageElement(src: string): Promise<HTMLImageElement> {
  return new Promise((resolve, reject) => {
    const image = new Image()
    image.decoding = 'sync'
    image.onload = () => resolve(image)
    image.onerror = () => reject(new Error('无法解码图片数据'))
    image.src = src
  })
}

/**
 * Rasterise any browser-decodable image blob to a PNG blob.
 *
 * 浏览器异步剪贴板（ClipboardItem）实际只可靠支持 image/png，GIF 直接写入
 * 会被拒绝。这里用 canvas 把源图绘制为静态 PNG：对 GIF 而言 drawImage 只会
 * 取首帧（这是剪贴板降级语义，动画帧不保留），对 JPEG/WebP 等同样适用。
 */
export async function imageBlobToPngBlob(blob: Blob): Promise<Blob> {
  if (typeof document === 'undefined') throw new Error('当前环境不支持图片转换')

  const objectUrl = URL.createObjectURL(blob)
  try {
    const image = await loadImageElement(objectUrl)
    const width = image.naturalWidth || image.width
    const height = image.naturalHeight || image.height
    if (!width || !height) throw new Error('无法读取图片尺寸')

    const canvas = document.createElement('canvas')
    canvas.width = width
    canvas.height = height
    const context = canvas.getContext('2d')
    if (!context) throw new Error('无法创建 canvas 上下文')
    context.drawImage(image, 0, 0)

    const pngBlob = await new Promise<Blob | null>((resolve) => {
      canvas.toBlob((result) => resolve(result), CLIPBOARD_IMAGE_MIME)
    })
    if (!pngBlob || !pngBlob.size) throw new Error('图片转 PNG 失败')
    return pngBlob
  } finally {
    URL.revokeObjectURL(objectUrl)
  }
}

/** Prepare the PNG blob that will be written to the image clipboard. */
export async function prepareClipboardImageBlob(blob: Blob): Promise<{ pngBlob: Blob; sourceMime: string; converted: boolean }> {
  if (!blob || !blob.size) throw new Error('Nothing to copy')

  const sniffed = await sniffImageBlobMime(blob)
  const sourceMime = sniffed?.mime || normalizeImageMime(blob.type) || CLIPBOARD_IMAGE_MIME

  if (sourceMime === CLIPBOARD_IMAGE_MIME) {
    const pngBlob = blob.type === CLIPBOARD_IMAGE_MIME ? blob : new Blob([blob], { type: CLIPBOARD_IMAGE_MIME })
    return { pngBlob, sourceMime, converted: false }
  }

  // GIF / JPEG / WebP / ... → PNG（GIF 仅保留首帧）
  const pngBlob = await imageBlobToPngBlob(blob)
  return { pngBlob, sourceMime, converted: true }
}

/**
 * Copy an image (Blob or URL) to the system clipboard as image/png.
 *
 * GIF results cannot be written to the async clipboard by browsers, so they are
 * downgraded to a static PNG first frame (see imageBlobToPngBlob). Callers
 * should fall back to writing the image link when this throws.
 */
export async function writeClipboardImage(source: Blob | string | null | undefined): Promise<ClipboardImageResult> {
  if (!source) throw new Error('Nothing to copy')

  const blob = typeof source === 'string' ? await fetchImageBlob(source) : source
  const { pngBlob, sourceMime, converted } = await prepareClipboardImageBlob(blob)

  if (!canWriteClipboardImage()) {
    // ClipboardItem is unavailable (insecure origin / old browser): explicit failure
    // so the caller can fall back to copying the image link.
    throw new Error('当前浏览器不支持图片剪贴板')
  }

  try {
    await navigator.clipboard.write([new ClipboardItem({ [CLIPBOARD_IMAGE_MIME]: pngBlob })])
  } catch (error) {
    const reason = error instanceof Error ? error.message : String(error || '')
    throw new Error(reason ? `写入图片剪贴板失败：${reason}` : '写入图片剪贴板失败')
  }

  return { mime: CLIPBOARD_IMAGE_MIME, sourceMime, converted }
}

export async function writeClipboardText(value: string) {
  const text = String(value ?? '')
  if (!text) throw new Error('Nothing to copy')

  if (typeof navigator !== 'undefined' && navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(text)
      return
    } catch {
      // Clipboard API can be unavailable on non-secure self-hosted origins.
    }
  }

  if (typeof document === 'undefined' || !document.body) {
    throw new Error('Clipboard is unavailable')
  }

  const previousActiveElement = document.activeElement
  const scrollX = typeof window !== 'undefined' ? window.scrollX : 0
  const scrollY = typeof window !== 'undefined' ? window.scrollY : 0
  const textarea = document.createElement('textarea')
  textarea.value = text
  textarea.setAttribute('readonly', 'readonly')
  textarea.setAttribute('aria-hidden', 'true')
  textarea.style.position = 'fixed'
  textarea.style.top = '0'
  textarea.style.left = '0'
  textarea.style.width = '1px'
  textarea.style.height = '1px'
  textarea.style.opacity = '0'
  textarea.style.pointerEvents = 'none'
  document.body.appendChild(textarea)

  let copied = false
  try {
    textarea.focus({ preventScroll: true })
    textarea.select()
    textarea.setSelectionRange(0, textarea.value.length)
    copied = document.execCommand('copy')
  } finally {
    document.body.removeChild(textarea)
    if (
      previousActiveElement
      && previousActiveElement !== document.body
      && previousActiveElement.isConnected
      && 'focus' in previousActiveElement
      && typeof previousActiveElement.focus === 'function'
    ) {
      try {
        previousActiveElement.focus({ preventScroll: true })
      } catch {
        // Focus restoration is best-effort and must not turn a successful copy into a failure.
      }
    }
    if (typeof window !== 'undefined') window.scrollTo(scrollX, scrollY)
  }

  if (!copied) throw new Error('Clipboard copy failed')
}
