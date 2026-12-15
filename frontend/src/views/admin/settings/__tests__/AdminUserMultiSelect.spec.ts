import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import AdminUserMultiSelect from '../AdminUserMultiSelect.vue'

const messages: Record<string, string> = {
  'admin.settings.adminUserMultiSelect.userDeleted': '(deleted)',
  'admin.settings.adminUserMultiSelect.userIdFallback': 'User #{id}',
  'admin.settings.adminUserMultiSelect.removeUser': 'Remove user',
  'admin.settings.adminUserMultiSelect.userSearchPlaceholder': 'Search users',
  'admin.settings.adminUserMultiSelect.userSearchEmpty': 'No users found',
  'common.loading': 'Loading',
}

vi.mock('vue-i18n', () => ({
  useI18n: () => ({
    t: (key: string, params?: Record<string, unknown>) => {
      const message = messages[key] ?? key
      return params
        ? Object.entries(params).reduce(
            (value, [name, replacement]) => value.replace(`{${name}}`, String(replacement)),
            message,
          )
        : message
    },
  }),
}))

const mockSearchUsers = vi.fn()
const mockGetUserById = vi.fn()

vi.mock('@/api/admin', () => ({
  adminAPI: {
    usage: {
      searchUsers: (...args: unknown[]) => mockSearchUsers(...args),
    },
    users: {
      getById: (...args: unknown[]) => mockGetUserById(...args),
    },
  },
}))

describe('AdminUserMultiSelect', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    mockSearchUsers.mockReset()
    mockGetUserById.mockReset()
  })

  afterEach(() => {
    vi.useRealTimers()
  })

  it('hydrates existing IDs to email labels without changing the saved IDs', async () => {
    mockGetUserById.mockResolvedValue({
      id: 7,
      email: 'existing@example.com',
      deleted_at: null,
    })

    const wrapper = mount(AdminUserMultiSelect, {
      props: { modelValue: [7] },
      global: { stubs: { Icon: true } },
    })
    await flushPromises()

    expect(mockGetUserById).toHaveBeenCalledWith(7, true)
    expect(wrapper.text()).toContain('existing@example.com')
    expect(wrapper.text()).toContain('#7')
    expect(wrapper.emitted('update:modelValue')).toBeUndefined()
  })

  it('searches after one character and adds the selected user ID', async () => {
    mockSearchUsers.mockResolvedValue([
      { id: 9, email: 'alice@example.com', deleted: false },
    ])

    const wrapper = mount(AdminUserMultiSelect, {
      props: { modelValue: [] },
      global: { stubs: { Icon: true } },
    })
    const input = wrapper.get('input')
    await input.trigger('focus')
    await input.setValue('a')
    await input.trigger('input')
    vi.advanceTimersByTime(300)
    await flushPromises()

    expect(mockSearchUsers).toHaveBeenCalledWith('a')
    const result = wrapper.findAll('button').find((button) =>
      button.text().includes('alice@example.com'),
    )
    expect(result).toBeDefined()
    await result!.trigger('click')

    expect(wrapper.emitted('update:modelValue')).toEqual([[[9]]])
  })

  it('loads exempt users together, excludes unavailable choices and enforces the selection limit', async () => {
    const saved = [
      { id: 7, email: 'first@example.com', deleted: false },
      { id: 8, email: '', deleted: true },
    ]
    const loadUsersByIds = vi.fn().mockResolvedValue(saved)
    mockSearchUsers.mockResolvedValue([
      saved[0],
      { id: 9, email: 'removed@example.com', deleted: true },
      { id: 10, email: 'next@example.com', deleted: false },
    ])
    const wrapper = mount(AdminUserMultiSelect, {
      props: { modelValue: [7, 7, 8], loadUsersByIds, excludeDeleted: true, limit: 3 },
      global: { stubs: { Icon: true } },
    })
    await flushPromises()
    expect(loadUsersByIds).toHaveBeenCalledWith([7, 8])
    expect(mockGetUserById).not.toHaveBeenCalled()
    expect(wrapper.text()).toContain('first@example.com')
    expect(wrapper.text()).toContain('(deleted)')
    const input = wrapper.get('input')
    await input.setValue('example')
    vi.advanceTimersByTime(300)
    await flushPromises()
    const options = wrapper.findAll('button:not([aria-label])')
    expect(options).toHaveLength(1)
    expect(options[0]!.text()).toContain('next@example.com')
    await options[0]!.trigger('click')
    expect(wrapper.emitted('update:modelValue')).toEqual([[[7, 8, 10]]])
    await wrapper.setProps({ modelValue: [7, 8, 10] })
    expect(input.element.disabled).toBe(true)
    expect(loadUsersByIds).toHaveBeenCalledTimes(1)
    await wrapper.findAll('button[aria-label="Remove user"]')[1]!.trigger('click')
    expect(wrapper.emitted('update:modelValue')?.at(-1)).toEqual([[7, 10]])
    await wrapper.setProps({ modelValue: [7, 10] })
    expect(input.element.disabled).toBe(false)
    wrapper.unmount()
  })

  it('keeps an unresolved saved ID visible and removable', async () => {
    mockGetUserById.mockRejectedValue(new Error('not found'))

    const wrapper = mount(AdminUserMultiSelect, {
      props: { modelValue: [42] },
      global: { stubs: { Icon: true } },
    })
    await flushPromises()

    expect(wrapper.text()).toContain('User #42')
    await wrapper.get('button[aria-label="Remove user"]').trigger('click')
    expect(wrapper.emitted('update:modelValue')).toEqual([[[]]])
  })
})
