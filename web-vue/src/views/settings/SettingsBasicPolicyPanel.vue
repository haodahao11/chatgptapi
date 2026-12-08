<template>
  <div class="space-y-4">
    <FormSection title="账号策略">
      <div class="settings-check-grid settings-check-grid--single">
        <div class="settings-check-item">
          <div class="settings-check-control">
            <Checkbox
              v-model="settings.auto_remove_invalid_accounts"
              :disabled="fieldReadOnly('auto_remove_invalid_accounts')"
            >自动移除异常账号</Checkbox>
            <HelpTip text="确认鉴权无效的账号会进入异常处理；开启后直接移除，关闭后保留异常状态。" />
          </div>
        </div>
        <div class="settings-check-item">
          <div class="settings-check-control">
            <Checkbox
              v-model="settings.auto_remove_rate_limited_accounts"
              :disabled="fieldReadOnly('auto_remove_rate_limited_accounts')"
            >自动移除额度耗尽账号</Checkbox>
            <HelpTip text="只有远程明确确认图片额度为 0 时才会处理，代理错误、断流或上游 429 不会删除账号。" />
          </div>
        </div>
        <div class="settings-check-item">
          <div class="settings-check-control">
            <Checkbox
              v-model="settings.image_account_retry_enabled"
              :disabled="fieldReadOnly('image_account_retry_enabled')"
            >生图失败后尝试其他账号</Checkbox>
            <HelpTip text="除文本结果（HTTP 400）外，当前账号未能交付图片时立即尝试其他账号；当前请求不会等待后台账号核验。" />
          </div>
        </div>
      </div>
      <FormField label="最大尝试账号数">
        <template #label-extra>
          <HelpTip text="包含第一次使用的账号。默认 4，最小 2，不限制可填写的最大值。" />
        </template>
        <SettingsNumberInput
          :field="imageMaxAccountAttemptsField"
          :disabled="!settings.image_account_retry_enabled"
        />
      </FormField>
    </FormSection>

    <FormSection title="用户 Key 违规冷却">
      <div class="settings-check-grid settings-check-grid--single mb-3">
        <div class="settings-check-item">
          <div class="settings-check-control">
            <Checkbox
              v-model="settings.image_policy_cooldown_enabled"
              :disabled="fieldReadOnly('image_policy_cooldown_enabled')"
            >启用用户 Key 违规冷却</Checkbox>
            <HelpTip text="默认开启，统一对所有用户 Key 生效。关闭后停止违规计数和图片调用拦截，用户 Key 页面会隐藏违规冷却列；再次开启后保留尚未到期的冷却状态。" />
          </div>
        </div>
      </div>
      <p class="text-xs text-muted-foreground">只限制图片调用；普通故障不计数，成功生成图片后清零。修改规则后保存生效，已触发的恢复时间保持不变。</p>
      <div class="grid grid-cols-1 gap-3 md:grid-cols-2">
        <FormField label="连续违规触发次数">
          <SettingsNumberInput :field="imagePolicyThresholdField" />
        </FormField>
        <FormField label="冷却时长（分钟）">
          <SettingsNumberInput :field="imagePolicyCooldownField" />
        </FormField>
      </div>
    </FormSection>

    <FormSection title="图片确认">
      <div class="settings-check-grid settings-check-grid--single">
        <div class="settings-check-item">
          <div class="settings-check-control">
            <Checkbox
              v-model="settings.image_settle_enabled"
              :disabled="fieldReadOnly('image_settle_enabled')"
            >图片二次确认机制</Checkbox>
            <HelpTip text="找到图片结果后再等待指定秒数复查一次，减少结果尚未稳定时提前返回。" />
          </div>
        </div>
        <div class="settings-check-item">
          <div class="settings-check-control">
            <Checkbox
              v-model="settings.image_remove_conversation_after_result"
              :disabled="fieldReadOnly('image_remove_conversation_after_result')"
            >图片成功后删除官网会话</Checkbox>
            <HelpTip text="默认关闭。仅在图片已成功保存后尝试隐藏 ChatGPT 官网 conversation；失败只记录日志，不影响图片返回。关闭时保留官网会话，便于恢复和排查。" />
          </div>
        </div>
      </div>
      <FormField label="二次确认等待（秒）">
        <SettingsNumberInput
          :field="imageSettleSecondsField"
          :disabled="!settings.image_settle_enabled"
        />
      </FormField>
    </FormSection>

    <FormSection title="GIF / SVG 模型">
      <p class="text-xs text-muted-foreground">为所选模型开放 GIF 和 SVG 输出，全部取消后关闭。上游需具备相应生成能力。</p>
      <div class="settings-check-grid">
        <div v-for="model in gifModelOptions" :key="model.value" class="settings-check-item">
          <div class="settings-check-control">
            <Checkbox
              :model-value="settings.gif_models.includes(model.value)"
              :disabled="fieldReadOnly('gif_models')"
              @update:model-value="setGifModel(model.value, Boolean($event))"
            >{{ model.label }}</Checkbox>
          </div>
        </div>
      </div>
    </FormSection>

    <FormSection title="图片放大">
      <div class="settings-check-grid">
        <div class="settings-check-item">
          <div class="settings-check-control">
            <Checkbox
              v-model="settings.image_resolution_2k_enabled"
              :disabled="fieldReadOnly('image_resolution_2k_enabled')"
            >开启 2K</Checkbox>
          </div>
        </div>
        <div class="settings-check-item">
          <div class="settings-check-control">
            <Checkbox
              v-model="settings.image_resolution_4k_enabled"
              :disabled="fieldReadOnly('image_resolution_4k_enabled')"
            >开启 4K</Checkbox>
          </div>
        </div>
      </div>
      <p class="text-xs text-muted-foreground">默认均关闭，分别控制画图编辑中的尺寸选项；GIF 和 SVG 不显示 2K、4K。尺寸不足时是否自动放大，仍由下方开关控制。</p>
      <div class="settings-check-grid settings-check-grid--single">
        <div class="settings-check-item">
          <div class="settings-check-control">
            <Checkbox
              v-model="settings.image_upscale_enabled"
              :disabled="fieldReadOnly('image_upscale_enabled')"
            >图片尺寸不足时自动放大</Checkbox>
            <HelpTip text="默认关闭。仅处理明确请求了尺寸且上游图片小于目标尺寸的结果；自动尺寸和已达到目标尺寸的图片保持原样。" />
          </div>
        </div>
      </div>
      <FormField label="放大引擎">
        <GroupedSelectMenu
          v-model="settings.image_upscale_engine"
          :options="imageUpscaleEngineOptions"
          :disabled="!settings.image_upscale_enabled || fieldReadOnly('image_upscale_engine')"
          selected-indicator="none"
          aria-label="图片放大引擎"
          block
        />
      </FormField>
    </FormSection>

    <FormSection title="控制台日志级别">
      <div class="settings-check-grid settings-check-grid--single mt-3">
        <div
          v-for="level in logLevelOptions"
          :key="level.value"
          class="settings-check-item"
        >
          <div class="settings-check-control">
            <Checkbox
              :model-value="settings.log_levels.includes(level.value)"
              :disabled="fieldReadOnly('log_levels')"
              @update:model-value="$emit('setLogLevel', level.value, Boolean($event))"
            >
              {{ level.label }}
            </Checkbox>
            <HelpTip v-if="level.value === 'debug'" text="不选择任何级别时使用默认 info / warning / error。" />
          </div>
        </div>
      </div>
    </FormSection>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { Checkbox, FormField, FormSection, HelpTip } from 'nanocat-ui'
import { GroupedSelectMenu } from 'nanocat-ui'
import type { Settings } from '@/types/api'
import SettingsNumberInput from '@/views/settings/SettingsNumberInput.vue'
import {
  settingsFieldOptions,
  settingsFieldReadOnly,
  type SettingsFields,
} from '@/views/settings/settingsView'
import type { NumberSettingField } from '@/views/settings/useNumberSettingField'

const props = defineProps<{
  settings: Settings
  fields: SettingsFields
  imageMaxAccountAttemptsField: NumberSettingField
  imagePolicyThresholdField: NumberSettingField
  imagePolicyCooldownField: NumberSettingField
  imageSettleSecondsField: NumberSettingField
}>()

defineEmits<{
  setLogLevel: [level: string, enabled: boolean]
}>()

const fieldReadOnly = (path: string) => settingsFieldReadOnly(props.fields, path)
const gifModelOptions = computed(() => (
  settingsFieldOptions(props.fields, 'gif_models', props.settings.gif_models)
))

function setGifModel(model: string, enabled: boolean) {
  const selected = new Set(props.settings.gif_models)
  if (enabled) selected.add(model)
  else selected.delete(model)
  props.settings.gif_models = [...selected]
}

const imageUpscaleEngineOptions = computed(() => (
  settingsFieldOptions(props.fields, 'image_upscale_engine', props.settings.image_upscale_engine)
))
const logLevelOptions = computed(() => (
  settingsFieldOptions(props.fields, 'log_levels', props.settings.log_levels)
))
</script>

<style scoped>
.settings-check-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(13.5rem, 1fr));
  gap: 8px;
}

.settings-check-grid--single {
  grid-template-columns: minmax(0, 1fr);
}

.settings-check-item {
  min-height: 38px;
  border: 1px solid hsl(var(--border));
  border-radius: 14px;
  background: hsl(var(--background) / 0.72);
  transition:
    border-color 0.16s ease,
    background-color 0.16s ease;
}

.settings-check-item:hover {
  border-color: hsl(var(--foreground) / 0.18);
  background: hsl(var(--muted) / 0.24);
}

.settings-check-control {
  display: flex;
  min-height: 38px;
  align-items: center;
  gap: 8px;
  padding-right: 10px;
}

.settings-check-item :deep(label) {
  display: flex;
  width: 100%;
  flex: 1;
  min-height: 38px;
  align-items: center;
  gap: 10px;
  padding: 9px 11px;
}

.settings-check-item :deep(label > span:last-child) {
  color: hsl(var(--foreground) / 0.78);
  line-height: 1.35;
}
</style>
