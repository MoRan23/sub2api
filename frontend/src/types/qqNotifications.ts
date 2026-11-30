export interface QQNotificationRoute {
  id: string
  enabled: boolean
  qq_group_id: string
  group_ids: number[]
}

export interface QQNotificationConfig {
  version: number
  enabled: boolean
  auto_delete: boolean
  endpoint: string
  access_token_configured: boolean
  routes: QQNotificationRoute[]
}

export type QQTokenAction = 'keep' | 'replace' | 'clear'

export interface QQNotificationConfigUpdate extends Omit<QQNotificationConfig, 'access_token_configured'> {
  token_action: QQTokenAction
  access_token?: string
}

export interface QQBotConnection {
  online: boolean
  good: boolean
  user_id: string
  nickname: string
}

export interface QQBotGroup {
  group_id: string
  group_name: string
}

export interface QQNotificationDelivery {
  id: number
  event: {
    id: number
    kind: string
    account_id?: number
    account_name?: string
    group_ids: number[]
    group_names: string[]
    occurred_at: string
  }
  qq_group_id: string
  route_ids: string[]
  status: string
  attempts: number
  next_attempt_at: string
  created_at: string
  sent_at?: string
  last_error?: string
  message_id?: string
}

export interface QQNotificationDeliveryPage {
  items: QQNotificationDelivery[]
  next_cursor?: number
}
