import type { Ref } from 'vue'
import type { StudioConversation, StudioConversationBadgeState, StudioConversationLane } from '@/components/studio/types'
import {
  buildStudioConversationTitle,
  createStudioId,
  studioNewConversationTitle,
  type StudioConversationLookup,
} from './studioConversationState'
import type { StudioConversationPersistenceRuntime } from './studioConversationPersistenceRuntime'
import type { StudioConversationSelectionRuntime } from './studioConversationSelectionRuntime'

type StudioConversationLookupRef = {
  value: StudioConversationLookup
}

export type StudioConversationActionsRuntimeHooks = {
  cancelMessageEdit: (clearComposer?: boolean) => void
  resetTasks: (lane: StudioConversationLane) => void
  scheduleScrollToBottom: () => void
}

export type StudioConversationActionsRuntimeInput = {
  conversations: Ref<StudioConversation[]>
  lane: Ref<StudioConversationLane>
  activeConversationId: Ref<string>
  activeConversation: Ref<StudioConversation | null>
  conversationNotices: Ref<Record<string, StudioConversationBadgeState>>
  conversationLookup: StudioConversationLookupRef
  persistenceRuntime: Pick<StudioConversationPersistenceRuntime, 'scheduleConversationNotices' | 'scheduleConversations'>
  selectionRuntime: Pick<StudioConversationSelectionRuntime, 'cancel' | 'select'>
  hooks: StudioConversationActionsRuntimeHooks
}

export function useStudioConversationActionsRuntime(input: StudioConversationActionsRuntimeInput) {
  function laneConversations() {
    return input.conversations.value.filter((item) => item.lane === input.lane.value)
  }

  function ensureConversation(content = '') {
    if (input.activeConversation.value) return input.activeConversation.value
    return createConversation(content)
  }

  function createConversation(seed = '') {
    input.selectionRuntime.cancel()
    input.hooks.cancelMessageEdit(false)
    const seedText = typeof seed === 'string' ? seed : ''
    const now = new Date().toISOString()
    const conversation: StudioConversation = {
      id: createStudioId('studio'),
      title: seedText ? buildStudioConversationTitle(seedText) : studioNewConversationTitle(input.lane.value),
      createdAt: now,
      updatedAt: now,
      lane: input.lane.value,
      messages: [],
    }
    input.conversations.value = [conversation, ...input.conversations.value]
    input.activeConversationId.value = conversation.id
    input.hooks.scheduleScrollToBottom()
    return conversation
  }

  function selectConversation(conversationId: string) {
    input.selectionRuntime.select(conversationId)
  }

  function renameConversation(conversationId: string, title: string) {
    const conversation = input.conversationLookup.value.byId.get(conversationId)
    if (!conversation || conversation.lane !== input.lane.value) return
    const nextTitle = title.trim()
    conversation.title = nextTitle || studioNewConversationTitle(input.lane.value)
    touchConversation(conversation)
  }

  function reorderConversation(sourceId: string, targetId: string) {
    if (!sourceId || !targetId || sourceId === targetId) return
    const laneItems = laneConversations()
    const sourceIndex = laneItems.findIndex((item) => item.id === sourceId)
    const targetIndex = laneItems.findIndex((item) => item.id === targetId)
    if (sourceIndex < 0 || targetIndex < 0) return
    const next = laneItems.slice()
    const [moved] = next.splice(sourceIndex, 1)
    next.splice(targetIndex, 0, moved)
    let laneIndex = 0
    input.conversations.value = input.conversations.value.map((item) => (
      item.lane === input.lane.value ? next[laneIndex++] : item
    ))
    input.persistenceRuntime.scheduleConversations()
  }

  function prepareDeleteConversation(conversationId: string) {
    input.selectionRuntime.cancel()
    const conversation = input.conversationLookup.value.byId.get(conversationId)
    return conversation?.lane === input.lane.value ? conversation : null
  }

  function deleteConversation(conversationId: string) {
    if (!prepareDeleteConversation(conversationId)) return
    const wasActive = input.activeConversationId.value === conversationId
    input.conversations.value = input.conversations.value.filter((item) => item.id !== conversationId)
    clearConversationNotice(conversationId)
    if (wasActive) {
      input.activeConversationId.value = laneConversations()[0]?.id || ''
    }
    if (!laneConversations().length) createConversation()
    input.persistenceRuntime.scheduleConversations()
  }

  function prepareClearHistory() {
    input.selectionRuntime.cancel()
    return laneConversations().length > 0
  }

  function clearHistory() {
    input.hooks.cancelMessageEdit()
    const laneIds = new Set(laneConversations().map((item) => item.id))
    input.conversations.value = input.conversations.value.filter((item) => item.lane !== input.lane.value)
    input.hooks.resetTasks(input.lane.value)
    input.conversationNotices.value = Object.fromEntries(
      Object.entries(input.conversationNotices.value).filter(([id]) => !laneIds.has(id)),
    )
    input.activeConversationId.value = ''
    createConversation()
  }

  function clearCurrentConversation(conversationId?: string) {
    const conversation = conversationId
      ? input.conversationLookup.value.byId.get(conversationId)
      : input.activeConversation.value
    if (!conversation || conversation.lane !== input.lane.value || !conversation.messages.length) return null
    input.hooks.cancelMessageEdit()
    conversation.messages = []
    conversation.title = studioNewConversationTitle(input.lane.value)
    clearConversationNotice(conversation.id)
    touchConversation(conversation)
    input.hooks.resetTasks(input.lane.value)
    input.hooks.scheduleScrollToBottom()
    return conversation
  }

  function touchConversation(conversation: StudioConversation) {
    conversation.updatedAt = new Date().toISOString()
    input.persistenceRuntime.scheduleConversations()
  }

  function markConversationNotice(conversationId: string, state: StudioConversationBadgeState) {
    if (!conversationId) return
    const current = input.conversationNotices.value[conversationId]
    const nextState = current === 'error' && state === 'done' ? current : state
    input.conversationNotices.value = {
      ...input.conversationNotices.value,
      [conversationId]: nextState,
    }
    input.persistenceRuntime.scheduleConversationNotices()
  }

  function clearConversationNotice(conversationId: string) {
    if (!conversationId || !input.conversationNotices.value[conversationId]) return
    const next = { ...input.conversationNotices.value }
    delete next[conversationId]
    input.conversationNotices.value = next
    input.persistenceRuntime.scheduleConversationNotices()
  }

  return {
    clearConversationNotice,
    clearCurrentConversation,
    clearHistory,
    createConversation,
    deleteConversation,
    ensureConversation,
    markConversationNotice,
    prepareClearHistory,
    prepareDeleteConversation,
    renameConversation,
    reorderConversation,
    selectConversation,
    touchConversation,
  }
}
