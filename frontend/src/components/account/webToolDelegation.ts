import type { AdminGroup } from '@/types'

export interface WebToolSettings {
  enabled: boolean
  target_group_id: number
  provider: 'auto' | 'deepseek' | 'openai'
  openai_model: string
  allow_model_fallback: boolean
  max_rounds: number
}

export function readWebToolSettings(extra?: Record<string, unknown>): WebToolSettings {
  const raw = extra?.web_tool_delegation
  const value: Partial<WebToolSettings> = raw && typeof raw === 'object' ? raw : {}
  return {
    enabled: value.enabled === true,
    target_group_id: value.target_group_id ?? 0,
    provider: value.provider ?? 'auto',
    openai_model: value.openai_model ?? '',
    allow_model_fallback: value.allow_model_fallback !== false,
    max_rounds: value.max_rounds ?? 5
  }
}

export function webToolSettingsError(settings: WebToolSettings, groups: AdminGroup[]): string {
  if (!settings.enabled) return ''
  const target = groups.find(group => group.id === settings.target_group_id)
  if (settings.target_group_id && (!target || target.status !== 'active' ||
    !['deepseek', 'openai', 'composite'].includes(target.platform))) {
    return 'admin.accounts.webTools.unavailable'
  }
  if (target && target.platform !== 'composite' && settings.provider !== 'auto' && target.platform !== settings.provider) {
    return 'admin.accounts.webTools.incompatible'
  }
  if ((settings.provider === 'openai' || target?.platform === 'openai') && !settings.openai_model.trim()) {
    return 'admin.accounts.webTools.modelRequired'
  }
  if (!Number.isInteger(settings.max_rounds) || settings.max_rounds < 1 || settings.max_rounds > 10) {
    return 'admin.accounts.webTools.invalidRounds'
  }
  return ''
}

export function webToolSettingsPayload(settings: WebToolSettings) {
  if (!settings.enabled) return { enabled: false }
  return {
    ...settings,
    openai_model: settings.openai_model.trim()
  }
}
