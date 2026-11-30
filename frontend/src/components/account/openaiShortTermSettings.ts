export interface OpenAIShortTermSettings {
  enabled: boolean
  expectedExpiresAt: string | null
}

export function readOpenAIShortTermSettings(extra?: Record<string, unknown> | null): OpenAIShortTermSettings {
  return {
    enabled: extra?.openai_short_term_enabled === true,
    expectedExpiresAt: typeof extra?.openai_expected_expires_at === 'string' ? extra.openai_expected_expires_at : null
  }
}

export function openAIShortTermSettingsExtra(settings: OpenAIShortTermSettings): Record<string, unknown> {
  return { openai_short_term_enabled: settings.enabled, openai_expected_expires_at: settings.expectedExpiresAt }
}

export function openAIShortTermSettingsPatch(current: OpenAIShortTermSettings, initial: OpenAIShortTermSettings): Record<string, unknown> {
  return {
    ...(current.enabled !== initial.enabled ? { openai_short_term_enabled: current.enabled } : {}),
    ...(current.expectedExpiresAt !== initial.expectedExpiresAt ? { openai_expected_expires_at: current.expectedExpiresAt } : {})
  }
}
