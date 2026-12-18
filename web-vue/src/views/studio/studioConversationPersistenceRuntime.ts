import { type Ref, watch } from 'vue'
import { getStringPreference, preferenceKeys, setStringPreference } from '@/lib/preferences'
import { scheduleIdleTask, type IdleTaskHandle } from '@/lib/idleTask'
import type { StudioConversation, StudioConversationBadgeState } from '@/components/studio/types'
import {
  loadStudioConversationNotices,
  loadStudioConversations,
  persistStudioConversationNotices,
  persistStudioConversations,
} from './studioConversationState'

type StudioConversationIdSetRef = {
  value: Set<string>
}

export type StudioConversationPersistenceRuntimeInput = {
  conversations: Ref<StudioConversation[]>
  conversationNotices: Ref<Record<string, StudioConversationBadgeState>>
  activeImageConversationId: Ref<string>
  activeChatConversationId: Ref<string>
  validConversationIds: StudioConversationIdSetRef
}

export function loadStudioConversationPersistenceState() {
  return {
    activeImageConversationId: getStringPreference(
      preferenceKeys.studioImageActiveConversationId,
      getStringPreference(preferenceKeys.studioActiveConversationId, ''),
    ),
    activeChatConversationId: getStringPreference(preferenceKeys.studioChatActiveConversationId, ''),
    conversationNotices: loadStudioConversationNotices(),
    conversations: loadStudioConversations(),
  }
}

export type StudioConversationPersistenceRuntime = ReturnType<typeof useStudioConversationPersistenceRuntime>

export function useStudioConversationPersistenceRuntime(input: StudioConversationPersistenceRuntimeInput) {
  let conversationsTimer: number | null = null
  let conversationNoticesTimer: number | null = null
  let activeImageConversationTimer: number | null = null
  let activeChatConversationTimer: number | null = null
  let conversationsIdleTask: IdleTaskHandle | null = null
  let conversationPersistenceQueue: Promise<void> | null = null
  let conversationSavePending = false
  let conversationNoticesIdleTask: IdleTaskHandle | null = null

  function persistConversations(): Promise<void> {
    conversationSavePending = true
    if (conversationPersistenceQueue) return conversationPersistenceQueue
    // 写入期间的多次变更合并为下一份最新快照，避免积压过期保存任务。
    conversationPersistenceQueue = (async () => {
      while (conversationSavePending) {
        conversationSavePending = false
        try {
          await persistStudioConversations(input.conversations.value)
        } catch (error) {
          console.error('Studio 会话保存失败', error)
        }
      }
    })().finally(() => {
      conversationPersistenceQueue = null
      if (conversationSavePending) return persistConversations()
    })
    return conversationPersistenceQueue
  }

  const stopConversationWatch = watch(input.conversations, scheduleConversations)
  const stopConversationNoticeWatch = watch(input.conversationNotices, scheduleConversationNotices)
  const stopActiveImageConversationWatch = watch(input.activeImageConversationId, scheduleActiveImageConversationId)
  const stopActiveChatConversationWatch = watch(input.activeChatConversationId, scheduleActiveChatConversationId)

  function scheduleConversations() {
    if (conversationsTimer !== null) return
    conversationsTimer = window.setTimeout(() => {
      conversationsTimer = null
      conversationsIdleTask?.cancel()
      conversationsIdleTask = scheduleIdleTask(() => {
        conversationsIdleTask = null
        void persistConversations()
      }, 1200)
    }, 300)
  }

  function scheduleConversationNotices() {
    if (conversationNoticesTimer !== null) return
    conversationNoticesTimer = window.setTimeout(() => {
      conversationNoticesTimer = null
      conversationNoticesIdleTask?.cancel()
      conversationNoticesIdleTask = scheduleIdleTask(() => {
        conversationNoticesIdleTask = null
        persistStudioConversationNotices(input.conversationNotices.value, input.validConversationIds.value)
      }, 1200)
    }, 300)
  }

  function scheduleActiveImageConversationId() {
    if (activeImageConversationTimer !== null) {
      window.clearTimeout(activeImageConversationTimer)
    }
    activeImageConversationTimer = window.setTimeout(() => {
      activeImageConversationTimer = null
      setStringPreference(preferenceKeys.studioImageActiveConversationId, input.activeImageConversationId.value)
    }, 200)
  }

  function scheduleActiveChatConversationId() {
    if (activeChatConversationTimer !== null) {
      window.clearTimeout(activeChatConversationTimer)
    }
    activeChatConversationTimer = window.setTimeout(() => {
      activeChatConversationTimer = null
      setStringPreference(preferenceKeys.studioChatActiveConversationId, input.activeChatConversationId.value)
    }, 200)
  }

  function flushConversations() {
    if (conversationsTimer !== null) {
      window.clearTimeout(conversationsTimer)
      conversationsTimer = null
    }
    if (conversationsIdleTask) {
      conversationsIdleTask.flush()
      conversationsIdleTask = null
      return
    }
    void persistConversations()
  }

  function flushConversationNotices() {
    if (conversationNoticesTimer !== null) {
      window.clearTimeout(conversationNoticesTimer)
      conversationNoticesTimer = null
    }
    if (conversationNoticesIdleTask) {
      conversationNoticesIdleTask.flush()
      conversationNoticesIdleTask = null
      return
    }
    persistStudioConversationNotices(input.conversationNotices.value, input.validConversationIds.value)
  }

  function flushActiveImageConversationId() {
    if (activeImageConversationTimer !== null) {
      window.clearTimeout(activeImageConversationTimer)
      activeImageConversationTimer = null
    }
    setStringPreference(preferenceKeys.studioImageActiveConversationId, input.activeImageConversationId.value)
  }

  function flushActiveChatConversationId() {
    if (activeChatConversationTimer !== null) {
      window.clearTimeout(activeChatConversationTimer)
      activeChatConversationTimer = null
    }
    setStringPreference(preferenceKeys.studioChatActiveConversationId, input.activeChatConversationId.value)
  }

  function flush() {
    if (conversationsTimer !== null || conversationsIdleTask) flushConversations()
    if (conversationNoticesTimer !== null || conversationNoticesIdleTask) flushConversationNotices()
    if (activeImageConversationTimer !== null) flushActiveImageConversationId()
    if (activeChatConversationTimer !== null) flushActiveChatConversationId()
  }

  function dispose() {
    stopConversationWatch()
    stopConversationNoticeWatch()
    stopActiveImageConversationWatch()
    stopActiveChatConversationWatch()
    flush()
  }

  return {
    flush,
    scheduleConversationNotices,
    scheduleConversations,
    dispose,
  }
}
