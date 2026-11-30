<template>
  <AppLayout>
    <div class="mx-auto max-w-5xl space-y-6 p-4 sm:p-6">
      <header class="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 class="text-2xl font-semibold">{{ t('qqNotifications.title') }}</h1>
          <p class="mt-2 text-sm text-gray-500 dark:text-gray-400">{{ t('qqNotifications.description') }}</p>
        </div>
        <button type="button" class="btn btn-secondary" :disabled="loading || saving" data-testid="qq-reload" @click="load">{{ t('qqNotifications.reload') }}</button>
      </header>
      <p v-if="error" role="alert" class="rounded-lg bg-red-50 p-3 text-sm text-red-700 dark:bg-red-950 dark:text-red-300">{{ error }}</p>
      <p v-if="message" role="status" class="text-sm text-primary-600 dark:text-primary-400">{{ message }}</p>
      <p v-if="loading" class="text-sm text-gray-500">{{ t('qqNotifications.loading') }}</p>
      <form v-if="config" @submit.prevent="save">
        <fieldset :disabled="saving || loading" class="space-y-6">
          <section class="qq-panel">
            <h2 class="font-semibold">{{ t('qqNotifications.connection') }}</h2>
            <label class="block text-sm font-medium">
              {{ t('qqNotifications.endpoint') }}
              <input v-model="config.endpoint" type="url" required class="input mt-2 w-full" data-testid="qq-endpoint" placeholder="https://ds.huhstsec.top/onebot/http" />
            </label>
            <div class="grid gap-4 sm:grid-cols-2">
              <label class="block text-sm font-medium">
                {{ t('qqNotifications.token') }}
                <select v-model="tokenAction" class="input mt-2 w-full" data-testid="qq-token-action">
                  <option value="keep">{{ t('qqNotifications.tokenKeep') }}</option>
                  <option value="replace">{{ t('qqNotifications.tokenReplace') }}</option>
                  <option value="clear">{{ t('qqNotifications.tokenClear') }}</option>
                </select>
              </label>
              <label v-if="tokenAction === 'replace'" class="block text-sm font-medium">
                {{ t('qqNotifications.tokenReplace') }}
                <input v-model="token" type="password" required autocomplete="new-password" class="input mt-2 w-full" data-testid="qq-token" />
              </label>
            </div>
            <p class="text-xs text-gray-500 dark:text-gray-400" data-testid="qq-token-state">{{ t(config.access_token_configured ? 'qqNotifications.tokenConfigured' : 'qqNotifications.tokenMissing') }}</p>
            <button type="button" class="btn btn-secondary" :disabled="connecting || !config.endpoint.trim() || tokenAction === 'clear'" data-testid="qq-connect" @click="connect">{{ t(connecting ? 'qqNotifications.connecting' : 'qqNotifications.connect') }}</button>
            <p v-if="connection" role="status" class="text-sm" :class="connection.online && connection.good ? 'text-green-600 dark:text-green-400' : 'text-amber-600 dark:text-amber-400'" data-testid="qq-connection-state">
              {{ connection.online && connection.good ? t('qqNotifications.online', { name: connection.nickname, id: connection.user_id }) : t('qqNotifications.offline') }}
            </p>
            <p v-if="connection" role="status" class="text-sm text-gray-500 dark:text-gray-400" data-testid="qq-groups-state">
              {{ botGroups.length ? t('qqNotifications.groupsLoaded', { count: botGroups.length }) : t('qqNotifications.noBotGroups') }}
            </p>
            <p v-if="connectionError" role="alert" class="text-sm text-red-600 dark:text-red-400">{{ connectionError }}</p>
          </section>
          <section class="qq-panel">
            <label class="flex items-center gap-2 font-medium"><input v-model="config.enabled" type="checkbox" data-testid="qq-enabled" />{{ t('qqNotifications.enabled') }}</label>
            <label class="flex items-center gap-2 text-sm"><input v-model="config.auto_delete" type="checkbox" data-testid="qq-auto-delete" />{{ t('qqNotifications.autoDelete') }}</label>
            <p class="text-xs text-gray-500 dark:text-gray-400">{{ t('qqNotifications.autoDeleteHelp') }}</p>
          </section>
          <section class="qq-panel">
            <div class="flex items-center justify-between gap-3">
              <h2 class="font-semibold">{{ t('qqNotifications.rules') }}</h2>
              <button type="button" class="btn btn-secondary btn-sm" data-testid="qq-add-rule" @click="addRule">{{ t('qqNotifications.addRule') }}</button>
            </div>
            <p class="text-sm text-gray-500 dark:text-gray-400">{{ t('qqNotifications.rulesHelp') }}</p>
            <p v-if="!config.routes.length" class="text-sm text-gray-500">{{ t('qqNotifications.noRules') }}</p>
            <div v-for="route in config.routes" :key="route.id" class="space-y-4 rounded-lg border border-gray-200 p-4 dark:border-dark-600" data-testid="qq-route">
              <div class="flex items-center justify-between gap-3">
                <label class="flex items-center gap-2 text-sm"><input v-model="route.enabled" type="checkbox" />{{ t('qqNotifications.ruleEnabled') }}</label>
                <button type="button" class="text-sm text-red-600 dark:text-red-400" @click="removeRule(route.id)">{{ t('qqNotifications.removeRule') }}</button>
              </div>
              <div>
                <label :for="`qq-route-destination-${route.id}`" class="block text-sm font-medium">{{ t('qqNotifications.qqGroup') }}</label>
                <Select
                  :id="`qq-route-destination-${route.id}`"
                  v-model="route.qq_group_id"
                  :options="botGroupOptions"
                  :aria-label="t('qqNotifications.qqGroup')"
                  :disabled="saving || loading"
                  :placeholder="t('qqNotifications.groupPlaceholder')"
                  :search-placeholder="t('qqNotifications.groupSearch')"
                  :creatable-prefix="t('qqNotifications.useGroupId')"
                  searchable
                  creatable
                  class="mt-2 w-full"
                  data-testid="qq-route-destination"
                />
              </div>
              <div><h3 class="mb-2 text-sm font-medium">{{ t('qqNotifications.monitoredGroups') }}</h3><GroupSelector v-model="route.group_ids" :groups="groups" /></div>
            </div>
          </section>
          <button type="submit" class="btn btn-primary" data-testid="qq-save">{{ t(saving ? 'qqNotifications.saving' : 'qqNotifications.save') }}</button>
        </fieldset>
      </form>
      <section v-if="config" class="qq-panel">
        <h2 class="font-semibold">{{ t('qqNotifications.testMessage') }}</h2>
        <p class="text-sm text-gray-500 dark:text-gray-400">{{ t('qqNotifications.testHelp') }}</p>
        <p v-if="!savedGroupIds.length" class="text-sm text-amber-600 dark:text-amber-400" data-testid="qq-test-no-routes">{{ t('qqNotifications.testNeedsRoute') }}</p>
        <div class="flex flex-wrap items-end gap-3">
          <label class="min-w-48 flex-1 text-sm font-medium">{{ t('qqNotifications.testGroup') }}
            <select v-model="testGroup" class="input mt-2 w-full" :disabled="sending || !savedGroupIds.length" data-testid="qq-test-group">
              <option value="">{{ t('qqNotifications.chooseGroup') }}</option>
              <option v-for="id in savedGroupIds" :key="id" :value="id">{{ groupLabel(id) }}</option>
            </select>
          </label>
          <button type="button" class="btn btn-secondary" :disabled="!testGroup || sending || saving || loading" data-testid="qq-test-send" @click="sendTest">{{ t(sending ? 'qqNotifications.sending' : 'qqNotifications.testMessage') }}</button>
        </div>
      </section>
      <section class="qq-panel">
        <div class="flex items-center justify-between gap-3">
          <h2 class="font-semibold">{{ t('qqNotifications.deliveries') }}</h2>
          <button type="button" class="btn btn-secondary btn-sm" :disabled="deliveriesLoading" data-testid="qq-history-refresh" @click="loadDeliveries()">{{ t('qqNotifications.refresh') }}</button>
        </div>
        <p v-if="deliveriesError" role="alert" class="text-sm text-red-600 dark:text-red-400">{{ deliveriesError }}</p>
        <p v-if="!deliveries.length && !deliveriesLoading" class="text-sm text-gray-500">{{ t('qqNotifications.noDeliveries') }}</p>
        <div v-if="deliveries.length" class="overflow-x-auto">
          <table class="w-full text-left text-sm">
            <thead><tr class="border-b border-gray-200 text-gray-500 dark:border-dark-600"><th class="py-3 pr-4">{{ t('qqNotifications.event') }}</th><th class="py-3 pr-4">{{ t('qqNotifications.qqGroup') }}</th><th class="py-3 pr-4">{{ t('qqNotifications.status') }}</th><th class="py-3 pr-4">{{ t('qqNotifications.time') }}</th><th class="py-3"><span class="sr-only">{{ t('qqNotifications.retry') }}</span></th></tr></thead>
            <tbody>
              <tr v-for="delivery in deliveries" :key="delivery.id" class="border-b border-gray-100 dark:border-dark-700" data-testid="qq-delivery">
                <td class="py-3 pr-4"><span>{{ translatedValue('kinds', delivery.event.kind) }}</span><p class="mt-1 text-xs text-gray-500">{{ delivery.event.account_name }} {{ delivery.event.group_names.join(' / ') }} · #{{ delivery.event.id }}</p></td>
                <td class="py-3 pr-4">{{ groupLabel(delivery.qq_group_id) }}</td>
                <td class="py-3 pr-4"><span :class="statusClass(delivery.status)">{{ translatedValue('statusLabels', delivery.status) }}</span><p class="mt-1 text-xs text-gray-500">{{ t('qqNotifications.attempts') }}: {{ delivery.attempts }}</p><p v-if="delivery.last_error" class="mt-1 text-xs text-red-600 dark:text-red-400">{{ translatedValue('errors', delivery.last_error) }}</p></td>
                <td class="whitespace-nowrap py-3 pr-4 text-xs">{{ formatTime(delivery.event.occurred_at) }}</td>
                <td class="py-3"><button v-if="delivery.status === 'failed' || (delivery.status === 'pending' && delivery.last_error)" type="button" class="btn btn-secondary btn-sm" :disabled="retrying.has(delivery.id)" @click="retryDelivery(delivery.id)">{{ t('qqNotifications.retry') }}</button></td>
              </tr>
            </tbody>
          </table>
        </div>
        <button v-if="nextCursor" type="button" class="btn btn-secondary btn-sm" :disabled="deliveriesLoading" @click="loadDeliveries(nextCursor)">{{ t('qqNotifications.more') }}</button>
      </section>
    </div>
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import AppLayout from '@/components/layout/AppLayout.vue'
import GroupSelector from '@/components/common/GroupSelector.vue'
import Select from '@/components/common/Select.vue'
import { getAllIncludingInactive } from '@/api/admin/groups'
import { qqNotificationsAPI as api } from '@/api/admin/qqNotifications'
import type { AdminGroup } from '@/types'
import type { QQBotConnection, QQBotGroup, QQNotificationConfig, QQNotificationConfigUpdate, QQNotificationDelivery, QQTokenAction } from '@/types/qqNotifications'

const { t, te, locale } = useI18n()
const config = ref<QQNotificationConfig>()
const groups = ref<AdminGroup[]>([])
const botGroups = ref<QQBotGroup[]>([])
const botGroupOptions = computed(() => botGroups.value.map(group => ({ value: group.group_id, label: `${group.group_name} (${group.group_id})` })))
const tokenAction = ref<QQTokenAction>('keep')
const token = ref('')
const savedGroupIds = ref<string[]>([])
const testGroup = ref('')
const error = ref('')
const message = ref('')
const loading = ref(false)
const saving = ref(false)
const connecting = ref(false)
const sending = ref(false)
const connection = ref<QQBotConnection>()
const connectionError = ref('')
const deliveries = ref<QQNotificationDelivery[]>([])
const deliveriesLoading = ref(false)
const deliveriesError = ref('')
const nextCursor = ref<number>()
const retrying = ref(new Set<number>())
const lifecycle = new AbortController()
let disposed = false
let loadGeneration = 0
let loadController: AbortController | undefined
let connectionGeneration = 0
let connectionController: AbortController | undefined
let deliveriesGeneration = 0
let deliveriesController: AbortController | undefined

function cancelConnection() {
  connectionGeneration++
  connectionController?.abort()
  connecting.value = false
  connection.value = undefined
  connectionError.value = ''
}
watch([() => config.value?.endpoint, tokenAction, token], () => { cancelConnection(); botGroups.value = [] }, { flush: 'sync' })
watch(tokenAction, () => { token.value = '' })

function snapshot(): QQNotificationConfigUpdate {
  const current = config.value!
  return {
    version: current.version, enabled: current.enabled, auto_delete: current.auto_delete,
    endpoint: current.endpoint.trim(),
    routes: current.routes.map(route => ({ ...route, group_ids: [...route.group_ids] })),
    token_action: tokenAction.value,
    ...(tokenAction.value === 'replace' ? { access_token: token.value } : {}),
  }
}
function applySaved(value: QQNotificationConfig) {
  config.value = value
  savedGroupIds.value = [...new Set(value.routes.filter(route => route.enabled).map(route => route.qq_group_id))]
  if (!savedGroupIds.value.includes(testGroup.value)) testGroup.value = ''
  token.value = ''
  tokenAction.value = 'keep'
}
async function load() {
  const generation = ++loadGeneration
  loadController?.abort()
  const controller = new AbortController()
  loadController = controller
  cancelConnection()
  loading.value = true
  error.value = ''
  message.value = ''
  try {
    const [value, groupList] = await Promise.all([api.config(controller.signal), getAllIncludingInactive(controller.signal)])
    if (disposed || generation !== loadGeneration) return
    applySaved(value)
    groups.value = groupList
  } catch {
    if (!disposed && generation === loadGeneration) error.value = t('qqNotifications.loadFailed')
  } finally {
    if (!disposed && generation === loadGeneration) loading.value = false
  }
}
async function save() {
  if (!config.value || saving.value) return
  saving.value = true
  error.value = ''
  message.value = ''
  try {
    const value = await api.save(snapshot(), lifecycle.signal)
    if (disposed) return
    applySaved(value)
    message.value = t('qqNotifications.saved')
  } catch (cause) {
    if (disposed) return
    const conflict = typeof cause === 'object' && cause !== null && 'status' in cause && cause.status === 409
    error.value = t(conflict ? 'qqNotifications.conflict' : 'qqNotifications.saveFailed')
    if (typeof cause === 'object' && cause !== null && 'status' in cause && cause.status === 400 && 'message' in cause && typeof cause.message === 'string') error.value = cause.message
  } finally {
    if (!disposed) saving.value = false
  }
}
async function connect() {
  if (!config.value || connecting.value) return
  const generation = ++connectionGeneration
  connectionController?.abort()
  const controller = new AbortController()
  connectionController = controller
  connecting.value = true
  connectionError.value = ''
  connection.value = undefined
  const input = snapshot()
  try {
    const [status, groupList] = await Promise.all([api.connection(input, controller.signal), api.groups(input, controller.signal)])
    if (disposed || generation !== connectionGeneration) return
    connection.value = status
    botGroups.value = groupList
  } catch {
    if (!disposed && generation === connectionGeneration) connectionError.value = t('qqNotifications.connectionFailed')
  } finally {
    if (!disposed && generation === connectionGeneration) connecting.value = false
  }
}
function addRule() {
  config.value?.routes.push({ id: crypto.randomUUID(), enabled: true, qq_group_id: '', group_ids: [] })
}
function removeRule(id: string) {
  if (config.value) config.value.routes = config.value.routes.filter(route => route.id !== id)
}
function groupLabel(id: string) {
  const group = botGroups.value.find(item => item.group_id === id)
  return group ? `${group.group_name} (${id})` : id
}
async function sendTest() {
  if (!testGroup.value || sending.value) return
  sending.value = true
  error.value = ''
  message.value = ''
  try {
    await api.testMessage(testGroup.value, lifecycle.signal)
    if (!disposed) message.value = t('qqNotifications.testSent')
  } catch {
    if (!disposed) error.value = t('qqNotifications.testFailed')
  } finally {
    if (!disposed) sending.value = false
  }
}
async function loadDeliveries(beforeId?: number) {
  const generation = ++deliveriesGeneration
  deliveriesController?.abort()
  const controller = new AbortController()
  deliveriesController = controller
  deliveriesLoading.value = true
  deliveriesError.value = ''
  try {
    const page = await api.deliveries(beforeId, controller.signal)
    if (disposed || generation !== deliveriesGeneration) return
    deliveries.value = beforeId ? [...deliveries.value, ...page.items] : page.items
    nextCursor.value = page.next_cursor
  } catch {
    if (!disposed && generation === deliveriesGeneration) deliveriesError.value = t('qqNotifications.deliveriesFailed')
  } finally {
    if (!disposed && generation === deliveriesGeneration) deliveriesLoading.value = false
  }
}
async function retryDelivery(id: number) {
  if (retrying.value.has(id)) return
  retrying.value.add(id)
  deliveriesError.value = ''
  try {
    await api.retry(id, lifecycle.signal)
    if (disposed) return
    message.value = t('qqNotifications.queued')
    await loadDeliveries()
  } catch {
    if (!disposed) deliveriesError.value = t('qqNotifications.retryFailed')
  } finally {
    if (!disposed) retrying.value.delete(id)
  }
}
function translatedValue(section: string, value: string) {
  const key = `qqNotifications.${section}.${value}`
  return te(key) ? t(key) : value
}
function statusClass(status: string) {
  if (status === 'sent') return 'text-green-600 dark:text-green-400'
  if (status === 'failed') return 'text-red-600 dark:text-red-400'
  return 'text-gray-500 dark:text-gray-400'
}
function formatTime(value: string) {
  return new Date(value).toLocaleString(locale.value === 'zh' ? 'zh-CN' : 'en-US')
}
onMounted(() => { void load(); void loadDeliveries() })
onBeforeUnmount(() => {
  disposed = true
  lifecycle.abort()
  loadController?.abort()
  connectionController?.abort()
  deliveriesController?.abort()
  token.value = ''
})
</script>

<style scoped>
.qq-panel {
  @apply space-y-4 rounded-xl border border-gray-200 bg-white p-4 dark:border-dark-600 dark:bg-dark-800 sm:p-5;
}
</style>
