import { apiClient } from '../client'

export type PriceScope = 'group' | 'channel'

export interface PriceRule {
  disabled?: boolean
  prices: Record<string, number>
  minimum_seconds?: number
  long_context?: number
  reserve_units?: number
}

export interface PriceBook {
  version: number
  updated_at: string
  rules: Record<string, PriceRule>
}

export interface MediaPrice {
  key: string
  rate: number | null
  reference?: number
  source: 'catalog' | 'stale' | 'channel' | 'group' | 'missing'
  updated_at: string
}

export interface PriceView {
  book: PriceBook
  models: {
    id: string
    rule_id?: string
    kind: string
    unit: string
    protocols: string[] | null
    prices: MediaPrice[] | null
    status: 'ready' | 'disabled' | 'unsupported' | 'unpriced'
    minimum_seconds?: number
    long_context?: number
    reserve_units?: number
    version: string
  }[]
  synced_at: string
  sync_errors: number
  sync_issues?: { account_id: number; codes: string[] }[]
}

export type MultimodalOffer = PriceView['models'][number]

interface SyncResult {
  models: string[]
  synced_at: string
  sync_error: string
}

export async function syncMultimodal(id: number) {
  const response = await apiClient.post<SyncResult>(`/admin/multimodal/accounts/${id}/sync`, null, { timeout: 55000 })
  return response.data
}

export async function loadPrices(scope: PriceScope, id: number) {
  const response = await apiClient.get<PriceView>(`/admin/multimodal/prices/${scope}/${id}`)
  return response.data
}

export async function savePrices(scope: PriceScope, id: number, book: PriceBook) {
  const response = await apiClient.put<PriceView>(`/admin/multimodal/prices/${scope}/${id}`, book)
  return response.data
}
