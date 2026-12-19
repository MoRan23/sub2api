<template>
  <section class="space-y-3 rounded-xl border border-gray-200 p-4 dark:border-dark-600">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <h4 class="font-medium">{{ t('multimodal.plan') }}</h4>
      <button v-if="accountId" type="button" class="btn btn-secondary btn-sm" :disabled="busy" @click="sync">
        {{ busy ? t('common.loading') : t('multimodal.sync') }}
      </button>
    </div>
    <p class="input-hint" role="status">{{ message || t('multimodal.planHint') }}</p>
    <p class="input-hint">{{ t('multimodal.planModels') }}</p>
    <div class="grid gap-3 sm:grid-cols-2">
      <label>
        <span class="input-label">{{ t('multimodal.expires') }}</span>
        <input v-model="expiry" type="datetime-local" class="input" />
      </label>
      <label>
        <span class="input-label">{{ t('multimodal.limit') }}</span>
        <input type="number" min="0" max="100000" step="1" class="input" :value="plan.concurrency"
          @input="plan.concurrency = Number(($event.target as HTMLInputElement).value)" />
      </label>
      <label>
        <span class="input-label">{{ t('multimodal.imageLimit') }}</span>
        <input v-model.number="plan.image_concurrency" type="number" min="1" max="100000" step="1" required class="input" />
      </label>
      <label>
        <span class="input-label">{{ t('multimodal.videoLimit') }}</span>
        <input v-model.number="plan.video_concurrency" type="number" min="1" max="100000" step="1" required class="input" />
      </label>
    </div>
    <div class="flex gap-2">
      <input v-model.trim="name" class="input min-w-0" list="multimodal-entitlements"
        :placeholder="t('multimodal.modelId')" @keydown.enter.prevent="add" />
      <datalist id="multimodal-entitlements">
        <option v-for="model in available" :key="model" :value="model" />
      </datalist>
      <button type="button" class="btn btn-secondary shrink-0" :disabled="!canAdd" @click="add">{{ t('multimodal.add') }}</button>
      <button v-if="available.length" type="button" class="btn btn-secondary shrink-0" @click="addCatalog">{{ t('multimodal.addAll') }}</button>
    </div>
    <div v-if="Object.keys(plan.models).length" class="max-h-72 space-y-2 overflow-y-auto">
      <div v-for="(entry, id) in plan.models" :key="id" class="grid grid-cols-[minmax(0,1fr)_6rem_5rem_auto] items-center gap-2">
        <span class="break-all text-sm">{{ id }}</span>
        <input v-model.trim="entry.resolution" class="input text-xs" placeholder="4K / 1080p"
          :aria-label="t('multimodal.maxResolution')" :title="t('multimodal.maxResolution')" />
        <input type="number" min="0" step="any" class="input text-xs" :value="entry.seconds"
          :placeholder="t('multimodal.seconds')" :aria-label="t('multimodal.maxSeconds')" :title="t('multimodal.maxSeconds')"
          @input="entry.seconds = Number(($event.target as HTMLInputElement).value) || undefined" />
        <button type="button" class="btn btn-ghost btn-sm" :aria-label="t('multimodal.remove') + ' ' + id" @click="delete plan.models[id]">
          <Icon name="trash" size="sm" />
        </button>
      </div>
    </div>
    <p class="input-hint">{{ t('multimodal.limitsHint') }}</p>
    <label class="flex items-center gap-2 text-sm">
      <input v-model="plan.allow_paid" type="checkbox" class="rounded" />
      {{ t('multimodal.allowPaid') }}
    </label>
  </section>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { syncMultimodal } from '@/api/admin/multimodal'
import { useMediaTier } from '@/composables/useMediaTier'
import type { MultimodalPlan } from '@/types/multimodal'
import Icon from '@/components/icons/Icon.vue'

const props = defineProps<{ accountId?: number }>()
const plan = defineModel<MultimodalPlan>({ required: true })
const { t } = useI18n()
const { syncIssue } = useMediaTier()
const name = ref('')
const models = ref<string[]>([])
const busy = ref(false)
const message = ref('')
const available = computed(() => models.value.filter(id => !Object.prototype.hasOwnProperty.call(plan.value.models, id)))
const canAdd = computed(() => name.value.length > 0 && !Object.prototype.hasOwnProperty.call(plan.value.models, name.value) && name.value !== '__proto__')
const expiry = computed({
  get() {
    if (!plan.value.expires_at) return ''
    const d = new Date(plan.value.expires_at)
    return new Date(d.getTime() - d.getTimezoneOffset() * 60000).toISOString().slice(0, 16)
  },
  set(value: string) {
    plan.value.expires_at = value ? new Date(value).toISOString() : undefined
  }
})

function add() {
  if (!canAdd.value) return
  plan.value.models[name.value] = {}
  name.value = ''
}

function addCatalog() {
  for (const id of available.value) plan.value.models[id] = {}
}

async function sync() {
  if (!props.accountId) return
  busy.value = true
  try {
    const result = await syncMultimodal(props.accountId)
    models.value = result.models
    message.value = t(result.sync_error ? 'multimodal.partial' : 'multimodal.synced', { count: result.models.length })
    if (result.sync_error) message.value += ' ' + syncIssue(result.sync_error.split(','))
  } catch {
    message.value = t('multimodal.syncFailed')
  } finally {
    busy.value = false
  }
}
</script>
