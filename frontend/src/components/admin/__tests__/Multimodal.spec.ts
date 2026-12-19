import { mount, flushPromises } from '@vue/test-utils'
import { reactive } from 'vue'
import { createI18n } from 'vue-i18n'
import { expect, it, vi } from 'vitest'
import MultimodalPrices from '../MultimodalPrices.vue'
import MultimodalChannelPricing from '../channel/MultimodalChannelPricing.vue'
import { formIntervalsToAPI, formTimePricingToAPI, mTokToPerToken, type PricingFormEntry } from '../channel/types'
import MultimodalPlanEditor from '@/components/account/MultimodalPlanEditor.vue'
import { accountPlan } from '@/components/account/multimodalPlan'
import { multimodalZh } from '@/i18n/locales/multimodal'
import { loadPrices, savePrices, syncMultimodal, type PriceView } from '@/api/admin/multimodal'

vi.mock('@/api/admin/multimodal', () => ({
  loadPrices: vi.fn(), savePrices: vi.fn(), syncMultimodal: vi.fn()
}))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showSuccess: vi.fn(), showError: vi.fn() }) }))

const i18n = createI18n({
  legacy: false,
  missingWarn: false,
  fallbackWarn: false,
  locale: 'zh',
  messages: { zh: { multimodal: multimodalZh, common: { save: '保存', cancel: '取消', loading: '加载中' } } }
})

const textOffer = (id: string): PriceView['models'][number] => ({
  id, kind: 'text', unit: '1m_tokens', protocols: ['responses'], status: 'ready', version: 'v1',
  prices: [{ key: 'input', source: 'catalog', updated_at: '', reference: 2, rate: 2 }]
})

function channelView(): PriceView {
  return {
    synced_at: '', sync_errors: 1, sync_issues: [{ account_id: 7, codes: ['text_pricing'] }],
    book: { version: 0, updated_at: '', rules: {} },
    models: [textOffer('alpha'), textOffer('beta'), textOffer('gamma'), {
      id: 'wan', kind: 'video', unit: 'second', protocols: ['videos'], status: 'ready', version: 'v1',
      prices: [{ key: '720p', source: 'catalog', updated_at: '', rate: .25, reference: .25 }]
    }]
  }
}

function mountChannel() {
  return mount(MultimodalChannelPricing, {
    props: { groupIds: [118], modelValue: [] as PricingFormEntry[] },
    global: { plugins: [i18n], stubs: { Select: true, Icon: true, ModelTagInput: true } }
  })
}

it('uses native token price cards and time periods, grouping only remaining text models', async () => {
  vi.mocked(loadPrices).mockResolvedValue(channelView())
  const wrapper = mountChannel()
  await flushPromises()
  expect(loadPrices).toHaveBeenCalledWith('group', 118)
  expect(wrapper.get('[role="status"]').text()).toContain('#7 · 文本报价同步失败')
  expect(wrapper.findAll('[aria-pressed]')).toHaveLength(4)
  expect(wrapper.emitted('update:modelValue')).toBeUndefined()
  await wrapper.get('.pricing-default-grid input').setValue('3')
  await wrapper.get('[data-testid="add-time-period"]').trigger('click')
  await wrapper.get('section input[type="number"]').setValue('2')
  await wrapper.get('button.btn-sm').trigger('click')
  const entries = wrapper.emitted<[PricingFormEntry[]]>('update:modelValue')!.at(-1)![0]
  expect(entries).toHaveLength(2)
  expect(entries[0].models).toEqual(['alpha'])
  expect(mTokToPerToken(entries[0].input_price)).toBe(3e-6)
  expect(formTimePricingToAPI(entries[0].time_pricing)?.periods[0].multiplier).toBe(2)
  expect(entries[1]).toMatchObject({ models: ['beta', 'gamma'], billing_mode: 'token', input_price: null })
})

it('keeps per-second rates in USD and removes a cleared tier even after setting it to zero', async () => {
  vi.mocked(loadPrices).mockResolvedValue(channelView())
  const wrapper = mountChannel()
  await flushPromises()
  await wrapper.get('[type="search"]').setValue('wan')
  const field = wrapper.get('[aria-label="720p"]')
  expect(field.attributes('placeholder')).toBe('0.25')
  const latest = () => wrapper.emitted<[PricingFormEntry[]]>('update:modelValue')!.at(-1)![0][0]
  await field.setValue('0.32')
  expect(latest().billing_mode).toBe('video')
  expect(formIntervalsToAPI(latest().intervals)[0]).toMatchObject({ tier_label: '720p', per_request_price: .32 })
  await field.setValue('0')
  expect(formIntervalsToAPI(latest().intervals)[0].per_request_price).toBe(0)
  await field.setValue('')
  expect(latest().intervals).toEqual([])
})

it('discards stale group responses after changing channel membership', async () => {
  const previous = Promise.withResolvers<PriceView>()
  vi.mocked(loadPrices).mockReturnValueOnce(previous.promise).mockResolvedValueOnce({
    ...channelView(), models: [textOffer('new-model')]
  })
  const wrapper = mountChannel()
  await wrapper.setProps({ groupIds: [119] })
  await flushPromises()
  previous.resolve(channelView())
  await flushPromises()
  expect(wrapper.get('[aria-pressed]').text()).toContain('new-model')
  expect(wrapper.findAll('[aria-pressed]')).toHaveLength(1)
})

it('keeps existing limits when adding the synchronized models and does not enable paid usage', async () => {
  const source = { multimodal_plan: { models: { video: { resolution: '720p', seconds: 20 } } } }
  const plan = reactive(accountPlan(source))
  vi.mocked(syncMultimodal).mockResolvedValue({ models: ['video', 'image'], synced_at: '', sync_error: '' })
  const wrapper = mount(MultimodalPlanEditor, {
    props: { accountId: 7, modelValue: plan }, global: { plugins: [i18n] }
  })
  expect(plan).toMatchObject({ concurrency: 0, image_concurrency: 3, video_concurrency: 1 })
  const limits = wrapper.findAll('input[type="number"][required]')
  await limits[0].setValue('7')
  await limits[1].setValue('2')
  await wrapper.get('.btn-sm').trigger('click')
  await flushPromises()
  expect(syncMultimodal).toHaveBeenCalledWith(7)
  await wrapper.findAll('button').find(b => b.text() === '添加全部')!.trigger('click')
  expect(plan.models).toEqual({ video: { resolution: '720p', seconds: 20 }, image: {} })
  expect(plan).toMatchObject({ concurrency: 0, image_concurrency: 7, video_concurrency: 2, allow_paid: false })
  await wrapper.get('[aria-label="分辨率上限"]').setValue('1080p')
  expect(source.multimodal_plan.models.video.resolution).toBe('720p')
})

it('preserves zero, removes cleared overrides and sends the loaded book version', async () => {
  const view: PriceView = {
    synced_at: '', sync_errors: 0,
    book: { version: 4, updated_at: '', rules: { img: { prices: { '2K': 0.4 } } } },
    models: [{
      id: 'img', kind: 'image', unit: 'per_image', protocols: ['images/generations'],
      status: 'ready', version: 'rev',
      prices: [
        { key: '2K', source: 'group', updated_at: '', rate: 0.4 },
        { key: '4K', source: 'catalog', updated_at: '', rate: 0.8 }
      ]
    }]
  }
  vi.mocked(loadPrices).mockResolvedValue(view)
  vi.mocked(savePrices).mockResolvedValue(view)
  const wrapper = mount(MultimodalPrices, {
    props: { scope: 'group', target: { id: 9, name: 'demo' } },
    global: { plugins: [i18n], stubs: { BaseDialog: { template: '<div><slot /><slot name="footer" /></div>' } } }
  })
  await flushPromises()
  await wrapper.get('[aria-label="2K"]').setValue('')
  const rate = wrapper.get('[aria-label="4K"]')
  await rate.setValue('-1')
  expect(wrapper.get('.btn-primary').attributes('disabled')).toBeDefined()
  await rate.setValue('0')
  await wrapper.get('.btn-primary').trigger('click')
  expect(savePrices).toHaveBeenCalledWith('group', 9, {
    version: 4, updated_at: '', rules: { img: { prices: { '4K': 0 } } }
  })
})
