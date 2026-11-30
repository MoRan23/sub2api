import { flushPromises, mount } from '@vue/test-utils'
import { defineComponent } from 'vue'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import QQNotificationsView from '../QQNotificationsView.vue'
import type { QQBotConnection, QQNotificationConfig, QQNotificationDeliveryPage } from '@/types/qqNotifications'

const api = vi.hoisted(() => ({ config: vi.fn(), save: vi.fn(), connection: vi.fn(), groups: vi.fn(), testMessage: vi.fn(), deliveries: vi.fn(), retry: vi.fn() }))
const groupAPI = vi.hoisted(() => ({ getAllIncludingInactive: vi.fn() }))
vi.mock('@/api/admin/qqNotifications', () => ({ qqNotificationsAPI: api }))
vi.mock('@/api/admin/groups', async () => ({ ...await vi.importActual<typeof import('@/api/admin/groups')>('@/api/admin/groups'), ...groupAPI }))
vi.mock('vue-i18n', async () => ({ ...await vi.importActual<typeof import('vue-i18n')>('vue-i18n'), useI18n: () => ({ t: (key: string, params?: Record<string, unknown>) => key === 'qqNotifications.groupsLoaded' ? `${key}:${params?.count}` : key, te: () => true, locale: { value: 'en' } }) }))

function config(): QQNotificationConfig {
  return { version: 2, enabled: false, auto_delete: false, endpoint: 'https://bot.example/onebot/http', access_token_configured: true, routes: [] }
}
const online: QQBotConnection = { online: true, good: true, user_id: '12345678', nickname: 'Bot' }
function deferred<T>() {
  let resolve!: (value: T) => void
  let reject!: (reason: unknown) => void
  const promise = new Promise<T>((res, rej) => { resolve = res; reject = rej })
  return { promise, resolve, reject }
}
function render() {
  return mount(QQNotificationsView, { global: { stubs: {
    teleport: true,
    AppLayout: defineComponent({ template: '<main><slot /></main>' }),
    GroupSelector: defineComponent({ props: ['modelValue', 'groups'], emits: ['update:modelValue'], template: '<button type="button" data-testid="select-groups" @click="$emit(\'update:modelValue\', [10, 20])">groups</button>' }),
  } } })
}
async function enterGroupId(wrapper: ReturnType<typeof render>, id: string) {
  await wrapper.get('[data-testid="qq-route-destination"] .select-trigger').trigger('click')
  await wrapper.get('.select-search-input').setValue(id)
  await wrapper.get('[role="option"]').trigger('click')
}

beforeEach(() => {
  vi.clearAllMocks()
  api.config.mockResolvedValue(config())
  api.save.mockImplementation(async value => ({ ...value, version: value.version + 1, access_token: undefined, access_token_configured: true }))
  api.connection.mockResolvedValue(online)
  api.groups.mockResolvedValue([{ group_id: '23456789', group_name: 'QQ group' }])
  api.testMessage.mockResolvedValue({ message_id: '10' })
  api.deliveries.mockResolvedValue({ items: [] })
  api.retry.mockResolvedValue(undefined)
  groupAPI.getAllIncludingInactive.mockResolvedValue([{ id: 10, name: 'OpenAI group' }, { id: 20, name: 'Other group' }])
})

describe('QQ notification settings', () => {
  it('starts disabled and does not contact or message the bot on entry', async () => {
    const wrapper = render()
    await flushPromises()
    expect(wrapper.get<HTMLInputElement>('[data-testid="qq-enabled"]').element.checked).toBe(false)
    expect(wrapper.get<HTMLInputElement>('[data-testid="qq-auto-delete"]').element.checked).toBe(false)
    expect(wrapper.get('[data-testid="qq-token-state"]').text()).toBe('qqNotifications.tokenConfigured')
    expect(api.connection).not.toHaveBeenCalled()
    expect(api.testMessage).not.toHaveBeenCalled()
    expect(wrapper.get('[data-testid="qq-test-no-routes"]').text()).toBe('qqNotifications.testNeedsRoute')
    expect(wrapper.get<HTMLSelectElement>('[data-testid="qq-test-group"]').element.disabled).toBe(true)
    wrapper.unmount()
  })

  it('loads bot groups, selects a route and offers the saved destination for an explicit test', async () => {
    const wrapper = render()
    await flushPromises()
    await wrapper.get('[data-testid="qq-connect"]').trigger('click')
    await flushPromises()
    expect(api.groups).toHaveBeenCalledTimes(1)
    expect(wrapper.get('[data-testid="qq-groups-state"]').text()).toBe('qqNotifications.groupsLoaded:1')
    expect(wrapper.get('[data-testid="qq-test-group"]').findAll('option')).toHaveLength(1)
    await wrapper.get('[data-testid="qq-add-rule"]').trigger('click')
    await wrapper.get('[data-testid="qq-route-destination"] .select-trigger').trigger('click')
    expect(wrapper.get('[role="option"]').text()).toBe('QQ group (23456789)')
    await wrapper.get('[role="option"]').trigger('click')
    await wrapper.get('[data-testid="select-groups"]').trigger('click')
    expect(wrapper.get('[data-testid="qq-test-group"]').findAll('option')).toHaveLength(1)
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(api.save.mock.calls[0][0].routes).toMatchObject([{ qq_group_id: '23456789', group_ids: [10, 20] }])
    expect(wrapper.find('[data-testid="qq-test-no-routes"]').exists()).toBe(false)
    expect(wrapper.get<HTMLSelectElement>('[data-testid="qq-test-group"]').element.disabled).toBe(false)
    expect(wrapper.get('[data-testid="qq-test-group"] option[value="23456789"]').text()).toBe('QQ group (23456789)')
    expect(wrapper.get('[data-testid="qq-groups-state"]').text()).toBe('qqNotifications.groupsLoaded:1')
    expect(api.testMessage).not.toHaveBeenCalled()
    await wrapper.get('[data-testid="qq-test-group"]').setValue('23456789')
    await wrapper.get('[data-testid="qq-test-send"]').trigger('click')
    await flushPromises()
    expect(api.testMessage).toHaveBeenCalledOnce()
    expect(api.testMessage).toHaveBeenCalledWith('23456789', expect.any(AbortSignal))
    wrapper.unmount()
  })

  it('reports an empty bot group list and preserves a manually entered group ID', async () => {
    api.groups.mockResolvedValue([])
    const wrapper = render()
    await flushPromises()
    await wrapper.get('[data-testid="qq-add-rule"]').trigger('click')
    await enterGroupId(wrapper, '34567890')
    await wrapper.get('[data-testid="qq-connect"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-testid="qq-groups-state"]').text()).toBe('qqNotifications.noBotGroups')
    expect(wrapper.get('[data-testid="qq-route-destination"] .select-value').text()).toBe('34567890')
    await wrapper.get('[data-testid="select-groups"]').trigger('click')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(api.save.mock.calls[0][0].routes).toMatchObject([{ qq_group_id: '34567890', group_ids: [10, 20] }])
    expect(wrapper.get('[data-testid="qq-test-group"] option[value="34567890"]').text()).toBe('34567890')
    expect(api.testMessage).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('saves routing and clears a replaced token after success', async () => {
    const wrapper = render()
    await flushPromises()
    await wrapper.get('[data-testid="qq-add-rule"]').trigger('click')
    await enterGroupId(wrapper, '23456789')
    await wrapper.get('[data-testid="select-groups"]').trigger('click')
    await wrapper.get('[data-testid="qq-token-action"]').setValue('replace')
    await wrapper.get('[data-testid="qq-token"]').setValue('test-only-token')
    await wrapper.get('[data-testid="qq-enabled"]').setValue(true)
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(api.save.mock.calls[0][0]).toMatchObject({ version: 2, enabled: true, token_action: 'replace', access_token: 'test-only-token', routes: [{ enabled: true, qq_group_id: '23456789', group_ids: [10, 20] }] })
    expect(api.save.mock.calls[0][0].routes[0].id).toBeTruthy()
    expect(wrapper.find('[data-testid="qq-token"]').exists()).toBe(false)
    expect(wrapper.get<HTMLSelectElement>('[data-testid="qq-token-action"]').element.value).toBe('keep')
    expect(wrapper.html()).not.toContain('test-only-token')
    expect(api.testMessage).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('retains edits and token when save conflicts', async () => {
    api.save.mockRejectedValue({ status: 409 })
    const wrapper = render()
    await flushPromises()
    await wrapper.get('[data-testid="qq-endpoint"]').setValue('https://changed.example/api')
    await wrapper.get('[data-testid="qq-token-action"]').setValue('replace')
    await wrapper.get('[data-testid="qq-token"]').setValue('test-only-token')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(wrapper.get('[role="alert"]').text()).toBe('qqNotifications.conflict')
    expect(wrapper.get<HTMLInputElement>('[data-testid="qq-endpoint"]').element.value).toBe('https://changed.example/api')
    expect(wrapper.get<HTMLInputElement>('[data-testid="qq-token"]').element.value).toBe('test-only-token')
    wrapper.unmount()
  })

  it('checks an unsaved connection, merges clicks, and ignores a stale response after endpoint changes', async () => {
    const oldRequest = deferred<QQBotConnection>()
    api.connection.mockReturnValueOnce(oldRequest.promise)
    const wrapper = render()
    await flushPromises()
    await wrapper.get('[data-testid="qq-connect"]').trigger('click')
    await wrapper.get('[data-testid="qq-connect"]').trigger('click')
    expect(api.connection).toHaveBeenCalledTimes(1)
    const signal = api.connection.mock.calls[0][1] as AbortSignal
    await wrapper.get('[data-testid="qq-endpoint"]').setValue('https://new.example/api')
    expect(signal.aborted).toBe(true)
    await wrapper.get('[data-testid="qq-connect"]').trigger('click')
    await flushPromises()
    expect(api.connection.mock.calls[1][0].endpoint).toBe('https://new.example/api')
    expect(wrapper.get('[data-testid="qq-connection-state"]').text()).toBe('qqNotifications.online')
    oldRequest.reject(new Error('old request failed'))
    await flushPromises()
    expect(wrapper.find('[role="alert"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="qq-connection-state"]').text()).toBe('qqNotifications.online')
    expect(api.testMessage).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('keeps edited routes after connection failure and allows retry', async () => {
    api.connection.mockRejectedValueOnce(new Error('offline'))
    const wrapper = render()
    await flushPromises()
    await wrapper.get('[data-testid="qq-add-rule"]').trigger('click')
    await enterGroupId(wrapper, '23456789')
    await wrapper.get('[data-testid="qq-connect"]').trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('qqNotifications.connectionFailed')
    expect(wrapper.get('[data-testid="qq-route-destination"] .select-value').text()).toBe('23456789')
    await wrapper.get('[data-testid="qq-connect"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-testid="qq-connection-state"]').text()).toBe('qqNotifications.online')
    wrapper.unmount()
  })

  it('only offers saved destinations and sends on explicit action', async () => {
    api.config.mockResolvedValue({ ...config(), routes: [{ id: 'saved', enabled: true, qq_group_id: '23456789', group_ids: [10] }] })
    const wrapper = render()
    await flushPromises()
    await enterGroupId(wrapper, '34567890')
    const options = wrapper.get('[data-testid="qq-test-group"]').findAll('option').map(option => option.attributes('value'))
    expect(options).toContain('23456789')
    expect(options).not.toContain('34567890')
    await wrapper.get('[data-testid="qq-test-group"]').setValue('23456789')
    expect(api.testMessage).not.toHaveBeenCalled()
    await wrapper.get('[data-testid="qq-test-send"]').trigger('click')
    await flushPromises()
    expect(api.testMessage).toHaveBeenCalledWith('23456789', expect.any(AbortSignal))
    wrapper.unmount()
  })

  it('cancels configuration, group and delivery reads on unmount and ignores late results', async () => {
    const pendingConfig = deferred<QQNotificationConfig>()
    const pendingHistory = deferred<QQNotificationDeliveryPage>()
    api.config.mockReturnValue(pendingConfig.promise)
    api.deliveries.mockReturnValue(pendingHistory.promise)
    const wrapper = render()
    const configSignal = api.config.mock.calls[0][0] as AbortSignal
    const groupSignal = groupAPI.getAllIncludingInactive.mock.calls[0][0] as AbortSignal
    const historySignal = api.deliveries.mock.calls[0][1] as AbortSignal
    wrapper.unmount()
    expect(configSignal.aborted).toBe(true)
    expect(groupSignal.aborted).toBe(true)
    expect(historySignal.aborted).toBe(true)
    pendingConfig.resolve(config())
    pendingHistory.resolve({ items: [] })
    await flushPromises()
    expect(api.connection).not.toHaveBeenCalled()
  })

  it.each(['failed', 'pending'])('shows %s delivery details and retries without sending a test message', async status => {
    api.deliveries.mockResolvedValue({ items: [{
      id: 8, event: { id: 4, kind: 'account_error', account_id: 10, account_name: 'OAuth account', group_ids: [10], group_names: ['OpenAI group'], occurred_at: '2026-11-30T10:00:00Z' },
      qq_group_id: '23456789', route_ids: ['saved'], status, attempts: 3, created_at: '2026-11-30T10:00:00Z', next_attempt_at: '2026-11-30T10:01:00Z', last_error: 'delivery_retry',
    }] })
    const wrapper = render()
    await flushPromises()
    const row = wrapper.get('[data-testid="qq-delivery"]')
    expect(row.text()).toContain('OAuth account')
    expect(row.text()).toContain('OpenAI group')
    expect(row.text()).toContain('qqNotifications.errors.delivery_retry')
    await row.get('button').trigger('click')
    await flushPromises()
    expect(api.retry).toHaveBeenCalledWith(8, expect.any(AbortSignal))
    expect(api.deliveries).toHaveBeenCalledTimes(2)
    expect(api.testMessage).not.toHaveBeenCalled()
    wrapper.unmount()
  })
})
