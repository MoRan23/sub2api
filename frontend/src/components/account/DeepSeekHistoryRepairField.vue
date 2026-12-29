<template>
  <div
    v-if="type === 'apikey' && ['openai', 'deepseek', 'multimodal'].includes(platform)"
    class="flex items-center justify-between gap-4"
  >
    <div>
      <span class="input-label mb-0">{{ t('admin.accounts.deepseekHistoryRepair') }}</span>
      <p class="input-hint">{{ t('admin.accounts.deepseekHistoryRepairHint') }}</p>
    </div>
    <Toggle
      v-model="enabled"
      data-testid="deepseek-history-repair"
      :aria-label="t('admin.accounts.deepseekHistoryRepair')"
    />
  </div>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import Toggle from '@/components/common/Toggle.vue'

defineProps<{ platform: string; type: string }>()
const enabled = defineModel<boolean>({ required: true })
const { t } = useI18n()
</script>
