import { describe, expect, it, vi } from 'vitest'
import { defineComponent, ref } from 'vue'
import { mount } from '@vue/test-utils'
import type { GroupTemporaryRate } from '@/types'
import GroupTemporaryRatesEditor from '../GroupTemporaryRatesEditor.vue'

vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (key: string) => key }) }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ cachedPublicSettings: { server_timezone: 'Asia/Shanghai' } }) }))

describe('GroupTemporaryRatesEditor', () => {
  it('edits site time and distinguishes free image pricing from following the regular rate', async () => {
    const periods = ref<GroupTemporaryRate[]>([])
    const wrapper = mount(defineComponent({
      components: { GroupTemporaryRatesEditor },
      setup: () => ({ periods }),
      template: '<GroupTemporaryRatesEditor v-model="periods" :rate="1.5" image-independent :video-independent="false" />'
    }))
    await wrapper.get('button').trigger('click')
    expect(periods.value[0]).toMatchObject({ enabled: true, rate_multiplier: 1.5 })
    const [start, end] = wrapper.findAll('input[type=datetime-local]')
    await start.setValue('2027-01-01T23:59')
    await end.setValue('2027-01-02T00:01')
    expect(periods.value[0].starts_at).toBe('2027-01-01T15:59:00.000Z')
    expect(periods.value[0].ends_at).toBe('2027-01-01T16:01:00.000Z')

    const rates = wrapper.findAll('input[type=number]')
    expect(rates).toHaveLength(4)
    await rates[2].setValue('0')
    await rates[3].setValue('0.2')
    expect(periods.value[0].image_rate_multiplier).toBe(0)
    expect(periods.value[0].min_image_rate_multiplier).toBe(0.2)
    await rates[2].setValue('')
    expect(periods.value[0].image_rate_multiplier).toBeUndefined()
    expect(periods.value[0].min_image_rate_multiplier).toBeUndefined()
    await wrapper.get('input[type=checkbox]').setValue(false)
    expect(wrapper.text()).toContain('groupRates.disabled')
    await wrapper.findAll('button')[1].trigger('click')
    expect(periods.value).toEqual([])
    wrapper.unmount()
  })
})
