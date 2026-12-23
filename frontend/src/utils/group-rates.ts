import type { GroupRateSchedule, GroupTemporaryRate } from '@/types'

export function activeRatePeriod(schedule: GroupRateSchedule | undefined, now: number) {
  return schedule?.periods.find(p => Date.parse(p.starts_at) <= now && now < Date.parse(p.ends_at))
}

export function periodStatus(period: GroupTemporaryRate, now: number) {
  if (!period.enabled) return 'disabled'
  if (now >= Date.parse(period.ends_at)) return 'ended'
  return now >= Date.parse(period.starts_at) ? 'active' : 'upcoming'
}

export function displayRate(rate: number) {
  return String(Number(rate.toPrecision(10))) + '×'
}

export function validatePeriods(periods: GroupTemporaryRate[]) {
  const sorted = [...periods].sort((a, b) => Date.parse(a.starts_at) - Date.parse(b.starts_at))
  let lastEnd = -Infinity
  for (const period of sorted) {
    const start = Date.parse(period.starts_at)
    const end = Date.parse(period.ends_at)
    if (!(start < end)) return 'invalidTime'
    if (!(period.rate_multiplier > 0)) return 'invalidRate'
    if (!period.enabled) continue
    if (start < lastEnd) return 'overlap'
    lastEnd = end
  }
}

// datetime-local represents a wall clock minute at the site, independent of the browser zone.
export function siteMinutes(timeZone: string) {
  const formatter = new Intl.DateTimeFormat('sv-SE', {
    timeZone, year: 'numeric', month: '2-digit', day: '2-digit',
    hour: '2-digit', minute: '2-digit', hourCycle: 'h23'
  })
  const format = (instant: number) => formatter.format(instant).replace(' ', 'T')
  return {
    fromISO: (iso: string) => iso ? format(Date.parse(iso)) : '',
    toISO(value: string) {
      const wall = Date.parse(value + 'Z')
      if (!Number.isFinite(wall)) return ''
      const adjust = (instant: number) => instant + wall - Date.parse(format(instant) + 'Z')
      const utc = adjust(adjust(wall))
      // A skipped minute at a daylight saving transition cannot be scheduled.
      return format(utc) === value ? new Date(utc).toISOString() : ''
    }
  }
}
