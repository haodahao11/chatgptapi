import { defineStore } from 'pinia'
import { ref } from 'vue'
import {
  prepareSettingsForEdit,
  isConfigurationSavedRefreshError,
  PUBLIC_SETTINGS_CHANGED_EVENT,
  settingsApi,
  type SettingsPatch,
} from '@/api/settings'
import { invalidateModelCatalog } from '@/composables/useModelCatalog'
import type { Settings, SettingsMutationResult, SettingsView } from '@/types/api'

export const useSettingsStore = defineStore('settings', () => {
  const settings = ref<Settings | null>(null)
  const view = ref<SettingsView | null>(null)
  const isLoading = ref(false)
  const configurationRestoreWarning = ref('')
  let loadSeq = 0

  async function loadSettings() {
    const seq = ++loadSeq
    isLoading.value = true
    try {
      const nextView = await settingsApi.get()
      if (seq === loadSeq) {
        view.value = nextView
        settings.value = prepareSettingsForEdit(nextView.settings)
      }
    } finally {
      if (seq === loadSeq) isLoading.value = false
    }
  }

  async function updateSettingsPatch(patch: SettingsPatch): Promise<SettingsMutationResult> {
    const revision = view.value?.revision
    if (!revision) {
      throw new Error('设置版本尚未加载，请刷新设置后重试')
    }
    loadSeq += 1
    const response = await settingsApi.updatePartial({
      ...patch,
      revision,
    })
    applyMutationResult(response)
    return response
  }

  function applyMutationResult(response: SettingsMutationResult) {
    view.value = response
    settings.value = prepareSettingsForEdit(response.settings)
    isLoading.value = false
    invalidateModelCatalog()
    if (typeof window !== 'undefined') {
      window.dispatchEvent(new Event(PUBLIC_SETTINGS_CHANGED_EVENT))
    }
  }

  async function restoreConfiguration(payload: string): Promise<SettingsMutationResult> {
    loadSeq += 1
    try {
      const response = await settingsApi.importConfiguration(payload)
      applyMutationResult(response)
      configurationRestoreWarning.value = ''
      return response
    } catch (error) {
      if (isConfigurationSavedRefreshError(error)) {
        configurationRestoreWarning.value = '配置已保存，但运行配置刷新失败。请检查服务日志并重启服务，不要重复导入。'
        // 数据库已经保存，旧版本和旧草稿不能再作为下一次保存的依据。
        view.value = null
        settings.value = null
        isLoading.value = false
      }
      throw error
    }
  }

  return {
    settings,
    view,
    isLoading,
    configurationRestoreWarning,
    loadSettings,
    updateSettingsPatch,
    restoreConfiguration,
  }
})
