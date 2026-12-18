<template>
  <div class="space-y-3 text-sm">
    <p v-if="!groupIds.length" class="input-hint">{{ t('multimodal.selectGroup') }}</p>
    <p v-else-if="loading" class="input-hint">{{ t('common.loading') }}</p>
    <p v-else-if="failed" role="alert" class="text-red-500">{{ t('multimodal.loadFailed') }}</p>
    <template v-else>
      <p class="input-hint">{{ t('multimodal.channelHint') }}</p>
      <p v-for="issue in issues" :key="issue.account_id" role="status" class="text-xs text-amber-600 dark:text-amber-400">
        #{{ issue.account_id }} · {{ syncIssue(issue.codes) }}
      </p>
      <p v-if="!offers.length" class="input-hint">{{ t('multimodal.empty') }}</p>
      <div v-else class="space-y-2">
        <div class="flex flex-wrap items-center gap-2">
          <input v-model.trim="query" type="search" class="input min-w-32 flex-1 text-sm" :placeholder="t('multimodal.find')" />
          <span class="text-xs tabular-nums">{{ filtered.length }} / {{ offers.length }}</span>
          <button v-if="remainingText.length > 1" type="button" class="btn btn-secondary btn-sm" @click="groupText">
            {{ t('multimodal.addText') }} ({{ remainingText.length }})
          </button>
        </div>
        <div class="max-h-44 overflow-y-auto rounded-lg border border-gray-200 dark:border-dark-600">
          <button v-for="row in filtered" :key="row.id" type="button"
            class="flex w-full items-center justify-between gap-2 px-3 py-2 text-start text-xs hover:bg-primary-50 dark:hover:bg-primary-900/20"
            :class="{ 'bg-primary-50 text-primary-700 dark:bg-primary-900/30 dark:text-primary-300': row.id === selected?.id }"
            :aria-pressed="row.id === selected?.id" @click="selectedID = row.id">
            <span class="break-all font-medium">{{ row.id }}</span>
            <span class="shrink-0">
              {{ t('multimodal.kind.' + row.kind, row.kind) }} ·
              {{ cardIndex.has(row.id) ? t('multimodal.source.channel') : t('multimodal.state.' + row.status) }}
            </span>
          </button>
          <p v-if="!filtered.length" class="p-3 text-xs">{{ t('multimodal.noMatch') }}</p>
        </div>
        <template v-if="selected && active">
          <div v-if="selected.kind === 'text'" class="flex flex-wrap gap-x-3 gap-y-1 text-xs text-gray-500 dark:text-dark-300">
            <span>{{ t('multimodal.reference') }} · $/MTok</span>
            <span v-for="price in references" :key="price.key">{{ label(price.key) }} {{ price.reference }}</span>
            <span v-if="selected.long_context">{{ t('multimodal.longContext') }} {{ selected.long_context }}</span>
          </div>
          <PricingEntryCard :key="selected.id" :entry="active" :offer="selected" :draft="index === undefined"
            platform="multimodal" enable-time-pricing enable-tier-multipliers
            @update="update" @remove="remove" />
        </template>
      </div>
      <details v-if="unlisted.length">
        <summary class="cursor-pointer text-xs">{{ t('multimodal.outside') }} ({{ unlisted.length }})</summary>
        <PricingEntryCard v-for="i of unlisted" :key="i" :entry="entries[i]" platform="multimodal"
          enable-time-pricing enable-tier-multipliers @update="entries[i] = $event" @remove="entries.splice(i, 1)" />
      </details>
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, shallowRef, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { loadPrices, type MultimodalOffer, type PriceView } from '@/api/admin/multimodal'
import { useMediaTier } from '@/composables/useMediaTier'
import { createDefaultTimePricingForm, findModelConflict, type PricingFormEntry } from './types'
import PricingEntryCard from './PricingEntryCard.vue'

const props = defineProps<{ groupIds: number[] }>()
const entries = defineModel<PricingFormEntry[]>({ required: true })
const { t } = useI18n()
const { label, syncIssue } = useMediaTier()
const query = ref('')
const selectedID = ref('')
const loading = ref(false)
const failed = ref(false)
const offers = shallowRef<MultimodalOffer[]>([])
const issues = shallowRef<NonNullable<PriceView['sync_issues']>>([])

watch(() => [...props.groupIds], async (ids, _, onCleanup) => {
  let cancelled = false
  onCleanup(() => { cancelled = true })
  loading.value = true
  failed.value = false
  try {
    const views = await Promise.all(ids.map(id => loadPrices('group', id)))
    if (cancelled) return
    const rows = views.flatMap(view => view.models)
    offers.value = [...new Map(rows.map(row => [row.id, row])).values()].sort((a, b) => a.id.localeCompare(b.id))
    issues.value = [...new Map(views.flatMap(view => view.sync_issues ?? []).map(issue => [issue.account_id, issue])).values()]
  } catch {
    if (!cancelled) failed.value = true
  } finally {
    if (!cancelled) loading.value = false
  }
}, { immediate: true })

const filtered = computed(() => offers.value.filter(row => row.id.toLowerCase().includes(query.value.toLowerCase())))
const selected = computed(() => filtered.value.find(row => row.id === selectedID.value) ?? filtered.value[0])
const references = computed(() => selected.value?.prices?.filter(p => p.reference != null) ?? [])
const cardIndex = computed(() => {
  const indices = new Map<string, number>()
  for (const row of offers.value) {
    const match = entries.value.findIndex(entry => entry.models.some(model => findModelConflict([model, row.id])))
    if (match >= 0) indices.set(row.id, match)
  }
  return indices
})
const unlisted = computed(() => {
  const visible = new Set(cardIndex.value.values())
  return entries.value.map((_, i) => i).filter(i => !visible.has(i))
})
const index = computed(() => selected.value && cardIndex.value.get(selected.value.id))
const remainingText = computed(() => offers.value.filter(row => row.kind === 'text' && !cardIndex.value.has(row.id)))
const active = computed(() => {
  if (index.value !== undefined) return entries.value[index.value]
  if (selected.value) return createEntry(selected.value, [selected.value.id])
  return null
})

function createEntry(row: MultimodalOffer, models: string[]): PricingFormEntry {
  const mediaMode = row.kind === 'image' || row.kind === 'video' ? row.kind : 'per_request'
  return {
    models, billing_mode: row.kind === 'text' ? 'token' : mediaMode,
    input_price: null, output_price: null, cache_read_price: null, cache_write_price: null,
    image_input_price: null, image_output_price: null, per_request_price: null,
    intervals: [], time_pricing: createDefaultTimePricingForm()
  }
}

function groupText() {
  const rows = remainingText.value
  query.value = ''
  selectedID.value = rows[0].id
  entries.value = [...entries.value, createEntry(rows[0], rows.map(row => row.id))]
}

function update(entry: PricingFormEntry) {
  const next = [...entries.value]
  if (!entry.models.length) {
    remove()
    return
  }
  next[index.value ?? next.length] = entry
  entries.value = next
}

function remove() {
  entries.value = entries.value.filter((_, i) => i !== index.value)
}
</script>
