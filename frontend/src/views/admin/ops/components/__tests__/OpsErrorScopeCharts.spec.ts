import { mount } from '@vue/test-utils'
import { describe, expect, it, vi } from 'vitest'
import { defineComponent } from 'vue'
import OpsErrorDistributionChart from '../OpsErrorDistributionChart.vue'
import OpsErrorTrendChart from '../OpsErrorTrendChart.vue'

vi.mock('chart.js', () => ({
  Chart: { register: vi.fn() },
  ArcElement: {},
  CategoryScale: {},
  Filler: {},
  Legend: {},
  LineElement: {},
  LinearScale: {},
  PointElement: {},
  Title: {},
  Tooltip: {},
}))

vi.mock('vue-chartjs', async () => {
  const { defineComponent } = await import('vue')

  return {
    Doughnut: defineComponent({
      name: 'Doughnut',
      props: {
        data: { type: Object, required: true },
        options: { type: Object, default: () => ({}) },
      },
      template: '<div class="doughnut-stub" />',
    }),
    Line: defineComponent({
      name: 'LineChartStub',
      props: {
        data: { type: Object, required: true },
        options: { type: Object, default: () => ({}) },
      },
      template: '<div class="line-stub" />',
    }),
  }
})

vi.mock('../../utils/opsFormatters', () => ({
  formatHistoryLabel: (date: string | undefined) => date ?? '',
  sumNumbers: (values: Array<number | null | undefined>) =>
    values.reduce<number>((total, value) => total + (typeof value === 'number' && Number.isFinite(value) ? value : 0), 0),
}))

vi.mock('vue-i18n', async (importOriginal) => {
  const actual = await importOriginal<typeof import('vue-i18n')>()

  return {
    ...actual,
    useI18n: () => ({
      t: (key: string) => key,
    }),
  }
})

const HelpTooltipStub = defineComponent({
  name: 'HelpTooltip',
  props: {
    content: { type: String, default: '' },
  },
  template: '<span class="help-tooltip-stub" />',
})

const EmptyStateStub = defineComponent({
  name: 'EmptyState',
  props: {
    title: { type: String, default: '' },
    description: { type: String, default: '' },
  },
  template: '<div class="empty-state-stub" />',
})

const globalStubs = {
  stubs: {
    HelpTooltip: HelpTooltipStub,
    EmptyState: EmptyStateStub,
  },
}

describe('Ops request error charts', () => {
  it('错误分布图按 SLA 错误数统计，不把业务限制错误算进请求错误分布', () => {
    const wrapper = mount(OpsErrorDistributionChart, {
      props: {
        loading: false,
        data: {
          total: 10,
          items: [
            { status_code: 400, total: 7, sla: 2, business_limited: 5 },
            { status_code: 503, total: 3, sla: 0, business_limited: 3 },
          ],
        },
      },
      global: globalStubs,
    })

    const doughnut = wrapper.findComponent({ name: 'Doughnut' })
    expect(doughnut.exists()).toBe(true)
    expect(doughnut.props('data')).toMatchObject({
      labels: ['admin.ops.client'],
      datasets: [{ data: [2] }],
    })
  })

  it('错误分布图不把 502、503、504 状态码推断为上游错误', () => {
    const wrapper = mount(OpsErrorDistributionChart, {
      props: {
        loading: false,
        data: {
          total: 6,
          items: [
            { status_code: 502, total: 1, sla: 1, business_limited: 0 },
            { status_code: 503, total: 2, sla: 2, business_limited: 0 },
            { status_code: 504, total: 3, sla: 3, business_limited: 0 },
          ],
        },
      },
      global: globalStubs,
    })

    expect(wrapper.getComponent({ name: 'Doughnut' }).props('data')).toMatchObject({
      labels: ['502 / 503 / 504'],
      datasets: [{ data: [6] }],
    })
    expect(wrapper.text()).toContain('502 / 503 / 504')
    expect(wrapper.text()).not.toContain('admin.ops.upstream')
  })

  it('错误分布图在只有业务限制错误时显示为空态', () => {
    const wrapper = mount(OpsErrorDistributionChart, {
      props: {
        loading: false,
        data: {
          total: 4,
          items: [{ status_code: 500, total: 4, sla: 0, business_limited: 4 }],
        },
      },
      global: globalStubs,
    })

    expect(wrapper.findComponent({ name: 'Doughnut' }).exists()).toBe(false)
    expect(wrapper.find('.empty-state-stub').exists()).toBe(true)
  })

  it('错误趋势图的请求错误详情按钮排除业务限制和上游错误', async () => {
    const wrapper = mount(OpsErrorTrendChart, {
      props: {
        loading: false,
        timeRange: '1h',
        points: [
          {
            bucket_start: '2026-05-18T00:00:00Z',
            error_count_total: 927,
            business_limited_count: 5,
            error_count_sla: 922,
            request_error_count: 0,
            upstream_error_count_excl_429_529: 922,
            upstream_429_count: 0,
            upstream_529_count: 0,
          },
        ],
      },
      global: globalStubs,
    })

    const requestErrorsButton = wrapper.findAll('button')[0]
    expect(requestErrorsButton.attributes('disabled')).toBeDefined()
    const upstreamErrorsButton = wrapper.findAll('button')[1]
    expect(upstreamErrorsButton.attributes('disabled')).toBeUndefined()
    expect(wrapper.getComponent({ name: 'LineChartStub' }).props('data')).toMatchObject({
      datasets: [
        { label: 'admin.ops.requestErrors', data: [0] },
        { data: [922] },
        { data: [5] },
      ],
    })
    await upstreamErrorsButton.trigger('click')
    expect(wrapper.emitted('openUpstreamErrors')).toEqual([[]])
    expect(wrapper.emitted('openRequestErrors')).toBeUndefined()

    await wrapper.setProps({ points: [{ ...wrapper.props('points')[0], request_error_count: 1 }] })
    expect(requestErrorsButton.attributes('disabled')).toBeUndefined()
    expect(wrapper.getComponent({ name: 'LineChartStub' }).props('data').datasets[0].data).toEqual([1])
    await requestErrorsButton.trigger('click')
    expect(wrapper.emitted('openRequestErrors')).toEqual([[]])
  })
})
