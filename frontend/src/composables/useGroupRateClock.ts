import { onScopeDispose, readonly, shallowRef, watch } from 'vue'

// All windows start and end on whole minutes. Share a single timer across
// group badges, dropdowns and pricing tables, including after a tab wakes up.
const now = shallowRef(Date.now())
let users = 0
let timer: ReturnType<typeof setTimeout>
let offset = 0
let latestObservation = 0

function tick() {
  clearTimeout(timer)
  now.value = Date.now() + offset
  timer = setTimeout(tick, 60_000 - now.value % 60_000)
}

export function useGroupRateClock(observedAt?: () => string | undefined) {
  if (++users === 1) {
    tick()
    document.addEventListener('visibilitychange', tick)
  }
  if (observedAt) {
    watch(observedAt, value => {
      if (!value) return
      const observed = Date.parse(value)
      if (observed <= latestObservation) return
      latestObservation = observed
      offset = observed - Date.now()
      tick()
    }, { immediate: true })
  }
  onScopeDispose(() => {
    if (--users > 0) return
    clearTimeout(timer)
    document.removeEventListener('visibilitychange', tick)
  })
  return readonly(now)
}
