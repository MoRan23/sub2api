import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import AccountTestModal from '../AccountTestModal.vue'

const { getAvailableModels, copyToClipboard } = vi.hoisted(() => ({
  getAvailableModels: vi.fn(),
  copyToClipboard: vi.fn()
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    accounts: {
      getAvailableModels
    }
  }
}))

vi.mock('@/composables/useClipboard', () => ({
  useClipboard: () => ({
    copyToClipboard
  })
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  const { multimodalZh } = await import('@/i18n/locales/multimodal')
  const messages: Record<string, string> = {
    'multimodal.catalogCounts': multimodalZh.catalogCounts,
    'multimodal.syncComplete': multimodalZh.syncComplete,
    'admin.accounts.imagePromptDefault': 'Generate a cute orange cat astronaut sticker on a clean pastel background.',
    'admin.accounts.testResponseInfo.model': '上游返回模型：{model}',
    'admin.accounts.testResponseInfo.notReturned': '未返回',
  }
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string, params?: Record<string, string | number>) => {
        if (key === 'admin.accounts.imageReceived' && params?.count) {
          return `received-${params.count}`
        }
        if (key === 'admin.accounts.imagePreviewAlt' && params?.index) {
          return `test-image-${params.index}`
        }
        return (messages[key] || key).replace(/\{(\w+)\}/g, (_, name: string) => String(params?.[name] ?? `{${name}}`))
      }
    })
  }
})

function createStreamResponse(lines: string[]) {
  const encoder = new TextEncoder()
  const chunks = lines.map((line) => encoder.encode(line))
  let index = 0

  return {
    ok: true,
    body: {
      getReader: () => ({
        read: vi.fn().mockImplementation(async () => {
          if (index < chunks.length) {
            return { done: false, value: chunks[index++] }
          }
          return { done: true, value: undefined }
        })
      })
    }
  } as Response
}

function mountModal(account: Record<string, unknown> = {
  id: 42,
  name: 'Gemini Image Test',
  platform: 'gemini',
  type: 'apikey',
  status: 'active'
}, show = false, realSelect = false) {
  return mount(AccountTestModal, {
    props: {
      show,
      account: account.platform === 'openai' && !('openai_oauth_os_profiles' in account)
        ? { ...account, openai_oauth_os_profiles: { default_os: 'windows', profiles: { windows: { authorization: { status: 'authorized' } }, macos: { authorization: { status: 'unauthorized' } }, linux: { authorization: { status: 'authorized' } } } } }
        : account
    } as any,
    global: {
      stubs: {
        BaseDialog: { template: '<div><slot /><slot name="footer" /></div>' },
        Select: realSelect ? false : {
          props: ['modelValue', 'options', 'valueKey', 'labelKey'],
          emits: ['update:modelValue'],
          template: `<select class="select-stub" :value="modelValue" @change="$emit('update:modelValue', $event.target.value)">
            <option v-for="option in options" :key="option[valueKey || 'value']" :value="option[valueKey || 'value']">
              {{ option[labelKey || 'label'] }}
            </option>
          </select>`
        },
        TextArea: {
          props: ['modelValue'],
          emits: ['update:modelValue'],
          template: '<textarea class="textarea-stub" :value="modelValue" @input="$emit(\'update:modelValue\', $event.target.value)" />'
        },
        Icon: true
      }
    }
  })
}

describe('AccountTestModal', () => {
  beforeEach(() => {
    getAvailableModels.mockClear()
    getAvailableModels.mockResolvedValue([
      { id: 'gemini-2.0-flash', display_name: 'Gemini 2.0 Flash' },
      { id: 'gemini-2.5-flash-image', display_name: 'Gemini 2.5 Flash Image' },
      { id: 'gemini-3.1-flash-image', display_name: 'Gemini 3.1 Flash Image' }
    ])
    copyToClipboard.mockReset()
    Object.defineProperty(globalThis, 'localStorage', {
      value: {
        getItem: vi.fn((key: string) => (key === 'auth_token' ? 'test-token' : null)),
        setItem: vi.fn(),
        removeItem: vi.fn(),
        clear: vi.fn()
      },
      configurable: true
    })
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"test_start","model":"gemini-2.5-flash-image"}\n',
        'data: {"type":"image","image_url":"data:image/png;base64,QUJD","mime_type":"image/png"}\n',
        'data: {"type":"test_complete","success":true}\n'
      ])
    ) as any
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('initializes an initially open dialog and discards a model response after closing', async () => {
    let resolve: (value: unknown) => void = () => {}
    getAvailableModels.mockImplementationOnce(() => new Promise(done => { resolve = done }))
    const wrapper = mountModal(undefined, true)
    await flushPromises()
    expect(getAvailableModels).toHaveBeenCalledTimes(1)
    const signal = getAvailableModels.mock.calls[0][2].signal as AbortSignal
    await wrapper.setProps({ show: false })
    expect(signal.aborted).toBe(true)
    await wrapper.setProps({ show: true })
    await flushPromises()
    resolve([{ id: 'stale-model', display_name: 'Stale' }])
    await flushPromises()
    expect((wrapper.vm as any).availableModels.some((model: { id: string }) => model.id === 'stale-model')).toBe(false)
    wrapper.unmount()
  })

  const account = { id: 42, name: 'OD', platform: 'multimodal', type: 'apikey', status: 'active' }
  const models = [
    { id: 'draw', type: 'image', display_name: 'draw · 1K' },
    { id: 'chat', type: 'text', display_name: 'chat', protocols: ['responses', 'chat_completions'] },
    { id: 'movie', type: 'video', display_name: 'movie · 480p · 2s' }
  ]

  it('多模态默认测试文本，按所选协议和提示词发送请求，切换模型时清空结果', async () => {
    getAvailableModels.mockResolvedValueOnce(models)
    vi.mocked(global.fetch).mockResolvedValueOnce(createStreamResponse([
      'data: {"type":"test_start","model":"chat","code":"chat_completions"}\n',
      'data: {"type":"content","text":"hello there"}\n',
      'data: {"type":"test_complete","model":"chat","code":"model","success":true}\n'
    ]))
    const wrapper = mountModal(account, true)
    await flushPromises()
    expect(global.fetch).not.toHaveBeenCalled()
    const [model, protocol] = wrapper.findAll('select')
    expect(model.element.value).toBe('chat')
    await protocol.setValue('chat_completions')
    await wrapper.get('textarea').setValue('测试 123')
    await wrapper.findAll('button').find(b => b.text() === 'admin.accounts.startTest')!.trigger('click')
    await flushPromises()
    expect(JSON.parse(vi.mocked(global.fetch).mock.calls[0]![1]!.body as string)).toEqual({
      model_id: 'chat', mode: 'model', protocol: 'chat_completions', prompt: '测试 123'
    })
    expect(wrapper.text()).toContain('hello there')
    expect(wrapper.text()).toContain('admin.accounts.testCompleted')
    await model.setValue('movie')
    expect(wrapper.findAll('select')).toHaveLength(1)
    expect(wrapper.text()).not.toContain('hello there')
    expect(wrapper.get('textarea').element.value).toBe('')
    wrapper.unmount()
  })

  it.each([
    ['draw', 'image', 'img', 'image/png'],
    ['movie', 'video', 'video', 'video/mp4']
  ])('多模态 %s 生成后预览对应媒体', async (id, type, tag, mime) => {
    getAvailableModels.mockResolvedValueOnce(models)
    const url = `data:${mime};base64,QUJD`
    vi.mocked(global.fetch).mockResolvedValueOnce(createStreamResponse([
      'data: {"type":"status","code":"generating"}\n',
      'data: ' + JSON.stringify({ type, [type + '_url']: url }) + '\n',
      'data: ' + JSON.stringify({ type: 'test_complete', success: true, code: 'model', model: id }) + '\n'
    ]))
    const wrapper = mountModal(account, true)
    await flushPromises()
    await wrapper.get('select').setValue(id)
    await wrapper.get('textarea').setValue('a small cat')
    await wrapper.findAll('button').find(b => b.text() === 'admin.accounts.startTest')!.trigger('click')
    await flushPromises()
    expect(JSON.parse(vi.mocked(global.fetch).mock.calls[0]![1]!.body as string)).toEqual({
      model_id: id, mode: 'model', prompt: 'a small cat'
    })
    expect(wrapper.get(tag).attributes('src')).toBe(url)
    expect(wrapper.text()).toContain('admin.accounts.testCompleted')
    wrapper.unmount()
  })

  it('生成任务已提交但连接提前结束时不能将模型标为通过', async () => {
    getAvailableModels.mockResolvedValueOnce(models)
    vi.mocked(global.fetch).mockResolvedValueOnce(createStreamResponse([
      'data: {"type":"status","code":"generating"}\n'
    ]))
    const wrapper = mountModal(account, true)
    await flushPromises()
    await wrapper.get('select').setValue('movie')
    await wrapper.findAll('button').find(b => b.text() === 'admin.accounts.startTest')!.trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('multimodal.missingResult')
    expect(wrapper.text()).not.toContain('admin.accounts.testCompleted')
    wrapper.unmount()
  })

  it('服务端只完成目录同步时不能将模型标为通过', async () => {
    getAvailableModels.mockResolvedValueOnce(models)
    vi.mocked(global.fetch).mockResolvedValueOnce(createStreamResponse([
      'data: {"type":"test_start","model":"multimodal"}\n',
      'data: {"type":"content","text":"Catalog: 81 models"}\n',
      'data: {"type":"test_complete","success":true}\n'
    ]))
    const wrapper = mountModal(account, true)
    await flushPromises()
    await wrapper.findAll('button').find(b => b.text() === 'admin.accounts.startTest')!.trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('multimodal.missingResult')
    expect(wrapper.text()).not.toContain('admin.accounts.testCompleted')
    wrapper.unmount()
  })

  it('多模态目录同步不生成内容，完成后重新加载可测试模型', async () => {
    getAvailableModels.mockResolvedValueOnce([]).mockResolvedValueOnce(models)
    vi.mocked(global.fetch).mockResolvedValueOnce(createStreamResponse([
      'data: {"type":"test_start","model":"multimodal"}\n',
      'data: {"type":"content","text":"Catalog: 81 models","data":{"catalog_total":81,"account_allowed":41}}\n',
      'data: {"type":"test_complete","success":true}\n'
    ]))
    const wrapper = mountModal(account, true)
    await flushPromises()
    expect(wrapper.text()).toContain('multimodal.noTestModels')
    await wrapper.findAll('button').find(button => button.text() === 'multimodal.catalogTest')!.trigger('click')
    expect(wrapper.find('textarea').exists()).toBe(false)
    await wrapper.findAll('button').find(button => button.text().includes('admin.accounts.startTest'))!.trigger('click')
    await flushPromises()

    expect(JSON.parse(vi.mocked(global.fetch).mock.calls[0]![1]!.body as string)).toEqual({ model_id: '', prompt: '' })
    expect(wrapper.text()).toContain('目录共 81 个模型，账号允许 41 个。')
    expect(wrapper.text()).toContain('模型和价格同步完成')
    expect(wrapper.text()).not.toContain('Catalog: 81 models')
    expect(wrapper.text()).not.toContain('admin.accounts.usingModel')
    expect(wrapper.text()).not.toContain('admin.accounts.sendingTestMessage')
    expect(wrapper.text()).not.toContain('admin.accounts.testModel')
    expect(wrapper.text()).not.toContain('admin.accounts.testPrompt')
    expect(getAvailableModels).toHaveBeenCalledTimes(2)
    await wrapper.findAll('button').find(button => button.text() === 'multimodal.modelTest')!.trigger('click')
    expect(wrapper.get('select').text()).toContain('movie · 480p · 2s')
    wrapper.unmount()
  })

  it('does not gate tests on obsolete per-system authorization summaries', async () => {
    const wrapper = mountModal({ id: 42, name: 'Shared authorization', platform: 'openai', type: 'oauth', status: 'active', openai_oauth_os_profiles: { default_os: 'windows', authorization: { status: 'authorized' }, profiles: { windows: { installation_id: 'installed-only', authorization: { status: 'unauthorized' } } } } })
    await wrapper.setProps({ show: true })
    await flushPromises()
    expect(getAvailableModels).toHaveBeenCalledWith(42, 'windows', { signal: expect.any(AbortSignal) })
    const start = wrapper.findAll('button').find(button => button.text().includes('admin.accounts.startTest'))!
    expect(start.attributes('disabled')).toBeUndefined()
    await start.trigger('click')
    await flushPromises()
    expect(global.fetch).toHaveBeenCalled()
    wrapper.unmount()
  })

  it('uses any selected identity system for model lookup and the SSE test', async () => {
    const wrapper = mountModal({ id: 42, name: 'OpenAI', platform: 'openai', type: 'oauth', status: 'active' })
    await wrapper.setProps({ show: true })
    await flushPromises()
    await wrapper.get('[data-testid="openai-oauth-os-select"]').setValue('linux')
    await flushPromises()
    expect(getAvailableModels).toHaveBeenLastCalledWith(42, 'linux', { signal: expect.any(AbortSignal) })
    await wrapper.findAll('button').find(button => button.text().includes('admin.accounts.startTest'))!.trigger('click')
    await flushPromises()
    expect(JSON.parse(vi.mocked(global.fetch).mock.calls[0]![1]!.body as string).os).toBe('linux')
    expect(wrapper.get('option[value="macos"]').attributes('disabled')).toBeUndefined()
    wrapper.unmount()
  })

  it.each([
    ['gemini', 'apikey'],
    ['antigravity', 'apikey'],
    ['antigravity', 'oauth'],
  ])('%s %s 图片模型测试会携带提示词并渲染图片预览', async (platform, type) => {
    const wrapper = mountModal({ id: 42, name: 'Image Test', platform, type, status: 'active' })
    await wrapper.setProps({ show: true })
    await flushPromises()

    const promptInput = wrapper.find('textarea.textarea-stub')
    expect(promptInput.exists()).toBe(true)
    await promptInput.setValue('draw a tiny orange cat astronaut')

    const buttons = wrapper.findAll('button')
    const startButton = buttons.find((button) => button.text().includes('admin.accounts.startTest'))
    expect(startButton).toBeTruthy()

    await startButton!.trigger('click')
    await flushPromises()
    await flushPromises()

    expect(global.fetch).toHaveBeenCalledTimes(1)
    const [, request] = (global.fetch as any).mock.calls[0]
    expect(JSON.parse(request.body)).toEqual({
      model_id: 'gemini-3.1-flash-image',
      prompt: 'draw a tiny orange cat astronaut'
    })

    const preview = wrapper.find('img[alt="test-image-1"]')
    expect(preview.exists()).toBe(true)
    expect(preview.attributes('src')).toBe('data:image/png;base64,QUJD')
  })

  it('grok 账号测试默认选择 Grok 模型', async () => {
    getAvailableModels.mockResolvedValue([
      { id: 'grok-4.3', display_name: 'Grok 4.3' },
      { id: 'grok-build-0.1', display_name: 'Grok Build 0.1' }
    ])
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"test_start","model":"grok-4.3"}\n',
        'data: {"type":"content","text":"ok"}\n',
        'data: {"type":"test_complete","success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({
      id: 13,
      name: 'Grok Account',
      platform: 'grok',
      type: 'oauth',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    const buttons = wrapper.findAll('button')
    const startButton = buttons.find((button) => button.text().includes('admin.accounts.startTest'))
    expect(startButton).toBeTruthy()

    await startButton!.trigger('click')
    await flushPromises()

    expect(global.fetch).toHaveBeenCalledTimes(1)
    const [, request] = (global.fetch as any).mock.calls[0]
    expect(JSON.parse(request.body)).toEqual({
      model_id: 'grok-4.3',
      prompt: '',
      mode: 'text'
    })
  })

  it('OpenAI Compact 探测会携带 compact 测试模式', async () => {
    getAvailableModels.mockResolvedValue([
      { id: 'gpt-5.4', display_name: 'GPT-5.4' }
    ])
    global.fetch = vi.fn().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"test_complete","success":true}\n'
      ])
    ) as any

    const wrapper = mountModal({
      id: 42,
      name: 'OpenAI OAuth',
      platform: 'openai',
      type: 'oauth',
      status: 'active'
    })
    await wrapper.setProps({ show: true })
    await flushPromises()

    ;(wrapper.vm as any).selectedModelId = 'gpt-5.4'
    ;(wrapper.vm as any).testMode = 'compact'
    await (wrapper.vm as any).startTest()
    await flushPromises()

    expect(global.fetch).toHaveBeenCalledTimes(1)
    const [, request] = (global.fetch as any).mock.calls[0]
    expect(JSON.parse(request.body)).toMatchObject({
      model_id: 'gpt-5.4',
      prompt: '',
      mode: 'compact'
    })
  })

  async function runOpenAITest(data: Record<string, unknown>, type = 'oauth') {
    getAvailableModels.mockResolvedValue([{ id: 'requested-model', display_name: 'Requested model' }])
    global.fetch = vi.fn().mockResolvedValue(createStreamResponse([
      'data: {"type":"test_start","model":"requested-model"}\n',
      'data: {"type":"content","text":"Hello from upstream"}\n',
      `data: ${JSON.stringify({ type: 'response_info', data })}\n`,
      'data: {"type":"test_complete","success":true}\n'
    ])) as any
    const wrapper = mountModal({ id: 42, name: 'OpenAI test', platform: 'openai', type, status: 'active' })
    await wrapper.setProps({ show: true })
    await flushPromises()
    await (wrapper.vm as any).startTest()
    await flushPromises()
    return wrapper
  }

  it('shows the returned model and ignores legacy cache evidence', async () => {
    const wrapper = await runOpenAITest({
      upstream_model: 'gpt-6-astra-returned',
      codex_turn_state: { length: 292, expected_length: 292, shape: 'target' },
    })
    const text = wrapper.text()
    expect(text).toContain('上游返回模型：gpt-6-astra-returned')
    expect(text).not.toContain('Codex turn-state：')
    expect(text.indexOf('Hello from upstream')).toBeLessThan(text.indexOf('上游返回模型'))
    expect(text.match(/Hello from upstream/g)).toHaveLength(1)
    wrapper.unmount()
  })

  it('does not replace a missing returned model with the requested model', async () => {
    const wrapper = await runOpenAITest({})
    expect(wrapper.text()).toContain('上游返回模型：未返回')
    expect(wrapper.text()).not.toContain('上游返回模型：requested-model')
    wrapper.unmount()
  })

  it('非 Codex 响应只显示返回模型，额外原始字段不展示', async () => {
    const wrapper = await runOpenAITest({ upstream_model: 'upstream-model', token: 'private-token-must-not-render' }, 'apikey')
    expect(wrapper.text()).toContain('上游返回模型：upstream-model')
    expect(wrapper.text()).not.toContain('Codex turn-state：')
    expect(wrapper.text()).not.toContain('private-token-must-not-render')
    wrapper.unmount()
  })

  it('上游模型列表为空时展示提示，并支持手动输入 OpenAI 图片模型直接测试', async () => {
    getAvailableModels.mockResolvedValue([])
    const fetchTest = vi.fn<typeof fetch>().mockResolvedValue(
      createStreamResponse([
        'data: {"type":"test_start","model":"gpt-image-2.6-sunburst"}\n',
        'data: {"type":"image","image_url":"data:image/png;base64,QUJD","mime_type":"image/png"}\n',
        'data: {"type":"test_complete","success":true}\n'
      ])
    )
    global.fetch = fetchTest
    const wrapper = mountModal({
      id: 99,
      name: 'OpenAI APIKey Passthrough',
      platform: 'openai',
      type: 'apikey',
      status: 'active'
    }, false, true)

    await wrapper.setProps({ show: true })
    await flushPromises()

    expect(wrapper.text()).toContain('admin.accounts.emptyTestModelsHint')

    const startButton = wrapper.findAll('button').find((btn) => btn.text().includes('admin.accounts.startTest'))!
    expect(startButton.attributes('disabled')).toBeDefined()

    // 打开模型下拉框并手动输入图片模型 ID
    const triggers = wrapper.findAll('button.select-trigger')
    expect(triggers.length).toBeGreaterThan(0)
    await triggers[0].trigger('click')
    await flushPromises()

    const searchInput = document.body.querySelector<HTMLInputElement>('.select-search-input')
    expect(searchInput).not.toBeNull()
    searchInput!.value = 'gpt-image-2.6-sunburst'
    searchInput!.dispatchEvent(new Event('input'))
    await flushPromises()

    const creatableOption = document.body.querySelector<HTMLElement>('.select-option')
    expect(creatableOption).not.toBeNull()
    creatableOption!.click()
    await flushPromises()

    // 选中 gpt-image-* 后出现生图提示词输入框并解锁开始测试按钮
    const promptInput = wrapper.find('textarea.textarea-stub')
    expect(promptInput.exists()).toBe(true)
    await promptInput.setValue('draw a sunburst poster')
    expect(startButton.attributes('disabled')).toBeUndefined()

    await startButton.trigger('click')
    await flushPromises()
    await flushPromises()

    expect(global.fetch).toHaveBeenCalledTimes(1)
    const [, request] = fetchTest.mock.calls[0]
    expect(JSON.parse(String(request?.body))).toEqual({
      model_id: 'gpt-image-2.6-sunburst',
      prompt: 'draw a sunburst poster',
      mode: 'default'
    })

    wrapper.unmount()
    document.body.innerHTML = ''
  })
})
