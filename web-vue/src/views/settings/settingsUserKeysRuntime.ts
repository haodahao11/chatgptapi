import { computed, onDeactivated, onScopeDispose, ref, watch } from 'vue'

import { userKeysApi, type UserKey, type UserKeyFilter, type UserKeyBatchUpdatePayload, type UserKeyUpdatePayload } from '@/api/userKeys'
import { useConfirmDialog } from '@/composables/useConfirmDialog'
import type { usePageRuntime } from '@/composables/usePageRuntime'
import { usePageQuery } from '@/composables/usePageQuery'
import { useToast } from '@/composables/useToast'
import { writeClipboardText } from '@/lib/clipboard'
import { errorMessage } from '@/lib/errorMessage'

export type UserKeyForm = {
  name: string
  key: string
  count: number
  allow_chat: boolean
  allow_image: boolean
  image_cooldown_enabled: boolean
  chat_limit: number
  image_limit: number
  concurrency_limit: number
}

type SettingsUserKeysRuntimeOptions = {
  runtime: ReturnType<typeof usePageRuntime>
  requestKey: string
}

function createUserKeyForm(): UserKeyForm {
  return {
    name: '',
    key: '',
    count: 1,
    allow_chat: true,
    allow_image: true,
    image_cooldown_enabled: false,
    chat_limit: 0,
    image_limit: 0,
    concurrency_limit: 0,
  }
}

export function useSettingsUserKeysRuntime(options: SettingsUserKeysRuntimeOptions) {
  const userKeys = ref<UserKey[]>([])
  const userKeyKeyword = ref('')
  const selectedIds = ref<string[]>([])
  const allMatchingSelected = ref(false)
  const excludedIds = ref<string[]>([])
  const createdDate = ref('')
  const statusFilter = ref<UserKeyFilter['status']>('all')
  const currentPage = ref(1)
  const pageSize = ref(20)
  const total = ref(0)
  const totalChatRemaining = ref(0)
  const totalImageRemaining = ref(0)
  const loadedFilter = ref<UserKeyFilter | null>(null)
  const pageCount = computed(() => Math.max(1, Math.ceil(total.value / pageSize.value)))
  const selectedCount = computed(() => allMatchingSelected.value
    ? Math.max(0, total.value - excludedIds.value.length) : selectedIds.value.length)
  const selectAll = computed(() => total.value > 0 && selectedCount.value === total.value)
  const visibleSelectedIds = computed(() => allMatchingSelected.value
    ? userKeys.value.filter(item => !excludedIds.value.includes(item.id)).map(item => item.id)
    : selectedIds.value)
  const userKeysLoaded = ref(false)
  const userKeysLoading = ref(false)
  const userKeysError = ref('')
  const userKeyBusy = ref('')
  const userKeyModal = ref<'create' | 'edit' | 'batch-edit' | ''>('')
  const editingUserKey = ref<UserKey | null>(null)
  const newUserKeys = ref<string[]>([])
  const userKeyForm = ref<UserKeyForm>(createUserKeyForm())
  const toast = useToast()
  const confirmDialog = useConfirmDialog()
  let rawKeyClearTimer: ReturnType<typeof window.setTimeout> | null = null

  const selectedKeys = computed(() => userKeys.value.filter(item => visibleSelectedIds.value.includes(item.id)))
  let listController: AbortController | null = null

  function currentFilter(): UserKeyFilter {
    const date = createdDate.value ? new Date(createdDate.value + 'T00:00:00') : new Date()
    return {
      keyword: userKeyKeyword.value, status: statusFilter.value,
      created_date: createdDate.value || null, timezone_offset_minutes: date.getTimezoneOffset(),
    }
  }

  function selectionPayload() {
    return {
      ids: allMatchingSelected.value ? [] : [...selectedIds.value],
      all: allMatchingSelected.value,
      filter: loadedFilter.value ?? currentFilter(), excluded_ids: [...excludedIds.value],
    }
  }

  function resetSelection() {
    selectedIds.value = []
    excludedIds.value = []
    allMatchingSelected.value = false
  }

  function clearNewUserKeys() {
    if (rawKeyClearTimer !== null) {
      window.clearTimeout(rawKeyClearTimer)
      rawKeyClearTimer = null
    }
    newUserKeys.value = []
  }

  function revealNewUserKeys(rawKeys: string[]) {
    clearNewUserKeys()
    newUserKeys.value = rawKeys.filter(Boolean)
    if (!newUserKeys.value.length) return
    rawKeyClearTimer = window.setTimeout(clearNewUserKeys, 120000)
  }

  onDeactivated(clearNewUserKeys)
  onScopeDispose(clearNewUserKeys)

  const userKeysQuery = usePageQuery({
    runtime: options.runtime,
    key: options.requestKey,
    loading: userKeysLoading,
    error: userKeysError,
    errorMessage: '加载用户密钥失败',
  })

  async function copyUserKey(value: string) {
    if (!value) return
    try {
      await writeClipboardText(value)
      toast.success('已复制密钥')
    } catch {
      toast.error('复制失败，请手动复制')
    }
  }

  function resetUserKeyForm() {
    userKeyForm.value = createUserKeyForm()
    editingUserKey.value = null
  }

  function formFromKey(item: UserKey): UserKeyForm {
    return {
      name: item.name || '',
      key: '',
      count: 1,
      allow_chat: item.allow_chat,
      allow_image: item.allow_image,
      image_cooldown_enabled: item.image_cooldown_enabled,
      chat_limit: item.chat_limit,
      image_limit: item.image_limit,
      concurrency_limit: item.concurrency_limit,
    }
  }

  function openUserKeyCreateModal() {
    clearNewUserKeys()
    resetUserKeyForm()
    userKeyModal.value = 'create'
  }

  function openUserKeyEditModal(item: UserKey) {
    editingUserKey.value = item
    userKeyForm.value = formFromKey(item)
    userKeyModal.value = 'edit'
  }

  function openBatchEditModal() {
    if (!selectedCount.value) {
      toast.error('请先选择要修改的用户密钥')
      return
    }
    const first = selectedKeys.value[0]
    userKeyForm.value = first ? formFromKey(first) : createUserKeyForm()
    userKeyForm.value.key = ''
    userKeyForm.value.name = ''
    editingUserKey.value = null
    userKeyModal.value = 'batch-edit'
  }

  function closeUserKeyModal() {
    if (userKeyBusy.value === 'create') return
    if (editingUserKey.value && userKeyBusy.value === editingUserKey.value.id) return
    userKeyModal.value = ''
    resetUserKeyForm()
  }

  async function loadUserKeys() {
    if (!options.runtime.canRun.value) {
      userKeysLoaded.value = false
      return
    }
    listController?.abort()
    const controller = new AbortController()
    listController = controller
    const filter = currentFilter()
    await userKeysQuery.run(
      () => userKeysApi.page({ ...filter, page: currentPage.value, page_size: pageSize.value }, controller.signal),
      {
        apply: (response) => {
          userKeys.value = Array.isArray(response.items) ? response.items : []
          userKeysLoaded.value = true
          total.value = response.total
          loadedFilter.value = filter
          currentPage.value = response.page
          totalChatRemaining.value = response.total_chat_remaining
          totalImageRemaining.value = response.total_image_remaining
        },
        onError: (message) => {
          toast.error(message)
        },
      },
    )
    if (listController === controller) listController = null
  }

  function setPage(page: number) {
    if (page < 1 || page > pageCount.value || page === currentPage.value) return
    currentPage.value = page
    void loadUserKeys()
  }

  watch([createdDate, statusFilter, pageSize], () => {
    currentPage.value = 1
    resetSelection()
    if (options.runtime.canRun.value) void loadUserKeys()
  })
  watch(userKeyKeyword, () => {
    currentPage.value = 1
    resetSelection()
  })

  function buildUpdates(form: UserKeyForm): UserKeyUpdatePayload {
    return {
      allow_chat: form.allow_chat,
      allow_image: form.allow_image,
      image_cooldown_enabled: form.image_cooldown_enabled,
      chat_limit: form.chat_limit,
      image_limit: form.image_limit,
      concurrency_limit: form.concurrency_limit,
    }
  }

  async function createUserKey() {
    userKeyBusy.value = 'create'
    try {
      const response = await userKeysApi.create({
        name: userKeyForm.value.name.trim(),
        count: userKeyForm.value.count,
        allow_chat: userKeyForm.value.allow_chat,
        allow_image: userKeyForm.value.allow_image,
        image_cooldown_enabled: userKeyForm.value.image_cooldown_enabled,
        chat_limit: userKeyForm.value.chat_limit,
        image_limit: userKeyForm.value.image_limit,
        concurrency_limit: userKeyForm.value.concurrency_limit,
      })
      revealNewUserKeys(response.raw_keys)
      toast.success(`已创建 ${response.items.length} 条用户密钥`)
      userKeyModal.value = ''
      resetUserKeyForm()
      await loadUserKeys()
    } catch (error) {
      toast.error(errorMessage(error, '创建用户密钥失败'))
    } finally {
      userKeyBusy.value = ''
    }
  }

  async function updateUserKey() {
    const item = editingUserKey.value
    if (!item) return
    const updates = buildUpdates(userKeyForm.value)
    const nextKey = userKeyForm.value.key.trim()
    if (userKeyForm.value.name.trim() !== item.name) updates.name = userKeyForm.value.name.trim()
    if (nextKey) updates.key = nextKey
    userKeyBusy.value = item.id
    try {
      await userKeysApi.update(item.id, updates)
      toast.success('用户密钥已更新')
      userKeyModal.value = ''
      resetUserKeyForm()
      await loadUserKeys()
    } catch (error) {
      toast.error(errorMessage(error, '更新用户密钥失败'))
    } finally {
      userKeyBusy.value = ''
    }
  }

  async function batchUpdateUserKeys() {
    userKeyBusy.value = 'batch'
    const payload: UserKeyBatchUpdatePayload = {
      ...selectionPayload(),
      updates: buildUpdates(userKeyForm.value),
    }
    try {
      const response = await userKeysApi.batchUpdate(payload)
      toast.success(`已修改 ${response.items.length} 条用户密钥`)
      userKeyModal.value = ''
      resetUserKeyForm()
      resetSelection()
      await loadUserKeys()
    } catch (error) {
      toast.error(errorMessage(error, '批量修改失败'))
    } finally {
      userKeyBusy.value = ''
    }
  }

  async function toggleUserKey(item: UserKey) {
    userKeyBusy.value = item.id
    try {
      await userKeysApi.update(item.id, { enabled: !item.enabled })
      toast.success(item.enabled ? '用户密钥已禁用' : '用户密钥已启用')
      await loadUserKeys()
    } catch (error) {
      toast.error(errorMessage(error, '更新用户密钥失败'))
    } finally {
      userKeyBusy.value = ''
    }
  }

  async function setSelectedEnabled(enabled: boolean) {
    if (!selectedCount.value) {
      toast.error('请先选择要修改的用户密钥')
      return
    }
    userKeyBusy.value = 'batch'
    try {
      const response = await userKeysApi.batchUpdate({
        ...selectionPayload(),
        updates: { enabled },
      })
      resetSelection()
      await loadUserKeys()
      toast.success(enabled ? `已启用 ${response.items.length} 条` : `已禁用 ${response.items.length} 条`)
    } catch (error) {
      toast.error(errorMessage(error, '批量修改失败'))
    } finally {
      userKeyBusy.value = ''
    }
  }

  async function updateImageCooldown(item: UserKey | null, updates: UserKeyUpdatePayload) {
    if (userKeyBusy.value || (!item && !selectedCount.value)) return
    userKeyBusy.value = item?.id || 'batch'
    try {
      const response = item
        ? await userKeysApi.update(item.id, updates)
        : await userKeysApi.batchUpdate({ ...selectionPayload(), updates })
      const changed = 'item' in response ? [response.item] : response.items
      const byId = new Map(changed.map(value => [value.id, value]))
      // 操作响应已包含新状态，只合并当前页，避免再请求一次列表。
      userKeys.value = userKeys.value.map(value => {
        const next = byId.get(value.id)
        return next ? { ...value, ...next, key_value: value.key_value, concurrency: value.concurrency } : value
      })
      if (!item) resetSelection()
      toast.success(updates.clear_image_cooldown ? '已解除冷却并清零违规次数' : '违规冷却开关已更新')
    } catch (error) {
      toast.error(errorMessage(error, '更新违规冷却失败'))
    } finally {
      userKeyBusy.value = ''
    }
  }

  async function deleteUserKey(item: UserKey) {
    const confirmed = await confirmDialog.ask({
      title: '删除用户密钥',
      message: `确定删除用户密钥「${item.name || item.id}」吗？删除后这条密钥将无法继续调用接口。`,
      confirmText: '删除',
      cancelText: '取消',
    })
    if (!confirmed) return
    userKeyBusy.value = item.id
    try {
      const response = await userKeysApi.delete(item.id)
      userKeys.value = userKeys.value.filter(candidate => !response.deleted_ids.includes(candidate.id))
      selectedIds.value = selectedIds.value.filter(id => !response.deleted_ids.includes(id))
      excludedIds.value = excludedIds.value.filter(id => !response.deleted_ids.includes(id))
      toast.success('用户密钥已删除')
      await loadUserKeys()
    } catch (error) {
      toast.error(errorMessage(error, '删除用户密钥失败'))
    } finally {
      userKeyBusy.value = ''
    }
  }

  async function deleteSelectedUserKeys() {
    if (!selectedCount.value) {
      toast.error('请先选择要删除的用户密钥')
      return
    }
    const confirmed = await confirmDialog.ask({
      title: '批量删除用户密钥',
      message: `确定删除选中的 ${selectedCount.value} 条用户密钥吗？`,
      confirmText: '删除',
      cancelText: '取消',
    })
    if (!confirmed) return
    userKeyBusy.value = 'batch'
    try {
      const response = await userKeysApi.batchDelete(selectionPayload())
      resetSelection()
      await loadUserKeys()
      toast.success(`已删除 ${response.deleted_ids.length} 条用户密钥`)
    } catch (error) {
      toast.error(errorMessage(error, '批量删除失败'))
    } finally {
      userKeyBusy.value = ''
    }
  }

  async function exportUserKeys() {
    userKeyBusy.value = 'export'
    try {
      const content = await userKeysApi.export(userKeyKeyword.value)
      const blob = new Blob(['\ufeff' + content], { type: 'text/plain;charset=utf-8' })
      const url = URL.createObjectURL(blob)
      const link = document.createElement('a')
      link.href = url
      link.download = 'chatgptapi-user-keys.txt'
      link.click()
      URL.revokeObjectURL(url)
      toast.success('用户密钥 TXT 备份已导出')
    } catch (error) {
      toast.error(errorMessage(error, '导出用户密钥失败'))
    } finally {
      userKeyBusy.value = ''
    }
  }

  async function importUserKeys(file: File) {
    if (file.size > 2_000_000) {
      toast.error('备份文件不能超过 2 MB')
      return
    }
    const confirmed = await confirmDialog.ask({
      title: '导入用户密钥备份',
      message: '已有相同 Key 的记录会更新名称、额度、状态及时间；不存在的 Key 会新增。确认继续吗？',
      confirmText: '导入并更新',
      cancelText: '取消',
    })
    if (!confirmed) return
    userKeyBusy.value = 'import'
    try {
      const content = await file.text()
      const response = await userKeysApi.import(content)
      await loadUserKeys()
      toast.success(`已导入或更新 ${response.items.length} 条用户密钥`)
    } catch (error) {
      toast.error(errorMessage(error, '导入用户密钥失败'))
    } finally {
      userKeyBusy.value = ''
    }
  }

  async function copyAllNewUserKeys() {
    if (!newUserKeys.value.length) return
    try {
      await writeClipboardText(newUserKeys.value.join('\n'))
      toast.success(`已复制全部 ${newUserKeys.value.length} 条密钥`)
    } catch {
      toast.error('复制失败，请检查浏览器剪贴板权限')
    }
  }

  function toggleSelectAll() {
    if (userKeysLoading.value || userKeyBusy.value) return
    const select = !selectAll.value
    resetSelection()
    allMatchingSelected.value = select
  }

  function toggleSelectItem(id: string) {
    if (userKeysLoading.value || userKeyBusy.value) return
    if (allMatchingSelected.value) {
      excludedIds.value = excludedIds.value.includes(id)
        ? excludedIds.value.filter(value => value !== id) : [...excludedIds.value, id]
      return
    }
    selectedIds.value = selectedIds.value.includes(id)
      ? selectedIds.value.filter(value => value !== id)
      : [...selectedIds.value, id]
  }

  function invalidate() {
    clearNewUserKeys()
    userKeysQuery.invalidate()
    listController?.abort()
    listController = null
    userKeysLoaded.value = false
  }

  return {
    userKeys,
    userKeyKeyword,
    selectedIds: visibleSelectedIds,
    selectedCount,
    createdDate, statusFilter, currentPage, pageSize, total, pageCount, setPage,
    selectAll,
    selectedKeys,
    totalChatRemaining,
    totalImageRemaining,
    userKeysLoaded,
    userKeysLoading,
    userKeysError,
    userKeyBusy,
    userKeyModal,
    editingUserKey,
    newUserKeys,
    userKeyForm,
    copyUserKey,
    copyAllNewUserKeys,
    resetUserKeyForm,
    openUserKeyCreateModal,
    openUserKeyEditModal,
    openBatchEditModal,
    closeUserKeyModal,
    loadUserKeys,
    createUserKey,
    updateUserKey,
    batchUpdateUserKeys,
    toggleUserKey,
    setSelectedEnabled,
    updateImageCooldown,
    deleteUserKey,
    deleteSelectedUserKeys,
    toggleSelectAll,
    toggleSelectItem,
    exportUserKeys,
    importUserKeys,
    invalidate,
  }
}
