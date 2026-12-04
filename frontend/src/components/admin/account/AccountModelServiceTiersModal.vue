<template>
  <BaseDialog :show :title="t('admin.accounts.modelServiceTiers.title')" width="wide" @close="emit('close')">
    <template #default>
      <p class="mb-4 break-all text-sm font-medium text-gray-700 dark:text-gray-200">{{ accountName }}</p>
      <div v-if="loading" role="status" class="flex items-center justify-center gap-2 py-8 text-sm text-gray-500">
        <LoadingSpinner size="sm" />
        {{ t('common.loading') }}
      </div>
      <p v-else-if="error" role="alert" class="py-4 text-sm text-red-600 dark:text-red-400">{{ error }}</p>
      <p v-else-if="models.length === 0" class="py-4 text-sm text-gray-500 dark:text-gray-400">{{ t('admin.accounts.modelServiceTiers.empty') }}</p>
      <table v-else class="w-full text-left text-sm">
        <thead class="border-b border-gray-200 text-gray-500 dark:border-dark-600 dark:text-gray-400">
          <tr>
            <th scope="col" class="px-2 py-2">{{ t('admin.accounts.modelServiceTiers.model') }}</th>
            <th scope="col" class="px-2 py-2">{{ t('admin.accounts.modelServiceTiers.tiers') }}</th>
          </tr>
        </thead>
        <tbody class="divide-y divide-gray-100 dark:divide-dark-700">
          <tr v-for="model in models" :key="model.model">
            <td class="break-all px-2 py-3 text-gray-800 dark:text-gray-200">
              <div class="font-mono">{{ model.model }}</div>
              <div v-if="model.display_name !== model.model" class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ model.display_name }}</div>
            </td>
            <td class="px-2 py-3 text-gray-700 dark:text-gray-200">
              <div v-if="model.service_tiers.length" class="flex flex-wrap gap-x-3 gap-y-1">
                <span v-for="tier in model.service_tiers" :key="tier.id">{{ tierLabels[tier.id] ?? tier.id }}</span>
              </div>
              <span v-else class="text-gray-500 dark:text-gray-400">{{ t('admin.accounts.modelServiceTiers.undeclared') }}</span>
            </td>
          </tr>
        </tbody>
      </table>
    </template>
    <template #footer>
      <button type="button" class="btn btn-secondary" :disabled="loading" @click="refreshVersion++">{{ t('common.refresh') }}</button>
      <button type="button" class="btn btn-secondary" @click="emit('close')">{{ t('common.close') }}</button>
    </template>
  </BaseDialog>
</template>

<script setup lang="ts">
import { ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { getModelServiceTiers, type AccountModelServiceTiers } from '@/api/admin/accounts'
import BaseDialog from '@/components/common/BaseDialog.vue'
import LoadingSpinner from '@/components/common/LoadingSpinner.vue'
import { extractApiErrorMessage } from '@/utils/apiError'

const props = defineProps<{ show: boolean; accountId: number | null; accountName: string }>()
const emit = defineEmits<{ close: [] }>()
const { t } = useI18n()
const models = ref<AccountModelServiceTiers[]>([])
const loading = ref(false)
const error = ref('')
const refreshVersion = ref(0)
const tierLabels: Record<string, string> = { default: 'Standard', priority: 'Fast', ultrafast: 'Ultrafast' }

watch([() => props.show, () => props.accountId, refreshVersion], async ([show, accountId], _previous, onCleanup) => {
  models.value = []
  error.value = ''
  loading.value = false
  if (!show || accountId === null) return

  const controller = new AbortController()
  onCleanup(() => controller.abort())
  loading.value = true
  try {
    const result = await getModelServiceTiers(accountId, { signal: controller.signal })
    if (controller.signal.aborted) return
    models.value = result.models
  } catch (cause) {
    if (controller.signal.aborted) return
    error.value = extractApiErrorMessage(cause, t('admin.accounts.modelServiceTiers.failed'))
  } finally {
    if (!controller.signal.aborted) loading.value = false
  }
}, { immediate: true })
</script>
