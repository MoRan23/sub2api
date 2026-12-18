<template>
  <div class="mt-3 space-y-3 text-xs">
    <label class="flex flex-wrap items-center justify-between gap-2">
      <span>{{ t('multimodal.allTiers') }} · USD / {{ t('multimodal.unit.' + offer.unit, offer.unit) }}</span>
      <input
        type="number" step="any" min="0" class="input w-32 text-sm"
        :value="entry.per_request_price" :placeholder="t('multimodal.follow')"
        @input="emit('update', { ...entry, per_request_price: ($event.target as HTMLInputElement).value || null })"
      />
    </label>
    <div class="grid grid-cols-[1fr_auto_8rem] items-center gap-x-4 gap-y-2">
      <span>{{ t('multimodal.tier') }}</span>
      <span>{{ t('multimodal.reference') }}</span>
      <span>{{ t('multimodal.override') }}</span>
      <template v-for="(price, i) in offer.prices" :key="price.key">
        <span>{{ label(price.key) }}</span>
        <span class="text-end tabular-nums">{{ price.reference ?? '—' }}</span>
        <input
          type="number" step="any" min="0" class="input text-sm"
          :aria-label="label(price.key)"
          :value="tiers.get(price.key.toLowerCase())?.per_request_price"
          :placeholder="String(entry.per_request_price ?? price.reference ?? t('multimodal.follow'))"
          @input="changeTier(price.key, i, ($event.target as HTMLInputElement).value)"
        />
      </template>
    </div>
    <p v-if="offer.minimum_seconds" class="input-hint">{{ t('multimodal.minimum') }}: {{ offer.minimum_seconds }}</p>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { useMediaTier } from '@/composables/useMediaTier'
import type { MultimodalOffer } from '@/api/admin/multimodal'
import type { PricingFormEntry } from './types'

const props = defineProps<{ offer: MultimodalOffer; entry: PricingFormEntry }>()
const emit = defineEmits<{ update: [entry: PricingFormEntry] }>()
const { t } = useI18n()
const { label } = useMediaTier()
const tiers = computed(() => new Map(props.entry.intervals.map(tier => [tier.tier_label.toLowerCase(), tier])))

function changeTier(key: string, order: number, value: string) {
  const existing = tiers.value.get(key.toLowerCase())
  const intervals = props.entry.intervals.filter(interval => interval !== existing)
  if (value !== '') {
    intervals.push({
      min_tokens: 0, max_tokens: null, tier_label: key, sort_order: order,
      input_price: null, output_price: null, cache_write_price: null, cache_read_price: null,
      input_multiplier: null, output_multiplier: null, cache_write_multiplier: null, cache_read_multiplier: null,
      ...existing, per_request_price: value
    })
  }
  emit('update', { ...props.entry, intervals })
}
</script>
