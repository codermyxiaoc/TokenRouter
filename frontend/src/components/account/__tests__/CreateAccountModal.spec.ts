import { defineComponent } from 'vue'
import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'

const {
  createAccountMock,
  importCodexSessionMock,
  createOpenAICodexPATMock,
  getOpenAIOAuthImportDefaultsMock,
} = vi.hoisted(() => ({
  createAccountMock: vi.fn(),
  importCodexSessionMock: vi.fn(),
  createOpenAICodexPATMock: vi.fn(),
  getOpenAIOAuthImportDefaultsMock: vi.fn(),
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({
    showError: vi.fn(),
    showSuccess: vi.fn(),
    showWarning: vi.fn(),
  }),
}))

vi.mock('@/stores/auth', () => ({
  useAuthStore: () => ({ isSimpleMode: true }),
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    accounts: {
      create: createAccountMock,
      checkMixedChannelRisk: vi.fn().mockResolvedValue({ has_risk: false }),
      importCodexSession: importCodexSessionMock,
      createOpenAICodexPAT: createOpenAICodexPATMock,
    },
    antigravity: {
      refreshAntigravityToken: vi.fn().mockResolvedValue({ access_token: 'test-access-token' }),
    },
    settings: {
      getWebSearchEmulationConfig: vi.fn().mockResolvedValue({ enabled: false, providers: [] }),
      getSettings: vi.fn().mockResolvedValue({}),
      getOpenAIOAuthImportDefaults: getOpenAIOAuthImportDefaultsMock,
    },
    tlsFingerprintProfiles: {
      list: vi.fn().mockResolvedValue([]),
    },
    tlsFingerprintRouters: {
      list: vi.fn().mockResolvedValue([]),
    },
  },
}))

vi.mock('@/api/admin/accounts', () => ({
  getAntigravityDefaultModelMapping: vi.fn().mockResolvedValue([]),
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({ t: (key: string) => key }),
  }
})

import CreateAccountModal from '../CreateAccountModal.vue'

const BaseDialogStub = defineComponent({
  name: 'BaseDialog',
  props: { show: { type: Boolean, default: false } },
  template: '<div v-if="show"><slot /><slot name="footer" /></div>',
})

const ModelWhitelistSelectorStub = defineComponent({
  name: 'ModelWhitelistSelector',
  props: {
    modelValue: {
      type: Array,
      default: () => [],
    },
    platform: {
      type: String,
      default: '',
    },
    syncCredentials: {
      type: Object,
      default: undefined,
    },
  },
  emits: ['update:modelValue'],
  template: `
    <div>
      <button
        type="button"
        data-testid="set-openai-model-whitelist"
        @click="$emit('update:modelValue', ['gpt-5.4'])"
      >
        set whitelist
      </button>
      <button
        type="button"
        data-testid="clear-openai-model-whitelist"
        @click="$emit('update:modelValue', [])"
      >
        clear whitelist
      </button>
    </div>
  `,
})

const OAuthAuthorizationFlowStub = defineComponent({
  name: 'OAuthAuthorizationFlow',
  props: {
    showManualOption: Boolean,
    showCodexSessionImportOption: Boolean,
    showAgentIdentityOption: Boolean,
    showCodexPatOption: Boolean,
    initialInputMethod: String,
  },
  data: () => ({ inputMethod: 'manual' }),
  emits: ['import-codex-session', 'import-codex-pat', 'validate-refresh-token'],
  template: `
    <div>
      <button data-testid="import-codex-session" @click="$emit('import-codex-session', 'session-json')">session</button>
      <button data-testid="import-codex-pat" @click="$emit('import-codex-pat', 'pat-token')">pat</button>
    </div>
  `,
})

const SelectStub = defineComponent({
  name: 'SelectStub',
  props: {
    modelValue: {
      type: [String, Number, Boolean, null],
      default: '',
    },
    options: {
      type: Array,
      default: () => [],
    },
  },
  emits: ['update:modelValue'],
  template: `
    <select
      v-bind="$attrs"
      :value="modelValue"
      @change="$emit('update:modelValue', $event.target.value)"
    >
      <option v-for="option in options" :key="option.value" :value="option.value">
        {{ option.label }}
      </option>
    </select>
  `,
})

function mountModal() {
  return mount(CreateAccountModal, {
    props: { show: true, proxies: [], groups: [] },
    global: {
      stubs: {
        BaseDialog: BaseDialogStub,
        OAuthAuthorizationFlow: OAuthAuthorizationFlowStub,
        ConfirmDialog: true,
        Select: SelectStub,
        Icon: true,
        PlatformIcon: true,
        ProxySelector: true,
        GroupSelector: true,
        ModelWhitelistSelector: ModelWhitelistSelectorStub,
        QuotaLimitCard: true,
      },
    },
  })
}

async function selectButtonByText(wrapper: ReturnType<typeof mountModal>, text: string) {
  const button = wrapper.findAll('button').find((candidate) => candidate.text().includes(text))
  expect(button).toBeDefined()
  await button?.trigger('click')
}

async function submitApiKeyAccount(platform: 'openai' | 'anthropic') {
  const wrapper = mountModal()
  await selectButtonByText(wrapper, platform === 'openai' ? 'OpenAI' : 'admin.accounts.claudeConsole')
  if (platform === 'openai') {
    await selectButtonByText(wrapper, 'API Key')
  }
  await wrapper.get('form#create-account-form input[type="text"]').setValue(`${platform} account`)
  await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
  await wrapper.get('form#create-account-form').trigger('submit.prevent')
  await flushPromises()
  return wrapper
}

async function openCodexImportStep() {
  const wrapper = mountModal()
  await selectButtonByText(wrapper, 'OpenAI')
  await wrapper.get('form#create-account-form input[type="text"]').setValue('Codex import')
  await wrapper.get('form#create-account-form').trigger('submit.prevent')
  return wrapper
}

// 用于验证异步默认配置加载与导入请求之间的时序。
function createDeferred<T>() {
  let resolve!: (value: T) => void
  const promise = new Promise<T>((resolvePromise) => {
    resolve = resolvePromise
  })
  return { promise, resolve }
}

describe('CreateAccountModal OpenAI account options', () => {
  beforeEach(() => {
    createAccountMock.mockReset().mockResolvedValue({ id: 42, platform: 'openai', type: 'apikey' })
    importCodexSessionMock.mockReset().mockResolvedValue({
      created: 1,
      updated: 0,
      skipped: 0,
      failed: 0,
      errors: [],
      warnings: [],
    })
    createOpenAICodexPATMock.mockReset().mockResolvedValue({})
    getOpenAIOAuthImportDefaultsMock
      .mockReset()
      .mockResolvedValue({ credentials: { model_whitelist: [] }, extra: {} })
  })

  it('can create a passthrough account with model filtering enabled', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('filtered passthrough')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('synthetic-key')
    await wrapper.get('[data-testid="create-openai-passthrough-toggle"]').trigger('click')
    await wrapper.get('[data-testid="create-openai-passthrough-model-filter"]').setValue(true)
    wrapper.getComponent(ModelWhitelistSelectorStub).vm.$emit('update:modelValue', ['qwen3.8-max'])
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    const payload = createAccountMock.mock.calls[0]?.[0]
    expect(payload.extra.openai_passthrough).toBe(true)
    expect(payload.extra.openai_passthrough_model_filter).toBe(true)
    // fork 将请求侧映射与最终白名单拆开持久化，纯白名单只写入 model_whitelist。
    expect(payload.credentials.model_whitelist).toEqual(['qwen3.8-max'])
    wrapper.unmount()
  })

  // Video 使用真实提交路径，防止平台选择后仍带入 Claude 默认端点或 OAuth 类型。
  // 新账号默认关闭，只在管理员显式选择后提交开关联动。
  it('creates API key accounts with explicitly selected upstream rate sync', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    expect(wrapper.get('[data-testid="upstream-billing-rate-sync"]').attributes('aria-checked')).toBe('false')
    await wrapper.get('[data-testid="upstream-billing-rate-sync"]').trigger('click')
    expect(wrapper.get('[data-testid="upstream-billing-auto-probe"]').attributes('aria-checked')).toBe('true')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('Upstream')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(createAccountMock).toHaveBeenCalledWith(expect.objectContaining({
      upstream_billing_probe_enabled: true, upstream_billing_rate_sync_enabled: true
    }))
    wrapper.unmount()
  })

  it('为可用账号保存精确的图片输入型号，切换平台时移除旧声明', async () => {
    const wrapper = mountModal()
    const field = '[data-testid="image-input-models"]'
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    const input = wrapper.get(field + ' input')
    for (const name of [' Relay-Vision ', 'relay-vision']) {
      await input.setValue(name)
      await input.trigger('keydown', { key: 'Enter' })
    }
    await wrapper.get('form#create-account-form input[type="text"]').setValue('Vision')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(createAccountMock.mock.calls[0][0].extra.image_input_models).toEqual(['Relay-Vision'])
    wrapper.unmount()
    const other = mountModal()
    await selectButtonByText(other, 'OpenAI')
    await other.get(field + ' input').setValue('model-a')
    await other.get(field + ' input').trigger('keydown', { key: 'Enter' })
    await selectButtonByText(other, 'Anthropic')
    expect(other.find(field).exists()).toBe(false)
    await selectButtonByText(other, 'OpenAI')
    expect(other.get(field).text()).not.toContain('model-a')
    other.unmount()
  })

  it('enables group text sync independently of cost sync', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    expect(wrapper.get('[data-testid="upstream-billing-group-sync"]').attributes('aria-checked')).toBe('false')
    await wrapper.get('[data-testid="upstream-billing-group-sync"]').trigger('click')
    expect(wrapper.get('[data-testid="upstream-billing-auto-probe"]').attributes('aria-checked')).toBe('true')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('Upstream')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(createAccountMock).toHaveBeenCalledWith(expect.objectContaining({
      upstream_billing_probe_enabled: true, upstream_billing_rate_sync_enabled: false, upstream_billing_group_sync_enabled: true
    }))
    wrapper.unmount()
  })

  it('disabling automatic probing clears sync and changing account type clears both flags', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    await wrapper.get('[data-testid="upstream-billing-rate-sync"]').trigger('click')
    await wrapper.get('[data-testid="upstream-billing-auto-probe"]').trigger('click')
    expect(wrapper.get('[data-testid="upstream-billing-rate-sync"]').attributes('aria-checked')).toBe('false')
    await wrapper.get('[data-testid="upstream-billing-rate-sync"]').trigger('click')
    await selectButtonByText(wrapper, 'Kimi')
    expect(wrapper.get('[data-testid="upstream-billing-rate-sync"]').attributes('aria-checked')).toBe('false')
    wrapper.unmount()
  })

  it('creates an independent Video API key with model protocol bindings and budgets', async () => {
    const wrapper = mountModal()
    await wrapper.get('[data-testid="select-video-platform"]').trigger('click')
    expect(wrapper.text()).toContain('admin.accounts.video.apiKeyOnly')
    expect(wrapper.find('input[value="oauth"]').exists()).toBe(false)
    expect(wrapper.find('input[value="setup-token"]').exists()).toBe(false)
    await wrapper.get('form#create-account-form input[type="text"]').setValue('Video account')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('video-secret')
    await wrapper.get('[data-testid="create-account-base-url"]').setValue('https://video.example.test')
    const fields = wrapper.getComponent({ name: 'VideoAccountFields' })
    fields.vm.$emit('update:modelValue', { ...fields.props('modelValue'), maxDurationSeconds: 15, rows: [
      { model: 'kling-v2', protocol: 'kling.kling_v1', path: '/text-to-video/{model}', baseUrl: '' },
      { model: '*', protocol: 'compat.openai_v1', path: '', baseUrl: '' },
    ] })
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(createAccountMock).toHaveBeenCalledOnce()
    const payload = createAccountMock.mock.calls[0][0]
    expect(payload).toMatchObject({ platform: 'video', type: 'apikey', credentials: {
      api_key: 'video-secret', base_url: 'https://video.example.test',
      video_model_protocols: {
        'kling-v2': { protocol: 'kling.kling_v1', path: '/text-to-video/{model}' },
        '*': { protocol: 'compat.openai_v1' },
      },
      video_max_pending_tasks: 10, video_max_duration_seconds: 15,
    } })
    for (const key of ['video_endpoints', 'video_model_bindings', 'video_endpoint_adapters', 'video_model_adapters', 'video_base_urls', 'video_model_paths', 'video_vidu_model_paths', 'video_openai_profile', 'video_max_output_tokens', 'api_protocol']) {
      expect(payload.credentials).not.toHaveProperty(key)
    }
    expect(wrapper.findComponent({ name: 'UpstreamUsageConfigEditor' }).exists()).toBe(false)
    wrapper.unmount()
  })

  // 非法绑定必须在真实提交入口拦截，不能只依赖配置工具函数校验。
  it.each([
    [[{ model: '*', protocol: '', path: '', baseUrl: '' }]],
    [[{ model: 'a', protocol: 'compat.openai_v1', path: '', baseUrl: '' }, { model: ' a ', protocol: 'wan.wan_v1', path: '', baseUrl: '' }]],
    [[{ model: 'k*', protocol: 'compat.openai_v1', path: '', baseUrl: '' }]],
    [[{ model: 'k', protocol: 'kling.kling_v1', path: '', baseUrl: '' }]],
    [[{ model: 'k', protocol: 'kling.kling_v1', path: '/omni-video/{model}', baseUrl: '' }]],
    [[{ model: 's', protocol: 'seedance.seedance_v1', path: '/ent/v2/img2video', baseUrl: '' }]],
  ])('does not create Video with invalid bindings %j', async rows => {
    const wrapper = mountModal()
    await wrapper.get('[data-testid="select-video-platform"]').trigger('click')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('Invalid Video')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('video-secret')
    await wrapper.get('[data-testid="create-account-base-url"]').setValue('https://video.example.test')
    const fields = wrapper.getComponent({ name: 'VideoAccountFields' })
    fields.vm.$emit('update:modelValue', { ...fields.props('modelValue'), rows })
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(createAccountMock).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('does not create Video without any address, and resets the protocol table when reopened', async () => {
    const wrapper = mountModal()
    await wrapper.get('[data-testid="select-video-platform"]').trigger('click')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('Video account')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('video-secret')
    // 新建表单只有一行未选择协议的 * 默认行，不预设供应商。
    expect(wrapper.getComponent({ name: 'VideoAccountFields' }).props('modelValue').rows).toEqual([{ model: '*', protocol: '', path: '', baseUrl: '' }])
    const fields = wrapper.getComponent({ name: 'VideoAccountFields' })
    fields.vm.$emit('update:modelValue', { ...fields.props('modelValue'), rows: [{ model: '*', protocol: 'compat.openai_v1', path: '', baseUrl: '' }] })
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(createAccountMock).not.toHaveBeenCalled()
    await wrapper.setProps({ show: false })
    await wrapper.setProps({ show: true })
    await wrapper.get('[data-testid="select-video-platform"]').trigger('click')
    expect(wrapper.getComponent({ name: 'VideoAccountFields' }).props('modelValue').rows).toEqual([{ model: '*', protocol: '', path: '', baseUrl: '' }])
    wrapper.unmount()
  })

  // 使用真实表单提交校验模式、端点和清空规则的后端契约。
  it('creates OpenCode Zen with adaptive endpoints and explicit model rules', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenCode')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('OpenCode Zen')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()
    const payload = createAccountMock.mock.calls[0]?.[0]
    expect(payload).toMatchObject({ platform: 'opencode_go', type: 'apikey' })
    expect(payload.credentials).toMatchObject({
      account_mode: 'zen', api_protocol: 'adaptive', base_url: 'https://opencode.ai/zen/v1',
      api_base_urls: { chat_completions: 'https://opencode.ai/zen/v1', responses: 'https://opencode.ai/zen/v1', anthropic: 'https://opencode.ai/zen' }
    })
    expect(payload.credentials.protocol_rules).toContainEqual({ pattern: 'claude-*', protocol: 'anthropic' })
    expect(payload.extra.upstream_usage_query.adapter).toBe('sub2api')
  })

  // 三种普通按量账号复用通用查询配置，钱包令牌只进入敏感凭据。
  it.each([
    ['OpenCode', 'opencode_go', 'zen'], ['MiniMax', 'minimax', 'payg'], ['Zhipu GLM', 'zhipu', 'payg'],
  ] as const)('creates %s with generic upstream usage settings without changing routing', async (label, platform, mode) => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, label)
    await wrapper.get('form#create-account-form input[type="text"]').setValue(`${label} usage`)
    await wrapper.get('form#create-account-form input[type="password"]').setValue('relay-api-key')
    const routingURL = wrapper.get<HTMLInputElement>('[data-testid="cn-adaptive-base-url-chat_completions"]').element.value
    const selector = wrapper.get('[data-testid="upstream-usage-adapter"]')
    expect(selector.findAll('option').map(option => option.attributes('value'))).toEqual(['sub2api', 'new_api', 'zivv'])
    await selector.setValue('new_api')
    await wrapper.get('[data-testid="upstream-usage-base-url"]').setValue(' https://usage.example.test/root ')
    await wrapper.get('[data-testid="upstream-usage-wallet-access-token"]').setValue(' wallet-pat ')
    await wrapper.get('[data-testid="upstream-usage-wallet-user-id"]').setValue('42')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()
    const payload = createAccountMock.mock.calls[0][0]
    expect(payload).toMatchObject({ platform, type: 'apikey', credentials: {
      account_mode: mode, api_protocol: 'adaptive', base_url: routingURL, api_key: 'relay-api-key',
      new_api_user_access_token: 'wallet-pat', new_api_user_id: '42',
    } })
    expect(payload.extra.upstream_usage_query).toEqual({ enabled: true, adapter: 'new_api', base_url: 'https://usage.example.test/root' })
    expect(JSON.stringify(payload.extra)).not.toContain('wallet-pat')
    wrapper.unmount()
  })

  it.each(['Kimi', 'DeepSeek'])('%s keeps its native balance adapter in the create form', async label => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, label)
    expect(wrapper.getComponent({ name: 'UpstreamUsageConfigEditor' }).props('automaticAdapter')).toBe(true)
    expect(wrapper.find('[data-testid="upstream-usage-adapter"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('switches OpenCode GO defaults while preserving a custom endpoint, and submits cleared rules', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenCode')
    await wrapper.get('[data-testid="upstream-usage-adapter"]').setValue('new_api')
    await wrapper.get('[data-testid="upstream-usage-wallet-access-token"]').setValue('hidden-wallet-pat')
    await wrapper.get('[data-testid="cn-adaptive-base-url-anthropic"]').setValue('https://custom.example.test/messages')
    await selectButtonByText(wrapper, 'admin.accounts.opencodeGo.accountMode.go')
    expect(wrapper.find('[data-testid="upstream-usage-adapter"]').exists()).toBe(false)
    expect(wrapper.get<HTMLInputElement>('[data-testid="cn-adaptive-base-url-responses"]').element.value).toBe('https://opencode.ai/zen/go/v1')
    expect(wrapper.get<HTMLInputElement>('[data-testid="cn-adaptive-base-url-anthropic"]').element.value).toBe('https://custom.example.test/messages')
    for (const button of wrapper.findAll('[aria-label="admin.accounts.opencodeGo.protocolRules.remove"]')) {
      await button.trigger('click')
    }
    await wrapper.get('form#create-account-form input[type="text"]').setValue('OpenCode GO')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(createAccountMock.mock.calls[0]?.[0]?.credentials).toMatchObject({ account_mode: 'go', protocol_rules: [] })
    expect(createAccountMock.mock.calls[0][0].extra.upstream_usage_query.adapter).toBe('opencode_go')
    expect(createAccountMock.mock.calls[0][0].credentials).not.toHaveProperty('new_api_user_access_token')
  })

  it('submits the explicit OpenAI text protocol defaults with the new configuration shape', async () => {
    await submitApiKeyAccount('openai')

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    const payload = createAccountMock.mock.calls[0]?.[0]
    expect(payload?.credentials?.openai_workload_capabilities).toEqual([
      'text_generation',
      'embeddings',
    ])
    expect(payload?.credentials).not.toHaveProperty('openai_capabilities')
    expect(payload?.extra?.openai_text_route_mode).toBe('preserve_client_protocol')
    expect(payload?.extra?.openai_responses_probe_status).toBe('unknown')
    expect(payload?.extra?.openai_responses_continuation_supported).toBe(false)
    expect(payload?.extra).not.toHaveProperty('openai_responses_mode')
    expect(payload?.extra).not.toHaveProperty('openai_responses_supported')
  })

  it('仅显式选中时创建 Seedance 视频能力', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    const seedance = wrapper.get<HTMLInputElement>('[data-testid="openai-workload-capability-seedance"]')
    expect(seedance.element.checked).toBe(false)
    await seedance.setValue(true)
    await wrapper.get('[data-testid="openai-workload-capability-embeddings"]').setValue(false)
    await wrapper.get('form#create-account-form input[type="text"]').setValue('Ark 视频')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-ark-key')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(createAccountMock.mock.calls[0]?.[0]?.credentials?.openai_workload_capabilities)
      .toEqual(['text_generation', 'seedance'])
  })

  it('omits the upstream request id header from extra when left empty', async () => {
    await submitApiKeyAccount('openai')

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.extra).not.toHaveProperty('upstream_request_id_header')
  })

  it('sends the trimmed upstream request id header in extra when filled', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('openai account')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
    await wrapper.get('[data-testid="upstream-request-id-header"]').setValue('  X-Oneapi-Request-Id  ')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.extra?.upstream_request_id_header).toBe('X-Oneapi-Request-Id')
  })

  it('stores the optional New API wallet token in credentials, never in Extra', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')

    await wrapper.get('[data-testid="upstream-usage-adapter"]').setValue('new_api')
    await wrapper.get('[data-testid="upstream-usage-base-url"]').setValue('https://usage.example.test')
    await wrapper.get('[data-testid="upstream-usage-wallet-access-token"]').setValue('wallet-pat')
    await wrapper.get('[data-testid="upstream-usage-wallet-user-id"]').setValue('42')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('OpenAI wallet account')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('relay-api-key')
    // 上面的选择器命中 API Key 输入框；钱包 PAT 单独使用 data-testid 覆盖其值。
    await wrapper.get('[data-testid="upstream-usage-wallet-access-token"]').setValue('wallet-pat')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    const payload = createAccountMock.mock.calls[0]?.[0]
    expect(payload?.credentials?.new_api_user_access_token).toBe('wallet-pat')
    expect(payload?.credentials?.new_api_user_id).toBe('42')
    expect(payload?.extra?.upstream_usage_query).toEqual({
      enabled: true,
      adapter: 'new_api',
      base_url: 'https://usage.example.test'
    })
    expect(payload?.extra?.upstream_usage_query?.new_api_user_access_token).toBeUndefined()
  })

  it('renders workload, text routing, and probe status as separate configuration sections', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')

    expect(wrapper.text()).toContain('admin.accounts.openai.workloadCapabilities')
    expect(wrapper.text()).toContain('admin.accounts.openai.textRouteMode')
    expect(wrapper.text()).toContain('admin.accounts.openai.responsesContinuationSupported')
    expect(wrapper.text()).toContain('admin.accounts.openai.responsesProbeStatus')
    expect(wrapper.get('[data-testid="create-openai-continuation-supported"]').attributes('role')).toBe('switch')
  })

  // 开关需由管理员显式启用，创建请求持久化为布尔值。
  it('opts into image URL backfill for OpenAI API-key accounts', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    const toggle = wrapper.get('[data-testid="create-openai-images-url-to-b64-json"]')
    expect(toggle.attributes('aria-checked')).toBe('false')
    await toggle.trigger('click')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('Images account')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(createAccountMock.mock.calls[0]?.[0]?.extra?.images_url_to_b64_json).toBe(true)
  })

  it('allows an explicit empty workload capability set independently from text routing', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')

    await wrapper.get('[data-testid="openai-workload-capability-text_generation"]').setValue(false)
    await wrapper.get('[data-testid="openai-workload-capability-embeddings"]').setValue(false)
    await wrapper.get('[data-testid="openai-text-route-mode-select"]').setValue('force_chat_completions')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('OpenAI account')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    const payload = createAccountMock.mock.calls[0]?.[0]
    expect(payload?.credentials?.openai_workload_capabilities).toEqual([])
    expect(payload?.extra?.openai_text_route_mode).toBe('force_chat_completions')
  })

  it('does not render or submit the removed account-level long-context setting', async () => {
    const wrapper = await submitApiKeyAccount('openai')

    expect(wrapper.find('[data-testid="openai-long-context-billing-toggle"]').exists()).toBe(false)
    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.extra?.openai_long_context_billing_enabled).toBeUndefined()
  })

  it('keeps upstream probing disabled when creating an account without opting in', async () => {
    const wrapper = await submitApiKeyAccount('openai')

    expect(wrapper.find('[data-testid="upstream-billing-auto-probe"]').exists()).toBe(true)
    expect(createAccountMock.mock.calls[0]?.[0]?.upstream_billing_probe_enabled).toBe(false)
    expect(createAccountMock.mock.calls[0]?.[0]?.upstream_billing_rate_sync_enabled).toBe(false)
  })

  // namespace 摊平是 OAuth 专属兼容开关，API Key 由自己的协议桥处理。
  it('shows the Codex namespace flatten toggle only for OpenAI OAuth accounts', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')

    expect(wrapper.find('[data-testid="create-openai-flatten-namespaces-toggle"]').exists()).toBe(true)

    await selectButtonByText(wrapper, 'API Key')
    expect(wrapper.find('[data-testid="create-openai-flatten-namespaces-toggle"]').exists()).toBe(false)
  })

  // 两种计费模式均须保存 MiniMax 自身的原生协议端点和 API Key 类型。
  it.each(['payg', 'coding'] as const)('creates an adaptive MiniMax %s account', async (mode) => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'MiniMax')
    if (mode === 'coding') await selectButtonByText(wrapper, 'admin.accounts.cnProviders.accountMode.coding')
    expect(wrapper.find('[data-testid="upstream-usage-adapter"]').exists()).toBe(mode === 'payg')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('MiniMax account')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-minimax')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]).toMatchObject({
      platform: 'minimax',
      type: 'apikey',
      credentials: {
        api_key: 'sk-minimax',
        account_mode: mode,
        api_protocol: 'adaptive',
        base_url: 'https://api.minimax.io/v1',
        api_base_urls: {
          chat_completions: 'https://api.minimax.io/v1',
          anthropic: 'https://api.minimax.io/anthropic',
          responses: 'https://api.minimax.io/v1'
        }
      }
    })
  })

  it('supports an explicit MiniMax Responses endpoint', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'MiniMax')
    await selectButtonByText(wrapper, 'admin.accounts.cnProviders.apiProtocol.responses')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('MiniMax Responses')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-minimax')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock.mock.calls[0]?.[0]?.credentials).toMatchObject({
      api_protocol: 'responses',
      base_url: 'https://api.minimax.io/v1'
    })
    expect(createAccountMock.mock.calls[0]?.[0]?.credentials).not.toHaveProperty('api_base_urls')
  })

  it('submits adaptive Kimi protocol endpoints', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'Kimi')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('Kimi adaptive')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-kimi')

    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.credentials).toMatchObject({
      account_mode: 'payg',
      api_protocol: 'adaptive',
      base_url: 'https://api.moonshot.cn/v1',
      api_base_urls: {
        chat_completions: 'https://api.moonshot.cn/v1',
        anthropic: 'https://api.moonshot.cn/anthropic',
        responses: 'https://api.moonshot.cn/v1'
      }
    })
  })

  it('submits adaptive Kimi Coding Plan Responses endpoint', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'Kimi')
    await selectButtonByText(wrapper, 'admin.accounts.cnProviders.accountMode.coding')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('Kimi coding')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-kimi-coding')

    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.credentials).toMatchObject({
      account_mode: 'coding',
      api_protocol: 'adaptive',
      base_url: 'https://api.kimi.com/coding/v1',
      api_base_urls: {
        chat_completions: 'https://api.kimi.com/coding/v1',
        anthropic: 'https://api.kimi.com/coding',
        responses: 'https://api.kimi.com/coding/v1'
      }
    })
  })

  it('uses the edited adaptive Chat endpoint when previewing upstream models', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'Kimi')
    await wrapper
      .get('[data-testid="cn-adaptive-base-url-chat_completions"]')
      .setValue('https://relay.example.com/v1')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-relay')

    expect(wrapper.getComponent(ModelWhitelistSelectorStub).props('syncCredentials')).toEqual({
      platform: 'kimi',
      type: 'apikey',
      base_url: 'https://relay.example.com/v1',
      api_key: 'sk-relay'
    })
  })

  it('exposes Agent Identity in the OpenAI authorization methods', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('OpenAI account')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')

    const flow = wrapper.getComponent(OAuthAuthorizationFlowStub)
    expect(flow.props('showManualOption')).toBe(true)
    expect(flow.props('showCodexSessionImportOption')).toBe(true)
    expect(flow.props('showAgentIdentityOption')).toBe(true)
    expect(flow.props('showCodexPatOption')).toBe(true)
    expect(flow.props('initialInputMethod')).toBe('manual')
  })

  it.each([
    ['camelCase', { authMode: 'agentIdentity', agentIdentity: { agentRuntimeId: 'runtime' } }],
    ['nested identity without auth_mode', { agent_identity: { agent_runtime_id: 'runtime' } }],
  ])('accepts backend-compatible %s Agent Identity imports', async (_name, content) => {
    const wrapper = await openCodexImportStep()
    const flow = wrapper.getComponent(OAuthAuthorizationFlowStub)
    flow.vm.inputMethod = 'agent_identity'

    flow.vm.$emit('import-codex-session', JSON.stringify(content))
    await flushPromises()

    expect(importCodexSessionMock).toHaveBeenCalledTimes(1)
  })

  it('omits the OpenAI setting for non-OpenAI account creation', async () => {
    await submitApiKeyAccount('anthropic')

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.extra?.openai_long_context_billing_enabled).toBeUndefined()
  })

  it('leaves Codex session import billing ownership to the backend', async () => {
    const wrapper = await openCodexImportStep()
    await wrapper.get('[data-testid="import-codex-session"]').trigger('click')
    await flushPromises()

    expect(importCodexSessionMock).toHaveBeenCalledTimes(1)
    expect(importCodexSessionMock.mock.calls[0]?.[0]?.extra?.openai_long_context_billing_enabled).toBeUndefined()
  })

  it('leaves Codex PAT import billing ownership to the backend', async () => {
    const wrapper = await openCodexImportStep()
    await wrapper.get('[data-testid="import-codex-pat"]').trigger('click')
    await flushPromises()

    expect(createOpenAICodexPATMock).toHaveBeenCalledTimes(1)
    expect(createOpenAICodexPATMock.mock.calls[0]?.[0]?.extra?.openai_long_context_billing_enabled).toBeUndefined()
  })

  it.each([
    ['Session', 'import-codex-session', importCodexSessionMock],
    ['PAT', 'import-codex-pat', createOpenAICodexPATMock],
  ])('为 Codex %s 导入独立保存最终模型白名单', async (_name, triggerTestId, apiMock) => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await wrapper.get('[data-testid="set-openai-model-whitelist"]').trigger('click')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('Codex import')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await wrapper.get(`[data-testid="${triggerTestId}"]`).trigger('click')
    await flushPromises()

    expect(apiMock).toHaveBeenCalledTimes(1)
    expect(apiMock.mock.calls[0]?.[0]?.credential_extras).toMatchObject({
      model_whitelist: ['gpt-5.4'],
    })
    expect(apiMock.mock.calls[0]?.[0]?.credential_extras).not.toHaveProperty('model_mapping')
  })

  it('Codex 导入仅保存明确开启的新版模板与用卡窗口', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    const field = (name: string) => wrapper.get(`[data-testid="create-${name}"]`)
    expect(field('codex-latest-instructions').attributes('aria-checked')).toBe('false')
    expect(field('auto-reset-credit').attributes('aria-checked')).toBe('false')
    await field('codex-latest-instructions').trigger('click')
    await field('auto-reset-credit').trigger('click')
    await field('auto-reset-7d').setValue(false)
    await field('auto-reset-threshold-5h').setValue('90')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('Codex import')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await wrapper.get('[data-testid="import-codex-session"]').trigger('click')
    await flushPromises()
    expect(importCodexSessionMock.mock.calls[0][0].extra).toMatchObject({
      codex_latest_instructions_enabled: true, openai_auto_reset_credit_enabled: true,
      auto_reset_credit_5h_threshold: 0.9, auto_reset_credit_7d_disabled: true
    })
    wrapper.unmount()
  })

  it('为 Codex Session 导入显式保存空模型白名单', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await wrapper.get('[data-testid="clear-openai-model-whitelist"]').trigger('click')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('Codex import')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await wrapper.get('[data-testid="import-codex-session"]').trigger('click')
    await flushPromises()

    expect(importCodexSessionMock.mock.calls[0]?.[0]?.credential_extras).toMatchObject({
      model_whitelist: [],
    })
    expect(importCodexSessionMock.mock.calls[0]?.[0]?.credential_extras).not.toHaveProperty('model_mapping')
  })

  it.each([
    ['Session', 'import-codex-session', importCodexSessionMock],
    ['PAT', 'import-codex-pat', createOpenAICodexPATMock],
  ])('等待 OpenAI OAuth 默认配置后再构造 Codex %s 凭据', async (_name, triggerTestId, apiMock) => {
    const deferred = createDeferred<{
      credentials: { model_whitelist: string[] }
      extra: Record<string, unknown>
    }>()
    getOpenAIOAuthImportDefaultsMock.mockImplementation(() => deferred.promise)

    const wrapper = await openCodexImportStep()
    await wrapper.get(`[data-testid="${triggerTestId}"]`).trigger('click')
    await flushPromises()

    expect(apiMock).not.toHaveBeenCalled()

    deferred.resolve({ credentials: { model_whitelist: ['gpt-5.2'] }, extra: {} })
    await flushPromises()

    expect(apiMock).toHaveBeenCalledTimes(1)
    expect(apiMock.mock.calls[0]?.[0]?.credential_extras?.model_whitelist).toEqual(['gpt-5.2'])
  })

  it('defaults Codex fingerprint convergence to off for OAuth imports', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')

    const modeSelect = wrapper.get<HTMLSelectElement>(
      '[data-testid="create-codex-fingerprint-mode-select"]'
    )
    expect(modeSelect.element.value).toBe('off')

    await wrapper.get('form#create-account-form input[type="text"]').setValue('Codex import')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await wrapper.get('[data-testid="import-codex-session"]').trigger('click')
    await flushPromises()

    expect(importCodexSessionMock.mock.calls[0]?.[0]?.extra).not.toHaveProperty('codex_fingerprint_mode')
  })

  it('persists an explicit Codex fingerprint convergence mode for OAuth imports', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')

    await wrapper.get<HTMLSelectElement>('[data-testid="create-codex-fingerprint-mode-select"]').setValue('session')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('Codex import')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await wrapper.get('[data-testid="import-codex-session"]').trigger('click')
    await flushPromises()

    expect(importCodexSessionMock.mock.calls[0]?.[0]?.extra?.codex_fingerprint_mode).toBe('session')
  })

})

describe('CreateAccountModal Gemini API Key provider source', () => {
  beforeEach(() => {
    createAccountMock.mockReset().mockResolvedValue({ id: 43, platform: 'gemini', type: 'apikey' })
  })

  it.each(['official', 'third_party'])('同步模型预览携带 Gemini 接入来源 %s', async (providerType) => {
    const wrapper = mountModal()
    await wrapper.get('[data-testid="create-account-platform-gemini"]').trigger('click')
    await wrapper.get('[data-testid="create-gemini-apikey-type"]').trigger('click')
    await wrapper.get('[data-testid="create-gemini-provider-type"]').setValue(providerType)
    await wrapper.get('[data-testid="create-account-base-url"]').setValue('https://provider.example.test')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('provider-key')

    expect(wrapper.getComponent(ModelWhitelistSelectorStub).props('syncCredentials')).toEqual({
      platform: 'gemini',
      type: 'apikey',
      provider_type: providerType,
      base_url: 'https://provider.example.test',
      api_key: 'provider-key'
    })
    expect(createAccountMock).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('creates a third-party Gemini API Key without an official tier', async () => {
    const wrapper = mountModal()
    await wrapper.get('[data-testid="create-account-platform-gemini"]').trigger('click')
    await wrapper.get('[data-testid="create-gemini-apikey-type"]').trigger('click')

    expect(wrapper.findAll('[data-testid="create-gemini-tier"]').length).toBe(1)

    await wrapper.get<HTMLSelectElement>('[data-testid="create-gemini-provider-type"]').setValue('third_party')
    expect(wrapper.find('[data-testid="create-gemini-tier"]').exists()).toBe(false)

    await wrapper.get('form#create-account-form input[type="text"]').setValue('Third-party Gemini')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('provider-key')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).not.toHaveBeenCalled()

    await wrapper.get<HTMLInputElement>('[data-testid="create-account-base-url"]').setValue('https://provider.example.test')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.credentials).toMatchObject({
      provider_type: 'third_party',
      base_url: 'https://provider.example.test',
      api_key: 'provider-key'
    })
    expect(createAccountMock.mock.calls[0]?.[0]?.credentials).not.toHaveProperty('tier_id')
  })
})

describe('CreateAccountModal Vertex API key auth', () => {
  beforeEach(() => {
    createAccountMock.mockReset().mockResolvedValue({ id: 44, platform: 'gemini', type: 'service_account' })
  })

  async function openGeminiVertexApiKeyForm() {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'Gemini')
    await selectButtonByText(wrapper, 'admin.accounts.vertexLabel')
    await wrapper.get('[data-testid="vertex-auth-mode-apikey"]').setValue(true)
    await wrapper.get('form#create-account-form input[type="text"]').setValue('vertex api key account')
    await wrapper.get('[data-testid="vertex-api-key-input"]').setValue(' vertex-key ')
    return wrapper
  }

  it('creates a Gemini Vertex account with API key auth and no project for the express endpoint', async () => {
    const wrapper = await openGeminiVertexApiKeyForm()
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    const payload = createAccountMock.mock.calls[0]?.[0]
    expect(payload?.platform).toBe('gemini')
    expect(payload?.type).toBe('service_account')
    expect(payload?.credentials).toEqual({
      auth_mode: 'apikey',
      api_key: 'vertex-key',
      location: 'global',
      tier_id: 'vertex'
    })
  })

  it('sends the project id when an API key account targets a project endpoint', async () => {
    const wrapper = await openGeminiVertexApiKeyForm()
    await wrapper.get('[data-testid="vertex-api-key-project-id-input"]').setValue(' my-project ')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock.mock.calls[0]?.[0]?.credentials).toMatchObject({
      auth_mode: 'apikey',
      api_key: 'vertex-key',
      project_id: 'my-project',
      location: 'global'
    })
  })

  it('keeps Anthropic Vertex accounts on Service Account JSON only', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'admin.accounts.vertexLabel')
    expect(wrapper.find('[data-testid="vertex-auth-mode-apikey"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="vertex-api-key-input"]').exists()).toBe(false)
  })
})

describe('Gemini 上游缓存创建配置', () => {
  it('自定义地址可开启显式缓存，保存有效期且不改变接入来源', async () => {
    createAccountMock.mockReset().mockResolvedValue({ id: 45, platform: 'gemini', type: 'apikey' })
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'Gemini')
    await selectButtonByText(wrapper, 'admin.accounts.gemini.accountType.apiKeyTitle')
    expect(wrapper.find('[data-testid="explicit-cache-upstream-section"]').exists()).toBe(false)
    const base = wrapper.findAll('input[type="text"]').find(input =>
      (input.element as HTMLInputElement).value === 'https://generativelanguage.googleapis.com')!
    await base.setValue('https://upstream.example.com')
    await wrapper.get('[data-testid="explicit-cache-upstream-toggle"]').trigger('click')
    await wrapper.get('[data-testid="explicit-cache-upstream-max-ttl"]').setValue('1800')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('Gemini cache')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-upstream-key')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(createAccountMock.mock.calls[0]?.[0]?.credentials).toMatchObject({
      provider_type: 'official', explicit_cache_upstream: true, explicit_cache_upstream_max_ttl_seconds: 1800,
    })
    wrapper.unmount()
  })
})
