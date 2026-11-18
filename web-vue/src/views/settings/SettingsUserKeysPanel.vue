<template>
  <div class="space-y-4">
    <div class="flex flex-wrap items-start justify-between gap-3">
      <div>
        <p class="ui-section-title">用户密钥管理</p>
        <p class="mt-1 text-xs text-muted-foreground">
          创建给普通用户使用的调用密钥；可分别控制对话/画图权限、永久额度与并发。
        </p>
        <p class="mt-1 text-xs text-primary">
          额度汇总：对话 {{ totalChatRemaining }} · 画图 {{ totalImageRemaining }}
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
          导出 CSV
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
      <div v-for="(key, index) in newUserKeys" :key="index" class="mt-2 flex items-center gap-2">
        <code class="min-w-0 flex-1 break-all font-mono text-xs">{{ key }}</code>
        <Button size="xs" variant="outline" root-class="shrink-0" @click="$emit('copy', key)">复制</Button>
      </div>
    </div>

    <div v-if="userKeys.length" class="flex flex-wrap items-center gap-2 rounded-xl border border-border bg-card px-3 py-2">
      <label class="flex items-center gap-2 text-sm">
        <Checkbox :model-value="selectAll" @update:model-value="$emit('toggle-select-all')" />
        全选
      </label>
      <span class="text-xs text-muted-foreground">已选 {{ selectedIds.length }} 条</span>
      <div class="ml-auto flex flex-wrap gap-2">
        <Button size="xs" variant="outline" :disabled="userKeyBusy === 'batch'" @click="$emit('batch-enable')">批量启用</Button>
        <Button size="xs" variant="outline" :disabled="userKeyBusy === 'batch'" @click="$emit('batch-disable')">批量禁用</Button>
        <Button size="xs" variant="outline" :disabled="userKeyBusy === 'batch'" @click="$emit('batch-edit')">批量修改</Button>
        <Button size="xs" variant="outline" root-class="text-rose-600" :disabled="userKeyBusy === 'batch'" @click="$emit('batch-delete')">批量删除</Button>
      </div>
    </div>

    <PageLoadingState
      v-if="userKeysLoading"
      compact
      title="正在加载用户密钥"
      description="读取普通用户密钥列表。"
    />
    <StateBlock v-else-if="userKeys.length === 0" compact dashed>
      暂无普通用户密钥。创建后可以分发给只需要画图入口的用户。
    </StateBlock>
    <div v-else class="space-y-2">
      <div
        v-for="item in userKeys"
        :key="item.id"
        class="flex flex-col gap-3 rounded-xl border border-border bg-card px-4 py-3 md:flex-row md:items-center md:justify-between"
        :class="{ 'opacity-60': isExhausted(item) }"
      >
        <div class="flex min-w-0 items-start gap-3">
          <Checkbox
            class="mt-1 shrink-0"
            :model-value="selectedIds.includes(item.id)"
            @update:model-value="$emit('toggle-select', item.id)"
          />
          <div class="min-w-0">
            <div class="flex flex-wrap items-center gap-2">
              <p class="truncate text-sm font-medium text-foreground">{{ item.name || item.id }}</p>
              <StateBadge
                :tone="stateTone(item)"
                size="xs"
                shape="rounded"
              >
                {{ stateLabel(item) }}
              </StateBadge>
              <StateBadge v-if="!item.allow_chat" tone="muted" size="xs" shape="rounded">禁对话</StateBadge>
              <StateBadge v-if="!item.allow_image" tone="muted" size="xs" shape="rounded">禁画图</StateBadge>
            </div>
            <p class="mt-1 text-xs text-muted-foreground">
              对话 {{ quotaText(item.chat_limit, item.chat_used) }} · 画图 {{ quotaText(item.image_limit, item.image_used) }} · 并发 {{ item.concurrency_limit || '不限' }}
            </p>
            <p class="mt-1 text-xs text-muted-foreground">
              创建 {{ formatDateTime(item.created_at) }} · 最近使用 {{ formatDateTime(item.last_used_at) }}
            </p>
          </div>
        </div>
        <div class="flex flex-wrap items-center gap-2">
          <Button
            v-if="item.key_value"
            size="xs"
            variant="outline"
            :disabled="userKeyBusy === item.id"
            @click="$emit('copy', item.key_value)"
          >复制 Key</Button>
          <Button size="xs" variant="outline" :disabled="userKeyBusy === item.id" @click="$emit('edit', item)">编辑</Button>
          <Button size="xs" variant="outline" :disabled="userKeyBusy === item.id" @click="$emit('toggle', item)">
            {{ item.enabled ? '禁用' : '启用' }}
          </Button>
          <Button size="xs" variant="outline" root-class="text-rose-600" :disabled="userKeyBusy === item.id" @click="$emit('delete', item)">删除</Button>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { Button, Checkbox, Input } from 'nanocat-ui'
import type { UserKey } from '@/api/userKeys'
import PageLoadingState from '@/components/ai/PageLoadingState.vue'
import StateBadge from '@/components/ai/StateBadge.vue'
import StateBlock from '@/components/ai/StateBlock.vue'
import { formatDateTime } from '@/views/settings/settingsView'

defineProps<{
  keyword: string
  userKeys: UserKey[]
  selectedIds: string[]
  selectAll: boolean
  totalChatRemaining: number
  totalImageRemaining: number
  userKeysLoading: boolean
  userKeyBusy: string
  newUserKeys: string[]
}>()

defineEmits<{
  load: []
  'update:keyword': [value: string]
  export: []
  create: []
  copy: [value: string]
  edit: [item: UserKey]
  toggle: [item: UserKey]
  delete: [item: UserKey]
  'toggle-select': [id: string]
  'toggle-select-all': []
  'batch-enable': []
  'batch-disable': []
  'batch-edit': []
  'batch-delete': []
}>()

function quotaText(limit: number, used: number): string {
  return limit > 0 ? `${used}/${limit}` : '不限'
}

function isExhausted(item: UserKey): boolean {
  if (!item.enabled) return true
  if (item.chat_limit > 0 && item.chat_used >= item.chat_limit) return true
  if (item.image_limit > 0 && item.image_used >= item.image_limit) return true
  return false
}

function stateTone(item: UserKey): 'success' | 'warning' | 'muted' {
  if (isExhausted(item)) return 'warning'
  return item.enabled ? 'success' : 'muted'
}

function stateLabel(item: UserKey): string {
  if (!item.enabled) return '已禁用'
  if (isExhausted(item)) return '失效'
  return '正常'
}
</script>