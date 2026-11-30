import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, shallowMount } from '@vue/test-utils'
import type { Proxy, ProxyQualityCheckResult } from '@/types'
import ProxiesView from '../ProxiesView.vue'

const { list, getAllWithCount, checkProxyQuality } = vi.hoisted(() => ({
  list: vi.fn(), getAllWithCount: vi.fn(), checkProxyQuality: vi.fn()
}))
vi.mock('@/api/admin', () => ({ adminAPI: { proxies: { list, getAllWithCount, checkProxyQuality } } }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showError: vi.fn(), showSuccess: vi.fn(), showInfo: vi.fn() }) }))
vi.mock('vue-i18n', async () => ({
  ...await vi.importActual<typeof import('vue-i18n')>('vue-i18n'),
  useI18n: () => ({ t: (key: string) => key })
}))

const proxy: Proxy = {
  id: 1, name: 'Proxy', protocol: 'http', host: 'proxy.example', port: 8080,
  username: null, status: 'active', expires_at: null, fallback_mode: 'none',
  expiry_warn_days: 7, created_at: '2026-11-01T00:00:00Z', updated_at: '2026-11-01T00:00:00Z',
  ip_address: '192.0.2.1', country: 'Old country', timezone: 'Old/timezone',
  geo_status: 'success', geo_checked_at: '2026-11-01T00:00:00Z'
}
const qualityResult: ProxyQualityCheckResult = {
  proxy_id: 1, score: 100, grade: 'A', summary: 'OK', exit_ip: '2001:db8::1',
  country: 'Japan', country_code: 'JP', region: 'Tokyo', city: 'Tokyo', timezone: 'Asia/Tokyo',
  geo_status: 'success', geo_reason: 'ip_changed', geo_checked_at: '2026-11-29T23:59:00Z',
  base_latency_ms: 0, passed_count: 1, warn_count: 0, failed_count: 0, challenge_count: 0,
  checked_at: 1795996800, items: [{ target: 'base_connectivity', status: 'pass' }]
}

const mountView = () => shallowMount(ProxiesView, {
  global: { stubs: { AppLayout: true, TablePageLayout: true } }
})
let wrapper: ReturnType<typeof mountView>

beforeEach(() => {
  vi.clearAllMocks()
  vi.useFakeTimers({ toFake: ['Date'] })
  vi.setSystemTime(new Date('2026-11-30T00:00:00Z'))
  list.mockResolvedValue({ items: [{ ...proxy }], total: 1, pages: 1 })
  getAllWithCount.mockResolvedValue([])
  checkProxyQuality.mockResolvedValue(qualityResult)
})
afterEach(() => {
  wrapper?.unmount()
  vi.useRealTimers()
})

describe('proxy quality geography integration', () => {
  it.each(['single', 'batch'] as const)('keeps the complete geography snapshot after a %s quality check', async mode => {
    wrapper = mountView()
    await flushPromises()
    const view = wrapper.vm as unknown as {
      proxies: Proxy[]
      handleQualityCheck: (proxy: Proxy) => Promise<void>
      runBatchProxyQualityChecks: (ids: number[]) => Promise<unknown>
    }
    await (mode === 'single' ? view.handleQualityCheck(view.proxies[0]) : view.runBatchProxyQualityChecks([1]))
    expect(checkProxyQuality).toHaveBeenCalledWith(1)
    expect(view.proxies[0]).toMatchObject({
      ip_address: qualityResult.exit_ip,
      country: qualityResult.country,
      region: qualityResult.region,
      city: qualityResult.city,
      timezone: qualityResult.timezone,
      geo_status: qualityResult.geo_status,
      geo_reason: qualityResult.geo_reason,
      geo_checked_at: qualityResult.geo_checked_at,
      latency_ms: 0,
      latency_status: 'success',
      latency_checked_at: '2026-11-30T00:00:00.000Z'
    })
  })
})
