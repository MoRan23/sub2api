<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { useGroupRateClock } from '@/composables/useGroupRateClock'
import { displayRate } from '@/utils/group-rates'
import type { GroupRateSchedule } from '@/types'

const props = defineProps<{ schedule: GroupRateSchedule }>()
const { t } = useI18n()
const now = useGroupRateClock(() => props.schedule.observed_at)
const periods = computed(() => props.schedule.periods.filter(p => now.value < Date.parse(p.ends_at)))
const minute = (value: string) => value.slice(0, 16).replace('T', ' ')
</script>

<template>
  <span v-if="periods.length" class="mt-1 block whitespace-normal text-left text-xs font-normal leading-relaxed">
    <span v-for="p in periods" :key="p.starts_at" class="block">
      <span class="font-medium text-teal-700 dark:text-teal-300">
        {{ t(now >= Date.parse(p.starts_at) ? 'groupRates.active' : 'groupRates.upcoming') }}
        {{ displayRate(schedule.regular_rate_multiplier) }} → {{ displayRate(p.rate_multiplier) }}
        <span v-if="schedule.image_rate_multiplier != null && p.image_rate_multiplier != null">
          · {{ t('groupRates.image') }} {{ displayRate(schedule.image_rate_multiplier) }} → {{ displayRate(p.image_rate_multiplier) }}
        </span>
        <span v-if="schedule.video_rate_multiplier != null && p.video_rate_multiplier != null">
          · {{ t('groupRates.video') }} {{ displayRate(schedule.video_rate_multiplier) }} → {{ displayRate(p.video_rate_multiplier) }}
        </span>
      </span>
      <span class="inline-block text-gray-500 dark:text-gray-400">
        {{ minute(p.starts_at) }} – {{ minute(p.ends_at) }} ({{ schedule.timezone }})
      </span>
    </span>
  </span>
</template>
