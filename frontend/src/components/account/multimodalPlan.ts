import type { MultimodalPlan } from '@/types/multimodal'

export function accountPlan(extra?: Record<string, unknown>): MultimodalPlan {
  const plan = extra?.multimodal_plan as MultimodalPlan | undefined
  return {
    concurrency: plan?.concurrency ?? 0,
    image_concurrency: plan?.image_concurrency || 3,
    video_concurrency: plan?.video_concurrency || 1,
    allow_paid: plan?.allow_paid ?? false,
    expires_at: plan?.expires_at,
    models: Object.fromEntries(Object.entries(plan?.models ?? {}).map(([id, value]) => [id, { ...value }]))
  }
}
