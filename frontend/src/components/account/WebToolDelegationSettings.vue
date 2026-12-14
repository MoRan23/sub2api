<template>
  <section class="space-y-3 border-t border-gray-200 pt-4 dark:border-dark-600" data-testid="web-tool-settings">
    <div class="flex items-center justify-between gap-4">
      <div>
        <label class="input-label mb-0">{{ t('admin.accounts.webTools.title') }}</label>
        <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ t('admin.accounts.webTools.hint') }}</p>
      </div>
      <Toggle v-model="settings.enabled" data-testid="web-tool-enabled" :aria-label="t('admin.accounts.webTools.title')" />
    </div>
    <template v-if="settings.enabled">
      <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
        <div>
          <label class="input-label">{{ t('admin.accounts.webTools.group') }}</label>
          <Select v-model="settings.target_group_id" :options="targets" data-testid="web-tool-group" />
        </div>
        <div>
          <label class="input-label">{{ t('admin.accounts.webTools.provider') }}</label>
          <Select v-model="settings.provider" :options="providers" data-testid="web-tool-provider" />
        </div>
        <label v-if="canUseOpenAI" class="block">
          <span class="input-label">{{ t('admin.accounts.webTools.model') }}</span>
          <input
            v-model.trim="settings.openai_model"
            class="input"
            data-testid="web-tool-model"
            :placeholder="t('admin.accounts.webTools.modelPlaceholder')"
            :required="settings.provider === 'openai' || target?.platform === 'openai'"
          />
        </label>
        <label class="block">
          <span class="input-label">{{ t('admin.accounts.webTools.rounds') }}</span>
          <input v-model.number="settings.max_rounds" class="input" type="number" min="1" max="10" step="1" required data-testid="web-tool-rounds" />
        </label>
      </div>
      <p v-if="canUseOpenAI && settings.provider === 'auto' && target?.platform !== 'openai'" class="text-xs text-gray-500 dark:text-gray-400">
        {{ t('admin.accounts.webTools.autoHint') }}
      </p>
      <div v-if="canUseOpenAI && settings.openai_model" class="flex items-center justify-between gap-4">
        <div>
          <label class="input-label mb-0">{{ t('admin.accounts.webTools.fallback') }}</label>
          <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ t('admin.accounts.webTools.fallbackHint') }}</p>
        </div>
        <Toggle v-model="settings.allow_model_fallback" data-testid="web-tool-fallback" :aria-label="t('admin.accounts.webTools.fallback')" />
      </div>
      <p v-if="error" role="alert" class="text-xs text-red-600 dark:text-red-400">{{ t(error) }}</p>
      <p class="text-xs text-gray-500 dark:text-gray-400">{{ t('admin.accounts.webTools.pricing') }}</p>
    </template>
  </section>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import Select from '@/components/common/Select.vue'
import Toggle from '@/components/common/Toggle.vue'
import type { AdminGroup } from '@/types'
import { webToolSettingsError, type WebToolSettings } from './webToolDelegation'

const props = defineProps<{ groups: AdminGroup[] }>()
const settings = defineModel<WebToolSettings>({ required: true })
const { t } = useI18n()
const target = computed(() => props.groups.find(group => group.id === settings.value.target_group_id))
const targets = computed(() => [
  { label: t('admin.accounts.webTools.currentGroup'), value: 0 },
  ...props.groups
    .filter(group => group.status === 'active' && ['deepseek', 'openai', 'composite'].includes(group.platform))
    .map(group => ({ label: group.name, value: group.id }))
])
const providers = computed(() => [
  { label: t('admin.accounts.webTools.auto'), value: 'auto' },
  { label: 'DeepSeek Search / Fetch', value: 'deepseek' },
  { label: 'OpenAI', value: 'openai' }
])
const canUseOpenAI = computed(() => settings.value.provider !== 'deepseek' &&
  (settings.value.provider === 'openai' || target.value?.platform !== 'deepseek'))
const error = computed(() => webToolSettingsError(settings.value, props.groups))
</script>
