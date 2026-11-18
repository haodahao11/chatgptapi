<template>
  <div class="flex flex-wrap items-center gap-1">
    <MetaChip
      :tone="quotaTone"
      size="xs"
      strong
      chip-class="min-w-[2.75rem] font-mono tabular-nums"
      :title="imageQuotaTitle"
    >
      {{ quotaText }}
    </MetaChip>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import type { Account } from '@/api/accounts'
import MetaChip from './MetaChip.vue'

const props = defineProps<{
  account: Account
}>()

const quotaText = computed(() => props.account.quota_label)

const quotaTone = computed(() => {
  if (props.account.quota_state === 'exhausted') return 'danger'
  if (props.account.quota_state === 'unknown') return 'muted'
  return 'success'
})

const imageQuotaTitle = computed(() => '图片额度')
</script>
