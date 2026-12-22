<template>
  <FormSection title="系统设置备份" description="手动导出 JSON 文件，需要时导入恢复。">
    <div class="space-y-4">
      <p class="text-sm leading-6 text-muted-foreground">
        包含系统设置的开关、参数、API 地址和密码，以及图片存储目标、CPA / Sub2API 连接、提示词源开关和分组配置。
        同时包含已启用和已发现的对话 / 生图模型名称，便于在其他项目复用。账号和用户秘钥请分别在对应管理页面导入导出。
      </p>
      <p class="text-xs leading-5 text-amber-700 dark:text-amber-400">
        文件包含明文 API 密码和访问凭据，请妥善保管。部署环境变量和管理员登录密钥不在此备份中。
      </p>
      <p class="text-xs leading-5 text-muted-foreground">
        不包含账号、用户 Key、图片、附件、任务和日志，不执行定时打包或云端上传。
        导入时按配置 ID 合并：相同 ID 更新，未包含的连接保留；备份中存在的模型清单会一并恢复，旧备份未包含模型清单时保留当前值。恢复后的自动清理将按文件中的策略执行。
      </p>
      <p v-if="hasUnsavedSettings" class="text-xs text-amber-700 dark:text-amber-400">
        请先保存当前修改，再导出或导入系统设置。
      </p>
      <p v-if="savedRefreshWarning" class="text-sm text-amber-700 dark:text-amber-400" role="alert">
        {{ savedRefreshWarning }}
      </p>
      <div class="flex flex-wrap gap-2">
        <Button size="sm" variant="outline" :disabled="disabled" @click="exportSettings">
          {{ action === 'export' ? '导出中...' : '导出系统设置' }}
        </Button>
        <Button size="sm" variant="outline" :disabled="disabled" @click="fileInput?.click()">
          {{ action === 'import' ? '导入中...' : '导入系统设置' }}
        </Button>
        <input ref="fileInput" type="file" accept=".json,application/json" class="hidden" @change="importSettings" />
      </div>
    </div>
  </FormSection>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { Button, FormSection } from 'nanocat-ui'
import { isConfigurationSavedRefreshError, settingsApi } from '@/api/settings'
import { useConfirmDialog } from '@/composables/useConfirmDialog'
import { useToast } from '@/composables/useToast'
import { saveBlob } from '@/lib/downloads'
import { errorMessage } from '@/lib/errorMessage'
import { useSettingsStore } from '@/stores/settings'

const props = defineProps<{ busy: boolean; hasUnsavedSettings: boolean }>()
const emit = defineEmits<{ restored: []; busyChange: [busy: boolean] }>()
const fileInput = ref<HTMLInputElement | null>(null)
const action = ref<'' | 'export' | 'import'>('')
const settingsStore = useSettingsStore()
const savedRefreshWarning = computed(() => settingsStore.configurationRestoreWarning)
const disabled = computed(() => props.busy || props.hasUnsavedSettings || Boolean(action.value) || Boolean(savedRefreshWarning.value))
const confirmDialog = useConfirmDialog()
const toast = useToast()

function setAction(value: typeof action.value) {
  action.value = value
  emit('busyChange', Boolean(value))
}

async function exportSettings() {
  if (disabled.value) return
  setAction('export')
  try {
    const backup = await settingsApi.exportConfiguration()
    const content = JSON.stringify(backup, null, 2)
    const timestamp = new Date().toISOString().replace(/[:.]/g, '-')
    saveBlob(new Blob([content], { type: 'application/json;charset=utf-8' }), 'system-settings-' + timestamp + '.json')
    toast.success('系统设置已导出')
  } catch (error) {
    toast.error(errorMessage(error, '导出系统设置失败'))
  } finally {
    setAction('')
  }
}

async function importSettings(event: Event) {
  const input = event.target as HTMLInputElement
  const file = input.files?.[0]
  input.value = ''
  if (!file || disabled.value) return
  if (!file.size || file.size > 2 * 1024 * 1024) {
    toast.error('请选择非空且不超过 2 MB 的系统设置 JSON 文件')
    return
  }
  setAction('import')
  try {
    const confirmed = await confirmDialog.ask({
      title: '恢复系统设置',
      message: '将合并并应用文件中的配置和密码，相同 ID 的配置会更新；备份中存在的模型清单也会恢复。不会导入或删除账号、用户 Key、图片和日志。是否继续？',
      confirmText: '导入并恢复',
      cancelText: '取消',
    })
    if (!confirmed) return
    const result = await settingsStore.restoreConfiguration(await file.text())
    emit('restored')
    toast.success(result.restart_required ? '系统设置已恢复，部分配置需重启后生效' : '系统设置已恢复')
  } catch (error) {
    if (isConfigurationSavedRefreshError(error)) {
      emit('restored')
      toast.warning(savedRefreshWarning.value, '配置已保存', 10000)
      return
    }
    toast.error(errorMessage(error, '导入系统设置失败'))
  } finally {
    setAction('')
  }
}
</script>
