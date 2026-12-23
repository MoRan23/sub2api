import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import PlazaGroupSection from '../PlazaGroupSection.vue'
import ModelPlazaContent from '../ModelPlazaContent.vue'
import PlazaFilterBar from '../PlazaFilterBar.vue'
import PlazaModelPricingTable from '../PlazaModelPricingTable.vue'
import type { ModelPlazaGroup, PlazaModel } from '@/api/modelPlaza'

vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({ isAuthenticated: true }) }))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string) => key
    })
  }
})

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({ cachedPublicSettings: null })
}))

function ladderModel(tiers: number): PlazaModel {
  const intervals = Array.from({ length: tiers }, (_, i) => ({
    min_tokens: i * 272000,
    max_tokens: i === tiers - 1 ? null : (i + 1) * 272000,
    tier_label: '',
    input_price: 5e-6,
    output_price: 3e-5,
    cache_write_price: null,
    cache_read_price: null,
    per_request_price: null
  }))
  return {
    name: 'gpt-5.6-sol',
    platform: 'openai',
    pricing: {
      billing_mode: 'token',
      input_price: 5e-6,
      output_price: 3e-5,
      cache_write_price: null,
      cache_read_price: null,
      image_input_price: null,
      image_output_price: null,
      per_request_price: null,
      intervals: []
    },
    official_pricing: {
      input_price: 5e-6,
      output_price: 3e-5,
      cache_write_price: null,
      cache_read_price: null,
      intervals
    }
  }
}

function group(overrides: Partial<ModelPlazaGroup> = {}): ModelPlazaGroup {
  return {
    id: 1,
    name: 'g',
    description: '',
    platform: 'openai',
    subscription_type: 'standard',
    rate_multiplier: 1,
    peak_rate_enabled: false,
    peak_start: '',
    peak_end: '',
    peak_rate_multiplier: 1,
    is_exclusive: false,
    image_rate_independent: false,
    image_rate_multiplier: 1,
    video_rate_independent: false,
    video_rate_multiplier: 1,
    long_context_pricing_enabled: true,
    models: [ladderModel(2)],
    ...overrides
  }
}

function mountSection(g: ModelPlazaGroup) {
  return mount(PlazaGroupSection, {
    props: { group: g },
    global: {
      stubs: {
        GroupBadge: true,
        Icon: true,
        PlazaModelPricingTable: true
      }
    }
  })
}

const NOTE = 'modelPlaza.detail.longContextDisabledNote'

describe('PlazaGroupSection 长上下文说明', () => {
  it('keeps text in the shared table and renders only media in the tier list', () => {
    const text = { ...ladderModel(1), platform: 'multimodal', multimodal: {
      id: 'gpt-5.6-sol', kind: 'text', unit: '1m_tokens', supported_endpoints: ['/v1/responses'], prices: { input: 5 }
    } }
    const video = {
      name: 'happywan', platform: 'multimodal', pricing: null, official_pricing: null,
      multimodal: { id: 'happywan', kind: 'video', unit: 'second', supported_endpoints: ['/v1/videos'], prices: { '720p': .3 } }
    }
    const wrapper = mountSection(group({ platform: 'multimodal', models: [text, video] }))
    expect(wrapper.getComponent(PlazaModelPricingTable).props('models')).toEqual([text])
    expect(wrapper.findAll('details')).toHaveLength(1)
    expect(wrapper.get('details').text()).toContain('happywan')
    expect(wrapper.get('details').text()).toContain('/v1/videos')
  })

  it('passes video-specific rates to the pricing table', () => {
    const wrapper = mountSection(group({ video_rate_independent: true, video_rate_multiplier: 0 }))
    expect(wrapper.findComponent(PlazaModelPricingTable).props()).toMatchObject({
      videoRateIndependent: true,
      videoRateMultiplier: 0
    })
    wrapper.unmount()
  })
  it('分组关闭阶梯且组内有官方阶梯模型时显示说明', () => {
    const wrapper = mountSection(group({ long_context_pricing_enabled: false }))
    expect(wrapper.text()).toContain(NOTE)
  })

  it('分组开启阶梯时不显示', () => {
    const wrapper = mountSection(group({ long_context_pricing_enabled: true }))
    expect(wrapper.text()).not.toContain(NOTE)
  })

  it('分组关闭但没有官方阶梯模型时不显示', () => {
    const wrapper = mountSection(
      group({ long_context_pricing_enabled: false, models: [ladderModel(1)] })
    )
    expect(wrapper.text()).not.toContain(NOTE)
  })

  it('旧后端缺少开关字段时不显示', () => {
    const g = group()
    delete (g as Partial<ModelPlazaGroup>).long_context_pricing_enabled
    const wrapper = mountSection(g)
    expect(wrapper.text()).not.toContain(NOTE)
  })
})

describe('PlazaGroupSection 高峰配置传递', () => {
  it('分组启用高峰时把窗口描述与倍率传给价格表', () => {
    const wrapper = mountSection(
      group({
        subscription_type: 'subscription',
        peak_rate_enabled: true,
        peak_start: '14:00',
        peak_end: '18:00',
        peak_rate_multiplier: 1.5
      })
    )
    const table = wrapper.findComponent(PlazaModelPricingTable)
    // appStore mock 无 server_utc_offset,窗口描述不带时区标注
    expect(table.props('peakWindow')).toBe('14:00-18:00 ×1.5')
    expect(table.props('peakRateMultiplier')).toBe(1.5)
  })

  it('分组未启用高峰时窗口描述为空串', () => {
    const wrapper = mountSection(group())
    expect(wrapper.findComponent(PlazaModelPricingTable).props('peakWindow')).toBe('')
  })
})

it('switches personal prices, independent media and sorted filters on server time without reloading', async () => {
  vi.useFakeTimers()
  vi.setSystemTime(new Date('2026-12-24T06:30:00Z'))
  const scheduled = group({
    rate_multiplier: 1.5, user_rate_multiplier: 1.4, image_rate_independent: true, image_rate_multiplier: 0.4,
    rate_schedule: {
      observed_at: '2026-12-24T05:59:59Z', timezone: 'Asia/Shanghai', regular_rate_multiplier: 1.4,
      image_rate_multiplier: 0.4,
      periods: [{
        starts_at: '2026-12-24T14:00:00+08:00', ends_at: '2026-12-24T14:01:00+08:00',
        rate_multiplier: 1.12, group_rate_multiplier: 1.2, image_rate_multiplier: 0
      }]
    }
  })
  const wrapper = mount(ModelPlazaContent, {
    props: { response: { description: '', groups: [scheduled, group({ id: 2, rate_multiplier: 1.3 })] }, loading: false },
    global: { stubs: { GroupBadge: true, Icon: true, PlazaFilterBar: true, PlazaModelPricingTable: true } }
  })
  try {
    const filters = wrapper.getComponent(PlazaFilterBar)
    expect(filters.props('rates')).toEqual([1.3, 1.4])
    expect(wrapper.text()).toContain('groupRates.upcoming')
    await vi.advanceTimersByTimeAsync(1000)
    expect(filters.props('rates')).toEqual([1.12, 1.3])
    expect(wrapper.text()).toContain('groupRates.active')
    expect(wrapper.text()).toContain('1.4× → 1.12×')
    expect(wrapper.text()).toContain('14:01 (Asia/Shanghai)')
    expect(wrapper.getComponent(PlazaGroupSection).props('group').id).toBe(1)
    expect(wrapper.getComponent(PlazaModelPricingTable).props('imageRateMultiplier')).toBe(0)
    filters.vm.$emit('update:rate', 1.12)
    await vi.advanceTimersByTimeAsync(60000)
    expect(filters.props('rate')).toBe('all')
    expect(filters.props('rates')).toEqual([1.3, 1.4])
    expect(wrapper.getComponent(PlazaGroupSection).props('group').id).toBe(2)
    expect(wrapper.text()).not.toContain('groupRates.active')
    expect(scheduled.image_rate_multiplier).toBe(0.4)
  } finally {
    wrapper.unmount()
    vi.useRealTimers()
  }
})
