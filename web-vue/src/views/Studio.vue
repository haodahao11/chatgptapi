<template>
  <div class="studio-workspace" :class="{ 'is-fullscreen': isFullscreen }" :style="workspaceStyle">
    <div class="studio-sidebar-wrap">
      <StudioHistoryPanel
        :lane="conversationLane"
        :conversations="visibleConversations"
        :active-conversation-id="activeConversationId"
        :badges="conversationBadges"
        @create="createConversation"
        @select="selectConversation"
        @rename="renameConversation"
        @delete="deleteConversation"
        @clear="confirmClearHistory"
        @reorder="reorderConversation"
      />

      <div
        class="studio-history-resizer"
        role="separator"
        aria-orientation="vertical"
        title="拖动调整历史栏宽度"
        @pointerdown="startSidebarResize"
      ></div>
    </div>

    <main class="studio-main">
      <div class="chat-header-bar">
        <div class="chat-header-title">
          <Button
            size="sm"
            variant="ghost"
            icon-only
            root-class="chat-header-icon lg:hidden"
            :title="`打开${historyLabel}`"
            :aria-label="`打开${historyLabel}`"
            @click="openMobileHistory"
          >
            <Icon icon="lucide:panel-left-open" class="h-4 w-4" />
          </Button>
          <div class="min-w-0">
            <div class="chat-header-name">{{ activeConversationTitle }}</div>
            <div class="chat-header-subtitle">{{ activeHeaderSubtitle }}</div>
            <div v-if="!authStore.isAdmin" class="chat-header-quota" aria-live="polite">
              <span v-if="conversationLane === 'image'">生图可用 {{ formatQuota(authStore.quota.image_remaining) }}<template v-if="authStore.quota.image_reserved"> · 预留 {{ authStore.quota.image_reserved }}</template><template v-if="authStore.quota.image_needs_review"> · 待核查 {{ authStore.quota.image_needs_review }}</template></span>
              <span v-else>对话可用 {{ formatQuota(authStore.quota.chat_remaining) }}<template v-if="authStore.quota.chat_reserved"> · 预留 {{ authStore.quota.chat_reserved }}</template><template v-if="authStore.quota.chat_needs_review"> · 待核查 {{ authStore.quota.chat_needs_review }}</template></span>
            </div>
          </div>
        </div>

        <div class="chat-header-actions">
          <Button size="sm" variant="outline" root-class="chat-header-action-button" @click="createConversation()">
            <Icon icon="lucide:plus" class="h-3.5 w-3.5" />
            <span class="chat-header-action-label hidden sm:inline">{{ newConversationTitle }}</span>
          </Button>
          <Button
            size="sm"
            variant="outline"
            root-class="chat-header-action-button"
            :disabled="!activeConversation?.messages.length"
            @click="clearCurrentConversation"
          >
            <Icon icon="lucide:trash-2" class="h-3.5 w-3.5" />
            <span class="chat-header-action-label hidden sm:inline">清空</span>
          </Button>
          <Button
            size="sm"
            variant="ghost"
            icon-only
            root-class="chat-header-action-button"
            :title="isFullscreen ? '退出全屏' : '全屏'"
            :aria-label="isFullscreen ? '退出全屏' : '全屏'"
            @click="toggleFullscreen"
          >
            <Icon :icon="isFullscreen ? 'lucide:minimize-2' : 'lucide:maximize-2'" class="h-4 w-4" />
          </Button>
        </div>
      </div>

      <div ref="studioContentRef" class="studio-content-layout">
        <div class="studio-conversation-column">
          <StudioMessageList
            ref="messageListRef"
            :lane="conversationLane"
            :conversation="activeConversation"
            :conversations-count="visibleConversations.length"
            :task-by-id="taskById"
            :file-task-by-id="fileTaskById"
            :fullscreen="isFullscreen"
            @create="createConversation"
            @open-history="openMobileHistory"
            @toggle-fullscreen="toggleFullscreen"
            @retry="retryMessage"
            @edit="editMessage"
            @resend="resendMessage"
            @resume-image-task="resumeImageTask"
            @retry-assistant="retryAssistantMessage"
            @delete-message="deleteMessage"
            @copy-message="copyText"
            @preview="openPreview"
            @reference-image="referenceGeneratedImage"
            @inpaint-image="openInpaintModal"
            @compare-image="openImageCompare"
            @open-search-sources="openSearchSourcePanel"
          />

          <StudioComposer
            v-model:mode="composeMode"
            v-model:text="composerText"
            v-model:file-kind="fileKind"
            :image-form="imageForm"
            :chat-model="modelFormRuntime.chatModel.value"
            :chat-model-options="modelFormRuntime.chatModelOptions.value"
            :image-model-options="imageModelOptions"
            :image-high-resolution-enabled="imageHighResolutionEnabled"
            :image-resolution-tiers="modelFormRuntime.imageResolutionTiers.value"
            :image-max-n="imageMaxN"
            :image-output-formats="modelFormRuntime.imageOutputFormats.value"
            :references="referenceRuntime.references.value"
            :chat-attachments="attachmentRuntime.attachments.value"
            :is-sending="isSending"
            :is-streaming="isStreaming"
            :is-editing="Boolean(editingMessageId)"
            @update:chat-model="modelFormRuntime.chatModel.value = $event"
            @update:image-model="imageForm.model = $event"
            @update:image-size="imageForm.size = $event"
            @update:image-count="setImageCount"
            @update:image-quality="imageForm.quality = $event"
            @update:image-output-format="modelFormRuntime.setImageOutputFormat"
            @update:image-frame-count="imageForm.frameCount = $event"
            @update:image-frame-duration-ms="imageForm.frameDurationMs = $event"
            @submit="sendMessage"
            @stop="stopStreaming"
            @cancel-edit="cancelMessageEdit"
            @add-files="appendFiles"
            @add-attachments="appendAttachments"
            @remove-attachment="attachmentRuntime.remove"
            @remove-reference="referenceRuntime.remove"
            @clear-references="referenceRuntime.clear"
            @preview-reference="referenceRuntime.open"
            @open-prompts="openPromptPicker"
            @open-search-skill="isSearchSkillOpen = true"
            @open-recent-file-tasks="isRecentFileTasksOpen = true"
          />
        </div>

        <Transition name="studio-search-sources">
          <aside
            v-if="activeSearchSourceMessage && isSearchSourceDocked"
            class="studio-search-sources-dock"
            aria-label="参考来源"
          >
            <div class="studio-search-sources-dock-inner">
              <StudioSearchSourcesPanel
                :message="activeSearchSourceMessage"
                :highlighted-source-index="highlightedSearchSourceIndex"
                :highlight-revision="searchSourceHighlightRevision"
                @close="closeSearchSourcePanel"
              />
            </div>
          </aside>
        </Transition>
      </div>
    </main>

    <DrawerShell
      :open="Boolean(activeSearchSourceMessage) && !isSearchSourceDocked"
      max-width="22rem"
      :z-index="220"
      aria-label="参考来源"
      bare
      @close="closeSearchSourcePanel"
    >
      <StudioSearchSourcesPanel
        v-if="activeSearchSourceMessage"
        :message="activeSearchSourceMessage"
        :highlighted-source-index="highlightedSearchSourceIndex"
        :highlight-revision="searchSourceHighlightRevision"
        @close="closeSearchSourcePanel"
      />
    </DrawerShell>

    <StudioMobileHistory
      :open="isMobileHistoryOpen"
      :lane="conversationLane"
      :conversations="visibleConversations"
      :active-conversation-id="activeConversationId"
      :badges="conversationBadges"
      @close="closeMobileHistory"
      @select="selectConversation"
      @delete="deleteConversation"
    />

    <StudioLightbox
      :preview="referenceRuntime.preview.value"
      @close="referenceRuntime.closePreview"
      @copy="copyPreviewImage"
      @download="downloadPreviewImage"
    />
    <StudioInpaintModal
      :source="inpaintTarget?.source || null"
      @close="closeInpaintModal"
      @submit="submitInpaintEdit"
    />
    <StudioImageCompareModal
      :compare="comparePreview"
      @close="comparePreview = null"
    />
    <StudioPromptPicker
      v-if="isPromptPickerOpen"
      :open="isPromptPickerOpen"
      @close="isPromptPickerOpen = false"
      @select="applyPromptTemplate"
    />
    <StudioSearchSkillModal
      v-if="isSearchSkillOpen"
      :open="isSearchSkillOpen"
      @close="isSearchSkillOpen = false"
      @copy="copyText"
    />
    <StudioRecentFileTasksModal
      v-if="isRecentFileTasksOpen"
      :open="isRecentFileTasksOpen"
      @close="isRecentFileTasksOpen = false"
      @deleted="handleFileTaskDeleted"
    />
  </div>
</template>

<script setup lang="ts">
import { Icon } from '@iconify/vue'
import { Button, DrawerShell } from 'nanocat-ui'
import { computed, defineAsyncComponent, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useToast } from '@/composables/useToast'
import { useConfirmDialog } from '@/composables/useConfirmDialog'
import { usePageRuntime } from '@/composables/usePageRuntime'
import { preloadPromptLibrary } from '@/composables/usePromptLibraryRuntime'
import StudioPromptPicker from '@/components/studio/StudioPromptPicker.vue'
import StudioSearchSourcesPanel from '@/components/studio/StudioSearchSourcesPanel.vue'
import { getAuthToken } from '@/api/client'
import { useAuthStore } from '@/stores/auth'
import { writeClipboardImage, writeClipboardText } from '@/lib/clipboard'
import { downloadUrlAsFile } from '@/lib/downloads'
import {
  imageExtensionForMime,
  imageExtensionFromName,
  imageMimeForExtension,
  imageMimeFromUrl,
  normalizeImageMime,
  replaceImageExtension,
  sniffImageBlobMime,
} from '@/lib/imageMime'
import {
  buildStudioConversationLookup,
  buildStudioConversationRuntimeIndex,
  studioConversationDisplayTitle,
  studioLaneLabel,
  studioNewConversationTitle,
  type StudioConversationLookup,
  type StudioConversationRuntimeIndex,
} from '@/views/studio/studioConversationState'
import { studioErrorMessage } from '@/views/studio/studioRequestView'
import { useStudioChatStreamRuntime } from '@/views/studio/studioChatStreamRuntime'
import { useStudioComposerRuntime } from '@/views/studio/studioComposerRuntime'
import { useStudioConversationActionsRuntime } from '@/views/studio/studioConversationActionsRuntime'
import {
  loadStudioConversationPersistenceState,
  useStudioConversationPersistenceRuntime,
} from '@/views/studio/studioConversationPersistenceRuntime'
import { useStudioConversationSelectionRuntime } from '@/views/studio/studioConversationSelectionRuntime'
import { useStudioFileTaskRuntime } from '@/views/studio/studioFileTaskRuntime'
import { useStudioImageTaskRuntime } from '@/views/studio/studioImageTaskRuntime'
import { useStudioLayoutRuntime } from '@/views/studio/studioLayoutRuntime'
import { useStudioMessageRuntime } from '@/views/studio/studioMessageRuntime'
import { hydrateStudioReferenceImages } from '@/views/studio/studioImagePersistence'
import { useStudioModelFormRuntime } from '@/views/studio/studioModelFormRuntime'
import {
  createStudioReferenceFromFile,
  snapshotStudioImageFile,
  toStudioMessageReferenceImage,
  useStudioReferenceRuntime,
} from '@/views/studio/studioReferenceRuntime'
import { useStudioAttachmentRuntime } from '@/views/studio/studioAttachmentRuntime'
import { useStudioScrollRuntime, type StudioMessageListScroller } from '@/views/studio/studioScrollRuntime'
import { useStudioSendRuntime } from '@/views/studio/studioSendRuntime'
import StudioComposer from '@/components/studio/StudioComposer.vue'
import StudioHistoryPanel from '@/components/studio/StudioHistoryPanel.vue'
import StudioMessageList from '@/components/studio/StudioMessageList.vue'
import type {
  StudioConversation,
  StudioConversationBadgeState,
  StudioConversationLane,
  StudioImageAssetView,
  StudioImageComparePreview,
  StudioImageCompareSource,
  StudioMessage,
  StudioReferenceImage,
} from '@/components/studio/types'
import type { PromptLibraryItem } from '@/api/prompts'

defineOptions({ name: 'Studio' })

const StudioLightbox = defineAsyncComponent(() => import('@/components/studio/StudioLightbox.vue'))
const StudioMobileHistory = defineAsyncComponent(() => import('@/components/studio/StudioMobileHistory.vue'))
const StudioInpaintModal = defineAsyncComponent(() => import('@/components/studio/StudioInpaintModal.vue'))
const StudioImageCompareModal = defineAsyncComponent(() => import('@/components/studio/StudioImageCompareModal.vue'))
const StudioSearchSkillModal = defineAsyncComponent(() => import('@/components/studio/StudioSearchSkillModal.vue'))
const StudioRecentFileTasksModal = defineAsyncComponent(() => import('@/components/studio/StudioRecentFileTasksModal.vue'))

const toast = useToast()
const confirmDialog = useConfirmDialog()
const route = useRoute()
const router = useRouter()
const pageRuntime = usePageRuntime('studio')
const composerRuntime = useStudioComposerRuntime()
const referenceRuntime = useStudioReferenceRuntime()
const attachmentRuntime = useStudioAttachmentRuntime()
attachmentRuntime.setTokenProvider(getAuthToken)
const persistedConversationState = loadStudioConversationPersistenceState()
const modelFormRuntime = useStudioModelFormRuntime(computed(() => referenceRuntime.references.value.length > 0))

const composeMode = composerRuntime.composeMode
function isStudioComposeMode(value: unknown): value is 'image' | 'chat' | 'search' | 'file' {
  return value === 'image' || value === 'chat' || value === 'search' || value === 'file'
}

watch(() => route.query.mode, (mode) => {
  if (isStudioComposeMode(mode)) {
    if (composeMode.value !== mode) composeMode.value = mode
    return
  }
  if (route.name === 'studio') {
    void router.replace({ query: { ...route.query, mode: composeMode.value } })
  }
}, { immediate: true })

watch(composeMode, (mode) => {
  if (route.name === 'studio' && route.query.mode !== mode) {
    void router.replace({ query: { ...route.query, mode } })
  }
})

const composerText = composerRuntime.composerText
const fileKind = composerRuntime.fileKind
const editingMessageId = composerRuntime.editingMessageId
const isSending = composerRuntime.isSending
const isPromptPickerOpen = ref(false)
const isSearchSkillOpen = ref(false)
const isRecentFileTasksOpen = ref(false)
const comparePreview = ref<StudioImageComparePreview | null>(null)
const inpaintTarget = ref<{
  asset: StudioImageAssetView
  name: string
  source: StudioImageCompareSource
} | null>(null)
const messageListRef = ref<StudioMessageListScroller | null>(null)
const studioContentRef = ref<HTMLElement | null>(null)
const searchPanelMessageId = ref('')
const highlightedSearchSourceIndex = ref<number | null>(null)
const searchSourceHighlightRevision = ref(0)
const isSearchSourceDocked = ref(false)
const SEARCH_SOURCE_DOCK_MIN_WIDTH_PX = 860
let searchSourceHighlightTimer: number | null = null
let searchSourceLayoutObserver: ResizeObserver | null = null
const scrollRuntime = useStudioScrollRuntime({
  pageRuntime,
  messageListRef,
})
const layoutRuntime = useStudioLayoutRuntime({ scrollRuntime })
const isFullscreen = layoutRuntime.isFullscreen
const isMobileHistoryOpen = layoutRuntime.isMobileHistoryOpen
const workspaceStyle = layoutRuntime.workspaceStyle
const closeMobileHistory = layoutRuntime.closeMobileHistory
const openMobileHistory = layoutRuntime.openMobileHistory
const startSidebarResize = layoutRuntime.startSidebarResize
const toggleFullscreen = layoutRuntime.toggleFullscreen

const imageForm = modelFormRuntime.imageForm
const imageHighResolutionEnabled = modelFormRuntime.imageHighResolutionEnabled
const imageMaxN = modelFormRuntime.imageMaxN
const setImageCount = modelFormRuntime.setImageCount

const conversations = ref<StudioConversation[]>(persistedConversationState.conversations)
const activeImageConversationId = ref(persistedConversationState.activeImageConversationId)
const activeChatConversationId = ref(persistedConversationState.activeChatConversationId)
const conversationLane = computed<StudioConversationLane>(() => composeMode.value === 'image' ? 'image' : 'chat')
const historyLabel = computed(() => `${studioLaneLabel(conversationLane.value)}记录`)
const newConversationTitle = computed(() => studioNewConversationTitle(conversationLane.value))
const visibleConversations = computed(() => conversations.value.filter((item) => item.lane === conversationLane.value))
const activeConversationId = computed({
  get: () => {
    const storedId = conversationLane.value === 'image'
      ? activeImageConversationId.value
      : activeChatConversationId.value
    return visibleConversations.value.some((item) => item.id === storedId)
      ? storedId
      : visibleConversations.value[0]?.id || ''
  },
  set: (id: string) => {
    if (conversationLane.value === 'image') activeImageConversationId.value = id
    else activeChatConversationId.value = id
  },
})
const conversationNotices = ref<Record<string, StudioConversationBadgeState>>(persistedConversationState.conversationNotices)
const conversationLookup = computed<StudioConversationLookup>(() => buildStudioConversationLookup(conversations.value))
const conversationRuntimeIndex = computed<StudioConversationRuntimeIndex>(() => buildStudioConversationRuntimeIndex(conversations.value))
const validConversationIds = computed(() => conversationLookup.value.validIds)
const visibleConversationIds = computed(() => new Set(visibleConversations.value.map((item) => item.id)))
const conversationPersistenceRuntime = useStudioConversationPersistenceRuntime({
  conversations,
  conversationNotices,
  activeImageConversationId,
  activeChatConversationId,
  validConversationIds,
})
const activeConversation = computed(() => {
  return conversationLookup.value.byId.get(activeConversationId.value)
    || visibleConversations.value[0]
    || null
})
const activeSearchSourceMessage = computed(() => {
  if (!searchPanelMessageId.value) return null
  return activeConversation.value?.messages.find((message) => (
    message.id === searchPanelMessageId.value && Boolean(message.searchSources?.length)
  )) || null
})
const imageTaskRuntime = useStudioImageTaskRuntime({
  pageRuntime,
  activeConversation,
  conversationNotices,
  conversationLookup,
  conversationRuntimeIndex,
  hooks: {
    markConversationNotice,
    touchConversation,
    formatError: studioErrorMessage,
    onRefreshError: (message) => {
      toast.error(message)
    },
    onTaskTerminal: () => {
      void useAuthStore().refreshQuota()
    },
  },
})
const fileTaskRuntime = useStudioFileTaskRuntime({
  pageRuntime,
  activeConversation,
  conversationRuntimeIndex,
  hooks: {
    markConversationNotice,
    touchConversation,
    formatError: studioErrorMessage,
    onRefreshError: (message) => {
      toast.error(message)
    },
  },
})
const taskById = imageTaskRuntime.taskById
const fileTaskById = fileTaskRuntime.taskById

function handleFileTaskDeleted(taskId: string) {
  fileTaskRuntime.markDeleted([taskId])
}
const activeRunningTaskCount = computed(() => {
  if (!activeConversationId.value) return 0
  return conversationRuntimeIndex.value.runningCounts[activeConversationId.value] || 0
})
const conversationBadges = imageTaskRuntime.conversationBadges
const chatStreamRuntime = useStudioChatStreamRuntime({
  markConversationNotice,
  touchConversation,
  scheduleScrollToBottom,
})
const isStreaming = chatStreamRuntime.isStreaming
const activeHeaderSubtitle = computed(() => {
  if (isStreaming.value) return '正在回复'
  if (isSending.value) {
    if (composeMode.value === 'search') return '正在搜索'
    if (composeMode.value === 'image') return '正在提交生图任务'
    if (composeMode.value === 'file') return '正在提交文件任务'
    return '正在请求'
  }
  if (activeRunningTaskCount.value > 0) return `处理中 ${activeRunningTaskCount.value}`
  const count = activeConversation.value?.messages.length || 0
  return count ? `${count} 条${conversationLane.value === 'image' ? '记录' : '消息'}` : '准备就绪'
})
const activeConversationTitle = computed(() => activeConversation.value
  ? studioConversationDisplayTitle(activeConversation.value)
  : newConversationTitle.value)

function clearSearchSourceHighlight() {
  highlightedSearchSourceIndex.value = null
  if (searchSourceHighlightTimer !== null) {
    window.clearTimeout(searchSourceHighlightTimer)
    searchSourceHighlightTimer = null
  }
}

function closeSearchSourcePanel() {
  searchPanelMessageId.value = ''
  clearSearchSourceHighlight()
}

function openSearchSourcePanel(messageId: string, sourceIndex?: number) {
  const message = activeConversation.value?.messages.find((candidate) => candidate.id === messageId)
  const sourceCount = message?.searchSources?.length || 0
  if (!message || !sourceCount) return

  searchPanelMessageId.value = message.id
  clearSearchSourceHighlight()
  if (sourceIndex === undefined || sourceIndex < 0 || sourceIndex >= sourceCount) return

  highlightedSearchSourceIndex.value = sourceIndex
  searchSourceHighlightRevision.value += 1
  searchSourceHighlightTimer = window.setTimeout(() => {
    highlightedSearchSourceIndex.value = null
    searchSourceHighlightTimer = null
  }, 1600)
}

function updateSearchSourceLayout(width: number) {
  isSearchSourceDocked.value = width >= SEARCH_SOURCE_DOCK_MIN_WIDTH_PX
}

function bindSearchSourceLayoutObserver() {
  searchSourceLayoutObserver?.disconnect()
  searchSourceLayoutObserver = null
  const element = studioContentRef.value
  if (!element) return

  updateSearchSourceLayout(element.getBoundingClientRect().width)
  if (typeof ResizeObserver === 'undefined') return
  searchSourceLayoutObserver = new ResizeObserver(([entry]) => {
    if (entry) updateSearchSourceLayout(entry.contentRect.width)
  })
  searchSourceLayoutObserver.observe(element)
}

function hydrateActiveConversationReferences() {
  const conversation = activeConversation.value
  if (!conversation?.messages.some((message) => message.referenceImages?.length)) return
  void hydrateStudioReferenceImages([conversation])
    .then(() => conversationPersistenceRuntime.scheduleConversations())
    .catch((error) => console.error('Studio 参考图恢复失败', error))
}

watch([conversationLane, activeConversationId], () => {
  closeSearchSourcePanel()
  hydrateActiveConversationReferences()
})
watch(activeSearchSourceMessage, (message) => {
  if (!message && searchPanelMessageId.value) closeSearchSourcePanel()
})

const messageRuntime = useStudioMessageRuntime({
  conversations,
  activeConversation,
  hooks: {
    touchConversation,
    scheduleScrollToBottom,
  },
})
const conversationSelectionRuntime = useStudioConversationSelectionRuntime({
  activeConversationId,
  validConversationIds: visibleConversationIds,
  hooks: {
    cancelMessageEdit: () => cancelMessageEdit(false),
    clearConversationNotice,
  },
})
const conversationActionsRuntime = useStudioConversationActionsRuntime({
  conversations,
  lane: conversationLane,
  activeConversationId,
  activeConversation,
  conversationNotices,
  conversationLookup,
  persistenceRuntime: conversationPersistenceRuntime,
  selectionRuntime: conversationSelectionRuntime,
  hooks: {
    cancelMessageEdit,
    resetTasks: (lane) => {
      if (lane === 'image') imageTaskRuntime.reset()
      else fileTaskRuntime.reset()
    },
    scheduleScrollToBottom,
  },
})
const sendRuntime = useStudioSendRuntime({
  composerRuntime,
  referenceRuntime,
  attachmentRuntime,
  messageRuntime,
  chatStreamRuntime,
  imageTaskRuntime,
  fileTaskRuntime,
  imageForm,
  chatModel: modelFormRuntime.chatModel,
  imageMaxN,
  resolveImageOutputFormatForRequest: modelFormRuntime.resolveImageOutputFormatForRequest,
  toast,
  hooks: {
    activeConversationId,
    ensureConversation: conversationActionsRuntime.ensureConversation,
    markConversationNotice: conversationActionsRuntime.markConversationNotice,
    clearConversationNotice: conversationActionsRuntime.clearConversationNotice,
    touchConversation: conversationActionsRuntime.touchConversation,
    scheduleScrollToBottom,
  },
})
const retryMessage = sendRuntime.fillComposerFromMessage
const editMessage = sendRuntime.editMessage
const resendMessage = sendRuntime.resendMessage
const retryAssistantMessage = sendRuntime.retryAssistantMessage
const sendImageEditRequest = sendRuntime.sendImageEditRequest
async function sendMessage(...args: Parameters<typeof sendRuntime.sendMessage>) {
  try {
    return await sendRuntime.sendMessage(...args)
  } finally {
    void authStore.refreshQuota()
  }
}
const imageModelOptions = modelFormRuntime.imageModelOptions

function ensureConversation(content = '') {
  return conversationActionsRuntime.ensureConversation(content)
}

function createConversation(seed = '') {
  const conversation = conversationActionsRuntime.createConversation(seed)
  isMobileHistoryOpen.value = false
  return conversation
}

function selectConversation(id: string) {
  conversationActionsRuntime.selectConversation(id)
}

function renameConversation(id: string, title: string) {
  conversationActionsRuntime.renameConversation(id, title)
}

function reorderConversation(sourceId: string, targetId: string) {
  conversationActionsRuntime.reorderConversation(sourceId, targetId)
}

async function deleteConversation(id: string) {
  const conversation = conversationActionsRuntime.prepareDeleteConversation(id)
  if (!conversation) return
  const title = studioConversationDisplayTitle(conversation)
  const ok = await confirmDialog.ask({
    title: `删除${historyLabel.value}`,
    message: `确定删除“${title}”吗？本地${historyLabel.value}会被移除。`,
    confirmText: '删除',
    cancelText: '取消',
  })
  if (!ok) return
  conversationActionsRuntime.deleteConversation(id)
}

async function confirmClearHistory() {
  if (!conversationActionsRuntime.prepareClearHistory()) return
  const filesNote = conversationLane.value === 'image' ? '已生成的图片文件不会删除。' : ''
  const ok = await confirmDialog.ask({
    title: `清空${historyLabel.value}`,
    message: `确定清空当前页面的本地${historyLabel.value}吗？${filesNote}`,
    confirmText: '清空',
    cancelText: '取消',
  })
  if (!ok) return
  conversationActionsRuntime.clearHistory()
  isMobileHistoryOpen.value = false
}

async function clearCurrentConversation() {
  const conversation = activeConversation.value
  if (!conversation?.messages.length) return
  const title = studioConversationDisplayTitle(conversation)
  const ok = await confirmDialog.ask({
    title: `清空当前${historyLabel.value}`,
    message: `确定清空“${title}”中的内容吗？`,
    confirmText: '清空',
    cancelText: '取消',
  })
  if (!ok) return
  conversationActionsRuntime.clearCurrentConversation(conversation.id)
}

function deleteMessage(messageId: string) {
  if (editingMessageId.value === messageId) cancelMessageEdit()
  messageRuntime.deleteActiveMessage(messageId)
}

function cancelMessageEdit(clearComposer = true) {
  composerRuntime.cancelMessageEdit(clearComposer)
}

function touchConversation(conversation: StudioConversation) {
  conversationActionsRuntime.touchConversation(conversation)
}

function markConversationNotice(conversationId: string, state: StudioConversationBadgeState) {
  conversationActionsRuntime.markConversationNotice(conversationId, state)
}

function clearConversationNotice(conversationId: string) {
  conversationActionsRuntime.clearConversationNotice(conversationId)
}

function stopStreaming() {
  chatStreamRuntime.stop()
}

async function appendFiles(files: File[]) {
  const result = await referenceRuntime.append(files)
  if (result.rejected.length) toast.error(result.rejected.join('；'))
  if (result.added && composeMode.value !== 'chat' && composeMode.value !== 'file') composerRuntime.activateImageMode()
}

async function appendAttachments(files: File[]) {
  if (!files.length) return
  const result = await attachmentRuntime.addFiles(files)
  if (result.rejected.length) toast.error(result.rejected.join('；'))
}

function cleanAssetText(value: unknown) {
  return String(value ?? '').trim()
}

function safeImageFilename(value: string, fallback = 'generated-image.png') {
  const cleaned = cleanAssetText(value)
    .replace(/[\\/:*?"<>|]+/g, '_')
    .replace(/\s+/g, '_')
    .replace(/^_+|_+$/g, '')
  return cleaned || fallback
}

function imageAssetFilename(asset: StudioImageAssetView, fallback: string) {
  const pathName = cleanAssetText(asset.path).split('/').filter(Boolean).pop()
  const baseName = pathName || fallback || 'generated-image'
  // 真实扩展名优先级：data URL/资源 URL 的 MIME（gif 由字节魔数推断）> 已存在的图片扩展名。
  // 后端历史实现会把 GIF 字节以 image/png 落盘，所以不能再硬编码 .png。
  const mimeExt = imageExtensionForMime(imageMimeFromUrl(cleanAssetText(asset.url)))
  const ext = mimeExt || imageExtensionFromName(baseName)
  const filename = ext ? replaceImageExtension(baseName, ext) : baseName
  return safeImageFilename(filename)
}

function localImageUrl(path: string) {
  const cleaned = cleanAssetText(path).replace(/^\/+/, '')
  if (!cleaned) return ''
  return `/images/${cleaned.split('/').filter(Boolean).map((part) => encodeURIComponent(part)).join('/')}`
}

function imageAssetSource(asset: StudioImageAssetView) {
  // 预览统一用原图地址：<img> 原生支持 GIF 动图（会直接播放多帧），
  // 只有当资源来自画廊缩略图（后端首帧降级的 image-thumbnails）时才会变成静态首帧。
  return cleanAssetText(asset.url) || localImageUrl(asset.path)
}

function imageCompareSource(asset: StudioImageAssetView, name: string): StudioImageCompareSource | null {
  const src = imageAssetSource(asset)
  if (!src) return null
  const localPath = cleanAssetText(asset.path)
  return {
    src,
    name: cleanAssetText(name) || imageAssetFilename(asset, '生成图片.png'),
    localPath: src.startsWith('/images/') ? (localPath || undefined) : undefined,
  }
}

async function imageAssetToFile(asset: StudioImageAssetView, name: string) {
  const filename = imageAssetFilename(asset, name)
  const source = imageAssetSource(asset)
  if (!source) throw new Error('图片没有可读取的地址')

  const response = /^data:/i.test(source)
    ? await fetch(source)
    : await fetch(source, { credentials: 'same-origin' })
  if (!response.ok) throw new Error(`读取图片失败：HTTP ${response.status}`)

  const blob = await response.blob()
  if (!blob.size) throw new Error('读取到的图片为空')
  if (blob.type && !blob.type.startsWith('image/')) throw new Error('读取到的内容不是图片')

  // 以字节魔数为准（后端可能把 GIF 标成 image/png）：识别出真实 MIME 与扩展名，
  // 否则下载/引用/局部修改拿到的文件会带着错误的 .png + image/png，GIF 会被当成静态图。
  const sniffed = await sniffImageBlobMime(blob)
  const mime = sniffed?.mime || normalizeImageMime(blob.type) || imageMimeForExtension(imageExtensionFromName(filename))
  const ext = sniffed?.ext || imageExtensionForMime(mime) || imageExtensionFromName(filename)
  const finalName = ext ? replaceImageExtension(filename, ext) : filename
  return new File([blob], finalName, { type: mime || blob.type || 'application/octet-stream' })
}

async function messageReferenceImageFromFile(file: File): Promise<StudioReferenceImage> {
  const reference = await createStudioReferenceFromFile(file)
  return toStudioMessageReferenceImage(reference)
}

async function referenceGeneratedImage(asset: StudioImageAssetView, name: string) {
  let file: File
  try {
    file = await imageAssetToFile(asset, name)
  } catch (error) {
    toast.error(studioErrorMessage(error, '引用图片读取失败'))
    return
  }

  const result = await referenceRuntime.append([file])
  if (!result.added) {
    toast.error(result.rejected[0] || '最多只能添加 10 张参考图')
    return
  }
  composerRuntime.activateImageMode()
  toast.success('已引用到输入框')
  scheduleScrollToBottom()
}

function openInpaintModal(asset: StudioImageAssetView, name: string, _message: StudioMessage) {
  const source = imageCompareSource(asset, name)
  if (!source) {
    toast.error('图片没有可用于局部修改的地址')
    return
  }
  inpaintTarget.value = { asset, name, source }
}

function closeInpaintModal() {
  inpaintTarget.value = null
}

function openImageCompare(source: StudioImageCompareSource, asset: StudioImageAssetView, name: string) {
  const after = imageCompareSource(asset, name)
  if (!after) {
    toast.error('新图没有可用于对比的地址')
    return
  }
  comparePreview.value = { before: source, after }
}

async function submitInpaintEdit(payload: { prompt: string; markedImage: File }) {
  const target = inpaintTarget.value
  const prompt = cleanAssetText(payload.prompt)
  if (!target || !prompt) return

  let sourceFile: File
  let markedImageFile: File
  let referenceImage: StudioReferenceImage
  try {
    sourceFile = await imageAssetToFile(target.asset, target.name)
    markedImageFile = await snapshotStudioImageFile(payload.markedImage)
    referenceImage = await messageReferenceImageFromFile(markedImageFile)
  } catch (error) {
    toast.error(studioErrorMessage(error, '局部修改图片读取失败'))
    return
  }

  const requestPrompt = [
    '你会收到两张参考图：第一张是原图，第二张是带蓝色标记的原图。',
    '只修改蓝色标记覆盖的局部区域，蓝色标记只是区域说明，不要出现在最终图片里。',
    '未标记区域尽量保持与第一张原图一致。',
    `局部修改要求：${prompt}`,
  ].join('\n')
  const ok = await sendImageEditRequest({
    prompt: requestPrompt,
    files: [sourceFile, markedImageFile],
    userContent: `局部修改：${prompt}`,
    referenceImages: [referenceImage],
    assistantContent: '局部修改任务已提交',
    inpaintSource: target.source,
    imageCount: 1,
  })
  if (ok) closeInpaintModal()
}

function openPromptPicker() {
  isPromptPickerOpen.value = true
}

function applyPromptTemplate(prompt: PromptLibraryItem) {
  composerText.value = prompt.prompt
  if (composeMode.value === 'image') {
    if (prompt.image_model) imageForm.model = prompt.image_model
    if (prompt.image_size) imageForm.size = prompt.image_size
    if (prompt.image_count != null) setImageCount(prompt.image_count)
  }
  isPromptPickerOpen.value = false
}

function openPreview(src: string, name: string, localPath = '') {
  referenceRuntime.openPreview(src, name, localPath)
}

async function copyText(value: string) {
  if (!value) return
  try {
    await writeClipboardText(value)
    toast.success('已复制')
  } catch {
    toast.error('复制失败')
  }
}

/**
 * 预览图复制：优先把图片本身写入剪贴板（GIF 会降级为首帧 PNG），
 * 浏览器不支持图片剪贴板或读取失败时退回复制图片地址。
 */
async function copyPreviewImage(value: string) {
  if (!value) return
  try {
    const result = await writeClipboardImage(value)
    toast.success(result.sourceMime === 'image/gif' ? 'GIF 已按首帧转为 PNG 复制' : '图片已复制')
    return
  } catch {
    // Fall back to copying the image URL as text.
  }
  await copyText(value)
}

async function downloadPreviewImage() {
  const previewImage = referenceRuntime.preview.value
  if (!previewImage) return
  try {
    await downloadUrlAsFile(previewImage.src, previewImage.name || 'image', { localPath: previewImage.localPath })
    toast.success('已开始下载')
  } catch (error: any) {
    toast.error(`下载失败：${error.message || '无法读取图片文件'}`)
  }
}

function scrollToBottom() {
  scrollRuntime.scrollToBottom()
}

function scheduleScrollToBottom() {
  scrollRuntime.scheduleScrollToBottom()
}

function cancelScheduledScroll() {
  scrollRuntime.cancel()
}

function stopTransientStudioUi() {
  layoutRuntime.stopSidebarResize()
  conversationSelectionRuntime.cancel()
  closeSearchSourcePanel()
  isSearchSkillOpen.value = false
  isRecentFileTasksOpen.value = false
  cancelScheduledScroll()
}

async function resumeImageTask(message: StudioMessage) {
  if (!message.taskId) return
  await imageTaskRuntime.resumePoll(message.taskId)
}

function ensureActiveConversation() {
  if (!visibleConversations.value.length) {
    createConversation()
  } else if (!activeConversationId.value || !visibleConversationIds.value.has(activeConversationId.value)) {
    activeConversationId.value = visibleConversations.value[0]?.id || ''
  }
}

function initializeStudio() {
  ensureActiveConversation()
  void modelFormRuntime.loadModelCatalog()
  scheduleModelCatalogRefresh()
  void preloadPromptLibrary()
  void imageTaskRuntime.refresh()
  imageTaskRuntime.schedulePoll()
  void fileTaskRuntime.refresh()
  fileTaskRuntime.schedulePoll()
}

function activateStudio() {
  void modelFormRuntime.loadModelCatalog()
  scheduleModelCatalogRefresh()
  void imageTaskRuntime.refresh()
  imageTaskRuntime.schedulePoll()
  void fileTaskRuntime.refresh()
  fileTaskRuntime.schedulePoll()
}

function deactivateStudio() {
  cancelModelCatalogRefresh()
  imageTaskRuntime.deactivate()
  fileTaskRuntime.deactivate()
  stopTransientStudioUi()
  conversationPersistenceRuntime.flush()
}

function disposeStudio() {
  cancelModelCatalogRefresh()
  stopTransientStudioUi()
  imageTaskRuntime.dispose()
  fileTaskRuntime.dispose()
  chatStreamRuntime.dispose()
  conversationPersistenceRuntime.flush()
  conversationPersistenceRuntime.dispose()
  conversationSelectionRuntime.dispose()
  layoutRuntime.dispose()
  scrollRuntime.dispose()
}

let modelCatalogRefreshTimer: number | null = null

function cancelModelCatalogRefresh() {
  if (modelCatalogRefreshTimer == null) return
  window.clearInterval(modelCatalogRefreshTimer)
  modelCatalogRefreshTimer = null
}

function scheduleModelCatalogRefresh() {
  cancelModelCatalogRefresh()
  modelCatalogRefreshTimer = window.setInterval(() => {
    void modelFormRuntime.loadModelCatalog()
  }, 5 * 60_000)
}

pageRuntime.onActivate(({ initial }) => {
  if (initial) {
    initializeStudio()
    return
  }
  activateStudio()
})

pageRuntime.onDeactivate(() => {
  deactivateStudio()
})

pageRuntime.onHide(() => {
  deactivateStudio()
})

pageRuntime.onShow(() => {
  activateStudio()
})

const authStore = useAuthStore()

function formatQuota(value: number): string {
  return value < 0 ? '不限' : String(value)
}

onMounted(() => {
  void authStore.checkAuth()
  bindSearchSourceLayoutObserver()
  hydrateActiveConversationReferences()
})

onBeforeUnmount(() => {
  searchSourceLayoutObserver?.disconnect()
  searchSourceLayoutObserver = null
  disposeStudio()
})
</script>

<style scoped>
.studio-workspace {
  --studio-content-width: min(100%, clamp(48rem, 68vw, 78rem));
  --ui-card-border: hsl(var(--border));
  --ui-card-bg: hsl(var(--card));
  --ui-panel-border: hsl(var(--border));
  --ui-panel-bg: hsl(var(--card));
  --ui-control-border: hsl(var(--border));
  --ui-control-bg: hsl(var(--background));
  --ui-control-hover-bg: hsl(var(--secondary));
  --ui-control-hover-border: hsl(var(--foreground) / 0.16);
  --ui-fg-strong: hsl(var(--foreground));
  --ui-fg-muted: hsl(var(--muted-foreground));
  --ui-fg-subtle: hsl(var(--muted-foreground));
  --ui-accent: hsl(var(--foreground));
  --ui-accent-soft: hsl(var(--secondary));
  --ui-accent-strong: hsl(var(--foreground));
  --ui-accent-border: hsl(var(--border));
  --ui-accent-border-strong: hsl(var(--foreground) / 0.22);
  --ui-accent-ring: hsl(var(--foreground) / 0.10);
  --ui-active-border: hsl(var(--foreground) / 0.22);
  --ui-active-bg: hsl(var(--secondary));
  --ui-active-fg: hsl(var(--foreground));
  --ui-divider: hsl(var(--border));
  --ui-danger-fg: rgb(220 38 38);
  --ui-danger-bg: rgb(254 242 242 / 0.88);
  --ui-danger-border: rgb(248 113 113 / 0.35);
  --ui-duration-fast: 150ms;
  --ui-duration-normal: 220ms;
  --ui-ease-out: cubic-bezier(0.16, 1, 0.3, 1);
  display: grid;
  box-sizing: border-box;
  height: auto;
  min-height: 0;
  flex: 1 1 0%;
  grid-template-columns: var(--studio-history-width) minmax(0, 1fr);
  gap: 0.75rem;
  overflow: hidden;
}

.studio-workspace.is-fullscreen {
  position: fixed;
  inset: 0;
  z-index: 180;
  height: 100dvh;
  min-height: 0;
  background: hsl(var(--background));
  padding: 1rem 1.25rem 1.25rem;
}

.studio-sidebar-wrap {
  position: relative;
  min-width: 0;
  min-height: 0;
}

.studio-history-resizer {
  display: none;
  position: absolute;
  top: 0;
  right: -0.5rem;
  bottom: 0;
  z-index: 10;
  width: 0.75rem;
  cursor: col-resize;
  border-radius: 999px;
  touch-action: none;
  transition: background 0.15s;
}

.studio-history-resizer::before {
  position: absolute;
  top: 0.75rem;
  bottom: 0.75rem;
  left: 50%;
  width: 2px;
  transform: translateX(-50%);
  border-radius: 999px;
  background: hsl(var(--foreground) / 0.42);
  content: '';
  opacity: 0;
  transition: opacity 0.15s, background 0.15s;
}

.studio-history-resizer:hover {
  background: transparent;
}

.studio-history-resizer:hover::before,
:global(.studio-resizing) .studio-history-resizer::before {
  background: hsl(var(--primary) / 0.58);
  opacity: 1;
}

.studio-main {
  position: relative;
  display: flex;
  min-width: 0;
  min-height: 0;
  flex-direction: column;
  overflow: hidden;
  border: 1px solid hsl(var(--border));
  border-radius: 1.25rem;
  background: hsl(var(--card) / 0.88);
  box-shadow: 0 16px 44px -36px rgba(15, 23, 42, 0.45);
}

.studio-content-layout {
  display: flex;
  min-width: 0;
  min-height: 0;
  flex: 1 1 auto;
  overflow: hidden;
}

.studio-conversation-column {
  position: relative;
  display: flex;
  min-width: 0;
  min-height: 0;
  flex: 1 1 auto;
  flex-direction: column;
  overflow: hidden;
}

.studio-search-sources-dock {
  display: flex;
  width: 22rem;
  min-width: 0;
  min-height: 0;
  flex: 0 0 22rem;
  justify-content: flex-end;
  overflow: hidden;
  border-left: 1px solid hsl(var(--border));
  background: hsl(var(--card));
}

.studio-search-sources-dock-inner {
  width: 22rem;
  min-width: 22rem;
  height: 100%;
  min-height: 0;
  flex: 0 0 22rem;
}

.studio-search-sources-enter-active,
.studio-search-sources-leave-active {
  transition: flex-basis 220ms cubic-bezier(0.22, 1, 0.36, 1);
  will-change: flex-basis;
}

.studio-search-sources-enter-active .studio-search-sources-dock-inner,
.studio-search-sources-leave-active .studio-search-sources-dock-inner {
  transition: opacity 160ms ease, transform 220ms cubic-bezier(0.22, 1, 0.36, 1);
  will-change: opacity, transform;
}

.studio-search-sources-enter-from,
.studio-search-sources-leave-to {
  flex-basis: 0;
}

.studio-search-sources-enter-from .studio-search-sources-dock-inner,
.studio-search-sources-leave-to .studio-search-sources-dock-inner {
  opacity: 0;
  transform: translateX(0.75rem);
}

.chat-header-bar {
  display: flex;
  min-height: 3.5rem;
  flex: 0 0 auto;
  align-items: center;
  justify-content: space-between;
  gap: 0.75rem;
  border-bottom: 1px solid hsl(var(--border));
  background: hsl(var(--card) / 0.84);
  padding: 0.625rem 0.875rem;
}

.chat-header-title {
  display: flex;
  min-width: 0;
  align-items: center;
  gap: 0.5rem;
}

.chat-header-name {
  min-width: 0;
  max-width: min(32rem, 48vw);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: hsl(var(--foreground));
  font-size: 0.875rem;
  font-weight: 700;
}

.chat-header-subtitle {
  margin-top: 0.125rem;
  color: hsl(var(--muted-foreground));
  font-size: 0.75rem;
  line-height: 1rem;
}

.chat-header-quota {
  margin-top: 0.125rem;
  display: flex;
  gap: 0.375rem;
  color: hsl(var(--primary));
  font-size: 0.6875rem;
  line-height: 1rem;
}

.chat-header-quota-sep {
  color: hsl(var(--muted-foreground));
}

.chat-header-actions {
  display: flex;
  flex: 0 0 auto;
  align-items: center;
  gap: 0.375rem;
}

.chat-header-action-button,
.chat-header-icon {
  border-radius: 0.75rem;
}

:global(.studio-resizing) {
  cursor: col-resize;
  user-select: none;
}

@media (min-width: 1024px) {
  .studio-history-resizer {
    display: block;
  }
}

@media (max-width: 1023px) {
  .studio-workspace {
    grid-template-columns: minmax(0, 1fr);
  }

  .studio-sidebar-wrap {
    display: none;
  }

  .studio-workspace.is-fullscreen {
    height: 100dvh;
  }

  .chat-header-name {
    max-width: 42vw;
  }

}

@media (prefers-reduced-motion: reduce) {
  .studio-search-sources-enter-active,
  .studio-search-sources-leave-active,
  .studio-search-sources-enter-active .studio-search-sources-dock-inner,
  .studio-search-sources-leave-active .studio-search-sources-dock-inner {
    transition: none;
  }
}

</style>
