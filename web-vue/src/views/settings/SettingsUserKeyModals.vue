<template>
  <ModalShell
    :open="modal === 'create'"
    aria-label="创建用户密钥"
    :z-index="130"
    :close-on-escape="false"
    @close="$emit('close')"
  >
    <ModalHeader
      title="创建用户密钥"
      subtitle="名称可选；不填写时使用密钥前缀作为显示名。创建后会生成只展示一次的原始密钥。"
      :close-disabled="busy === 'create'"
      :bordered="false"
      @close="$emit('close')"
    />
    <ModalBody class="space-y-3">
      <FormField label="用户名（可选）">
        <Input v-model.trim="form.name" block placeholder="例如：运营画图账号" />
      </FormField>
      <FormField label="创建数量（1-100）">
        <Input v-model.number="form.count" block type="number" min="1" max="100" />
      </FormField>
      <FormField label="权限">
        <div class="flex flex-wrap gap-4">
          <label class="flex items-center gap-2 text-sm">
            <Checkbox :model-value="form.allow_chat" @update:model-value="value => form.allow_chat = Boolean(value)" />
            允许对话
          </label>
          <label class="flex items-center gap-2 text-sm">
            <Checkbox :model-value="form.allow_image" @update:model-value="value => form.allow_image = Boolean(value)" />
            允许画图
          </label>
        </div>
      </FormField>
      <FormField label="对话额度（0 表示不限）">
        <Input v-model.number="form.chat_limit" block type="number" min="0" />
      </FormField>
      <FormField label="画图额度（按成功图片张数计，0 表示不限）">
        <Input v-model.number="form.image_limit" block type="number" min="0" />
      </FormField>
      <FormField label="并发限制（0 表示不限，所有接口合计）">
        <Input v-model.number="form.concurrency_limit" block type="number" min="0" max="100" />
      </FormField>
      <FormField label="违规冷却（仅限制图片调用）">
        <Checkbox :model-value="form.image_cooldown_enabled" @update:model-value="value => form.image_cooldown_enabled = Boolean(value)">开启连续违规冷却</Checkbox>
        <p class="mt-1 text-xs text-muted-foreground">默认关闭。次数和时长使用系统设置；关闭时解除冷却并清零。</p>
      </FormField>
    </ModalBody>
    <ModalFooter :bordered="false">
      <Button size="sm" variant="outline" :disabled="busy === 'create'" @click="$emit('close')">取消</Button>
      <Button size="sm" variant="primary" :disabled="busy === 'create'" @click="$emit('create')">
        {{ busy === 'create' ? '创建中...' : '创建' }}
      </Button>
    </ModalFooter>
  </ModalShell>

  <ModalShell
    :open="modal === 'edit' || modal === 'batch-edit'"
    :aria-label="modal === 'batch-edit' ? '批量修改用户密钥' : '编辑用户密钥'"
    :z-index="130"
    :close-on-escape="false"
    @close="$emit('close')"
  >
    <ModalHeader
      :title="modal === 'batch-edit' ? '批量修改用户密钥' : '编辑用户密钥'"
      :subtitle="modal === 'batch-edit' ? '修改会应用到所有选中的密钥。' : '填写新的专用密钥会让旧密钥失效。'"
      :close-disabled="isEditBusy"
      :bordered="false"
      @close="$emit('close')"
    />
    <ModalBody class="space-y-3">
      <FormField v-if="modal !== 'batch-edit'" label="用户名（可选）">
        <Input v-model.trim="form.name" block placeholder="例如：运营画图账号" />
      </FormField>
      <FormField v-if="modal !== 'batch-edit'" label="新的专用密钥（可选）">
        <Input v-model.trim="form.key" block root-class="font-mono" placeholder="留空则不修改当前密钥" />
      </FormField>
      <FormField label="权限">
        <div class="flex flex-wrap gap-4">
          <label class="flex items-center gap-2 text-sm">
            <Checkbox :model-value="form.allow_chat" @update:model-value="value => form.allow_chat = Boolean(value)" />
            允许对话
          </label>
          <label class="flex items-center gap-2 text-sm">
            <Checkbox :model-value="form.allow_image" @update:model-value="value => form.allow_image = Boolean(value)" />
            允许画图
          </label>
        </div>
      </FormField>
      <FormField label="对话额度（0 表示不限）">
        <Input v-model.number="form.chat_limit" block type="number" min="0" />
      </FormField>
      <FormField label="画图额度（按成功图片张数计，0 表示不限）">
        <Input v-model.number="form.image_limit" block type="number" min="0" />
      </FormField>
      <FormField label="并发限制（0 表示不限，所有接口合计）">
        <Input v-model.number="form.concurrency_limit" block type="number" min="0" max="100" />
      </FormField>
      <FormField label="违规冷却（仅限制图片调用）">
        <Checkbox :model-value="form.image_cooldown_enabled" @update:model-value="value => form.image_cooldown_enabled = Boolean(value)">开启连续违规冷却</Checkbox>
        <p class="mt-1 text-xs text-muted-foreground">关闭时解除冷却并清零；次数和时长使用系统设置。</p>
      </FormField>
    </ModalBody>
    <ModalFooter :bordered="false">
      <Button size="sm" variant="outline" :disabled="isEditBusy" @click="$emit('close')">取消</Button>
      <Button size="sm" variant="primary" :disabled="isEditBusy" @click="$emit(modal === 'batch-edit' ? 'batch-update' : 'update')">
        {{ isEditBusy ? '保存中...' : '保存' }}
      </Button>
    </ModalFooter>
  </ModalShell>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { Button, Checkbox, FormField, Input } from 'nanocat-ui'
import type { UserKey } from '@/api/userKeys'
import ModalBody from '@/components/ai/ModalBody.vue'
import ModalFooter from '@/components/ai/ModalFooter.vue'
import ModalHeader from '@/components/ai/ModalHeader.vue'
import ModalShell from '@/components/ai/ModalShell.vue'
import type { UserKeyForm } from '@/views/settings/settingsUserKeysRuntime'

const props = defineProps<{
  modal: 'create' | 'edit' | 'batch-edit' | ''
  form: UserKeyForm
  editingUserKey: UserKey | null
  busy: string
}>()

defineEmits<{
  close: []
  create: []
  update: []
  'batch-update': []
}>()

const isEditBusy = computed(() =>
  Boolean(props.modal === 'batch-edit' ? props.busy === 'batch' : props.editingUserKey && props.busy === props.editingUserKey.id),
)
</script>
