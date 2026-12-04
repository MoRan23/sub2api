import { afterAll, afterEach, beforeAll, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/vue'
import { http, HttpResponse } from 'msw'
import { setupServer } from 'msw/node'
import AccountModelServiceTiersModal from '../AccountModelServiceTiersModal.vue'

vi.mock('vue-i18n', async () => ({
  ...await vi.importActual<typeof import('vue-i18n')>('vue-i18n'),
  useI18n: () => ({ t: (key: string) => key })
}))

const endpoint = '*/api/v1/admin/accounts/:id/model-service-tiers'
const catalog = {
  models: [
    { model: 'gpt-model-a', display_name: 'Model A', service_tiers: [{ id: 'default' }, { id: 'priority' }, { id: 'ultrafast' }, { id: 'custom-tier' }] },
    { model: 'gpt-model-b', display_name: 'gpt-model-b', service_tiers: [] }
  ]
}
const success = (data: unknown) => HttpResponse.json({ code: 0, data })
const server = setupServer(http.get(endpoint, () => success(catalog)))
const props = { show: true, accountId: 1, accountName: 'Account A' }

beforeAll(() => server.listen({ onUnhandledRequest: 'error' }))
afterAll(() => server.close())
afterEach(() => {
  cleanup()
  server.resetHandlers()
})

function deferred() {
  let release!: () => void
  const promise = new Promise<void>(resolve => { release = resolve })
  return { promise, release }
}

describe('AccountModelServiceTiersModal', () => {
  it('loads only when opened and displays declared and undeclared tiers', async () => {
    const requests: string[] = []
    server.use(http.get(endpoint, ({ params }) => {
      requests.push(String(params.id))
      return success(catalog)
    }))
    const view = render(AccountModelServiceTiersModal, { props: { ...props, show: false } })
    expect(requests).toEqual([])
    expect(screen.queryByRole('dialog')).toBeNull()
    await view.rerender({ show: true })
    await screen.findByText('gpt-model-a')
    expect(requests).toEqual(['1'])
    for (const tier of ['Standard', 'Fast', 'Ultrafast', 'custom-tier']) {
      expect(screen.getByText(tier)).toBeTruthy()
    }
    expect(screen.getByText('Model A')).toBeTruthy()
    const undeclared = screen.getByText('gpt-model-b').closest('tr')!
    expect(within(undeclared).getByText('admin.accounts.modelServiceTiers.undeclared')).toBeTruthy()
    expect(within(undeclared).queryByText('Standard')).toBeNull()

    server.use(http.get(endpoint, () => success({ models: [] })))
    await fireEvent.click(screen.getByRole('button', { name: 'common.refresh' }))
    await screen.findByText('admin.accounts.modelServiceTiers.empty')
    expect(screen.queryByText('gpt-model-a')).toBeNull()
  })

  it('shows query errors and can retry', async () => {
    server.use(http.get(endpoint, () => HttpResponse.json({ message: 'Catalog unavailable' }, { status: 502 })))
    render(AccountModelServiceTiersModal, { props })
    expect((await screen.findByRole('alert')).textContent).toContain('Catalog unavailable')
    server.use(http.get(endpoint, () => success(catalog)))
    await fireEvent.click(screen.getByRole('button', { name: 'common.refresh' }))
    await screen.findByText('gpt-model-a')
    expect(screen.queryByRole('alert')).toBeNull()
  })

  it.each(['close', 'switch'] as const)('ignores the old request after %s', async action => {
    const started = deferred()
    const released = deferred()
    const finished = deferred()
    server.use(http.get(endpoint, async ({ params }) => {
      if (params.id === '1') {
        started.release()
        await released.promise
        finished.release()
        return success(catalog)
      }
      return success({ models: [{ model: 'gpt-account-b', display_name: 'gpt-account-b', service_tiers: [{ id: 'priority' }] }] })
    }))
    const view = render(AccountModelServiceTiersModal, { props })
    await started.promise
    await view.rerender(action === 'close' ? { show: false } : { accountId: 2, accountName: 'Account B' })
    if (action === 'switch') await screen.findByText('gpt-account-b')
    released.release()
    await finished.promise
    await waitFor(() => expect(screen.queryByText('gpt-model-a')).toBeNull())
    if (action === 'close') await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    if (action === 'switch') expect(screen.getByText('gpt-account-b')).toBeTruthy()
  })
})
