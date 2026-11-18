export type ImageMimeInfo = {
  mime: string
  ext: string
}

const GIF_HEADER_87 = 'GIF87a'
const GIF_HEADER_89 = 'GIF89a'
const SNIFF_BYTES = 16

function ascii(bytes: Uint8Array, start: number, end: number) {
  let text = ''
  for (let index = start; index < Math.min(end, bytes.length); index += 1) {
    text += String.fromCharCode(bytes[index])
  }
  return text
}

function normalizeExt(ext: string) {
  const value = String(ext || '').trim().toLowerCase().replace(/^\./, '')
  return value === 'jpeg' ? 'jpg' : value
}

/**
 * 通过文件头魔数识别图片真实格式。
 *
 * 说明：后端历史实现会把图片统一以 image/png 落盘/回传，GIF 字节也可能带着
 * image/png 的 Content-Type，因此前端判定扩展名/剪贴板 MIME 时必须以字节为准。
 */
export function detectImageMimeFromBytes(bytes: Uint8Array): ImageMimeInfo | null {
  if (!bytes || !bytes.length) return null

  if (bytes.length >= 6) {
    const header = ascii(bytes, 0, 6)
    if (header === GIF_HEADER_87 || header === GIF_HEADER_89) return { mime: 'image/gif', ext: 'gif' }
  }
  if (bytes.length >= 8
    && bytes[0] === 0x89
    && bytes[1] === 0x50
    && bytes[2] === 0x4e
    && bytes[3] === 0x47) {
    return { mime: 'image/png', ext: 'png' }
  }
  if (bytes.length >= 3 && bytes[0] === 0xff && bytes[1] === 0xd8 && bytes[2] === 0xff) {
    return { mime: 'image/jpeg', ext: 'jpg' }
  }
  if (bytes.length >= 12 && ascii(bytes, 0, 4) === 'RIFF' && ascii(bytes, 8, 12) === 'WEBP') {
    return { mime: 'image/webp', ext: 'webp' }
  }
  if (bytes.length >= 2 && bytes[0] === 0x42 && bytes[1] === 0x4d) {
    return { mime: 'image/bmp', ext: 'bmp' }
  }
  const head = ascii(bytes, 0, Math.min(bytes.length, SNIFF_BYTES)).replace(/^\uFEFF/, '').trimStart().toLowerCase()
  if (head.startsWith('<svg') || head.startsWith('<?xml')) {
    return { mime: 'image/svg+xml', ext: 'svg' }
  }
  if (bytes.length >= 12 && ascii(bytes, 4, 8) === 'ftyp') {
    const brand = ascii(bytes, 8, 12)
    if (brand === 'avif' || brand === 'avis') return { mime: 'image/avif', ext: 'avif' }
  }
  return null
}

export async function sniffImageBlobMime(blob: Blob): Promise<ImageMimeInfo | null> {
  if (!blob || !blob.size) return null
  try {
    const buffer = await blob.slice(0, SNIFF_BYTES).arrayBuffer()
    return detectImageMimeFromBytes(new Uint8Array(buffer))
  } catch {
    return null
  }
}

function decodeBase64Chunk(base64: string) {
  const value = String(base64 || '').replace(/^data:[^,]*,/, '').trim()
  if (!value) return ''
  const chunk = value.slice(0, 32)
  const padded = chunk + '='.repeat((4 - (chunk.length % 4)) % 4)
  try {
    return atob(padded)
  } catch {
    return ''
  }
}

export function detectImageMimeFromBase64(base64: string): ImageMimeInfo | null {
  const decoded = decodeBase64Chunk(base64)
  if (!decoded) return null
  const bytes = new Uint8Array(decoded.length)
  for (let index = 0; index < decoded.length; index += 1) {
    bytes[index] = decoded.charCodeAt(index) & 0xff
  }
  return detectImageMimeFromBytes(bytes)
}

export function normalizeImageMime(value: string) {
  const mime = String(value || '').split(';')[0].trim().toLowerCase()
  if (!mime) return ''
  if (mime === 'image/jpg' || mime === 'image/pjpeg') return 'image/jpeg'
  return mime
}

export function imageExtensionForMime(value: string) {
  const mime = normalizeImageMime(value)
  if (mime === 'image/gif') return 'gif'
  if (mime === 'image/jpeg') return 'jpg'
  if (mime === 'image/webp') return 'webp'
  if (mime === 'image/bmp') return 'bmp'
  if (mime === 'image/avif') return 'avif'
  if (mime === 'image/svg+xml') return 'svg'
  if (mime === 'image/png') return 'png'
  return ''
}

export function imageMimeForExtension(value: string) {
  const ext = normalizeExt(value)
  if (ext === 'gif') return 'image/gif'
  if (ext === 'jpg' || ext === 'jpeg') return 'image/jpeg'
  if (ext === 'webp') return 'image/webp'
  if (ext === 'bmp') return 'image/bmp'
  if (ext === 'avif') return 'image/avif'
  if (ext === 'svg') return 'image/svg+xml'
  if (ext === 'png') return 'image/png'
  return ''
}

export function imageExtensionFromName(value: string) {
  const name = String(value || '').trim()
  const match = name.match(/\.([a-z0-9]{2,5})$/i)
  if (!match) return ''
  const ext = normalizeExt(match[1])
  return imageMimeForExtension(ext) ? ext : ''
}

export function imageMimeFromUrl(value: string) {
  const url = String(value || '').trim()
  if (!url) return ''
  const dataUrlMatch = url.match(/^data:(image\/[a-z0-9.+-]+)[;,]/i)
  if (dataUrlMatch) return normalizeImageMime(dataUrlMatch[1])
  const ext = imageExtensionFromName(url.split('?')[0].split('#')[0])
  return imageMimeForExtension(ext)
}

export function replaceImageExtension(name: string, ext: string) {
  const value = String(name || '').trim()
  const nextExt = normalizeExt(ext)
  if (!value || !nextExt) return value
  if (new RegExp(`\\.${nextExt}$`, 'i').test(value)) return value
  if (new RegExp(`\\.(${['png', 'gif', 'jpe?g', 'webp', 'bmp', 'avif', 'svg'].join('|')})$`, 'i').test(value)) {
    return value.replace(/\.[a-z0-9]{2,5}$/i, `.${nextExt}`)
  }
  return `${value}.${nextExt}`
}
