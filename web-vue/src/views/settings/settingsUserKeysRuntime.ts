import { computed, onDeactivated, onScopeDispose, ref } from 'vue'

import { userKeysApi, type UserKey, type UserKeyBatchUpdatePayload, type UserKeyUpdatePayload } from '@/api/userKeys'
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
    chat_limit: 0,
    image_limit: 0,
    concurrency_limit: 0,
  }
}

export function useSettingsUserKeysRuntime(options: SettingsUserKeysRuntimeOptions) {
  const userKeys = ref<UserKey[]>([])
  const userKeyKeyword = ref('')
  const selectedIds = ref<string[]>([])
  const selectAll = ref(false)
  const userKeysLoaded = ref(false)
  const userKeysLoading = ref(false)
  const userKeyBusy = ref('')
  const userKeyModal = ref<'create' | 'edit' | 'batch-edit' | ''>('')
  const editingUserKey = ref<UserKey | null>(null)
  const newUserKeys = ref<string[]>([])
  const userKeyForm = ref<UserKeyForm>(createUserKeyForm())
  const toast = useToast()
  const confirmDialog = useConfirmDialog()
  let rawKeyClearTimer: ReturnType<typeof window.setTimeout> | null = null

  const selectedKeys = computed(() => userKeys.value.filter(item => selectedIds.value.includes(item.id)))
  const totalChatRemaining = computed(() =>
    userKeys.value.reduce((sum, item) => sum + (item.chat_limit > 0 ? Math.max(0, item.chat_limit - item.chat_used) : 0), 0),
  )
  const totalImageRemaining = computed(() =>
    userKeys.value.reduce((sum, item) => sum + (item.image_limit > 0 ? Math.max(0, item.image_limit - item.image_used) : 0), 0),
  )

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

  function upsertUserKey(item: UserKey) {
    const index = userKeys.value.findIndex(candidate => candidate.id === item.id)
    if (index < 0) {
      userKeys.value = [...userKeys.value, item]
      return
    }
    userKeys.value = userKeys.value.map(candidate => candidate.id === item.id ? item : candidate)
  }

  function upsertUserKeys(items: UserKey[]) {
    for (const item of items) upsertUserKey(item)
  }

  function syncSelection() {
    const valid = new Set(userKeys.value.map(item => item.id))
    selectedIds.value = selectedIds.value.filter(id => valid.has(id))
    selectAll.value = userKeys.value.length > 0 && selectedIds.value.length === userKeys.value.length
  }

  onDeactivated(clearNewUserKeys)
  onScopeDispose(clearNewUserKeys)

  const userKeysQuery = usePageQuery({
    runtime: options.runtime,
    key: options.requestKey,
    loading: userKeysLoading,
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
    if (!selectedIds.value.length) {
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
    await userKeysQuery.run(
      () => userKeysApi.list(userKeyKeyword.value),
      {
        apply: (response) => {
          userKeys.value = Array.isArray(response.items) ? response.items : []
          userKeysLoaded.value = true
          syncSelection()
        },
        onError: (message) => {
          userKeys.value = []
          toast.error(message)
        },
      },
    )
  }

  function buildUpdates(form: UserKeyForm): UserKeyUpdatePayload {
    return {
      allow_chat: form.allow_chat,
      allow_image: form.allow_image,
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
        chat_limit: userKeyForm.value.chat_limit,
        image_limit: userKeyForm.value.image_limit,
        concurrency_limit: userKeyForm.value.concurrency_limit,
      })
      upsertUserKeys(response.items)
      revealNewUserKeys(response.raw_keys)
      toast.success(`已创建 ${response.items.length} 条用户密钥`)
      userKeyModal.value = ''
      resetUserKeyForm()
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
      const response = await userKeysApi.update(item.id, updates)
      upsertUserKey(response.item)
      toast.success('用户密钥已更新')
      userKeyModal.value = ''
      resetUserKeyForm()
    } catch (error) {
      toast.error(errorMessage(error, '更新用户密钥失败'))
    } finally {
      userKeyBusy.value = ''
    }
  }

  async function batchUpdateUserKeys() {
    userKeyBusy.value = 'batch'
    const payload: UserKeyBatchUpdatePayload = {
      ids: selectedIds.value,
      all: false,
      updates: buildUpdates(userKeyForm.value),
    }
    try {
      const response = await userKeysApi.batchUpdate(payload)
      upsertUserKeys(response.items)
      toast.success(`已修改 ${response.items.length} 条用户密钥`)
      userKeyModal.value = ''
      resetUserKeyForm()
    } catch (error) {
      toast.error(errorMessage(error, '批量修改失败'))
    } finally {
      userKeyBusy.value = ''
    }
  }

  async function toggleUserKey(item: UserKey) {
    userKeyBusy.value = item.id
    try {
      const response = await userKeysApi.update(item.id, { enabled: !item.enabled })
      upsertUserKey(response.item)
      toast.success(item.enabled ? '用户密钥已禁用' : '用户密钥已启用')
    } catch (error) {
      toast.error(errorMessage(error, '更新用户密钥失败'))
    } finally {
      userKeyBusy.value = ''
    }
  }

  async function setSelectedEnabled(enabled: boolean) {
    if (!selectedIds.value.length) {
      toast.error('请先选择要修改的用户密钥')
      return
    }
    userKeyBusy.value = 'batch'
    try {
      const response = await userKeysApi.batchUpdate({
        ids: selectedIds.value,
        all: false,
        updates: { enabled },
      })
      upsertUserKeys(response.items)
      toast.success(enabled ? `已启用 ${response.items.length} 条` : `已禁用 ${response.items.length} 条`)
    } catch (error) {
      toast.error(errorMessage(error, '批量修改失败'))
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
      syncSelection()
      toast.success('用户密钥已删除')
    } catch (error) {
      toast.error(errorMessage(error, '删除用户密钥失败'))
    } finally {
      userKeyBusy.value = ''
    }
  }

  async function deleteSelectedUserKeys() {
    if (!selectedIds.value.length) {
      toast.error('请先选择要删除的用户密钥')
      return
    }
    const confirmed = await confirmDialog.ask({
      title: '批量删除用户密钥',
      message: `确定删除选中的 ${selectedIds.value.length} 条用户密钥吗？`,
      confirmText: '删除',
      cancelText: '取消',
    })
    if (!confirmed) return
    userKeyBusy.value = 'batch'
    try {
      const response = await userKeysApi.batchDelete({ ids: selectedIds.value, all: false })
      const ids = new Set(response.deleted_ids)
      userKeys.value = userKeys.value.filter(candidate => !ids.has(candidate.id))
      syncSelection()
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
    selectAll.value = !selectAll.value
    selectedIds.value = selectAll.value ? userKeys.value.map(item => item.id) : []
  }

  function toggleSelectItem(id: string) {
    selectedIds.value = selectedIds.value.includes(id)
      ? selectedIds.value.filter(value => value !== id)
      : [...selectedIds.value, id]
    selectAll.value = userKeys.value.length > 0 && selectedIds.value.length === userKeys.value.length
  }

  function invalidate() {
    clearNewUserKeys()
    userKeysQuery.invalidate()
    userKeysLoaded.value = false
  }

  return {
    userKeys,
    userKeyKeyword,
    selectedIds,
    selectAll,
    selectedKeys,
    totalChatRemaining,
    totalImageRemaining,
    userKeysLoaded,
    userKeysLoading,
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
    deleteUserKey,
    deleteSelectedUserKeys,
    toggleSelectAll,
    toggleSelectItem,
    exportUserKeys,
    importUserKeys,
    invalidate,
  }
}
