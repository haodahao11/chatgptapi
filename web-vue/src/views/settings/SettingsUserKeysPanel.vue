<template>
  <div class="space-y-4">
    <div class="flex flex-wrap items-start justify-between gap-3">
      <div>
        <p class="ui-section-title">用户密钥管理</p>
        <p class="mt-1 text-xs text-muted-foreground">
          创建给普通用户使用的调用密钥；可分别控制对话/画图权限、永久额度与并发。
        </p>
        <p class="mt-1 text-xs text-primary">
          可用额度汇总：对话 {{ totalChatRemaining }} · 画图 {{ totalImageRemaining }}
        </p>
        <p class="mt-1 text-xs text-muted-foreground">
          并发只计算正在调用上游的请求；异步生图排队时不占用 User Key 并发名额。
        </p>
      </div>
      <div class="flex flex-wrap items-center gap-2">
        <Input
          :model-value="keyword"
          block
          placeholder="搜索名称 / ID / key"
          class="w-48"
          @update:model-value="value => $emit('update:keyword', String(value))"
          @keyup.enter="$emit('load')"
        />
        <Button size="sm" variant="outline" :disabled="userKeysLoading" @click="$emit('load')">
          搜索
        </Button>
        <Button size="sm" variant="outline" :disabled="userKeyBusy === 'export'" @click="$emit('export')">
          导出 TXT 备份
        </Button>
        <input ref="importInput" type="file" accept=".txt,text/plain" class="hidden" @change="onImportFileChange" />
        <Button size="sm" variant="outline" :disabled="userKeyBusy === 'import'" @click="importInput?.click()">
          {{ userKeyBusy === 'import' ? '导入中...' : '导入 TXT 备份' }}
        </Button>
        <Button size="sm" variant="outline" :disabled="userKeysLoading" @click="$emit('load')">
          {{ userKeysLoading ? '刷新中...' : '刷新密钥' }}
        </Button>
        <Button size="sm" variant="primary" :disabled="userKeyBusy === 'create'" @click="$emit('create')">
          创建用户密钥
        </Button>
      </div>
    </div>

    <div
      v-if="newUserKeys.length"
      class="rounded-xl border border-emerald-200 bg-emerald-50 px-4 py-3 text-sm text-emerald-900"
    >
      <p class="font-medium">新密钥只展示一次，请现在复制保存。</p>
      <div class="mt-2 flex items-center gap-2">
        <span class="text-xs">已创建 {{ newUserKeys.length }} 条密钥</span>
        <Button size="xs" variant="outline" root-class="shrink-0" @click="$emit('copy-all')">复制全部 Key</Button>
      </div>
      <p class="mt-2 break-all font-mono text-xs">{{ newUserKeys.join('\n') }}</p>
    </div>

    <div class="flex flex-wrap items-center gap-x-4 gap-y-3 rounded-xl border border-border bg-card px-3 py-3">
      <label class="flex items-center gap-2 text-xs text-muted-foreground">创建日期
        <Input :model-value="createdDate" type="date" class="w-40" aria-label="按创建日期筛选" @update:model-value="value => emit('update:created-date', String(value))" />
      </label>
      <label class="flex items-center gap-2 text-xs text-muted-foreground">状态
        <select :value="statusFilter" class="h-9 rounded-lg border border-border bg-background px-2 text-sm text-foreground" @change="emit('update:status-filter', ($event.target as HTMLSelectElement).value as UserKeyFilter['status'])">
          <option value="all">全部</option><option value="normal">正常</option><option value="invalid">失效</option>
        </select>
      </label>
      <label class="flex items-center gap-2 text-sm">
        <Checkbox :model-value="selectAll" :disabled="userKeysLoading || Boolean(userKeyBusy)" @update:model-value="$emit('toggle-select-all')" />
        全选筛选结果
      </label>
      <span class="text-xs text-muted-foreground">已选 {{ selectedCount }} 条</span>
      <div class="ml-auto flex flex-wrap items-center gap-2">
        <Button size="xs" variant="outline" :disabled="userKeysLoading || Boolean(userKeyBusy) || !selectedCount" @click="$emit('batch-enable')">批量启用</Button>
        <Button size="xs" variant="outline" :disabled="userKeysLoading || Boolean(userKeyBusy) || !selectedCount" @click="$emit('batch-disable')">批量禁用</Button>
        <Button size="xs" variant="outline" :disabled="userKeysLoading || Boolean(userKeyBusy) || !selectedCount" @click="$emit('batch-edit')">批量修改</Button>
        <Button size="xs" variant="outline" root-class="text-rose-600" :disabled="userKeysLoading || Boolean(userKeyBusy) || !selectedCount" @click="$emit('batch-delete')">批量删除</Button>
        <Button v-if="imagePolicyCooldownEnabled" size="xs" variant="outline" :disabled="userKeysLoading || Boolean(userKeyBusy) || !selectedCount" @click="$emit('batch-cooldown-clear')">批量解除违规</Button>
      </div>
    </div>

    <PageLoadingState
      v-if="userKeysLoading && !userKeys.length"
      compact
      title="正在加载用户密钥"
      description="读取普通用户密钥列表。"
    />
    <StateBlock v-else-if="!userKeys.length && userKeysError" compact dashed>
      {{ userKeysError }}，请点击刷新密钥重试。
    </StateBlock>
    <StateBlock v-else-if="userKeys.length === 0" compact dashed>
      {{ keyword || createdDate || statusFilter !== 'all' ? '当前筛选条件下没有用户密钥。' : '暂无普通用户密钥。创建后可以分发给用户。' }}
    </StateBlock>
    <div v-else class="overflow-x-auto rounded-xl border border-border">
      <table class="w-full min-w-[1120px] border-collapse text-left text-sm">
        <thead class="bg-muted/40 text-xs text-muted-foreground"><tr>
          <th class="w-10 px-3 py-3"></th><th class="px-3 py-3">用户名</th><th class="px-3 py-3">Key</th>
          <th class="px-3 py-3">创建时间</th><th class="px-3 py-3">首次使用时间</th><th class="px-3 py-3">额度（对话 / 画图）</th>
          <th class="whitespace-nowrap px-3 py-3">并发（占用 / 上限）</th><th v-if="imagePolicyCooldownEnabled" class="px-3 py-3">违规冷却</th><th class="px-3 py-3">状态</th><th class="px-3 py-3">操作</th>
        </tr></thead>
        <tbody class="divide-y divide-border">
          <tr v-for="item in userKeys" :key="item.id" :class="{ 'opacity-60': isExhausted(item) }">
            <td class="px-3 py-3"><Checkbox :model-value="selectedIds.includes(item.id)" @update:model-value="$emit('toggle-select', item.id)" /></td>
            <td class="max-w-40 truncate px-3 py-3 font-medium">{{ item.name || '--' }}</td>
            <td class="px-3 py-3 font-mono text-xs text-muted-foreground">{{ keyPreview(item) }}</td>
            <td class="whitespace-nowrap px-3 py-3 text-xs text-muted-foreground">{{ formatDateTime(item.created_at) }}</td>
            <td class="whitespace-nowrap px-3 py-3 text-xs text-muted-foreground">{{ formatDateTime(item.first_used_at) }}</td>
            <td class="whitespace-nowrap px-3 py-3 text-xs text-muted-foreground">
              <div>对话 {{ quotaText(item.chat_limit, item.chat_used) }} · 可用 {{ formatAvailable(item.chat_available) }}</div>
              <div>画图 {{ quotaText(item.image_limit, item.image_used) }} · 可用 {{ formatAvailable(item.image_available) }}</div>
              <div v-if="item.chat_reserved || item.image_reserved" class="text-amber-700 dark:text-amber-400">
                预留 对话 {{ item.chat_reserved }}（待核查 {{ item.chat_needs_review }}） · 画图 {{ item.image_reserved }}（待核查 {{ item.image_needs_review }}）
              </div>
            </td>
            <td class="whitespace-nowrap px-3 py-3 text-xs text-muted-foreground">
              <StateBadge v-if="item.concurrency" :tone="item.concurrency.tone" size="xs" shape="rounded">{{ item.concurrency.label }}</StateBadge>
              <span v-else>未采集</span>
            </td>
            <td v-if="imagePolicyCooldownEnabled" class="min-w-48 px-3 py-3">
              <div class="flex items-center gap-2">
                <button
                  type="button" role="switch" :aria-checked="item.image_cooldown?.status === 'violating'"
                  :aria-label="'违规冷却：' + (item.name || item.id)"
                  :disabled="Boolean(userKeyBusy) || userKeysLoading || item.image_cooldown?.status !== 'violating'"
                  class="relative inline-flex h-5 w-9 shrink-0 items-center rounded-full transition-colors focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary disabled:cursor-not-allowed disabled:opacity-50"
                  :class="item.image_cooldown?.status === 'violating' ? 'bg-rose-600' : 'bg-muted-foreground/40'"
                  @click="$emit('cooldown-clear', item)"
                ><span class="h-4 w-4 rounded-full bg-white shadow transition-transform" :class="item.image_cooldown?.status === 'violating' ? 'translate-x-[18px]' : 'translate-x-0.5'" /></button>
                <StateBadge :tone="item.image_cooldown?.tone || 'muted'" size="xs" shape="rounded">{{ item.image_cooldown?.label || '未违规' }}</StateBadge>
              </div>
              <div v-if="item.image_cooldown?.status === 'violating'" class="mt-1 text-xs text-muted-foreground">
                <div>连续违规 {{ item.image_cooldown.violations }} 次</div>
                <div v-if="item.image_cooldown.blocked_until">恢复：{{ formatDateTime(item.image_cooldown.blocked_until) }}</div>
                <details v-if="item.image_cooldown.last_failure_code" class="mt-1 max-w-72">
                  <summary class="cursor-pointer">最近违规原因</summary>
                  <p class="break-words">{{ item.image_cooldown.last_failure_code }}：{{ item.image_cooldown.last_failure_reason || '上游明确拒绝违规内容' }}</p>
                  <p v-if="item.image_cooldown.triggered_at">触发：{{ formatDateTime(item.image_cooldown.triggered_at) }}</p>
                  <p class="break-all">请求：{{ item.image_cooldown.last_request_id }}</p>
                </details>
              </div>
            </td>
            <td class="px-3 py-3"><StateBadge :tone="stateTone(item)" size="xs" shape="rounded">{{ stateLabel(item) }}</StateBadge></td>

            <td class="px-3 py-3"><div class="flex items-center gap-1.5">
              <Button v-if="item.key_value" size="xs" variant="outline" :disabled="userKeyBusy === item.id" @click="$emit('copy', item.key_value)">复制</Button>
              <Button size="xs" variant="outline" :disabled="userKeyBusy === item.id" @click="$emit('edit', item)">编辑</Button>
              <Button size="xs" variant="outline" :disabled="userKeyBusy === item.id" @click="$emit('toggle', item)">{{ item.enabled ? '禁用' : '启用' }}</Button>
              <Button size="xs" variant="outline" root-class="text-rose-600" :disabled="userKeyBusy === item.id" @click="$emit('delete', item)">删除</Button>
            </div></td>
          </tr>
        </tbody>
      </table>
    </div>
    <p v-if="userKeysError && userKeys.length" class="text-xs text-amber-700 dark:text-amber-400" role="alert">{{ userKeysError }}，当前保留上次加载结果。</p>
    <div v-if="total" class="flex flex-wrap items-center justify-between gap-3 text-sm text-muted-foreground">
      <div class="flex items-center gap-2"><span>每页</span>
        <select :value="pageSize" class="h-8 rounded-md border border-border bg-background px-2 text-foreground" aria-label="每页显示数量" @change="emit('update:page-size', Number(($event.target as HTMLSelectElement).value))">
          <option :value="20">20</option><option :value="50">50</option><option :value="100">100</option><option :value="200">200</option>
        </select><span>条，共 {{ total }} 条</span>
      </div>
      <div class="flex items-center gap-2">
        <Button size="xs" variant="outline" :disabled="currentPage <= 1 || userKeysLoading" @click="emit('page', currentPage - 1)">上一页</Button>
        <span>第 {{ currentPage }} / {{ pageCount }} 页</span>
        <Button size="xs" variant="outline" :disabled="currentPage >= pageCount || userKeysLoading" @click="emit('page', currentPage + 1)">下一页</Button>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref } from 'vue'
import { Button, Checkbox, Input } from 'nanocat-ui'
import type { UserKey, UserKeyFilter } from '@/api/userKeys'
import PageLoadingState from '@/components/ai/PageLoadingState.vue'
import StateBadge from '@/components/ai/StateBadge.vue'
import StateBlock from '@/components/ai/StateBlock.vue'
import { formatDateTime } from '@/views/settings/settingsView'

defineProps<{
  keyword: string
  userKeys: UserKey[]
  selectedIds: string[]
  selectAll: boolean
  selectedCount: number
  createdDate: string
  statusFilter: UserKeyFilter['status']
  currentPage: number
  pageSize: number
  total: number
  pageCount: number
  totalChatRemaining: number
  totalImageRemaining: number
  imagePolicyCooldownEnabled: boolean
  userKeysLoading: boolean
  userKeysError: string
  userKeyBusy: string
  newUserKeys: string[]
}>()

const emit = defineEmits<{
  load: []
  'update:keyword': [value: string]
  'update:created-date': [value: string]
  'update:status-filter': [value: UserKeyFilter['status']]
  'update:page-size': [value: number]
  page: [value: number]
  export: []
  'import-file': [file: File]
  create: []
  copy: [value: string]
  'copy-all': []
  edit: [item: UserKey]
  toggle: [item: UserKey]
  delete: [item: UserKey]
  'toggle-select': [id: string]
  'toggle-select-all': []
  'batch-enable': []
  'batch-disable': []
  'batch-edit': []
  'batch-delete': []
  'cooldown-clear': [item: UserKey]
  'batch-cooldown-clear': []
}>()

const importInput = ref<HTMLInputElement | null>(null)

function onImportFileChange(event: Event) {
  const input = event.target as HTMLInputElement
  const file = input.files?.[0]
  input.value = ''
  if (file) emit('import-file', file)
}

function quotaText(limit: number, used: number): string {
  return limit > 0 ? `${used}/${limit}` : '不限'
}

function formatAvailable(value: number): string {
  return value < 0 ? '不限' : String(value)
}

function isExhausted(item: UserKey): boolean {
  return item.status === 'invalid'
}

function keyPreview(item: UserKey): string {
  const value = item.key_value || item.id
  return value.length > 14 ? `${value.slice(0, 8)}…${value.slice(-4)}` : value
}

function stateTone(item: UserKey): 'success' | 'warning' | 'muted' {
  if (isExhausted(item)) return 'warning'
  return item.enabled ? 'success' : 'muted'
}

function stateLabel(item: UserKey): string {
  return item.status === 'invalid' ? '失效' : '正常'
}
</script>
