export interface MultimodalPlan {
  expires_at?: string
  models: Record<string, { resolution?: string; seconds?: number }>
  concurrency: number
  image_concurrency: number
  video_concurrency: number
  allow_paid: boolean
}

export interface MultimodalModel {
  id: string
  kind: string
  unit: string
  supported_endpoints: string[]
  prices: Record<string, number>
  available_limits?: MultimodalPlan['models'][string][]
  minimum_seconds?: number
  long_context?: number
  input_modalities?: string[]
  context_window?: number
  parameters?: Record<string, {
    properties?: Record<string, { enum?: (string | number)[]; minimum?: number; maximum?: number; default?: string | number }>
  }>
}

export interface MediaUsageDetail {
  task_id: string
  status: string
  kind: string
  tier: string
  unit: string
  quantity: number
  resolution?: string
  seconds?: number
  count?: number
  version: string
}
