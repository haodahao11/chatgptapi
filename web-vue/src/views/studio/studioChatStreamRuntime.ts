import { ref } from 'vue'
import type { StudioConversation, StudioConversationBadgeState, StudioMessage } from '@/components/studio/types'
import { streamStudioChatReply, studioErrorMessage } from './studioRequestView'

export type StudioChatStreamRuntimeHooks = {
  touchConversation: (conversation: StudioConversation) => void
  scheduleScrollToBottom: () => void
  markConversationNotice: (conversationId: string, state: StudioConversationBadgeState) => void
}

export type StudioChatStreamInput = {
  conversation: StudioConversation
  assistantMessage: StudioMessage
  model: string
}

export function useStudioChatStreamRuntime(hooks: StudioChatStreamRuntimeHooks) {
  const isStreaming = ref(false)
  let streamController: AbortController | null = null

  function chooseFinalContent(current: string, finalContent: string) {
    const finalText = String(finalContent || '')
    if (!finalText.trim()) return current
    if (!current.trim()) return finalText
    if (finalText === current) return current
    if (finalText.startsWith(current) || current.startsWith(finalText)) return finalText.length >= current.length ? finalText : current
    return finalText.length >= current.length ? finalText : current
  }

  async function stream(input: StudioChatStreamInput) {
    const controller = new AbortController()
    streamController = controller
    isStreaming.value = true

    let pendingDelta = ''
    let deltaFrameId: number | null = null

    const flushPendingDelta = () => {
      if (deltaFrameId !== null) {
        window.cancelAnimationFrame(deltaFrameId)
        deltaFrameId = null
      }
      if (!pendingDelta) return
      input.assistantMessage.content += pendingDelta
      pendingDelta = ''
      hooks.touchConversation(input.conversation)
      hooks.scheduleScrollToBottom()
    }

    const scheduleDeltaFlush = (delta: string) => {
      pendingDelta += delta
      if (deltaFrameId !== null) return
      deltaFrameId = window.requestAnimationFrame(() => {
        deltaFrameId = null
        flushPendingDelta()
      })
    }

    try {
      const result = await streamStudioChatReply({
        conversation: input.conversation,
        currentAssistantId: input.assistantMessage.id,
        model: input.model,
        signal: controller.signal,
        handlers: {
          onDelta: scheduleDeltaFlush,
        },
      })
      flushPendingDelta()
      if (result.finalContent.trim()) {
        input.assistantMessage.content = chooseFinalContent(input.assistantMessage.content, result.finalContent)
      }
      input.assistantMessage.status = 'done'
      if (!input.assistantMessage.content.trim()) input.assistantMessage.content = '上游没有返回内容。'
      hooks.markConversationNotice(input.conversation.id, 'done')
    } catch (error) {
      flushPendingDelta()
      if (controller.signal.aborted) {
        input.assistantMessage.status = 'done'
        if (!input.assistantMessage.content.trim()) input.assistantMessage.content = '已停止。'
        hooks.markConversationNotice(input.conversation.id, 'done')
        return
      }
      const message = studioErrorMessage(error, '对话请求失败')
      input.assistantMessage.status = 'error'
      input.assistantMessage.error = message
      input.assistantMessage.content = input.assistantMessage.content.trim()
        ? `${input.assistantMessage.content}\n\n${message}`
        : message
      hooks.markConversationNotice(input.conversation.id, 'error')
    } finally {
      flushPendingDelta()
      isStreaming.value = false
      streamController = null
      hooks.touchConversation(input.conversation)
    }
  }

  function stop() {
    streamController?.abort()
  }

  function dispose() {
    stop()
  }

  return {
    isStreaming,
    stream,
    stop,
    dispose,
  }
}
