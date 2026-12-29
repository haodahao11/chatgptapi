<template>
  <div class="space-y-4">
    <FormSection title="基础配置">
      <div class="grid grid-cols-1 gap-3 md:grid-cols-2">
        <FormField label="后台维护间隔">
          <template #label-extra>
            <HelpTip text="单位分钟，控制待核验账号、限流账号和临期 AT 的后台处理频率。" />
          </template>
          <SettingsNumberInput :field="refreshAccountIntervalField" />
        </FormField>

        <FormField label="图片访问地址">
          <template #label-extra>
            <HelpTip text="用于生成图片结果的访问前缀地址。" />
          </template>
          <Input
            v-model.trim="settings.base_url"
            block
            :disabled="fieldReadOnly('base_url')"
            placeholder="https://example.com"
          />
        </FormField>

        <FormField label="图片保留时长（小时）">
          <template #label-extra>
            <HelpTip text="清理多少小时前的本地图片及 CF 图床管理记录；CF 图床原图保留。" />
          </template>
          <SettingsNumberInput :field="imageRetentionHoursField" />
        </FormField>

        <FormField label="图片清理间隔（分钟）">
          <template #label-extra>
            <HelpTip text="每轮图片清理完成后等待多久再次执行，默认 30 分钟，最少 1 分钟；包含 CF 图床管理记录，保存后生效。" />
          </template>
          <SettingsNumberInput :field="imageCleanupIntervalField" />
        </FormField>

        <FormField label="日志保留时长（小时）">
          <template #label-extra>
            <HelpTip text="自动删除多少小时前的控制台调用日志。" />
          </template>
          <SettingsNumberInput :field="logRetentionHoursField" />
        </FormField>

        <FormField label="日志清理间隔（分钟）">
          <template #label-extra>
            <HelpTip text="每轮日志清理完成后等待多久再次执行，默认 30 分钟，最少 1 分钟；保存后生效。" />
          </template>
          <SettingsNumberInput :field="logCleanupIntervalField" />
        </FormField>

        <FormField label="单账号并发">
          <template #label-extra>
            <HelpTip text="账号未单独设置时使用的默认并发数，聊天、搜索和图片请求共享该上限。默认 1，可设置为 1–10；账号管理中的单独设置优先。" />
          </template>
          <SettingsNumberInput :field="imageAccountConcurrencyField" />
        </FormField>

        <FormField label="图片任务并发数（Worker）">
          <template #label-extra>
            <HelpTip text="控制异步图片任务同时执行的数量，默认 16，范围 1–256。保存后立即生效，正在执行的任务不会中断。" />
          </template>
          <SettingsNumberInput :field="imageTaskWorkersField" />
        </FormField>

        <FormField label="单次图片数量上限">
          <template #label-extra>
            <HelpTip text="控制 API 和 Studio 单次图片请求的最大数量，范围 1–99，默认 4；用户界面仅显示不超过该值的点击选项。超过该值的请求会返回 400。" />
          </template>
          <SettingsNumberInput :field="imageMaxNField" />
        </FormField>

        <FormField label="图片任务排队数量">
          <template #label-extra>
            <HelpTip text="控制异步图片任务等待队列的最大数量，默认 256，范围 1–1024。保存后立即生效，缩小时不会删除已有任务，队列满时请求等待空位，客户端取消后停止等待。" />
          </template>
          <SettingsNumberInput :field="imageTaskQueueSizeField" />
        </FormField>

        <FormField label="图片响应处理并发">
          <template #label-extra>
            <HelpTip text="限制工作台和 API 返回图片后的解析、解码及存储并发，不限制上游图片生成。默认 16，范围 1–256；保存后立即生效。" />
          </template>
          <SettingsNumberInput :field="imageResponseProcessingConcurrencyField" />
        </FormField>

        <FormField label="图片响应处理排队数量">
          <template #label-extra>
            <HelpTip text="限制等待图片响应处理的 FIFO 队列容量，默认 256，范围 1–4096。队列满后请求继续等待入队，等待期间可取消。" />
          </template>
          <SettingsNumberInput :field="imageResponseProcessingQueueSizeField" />
        </FormField>

        <FormField label="账号批量任务并发">
          <template #label-extra>
            <HelpTip text="控制账号批量任务的最大并发数。刷新 AT、同步账号与额度、导入核验和后台复查按账号占用并发；启用、禁用、重置、删除和批量保存按整个批次占用一个并发。默认 30，可设置为 1–100；图片生成并发单独设置。" />
          </template>
          <SettingsNumberInput :field="accountProcessingConcurrencyField" />
        </FormField>

        <FormField label="后端线程池容量">
          <template #label-extra>
            <HelpTip text="控制后端同步线程池可同时处理的任务容量，默认 120。保存后立即生效，无需重启；这不是单账号并发限制，调高会增加资源占用。" />
          </template>
          <SettingsNumberInput :field="threadTokensField" />
        </FormField>
      </div>
    </FormSection>

    <FormSection title="请求与任务">
      <div class="grid grid-cols-1 gap-3 md:grid-cols-2">
        <FormField label="控制台请求超时">
          <template #label-extra>
            <HelpTip text="单位秒，控制日志、图片、账号和设置等控制台请求等待后端响应的最长时间。" />
          </template>
          <SettingsNumberInput :field="consoleRequestTimeoutField" />
        </FormField>

      </div>
    </FormSection>

    <FormSection title="图片生成">
      <div class="grid grid-cols-1 gap-3 md:grid-cols-2">
        <FormField label="图片流等待上限">
          <template #label-extra>
            <HelpTip text="单位秒，限制 ChatGPT 生图 SSE 流的等待时间。" />
          </template>
          <SettingsNumberInput :field="imageStreamTimeoutField" />
        </FormField>

        <FormField label="图片结果等待上限">
          <template #label-extra>
            <HelpTip text="单位秒，SSE 流结束后继续等待上游图片结果的最长时间。" />
          </template>
          <SettingsNumberInput :field="imagePollTimeoutField" />
        </FormField>

        <FormField label="图片首次轮询等待">
          <template #label-extra>
            <HelpTip text="单位秒，开始查询图片结果前先等待的时间。" />
          </template>
          <SettingsNumberInput :field="imagePollInitialWaitField" />
        </FormField>

        <FormField label="图片轮询间隔">
          <template #label-extra>
            <HelpTip text="单位秒，两次图片结果查询之间的等待时间。" />
          </template>
          <SettingsNumberInput :field="imagePollIntervalField" />
        </FormField>
      </div>
    </FormSection>
  </div>
</template>

<script setup lang="ts">
import { FormField, FormSection, HelpTip, Input } from 'nanocat-ui'
import type { Settings } from '@/types/api'
import SettingsNumberInput from '@/views/settings/SettingsNumberInput.vue'
import { settingsFieldReadOnly, type SettingsFields } from '@/views/settings/settingsView'
import type { NumberSettingField } from '@/views/settings/useNumberSettingField'

const props = defineProps<{
  settings: Settings
  fields: SettingsFields
  refreshAccountIntervalField: NumberSettingField
  imageRetentionHoursField: NumberSettingField
  logRetentionHoursField: NumberSettingField
  imageCleanupIntervalField: NumberSettingField
  logCleanupIntervalField: NumberSettingField
  consoleRequestTimeoutField: NumberSettingField
  imagePollTimeoutField: NumberSettingField
  imageStreamTimeoutField: NumberSettingField
  imagePollInitialWaitField: NumberSettingField
  imagePollIntervalField: NumberSettingField
  imageAccountConcurrencyField: NumberSettingField
  imageTaskWorkersField: NumberSettingField
  imageTaskQueueSizeField: NumberSettingField
  imageResponseProcessingConcurrencyField: NumberSettingField
  imageResponseProcessingQueueSizeField: NumberSettingField
  threadTokensField: NumberSettingField
  imageMaxNField: NumberSettingField
  accountProcessingConcurrencyField: NumberSettingField
}>()

const fieldReadOnly = (path: string) => settingsFieldReadOnly(props.fields, path)
</script>
