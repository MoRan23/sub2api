import { mount, flushPromises } from '@vue/test-utils'
import { reactive } from 'vue'
import { createI18n } from 'vue-i18n'
import { expect, it, vi } from 'vitest'
import MultimodalPrices from '../MultimodalPrices.vue'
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
  locale: 'zh',
  messages: { zh: { multimodal: multimodalZh, common: { save: '保存', cancel: '取消', loading: '加载中' } } }
})

it('keeps existing limits when adding the synchronized models and does not enable paid usage', async () => {
  const source = { multimodal_plan: { models: { video: { resolution: '720p', seconds: 20 } } } }
  const plan = reactive(accountPlan(source))
  vi.mocked(syncMultimodal).mockResolvedValue({ models: ['video', 'image'], synced_at: '', sync_error: '' })
  const wrapper = mount(MultimodalPlanEditor, {
    props: { accountId: 7, modelValue: plan }, global: { plugins: [i18n] }
  })
  await wrapper.get('.btn-sm').trigger('click')
  await flushPromises()
  expect(syncMultimodal).toHaveBeenCalledWith(7)
  await wrapper.findAll('button').find(b => b.text() === '添加全部')!.trigger('click')
  expect(plan.models).toEqual({ video: { resolution: '720p', seconds: 20 }, image: {} })
  expect(plan.allow_paid).toBe(false)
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
