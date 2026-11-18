<template>
  <div class="space-y-6">
    <PagePanel class="space-y-5">
      <PanelHeader title="系统代理" align="start">
        <template #copy>
          <p class="mt-1 text-xs text-muted-foreground">
            自动读取 Windows 系统代理。系统代理启用后，ChatGPT 上游请求会自动使用它；手动代理配置仅保留后端兼容。
          </p>
        </template>
        <template #actions>
          <Button size="sm" variant="outline" :disabled="loading || testing" @click="loadStatus">
            {{ loading ? '刷新中...' : '刷新状态' }}
          </Button>
          <Button size="sm" variant="primary" :disabled="loading || testing" @click="testSystemProxy">
            {{ testing ? '测试中...' : '测试系统代理' }}
          </Button>
        </template>
      </PanelHeader>

      <div class="grid gap-4 lg:grid-cols-[minmax(0,1fr)_20rem]">
        <FormSection density="roomy">
          <dl class="grid grid-cols-1 gap-4 md:grid-cols-3">
            <div>
              <dt class="ui-field-label">当前状态</dt>
              <dd class="mt-2 text-sm font-medium text-foreground">{{ statusLabel }}</dd>
            </div>
            <div>
              <dt class="ui-field-label">上游出口</dt>
              <dd class="mt-2 text-sm font-medium text-foreground">{{ sourceLabel }}</dd>
            </div>
            <div>
              <dt class="ui-field-label">本机访问</dt>
              <dd class="mt-2 break-all font-mono text-xs text-foreground">{{ localAddress }}</dd>
            </div>
          </dl>
          <div class="mt-4 rounded-lg border border-border bg-muted/20 px-3 py-3 text-xs leading-6 text-muted-foreground">
            代理地址由 Windows「设置 > 网络和 Internet > 代理」自动读取。切换代理软件或端口后，刷新本页即可，不需要在项目中重复填写。
          </div>
          <p v-if="error" class="mt-3 break-all text-xs text-rose-600">{{ error }}</p>
        </FormSection>

        <FormSection density="roomy" surface="background">
          <p class="text-xs text-muted-foreground">系统代理测试结果</p>
          <div v-if="testResult" class="mt-3 space-y-1 text-xs">
            <p :class="testResult.ok ? 'text-emerald-600' : 'text-rose-600'">
              {{ testResult.ok ? '可用' : '不可用' }}
            </p>
            <p class="text-muted-foreground">HTTP {{ testResult.status || '-' }} · {{ testResult.latency_ms || 0 }}ms</p>
            <p v-if="testResult.error" class="break-all text-rose-600">{{ testResult.error }}</p>
          </div>
          <p v-else class="mt-3 text-xs text-muted-foreground">尚未测试</p>
        </FormSection>
      </div>
    </PagePanel>
  </div>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { Button } from 'nanocat-ui'

import FormSection from '@/components/ai/FormSection.vue'
import PagePanel from '@/components/ai/PagePanel.vue'
import PanelHeader from '@/components/ai/PanelHeader.vue'
import { proxyApi, type ProxyTestResult } from '@/api/proxy'
import type { ProxyRuntimeStatus } from '@/types/api'
import { usePageRuntime } from '@/composables/usePageRuntime'
import { usePageVisibilityReload } from '@/composables/usePageQuery'
import { errorMessage } from '@/lib/errorMessage'

defineOptions({ name: 'Proxy' })

const STATUS_REQUEST_KEY = 'proxy:system-status'
const pageRuntime = usePageRuntime('proxy')
const loading = ref(false)
const testing = ref(false)
const error = ref('')
const status = ref<ProxyRuntimeStatus | null>(null)
const testResult = ref<ProxyTestResult | null>(null)

const localAddress = computed(() => {
  if (typeof window === 'undefined') return 'http://127.0.0.1:3000'
  return window.location.origin
})

const statusLabel = computed(() => {
  if (loading.value && status.value === null) return '读取中...'
  return status.value?.has_proxy ? '已启用' : '未检测到系统代理'
})

const sourceLabel = computed(() => {
  const source = String(status.value?.proxy_source || '').trim()
  if (!source) return '未知'
  const labels: Record<string, string> = {
    system: 'Windows 系统代理',
    direct: '直连',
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
      error.value = errorMessage(caught, '读取系统代理状态失败')
    }
  } finally {
    if (pageRuntime.isLatestRequest(STATUS_REQUEST_KEY, sequence)) {
      loading.value = false
    }
  }
}

async function testSystemProxy() {
  if (testing.value) return
  testing.value = true
  error.value = ''
  try {
    const response = await proxyApi.test('')
    testResult.value = response.result
  } catch (caught) {
    error.value = errorMessage(caught, '系统代理测试失败')
  } finally {
    testing.value = false
  }
}

usePageVisibilityReload({
  runtime: pageRuntime,
  invalidate: () => pageRuntime.invalidateRequest(STATUS_REQUEST_KEY),
  reload: loadStatus,
})

pageRuntime.onActivate(({ initial }) => {
  if (initial) {
    void loadStatus()
  }
})
</script>