<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAppStore } from '@/stores/app'
import { useGroupRateClock } from '@/composables/useGroupRateClock'
import { periodStatus, siteMinutes } from '@/utils/group-rates'
import type { GroupTemporaryRate } from '@/types'

const props = defineProps<{ rate: number; imageIndependent: boolean; videoIndependent: boolean }>()
const periods = defineModel<GroupTemporaryRate[]>({ required: true })
const { t } = useI18n()
const app = useAppStore()
const zone = computed(() => app.cachedPublicSettings?.server_timezone || 'Asia/Shanghai')
const minutes = computed(() => siteMinutes(zone.value))
const now = useGroupRateClock()
const fields = computed(() => [
  { label: 'rate', rate: 'rate_multiplier', floor: 'min_rate_multiplier', visible: true },
  { label: 'image', rate: 'image_rate_multiplier', floor: 'min_image_rate_multiplier', visible: props.imageIndependent },
  { label: 'video', rate: 'video_rate_multiplier', floor: 'min_video_rate_multiplier', visible: props.videoIndependent }
] as const)

function addPeriod() {
  const start = Math.max(Math.ceil(now.value / 60000) * 60000,
    ...periods.value.filter(p => p.enabled && p.ends_at).map(p => Date.parse(p.ends_at)))
  periods.value = [...periods.value, {
    enabled: true,
    starts_at: new Date(start).toISOString(),
    ends_at: new Date(start + 3600000).toISOString(),
    rate_multiplier: props.rate
  }]
}

function optionalRate(value: string) {
  return value === '' ? undefined : Number(value)
}

function updateRate(period: GroupTemporaryRate, field: typeof fields.value[number], value: string) {
  if (field.rate === 'rate_multiplier') {
    period.rate_multiplier = Number(value)
    return
  }
  period[field.rate] = optionalRate(value)
  if (value === '') period[field.floor] = undefined
}
</script>

<template>
  <div class="rounded-lg border border-gray-200 p-3 dark:border-dark-600">
    <div class="flex items-center justify-between gap-2">
      <span class="text-sm font-medium text-gray-800 dark:text-gray-100">
        {{ t('groupRates.title') }} <span class="text-xs font-normal text-gray-500">{{ zone }}</span>
      </span>
      <button type="button" class="btn btn-secondary btn-sm" :disabled="periods.length >= 64" @click="addPeriod">
        + {{ t('groupRates.add') }}
      </button>
    </div>
    <p v-if="periods.length" class="input-hint">{{ t('groupRates.hint') }}</p>
    <div v-for="(period, index) in periods" :key="index" class="mt-3 space-y-2 border-t pt-3 dark:border-dark-600">
      <div class="flex items-center gap-3 text-xs">
        <label class="flex items-center gap-2">
          <input v-model="period.enabled" type="checkbox" />
          {{ t('groupRates.enable') }}
        </label>
        <span :class="periodStatus(period, now) === 'active' ? 'text-emerald-600 dark:text-emerald-400' : 'text-gray-500'">
          {{ t('groupRates.' + periodStatus(period, now)) }}
        </span>
        <button type="button" class="ml-auto text-red-500" @click="periods.splice(index, 1)">
          {{ t('groupRates.remove') }}
        </button>
      </div>
      <div class="grid gap-2 sm:grid-cols-2">
        <label v-for="key in (['starts_at', 'ends_at'] as const)" :key="key" class="min-w-0 text-xs">
          {{ t(key === 'starts_at' ? 'groupRates.start' : 'groupRates.end') }}
          <input
            class="input mt-1" type="datetime-local" required
            :value="minutes.fromISO(period[key])"
            @change="period[key] = minutes.toISO(($event.target as HTMLInputElement).value)"
          />
        </label>
      </div>
      <template v-for="field in fields" :key="field.rate">
        <div v-if="field.visible" class="grid grid-cols-2 gap-2 text-xs">
          <label>
            {{ t('groupRates.' + field.label) }}
            <input
              class="input mt-1" type="number" min="0" step="any" :required="field.label === 'rate'"
              :value="period[field.rate]" :placeholder="t('groupRates.keep')"
              @input="updateRate(period, field, ($event.target as HTMLInputElement).value)"
            />
          </label>
          <label>
            {{ t('groupRates.minimum') }}
            <input
              class="input mt-1" type="number" min="0" step="any" :placeholder="t('groupRates.noFloor')"
              :value="period[field.floor]" :disabled="period[field.rate] == null"
              @input="period[field.floor] = optionalRate(($event.target as HTMLInputElement).value)"
            />
          </label>
        </div>
      </template>
    </div>
  </div>
</template>
