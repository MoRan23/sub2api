import { apiClient } from '../client'
import type {
  QQBotConnection,
  QQBotGroup,
  QQNotificationConfig,
  QQNotificationConfigUpdate,
  QQNotificationDeliveryPage,
} from '@/types/qqNotifications'

const root = '/admin/qq-notifications'

export const qqNotificationsAPI = {
  async config(signal?: AbortSignal): Promise<QQNotificationConfig> {
    return (await apiClient.get<QQNotificationConfig>(`${root}/config`, { signal })).data
  },
  async save(config: QQNotificationConfigUpdate, signal?: AbortSignal): Promise<QQNotificationConfig> {
    return (await apiClient.put<QQNotificationConfig>(`${root}/config`, config, { signal })).data
  },
  async connection(config: QQNotificationConfigUpdate, signal?: AbortSignal): Promise<QQBotConnection> {
    return (await apiClient.post<QQBotConnection>(`${root}/connection-test`, config, { signal, timeout: 25000 })).data
  },
  async groups(config: QQNotificationConfigUpdate, signal?: AbortSignal): Promise<QQBotGroup[]> {
    return (await apiClient.post<QQBotGroup[]>(`${root}/groups`, config, { signal, timeout: 25000 })).data
  },
  async testMessage(qq_group_id: string, signal?: AbortSignal): Promise<{ message_id: string }> {
    return (await apiClient.post<{ message_id: string }>(`${root}/test-message`, { qq_group_id }, { signal, timeout: 25000 })).data
  },
  async deliveries(before_id?: number, signal?: AbortSignal): Promise<QQNotificationDeliveryPage> {
    return (await apiClient.get<QQNotificationDeliveryPage>(`${root}/deliveries`, { params: { before_id, limit: 30 }, signal })).data
  },
  async retry(id: number, signal?: AbortSignal): Promise<void> {
    await apiClient.post(`${root}/deliveries/${id}/retry`, {}, { signal })
  },
}
