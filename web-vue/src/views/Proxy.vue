<template>
  <div class="space-y-6">
    <PagePanel class="space-y-5">
      <PanelHeader title="代理模式" align="start">
        <template #copy>
          <p class="mt-1 text-xs text-muted-foreground">
            默认直连；可开启系统代理，或填写固定代理 IP。账号自身配置的代理优先级最高。
          </p>
        </template>
        <template #actions>
          <Button size="sm" variant="outline" :disabled="loading || saving || testing" @click="loadAll">
            {{ loading ? '刷新中...' : '刷新状态' }}
          </Button>
          <Button size="sm" variant="primary" :disabled="loading || saving || !dirty" @click="saveMode">
            {{ saving ? '保存中...' : '保存设置' }}
          </Button>
          <Button size="sm" variant="outline" :disabled="loading || saving || testing" @click="testProxy">
            {{ testing ? '测试中...' : '测试当前代理' }}
          </Button>
        </template>
      </PanelHeader>

      <div class="grid gap-4 lg:grid-cols-[minmax(0,1fr)_20rem]">
        <FormSection density="roomy">
          <p class="ui-field-label">出口模式</p>
          <div class="mt-2 flex flex-wrap gap-2">
            <Button
              v-for="option in modeOptions"
              :key="option.value"
              size="sm"
              :variant="mode === option.value ? 'primary' : 'outline'"
              :disabled="saving"
              @click="mode = option.value"
            >
              {{ option.label }}
            </Button>
          </div>

          <label v-if="mode === 'system'" class="mt-4 flex items-center gap-2 text-xs">
            <Checkbox :model-value="allowSystemProxy" @update:model-value="value => allowSystemProxy = Boolean(value)" />
            允许读取系统代理设置
          </label>

          <label v-if="mode === 'configured'" class="mt-4 block text-xs">
            <span class="ui-field-label">全局代理地址</span>
            <Input
              v-model.trim="configuredProxyUrl"
              block
              placeholder="http://127.0.0.1:7890 或 socks5h://host:1080"
              :disabled="saving"
            />
            <span class="mt-1 block text-xs text-muted-foreground">
              支持 http/https/socks5h，也可直接填写 host:port。留空时回退到环境变量 CHATGPT2API_PROXY_URL。
            </span>
          </label>

          <div class="mt-4 rounded-lg border border-border bg-muted/20 px-3 py-3 text-xs leading-6 text-muted-foreground">
            系统代理会读取服务器/容器的 http_proxy、https_proxy 或 Windows 系统设置；默认不读取，避免误用宿主机代理。
          </div>
          <p v-if="status?.mode_error" class="mt-3 break-all text-xs text-amber-600">{{ status.mode_error }}</p>
          <p v-if="error" class="mt-3 break-all text-xs text-rose-600">{{ error }}</p>
        </FormSection>

        <FormSection density="roomy" surface="background">
          <p class="text-xs text-muted-foreground">当前上游出口</p>
          <div class="mt-3 space-y-1 text-xs">
            <p class="text-sm font-medium text-foreground">{{ statusLabel }}</p>
            <p class="text-muted-foreground">来源：{{ sourceLabel }}</p>
            <p class="break-all text-muted-foreground">本机访问：{{ localAddress }}</p>
          </div>
          <div class="mt-4 border-t border-border pt-3">
            <p class="text-xs text-muted-foreground">代理测试结果</p>
            <div v-if="testResult" class="mt-2 space-y-1 text-xs">
              <p :class="testResult.ok ? 'text-emerald-600' : 'text-rose-600'">
                {{ testResult.ok ? '可用' : '不可用' }}
              </p>
              <p class="text-muted-foreground">HTTP {{ testResult.status || '-' }} · {{ testResult.latency_ms || 0 }}ms</p>
              <p v-if="testResult.error" class="break-all text-rose-600">{{ testResult.error }}</p>
            </div>
            <p v-else class="mt-2 text-xs text-muted-foreground">尚未测试</p>
          </div>
        </FormSection>
      </div>
    </PagePanel>
  </div>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { Button, Checkbox, Input } from 'nanocat-ui'

import FormSection from '@/components/ai/FormSection.vue'
import PagePanel from '@/components/ai/PagePanel.vue'
import PanelHeader from '@/components/ai/PanelHeader.vue'
import { proxyApi, type ProxyTestResult } from '@/api/proxy'
import { useSettingsStore } from '@/stores/settings'
import type { ProxyRuntimeStatus } from '@/types/api'
import { usePageRuntime } from '@/composables/usePageRuntime'
import { usePageVisibilityReload } from '@/composables/usePageQuery'
import { errorMessage } from '@/lib/errorMessage'

defineOptions({ name: 'Proxy' })

type ProxyMode = 'direct' | 'system' | 'configured'

const STATUS_REQUEST_KEY = 'proxy:system-status'
const pageRuntime = usePageRuntime('proxy')
const settingsStore = useSettingsStore()
const loading = ref(false)
const saving = ref(false)
const testing = ref(false)
const error = ref('')
const status = ref<ProxyRuntimeStatus | null>(null)
const testResult = ref<ProxyTestResult | null>(null)
const mode = ref<ProxyMode>('direct')
const configuredProxyUrl = ref('')
const allowSystemProxy = ref(false)
const baseline = ref({ mode: 'direct' as ProxyMode, configuredProxyUrl: '', allowSystemProxy: false })

const modeOptions: Array<{ value: ProxyMode; label: string }> = [
  { value: 'direct', label: '直连' },
  { value: 'system', label: '系统代理' },
  { value: 'configured', label: '代理 IP' },
]

const localAddress = computed(() => {
  if (typeof window === 'undefined') return 'http://127.0.0.1:3000'
  return window.location.origin
})

const dirty = computed(() =>
  mode.value !== baseline.value.mode
  || configuredProxyUrl.value !== baseline.value.configuredProxyUrl
  || allowSystemProxy.value !== baseline.value.allowSystemProxy,
)

const statusLabel = computed(() => {
  if (loading.value && status.value === null) return '读取中...'
  return status.value?.has_proxy ? '已使用代理' : '直连'
})

const sourceLabel = computed(() => {
  const source = String(status.value?.proxy_source || '').trim()
  if (!source) return '未知'
  const labels: Record<string, string> = {
    system: '系统代理',
    direct: '直连',
    configured: '全局代理',
    account: '账号代理',
    account_group: '账号组代理',
    explicit: '指定代理',
    resource: '资源代理',
    default: '兼容默认代理',
  }
  return labels[source] || source
})

async function loadStatus() {
  const sequence = pageRuntime.nextRequest(STATUS_REQUEST_KEY)
  loading.value = true
  error.value = ''
  try {
    const response = await proxyApi.getRuntime()
    if (!pageRuntime.isLatestRequest(STATUS_REQUEST_KEY, sequence)) return
    status.value = response.status
  } catch (caught) {
    if (pageRuntime.isLatestRequest(STATUS_REQUEST_KEY, sequence)) {
      error.value = errorMessage(caught, '读取代理状态失败')
    }
  } finally {
    if (pageRuntime.isLatestRequest(STATUS_REQUEST_KEY, sequence)) {
      loading.value = false
    }
  }
}

async function loadSettings() {
  if (!settingsStore.settings) await settingsStore.loadSettings()
  const runtime = settingsStore.settings?.proxy_runtime
  const nextMode = (runtime?.mode || 'direct') as ProxyMode
  mode.value = nextMode
  configuredProxyUrl.value = runtime?.configured_proxy_url || ''
  allowSystemProxy.value = Boolean(runtime?.allow_system_proxy || nextMode === 'system')
  baseline.value = { mode: nextMode, configuredProxyUrl: configuredProxyUrl.value, allowSystemProxy: allowSystemProxy.value }
}

async function loadAll() {
  await loadSettings()
  await loadStatus()
}

async function saveMode() {
  if (saving.value || !settingsStore.view) return
  saving.value = true
  error.value = ''
  try {
    await settingsStore.updateSettingsPatch({
      proxy_runtime: {
        mode: mode.value,
        allow_system_proxy: allowSystemProxy.value || mode.value === 'system',
        configured_proxy_url: configuredProxyUrl.value,
      },
    })
    baseline.value = { mode: mode.value, configuredProxyUrl: configuredProxyUrl.value, allowSystemProxy: allowSystemProxy.value || mode.value === 'system' }
    await loadStatus()
  } catch (caught) {
    error.value = errorMessage(caught, '保存代理设置失败')
  } finally {
    saving.value = false
  }
}

async function testProxy() {
  if (testing.value) return
  // 先刷新状态，避免保存模式后读到上一次的模式错误。
  await loadStatus()
  if (status.value?.mode_error) {
    error.value = status.value.mode_error
    testResult.value = null
    await loadStatus()
    return
  }
  testing.value = true
  error.value = ''
  try {
    const response = await proxyApi.test('')
    testResult.value = response.result
  } catch (caught) {
    error.value = errorMessage(caught, '代理测试失败')
  } finally {
    testing.value = false
  }
}

usePageVisibilityReload({
  runtime: pageRuntime,
  invalidate: () => pageRuntime.invalidateRequest(STATUS_REQUEST_KEY),
  reload: loadAll,
})

pageRuntime.onActivate(({ initial }) => {
  if (initial) {
    void loadAll()
  }
})
</script>