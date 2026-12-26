<template>
  <FormSection title="上游模型管理" description="手动从选定来源 / 套餐获取模型；未启用项默认收起，新发现项默认启用并高亮。">
    <div class="space-y-3">
      <div class="flex flex-wrap items-end gap-3">
        <label class="min-w-52 flex-1 space-y-1.5 text-sm">
          <span class="font-medium">来源 / 套餐</span>
          <select v-model="selectedScopeKey" class="ui-input-sm w-full" :disabled="loading || !scopes.length" @change="resultState = 'idle'">
            <option v-for="scope in scopes" :key="scopeKey(scope)" :value="scopeKey(scope)">
              {{ scope.source_label }} / {{ scope.plan_label }}
            </option>
          </select>
        </label>
        <Button size="sm" variant="outline" :disabled="loading || testing || !selectedScope" @click="testUpstream">
          {{ testing ? '获取中...' : '测试并获取模型' }}
        </Button>
        <Button size="sm" variant="primary" :disabled="loading || testing || saving || !canSave" @click="saveSelection">
          {{ saving ? '保存中...' : '保存模型设置' }}
        </Button>
      </div>

      <p v-if="loading" class="text-sm text-muted-foreground">正在读取模型设置...</p>
      <p v-else-if="!scopes.length" class="text-sm text-muted-foreground">
        账号管理中没有可选来源 / 套餐。
      </p>
      <p v-if="resultState === 'success'" class="text-sm text-emerald-600 dark:text-emerald-400" role="status">成功</p>
      <p v-else-if="resultState === 'failed'" class="text-sm text-destructive" role="status">失败</p>

      <div v-if="!loading" class="grid gap-3 lg:grid-cols-2">
        <section class="space-y-1.5" aria-labelledby="enabled-chat-models-title">
          <div class="flex items-center justify-between gap-2">
            <h3 id="enabled-chat-models-title" class="text-sm font-semibold">对话模型</h3>
            <div class="flex shrink-0 items-center gap-2">
              <span v-if="newChatModels.size" class="text-xs font-medium text-primary" role="status">新增 {{ newChatModels.size }}</span>
              <button
                v-if="disabledChatModelCount"
                type="button"
                class="text-xs text-muted-foreground hover:text-foreground"
                :aria-expanded="showAllChatModels"
                @click="showAllChatModels = !showAllChatModels"
              >{{ showAllChatModels ? '收起未启用模型' : `显示未启用（${disabledChatModelCount}）` }}</button>
            </div>
          </div>
          <p v-if="!chatModels.length" class="text-xs text-muted-foreground">暂无模型</p>
          <div v-else class="grid gap-1.5 sm:grid-cols-2">
            <label
              v-for="model in visibleChatModels"
              :key="model"
              class="flex min-w-0 items-center gap-1.5 rounded-md border border-border px-2 py-1 text-xs"
            >
              <input v-model="selectedChatModels" type="checkbox" :value="model" class="size-3.5 shrink-0 accent-primary" @change="resultState = 'idle'" />
              <span class="min-w-0 flex-1 truncate" :title="model">{{ model }}</span>
              <span v-if="newChatModels.has(model)" class="shrink-0 rounded-full bg-primary/10 px-1.5 py-0.5 text-[10px] font-semibold text-primary" aria-label="新获取的模型">新</span>
            </label>
          </div>
        </section>

        <section class="space-y-1.5" aria-labelledby="enabled-image-models-title">
          <div class="flex items-center justify-between gap-2">
            <h3 id="enabled-image-models-title" class="text-sm font-semibold">生图模型</h3>
            <div class="flex shrink-0 items-center gap-2">
              <span v-if="newImageModels.size" class="text-xs font-medium text-primary" role="status">新增 {{ newImageModels.size }}</span>
              <button
                v-if="disabledImageModelCount"
                type="button"
                class="text-xs text-muted-foreground hover:text-foreground"
                :aria-expanded="showAllImageModels"
                @click="showAllImageModels = !showAllImageModels"
              >{{ showAllImageModels ? '收起未启用模型' : `显示未启用（${disabledImageModelCount}）` }}</button>
            </div>
          </div>
          <p v-if="!imageModels.length" class="text-xs text-muted-foreground">暂无模型</p>
          <div v-else class="grid gap-1.5 sm:grid-cols-2">
            <label
              v-for="model in visibleImageModels"
              :key="model"
              class="flex min-w-0 items-center gap-1.5 rounded-md border border-border px-2 py-1 text-xs"
            >
              <input v-model="selectedImageModels" type="checkbox" :value="model" class="size-3.5 shrink-0 accent-primary" @change="resultState = 'idle'" />
              <span class="min-w-0 flex-1 truncate" :title="model">{{ model }}</span>
              <span v-if="newImageModels.has(model)" class="shrink-0 rounded-full bg-primary/10 px-1.5 py-0.5 text-[10px] font-semibold text-primary" aria-label="新获取的模型">新</span>
            </label>
          </div>
        </section>
      </div>
    </div>
  </FormSection>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { Button, FormSection } from 'nanocat-ui'
import { modelsApi, type UpstreamModelScope } from '@/api/models'
import { invalidateModelCatalog } from '@/composables/useModelCatalog'

const scopes = ref<UpstreamModelScope[]>([])
const selectedScopeKey = ref('')
const knownChatModels = ref<string[]>([])
const knownImageModels = ref<string[]>([])
const savedChatModels = ref<string[]>([])
const savedImageModels = ref<string[]>([])
const newChatModels = ref(new Set<string>())
const newImageModels = ref(new Set<string>())
const selectedChatModels = ref<string[]>([])
const selectedImageModels = ref<string[]>([])
const loading = ref(true)
const testing = ref(false)
const saving = ref(false)
const resultState = ref<'idle' | 'success' | 'failed'>('idle')
const showAllChatModels = ref(false)
const showAllImageModels = ref(false)

const selectedScope = computed(() => scopes.value.find((scope) => scopeKey(scope) === selectedScopeKey.value))
const chatModels = computed(() => knownChatModels.value)
const imageModels = computed(() => knownImageModels.value)
const visibleChatModels = computed(() => {
  if (showAllChatModels.value) return chatModels.value
  const enabled = new Set(selectedChatModels.value)
  return chatModels.value.filter((model) => enabled.has(model) || newChatModels.value.has(model))
})
const visibleImageModels = computed(() => {
  if (showAllImageModels.value) return imageModels.value
  const enabled = new Set(selectedImageModels.value)
  return imageModels.value.filter((model) => enabled.has(model) || newImageModels.value.has(model))
})
const disabledChatModelCount = computed(() => chatModels.value.filter(
  (model) => !selectedChatModels.value.includes(model) && !newChatModels.value.has(model),
).length)
const disabledImageModelCount = computed(() => imageModels.value.filter(
  (model) => !selectedImageModels.value.includes(model) && !newImageModels.value.has(model),
).length)
const canSave = computed(() => selectedChatModels.value.length > 0 && selectedImageModels.value.length > 0)

function scopeKey(scope: UpstreamModelScope): string {
  return `${scope.source}:${scope.plan}`
}

function mergeModels(current: string[], incoming: string[]): string[] {
  return [...new Set([...current, ...incoming])]
}

async function loadManagement() {
  loading.value = true
  try {
    const view = await modelsApi.management()
    scopes.value = view.scopes
    knownChatModels.value = view.known_chat_models
    knownImageModels.value = view.known_image_models
    savedChatModels.value = [...view.known_chat_models]
    savedImageModels.value = [...view.known_image_models]
    selectedChatModels.value = [...view.enabled_chat_models]
    selectedImageModels.value = [...view.enabled_image_models]
    const defaultScope = view.scopes.find((scope) => scope.source === 'web' && scope.plan === 'free') || view.scopes[0]
    selectedScopeKey.value = defaultScope ? scopeKey(defaultScope) : ''
  } catch {
    resultState.value = 'failed'
  } finally {
    loading.value = false
  }
}

async function testUpstream() {
  const scope = selectedScope.value
  if (!scope || testing.value) return
  testing.value = true
  resultState.value = 'idle'
  try {
    const result = await modelsApi.testUpstream(scope.source, scope.plan)
    const savedChat = new Set(savedChatModels.value)
    const savedImage = new Set(savedImageModels.value)
    const selectedChat = new Set(selectedChatModels.value)
    const selectedImage = new Set(selectedImageModels.value)

    for (const model of result.chat_models) {
      if (!savedChat.has(model)) {
        selectedChat.add(model)
        newChatModels.value.add(model)
      }
    }
    for (const model of result.image_models) {
      if (!savedImage.has(model)) {
        selectedImage.add(model)
        newImageModels.value.add(model)
      }
    }
    knownChatModels.value = mergeModels(knownChatModels.value, result.chat_models)
    knownImageModels.value = mergeModels(knownImageModels.value, result.image_models)
    selectedChatModels.value = [...selectedChat]
    selectedImageModels.value = [...selectedImage]
    resultState.value = 'success'
  } catch {
    resultState.value = 'failed'
  } finally {
    testing.value = false
  }
}

async function saveSelection() {
  if (!canSave.value || saving.value) return
  saving.value = true
  resultState.value = 'idle'
  try {
    const view = await modelsApi.saveManagement({
      chat_models: selectedChatModels.value,
      image_models: selectedImageModels.value,
      discovered_chat_models: knownChatModels.value,
      discovered_image_models: knownImageModels.value,
    })
    invalidateModelCatalog()
    knownChatModels.value = view.known_chat_models
    knownImageModels.value = view.known_image_models
    savedChatModels.value = [...view.known_chat_models]
    savedImageModels.value = [...view.known_image_models]
    selectedChatModels.value = view.enabled_chat_models
    selectedImageModels.value = view.enabled_image_models
    newChatModels.value.clear()
    newImageModels.value.clear()
    resultState.value = 'success'
  } catch {
    resultState.value = 'failed'
  } finally {
    saving.value = false
  }
}

onMounted(loadManagement)
</script>
