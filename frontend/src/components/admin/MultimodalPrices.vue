<template>
  <BaseDialog :show="true" :title="t('multimodal.pricing') + ' · ' + target.name" width="extra-wide" @close="emit('close')">
    <div v-if="loading" class="py-10 text-center">{{ t('common.loading') }}</div>
    <p v-else-if="!data" role="alert" class="text-red-500">{{ t('multimodal.loadFailed') }}</p>
    <div v-else class="space-y-4">
      <p class="input-hint">{{ t('multimodal.priceHint') }}</p>
      <p v-for="issue in data.sync_issues" :key="issue.account_id" role="status" class="text-sm text-amber-600 dark:text-amber-400">
        #{{ issue.account_id }} · {{ syncIssue(issue.codes) }}
      </p>
      <p v-if="data.sync_errors && !data.sync_issues?.length" role="status" class="text-sm text-amber-600 dark:text-amber-400">
        {{ t('multimodal.syncErrors', { count: data.sync_errors }) }}
      </p>
      <p v-if="!data.models.length" class="py-8 text-center text-sm">{{ t('multimodal.empty') }}</p>
      <div v-else class="grid gap-5 sm:grid-cols-[13rem_minmax(0,1fr)]">
        <div>
          <input v-model.trim="query" class="input mb-2" type="search" :placeholder="t('multimodal.find')" />
          <div class="max-h-44 space-y-1 overflow-y-auto sm:max-h-[53vh]">
            <button v-for="row in filtered" :key="row.id" type="button"
              class="block w-full break-all rounded-lg px-3 py-2 text-left text-sm hover:bg-gray-100 dark:hover:bg-dark-700"
              :class="{ 'bg-primary-50 text-primary-700 dark:bg-primary-900/30 dark:text-primary-300': row.id === current?.id }"
              @click="selected = row.id">
              {{ row.id }}
              <span class="block text-xs" :class="row.status === 'ready' ? 'text-gray-500' : 'text-amber-600 dark:text-amber-400'">
                {{ t('multimodal.kind.' + row.kind, row.kind) }} · {{ t('multimodal.state.' + row.status) }}
              </span>
            </button>
          </div>
        </div>
        <div v-if="current" :key="current.id" class="min-w-0 space-y-3">
          <div class="flex flex-wrap items-start justify-between gap-2">
            <div>
              <h4 class="break-all font-medium">{{ current.id }}</h4>
              <p class="input-hint">{{ t('multimodal.unit.' + current.unit, current.unit) }} · USD</p>
            </div>
            <label class="flex items-center gap-2 text-sm">
              <input type="checkbox" :checked="rule?.disabled" @change="toggleDisabled" />
              {{ t('multimodal.disable') }}
            </label>
          </div>
          <label v-if="current.unit === 'per_second' || current.kind === 'text'" class="flex items-center gap-2 text-sm">
            {{ t(current.kind === 'text' ? 'multimodal.longContext' : 'multimodal.minimum') }}
            <input class="input w-32" type="number" min="0" :step="current.kind === 'text' ? 1 : 'any'"
              :placeholder="String(current[threshold] ?? 0)" :value="rule?.[threshold]"
              @input="changeThreshold($event.target as HTMLInputElement)" />
          </label>
          <label v-if="current.kind !== 'text' && ['1m_tokens', 'per_audio_minute', 'per_provider_credit'].includes(current.unit)" class="block text-sm">
            {{ t('multimodal.reserveUnits') }}
            <input class="input mx-2 w-32" type="number" min="0.000000001" step="any"
              :placeholder="String(current.reserve_units ?? '')" :value="rule?.reserve_units"
              @input="changeThreshold($event.target as HTMLInputElement, 'reserve_units')" />
            {{ t('multimodal.unit.' + current.unit, current.unit) }}
            <span class="input-hint block">{{ t('multimodal.reserveHint') }}</span>
          </label>
          <div class="max-h-[47vh] overflow-auto">
            <table v-if="current.prices?.length" class="w-full text-left text-sm tabular-nums">
              <thead class="sticky top-0 bg-gray-50 text-xs text-gray-500 dark:bg-dark-800 dark:text-gray-400">
                <tr>
                  <th v-for="head in ['tier','reference','active','override']" :key="head" class="p-2 font-medium">
                    {{ t('multimodal.' + head) }}
                  </th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="price in current.prices" :key="price.key" class="border-b border-gray-100 dark:border-dark-700">
                  <td class="max-w-44 break-words p-2">{{ label(price.key) }}</td>
                  <td class="p-2">{{ price.reference ?? '—' }}</td>
                  <td class="p-2">
                    {{ price.rate ?? '—' }}
                    <span class="block whitespace-nowrap text-xs text-gray-500 dark:text-gray-400"
                      :title="formatTime(price.updated_at)">
                      {{ price.source === 'missing' && current.kind === 'text' && current.status === 'ready'
                        ? t('multimodal.inherit') : t('multimodal.source.' + price.source) }}
                    </span>
                  </td>
                  <td class="w-40 p-2">
                    <input type="number" min="0" step="any" class="input min-w-28 text-sm"
                      :placeholder="t('multimodal.follow')" :aria-label="label(price.key)"
                      :value="rule?.prices[price.key]" @input="changeRate(price.key, $event.target as HTMLInputElement)" />
                  </td>
                </tr>
              </tbody>
            </table>
            <p v-else class="input-hint">{{ t('multimodal.state.unsupported') }}</p>
          </div>
        </div>
      </div>
    </div>
    <template #footer>
      <div class="flex w-full flex-wrap items-center justify-end gap-3">
        <span v-if="data && formatTime(data.synced_at)" class="mr-auto text-xs text-gray-500 dark:text-gray-400">
          {{ t('multimodal.lastSync') }} {{ formatTime(data.synced_at) }}
        </span>
        <button type="button" class="btn btn-secondary" @click="emit('close')">{{ t('common.cancel') }}</button>
        <button type="button" class="btn btn-primary" :disabled="!dirty || saving || invalid.size > 0" @click="save">
          {{ t('common.save') }}
        </button>
      </div>
    </template>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import BaseDialog from '@/components/common/BaseDialog.vue'
import { useAppStore } from '@/stores/app'
import { loadPrices, savePrices, type PriceRule, type PriceScope, type PriceView } from '@/api/admin/multimodal'
import { useMediaTier } from '@/composables/useMediaTier'

const props = defineProps<{ target: { id: number; name: string }; scope: PriceScope }>()
const emit = defineEmits<{ close: [] }>()
const { t } = useI18n()
const { label, syncIssue } = useMediaTier()
const appStore = useAppStore()
const data = ref<PriceView>()
const dirty = ref(false)
const saving = ref(false)
const loading = ref(true)
const invalid = ref(new Set<string>())
const query = ref('')
const selected = ref('')
const filtered = computed(() => (data.value?.models ?? []).filter(m => m.id.toLowerCase().includes(query.value.toLowerCase())))
const current = computed(() => filtered.value.find(m => m.id === selected.value) ?? filtered.value[0])
const rule = computed(() => current.value ? data.value?.book.rules[current.value.rule_id ?? current.value.id] : undefined)
const threshold = computed(() => current.value?.kind === 'text' ? 'long_context' : 'minimum_seconds')

function formatTime(value: string) {
  return value && !value.startsWith('0001-') ? new Date(value).toLocaleString() : ''
}

function edit(): PriceRule {
  dirty.value = true
  const rules = data.value!.book.rules
  const id = current.value!.rule_id ?? current.value!.id
  if (!Object.prototype.hasOwnProperty.call(rules, id)) rules[id] = { prices: {} }
  return rules[id]
}
function toggleDisabled() {
  edit().disabled = !rule.value?.disabled
}
function valid(key: string, input: HTMLInputElement) {
  const field = current.value!.id + ':' + key
  if (!input.validity.valid || input.valueAsNumber > 1e9) {
    invalid.value.add(field)
    return false
  }
  invalid.value.delete(field)
  return true
}
function changeThreshold(input: HTMLInputElement, key: 'long_context' | 'minimum_seconds' | 'reserve_units' = threshold.value) {
  if (!valid(key, input)) return
  edit()[key] = input.value === '' ? undefined : input.valueAsNumber
}
function changeRate(key: string, input: HTMLInputElement) {
  if (!valid(key, input)) return
  const prices = edit().prices
  if (input.value === '') {
    delete prices[key]
    return
  }
  prices[key] = input.valueAsNumber
}

onMounted(async () => {
  try {
    data.value = await loadPrices(props.scope, props.target.id)
  } catch {
    appStore.showError(t('multimodal.loadFailed'))
  } finally {
    loading.value = false
  }
})

async function save() {
  if (!data.value || saving.value) return
  saving.value = true
  try {
    data.value = await savePrices(props.scope, props.target.id, data.value.book)
    dirty.value = false
    appStore.showSuccess(t('multimodal.saved'))
  } catch (error) {
    const status = (error as { status?: number }).status
    appStore.showError(t(status === 409 ? 'multimodal.conflict' : 'multimodal.saveFailed'))
  } finally {
    saving.value = false
  }
}
</script>
