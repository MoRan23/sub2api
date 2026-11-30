import { describe, expect, it } from 'vitest'
import { openAIShortTermSettingsExtra, openAIShortTermSettingsPatch, readOpenAIShortTermSettings } from '../openaiShortTermSettings'

describe('OpenAI short-term account settings', () => {
  it('defaults to long-term with no expiry', () => {
    expect(readOpenAIShortTermSettings()).toEqual({ enabled: false, expectedExpiresAt: null })
  })

  it('keeps the configured time when disabled and omits unchanged fields', () => {
    const initial = readOpenAIShortTermSettings({ openai_short_term_enabled: true, openai_expected_expires_at: '2026-11-30T10:00:00Z' })
    expect(openAIShortTermSettingsPatch(initial, initial)).toEqual({})
    expect(openAIShortTermSettingsPatch({ ...initial, enabled: false }, initial)).toEqual({ openai_short_term_enabled: false })
    expect(openAIShortTermSettingsExtra({ ...initial, enabled: false })).toEqual({ openai_short_term_enabled: false, openai_expected_expires_at: initial.expectedExpiresAt })
    expect(openAIShortTermSettingsPatch({ ...initial, expectedExpiresAt: null }, initial)).toEqual({ openai_expected_expires_at: null })
  })
})
