import { ref } from 'vue'
import type { StudioChatAttachment } from '@/components/studio/types'
import { createStudioId } from './studioConversationState'

/**
 * 目标 #355：对话「非图片文件附件」运行时。
 *
 * 刻意与 studioReferenceRuntime（图片 data URL 通道）分开：
 *  - 图片仍走 isImageFile / append / data URL；本文件【不碰】那条链路。
 *  - 附件选取后先 POST /v1/attachments 上传（multipart 字段名 file），
 *    后端返回 {id,name,size,mime,sha256}；本运行时额外维护 status 供 UI 展示。
 *  - 附件数量上限与图片 8 张上限【分开计】，互不影响。
 */

/** 附件数量上限（与图片 8 张上限分开计）。 */
export const DEFAULT_MAX_ATTACHMENTS = 5

/** 单文件体积上限，与后端 services/attachment_store.MAX_ATTACHMENT_BYTES 对齐（20MB）。 */
export const MAX_ATTACHMENT_BYTES = 20 * 1024 * 1024

/** 与后端 ALLOWED_EXTENSIONS 白名单一致：txt/md/csv/json/pdf/docx。 */
export const ATTACHMENT_ACCEPT = '.txt,.md,.csv,.json,.pdf,.docx'

const ALLOWED_EXTENSIONS = ['txt', 'md', 'csv', 'json', 'pdf', 'docx'] as const

/** 与后端 attachment_store.ALLOWED_EXTENSIONS 的 MIME 推导保持一致（按扩展名）。 */
const EXTENSION_MIME: Record<string, string> = {
  txt: 'text/plain',
  md: 'text/markdown',
  csv: 'text/csv',
  json: 'application/json',
  pdf: 'application/pdf',
  docx: 'application/vnd.openxmlformats-officedocument.wordprocessingml.document',
}

const MIME_EXTENSION: Record<string, string> = {
  'text/plain': 'txt',
  'text/markdown': 'md',
  'text/csv': 'csv',
  'application/json': 'json',
  'application/pdf': 'pdf',
  'application/vnd.openxmlformats-officedocument.wordprocessingml.document': 'docx',
}

export type StudioAttachmentRuntimeOptions = {
  maxFiles?: number
}

export function isAllowedAttachmentFile(file: File) {
  const ext = extensionOf(file.name)
  return (ALLOWED_EXTENSIONS as readonly string[]).includes(ext)
}

function extensionOf(name: string) {
  const parts = String(name || '').split('.')
  return parts.length > 1 ? parts[parts.length - 1].trim().toLowerCase() : ''
}

export function resolveAttachmentMime(name: string, declared?: string) {
  const ext = extensionOf(name)
  if (ext in EXTENSION_MIME) return EXTENSION_MIME[ext]
  const declaredExt = String(declared || '').trim().toLowerCase()
  if (declaredExt in MIME_EXTENSION) return MIME_EXTENSION[declaredExt]
  return declaredExt || 'application/octet-stream'
}

/** 人类可读体积，用于 chip 展示（如 12.3 KB）。 */
export function formatAttachmentSize(size: number) {
  const value = Number(size) || 0
  if (value < 1024) return `${value} B`
  if (value < 1024 * 1024) return `${(value / 1024).toFixed(1)} KB`
  return `${(value / (1024 * 1024)).toFixed(1)} MB`
}

/** 文件类型图标（lucide 图标名，已在 localLucideIcons 白名单内）。 */
export function attachmentTypeIcon(name: string) {
  const ext = extensionOf(name)
  if (ext === 'pdf') return 'lucide:file-type'
  if (ext === 'docx') return 'lucide:file-text'
  return 'lucide:file'
}

interface UploadResponse {
  id: string
  name: string
  size: number
  mime: string
  sha256: string
}

/**
 * 上传单个附件到后端附件端点（契约：multipart 字段名 file，响应 {id,name,size,mime,sha256}）。
 * 路径固定为 POST /v1/attachments（以 api/app.py 实际注册为准）。
 * 使用原生 fetch 直接读取 multipart 响应，避免 axios 默认 JSON 转换干扰。
 */
async function uploadAttachment(file: File, authToken: string): Promise<UploadResponse> {
  const form = new FormData()
  form.append('file', file, file.name)
  const headers: Record<string, string> = {}
  if (authToken) headers.Authorization = `Bearer ${authToken}`

  const response = await fetch('/v1/attachments', {
    method: 'POST',
    headers,
    body: form,
  })

  if (!response.ok) {
    let detail = `HTTP ${response.status}`
    try {
      const data = await response.json()
      const raw = data?.detail
      if (raw && typeof raw === 'object') detail = String(raw.error || raw.code || detail)
      else if (typeof raw === 'string') detail = raw
    } catch {
      /* 忽略非 JSON 响应 */
    }
    throw new Error(detail)
  }

  const data = await response.json() as Partial<UploadResponse>
  if (!data?.id) throw new Error('附件上传返回缺少 id')
  return {
    id: String(data.id),
    name: String(data.name ?? file.name),
    size: Number(data.size ?? file.size),
    mime: String(data.mime ?? resolveAttachmentMime(file.name, file.type)),
    sha256: String(data.sha256 ?? ''),
  }
}

export function useStudioAttachmentRuntime(options: StudioAttachmentRuntimeOptions = {}) {
  const maxFiles = options.maxFiles || DEFAULT_MAX_ATTACHMENTS
  const attachments = ref<StudioChatAttachment[]>([])
  /** 每次上传可注入的鉴权 token 提供者（由调用方绑定到 adminKey）。 */
  let tokenProvider: () => string = () => ''

  function setTokenProvider(provider: (() => string) | null | undefined) {
    tokenProvider = typeof provider === 'function' ? provider : () => ''
  }

  function readyAttachments() {
    return attachments.value.filter((item) => item.status === 'ready' && item.fileId)
  }

  function hasPending() {
    return attachments.value.some((item) => item.status === 'uploading')
  }

  function hasFailed() {
    return attachments.value.some((item) => item.status === 'error')
  }

  /** 供 studioRequestView 读取（只取已就绪的附件引用）。 */
  function messageAttachments() {
    return readyAttachments().map((item) => ({
      id: String(item.fileId || ''),
      name: item.name,
      size: item.size,
      mime: item.mime,
    }))
  }

  function attachmentNames() {
    return attachments.value.map((item) => item.name)
  }

  /** 记录上传失败的可见提示数组（UI/发送前校验用）。 */
  function failedMessages() {
    return attachments.value.filter((item) => item.status === 'error').map((item) => item.error || `${item.name} 上传失败`)
  }

  /** 选取文件后立即上传；返回已触发上传的 File 数（与图片 append 分开调用）。 */
  async function addFiles(files: File[]): Promise<{ accepted: number; rejected: string[] }> {
    const rejected: string[] = []
    const remaining = Math.max(0, maxFiles - attachments.value.length)
    let accepted = 0
    const candidates: File[] = []
    for (const file of files) {
      if (candidates.length >= remaining) {
        rejected.push(`${file.name}：附件数量已达上限 ${maxFiles}`)
        continue
      }
      if (!isAllowedAttachmentFile(file)) {
        rejected.push(`${file.name}：不支持的类型（仅支持 ${ATTACHMENT_ACCEPT}）`)
        continue
      }
      if (file.size > MAX_ATTACHMENT_BYTES) {
        rejected.push(`${file.name}：超过 ${formatAttachmentSize(MAX_ATTACHMENT_BYTES)} 上限`)
        continue
      }
      candidates.push(file)
    }

    for (const file of candidates) {
      const item: StudioChatAttachment = {
        id: createStudioId('attach'),
        name: file.name,
        size: file.size,
        mime: resolveAttachmentMime(file.name, file.type),
        status: 'uploading',
      }
      attachments.value.push(item)
      accepted += 1
      void uploadOne(file, item)
    }
    return { accepted, rejected }
  }

  async function uploadOne(file: File, item: StudioChatAttachment) {
    try {
      const uploaded = await uploadAttachment(file, tokenProvider())
      const target = attachments.value.find((entry) => entry.id === item.id)
      if (!target) return
      target.fileId = uploaded.id
      target.name = uploaded.name || target.name
      target.size = uploaded.size
      target.mime = uploaded.mime
      target.sha256 = uploaded.sha256
      target.status = 'ready'
      target.error = undefined
    } catch (error) {
      const target = attachments.value.find((entry) => entry.id === item.id)
      if (!target) return
      target.status = 'error'
      target.error = error instanceof Error ? error.message : '附件上传失败'
    }
  }

  function remove(id: string) {
    const index = attachments.value.findIndex((item) => item.id === id)
    if (index >= 0) attachments.value.splice(index, 1)
  }

  function dismissAll() {
    attachments.value = []
  }

  /** 重发/编辑历史消息时，把已就绪附件回填到运行时（它们已上传过、有 fileId）。 */
  function restore(items: StudioChatAttachment[] | undefined) {
    attachments.value = (items || [])
      .filter((item) => Boolean(item.fileId))
      .map((item) => ({
        id: item.id || createStudioId('attach'),
        fileId: item.fileId,
        name: item.name,
        size: item.size,
        mime: item.mime,
        sha256: item.sha256,
        status: 'ready' as const,
      }))
  }

  return {
    attachments,
    maxFiles,
    setTokenProvider,
    addFiles,
    remove,
    dismissAll,
    restore,
    hasPending,
    hasFailed,
    failedMessages,
    readyAttachments,
    messageAttachments,
    attachmentNames,
  }
}
