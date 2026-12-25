import { nextTick, type Ref } from 'vue'
import { editableFileTasksApi } from '@/api/editableFileTasks'
import { normalizeImageCount } from '@/api/imageTasks'
import type {
  StudioComposeMode,
  StudioConversation,
  StudioFileKind,
  StudioImageCompareSource,
  StudioImageForm,
  StudioMessage,
  StudioReferenceImage,
} from '@/components/studio/types'
import type { useToast } from '@/composables/useToast'
import { createStudioImageTask, runStudioSearchRequest, studioErrorMessage, studioModeRequestErrorFallback, studioModeRetryErrorFallback } from './studioRequestView'
import type { useStudioChatStreamRuntime } from './studioChatStreamRuntime'
import type { useStudioComposerRuntime } from './studioComposerRuntime'
import type { useStudioFileTaskRuntime } from './studioFileTaskRuntime'
import type { useStudioImageTaskRuntime } from './studioImageTaskRuntime'
import type { useStudioMessageRuntime } from './studioMessageRuntime'
import type { useStudioReferenceRuntime } from './studioReferenceRuntime'
import type { useStudioAttachmentRuntime } from './studioAttachmentRuntime'

export type StudioSendRuntimeHooks = {
  activeConversationId: Ref<string>
  ensureConversation: (content?: string) => StudioConversation
  markConversationNotice: (conversationId: string, state: 'done' | 'error' | 'running') => void
  clearConversationNotice: (conversationId: string) => void
  touchConversation: (conversation: StudioConversation) => void
  scheduleScrollToBottom: () => void
}

export type StudioSendRuntimeInput = {
  composerRuntime: ReturnType<typeof useStudioComposerRuntime>
  referenceRuntime: ReturnType<typeof useStudioReferenceRuntime>
  attachmentRuntime: ReturnType<typeof useStudioAttachmentRuntime>
  messageRuntime: ReturnType<typeof useStudioMessageRuntime>
  chatStreamRuntime: ReturnType<typeof useStudioChatStreamRuntime>
  imageTaskRuntime: Pick<ReturnType<typeof useStudioImageTaskRuntime>, 'rememberTask' | 'merge' | 'schedulePoll'>
  fileTaskRuntime: Pick<ReturnType<typeof useStudioFileTaskRuntime>, 'merge' | 'schedulePoll'>
  imageForm: StudioImageForm
  chatModel: Readonly<Ref<string>>
  imageMaxN: Readonly<Ref<number>>
  resolveImageOutputFormatForRequest: (model: string, format: string, withReferences: boolean) => Promise<string>
  toast: Pick<ReturnType<typeof useToast>, 'success' | 'error'>
  hooks: StudioSendRuntimeHooks
}

export type StudioImageEditRequest = {
  prompt: string
  files: File[]
  userContent?: string
  referenceImages?: StudioReferenceImage[]
  assistantContent?: string
  inpaintSource?: StudioImageCompareSource
  imageCount?: number
}

export function useStudioSendRuntime(input: StudioSendRuntimeInput) {
  const {
    chatStreamRuntime,
    composerRuntime,
    hooks,
    imageForm,
    imageTaskRuntime,
    fileTaskRuntime,
    messageRuntime,
    referenceRuntime,
    attachmentRuntime,
    toast,
  } = input

  async function sendMessage() {
    const content = composerRuntime.composerText.value.trim()
    if (!content || composerRuntime.isSending.value || chatStreamRuntime.isStreaming.value) return

    if (composerRuntime.editingMessageId.value) {
      await sendEditedMessage(content)
      return
    }

    const mode = composerRuntime.composeMode.value
    if (!validateFileRequest(mode)) return
    const conversation = hooks.ensureConversation(content)
    const withReferences = mode === 'image' || mode === 'chat' || mode === 'file'
    const files = referenceRuntime.selectedFiles()
    const attachments = referenceRuntime.attachmentNames()
    const referenceImages = withReferences ? referenceRuntime.messageReferenceImages() : []
    const clearReferencesImmediately = mode === 'chat' && referenceImages.length > 0
    if (!guardChatAttachments(mode)) return
    const chatAttachments = mode === 'chat' ? collectChatAttachments() : undefined

    messageRuntime.addMessage(conversation, {
      role: 'user',
      mode,
      content,
      status: 'done',
      fileKind: mode === 'file' ? composerRuntime.fileKind.value : undefined,
      attachments: withReferences && attachments.length ? attachments : undefined,
      referenceImages: buildMessageReferenceImages(referenceImages),
      chatAttachments,
    })
    composerRuntime.composerText.value = ''
    if (clearReferencesImmediately) referenceRuntime.clear()
    if (chatAttachments?.length) attachmentRuntime.dismissAll()
    await runRequestWithComposerState({
      mode,
      conversation,
      prompt: content,
      files,
      requestErrorFallback: studioModeRequestErrorFallback(mode),
      clearReferencesOnSuccess: withReferences && !clearReferencesImmediately,
    })
  }

  async function sendEditedMessage(content: string) {
    const target = messageRuntime.findMessage(composerRuntime.editingMessageId.value)
    if (!target || target.message.role !== 'user') {
      composerRuntime.editingMessageId.value = ''
      return
    }

    const { conversation, message } = target
    const mode = composerRuntime.composeMode.value
    if (!validateFileRequest(mode)) return
    const withReferences = mode === 'image' || mode === 'chat' || mode === 'file'
    const files = referenceRuntime.selectedFiles()
    const attachments = referenceRuntime.attachmentNames()
    const referenceImages = withReferences ? referenceRuntime.messageReferenceImages() : []
    const clearReferencesImmediately = mode === 'chat' && referenceImages.length > 0
    if (!guardChatAttachments(mode)) return
    const chatAttachments = mode === 'chat' ? collectChatAttachments() : undefined
    const editedMessage: StudioMessage = {
      ...message,
      mode,
      content,
      status: 'done',
      error: undefined,
      fileKind: mode === 'file' ? composerRuntime.fileKind.value : undefined,
      attachments: withReferences && attachments.length ? attachments : undefined,
      referenceImages: buildMessageReferenceImages(referenceImages),
      // chat 模式以编辑器当前附件为准（清空即清空）；其它模式沿用原消息。
      chatAttachments: mode === 'chat' ? chatAttachments : message.chatAttachments,
    }

    hooks.activeConversationId.value = conversation.id
    messageRuntime.replaceFromTarget(target, editedMessage)
    composerRuntime.editingMessageId.value = ''
    composerRuntime.composerText.value = ''
    if (clearReferencesImmediately) referenceRuntime.clear()
    if (chatAttachments?.length) attachmentRuntime.dismissAll()
    hooks.clearConversationNotice(conversation.id)

    await runRequestWithComposerState({
      mode,
      conversation,
      prompt: content,
      files,
      requestErrorFallback: studioModeRequestErrorFallback(mode),
      clearReferencesOnSuccess: withReferences && !clearReferencesImmediately,
    })
  }

  async function sendImageEditRequest(request: StudioImageEditRequest) {
    const prompt = request.prompt.trim()
    if (!prompt || composerRuntime.isSending.value || chatStreamRuntime.isStreaming.value) return false

    const userContent = request.userContent?.trim() || prompt
    const conversation = hooks.ensureConversation(userContent)
    hooks.activeConversationId.value = conversation.id
    composerRuntime.cancelMessageEdit(false)
    composerRuntime.activateImageMode()

    messageRuntime.addMessage(conversation, {
      role: 'user',
      mode: 'image',
      content: userContent,
      status: 'done',
      attachments: request.files.length ? request.files.map((file) => file.name).filter(Boolean) : undefined,
      referenceImages: buildMessageReferenceImages(request.referenceImages || []),
    })

    return runRequestWithComposerState({
      mode: 'image',
      conversation,
      prompt,
      files: request.files,
      requestErrorFallback: '图片编辑任务提交失败',
      assistantContent: request.assistantContent,
      inpaintSource: request.inpaintSource,
      imageCount: request.imageCount,
    })
  }

  function fillComposerFromMessage(message: StudioMessage) {
    composerRuntime.cancelMessageEdit(false)
    composerRuntime.fillFromMessage(message)
    // 目标 #355：回填已就绪附件（仅 chat 模式），保证重发/编辑不丢附件。
    if (message.mode === 'chat') attachmentRuntime.restore(message.chatAttachments)
  }

  function editMessage(message: StudioMessage) {
    const target = messageRuntime.findMessage(message.id)
    if (!target || target.message.role !== 'user') return
    hooks.activeConversationId.value = target.conversation.id
    composerRuntime.startEdit(target.message)
    referenceRuntime.clear()
    attachmentRuntime.restore(target.message.chatAttachments)
    if (target.message.mode === 'file' && (target.message.fileKind === 'psd' || target.message.referenceImages?.length)) {
      toast.error('请重新上传原图后提交文件任务')
    }
    hooks.scheduleScrollToBottom()
  }

  async function resendMessage(message: StudioMessage) {
    if (composerRuntime.isSending.value || chatStreamRuntime.isStreaming.value) return
    if (message.mode === 'file') {
      referenceRuntime.clear()
      if (message.fileKind === 'psd' || message.referenceImages?.length) {
        fillComposerFromMessage(message)
        toast.error('请重新上传原图后提交文件任务')
        return
      }
    }
    fillComposerFromMessage(message)
    await nextTick()
    await sendMessage()
  }

  async function retryAssistantMessage(message: StudioMessage) {
    if (composerRuntime.isSending.value || chatStreamRuntime.isStreaming.value) return
    const target = messageRuntime.findMessage(message.id)
    if (!target) return
    const previousUserMessage = messageRuntime.findPreviousUserMessage(target)
    if (!previousUserMessage) return

    if (previousUserMessage.mode === 'file' && (previousUserMessage.fileKind === 'psd' || previousUserMessage.referenceImages?.length)) {
      referenceRuntime.clear()
      fillComposerFromMessage(previousUserMessage)
      toast.error('请重新上传原图后提交文件任务')
      return
    }

    if (previousUserMessage.mode === 'file') referenceRuntime.clear()
    if (previousUserMessage.mode === 'chat') attachmentRuntime.restore(previousUserMessage.chatAttachments)

    hooks.activeConversationId.value = target.conversation.id
    messageRuntime.pruneAfterTarget(target)
    hooks.clearConversationNotice(target.conversation.id)

    await runRequestWithComposerState({
      mode: previousUserMessage.mode,
      conversation: target.conversation,
      prompt: previousUserMessage.content,
      files: [],
      requestErrorFallback: studioModeRetryErrorFallback(previousUserMessage.mode),
      fileKind: previousUserMessage.fileKind,
    })
  }

  async function runRequestWithComposerState(input: {
    mode: StudioComposeMode
    conversation: StudioConversation
    prompt: string
    files: File[]
    requestErrorFallback: string
    clearReferencesOnSuccess?: boolean
    assistantContent?: string
    inpaintSource?: StudioImageCompareSource
    imageCount?: number
    fileKind?: StudioFileKind
  }) {
    composerRuntime.setSending(true)
    try {
      const success = await sendByMode(input.conversation, input.mode, input.prompt, input.files, {
        assistantContent: input.assistantContent,
        inpaintSource: input.inpaintSource,
        imageCount: input.imageCount,
        fileKind: input.fileKind,
      })
      if (success && input.clearReferencesOnSuccess) {
        referenceRuntime.clear()
      }
      return success
    } catch (error) {
      const message = studioErrorMessage(error, input.requestErrorFallback)
      hooks.markConversationNotice(input.conversation.id, 'error')
      messageRuntime.addMessage(input.conversation, {
        role: 'assistant',
        mode: input.mode,
        content: message,
        status: 'error',
        error: message,
      })
      return false
    } finally {
      composerRuntime.setSending(false)
      hooks.scheduleScrollToBottom()
    }
  }

  async function sendByMode(
    conversation: StudioConversation,
    mode: StudioComposeMode,
    prompt: string,
    files: File[],
    imageOptions: {
      assistantContent?: string
      inpaintSource?: StudioImageCompareSource
      imageCount?: number
      fileKind?: StudioFileKind
    } = {},
  ) {
    if (mode === 'chat') {
      await sendTextMessage(conversation)
      return true
    } else if (mode === 'search') {
      return sendSearchMessage(conversation, prompt)
    } else if (mode === 'file') {
      return sendFileMessage(conversation, prompt, imageOptions.fileKind || composerRuntime.fileKind.value)
    } else {
      return sendImageMessage(conversation, prompt, files, imageOptions)
    }
  }

  async function sendTextMessage(conversation: StudioConversation) {
    const assistantMessage = messageRuntime.addMessage(conversation, {
      role: 'assistant',
      mode: 'chat',
      content: '',
      status: 'streaming',
      model: input.chatModel.value,
    })

    await chatStreamRuntime.stream({
      conversation,
      assistantMessage,
      model: input.chatModel.value,
    })
  }

  async function sendSearchMessage(conversation: StudioConversation, prompt: string) {
    const assistantMessage = messageRuntime.addMessage(conversation, {
      role: 'assistant',
      mode: 'search',
      content: '正在搜索...',
      status: 'sending',
      model: 'search',
    })

    try {
      const result = await runStudioSearchRequest(prompt, assistantMessage.id)
      assistantMessage.searchSources = result.sources
      assistantMessage.searchImageGroups = result.imageGroups
      assistantMessage.content = result.content
      assistantMessage.status = 'done'
      hooks.markConversationNotice(conversation.id, 'done')
      return true
    } catch (error) {
      const message = studioErrorMessage(error, '搜索请求失败')
      assistantMessage.status = 'error'
      assistantMessage.content = message
      assistantMessage.error = message
      hooks.markConversationNotice(conversation.id, 'error')
      return false
    } finally {
      hooks.touchConversation(conversation)
      hooks.scheduleScrollToBottom()
    }
  }

  async function sendImageMessage(
    conversation: StudioConversation,
    prompt: string,
    files: File[],
    options: {
      assistantContent?: string
      inpaintSource?: StudioImageCompareSource
      imageCount?: number
    } = {},
  ) {
    const imageCount = normalizeImageCount(options.imageCount ?? imageForm.n, input.imageMaxN.value)
    const assistantMessage = messageRuntime.addMessage(conversation, {
      role: 'assistant',
      mode: 'image',
      content: options.assistantContent || (files.length ? '图像编辑任务已提交' : '图片任务已提交'),
      status: 'queued',
      model: imageForm.model,
      imageSize: imageForm.size,
      imageCount,
      inpaintSource: options.inpaintSource,
    })

    try {
      const requestForm = { ...imageForm, n: imageCount }
      requestForm.outputFormat = await input.resolveImageOutputFormatForRequest(
        requestForm.model, requestForm.outputFormat, files.length > 0,
      )
      requestForm.n = normalizeImageCount(requestForm.n, input.imageMaxN.value)
      assistantMessage.imageCount = requestForm.n
      const task = await createStudioImageTask({
        prompt,
        files,
        imageForm: requestForm,
      })
      assistantMessage.taskId = task.id
      assistantMessage.status = 'running'
      hooks.touchConversation(conversation)
      imageTaskRuntime.rememberTask(task.id)
      imageTaskRuntime.merge([task])
      toast.success('图片任务已提交')
      imageTaskRuntime.schedulePoll()
      return true
    } catch (error) {
      const message = studioErrorMessage(error, '图片任务提交失败')
      assistantMessage.status = 'error'
      assistantMessage.content = message
      assistantMessage.error = message
      hooks.touchConversation(conversation)
      hooks.markConversationNotice(conversation.id, 'error')
      return false
    }
  }

  async function sendFileMessage(
    conversation: StudioConversation,
    prompt: string,
    kind: StudioFileKind,
  ) {
    const label = kind === 'psd' ? 'PSD' : 'PPT'
    const assistantMessage = messageRuntime.addMessage(conversation, {
      role: 'assistant',
      mode: 'file',
      content: `${label} 文件任务已提交`,
      status: 'queued',
      fileKind: kind,
    })

    try {
      const task = await editableFileTasksApi.create({
        kind,
        prompt,
        base64Images: referenceRuntime.references.value.map((reference) => reference.dataUrl).filter(Boolean),
      })
      assistantMessage.fileTaskId = task.id
      assistantMessage.status = task.status === 'success' ? 'done' : task.status === 'error' ? 'error' : task.status
      assistantMessage.error = task.status === 'error' ? task.error : undefined
      hooks.touchConversation(conversation)
      fileTaskRuntime.merge([task])
      if (task.status === 'error') {
        hooks.markConversationNotice(conversation.id, 'error')
        return false
      }
      if (task.status === 'success') {
        hooks.markConversationNotice(conversation.id, 'done')
      } else {
        hooks.markConversationNotice(conversation.id, 'running')
        fileTaskRuntime.schedulePoll()
      }
      toast.success(`${label} 文件任务已提交`)
      return true
    } catch (error) {
      const message = studioErrorMessage(error, '文件任务提交失败')
      assistantMessage.status = 'error'
      assistantMessage.content = message
      assistantMessage.error = message
      hooks.touchConversation(conversation)
      hooks.markConversationNotice(conversation.id, 'error')
      return false
    }
  }

  function validateFileRequest(mode: StudioComposeMode) {
    if (mode !== 'file' || composerRuntime.fileKind.value !== 'psd' || referenceRuntime.references.value.length) {
      return true
    }
    toast.error('PSD 文件任务至少需要上传一张原图')
    return false
  }

  function buildMessageReferenceImages(referenceImages: StudioReferenceImage[]) {
    return referenceImages.length ? referenceImages : undefined
  }

  /**
   * 目标 #355：发送前的附件校验（仅 chat 模式生效，不影响其它模式）。
   * - 有上传中的附件时拦截发送，避免只发正文丢附件；
   * - 有失败附件时拦截并提示移除或重试。
   */
  function guardChatAttachments(mode: StudioComposeMode) {
    if (mode !== 'chat') return true
    if (attachmentRuntime.hasPending()) {
      toast.error('附件还在上传中，请稍候再发送')
      return false
    }
    if (attachmentRuntime.hasFailed()) {
      const detail = attachmentRuntime.failedMessages()[0]
      toast.error(detail ? `附件上传失败：${detail}` : '附件上传失败，请移除后重试')
      return false
    }
    return true
  }

  /** 取已就绪附件快照，写入用户消息（仅 chat 模式）。 */
  function collectChatAttachments() {
    const ready = attachmentRuntime.readyAttachments().map((item) => ({ ...item }))
    return ready.length ? ready : undefined
  }

  return {
    editMessage,
    fillComposerFromMessage,
    resendMessage,
    retryAssistantMessage,
    sendImageEditRequest,
    sendMessage,
  }
}
