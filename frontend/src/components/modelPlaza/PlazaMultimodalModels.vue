<template>
  <div class="divide-y divide-gray-200 dark:divide-dark-700">
    <details v-for="model in models" :key="model.id" class="px-5 py-3 text-sm">
      <summary class="cursor-pointer break-all">
        <strong>{{ model.id }}</strong>
        <span class="ml-3 text-gray-500 dark:text-gray-400">
          {{ t('multimodal.kind.' + model.kind, model.kind) }} · USD / {{ t('multimodal.unit.' + model.unit, model.unit) }}
        </span>
      </summary>
      <div class="mt-3 grid gap-4 md:grid-cols-2">
        <dl class="space-y-1">
          <div v-for="(value, key) in model.prices" :key="key" class="flex justify-between gap-4">
            <dt>{{ label(String(key)) }}</dt>
            <dd class="font-mono tabular-nums">{{ formatScaled(value, multiplier(model.kind)) }}</dd>
          </div>
          <div v-if="model.minimum_seconds">{{ t('multimodal.minimum') }}: {{ model.minimum_seconds }}</div>
          <div v-if="model.long_context">{{ t('multimodal.longContext') }}: {{ model.long_context }}</div>
        </dl>
        <div>
          <div v-for="(limit, index) in model.available_limits" :key="index" class="mb-1 text-xs">
            <span v-if="limit.resolution">{{ t('multimodal.maxResolution') }}: {{ limit.resolution }}</span>
            <span v-if="limit.seconds" class="ms-2">{{ t('multimodal.maxSeconds') }}: {{ limit.seconds }}</span>
          </div>
          <div v-for="path in model.supported_endpoints" :key="path" class="mb-2">
            <code>{{ path }}</code>
            <div v-for="field in limits(model, path)" :key="field" class="break-words text-xs text-gray-500 dark:text-gray-400">{{ field }}</div>
          </div>
          <span v-if="model.input_modalities?.length">{{ t('multimodal.input') }}: {{ model.input_modalities.join(', ') }}</span>
        </div>
      </div>
    </details>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import type { ModelPlazaGroup } from '@/api/modelPlaza'
import type { MultimodalModel } from '@/types/multimodal'
import { useMediaTier } from '@/composables/useMediaTier'
import { formatScaled } from '@/utils/pricing'

const props = defineProps<{ group: ModelPlazaGroup }>()
const { t } = useI18n()
const { label } = useMediaTier()
const models = computed(() => props.group.models.flatMap(row =>
  row.multimodal && (row.multimodal.kind !== 'text' || !row.pricing) ? [row.multimodal] : []))

function multiplier(kind: string) {
  if (kind === 'image' && props.group.image_rate_independent) return props.group.image_rate_multiplier
  if (kind === 'video' && props.group.video_rate_independent) return props.group.video_rate_multiplier
  return props.group.user_rate_multiplier ?? props.group.rate_multiplier
}

function limits(model: MultimodalModel, path: string) {
  return Object.entries(model.parameters?.[path]?.properties ?? {}).flatMap(([key, spec]) => {
    if (spec.enum?.length) return [key + ': ' + spec.enum.join(', ')]
    if (spec.minimum == null && spec.maximum == null) return []
    return [key + ': ' + (spec.minimum ?? '…') + ' – ' + (spec.maximum ?? '…')]
  })
}
</script>
