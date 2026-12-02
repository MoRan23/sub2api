<template>
  <div class="space-y-3 border-t border-gray-200 pt-4 dark:border-dark-600">
    <label class="flex items-center gap-2 text-sm font-medium text-gray-700 dark:text-gray-200">
      <input type="checkbox" class="checkbox" :checked="modelValue.enabled" data-testid="short-term-enabled" @change="setEnabled" />
      {{ t('admin.accounts.openai.shortTerm') }}
    </label>
    <p class="text-xs text-gray-500 dark:text-gray-400">{{ t('admin.accounts.openai.shortTermHint') }}</p>
    <label v-if="modelValue.enabled" class="block">
      <span class="input-label">{{ t('admin.accounts.openai.expectedExpiry') }}</span>
      <input v-model="localExpiry" type="datetime-local" step="60" class="input w-full" data-testid="short-term-expiry" />
      <span class="mt-1 block text-xs text-gray-500 dark:text-gray-400">{{ t('admin.accounts.openai.expectedExpiryHint') }}</span>
    </label>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { formatDateTimeLocalInput, parseDateTimeLocalInput } from '@/utils/format'
import type { OpenAIShortTermSettings } from './openaiShortTermSettings'

const props = defineProps<{ modelValue: OpenAIShortTermSettings }>()
const emit = defineEmits<{ 'update:modelValue': [value: OpenAIShortTermSettings] }>()
const { t } = useI18n()
function setEnabled(event: Event) {
  emit('update:modelValue', { ...props.modelValue, enabled: (event.target as HTMLInputElement).checked })
}
const localExpiry = computed({
  get: () => {
    if (!props.modelValue.expectedExpiresAt) return ''
    return formatDateTimeLocalInput(new Date(props.modelValue.expectedExpiresAt).getTime() / 1000)
  },
  set: (value: string) => {
    if (!value) {
      emit('update:modelValue', { ...props.modelValue, expectedExpiresAt: null })
      return
    }
    const timestamp = parseDateTimeLocalInput(value)
    if (timestamp === null) return
    const date = new Date(timestamp * 1000)
    date.setSeconds(0, 0)
    emit('update:modelValue', { ...props.modelValue, expectedExpiresAt: date.toISOString() })
  }
})
</script>
