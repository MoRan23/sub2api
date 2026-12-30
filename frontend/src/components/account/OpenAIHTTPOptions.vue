<template>
  <div class="space-y-4">
    <div v-for="field in fields" :key="field.key" class="flex items-center justify-between gap-4">
      <div>
        <div class="text-sm font-medium text-gray-700 dark:text-gray-300">{{ field.label }}</div>
        <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ field.description }}</p>
      </div>
      <Toggle
        :data-testid="field.key"
        :aria-label="field.label"
        :model-value="options[field.key]"
        @update:model-value="options = { ...options, [field.key]: $event }"
      />
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import Toggle from '@/components/common/Toggle.vue'
import type { OpenAIHTTPOptions } from './openaiHTTPOptions'

const options = defineModel<OpenAIHTTPOptions>({ required: true })
const { t } = useI18n()
const fields = computed(() => [
  {
    key: 'openai_output_token_replay',
    label: t('admin.accounts.openai.outputTokenReplay'),
    description: t('admin.accounts.openai.outputTokenReplayDesc')
  },
  {
    key: 'openai_concurrent_reasoning_summaries',
    label: t('admin.accounts.openai.concurrentReasoningSummaries'),
    description: t('admin.accounts.openai.concurrentReasoningSummariesDesc')
  },
  {
    key: 'openai_reasoning_effort_updates',
    label: t('admin.accounts.openai.reasoningEffortUpdates'),
    description: t('admin.accounts.openai.reasoningEffortUpdatesDesc')
  }
] as const)
</script>
