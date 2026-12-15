import { beforeEach, describe, expect, it, vi } from 'vitest'
import { defineComponent } from 'vue'
import { mount } from '@vue/test-utils'
import EndpointPool from '../components/EndpointPool.vue'
import PolicyPanel from '../components/PolicyPanel.vue'
import EventWorkspace from '../components/EventWorkspace.vue'
import EventDetailDialog from '../components/EventDetailDialog.vue'
import FilterDeleteDialog from '../components/FilterDeleteDialog.vue'
import KeywordEditor from '../components/KeywordEditor.vue'
import KeywordKeyWhitelist from '../components/KeywordKeyWhitelist.vue'
import AdminUserMultiSelect from '@/views/admin/settings/AdminUserMultiSelect.vue'
import { getNoBanUsers } from '../api'
import type { PromptAuditDraft, PromptAuditEndpointDraft, PromptAuditEvent, PromptEventFilters } from '../types'
import { configToDraft, emptyEventFilters, resolveDeleteRangeFilters, SCANNER_CATALOG } from '../viewModel'

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return { ...actual, useI18n: () => ({ locale: { value: 'en' }, t: (key: string, params?: Record<string, unknown>) => key.replace(/\{(\w+)\}/g, (_, token) => String(params?.[token] ?? `{${token}}`)) }) }
})

const DialogStub = defineComponent({ props: ['show', 'title'], emits: ['close'], template: '<div v-if="show" data-test="dialog"><slot /><slot name="footer" /></div>' })
const PaginationStub = defineComponent({ props: ['total', 'page', 'pageSize'], emits: ['update:page', 'update:pageSize'], template: '<div data-test="pagination" />' })

const endpoint = (): PromptAuditEndpointDraft => ({
  id: 'guard-1', name: 'Guard One', protocol: 'openai_compatible', base_url: 'http://127.0.0.1:8000',
  model: 'guard-model', timeout_ms: 3000, input_limit: 4000, enabled: true,
  has_token: true, token_status: 'configured', token: '', clear_token: false,
})

describe('Prompt Audit components', () => {
  beforeEach(() => vi.restoreAllMocks())

  it('edits a saved endpoint with blank-secret keep, explicit clear, replacement, and probe actions', async () => {
    const wrapper = mount(EndpointPool, {
      props: { endpoints: [endpoint()], probeResults: {}, probingIds: [] },
      global: { stubs: { BaseDialog: DialogStub } },
    })
    expect(wrapper.text()).toContain('admin.promptAudit.pool.configured')
    const edit = wrapper.findAll('button').find((button) => button.text().includes('common.edit'))
    expect(edit).toBeTruthy()
    await edit!.trigger('click')
    const token = wrapper.get<HTMLInputElement>('[aria-label="admin.promptAudit.pool.apiKey"]')
    expect(token.element.value).toBe('')
    expect(token.attributes('placeholder')).toContain('admin.promptAudit.pool.keepSecret')

    await wrapper.get<HTMLInputElement>('[aria-label="admin.promptAudit.pool.clearSecret"]').setValue(true)
    await token.setValue('replacement-canary')
    await wrapper.get('[data-test="save-endpoint"]').trigger('click')
    const updated = wrapper.emitted('update:endpoints')?.at(-1)?.[0] as PromptAuditEndpointDraft[]
    expect(updated[0]).toMatchObject({ token: 'replacement-canary', clear_token: false })

    const probe = wrapper.findAll('button').find((button) => button.text().includes('admin.promptAudit.pool.probe'))
    await probe!.trigger('click')
    expect(wrapper.emitted('probe')?.[0]?.[0]).toMatchObject({ id: 'guard-1' })
  })

  it('surfaces an undecryptable saved credential and prompts for re-entry', async () => {
    const invalidEndpoint = { ...endpoint(), token_status: 'invalid' }
    const wrapper = mount(EndpointPool, {
      props: { endpoints: [invalidEndpoint], probeResults: {}, probingIds: [] },
      global: { stubs: { BaseDialog: DialogStub } },
    })
    expect(wrapper.text()).toContain('admin.promptAudit.pool.invalid')
    expect(wrapper.text()).not.toContain('admin.promptAudit.pool.configured')

    const edit = wrapper.findAll('button').find((button) => button.text().includes('common.edit'))
    await edit!.trigger('click')
    const token = wrapper.get<HTMLInputElement>('[aria-label="admin.promptAudit.pool.apiKey"]')
    expect(token.attributes('placeholder')).toContain('admin.promptAudit.pool.reenterSecret')
  })

  it('supports group search, stale configured groups, nine scanners, and bounded worker inputs', async () => {
    const draft: PromptAuditDraft = {
      enabled: true, blocking_enabled: false, blocking_latest_turn_only: false, keyword_blocking_enabled: false, keyword_blocking_active: false, blocked_keywords: [], store_pass_events: false, effective_mode: 'async_audit', strategy: 'priority',
      keyword_all_groups: false, keyword_group_ids: [2, 100], keyword_whitelist_keys: [], no_ban_user_ids: [],
      jailbreak_keywords: [], other_keywords: [], warning_email_enabled: true, warning_email_window_minutes: 5,
      auto_ban_enabled: true, violation_window_hours: 24, ban_threshold: 10,
      combination_policies: [], combination_templates: [],
      worker_count: 4, queue_capacity: 100, scanners: SCANNER_CATALOG.map((item) => item.id), all_groups: false, group_ids: [1, 99],
      endpoints: [endpoint()], config_version: 1, updated_at: '', updated_by: 0, change_summary: '',
    }
    const wrapper = mount(PolicyPanel, {
      props: { draft, groups: [{ id: 1, name: 'Alpha', platform: 'openai', status: 'active' }, { id: 2, name: 'Beta', platform: 'claude', status: 'inactive' }] },
    })
    const guardScope = wrapper.get('[data-test="guard-group-scope"]')
    const keywordScope = wrapper.get('[data-test="keyword-group-scope"]')
    expect(guardScope.text()).toContain('99')
    expect(keywordScope.text()).toContain('100')
    expect(wrapper.findAll('input[type="checkbox"]').filter((input) => SCANNER_CATALOG.some((scanner) => input.attributes('aria-label') === `admin.promptAudit.scanners.${scanner.id}`))).toHaveLength(9)
    await guardScope.get('[aria-label="admin.promptAudit.policy.searchGuardGroups"]').setValue('Beta')
    expect(guardScope.text()).toContain('Beta')
    expect(guardScope.text()).not.toContain('Alpha')
    await wrapper.get('[aria-label="admin.promptAudit.policy.workerCount"]').setValue('6')
    const emitted = wrapper.emitted('update:draft')?.at(-1)?.[0] as PromptAuditDraft
    expect(emitted.worker_count).toBe(6)

    const keywordEditors = wrapper.findAllComponents(KeywordEditor)
    expect(keywordEditors).toHaveLength(2)
    await keywordEditors[0].get('textarea').setValue(' Jailbreak Rule \nregex:(?i)KeepCase')
    expect(wrapper.emitted('update:draft')?.at(-1)?.[0]).toMatchObject({ jailbreak_keywords: ['Jailbreak Rule', 'regex:(?i)KeepCase'], other_keywords: [] })
    await keywordEditors[1].get('textarea').setValue(' Other Rule \nother rule')
    expect(wrapper.emitted('update:draft')?.at(-1)?.[0]).toMatchObject({ jailbreak_keywords: [], other_keywords: ['Other Rule'] })
    const enforcementInputs = wrapper.findAll<HTMLInputElement>('fieldset input[type="number"]')
    expect(enforcementInputs.map(input => input.element.value)).toEqual(['5', '24', '10'])
    expect(enforcementInputs.map(input => input.attributes('max'))).toEqual(['60', '720', '10000'])
    await enforcementInputs[0].setValue('12')
    expect(wrapper.emitted('update:draft')?.at(-1)?.[0]).toMatchObject({ warning_email_window_minutes: 12 })
    await wrapper.setProps({ draft: { ...draft, warning_email_enabled: false, auto_ban_enabled: false } })
    expect(enforcementInputs[0].attributes('disabled')).toBeDefined()
    expect(enforcementInputs[2].attributes('disabled')).toBeDefined()

    const selectedKeywordGroup = keywordScope.findAll<HTMLInputElement>('input[type="checkbox"]').find((input) => input.element.checked)
    expect(selectedKeywordGroup).toBeTruthy()
    await selectedKeywordGroup!.setValue(false)
    const keywordUpdate = wrapper.emitted('update:draft')?.at(-1)?.[0] as PromptAuditDraft
    expect(keywordUpdate.keyword_group_ids).toEqual([100])

    await keywordScope.get('[aria-label="admin.promptAudit.policy.removeMissingGroup"]').trigger('click')
    const missingRemoved = wrapper.emitted('update:draft')?.at(-1)?.[0] as PromptAuditDraft
    expect(missingRemoved.keyword_group_ids).toEqual([2])

    await wrapper.setProps({ draft: { ...draft, jailbreak_keywords: ['regex:' + 'a'.repeat(1994)] } })
    expect(wrapper.getComponent(KeywordEditor).props('error')).toBe('')
    expect(wrapper.text()).toContain('admin.promptAudit.policy.keywordRegexHint')
    await wrapper.setProps({ draft: { ...draft, jailbreak_keywords: ['regex:' + 'a'.repeat(1995)] } })
    expect(wrapper.getComponent(KeywordEditor).props('error')).toContain('prompt_audit_keyword_regex_too_long')
    await wrapper.setProps({ draft: { ...draft, jailbreak_keywords: ['a'.repeat(201)] } })
    expect(wrapper.getComponent(KeywordEditor).props('error')).toContain('prompt_audit_keyword_too_long')
    await wrapper.setProps({ draft: { ...draft, other_keywords: ['regex:' + 'a'.repeat(1995)] } })
    expect(wrapper.findAllComponents(KeywordEditor)[1].props('error')).toContain('prompt_audit_keyword_regex_too_long')

    await wrapper.setProps({ draft: { ...draft, enabled: false, combination_policies: [{ id: 'custom-rule', name: 'Custom', enabled: true, topic_rules: ['topic'], intent_rules: ['intent'] }] } })
    expect(wrapper.get('[data-test="local-rule-scope"]').text()).toContain('admin.promptAudit.keywordWhitelist.title')
    expect(wrapper.get('[data-test="keyword-group-scope"]').find('input[disabled]').exists()).toBe(false)
    await wrapper.get('[data-test="combination-topic-editor"] textarea').setValue('topic\nregex:(?i)new topic')
    expect(wrapper.emitted('update:draft')?.at(-1)?.[0]).toMatchObject({ keyword_blocking_enabled: false, enabled: false, combination_policies: [{ id: 'custom-rule', enabled: true, topic_rules: ['topic', 'regex:(?i)new topic'] }] })
  })

  it('normalizes keyword editor lines and exposes validation errors', async () => {
    const wrapper = mount(KeywordEditor, {
      props: { modelValue: ['first'], label: 'Keywords', countLabel: '1 configured', limitLabel: 'limits', error: 'keyword error' },
    })
    await wrapper.get('textarea').setValue(' Alpha \n\n Beta ')
    expect(wrapper.emitted('update:modelValue')?.at(-1)?.[0]).toEqual(['Alpha', 'Beta'])
    expect(wrapper.get('[role="alert"]').text()).toBe('keyword error')
  })

  it('keeps global, no-ban and combination allowlists independent', async () => {
    const globalPair = { user_id: 1, api_key_id: 11 }
    const firstPair = { user_id: 2, api_key_id: 22 }
    const secondPair = { user_id: 3, api_key_id: 33 }
    const draft = configToDraft({
      enabled: false, blocking_enabled: false, blocking_latest_turn_only: false, keyword_blocking_enabled: false, keyword_blocking_active: false,
      keyword_all_groups: true, keyword_group_ids: [], keyword_whitelist_keys: [globalPair], no_ban_user_ids: [1], store_pass_events: false, effective_mode: 'off', strategy: 'priority',
      worker_count: 4, queue_capacity: 100, scanners: [], all_groups: true, group_ids: [], endpoints: [], config_version: 1, updated_at: '', updated_by: 1, change_summary: '',
      combination_policies: [
        { id: 'first', name: 'First', enabled: true, topic_rules: ['topic'], intent_rules: ['intent'], keyword_whitelist_keys: [firstPair] },
        { id: 'second', name: 'Second', enabled: true, topic_rules: ['topic'], intent_rules: ['intent'], keyword_whitelist_keys: [secondPair] },
      ],
    })
    const wrapper = mount(PolicyPanel, { props: { draft, groups: [] }, global: { stubs: { KeywordKeyWhitelist: true, AdminUserMultiSelect: true } } })
    let selectors = wrapper.findAllComponents(KeywordKeyWhitelist)
    expect(selectors.map((selector) => selector.props('modelValue'))).toEqual([[globalPair], [firstPair], [secondPair]])
    expect(selectors.map((selector) => selector.props('scope'))).toEqual(['global', 'combination', 'combination'])
    const accept = async () => {
      const updated = wrapper.emitted('update:draft')!.at(-1)![0] as PromptAuditDraft
      await wrapper.setProps({ draft: updated })
      selectors = wrapper.findAllComponents(KeywordKeyWhitelist)
      return updated
    }
    const users = wrapper.getComponent(AdminUserMultiSelect)
    expect(users.props('modelValue')).toEqual([1])
    expect(users.props('excludeDeleted')).toBe(true)
    expect(users.props('loadUsersByIds')).toBe(getNoBanUsers)
    users.vm.$emit('update:modelValue', [])
    expect(await accept()).toMatchObject({ keyword_whitelist_keys: [globalPair], no_ban_user_ids: [], combination_policies: [{ keyword_whitelist_keys: [firstPair] }, { keyword_whitelist_keys: [secondPair] }] })
    selectors[1]!.vm.$emit('update:modelValue', [])
    expect(await accept()).toMatchObject({ keyword_whitelist_keys: [globalPair], no_ban_user_ids: [], combination_policies: [{ keyword_whitelist_keys: [] }, { keyword_whitelist_keys: [secondPair] }] })
    selectors[0]!.vm.$emit('update:modelValue', [])
    expect(await accept()).toMatchObject({ keyword_whitelist_keys: [], combination_policies: [{ keyword_whitelist_keys: [] }, { keyword_whitelist_keys: [secondPair] }] })
    selectors[2]!.vm.$emit('update:modelValue', [firstPair, secondPair])
    expect(await accept()).toMatchObject({ keyword_whitelist_keys: [], combination_policies: [{ keyword_whitelist_keys: [] }, { keyword_whitelist_keys: [firstPair, secondPair] }] })
    wrapper.unmount()
  })

  it('keeps identity fields separate, supports selection, and opens filter deletion from the toolbar', async () => {
    const event: PromptAuditEvent = {
      id: 1, job_id: 1, decision: 'critical', risk_level: 'critical', action: 'Block', categories: ['pii'], matched_scanners: ['pii'], scanner_scores: { pii: 1 }, scanner_evidence: { pii: 'redacted' }, scanner_backend: 'qwen3guard-openai', scanner_version: '1', guard_endpoint_id: 'guard-1', policy_id: 'priority', policy_version: 1, config_version: 1, chunk_total: 1, latency_ms: 10, issue_summaries: [], created_at: '2026-07-16T00:00:00Z',
      snapshot: { request_id: 'req-1', user_id: 1, username: 'alice', user_email: 'alice@example.test', api_key_id: 2, api_key_name: 'alice-key', group_id: 3, group_name: 'Alpha', provider: 'openai', endpoint: '/v1/chat/completions', protocol: 'openai_chat', model: 'gpt-test', prompt_hash: 'a'.repeat(64), redacted_preview: 'redacted preview', full_prompt: 'full prompt text', prompt_length: 10, message_count: 1, stage: 'http' },
    }
    const wrapper = mount(EventWorkspace, {
      props: { events: [event], total: 1, page: 1, pageSize: 20, filters: emptyEventFilters(), selectedIds: [], loading: false, error: '' },
      global: { stubs: { Pagination: PaginationStub } },
    })
    expect(wrapper.text()).toContain('alice')
    expect(wrapper.text()).toContain('alice@example.test')
    expect(wrapper.text()).toContain('alice-key')
    expect(wrapper.text()).toContain('admin.promptAudit.decisions.critical · admin.promptAudit.riskLevels.critical')
    expect(wrapper.text()).toContain('admin.promptAudit.scanners.pii')
    expect(wrapper.get('[data-test="filter-delete"]').attributes()).not.toHaveProperty('disabled')
    await wrapper.get('[data-test="filter-delete"]').trigger('click')
    expect(wrapper.emitted('preview-delete')).toHaveLength(1)
    await wrapper.get('[aria-label="admin.promptAudit.events.selectEvent"]').setValue(true)
    expect(wrapper.emitted('selection')?.at(-1)?.[0]).toEqual([1])
  })

  it('resolves delete range presets to an epoch start and a cutoff end', () => {
    const now = Date.parse('2026-07-17T12:00:00.000Z')
    const sevenDays = resolveDeleteRangeFilters(emptyEventFilters(), '7d', now)
    expect(sevenDays.start_at).toBe('1970-01-01T00:00:00.000Z')
    expect(sevenDays.end_at).toBe('2026-07-10T12:00:00.000Z')
    const all = resolveDeleteRangeFilters(emptyEventFilters(), 'all', now)
    expect(all.start_at).toBe('1970-01-01T00:00:00.000Z')
    expect(all.end_at).toBe('2026-07-17T12:00:00.000Z')
    const customSource = { ...emptyEventFilters(), start_at: '2026-07-01T00:00', end_at: '2026-07-02T00:00' }
    expect(resolveDeleteRangeFilters(customSource, 'custom', now)).toEqual(customSource)
  })

  it('drives filter deletion through presets, custom validation, preview, and confirm', async () => {
    const wrapper = mount(FilterDeleteDialog, {
      props: { show: true, initialFilters: emptyEventFilters(), preview: null, previewing: false, deleting: false },
      global: { stubs: { BaseDialog: DialogStub } },
    })
    expect(wrapper.get<HTMLInputElement>('[data-test="range-preset-7d"]').element.checked).toBe(true)
    expect(wrapper.find('[data-test="custom-range"]').exists()).toBe(false)
    expect(wrapper.get('[data-test="delete-preview-empty"]').exists()).toBeTruthy()
    // A valid preset is enough: confirm is armed immediately (one-click flow)
    // and needs no disabled-reason hint.
    expect(wrapper.get('[data-test="confirm-filter-delete"]').attributes()).not.toHaveProperty('disabled')
    expect(wrapper.find('[data-test="confirm-disabled-reason"]').exists()).toBe(false)
    await wrapper.get('[data-test="confirm-filter-delete"]').trigger('click')
    const directConfirm = wrapper.emitted('confirm')?.at(-1)?.[0] as PromptEventFilters
    expect(directConfirm.start_at).toBe('1970-01-01T00:00:00.000Z')
    expect(Date.now() - new Date(directConfirm.end_at).getTime()).toBeGreaterThanOrEqual(7 * 24 * 60 * 60 * 1000)

    await wrapper.get('[data-test="range-preset-30d"]').setValue()
    expect(wrapper.emitted('criteria-change')?.length).toBeGreaterThan(0)
    await wrapper.get('[data-test="delete-risk"]').setValue('high')
    await wrapper.get('[data-test="run-delete-preview"]').trigger('click')
    const presetPreview = wrapper.emitted('preview')?.at(-1)?.[0] as PromptEventFilters
    expect(presetPreview.risk_level).toBe('high')
    expect(presetPreview.start_at).toBe('1970-01-01T00:00:00.000Z')
    expect(Date.now() - new Date(presetPreview.end_at).getTime()).toBeGreaterThanOrEqual(30 * 24 * 60 * 60 * 1000)

    await wrapper.get('[data-test="range-preset-custom"]').setValue()
    expect(wrapper.find('[data-test="custom-range"]').exists()).toBe(true)
    expect(wrapper.get('[data-test="run-delete-preview"]').attributes()).toHaveProperty('disabled')
    expect(wrapper.get('[data-test="confirm-filter-delete"]').attributes()).toHaveProperty('disabled')
    expect(wrapper.get('[data-test="confirm-disabled-reason"]').text()).toBe('admin.promptAudit.events.filterDeleteConfirmInvalidRange')
    expect(wrapper.get('[data-test="confirm-filter-delete"]').attributes('title')).toBe('admin.promptAudit.events.filterDeleteConfirmInvalidRange')
    await wrapper.get('[data-test="custom-range"] [aria-label="admin.promptAudit.events.startAt"]').setValue('2026-07-01T00:00')
    await wrapper.get('[data-test="custom-range"] [aria-label="admin.promptAudit.events.endAt"]').setValue('2026-07-02T00:00')
    expect(wrapper.get('[data-test="run-delete-preview"]').attributes()).not.toHaveProperty('disabled')
    expect(wrapper.get('[data-test="confirm-filter-delete"]').attributes()).not.toHaveProperty('disabled')
    expect(wrapper.find('[data-test="confirm-disabled-reason"]').exists()).toBe(false)
    await wrapper.get('[data-test="run-delete-preview"]').trigger('click')
    const customPreview = wrapper.emitted('preview')?.at(-1)?.[0] as PromptEventFilters
    expect(customPreview.start_at).toBe('2026-07-01T00:00')
    expect(customPreview.end_at).toBe('2026-07-02T00:00')

    await wrapper.setProps({
      preview: { matched_count: 3, filter_summary: {}, snapshot_max_id: 9, filter_hash: 'b'.repeat(64), confirmation_token: 'tok', expires_at: '2026-07-16T00:05:00Z' },
    })
    expect(wrapper.get('[data-test="delete-preview-result"]').text()).toContain('admin.promptAudit.events.filterDeleteCount')
    expect(wrapper.find('[data-test="confirm-disabled-reason"]').exists()).toBe(false)
    expect(wrapper.get('[data-test="confirm-filter-delete"]').attributes()).not.toHaveProperty('disabled')
    await wrapper.get('[data-test="confirm-filter-delete"]').trigger('click')
    const confirmed = wrapper.emitted('confirm')?.at(-1)?.[0] as PromptEventFilters
    expect(confirmed.start_at).toBe('2026-07-01T00:00')
    expect(confirmed.end_at).toBe('2026-07-02T00:00')
  })

  it('explains that a zero-match preview leaves nothing to delete', async () => {
    const wrapper = mount(FilterDeleteDialog, {
      props: {
        show: true,
        initialFilters: emptyEventFilters(),
        preview: { matched_count: 0, filter_summary: {}, snapshot_max_id: 0, filter_hash: 'c'.repeat(64), confirmation_token: 'tok', expires_at: '2026-07-16T00:05:00Z' },
        previewing: false,
        deleting: false,
      },
      global: { stubs: { BaseDialog: DialogStub } },
    })
    expect(wrapper.get('[data-test="confirm-filter-delete"]').attributes()).toHaveProperty('disabled')
    expect(wrapper.get('[data-test="confirm-disabled-reason"]').text()).toBe('admin.promptAudit.events.filterDeleteConfirmNoMatches')
    await wrapper.setProps({ previewing: true })
    expect(wrapper.find('[data-test="confirm-disabled-reason"]').exists()).toBe(false)
    expect(wrapper.get('[data-test="confirm-filter-delete"]').attributes()).toHaveProperty('disabled')
  })

  it('inherits an explicit list-filter range as the custom preset', async () => {
    const initialFilters = { ...emptyEventFilters(), start_at: '2026-07-01T00:00', end_at: '2026-07-02T00:00', decision: 'critical' }
    const wrapper = mount(FilterDeleteDialog, {
      props: { show: true, initialFilters, preview: null, previewing: false, deleting: false },
      global: { stubs: { BaseDialog: DialogStub } },
    })
    expect(wrapper.get<HTMLInputElement>('[data-test="range-preset-custom"]').element.checked).toBe(true)
    expect(wrapper.get<HTMLInputElement>('[data-test="custom-range"] [aria-label="admin.promptAudit.events.startAt"]').element.value).toBe('2026-07-01T00:00')
    expect(wrapper.get<HTMLSelectElement>('[data-test="delete-decision"]').element.value).toBe('critical')
    expect(wrapper.get('[data-test="run-delete-preview"]').attributes()).not.toHaveProperty('disabled')
  })

  it('shows the full unredacted prompt and structured guard return on the risks tab', async () => {
    const event: PromptAuditEvent = {
      id: 1, job_id: 1, decision: 'critical', risk_level: 'critical', action: 'Block',
      categories: ['sexual_content_or_sexual_acts'], matched_scanners: ['sexual_content_or_sexual_acts'],
      scanner_scores: { sexual_content_or_sexual_acts: 1 },
      scanner_evidence: { sexual_content_or_sexual_acts: 'Sexual Content or Sexual Acts' },
      scanner_backend: 'qwen3guard-openai', scanner_version: 'qwen3guard', guard_endpoint_id: 'guard-1',
      policy_id: 'priority', policy_version: 1, config_version: 1, chunk_total: 1, latency_ms: 12,
      issue_summaries: [{
        category: 'sexual_content_or_sexual_acts', scanner_id: 'sexual_content_or_sexual_acts',
        title: '性内容或性行为', description: 'Sexual content or sexual acts', severity: 'critical',
        severity_label: '严重', action: 'Block', action_label: '阻止',
        code: 'prompt_audit_sexual_content_or_sexual_acts', score: 1,
        evidence: 'Sexual Content or Sexual Acts', evidence_hash: 'abc',
      }],
      created_at: '2026-07-16T00:00:00Z',
      snapshot: {
        request_id: 'req-1', user_id: 1, username: 'alice', user_email: 'alice@example.test',
        api_key_id: 2, api_key_name: 'alice-key', group_id: 3, group_name: 'Alpha', provider: 'openai',
        endpoint: '/v1/chat/completions', protocol: 'openai_chat', model: 'gpt-test',
        prompt_hash: 'a'.repeat(64), redacted_preview: 'redacted prompt body', full_prompt: 'complete unmasked prompt body', prompt_length: 20,
        message_count: 1, stage: 'http',
      },
    }
    const wrapper = mount(EventDetailDialog, {
      props: { show: true, event, loading: false },
      global: { stubs: { BaseDialog: DialogStub } },
    })
    const panel = wrapper.get('[data-test="event-detail-tab-panel"]')
    expect(panel.classes()).toContain('h-[min(62vh,36rem)]')
    expect(panel.classes()).toContain('overflow-y-auto')

    const riskTab = wrapper.findAll('[role="tab"]').find((tab) => tab.text().includes('admin.promptAudit.events.tabs.risks'))
    expect(riskTab).toBeTruthy()
    await riskTab!.trigger('click')
    expect(wrapper.get('[data-test="event-detail-tab-panel"]').classes()).toContain('h-[min(62vh,36rem)]')
    expect(wrapper.get('[data-test="risk-prompt-preview"]').text()).toContain('complete unmasked prompt body')
    expect(wrapper.get('[data-test="risk-prompt-preview"]').text()).not.toContain('redacted prompt body')
    expect(wrapper.get('[data-test="risk-prompt-full"]').classes()).toContain('overflow-auto')
    expect(wrapper.get('[data-test="risk-guard-return"]').text()).toContain('"decision": "admin.promptAudit.decisions.critical"')
    expect(wrapper.get('[data-test="risk-guard-return"]').text()).toContain('admin.promptAudit.scanners.sexual_content_or_sexual_acts')
    expect(wrapper.get('[data-test="risk-issue"]').text()).toContain('admin.promptAudit.scanners.sexual_content_or_sexual_acts')
  })

  it('falls back to the redacted preview for events stored before full prompts were kept', async () => {
    const event: PromptAuditEvent = {
      id: 2, job_id: 2, decision: 'flag', risk_level: 'medium', action: 'Warn',
      categories: ['pii'], matched_scanners: ['pii'], scanner_scores: {}, scanner_evidence: {},
      scanner_backend: 'qwen3guard-openai', scanner_version: '1', guard_endpoint_id: 'guard-1',
      policy_id: 'priority', policy_version: 1, config_version: 1, chunk_total: 1, latency_ms: 5,
      issue_summaries: [], created_at: '2026-07-16T00:00:00Z',
      snapshot: {
        request_id: 'req-2', user_id: 1, username: 'bob', user_email: '', api_key_id: 2,
        api_key_name: 'bob-key', group_id: 3, group_name: 'Alpha', provider: 'openai',
        endpoint: '/v1/chat/completions', protocol: 'openai_chat', model: 'gpt-test',
        prompt_hash: 'b'.repeat(64), redacted_preview: 'legacy redacted preview', full_prompt: '', prompt_length: 20,
        message_count: 1, stage: 'http',
      },
    }
    const wrapper = mount(EventDetailDialog, {
      props: { show: true, event, loading: false },
      global: { stubs: { BaseDialog: DialogStub } },
    })
    const riskTab = wrapper.findAll('[role="tab"]').find((tab) => tab.text().includes('admin.promptAudit.events.tabs.risks'))
    await riskTab!.trigger('click')
    expect(wrapper.get('[data-test="risk-prompt-full"]').text()).toContain('legacy redacted preview')
  })
})
