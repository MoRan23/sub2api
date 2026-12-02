import { mount } from '@vue/test-utils'
import { describe, expect, it } from 'vitest'
import { createI18n } from 'vue-i18n'
import OpenAIShortTermSettings from '../OpenAIShortTermSettings.vue'
import { openAIShortTermSettingsExtra, openAIShortTermSettingsPatch, readOpenAIShortTermSettings } from '../openaiShortTermSettings'

const i18n = createI18n({ legacy: false, locale: 'en', missingWarn: false, fallbackWarn: false, messages: { en: {} } })

describe('OpenAI short-term account settings', () => {
  it('defaults to long-term with no expiry', () => {
    expect(readOpenAIShortTermSettings()).toEqual({ enabled: false, expectedExpiresAt: null })
  })

  it('shows local expiry to the minute without rewriting the stored timestamp', async () => {
    const expectedExpiresAt = new Date(2026, 11, 3, 9, 0, 12, 481).toISOString()
    const wrapper = mount(OpenAIShortTermSettings, {
      props: { modelValue: { enabled: true, expectedExpiresAt } },
      global: { plugins: [i18n] }
    })
    const input = wrapper.get<HTMLInputElement>('[data-testid="short-term-expiry"]')

    expect(input.element.value).toBe('2026-12-03T09:00')
    expect(input.attributes('step')).toBe('60')
    expect(wrapper.emitted('update:modelValue')).toBeUndefined()

    await wrapper.get('[data-testid="short-term-enabled"]').setValue(false)
    expect(wrapper.emitted('update:modelValue')).toEqual([
      [{ enabled: false, expectedExpiresAt }]
    ])
    wrapper.unmount()
  })

  it('saves edited local time at minute precision and allows clearing expiry', async () => {
    const wrapper = mount(OpenAIShortTermSettings, {
      props: { modelValue: { enabled: true, expectedExpiresAt: null } },
      global: { plugins: [i18n] }
    })
    const input = wrapper.get<HTMLInputElement>('[data-testid="short-term-expiry"]')

    await input.setValue('2026-12-03T09:05')
    expect(wrapper.emitted('update:modelValue')?.[0]).toEqual([
      { enabled: true, expectedExpiresAt: new Date(2026, 11, 3, 9, 5).toISOString() }
    ])

    await input.setValue('')
    expect(wrapper.emitted('update:modelValue')?.[1]).toEqual([
      { enabled: true, expectedExpiresAt: null }
    ])
    wrapper.unmount()
  })

  it('keeps the configured time when disabled and omits unchanged fields', () => {
    const initial = readOpenAIShortTermSettings({ openai_short_term_enabled: true, openai_expected_expires_at: '2026-11-30T10:00:00Z' })
    expect(openAIShortTermSettingsPatch(initial, initial)).toEqual({})
    expect(openAIShortTermSettingsPatch({ ...initial, enabled: false }, initial)).toEqual({ openai_short_term_enabled: false })
    expect(openAIShortTermSettingsExtra({ ...initial, enabled: false })).toEqual({ openai_short_term_enabled: false, openai_expected_expires_at: initial.expectedExpiresAt })
    expect(openAIShortTermSettingsPatch({ ...initial, expectedExpiresAt: null }, initial)).toEqual({ openai_expected_expires_at: null })
  })
})
