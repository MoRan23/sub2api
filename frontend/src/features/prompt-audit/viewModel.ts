import type {
  PromptAuditConfig,
  PromptAuditDraft,
  PromptAuditEndpointDraft,
  PromptAuditUpdateRequest,
  PromptEventFilters,
  PromptCombinationPolicy,
} from './types'
import { normalizeKeywordRules } from './keywordRules'

export const DEFAULT_GUARD_MODEL = 'sileader/qwen3guard:0.6b'

export const SCANNER_CATALOG = [
  { id: 'violent', label: 'Violent' },
  { id: 'non_violent_illegal_acts', label: 'Non-violent Illegal Acts' },
  { id: 'sexual_content_or_sexual_acts', label: 'Sexual Content or Sexual Acts' },
  { id: 'pii', label: 'PII' },
  { id: 'suicide_and_self_harm', label: 'Suicide & Self-Harm' },
  { id: 'unethical_acts', label: 'Unethical Acts' },
  { id: 'politically_sensitive_topics', label: 'Politically Sensitive Topics' },
  { id: 'copyright_violation', label: 'Copyright Violation' },
  { id: 'jailbreak', label: 'Jailbreak' },
] as const

// Vue props/refs are proxies and cannot be passed to structuredClone in every
// browser. Prompt Audit state is JSON-only, so this produces a detached draft
// without retaining reactive proxies or browser storage references.
export function cloneData<T>(value: T): T {
  return JSON.parse(JSON.stringify(value)) as T
}

function combinationToDraft(policy: PromptCombinationPolicy): PromptCombinationPolicy {
  return {
    ...policy,
    keyword_whitelist_keys: (policy.keyword_whitelist_keys ?? []).map(({ user_id, api_key_id }) => ({ user_id, api_key_id })),
  }
}

export function configToDraft(config: PromptAuditConfig): PromptAuditDraft {
  const copied = cloneData(config)
  return {
    ...copied,
    blocked_keywords: [...(config.blocked_keywords ?? [])],
    jailbreak_keywords: [...(config.jailbreak_keywords === undefined ? config.blocked_keywords ?? [] : config.jailbreak_keywords ?? [])],
    other_keywords: [...(config.other_keywords ?? [])],
    warning_email_enabled: config.warning_email_enabled ?? true,
    warning_email_window_minutes: config.warning_email_window_minutes ?? 5,
    auto_ban_enabled: config.auto_ban_enabled ?? true,
    violation_window_hours: config.violation_window_hours ?? 24,
    ban_threshold: config.ban_threshold ?? 10,
    combination_policies: (copied.combination_policies ?? (
      copied.cbrn_blocking_enabled || copied.cbrn_topic_rules?.length || copied.cbrn_intent_rules?.length
        ? [{ id: 'cbrn', name: 'CBRN', enabled: copied.cbrn_blocking_enabled ?? false, topic_rules: copied.cbrn_topic_rules ?? [], intent_rules: copied.cbrn_intent_rules ?? [] }]
        : []
    )).map(combinationToDraft),
    combination_templates: (copied.combination_templates ?? []).map(combinationToDraft),
    keyword_all_groups: config.keyword_all_groups ?? config.all_groups ?? true,
    keyword_group_ids: [...(config.keyword_group_ids ?? config.group_ids ?? [])],
    keyword_whitelist_keys: (config.keyword_whitelist_keys ?? []).map(({ user_id, api_key_id }) => ({ user_id, api_key_id })),
    no_ban_whitelist_keys: (config.no_ban_whitelist_keys ?? []).map(({ user_id, api_key_id }) => ({ user_id, api_key_id })),
    group_ids: [...(config.group_ids ?? [])],
    scanners: [...(config.scanners ?? [])],
    endpoints: (config.endpoints ?? []).map((endpoint) => ({
      ...endpoint,
      token: '',
      clear_token: false,
    })),
  }
}

export function createDefaultEndpoint(index = 1): PromptAuditEndpointDraft {
  return {
    id: `guard-${Date.now()}-${index}`,
    name: `Guard ${index}`,
    protocol: 'openai_compatible',
    base_url: 'http://127.0.0.1:8000',
    model: DEFAULT_GUARD_MODEL,
    timeout_ms: 3000,
    input_limit: 4000,
    enabled: true,
    has_token: false,
    token_status: 'missing',
    token: '',
    clear_token: false,
  }
}

export function buildUpdateRequest(draft: PromptAuditDraft): PromptAuditUpdateRequest {
  return {
    expected_config_version: draft.config_version,
    enabled: draft.enabled,
    blocking_enabled: draft.enabled && draft.blocking_enabled,
    blocking_latest_turn_only: draft.blocking_latest_turn_only,
    keyword_blocking_enabled: draft.keyword_blocking_enabled,
    combination_policies: draft.combination_policies.map((policy) => ({
      id: policy.id.trim(), name: policy.name.trim(), enabled: policy.enabled,
      topic_rules: normalizeKeywordRules(policy.topic_rules ?? []),
      intent_rules: normalizeKeywordRules(policy.intent_rules ?? []),
      migrate_keywords: normalizeKeywordRules(policy.migrate_keywords ?? []),
      keyword_whitelist_keys: (policy.keyword_whitelist_keys ?? []).map(({ user_id, api_key_id }) => ({ user_id, api_key_id })),
    })),
    jailbreak_keywords: normalizeKeywordRules(draft.jailbreak_keywords),
    other_keywords: normalizeKeywordRules(draft.other_keywords),
    warning_email_enabled: draft.warning_email_enabled,
    warning_email_window_minutes: Number(draft.warning_email_window_minutes),
    auto_ban_enabled: draft.auto_ban_enabled,
    violation_window_hours: Number(draft.violation_window_hours),
    ban_threshold: Number(draft.ban_threshold),
    keyword_all_groups: draft.keyword_all_groups,
    keyword_group_ids: draft.keyword_all_groups ? [] : [...draft.keyword_group_ids].sort((a, b) => a - b),
    keyword_whitelist_keys: (draft.keyword_whitelist_keys ?? []).map(({ user_id, api_key_id }) => ({ user_id, api_key_id })),
    no_ban_whitelist_keys: (draft.no_ban_whitelist_keys ?? []).map(({ user_id, api_key_id }) => ({ user_id, api_key_id })),
    store_pass_events: draft.store_pass_events,
    strategy: 'priority',
    worker_count: Number(draft.worker_count),
    queue_capacity: Number(draft.queue_capacity),
    scanners: [...draft.scanners],
    all_groups: draft.all_groups,
    group_ids: draft.all_groups ? [] : [...draft.group_ids].sort((a, b) => a - b),
    endpoints: draft.endpoints.map((endpoint) => ({
      id: endpoint.id.trim(),
      name: endpoint.name.trim(),
      protocol: 'openai_compatible',
      base_url: endpoint.base_url.trim(),
      model: endpoint.model.trim() || DEFAULT_GUARD_MODEL,
      token: endpoint.token.trim() || undefined,
      clear_token: endpoint.clear_token,
      timeout_ms: Number(endpoint.timeout_ms),
      input_limit: Number(endpoint.input_limit),
      enabled: endpoint.enabled,
    })),
  }
}

export function draftFingerprint(draft: PromptAuditDraft | null): string {
  if (!draft) return ''
  return JSON.stringify(buildUpdateRequest(draft))
}

export function enforcementPolicyError(draft: PromptAuditDraft): string {
  if (!Number.isInteger(draft.warning_email_window_minutes) || draft.warning_email_window_minutes < 1 || draft.warning_email_window_minutes > 60) return 'prompt_audit_invalid_warning_email_window'
  if (!Number.isInteger(draft.violation_window_hours) || draft.violation_window_hours < 1 || draft.violation_window_hours > 720) return 'prompt_audit_invalid_violation_window'
  if (!Number.isInteger(draft.ban_threshold) || draft.ban_threshold < 1 || draft.ban_threshold > 10000) return 'prompt_audit_invalid_ban_threshold'
  return ''
}

export function emptyEventFilters(): PromptEventFilters {
  return {
    decision: '',
    risk_level: '',
    endpoint: '',
    group_id: '',
    user_id: '',
    api_key_id: '',
    request_id: '',
    prompt_hash: '',
    keyword: '',
    start_at: '',
    end_at: '',
  }
}

function toISO(value: string): string | undefined {
  if (!value.trim()) return undefined
  const date = new Date(value)
  return Number.isNaN(date.getTime()) ? undefined : date.toISOString()
}

export function eventQueryParams(filters: PromptEventFilters): Record<string, string | number> {
  const result: Record<string, string | number> = {}
  for (const key of ['decision', 'risk_level', 'endpoint', 'request_id', 'prompt_hash', 'keyword'] as const) {
    const value = filters[key].trim()
    if (value) result[key] = value
  }
  for (const key of ['group_id', 'user_id', 'api_key_id'] as const) {
    const value = Number(filters[key])
    if (Number.isInteger(value) && value > 0) result[key] = value
  }
  const start = toISO(filters.start_at)
  const end = toISO(filters.end_at)
  if (start) result.start_at = start
  if (end) result.end_at = end
  return result
}

export function eventFilterPayload(filters: PromptEventFilters): Record<string, unknown> {
  return eventQueryParams(filters)
}

export function hasExplicitDeleteRange(filters: PromptEventFilters): boolean {
  const start = toISO(filters.start_at)
  const end = toISO(filters.end_at)
  return Boolean(start && end && new Date(start).getTime() < new Date(end).getTime())
}

export type DeleteRangePreset = '1d' | '7d' | '30d' | '90d' | 'all' | 'custom'

export const DELETE_RANGE_PRESETS: ReadonlyArray<{ id: DeleteRangePreset; days: number | null }> = [
  { id: '1d', days: 1 },
  { id: '7d', days: 7 },
  { id: '30d', days: 30 },
  { id: '90d', days: 90 },
  { id: 'all', days: null },
  { id: 'custom', days: null },
]

const DAY_MS = 24 * 60 * 60 * 1000

// Presets delete events older than the chosen cutoff: the range always starts
// at the epoch and ends at (now - days) so the backend's explicit-range
// requirement is satisfied without asking the user for a begin date.
export function resolveDeleteRangeFilters(
  filters: PromptEventFilters,
  preset: DeleteRangePreset,
  now: number = Date.now(),
): PromptEventFilters {
  const resolved = cloneData(filters)
  if (preset === 'custom') return resolved
  const days = DELETE_RANGE_PRESETS.find((item) => item.id === preset)?.days ?? null
  resolved.start_at = new Date(0).toISOString()
  resolved.end_at = new Date(days === null ? now : now - days * DAY_MS).toISOString()
  return resolved
}
