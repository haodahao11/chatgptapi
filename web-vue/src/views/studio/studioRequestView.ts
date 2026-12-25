import { streamChatCompletion } from '@/api/chatStream'
import { openaiV1Api, type OpenAIV1ChatContentPart, type OpenAIV1ChatMessage } from '@/api/openaiV1'
import {
  DEFAULT_IMAGE_MODEL,
  DEFAULT_IMAGE_QUALITY,
  imageTasksApi,
  normalizeImageCount,
  normalizeImageOutputFormat,
  type ImageTask,
} from '@/api/imageTasks'
import type { StudioComposeMode, StudioConversation, StudioImageForm, StudioMessage } from '@/components/studio/types'
import {
  extractStudioSearchImageGroupsFromText,
  formatStudioSearchResult,
  normalizeStudioSearchImageGroups,
  normalizeStudioSearchSources,
} from './studioSearchView'
import { errorMessage } from '@/lib/errorMessage'

export type StudioChatReplyHandlers = {
  onDelta: (delta: string) => void
}

export type StudioSearchReply = {
  content: string
  sources?: StudioMessage['searchSources']
  imageGroups?: StudioMessage['searchImageGroups']
}

export type StudioImageTaskInput = {
  prompt: string
  files: File[]
  imageForm: StudioImageForm
}

export function buildStudioChatMessages(conversation: StudioConversation, currentAssistantId: string): OpenAIV1ChatMessage[] {
  const messages = conversation.messages
    .filter((message) => {
      if (message.id === currentAssistantId) return false
      if (message.error) return false
      if (message.status === 'sending' || message.status === 'streaming' || message.status === 'queued' || message.status === 'running') return false
      if (!message.content.trim() && !hasChatVisionReferences(message) && !hasChatFileAttachments(message)) return false
      if (message.role === 'assistant' && message.mode !== 'chat' && message.mode !== 'search') return false
      return true
    })
    .map((message): OpenAIV1ChatMessage => ({
      role: message.role === 'assistant' ? 'assistant' : 'user',
      content: buildStudioChatContextContent(message),
    }))
  const deduped: OpenAIV1ChatMessage[] = []
  for (const message of messages) {
    const messageContent = message.content
    if (message.role === 'assistant' && typeof messageContent === 'string') {
      const existingIndex = deduped.findIndex((item) => item.role === 'assistant' && typeof item.content === 'string' && item.content === messageContent)
      if (existingIndex >= 0) continue
      const prefixIndex = deduped.findIndex((item) => item.role === 'assistant' && typeof item.content === 'string'
        && item.content.length > 32 && messageContent.length > item.content.length
        && messageContent.startsWith(item.content))
      if (prefixIndex >= 0) {
        deduped[prefixIndex] = message
        continue
      }
    }
    deduped.push(message)
  }
  return deduped.slice(-32)
}

export function studioModeRequestErrorFallback(mode: StudioComposeMode) {
  if (mode === 'image') return '图片生成失败'
  if (mode === 'file') return '文件任务提交失败'
  if (mode === 'search') return '搜索请求失败'
  return '对话请求失败'
}

export function studioModeRetryErrorFallback(mode: StudioComposeMode) {
  if (mode === 'image') return '图片重新生成失败'
  if (mode === 'file') return '文件任务重新提交失败'
  if (mode === 'search') return '搜索重新请求失败'
  return '对话重新生成失败'
}

export function studioErrorMessage(error: unknown, fallback: string) {
  return errorMessage(error, fallback)
}

export async function streamStudioChatReply(input: {
  conversation: StudioConversation
  currentAssistantId: string
  model: string
  signal: AbortSignal
  handlers: StudioChatReplyHandlers
}) {
  return streamChatCompletion({
    model: input.model,
    messages: buildStudioChatMessages(input.conversation, input.currentAssistantId),
    signal: input.signal,
    onDelta: input.handlers.onDelta,
  })
}

export async function runStudioSearchRequest(prompt: string, ownerId: string): Promise<StudioSearchReply> {
  const result = await openaiV1Api.search(prompt)
  const sources = normalizeStudioSearchSources(result.sources)
  const imageGroups = normalizeStudioSearchImageGroups(result.image_groups) || extractStudioSearchImageGroupsFromText(result.answer)
  return {
    content: formatStudioSearchResult(result, ownerId, sources?.length || 0),
    sources,
    imageGroups,
  }
}

export async function createStudioImageTask(input: StudioImageTaskInput): Promise<ImageTask> {
  const model = input.imageForm.model || DEFAULT_IMAGE_MODEL
  const n = normalizeImageCount(input.imageForm.n)
  const size = input.imageForm.size
  const quality = input.imageForm.quality || DEFAULT_IMAGE_QUALITY
  const outputFormat = normalizeImageOutputFormat(input.imageForm.outputFormat)
  const frameCount = outputFormat === 'gif' && input.imageForm.frameCount.trim()
    ? input.imageForm.frameCount
    : undefined
  const frameDurationMs = outputFormat === 'gif' && input.imageForm.frameDurationMs.trim()
    ? input.imageForm.frameDurationMs
    : undefined

  return input.files.length
    ? imageTasksApi.createEdit({
      prompt: input.prompt,
      files: input.files,
      model,
      n,
      size,
      quality,
      outputFormat,
      frameCount,
      frameDurationMs,
    })
    : imageTasksApi.createGeneration({
      prompt: input.prompt,
      model,
      n,
      size,
      quality,
      outputFormat,
      frameCount,
      frameDurationMs,
    })
}

function buildStudioChatContextContent(message: StudioMessage): OpenAIV1ChatMessage['content'] {
  // 目标 #355：仅当 chat 模式用户消息带已上传附件时走新增附件通道；
  // 其余情况（含纯文本、纯图片）继续走下面【原有逻辑，逐字未动】。
  if (hasChatFileAttachments(message)) return buildStudioChatAttachmentContent(message)

  const text = buildStudioChatContextText(message)
  if (!hasChatVisionReferences(message)) return text

  const parts: OpenAIV1ChatContentPart[] = []
  if (text.trim()) parts.push({ type: 'text', text })
  for (const image of message.referenceImages || []) {
    if (!image.dataUrl) continue
    parts.push({ type: 'image_url', image_url: { url: image.dataUrl } })
  }
  return parts.length ? parts : text
}

/** 目标 #355：附件消息的 parts —— 正文文本在前，其后图片（如有），最后文档 file part。 */
function buildStudioChatAttachmentContent(message: StudioMessage): OpenAIV1ChatMessage['content'] {
  const text = buildStudioChatContextText(message)
  const parts: OpenAIV1ChatContentPart[] = []
  if (text.trim()) parts.push({ type: 'text', text })
  for (const image of message.referenceImages || []) {
    if (!image.dataUrl) continue
    parts.push({ type: 'image_url', image_url: { url: image.dataUrl } })
  }
  for (const attachment of message.chatAttachments || []) {
    if (!attachment.fileId) continue
    parts.push({
      type: 'file',
      file: {
        file_id: attachment.fileId,
        name: attachment.name,
        size: attachment.size,
        mime: attachment.mime,
      },
    })
  }
  return parts.length ? parts : text
}

/** 仅 chat 模式下、带已上传（有 fileId）附件的用户消息走附件通道。 */
function hasChatFileAttachments(message: StudioMessage) {
  return message.role === 'user'
    && message.mode === 'chat'
    && Boolean(message.chatAttachments?.some((attachment) => attachment.fileId))
}

function buildStudioChatContextText(message: StudioMessage) {
  if (message.role === 'user' && message.mode === 'image') return `画图请求：${message.content}`
  if (message.role === 'user' && message.mode === 'search') return `搜索请求：${message.content}`
  if (message.role === 'user' && message.mode === 'file') return `${message.fileKind === 'psd' ? 'PSD' : 'PPT'} 文件请求：${message.content}`
  return message.content
}

function hasChatVisionReferences(message: StudioMessage) {
  return message.role === 'user'
    && message.mode === 'chat'
    && Boolean(message.referenceImages?.some((image) => image.dataUrl))
}
