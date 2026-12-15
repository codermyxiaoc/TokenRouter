import { beforeEach, describe, expect, it, vi } from 'vitest'
import { defineComponent } from 'vue'
import { flushPromises, mount } from '@vue/test-utils'

const { previewUpstreamGroup, updateAccountMock, checkMixedChannelRiskMock, getWebSearchEmulationConfigMock, getSettingsMock, listTLSProfilesMock, authIsSimpleMode } = vi.hoisted(() => ({
  previewUpstreamGroup: vi.fn(),
  updateAccountMock: vi.fn(),
  checkMixedChannelRiskMock: vi.fn(),
  getWebSearchEmulationConfigMock: vi.fn(),
  getSettingsMock: vi.fn(),
  listTLSProfilesMock: vi.fn(),
  authIsSimpleMode: { value: true }
}))

function coerceSelectStubValue(value: string, options: unknown[]): string | number | boolean | null {
  const option = (options as Array<Record<string, unknown>>).find((item) => String(item.value ?? '') === value)
  return option ? (option.value as string | number | boolean | null) : value
}

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({
    showError: vi.fn(),
    showSuccess: vi.fn(),
    showInfo: vi.fn()
  })
}))

vi.mock('@/stores/auth', () => ({
  useAuthStore: () => ({
    get isSimpleMode() {
      return authIsSimpleMode.value
    }
  })
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    settings: {
      getSettings: getSettingsMock,
      getWebSearchEmulationConfig: getWebSearchEmulationConfigMock
    },
    accounts: {
      previewUpstreamGroup,
      update: updateAccountMock,
      checkMixedChannelRisk: checkMixedChannelRiskMock
    },
    tlsFingerprintProfiles: {
      list: listTLSProfilesMock
    }
  }
}))

vi.mock('@/api/admin/accounts', () => ({
  getAntigravityDefaultModelMapping: vi.fn()
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string) => key
    })
  }
})

import EditAccountModal from '../EditAccountModal.vue'

const BaseDialogStub = defineComponent({
  name: 'BaseDialog',
  props: {
    show: {
      type: Boolean,
      default: false
    }
  },
  template: '<div v-if="show"><slot /><slot name="footer" /></div>'
})

const ModelWhitelistSelectorStub = defineComponent({
  name: 'ModelWhitelistSelector',
  props: {
    modelValue: {
      type: Array,
      default: () => []
    }
  },
  emits: ['update:modelValue'],
  template: `
    <div>
      <button
        type="button"
        data-testid="rewrite-to-snapshot"
        @click="$emit('update:modelValue', ['gpt-5.2-2025-12-11'])"
      >
        rewrite
      </button>
      <button
        type="button"
        data-testid="rewrite-to-qoder-defaults"
        @click="$emit('update:modelValue', ['claude-opus-4-6', 'auto'])"
      >
        rewrite qoder
      </button>
      <span data-testid="model-whitelist-value">
        {{ Array.isArray(modelValue) ? modelValue.join(',') : '' }}
      </span>
    </div>
  `
})

const SelectStub = defineComponent({
  name: 'SelectStub',
  props: {
    modelValue: {
      type: [String, Number, Boolean, null],
      default: ''
    },
    options: {
      type: Array,
      default: () => []
    }
  },
  emits: ['update:modelValue', 'change'],
  methods: {
    coerceSelectStubValue
  },
  template: `
    <select
      v-bind="$attrs"
      :value="modelValue"
      @change="
        (event) => {
          const value = coerceSelectStubValue(event.target.value, options)
          const option = options.find((item) => String(item.value ?? '') === event.target.value) ?? null
          $emit('update:modelValue', value)
          $emit('change', value, option)
        }
      "
    >
      <option v-for="option in options" :key="option.value" :value="option.value">
        {{ option.label }}
      </option>
    </select>
  `
})

const GroupSelectorStub = defineComponent({
  name: 'GroupSelector',
  props: {
    modelValue: {
      type: Array,
      default: () => []
    }
  },
  emits: ['update:modelValue'],
  template: `
    <div data-testid="group-selector">
      <button
        type="button"
        data-testid="set-shadow-group"
        @click="$emit('update:modelValue', [7])"
      >
        group
      </button>
    </div>
  `
})

function buildAccount() {
  return {
    id: 1,
    name: 'OpenAI Key',
    notes: '',
    platform: 'openai',
    type: 'apikey',
    credentials: {
      api_key: 'sk-test',
      base_url: 'https://api.openai.com',
      model_whitelist: ['gpt-5.2']
    },
    extra: {},
    proxy_id: null,
    concurrency: 1,
    priority: 1,
    rate_multiplier: 1,
    status: 'active',
    group_ids: [],
    expires_at: null,
    auto_pause_on_expired: false
  } as any
}

function buildOpenAISparkShadowAccount() {
  const account = buildAccount()
  return {
    ...account,
    id: 4,
    name: 'OpenAI Spark Shadow',
    type: 'oauth',
    parent_account_id: 1,
    credentials: {
      access_token: 'parent-access-token',
      refresh_token: 'parent-refresh-token',
      api_key: 'sk-parent',
      base_url: 'https://api.openai.com',
      model_mapping: {
        'gpt-5.3-codex-spark': 'gpt-5.3-codex-spark'
      },
      compact_model_mapping: {
        'gpt-5.3-codex-spark': 'gpt-5.3-codex-spark-compact'
      }
    },
    group_ids: []
  } as any
}

function buildOpenAIOAuthAccount() {
  const account = buildAccount()
  return {
    ...account,
    id: 7,
    name: 'OpenAI OAuth',
    type: 'oauth',
    credentials: {
      email: 'oauth@example.com',
      plan_type: 'chatgptpro',
      model_mapping: {
        'gpt-5.4': 'gpt-5.4'
      }
    }
  } as any
}

function buildVertexAccount() {
  return {
    id: 2,
    name: 'Vertex SA',
    notes: '',
    platform: 'gemini',
    type: 'service_account',
    credentials: {
      service_account_json: '{"type":"service_account","client_email":"sa@example.iam.gserviceaccount.com","private_key":"-----BEGIN PRIVATE KEY-----\\nMIIE\\n-----END PRIVATE KEY-----\\n"}',
      project_id: 'demo-project',
      client_email: 'sa@example.iam.gserviceaccount.com',
      location: 'us-central1',
      tier_id: 'vertex'
    },
    extra: {},
    proxy_id: null,
    concurrency: 1,
    priority: 1,
    rate_multiplier: 1,
    status: 'active',
    group_ids: [],
    expires_at: null,
    auto_pause_on_expired: false
  } as any
}

function buildQoderAccount() {
  return {
    id: 3,
    name: 'Qoder COSY',
    notes: '',
    platform: 'qoder',
    type: 'cosy',
    credentials: {
      security_oauth_token: 'redacted',
      machine_id: 'machine',
      site: 'global',
      refresh_mode: 'cosy',
      model_mapping: {
        'claude-opus-4-6': 'ultimate',
        auto: 'auto'
      },
      model_whitelist: []
    },
    extra: {},
    proxy_id: null,
    concurrency: 1,
    priority: 1,
    rate_multiplier: 1,
    status: 'active',
    group_ids: [],
    expires_at: null,
    auto_pause_on_expired: false
  } as any
}

function buildGrokOAuthAccount() {
  return {
    id: 5,
    name: 'Grok OAuth',
    notes: '',
    platform: 'grok',
    type: 'oauth',
    credentials: {
      refresh_token: 'grok-rt',
      base_url: 'https://api.x.ai/v1',
      model_mapping: {
        'grok-latest': 'grok-4.3'
      }
    },
    extra: {},
    proxy_id: null,
    concurrency: 1,
    priority: 1,
    rate_multiplier: 1,
    status: 'active',
    group_ids: [],
    expires_at: null,
    auto_pause_on_expired: false
  } as any
}

function buildGrokAPIKeyAccount() {
  return {
    ...buildAccount(),
    id: 6,
    name: 'Grok API Key',
    platform: 'grok',
    credentials: {},
    credentials_status: { has_api_key: true },
    concurrency: 2
  } as any
}
function mountModal(account = buildAccount()) {
  return mount(EditAccountModal, {
    props: {
      show: true,
      account,
      proxies: [],
      groups: []
    },
    global: {
      stubs: {
        BaseDialog: BaseDialogStub,
        Select: SelectStub,
        Icon: true,
        ProxySelector: true,
        GroupSelector: GroupSelectorStub,
        ModelWhitelistSelector: ModelWhitelistSelectorStub
      }
    }
  })
}

describe('EditAccountModal', () => {
  beforeEach(() => {
    authIsSimpleMode.value = true
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    getWebSearchEmulationConfigMock.mockReset()
    getSettingsMock.mockReset()
    listTLSProfilesMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    getSettingsMock.mockResolvedValue({ account_quota_notify_enabled: false })
    getWebSearchEmulationConfigMock.mockResolvedValue({ enabled: false, providers: [] })
    listTLSProfilesMock.mockResolvedValue([])
  })

  // 模板选择和自动重置分别授权，不允许只改名称就触发上游消费。
  it('旧 OAuth 账号默认关闭两项，开启自动用卡必须选择有效窗口', async () => {
    const account = buildOpenAIOAuthAccount()
    updateAccountMock.mockResolvedValue(account)
    const wrapper = mountModal(account)
    const field = (name: string) => wrapper.get(`[data-testid="edit-${name}"]`)
    expect(field('codex-latest-instructions').attributes('aria-checked')).toBe('false')
    expect(field('auto-reset-credit').attributes('aria-checked')).toBe('false')
    await field('auto-reset-credit').trigger('click')
    await field('auto-reset-5h').setValue(false)
    await field('auto-reset-7d').setValue(false)
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    expect(updateAccountMock).not.toHaveBeenCalled()
    await field('auto-reset-7d').setValue(true)
    await field('auto-reset-threshold-7d').setValue('95.5')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    const extra = updateAccountMock.mock.calls[0][1].extra
    expect(extra).toMatchObject({
      openai_auto_reset_credit_enabled: true,
      auto_reset_credit_7d_threshold: 0.955,
      auto_reset_credit_5h_disabled: true,
      auto_reset_credit_7d_disabled: false
    })
    expect(extra).not.toHaveProperty('codex_latest_instructions_enabled')
    wrapper.unmount()
  })

  it('保持自定义用卡阈值，关闭时移除授权，保留独立模板开关', async () => {
    const account = buildOpenAIOAuthAccount()
    account.extra = { codex_latest_instructions_enabled: true, openai_auto_reset_credit_enabled: true,
      auto_reset_credit_5h_threshold: 0.81, auto_reset_credit_7d_disabled: true, codex_auto_reset_credit_state: { status: 'available' } }
    updateAccountMock.mockResolvedValue(account)
    const wrapper = mountModal(account)
    const field = (name: string) => wrapper.get(`[data-testid="edit-${name}"]`)
    expect((field('auto-reset-threshold-5h').element as HTMLInputElement).value).toBe('81')
    expect((field('auto-reset-7d').element as HTMLInputElement).checked).toBe(false)
    await field('auto-reset-credit').trigger('click')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    const extra = updateAccountMock.mock.calls[0][1].extra
    expect(extra.codex_latest_instructions_enabled).toBe(true)
    expect(extra).not.toHaveProperty('openai_auto_reset_credit_enabled')
    expect(extra).not.toHaveProperty('codex_auto_reset_credit_state')
    expect(extra).not.toHaveProperty('auto_reset_credit_5h_threshold')
    wrapper.unmount()
  })

  it('API Key 与影子账号不提供自动用卡，Setup Token 只能切换模板', async () => {
    for (const account of [buildAccount(), { ...buildOpenAIOAuthAccount(), parent_account_id: 99 }, { ...buildOpenAIOAuthAccount(), type: 'setup-token' }]) {
      const wrapper = mountModal(account)
      expect(wrapper.find('[data-testid="edit-auto-reset-credit"]').exists()).toBe(false)
      expect(wrapper.find('[data-testid="edit-codex-latest-instructions"]').exists()).toBe(account.type === 'setup-token')
      wrapper.unmount()
    }
  })

  // 已开启压缩的账号仅编辑名称时，不能把原设置静默清除。
  it.each(['oauth', 'setup-token'])('编辑 %s 账号时保留已开启的 Codex 压缩', async (type) => {
    const account = buildOpenAIOAuthAccount()
    account.type = type
    account.extra = { codex_request_compression: true }
    updateAccountMock.mockResolvedValue(account)
    const wrapper = mountModal(account)
    await flushPromises()
    expect(wrapper.get('[data-testid="edit-codex-request-compression-toggle"]').attributes('aria-checked')).toBe('true')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra.codex_request_compression).toBe(true)
    wrapper.unmount()
  })

  it.each(['openai','opencode_go','command_code','deepseek'])('编辑 %s 显示已声明的实际图片输入型号', async platform => {
    const account = buildAccount()
    account.platform = platform
    account.extra = { image_input_models: [' Relay-Vision ', 'relay-vision'] }
    const wrapper = mountModal(account)
    await flushPromises()
    const field = wrapper.get('[data-testid="image-input-models"]')
    expect(field.text()).toContain('Relay-Vision')
    expect(field.findAll('button')).toHaveLength(1)
    wrapper.unmount()
  })

  it('清空图片输入声明时保留已有账号选项', async () => {
    const account = buildAccount()
    account.extra = { image_input_models: ['relay-vision'], openai_passthrough: true }
    updateAccountMock.mockResolvedValue(account)
    const wrapper = mountModal(account)
    await flushPromises()
    await wrapper.get('[data-testid="image-input-models"] button').trigger('click')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(updateAccountMock.mock.calls[0][1].extra).toMatchObject({
      image_input_models: [], openai_passthrough: true
    })
    wrapper.unmount()
  })

  // 官方直连始终服从上游的档位声明，第三方中转须显式开启。
  it('切换中转地址后清除旧地址的计费豁免', async () => {
    const account = buildAccount()
    account.credentials.base_url = 'https://relay.example/v1'
    account.extra = { openai_ignore_default_service_tier_downgrade: true }
    updateAccountMock.mockResolvedValue(account)
    const wrapper = mountModal(account)
    await flushPromises()
    const selector = '[data-testid="ignore-default-service-tier-downgrade"]'
    expect((wrapper.get(selector).element as HTMLInputElement).checked).toBe(true)
    const baseUrl = wrapper.findAll('input').find(input => input.element.value === account.credentials.base_url)
    expect(baseUrl).toBeDefined()
    await baseUrl!.setValue('https://next-relay.example/v1')
    expect((wrapper.get(selector).element as HTMLInputElement).checked).toBe(false)
    await baseUrl!.setValue('https://api.openai.com/v1')
    expect(wrapper.find(selector).exists()).toBe(false)
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(updateAccountMock).toHaveBeenCalledOnce()
    expect(updateAccountMock.mock.calls[0][1].extra ?? {}).not.toHaveProperty('openai_ignore_default_service_tier_downgrade')
    wrapper.unmount()
  })

  // 透传账号可显式开启按模型过滤；关闭透传时清除该开关。
  it.each(['apikey', 'oauth'])('can opt a passthrough %s account into model filtering without changing groups', async (type) => {
    const account = buildAccount()
    account.type = type
    account.extra = { openai_passthrough: true }
    account.group_ids = [17]
    updateAccountMock.mockReset().mockResolvedValue(account)
    checkMixedChannelRiskMock.mockReset().mockResolvedValue({ has_risk: false })
    const wrapper = mountModal(account)

    expect(wrapper.findComponent(ModelWhitelistSelectorStub).exists()).toBe(false)
    await wrapper.get('[data-testid="edit-openai-passthrough-model-filter"]').setValue(true)
    // 开启过滤后模型限制区出现，选择一个白名单模型再提交。
    wrapper.getComponent(ModelWhitelistSelectorStub).vm.$emit('update:modelValue', ['gpt-5.2-2025-12-11'])
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()

    const payload = updateAccountMock.mock.calls[0]?.[1]
    expect(payload.extra.openai_passthrough).toBe(true)
    expect(payload.extra.openai_passthrough_model_filter).toBe(true)
    // fork 将最终白名单与请求侧映射拆开持久化。
    expect(payload.credentials.model_whitelist).toEqual(['gpt-5.2-2025-12-11'])
    expect(payload.group_ids).toEqual([17])
    wrapper.unmount()
  })

  it('loads the saved model filter and removes it when passthrough is disabled', async () => {
    const account = buildAccount()
    account.extra = { openai_passthrough: true, openai_passthrough_model_filter: true }
    updateAccountMock.mockReset().mockResolvedValue(account)
    checkMixedChannelRiskMock.mockReset().mockResolvedValue({ has_risk: false })
    const wrapper = mountModal(account)

    expect(wrapper.get<HTMLInputElement>('[data-testid="edit-openai-passthrough-model-filter"]').element.checked).toBe(true)
    expect(wrapper.findComponent(ModelWhitelistSelectorStub).exists()).toBe(true)
    await wrapper.get('[data-testid="edit-openai-passthrough-toggle"]').trigger('click')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra).not.toHaveProperty('openai_passthrough_model_filter')
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials.model_mapping).toEqual(account.credentials.model_mapping)
    wrapper.unmount()
  })

  // OpenAI API Key 可独立覆盖渠道搜索配置，订阅账号不能开启此模拟路径。
  it.each(['enabled', 'disabled', true, undefined])('round-trips the OpenAI web search mode %s and restores channel default', async mode => {
    getWebSearchEmulationConfigMock.mockResolvedValue({ enabled: true, providers: [{ type: 'tavily' }] })
    const account = buildAccount()
    account.extra.web_search_emulation = mode
    const wrapper = mountModal(account)
    await flushPromises()
    expect(wrapper.text()).toContain('admin.accounts.anthropic.webSearchEmulationDesc')
    const vm = wrapper.vm as any
    expect(vm.webSearchEmulationMode).toBe(mode === true ? 'enabled' : mode ?? 'default')
    vm.webSearchEmulationMode = 'enabled'
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(updateAccountMock.mock.calls.at(-1)?.[1]?.extra.web_search_emulation).toBe('enabled')
    vm.webSearchEmulationMode = 'default'
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(updateAccountMock.mock.calls.at(-1)?.[1]?.extra).not.toHaveProperty('web_search_emulation')
    wrapper.unmount()
  })

  it('hides web search emulation for OpenAI OAuth and when globally disabled', async () => {
    getWebSearchEmulationConfigMock.mockResolvedValue({ enabled: true, providers: [{ type: 'tavily' }] })
    const oauth = mountModal(buildOpenAIOAuthAccount())
    await flushPromises()
    expect(oauth.text()).not.toContain('admin.accounts.anthropic.webSearchEmulationDesc')
    oauth.unmount()
    getWebSearchEmulationConfigMock.mockResolvedValue({ enabled: false, providers: [] })
    const apiKey = mountModal(buildAccount())
    await flushPromises()
    expect(apiKey.text()).not.toContain('admin.accounts.anthropic.webSearchEmulationDesc')
    apiKey.unmount()
  })

  // 名称编辑不能把探测后台同步的新倍率回写成旧快照。
  it('enables upstream rate sync with probing and omits the stale account multiplier', async () => {
    const wrapper = mountModal(buildAccount())
    await flushPromises()
    await wrapper.get('[data-testid="upstream-billing-rate-sync"]').trigger('click')
    expect(wrapper.get('[data-testid="upstream-billing-auto-probe"]').attributes('aria-checked')).toBe('true')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    const payload = updateAccountMock.mock.calls[0][1]
    expect(payload).toMatchObject({ upstream_billing_probe_enabled: true, upstream_billing_rate_sync_enabled: true })
    expect(payload).not.toHaveProperty('rate_multiplier')
    wrapper.unmount()
  })

  it.each(['probe', 'sync'] as const)('disables %s without unintended changes to the other switch', async field => {
    const account = { ...buildAccount(), extra: { upstream_billing_probe_enabled: true, upstream_billing_rate_sync_enabled: true } }
    const wrapper = mountModal(account)
    await flushPromises()
    await wrapper.get(`[data-testid="upstream-billing-${field === 'probe' ? 'auto-probe' : 'rate-sync'}"]`).trigger('click')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(updateAccountMock.mock.calls[0][1]).toMatchObject({ upstream_billing_probe_enabled: field === 'sync', upstream_billing_rate_sync_enabled: false })
    wrapper.unmount()
  })

  it('keeps saved credentials bound and only saves previewed names after confirmation', async () => {
    const account = buildAccount()
    const wrapper = mountModal(account)
    await flushPromises()
    previewUpstreamGroup.mockResolvedValueOnce({ name: '上游展示名', notes: '分组说明' })
    const syncButton = wrapper.findAll('button').find(item => item.text().includes('admin.accounts.upstreamBilling.syncGroup'))!
    await syncButton.trigger('click')
    await flushPromises()
    expect(previewUpstreamGroup).toHaveBeenCalledWith({ account_id: account.id }, expect.any(AbortSignal))
    expect(updateAccountMock).not.toHaveBeenCalled()
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(updateAccountMock.mock.calls[0][1]).toMatchObject({ name: '上游展示名', notes: '分组说明' })
    wrapper.unmount()
  })

  it('does not resend stale billing switches or server snapshots when only editing account metadata', async () => {
    const account = { ...buildAccount(), extra: {
      upstream_billing_probe_enabled: true, upstream_billing_rate_sync_enabled: true,
      upstream_billing_probe: { status: 'ok', synced_rate_multiplier: 0.75 },
      custom_label: 'preserved'
    } }
    const wrapper = mountModal(account)
    await flushPromises()
    await wrapper.get('form#edit-account-form input[type="text"]').setValue('Renamed account')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    const payload = updateAccountMock.mock.calls[0][1]
    expect(payload).not.toHaveProperty('upstream_billing_probe_enabled')
    expect(payload).not.toHaveProperty('upstream_billing_rate_sync_enabled')
    expect(payload).not.toHaveProperty('rate_multiplier')
    expect(payload.extra).not.toHaveProperty('upstream_billing_probe_enabled')
    expect(payload.extra).not.toHaveProperty('upstream_billing_rate_sync_enabled')
    expect(payload.extra).not.toHaveProperty('upstream_billing_probe')
    expect(payload.extra.custom_label).toBe('preserved')
    wrapper.unmount()
  })

  it('allows an explicit free account rate after turning sync off', async () => {
    const wrapper = mountModal({ ...buildAccount(), rate_multiplier: 0.1234, extra: { upstream_billing_probe_enabled: true, upstream_billing_rate_sync_enabled: true } })
    await flushPromises()
    const rate = wrapper.get('[data-testid="account-rate-multiplier"]')
    expect(rate.attributes('disabled')).toBeDefined()
    expect(rate.attributes('step')).toBe('0.0001')
    await wrapper.get('[data-testid="upstream-billing-rate-sync"]').trigger('click')
    await rate.setValue(0)
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(updateAccountMock.mock.calls[0][1]).toMatchObject({ rate_multiplier: 0, upstream_billing_probe_enabled: true, upstream_billing_rate_sync_enabled: false })
    wrapper.unmount()
  })

  it('does not expose upstream billing options for OAuth accounts', async () => {
    const wrapper = mountModal(buildOpenAIOAuthAccount())
    await flushPromises()
    expect(wrapper.find('[data-testid="upstream-billing-auto-probe"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="upstream-billing-rate-sync"]').exists()).toBe(false)
    wrapper.unmount()
  })

  // 模拟脱敏后的已存凭据：旧端点配置按服务端规则换算为模型协议行，保存时只发送新字段。
  it('converts legacy Video endpoints for display and saves only video_model_protocols', async () => {
    const account = { ...buildAccount(), platform: 'video', credentials: {
      base_url: 'https://video.example.test', api_key: 'video-key', video_endpoints: ['kling'],
      video_model_bindings: { 'kling-v3': 'kling' }, video_model_paths: { 'kling-v3': '/text-to-video/{model}' },
      video_endpoint_adapters: { kling: 'kling_v1' },
      video_max_output_tokens: 240000, video_max_pending_tasks: 8, video_max_duration_seconds: 15,
    } }
    const wrapper = mountModal(account)
    await flushPromises()
    const fields = wrapper.getComponent({ name: 'VideoAccountFields' })
    expect(fields.props('modelValue').rows).toEqual([{ model: 'kling-v3', protocol: 'kling.kling_v1', path: '/text-to-video/{model}', baseUrl: '' }])
    expect(wrapper.find('[data-testid="video-max-output-tokens"]').exists()).toBe(false)
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(updateAccountMock).toHaveBeenCalledOnce()
    const credentials = updateAccountMock.mock.calls[0][1].credentials
    expect(credentials).toMatchObject({ api_key: 'video-key', base_url: 'https://video.example.test', video_max_pending_tasks: 8, video_max_duration_seconds: 15,
      video_model_protocols: { 'kling-v3': { protocol: 'kling.kling_v1', path: '/text-to-video/{model}' } } })
    for (const key of ['video_endpoints', 'video_model_bindings', 'video_model_paths', 'video_endpoint_adapters', 'video_max_output_tokens']) {
      expect(credentials).not.toHaveProperty(key)
    }
    expect(wrapper.findComponent({ name: 'UpstreamUsageConfigEditor' }).exists()).toBe(false)
    wrapper.unmount()
  })

  // 已迁移账号直接回填 video_model_protocols，未改动密钥时仍沿用已有凭据。
  it('round-trips saved model protocols without sending the masked key', async () => {
    const protocols = {
      'seedance-1': { protocol: 'seedance.seedance_v1', base_url: 'https://ark.example/api/v3' },
      'vendor-x': { protocol: 'profile:vendor_x' },
      '*': { protocol: 'openai_videos.openai_v1' },
    }
    const account = { ...buildAccount(), platform: 'video', credentials_status: { has_api_key: true }, credentials: {
      base_url: 'https://video.example.test', video_model_protocols: protocols, video_max_pending_tasks: 3,
    } }
    const wrapper = mountModal(account)
    await flushPromises()
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(updateAccountMock).toHaveBeenCalledOnce()
    const credentials = updateAccountMock.mock.calls[0][1].credentials
    expect(credentials.video_model_protocols).toEqual(protocols)
    expect(credentials.video_max_pending_tasks).toBe(3)
    expect(credentials).not.toHaveProperty('api_key')
    wrapper.unmount()
  })

  // 编辑时非法绑定同样不提交，既有密钥脱敏也不能绕过协议校验。
  it.each([
    [[{ model: 'a', protocol: 'compat.openai_v1', path: '', baseUrl: '' }, { model: 'a', protocol: 'wan.wan_v1', path: '', baseUrl: '' }]],
    [[{ model: 'v', protocol: 'vidu.vidu_v2', path: '', baseUrl: '' }]],
    [[{ model: 'k', protocol: 'kling.kling_v1', path: '/unsupported', baseUrl: '' }]],
    [[{ model: '*', protocol: 'profile:Bad', path: '', baseUrl: '' }]],
  ])('does not update Video with invalid bindings %j', async rows => {
    const account = { ...buildAccount(), platform: 'video', credentials_status: { has_api_key: true }, credentials: {
      base_url: 'https://video.example.test', video_model_protocols: { '*': { protocol: 'compat.openai_v1' } },
    } }
    const wrapper = mountModal(account)
    await flushPromises()
    const fields = wrapper.getComponent({ name: 'VideoAccountFields' })
    fields.vm.$emit('update:modelValue', { ...fields.props('modelValue'), rows })
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(updateAccountMock).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  // 没有任何协议配置的账号编辑时仍需管理员选择，不能借保存动作隐式补入默认协议。
  it('requires an explicit protocol when an existing Video account has no configuration', async () => {
    const account = { ...buildAccount(), platform: 'video', credentials: {
      base_url: 'https://video.example.test', api_key: 'video-key',
    } }
    const wrapper = mountModal(account)
    await flushPromises()
    const fields = wrapper.getComponent({ name: 'VideoAccountFields' })
    expect(fields.props('modelValue').rows).toEqual([{ model: '*', protocol: '', path: '', baseUrl: '' }])
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(updateAccountMock).not.toHaveBeenCalled()
    fields.vm.$emit('update:modelValue', { ...fields.props('modelValue'), rows: [{ model: '*', protocol: 'openai_videos.openai_v1', path: '', baseUrl: '' }] })
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(updateAccountMock).toHaveBeenCalledOnce()
    expect(updateAccountMock.mock.calls[0][1].credentials.video_model_protocols).toEqual({ '*': { protocol: 'openai_videos.openai_v1' } })
    wrapper.unmount()
  })

  // 旧账号即使持有已移除配置，保存时也不把它重新写出。
  it.each([undefined, null, '', 240000])('removes a legacy Video Token limit %s on edit', async value => {
    const account = { ...buildAccount(), platform: 'video', credentials: {
      base_url: 'https://video.example.test', api_key: 'video-key', video_endpoints: ['compat'],
      ...(value === undefined ? {} : { video_max_output_tokens: value }),
    } }
    const wrapper = mountModal(account)
    await flushPromises()
    expect(wrapper.find('[data-testid="video-max-output-tokens"]').exists()).toBe(false)
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(updateAccountMock).toHaveBeenCalledOnce()
    const credentials = updateAccountMock.mock.calls[0][1].credentials
    expect(credentials).not.toHaveProperty('video_max_output_tokens')
    expect(credentials).not.toHaveProperty('video_endpoints')
    expect(credentials.video_model_protocols).toEqual({ '*': { protocol: 'profile:generic-flat' } })
    wrapper.unmount()
  })

  it('preserves OpenCode Zen custom endpoints and rules on edit without a new API key', async () => {
    const account = { ...buildAccount(), platform: 'opencode_go', credentials_status: { has_api_key: true },
      credentials: { account_mode: 'zen', api_protocol: 'adaptive',
        base_url: 'https://custom.example.test/v1',
        api_base_urls: { chat_completions: 'https://custom.example.test/v1', responses: 'https://custom.example.test/responses', anthropic: 'https://custom.example.test/messages' },
        protocol_rules: [{ pattern: 'private-*', protocol: 'responses' }] },
      extra: { upstream_usage_query: { enabled: true, adapter: 'opencode_go' } } }
    updateAccountMock.mockResolvedValue(account)
    const wrapper = mountModal(account)
    await flushPromises()
    // 历史误写的 GO 适配器不限制 Zen，回填到通用默认配置。
    expect(wrapper.get<HTMLSelectElement>('[data-testid="upstream-usage-adapter"]').element.value).toBe('sub2api')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    const credentials = updateAccountMock.mock.calls[0]?.[1]?.credentials
    expect(credentials).toMatchObject(account.credentials)
    expect(credentials).not.toHaveProperty('api_key')
    expect(updateAccountMock.mock.calls[0][1].extra.upstream_usage_query.adapter).toBe('sub2api')
  })

  // 三种模式的通用查询设置均可保存回填，敏感钱包令牌不得回显或混入 Extra。
  it.each([['opencode_go', 'zen'], ['minimax', 'payg'], ['zhipu', 'payg']] as const)(
    'round-trips %s %s generic usage settings and preserves redacted wallet credentials', async (platform, mode) => {
    const account = { ...buildAccount(), platform, credentials_status: { has_api_key: true },
      credentials: { account_mode: mode, api_protocol: 'adaptive', base_url: 'https://relay.example.test/v1',
        api_base_urls: { chat_completions: 'https://relay.example.test/v1', anthropic: 'https://relay.example.test/anthropic',
          ...(platform !== 'zhipu' ? { responses: 'https://relay.example.test/responses' } : {}) } },
      extra: { upstream_usage_query: { enabled: true, adapter: 'zivv', base_url: 'https://old-usage.example.test' } },
    }
    const wrapper = mountModal(account)
    await flushPromises()
    expect(wrapper.get<HTMLSelectElement>('[data-testid="upstream-usage-adapter"]').element.value).toBe('zivv')
    expect(wrapper.get<HTMLInputElement>('[data-testid="upstream-usage-base-url"]').element.value).toBe('https://old-usage.example.test')
    await wrapper.get('[data-testid="upstream-usage-adapter"]').setValue('new_api')
    await wrapper.get('[data-testid="upstream-usage-base-url"]').setValue(' https://usage.example.test/root ')
    await wrapper.get('[data-testid="upstream-usage-wallet-access-token"]').setValue(' wallet-pat ')
    await wrapper.get('[data-testid="upstream-usage-wallet-user-id"]').setValue('42')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    const saved = updateAccountMock.mock.calls[0][1]
    expect(saved.credentials).toMatchObject({ ...account.credentials, new_api_user_access_token: 'wallet-pat', new_api_user_id: '42' })
    expect(saved.extra.upstream_usage_query).toEqual({ enabled: true, adapter: 'new_api', base_url: 'https://usage.example.test/root' })
    expect(JSON.stringify(saved.extra)).not.toContain('wallet-pat')
    // 服务端返回的敏感凭据仅保留存在标记；再次保存留空不覆盖原令牌。
    const redactedCredentials = { ...saved.credentials }
    delete redactedCredentials.new_api_user_access_token
    const reloaded = { ...account, ...saved, credentials: redactedCredentials,
      credentials_status: { has_api_key: true, has_new_api_user_access_token: true } }
    await wrapper.setProps({ show: false })
    await wrapper.setProps({ show: true, account: reloaded })
    await flushPromises()
    expect(wrapper.get<HTMLSelectElement>('[data-testid="upstream-usage-adapter"]').element.value).toBe('new_api')
    expect(wrapper.get<HTMLInputElement>('[data-testid="upstream-usage-wallet-access-token"]').element.value).toBe('')
    expect(wrapper.get<HTMLInputElement>('[data-testid="upstream-usage-wallet-user-id"]').element.value).toBe('42')
    expect(wrapper.html()).not.toContain('wallet-pat')
    await wrapper.get('[data-testid="upstream-usage-base-url"]').setValue('')
    await wrapper.get('[data-testid="upstream-usage-enabled"]').setValue(false)
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    const cleared = updateAccountMock.mock.calls[1][1]
    expect(cleared.extra.upstream_usage_query).toEqual({ enabled: false, adapter: 'new_api' })
    expect(cleared.credentials).toMatchObject(account.credentials)
    expect(cleared.credentials).not.toHaveProperty('new_api_user_access_token')
    wrapper.unmount()
  })

  it('treats legacy OpenCode accounts as GO and writes an explicitly empty rule list', async () => {
    const account = { ...buildAccount(), platform: 'opencode_go', credentials: { api_key: 'test-api-key' } }
    updateAccountMock.mockResolvedValue(account)
    const wrapper = mountModal(account)
    await flushPromises()
    expect(wrapper.find('[data-testid="upstream-usage-adapter"]').exists()).toBe(false)
    for (const button of wrapper.findAll('[aria-label="admin.accounts.opencodeGo.protocolRules.remove"]')) {
      await button.trigger('click')
    }
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials).toMatchObject({
      account_mode: 'go', api_protocol: 'adaptive', base_url: 'https://opencode.ai/zen/go/v1', protocol_rules: []
    })
    expect(updateAccountMock.mock.calls[0][1].extra.upstream_usage_query.adapter).toBe('opencode_go')
  })

  it('renders the shared account model rule copy', async () => {
    const account = buildAccount()
    account.credentials.model_whitelist = []
    const wrapper = mountModal(account)

    expect(wrapper.text()).toContain('admin.accounts.modelRestriction')
    expect(wrapper.text()).toContain('admin.accounts.modelWhitelist')
    expect(wrapper.text()).toContain('admin.accounts.modelRestrictionCombinedHint')
    expect(wrapper.text()).toContain('admin.accounts.supportsAllModels')

    const mappingButton = wrapper
      .findAll('button')
      .find((button) => button.text().includes('admin.accounts.modelMapping'))
    expect(mappingButton).toBeTruthy()
    await mappingButton!.trigger('click')
    expect(wrapper.text()).toContain('admin.accounts.mapRequestModels')
  })

  it('allows concurrency and load factor to be cleared before entering replacement values', async () => {
    const account = {
      ...buildAccount(),
      concurrency: 6,
      load_factor: 6
    }
    updateAccountMock.mockResolvedValue(account)
    const wrapper = mountModal(account)
    const concurrencyInput = wrapper.get<HTMLInputElement>(
      '[data-testid="edit-account-concurrency"]'
    )
    const loadFactorInput = wrapper.get<HTMLInputElement>(
      '[data-testid="edit-account-load-factor"]'
    )

    await concurrencyInput.setValue('')
    await loadFactorInput.setValue('')
    expect(concurrencyInput.element.value).toBe('')
    expect(loadFactorInput.element.value).toBe('')

    await concurrencyInput.setValue('12')
    await loadFactorInput.setValue('9')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]).toMatchObject({
      concurrency: 12,
      load_factor: 9
    })
  })

  it('reopening the same account rehydrates the OpenAI whitelist from props', async () => {
    const account = buildAccount()
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)

    expect(wrapper.get('[data-testid="model-whitelist-value"]').text()).toBe('gpt-5.2')

    await wrapper.get('[data-testid="rewrite-to-snapshot"]').trigger('click')
    expect(wrapper.get('[data-testid="model-whitelist-value"]').text()).toBe('gpt-5.2-2025-12-11')

    await wrapper.setProps({ show: false })
    await wrapper.setProps({ show: true })

    expect(wrapper.get('[data-testid="model-whitelist-value"]').text()).toBe('gpt-5.2')

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.model_whitelist).toEqual(['gpt-5.2'])
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.model_mapping).toBeUndefined()
  })

  // 编辑时原样保留自定义代理端点，避免默认预设覆盖存储配置。
  it.each(['payg', 'coding'] as const)('preserves a MiniMax %s account and custom native endpoints', async (mode) => {
    const account = buildAccount()
    account.platform = 'minimax'
    account.credentials = {
      api_key: 'sk-minimax',
      account_mode: mode,
      api_protocol: 'adaptive',
      base_url: 'https://relay.example.com/v1',
      api_base_urls: {
        chat_completions: 'https://relay.example.com/v1',
        anthropic: 'https://relay.example.com/anthropic',
        responses: 'https://relay.example.com/responses'
      }
    }
    updateAccountMock.mockReset().mockResolvedValue(account)
    checkMixedChannelRiskMock.mockReset().mockResolvedValue({ has_risk: false })
    const wrapper = mountModal(account)
    expect(wrapper.text()).toContain('admin.accounts.cnProviders.accountMode.coding')
    expect(wrapper.find('[data-testid="upstream-usage-adapter"]').exists()).toBe(mode === 'payg')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials).toMatchObject(account.credentials)
  })

  it('preserves adaptive Kimi Responses endpoint on submit', async () => {
    const account = buildAccount()
    account.platform = 'kimi'
    account.credentials = {
      api_key: 'sk-kimi',
      account_mode: 'payg',
      api_protocol: 'adaptive',
      base_url: 'https://api.moonshot.cn/v1',
      api_base_urls: {
        chat_completions: 'https://api.moonshot.cn/v1',
        anthropic: 'https://api.moonshot.cn/anthropic',
        responses: 'https://api.moonshot.cn/v1'
      }
    }
    updateAccountMock.mockReset().mockResolvedValue(account)
    checkMixedChannelRiskMock.mockReset().mockResolvedValue({ has_risk: false })

    const wrapper = mountModal(account)
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials).toMatchObject({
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

  it('preserves adaptive GLM endpoints on submit', async () => {
    const account = buildAccount()
    account.platform = 'zhipu'
    account.credentials = {
      api_key: 'sk-glm',
      account_mode: 'coding',
      api_protocol: 'adaptive',
      base_url: 'https://open.bigmodel.cn/api/coding/paas/v4',
      api_base_urls: {
        chat_completions: 'https://open.bigmodel.cn/api/coding/paas/v4',
        anthropic: 'https://open.bigmodel.cn/api/anthropic'
      }
    }
    updateAccountMock.mockReset().mockResolvedValue(account)
    checkMixedChannelRiskMock.mockReset().mockResolvedValue({ has_risk: false })

    const wrapper = mountModal(account)
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials).toMatchObject({
      account_mode: 'coding',
      api_protocol: 'adaptive',
      base_url: 'https://open.bigmodel.cn/api/coding/paas/v4',
      api_base_urls: {
        chat_completions: 'https://open.bigmodel.cn/api/coding/paas/v4',
        anthropic: 'https://open.bigmodel.cn/api/anthropic'
      }
    })
  })

  it.each([
    ['explicit Chat Completions', 'chat_completions'],
    ['legacy missing protocol', undefined]
  ])('preserves a custom CN relay for %s accounts', async (_name, storedProtocol) => {
    const account = buildAccount()
    account.platform = 'zhipu'
    account.credentials = {
      api_key: 'sk-glm',
      account_mode: 'payg',
      base_url: 'https://relay.example.com/v1'
    }
    if (storedProtocol) {
      account.credentials.api_protocol = storedProtocol
    }
    updateAccountMock.mockReset().mockResolvedValue(account)
    checkMixedChannelRiskMock.mockReset().mockResolvedValue({ has_risk: false })

    const wrapper = mountModal(account)
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    const submittedCredentials = updateAccountMock.mock.calls[0]?.[1]?.credentials
    expect(submittedCredentials).toMatchObject({
      account_mode: 'payg',
      api_protocol: 'chat_completions',
      base_url: 'https://relay.example.com/v1'
    })
    expect(submittedCredentials).not.toHaveProperty('api_base_urls')
  })

  it('uses the legacy base_url when adaptive endpoints are missing', async () => {
    const account = buildAccount()
    account.platform = 'zhipu'
    account.credentials = {
      api_key: 'sk-glm',
      account_mode: 'payg',
      api_protocol: 'adaptive',
      base_url: 'https://relay.example.com/v1',
      api_base_urls: {
        chat_completions: '   '
      }
    }
    updateAccountMock.mockReset().mockResolvedValue(account)
    checkMixedChannelRiskMock.mockReset().mockResolvedValue({ has_risk: false })

    const wrapper = mountModal(account)
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials).toMatchObject({
      api_protocol: 'adaptive',
      base_url: 'https://relay.example.com/v1',
      api_base_urls: {
        chat_completions: 'https://relay.example.com/v1',
        anthropic: 'https://open.bigmodel.cn/api/anthropic'
      }
    })
  })

  it('carries a fixed Chat relay into Adaptive when the user switches protocols', async () => {
    const account = buildAccount()
    account.platform = 'zhipu'
    account.credentials = {
      api_key: 'sk-glm',
      account_mode: 'payg',
      api_protocol: 'chat_completions',
      base_url: 'https://relay.example.com/v1'
    }
    updateAccountMock.mockReset().mockResolvedValue(account)
    checkMixedChannelRiskMock.mockReset().mockResolvedValue({ has_risk: false })

    const wrapper = mountModal(account)
    const adaptiveButton = wrapper
      .findAll('button')
      .find(button => button.text().includes('admin.accounts.cnProviders.apiProtocol.adaptive'))
    expect(adaptiveButton).toBeDefined()
    await adaptiveButton!.trigger('click')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials).toMatchObject({
      api_protocol: 'adaptive',
      base_url: 'https://relay.example.com/v1',
      api_base_urls: {
        chat_completions: 'https://relay.example.com/v1'
      }
    })
  })

  it.each([
    {
      name: 'Anthropic',
      platform: 'zhipu',
      protocol: 'anthropic',
      baseUrl: 'https://relay.example.com/anthropic',
      expectedBaseUrl: 'https://open.bigmodel.cn/api/paas/v4',
      expectedProtocolUrls: {
        chat_completions: 'https://open.bigmodel.cn/api/paas/v4',
        anthropic: 'https://relay.example.com/anthropic'
      }
    },
    {
      name: 'Responses',
      platform: 'deepseek',
      protocol: 'responses',
      baseUrl: 'https://relay.example.com/responses',
      expectedBaseUrl: 'https://api.deepseek.com',
      expectedProtocolUrls: {
        chat_completions: 'https://api.deepseek.com',
        anthropic: 'https://api.deepseek.com/anthropic',
        responses: 'https://relay.example.com/responses'
      }
    }
  ])('keeps a fixed $name relay in its protocol slot when switching to Adaptive', async (testCase) => {
    const account = buildAccount()
    account.platform = testCase.platform
    account.credentials = {
      api_key: 'sk-cn',
      account_mode: 'payg',
      api_protocol: testCase.protocol,
      base_url: testCase.baseUrl
    }
    updateAccountMock.mockReset().mockResolvedValue(account)
    checkMixedChannelRiskMock.mockReset().mockResolvedValue({ has_risk: false })

    const wrapper = mountModal(account)
    const adaptiveButton = wrapper
      .findAll('button')
      .find(button => button.text().includes('admin.accounts.cnProviders.apiProtocol.adaptive'))
    expect(adaptiveButton).toBeDefined()
    await adaptiveButton!.trigger('click')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials).toMatchObject({
      api_protocol: 'adaptive',
      base_url: testCase.expectedBaseUrl,
      api_base_urls: testCase.expectedProtocolUrls
    })
  })

  it('preserves model mappings when editing the whitelist', async () => {
    const account = buildAccount()
    account.credentials = {
      ...account.credentials,
      model_whitelist: ['gpt-5.2'],
      model_mapping: {
        'gpt-latest': 'gpt-5.2'
      }
    }
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)
    const whitelistButton = wrapper
      .findAll('button')
      .find((button) => button.text().includes('admin.accounts.modelWhitelist'))
    expect(whitelistButton).toBeTruthy()

    await whitelistButton!.trigger('click')
    expect(wrapper.get('[data-testid="model-whitelist-value"]').text()).toBe('gpt-5.2')

    await wrapper.get('[data-testid="rewrite-to-snapshot"]').trigger('click')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.model_whitelist).toEqual(['gpt-5.2-2025-12-11'])
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.model_mapping).toEqual({
      'gpt-latest': 'gpt-5.2'
    })
  })

  it('submits independent OpenAI native V2 and legacy compact settings', async () => {
    const account = buildAccount()
    account.extra = {
      openai_compact_mode: 'force_on',
      openai_native_compaction_v2_mode: 'force_off'
    }
    account.credentials = {
      ...account.credentials,
      compact_model_mapping: {
        'gpt-5.4': 'gpt-5.4-openai-compact'
      }
    }
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.openai_compact_mode).toBe('force_on')
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.openai_native_compaction_v2_mode).toBe('force_off')
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.compact_model_mapping).toEqual({
      'gpt-5.4': 'gpt-5.4-openai-compact'
    })
  })

  it('does not render or resubmit the removed account-level long-context setting', async () => {
    const account = buildAccount()
    account.extra = {
      openai_long_context_billing_enabled: true,
      preserved: 'value'
    }
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)
    expect(wrapper.find('[data-testid="openai-long-context-billing-toggle"]').exists()).toBe(false)

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra).not.toHaveProperty('openai_long_context_billing_enabled')
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.preserved).toBe('value')
  })

  it('loads and clears the OAuth-only Codex namespace flatten toggle', async () => {
    const account = buildAccount()
    account.type = 'oauth'
    account.extra = { openai_responses_flatten_namespaces: true }
    updateAccountMock.mockReset().mockResolvedValue(account)
    checkMixedChannelRiskMock.mockReset().mockResolvedValue({ has_risk: false })

    const wrapper = mountModal(account)
    await wrapper.get('[data-testid="edit-openai-flatten-namespaces-toggle"]').trigger('click')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra).not.toHaveProperty(
      'openai_responses_flatten_namespaces'
    )
  })

  it('submits the Codex namespace flatten toggle when switched on', async () => {
    const account = buildAccount()
    account.type = 'oauth'
    updateAccountMock.mockReset().mockResolvedValue(account)
    checkMixedChannelRiskMock.mockReset().mockResolvedValue({ has_risk: false })

    const wrapper = mountModal(account)
    await wrapper.get('[data-testid="edit-openai-flatten-namespaces-toggle"]').trigger('click')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.openai_responses_flatten_namespaces).toBe(true)
  })

  it('writes the upstream request id header into extra only when it changes', async () => {
    const account = buildAccount()
    account.extra = { openai_compact_mode: 'force_on' }
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const untouched = mountModal(account)
    await untouched.get('form#edit-account-form').trigger('submit.prevent')
    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.upstream_request_id_header).toBeUndefined()

    updateAccountMock.mockClear()
    const wrapper = mountModal(account)
    await wrapper.get('[data-testid="upstream-request-id-header"]').setValue(' X-Oneapi-Request-Id ')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra).toMatchObject({
      openai_compact_mode: 'force_on',
      upstream_request_id_header: 'X-Oneapi-Request-Id'
    })
  })

  it('removes the upstream request id header from extra when cleared', async () => {
    const account = buildAccount()
    account.extra = { upstream_request_id_header: 'X-Request-ID' }
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)
    expect((wrapper.get('[data-testid="upstream-request-id-header"]').element as HTMLInputElement).value).toBe('X-Request-ID')
    await wrapper.get('[data-testid="upstream-request-id-header"]').setValue('')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra).toBeDefined()
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra).not.toHaveProperty('upstream_request_id_header')
  })

  it('hides the Codex namespace flatten toggle for non-OAuth OpenAI accounts', async () => {
    const account = buildAccount()
    const wrapper = mountModal(account)

    expect(wrapper.find('[data-testid="edit-openai-flatten-namespaces-toggle"]').exists()).toBe(false)
  })

  it('loads and submits Grok OAuth model mapping edits', async () => {
    const account = buildGrokOAuthAccount()
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)
    expect(wrapper.text()).toContain('Imagine Image')
    expect(wrapper.text()).toContain('Imagine Video')

    const inputWithValue = (value: string) => {
      const input = wrapper
        .findAll('input')
        .find((input) => (input.element as HTMLInputElement).value === value)
      expect(input).toBeTruthy()
      return input!
    }

    await inputWithValue('grok-latest').setValue('grok')
    await inputWithValue('grok-4.3').setValue('grok-build-0.1')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.model_mapping).toEqual({
      grok: 'grok-build-0.1'
    })
  })

  it('uses the official xAI base URL when a Grok API-key account omits base_url', async () => {
    const account = buildGrokAPIKeyAccount()
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)

    expect((wrapper.get('input[placeholder="https://api.x.ai/v1"]').element as HTMLInputElement).value)
      .toBe('https://api.x.ai/v1')

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.base_url).toBe('https://api.x.ai/v1')
  })

  it('only submits model mapping credentials when saving an OpenAI spark shadow account', async () => {
    authIsSimpleMode.value = false
    const account = buildOpenAISparkShadowAccount()
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)

    expect(wrapper.find('[data-testid="openai-plan-type-select"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="edit-codex-fingerprint-mode-select"]').exists()).toBe(false)

    await wrapper.get('[data-testid="set-shadow-group"]').trigger('click')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    const payload = updateAccountMock.mock.calls[0]?.[1]
    expect(payload?.group_ids).toEqual([7])
    expect(payload?.credentials).toEqual({
      model_mapping: {
        'gpt-5.3-codex-spark': 'gpt-5.3-codex-spark'
      },
      compact_model_mapping: {
        'gpt-5.3-codex-spark': 'gpt-5.3-codex-spark-compact'
      }
    })
  })

  it('loads and submits a manual plan type for a non-shadow OpenAI OAuth account', async () => {
    const account = buildOpenAIOAuthAccount()
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)
    const planTypeSelect = wrapper.get<HTMLSelectElement>('[data-testid="openai-plan-type-select"]')

    expect(planTypeSelect.element.value).toBe('chatgptpro')

    await planTypeSelect.setValue('free')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials).toMatchObject({
      email: 'oauth@example.com',
      plan_type: 'free',
      model_whitelist: ['gpt-5.4']
    })
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.model_mapping).toBeUndefined()
  })

  it('OpenAI OAuth 编辑白名单时提交独立 model_whitelist', async () => {
    const account = buildOpenAIOAuthAccount()
    account.credentials = {
      ...account.credentials,
      model_mapping: {
        'codex-alias': 'gpt-5.4'
      },
      model_whitelist: ['gpt-5.4']
    }
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)
    const whitelistButton = wrapper
      .findAll('button')
      .find((button) => button.text().includes('admin.accounts.modelWhitelist'))
    expect(whitelistButton).toBeTruthy()

    await whitelistButton!.trigger('click')
    expect(wrapper.get('[data-testid="model-whitelist-value"]').text()).toBe('gpt-5.4')
    await wrapper.get('[data-testid="rewrite-to-snapshot"]').trigger('click')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.model_mapping).toEqual({
      'codex-alias': 'gpt-5.4'
    })
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.model_whitelist).toEqual([
      'gpt-5.2-2025-12-11'
    ])
  })

  it('OpenAI OAuth 在独立白名单格式中回填自映射规则', async () => {
    const account = buildOpenAIOAuthAccount()
    account.credentials = {
      ...account.credentials,
      model_mapping: {
        'gpt-5.6-sol': 'gpt-5.6-sol'
      },
      model_whitelist: []
    }
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)
    const mappingButton = wrapper
      .findAll('button')
      .find((button) => button.text().includes('admin.accounts.modelMapping'))
    expect(mappingButton).toBeTruthy()

    await mappingButton!.trigger('click')

    const requestInput = wrapper
      .findAll('input')
      .find((input) => input.attributes('placeholder') === 'admin.accounts.requestModel')
    const targetInput = wrapper
      .findAll('input')
      .find((input) => input.attributes('placeholder') === 'admin.accounts.actualModel')
    expect(requestInput).toBeTruthy()
    expect(targetInput).toBeTruthy()
    expect((requestInput!.element as HTMLInputElement).value).toBe('gpt-5.6-sol')
    expect((targetInput!.element as HTMLInputElement).value).toBe('gpt-5.6-sol')

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.model_mapping).toEqual({
      'gpt-5.6-sol': 'gpt-5.6-sol'
    })
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.model_whitelist).toEqual([])
  })

  it('loads and submits the Codex fingerprint mode for OpenAI OAuth accounts', async () => {
    const account = buildOpenAIOAuthAccount()
    account.extra = { codex_fingerprint_mode: 'device' }
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)
    const modeSelect = wrapper.get<HTMLSelectElement>(
      '[data-testid="edit-codex-fingerprint-mode-select"]'
    )

    expect(modeSelect.element.value).toBe('device')
    await modeSelect.setValue('full')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.codex_fingerprint_mode).toBe('full')
  })

  it('does not show the plan type override for OpenAI API-key accounts', () => {
    const wrapper = mountModal(buildAccount())

    expect(wrapper.find('[data-testid="openai-plan-type-select"]').exists()).toBe(false)
  })

  it('renders the account scheduling threshold override as a switch', () => {
    const wrapper = mountModal(buildAccount())

    expect(wrapper.get('[data-testid="account-scheduling-threshold-override-enabled"]').attributes('role')).toBe('switch')
  })

  // 关闭开关时删除显式 opt-in，并保留其他账号配置。
  it('hydrates and disables image URL backfill independently', async () => {
    const account = buildAccount()
    account.extra = { images_url_to_b64_json: true, retained: 'value' }
    updateAccountMock.mockReset().mockResolvedValue(account)
    checkMixedChannelRiskMock.mockReset().mockResolvedValue({ has_risk: false })
    const wrapper = mountModal(account)
    const toggle = wrapper.get('[data-testid="edit-openai-images-url-to-b64-json"]')
    expect(toggle.attributes('aria-checked')).toBe('true')
    await toggle.trigger('click')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    const extra = updateAccountMock.mock.calls[0]?.[1]?.extra
    expect(extra).not.toHaveProperty('images_url_to_b64_json')
    expect(extra.retained).toBe('value')
  })

  it('submits OpenAI APIKey text route mode and keeps probe status read-only', async () => {
    const account = buildAccount()
    account.extra = {
      openai_text_route_mode: 'force_chat_completions',
      openai_responses_probe_status: 'unsupported',
      openai_responses_continuation_supported: true,
      images_url_to_b64_json: true
    }
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)

    expect(wrapper.get('[data-testid="edit-openai-continuation-supported"]').attributes('role')).toBe('switch')
    await wrapper.get('[data-testid="openai-text-route-mode-select"]').setValue('force_responses')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.openai_text_route_mode).toBe('force_responses')
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.openai_responses_probe_status).toBe('unsupported')
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.openai_responses_continuation_supported).toBe(true)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.images_url_to_b64_json).toBe(true)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra).not.toHaveProperty('openai_responses_mode')
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra).not.toHaveProperty('openai_responses_supported')
  })

  it('does not automatically enable upstream probing for an existing account', () => {
    const wrapper = mountModal(buildAccount())

    expect(wrapper.get('[data-testid="upstream-billing-auto-probe"]').attributes('aria-checked')).toBe('false')
  })

  it('hydrates legacy OpenAI text protocol fields and submits only the new shape', async () => {
    const account = buildAccount()
    account.extra = {
      openai_responses_mode: 'force_chat_completions',
      openai_responses_supported: true
    }
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)

    const routeSelect = wrapper.get<HTMLSelectElement>('[data-testid="openai-text-route-mode-select"]')
    expect(routeSelect.element.value).toBe('force_chat_completions')
    expect(wrapper.get('[data-testid="openai-responses-probe-status"]').text()).toContain('Supported')

    await routeSelect.setValue('preserve_client_protocol')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.openai_text_route_mode).toBe('preserve_client_protocol')
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.openai_responses_probe_status).toBe('supported')
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.openai_responses_continuation_supported).toBe(false)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra).not.toHaveProperty('openai_responses_mode')
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra).not.toHaveProperty('openai_responses_supported')
  })

  it('submits OpenAI APIKey endpoint capabilities from credentials', async () => {
    const account = buildAccount()
    account.credentials.openai_workload_capabilities = ['text_generation']
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)

    expect(wrapper.findAll('input[type="checkbox"]').some((input) => (input.element as HTMLInputElement).checked)).toBe(true)

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.openai_workload_capabilities).toEqual([
      'text_generation'
    ])
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials).not.toHaveProperty('openai_capabilities')
  })

	it('submits OpenAI quota auto-pause thresholds in extra', async () => {
	  const account = buildAccount()
	  account.extra = {
		auto_pause_5h_threshold: 0.9,
		auto_pause_7d_threshold: 0.8
	  }
	  updateAccountMock.mockReset()
	  checkMixedChannelRiskMock.mockReset()
	  checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
	  updateAccountMock.mockResolvedValue(account)

	  const wrapper = mountModal(account)

	  await wrapper.get('[data-testid="auto-pause-5h-threshold"]').setValue('95')
	  await wrapper.get('[data-testid="auto-pause-7d-threshold"]').setValue('96')
	  await wrapper.get('form#edit-account-form').trigger('submit.prevent')

	  expect(updateAccountMock).toHaveBeenCalledTimes(1)
	  expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.auto_pause_5h_threshold).toBe(0.95)
	  expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.auto_pause_7d_threshold).toBe(0.96)
	})

	it('submits OpenAI quota auto-pause disable flag in extra', async () => {
	  // 切换账号级禁用标记时必须持久化为 auto_pause_5h_disabled，
	  // 这样即使配置了全局默认阈值，管理员也能让单个账号豁免自动暂停；
	  // 否则阈值留空会静默回退到全局默认值。
	  const account = buildAccount()
	  updateAccountMock.mockReset()
	  checkMixedChannelRiskMock.mockReset()
	  checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
	  updateAccountMock.mockResolvedValue(account)

	  const wrapper = mountModal(account)

	  await wrapper.get('[data-testid="auto-pause-5h-disabled"]').trigger('click')
	  await wrapper.get('form#edit-account-form').trigger('submit.prevent')

	  expect(updateAccountMock).toHaveBeenCalledTimes(1)
	  expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.auto_pause_5h_disabled).toBe(true)
	  expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.auto_pause_7d_disabled).toBeUndefined()
	})

  it('preserves an explicitly empty OpenAI workload capability set', async () => {
    const account = buildAccount()
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)

    const textCheckbox = wrapper.get<HTMLInputElement>(
      '[data-testid="openai-workload-capability-text_generation"]'
    )
    const embeddingsCheckbox = wrapper.get<HTMLInputElement>(
      '[data-testid="openai-workload-capability-embeddings"]'
    )

    expect(textCheckbox.element.checked).toBe(true)
    expect(embeddingsCheckbox.element.checked).toBe(true)

    await embeddingsCheckbox.setValue(false)
    await textCheckbox.setValue(false)

    expect(textCheckbox.element.checked).toBe(false)
    expect(embeddingsCheckbox.element.checked).toBe(false)

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.openai_workload_capabilities).toEqual([])
  })

  it('normalizes legacy workload fields without coupling them to text protocol routing', async () => {
    const account = buildAccount()
    account.credentials.openai_capabilities = ['embeddings']
    account.extra = {
      openai_responses_mode: 'force_responses',
      openai_responses_supported: true
    }
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)

    const routeModeSelect = wrapper.get<HTMLSelectElement>(
      '[data-testid="openai-text-route-mode-select"]'
    )

    expect(routeModeSelect.element.disabled).toBe(false)
    expect(routeModeSelect.element.value).toBe('force_responses')

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.openai_workload_capabilities).toEqual([
      'embeddings'
    ])
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials).not.toHaveProperty('openai_capabilities')
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.openai_text_route_mode).toBe('force_responses')
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.openai_responses_probe_status).toBe('supported')
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra).not.toHaveProperty('openai_responses_mode')
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra).not.toHaveProperty('openai_responses_supported')
  })

  it.each(['openai_workload_capabilities', 'openai_capabilities'])('保留 %s 中的 Seedance 视频能力', async (field) => {
    const account = buildAccount()
    account.credentials[field] = ['text_generation', 'seedance']
    updateAccountMock.mockReset().mockResolvedValue(account)
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    const wrapper = mountModal(account)
    expect(wrapper.get<HTMLInputElement>('[data-testid="openai-workload-capability-seedance"]').element.checked).toBe(true)
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.openai_workload_capabilities)
      .toEqual(['text_generation', 'seedance'])
  })

  it('submits Codex image tool force-inject mode as bridge override', async () => {
    const account = buildAccount()
    account.extra = {
      codex_image_generation_bridge: false,
      codex_image_generation_bridge_enabled: true
    }
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)

    expect(wrapper.text()).toContain('admin.accounts.openai.codexImageTool')
    expect(wrapper.text()).toContain('admin.accounts.openai.codexImageToolDesc')
    expect(wrapper.text()).toContain('admin.accounts.openai.codexImageToolEnabledDesc')

    await wrapper.get('button[data-testid="codex-image-tool-enabled"]').trigger('click')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.codex_image_generation_bridge).toBe(true)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra).not.toHaveProperty('codex_image_generation_bridge_enabled')
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra).not.toHaveProperty('codex_image_generation_explicit_tool_policy')
  })

  it('submits Codex image tool no-injection mode without strip policy', async () => {
    const account = buildAccount()
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)

    await wrapper.get('button[data-testid="codex-image-tool-disabled"]').trigger('click')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.codex_image_generation_bridge).toBe(false)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra).not.toHaveProperty('codex_image_generation_explicit_tool_policy')
  })

  it('submits Codex image tool block mode as strip policy and clears bridge override', async () => {
    const account = buildAccount()
    account.extra = {
      codex_image_generation_bridge: true
    }
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)

    expect(wrapper.text()).toContain('admin.accounts.openai.codexImageToolBlock')
    expect(wrapper.text()).toContain('admin.accounts.openai.codexImageToolBlockDesc')

    await wrapper.get('button[data-testid="codex-image-tool-block"]').trigger('click')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.codex_image_generation_explicit_tool_policy).toBe('strip')
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra).not.toHaveProperty('codex_image_generation_bridge')
  })

  it('loads strip policy as block mode and clears both keys when reset to inherit', async () => {
    const account = buildAccount()
    account.extra = {
      codex_image_generation_explicit_tool_policy: 'strip'
    }
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)

    await wrapper.get('button[data-testid="codex-image-tool-inherit"]').trigger('click')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra).not.toHaveProperty('codex_image_generation_explicit_tool_policy')
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra).not.toHaveProperty('codex_image_generation_bridge')
  })

  it('loads and submits OpenAI OAuth TLS fingerprint settings', async () => {
    const account = buildAccount()
    account.type = 'oauth'
    account.name = 'OpenAI OAuth'
    account.credentials = {
      access_token: 'oauth-token',
      chatgpt_account_id: 'chatgpt-acc'
    }
    account.extra = {
      enable_tls_fingerprint: true,
      tls_fingerprint_profile_id: -1
    }
    account.enable_tls_fingerprint = true
    account.tls_fingerprint_profile_id = -1
    listTLSProfilesMock.mockResolvedValue([{ id: 7, name: 'Profile 7' }])
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)
    await flushPromises()

    expect(wrapper.find('[data-testid="edit-openai-tls-fingerprint-profile"]').exists()).toBe(true)
    const profileSelect = wrapper.get('[data-testid="edit-openai-tls-fingerprint-profile"]')
    expect((profileSelect.element as HTMLSelectElement).value).toBe('-1')

    await profileSelect.setValue('7')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.enable_tls_fingerprint).toBe(true)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.tls_fingerprint_profile_id).toBe(7)
  })

  it('loads and submits Qoder COSY model mappings', async () => {
    const account = buildQoderAccount()
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.model_mapping).toEqual({
      'claude-opus-4-6': 'ultimate',
      auto: 'auto'
    })
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.model_whitelist).toEqual([])
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.security_oauth_token).toBe('redacted')
  })

  it('switches Qoder site without deleting credentials or model mappings', async () => {
    const account = buildQoderAccount()
    updateAccountMock.mockResolvedValue(account)
    const wrapper = mountModal(account)

    await wrapper.get('[data-testid="edit-qoder-site-cn"]').trigger('click')
    expect(wrapper.text()).toContain('admin.accounts.qoder.site.changeWarning')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    const credentials = updateAccountMock.mock.calls[0]?.[1]?.credentials
    expect(credentials.site).toBe('cn')
    expect(credentials.refresh_mode).toBe('cosy')
    expect(credentials.security_oauth_token).toBe('redacted')
    expect(credentials.model_mapping).toEqual({
      'claude-opus-4-6': 'ultimate',
      auto: 'auto'
    })
  })

  it('does not persist generated Qoder model mappings on unrelated edits', async () => {
    const account = buildQoderAccount()
    delete account.credentials.model_mapping
    delete account.credentials.model_whitelist
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.model_mapping).toBeUndefined()
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.model_whitelist).toBeUndefined()
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.security_oauth_token).toBe('redacted')
  })

  it('does not persist generated Qoder model mappings after only viewing the mapping tab', async () => {
    const account = buildQoderAccount()
    delete account.credentials.model_mapping
    delete account.credentials.model_whitelist
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)
    const mappingButton = wrapper
      .findAll('button')
      .find((button) => button.text().includes('admin.accounts.modelMapping'))
    expect(mappingButton).toBeTruthy()

    await mappingButton!.trigger('click')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.model_mapping).toBeUndefined()
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.model_whitelist).toBeUndefined()
  })

  it('persists Qoder model_mapping after explicit mapping edit', async () => {
    const account = buildQoderAccount()
    delete account.credentials.model_mapping
    delete account.credentials.model_whitelist
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)

    const addMappingButton = wrapper.findAll('button').find(button => button.text().includes('admin.accounts.addMapping'))
    expect(addMappingButton).toBeTruthy()
    await addMappingButton!.trigger('click')

    const requestInput = wrapper.findAll('input').find(input => input.attributes('placeholder') === 'admin.accounts.requestModel')
    const targetInput = wrapper.findAll('input').find(input => input.attributes('placeholder') === 'admin.accounts.actualModel')
    expect(requestInput).toBeTruthy()
    expect(targetInput).toBeTruthy()
    await requestInput!.setValue('glm-5.2')
    await targetInput!.setValue('gm51model')

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.model_mapping).toEqual({ 'glm-5.2': 'gm51model' })
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.model_whitelist).toEqual([])
  })

  it('loads and submits Qoder COSY TLS fingerprint settings', async () => {
    const account = buildQoderAccount()
    account.extra = {
      enable_tls_fingerprint: true,
      tls_fingerprint_profile_id: -1,
      tls_fingerprint_router_id: 9
    }
    listTLSProfilesMock.mockResolvedValue([{ id: 7, name: 'Profile 7' }])
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)
    await flushPromises()

    expect(wrapper.find('[data-testid="edit-openai-tls-fingerprint-profile"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="edit-openai-tls-fingerprint-router"]').exists()).toBe(false)
    const profileSelect = wrapper.get('[data-testid="edit-openai-tls-fingerprint-profile"]')
    expect((profileSelect.element as HTMLSelectElement).value).toBe('-1')

    await profileSelect.setValue('7')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.enable_tls_fingerprint).toBe(true)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra?.tls_fingerprint_profile_id).toBe(7)
    expect(updateAccountMock.mock.calls[0]?.[1]?.extra).not.toHaveProperty('tls_fingerprint_router_id')
  })

  it('allows saving apikey account when backend redacted api_key but credentials_status reports it exists', async () => {
    // 新前端 + 新后端：响应已脱敏，credentials 里没有 api_key，credentials_status.has_api_key=true。
    const account = buildAccount()
    account.credentials = {
      base_url: 'https://api.openai.com',
      model_mapping: { 'gpt-5.2': 'gpt-5.2' }
    }
    account.credentials_status = { has_api_key: true }
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    // 用户未输入新 key 时，payload 不带 api_key，由后端合并保留旧值。
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials).not.toHaveProperty('api_key')
  })

  it('updates a Gemini API Key to a third-party provider and clears its tier', async () => {
    const account = {
      ...buildAccount(),
      platform: 'gemini',
      credentials: {
        api_key: 'AIza-test',
        base_url: 'https://generativelanguage.googleapis.com',
        tier_id: 'aistudio_free'
      }
    }
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)
    await flushPromises()

    expect(wrapper.find('[data-testid="edit-gemini-tier"]').exists()).toBe(true)
    await wrapper.get<HTMLSelectElement>('[data-testid="edit-gemini-provider-type"]').setValue('third_party')
    expect(wrapper.find('[data-testid="edit-gemini-tier"]').exists()).toBe(false)

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(updateAccountMock).not.toHaveBeenCalled()

    await wrapper.get<HTMLInputElement>('[data-testid="edit-account-base-url"]').setValue('https://provider.example.test')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials).toMatchObject({
      provider_type: 'third_party',
      base_url: 'https://provider.example.test'
    })
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials).not.toHaveProperty('tier_id')
  })

  it('treats historical Gemini API Key accounts as official when switching back from a third-party provider', async () => {
    const account = {
      ...buildAccount(),
      platform: 'gemini',
      credentials: {
        api_key: 'provider-key',
        base_url: 'https://provider.example.test'
      }
    }
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)
    await flushPromises()

    const providerType = wrapper.get<HTMLSelectElement>('[data-testid="edit-gemini-provider-type"]')
    expect(providerType.element.value).toBe('official')
    await providerType.setValue('third_party')
    await providerType.setValue('official')
    await wrapper.get<HTMLSelectElement>('[data-testid="edit-gemini-tier-select"]').setValue('aistudio_paid')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials).toMatchObject({
      provider_type: 'official',
      tier_id: 'aistudio_paid'
    })
  })

  it('allows saving apikey account against legacy backend without credentials_status', async () => {
    // 新前端 + 旧后端：credentials_status 缺失，但 credentials.api_key 仍是明文，应允许保存。
    const account = buildAccount()
    // 显式确保没有 credentials_status。
    expect(account.credentials_status).toBeUndefined()
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    // 旧后端响应未脱敏，原 api_key 会随 currentCredentials 一起传回去。
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.api_key).toBe('sk-test')
  })

  it('blocks apikey save when neither credentials_status nor legacy api_key indicates existence', async () => {
    const account = buildAccount()
    account.credentials = {
      base_url: 'https://api.openai.com'
    }
    // 既没有 credentials_status 也没有旧的 api_key。
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })

    const wrapper = mountModal(account)

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).not.toHaveBeenCalled()
  })

  it('allows saving Vertex SA account when backend redacted service_account_json but credentials_status reports it exists', async () => {
    // 新前端 + 新后端：响应已脱敏，credentials 里没有 service_account_json，credentials_status.has_service_account_json=true。
    const account = buildVertexAccount()
    account.credentials = {
      project_id: 'demo-project',
      client_email: 'sa@example.iam.gserviceaccount.com',
      location: 'us-central1',
      tier_id: 'vertex'
    }
    account.credentials_status = { has_service_account_json: true }
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.project_id).toBe('demo-project')
  })

  it('allows saving Vertex SA account against legacy backend without credentials_status', async () => {
    // 新前端 + 旧后端：credentials_status 缺失，但 credentials.service_account_json 仍是明文，应允许保存。
    const account = buildVertexAccount()
    expect(account.credentials_status).toBeUndefined()
    expect(account.credentials.service_account_json).toBeTruthy()
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
  })

  it('shows quota limit card for Vertex SA account and keeps quota limits on save', async () => {
    const account = buildVertexAccount()
    account.extra = { quota_limit: 200, quota_daily_limit: 20, quota_used: 35.5 }
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)
    expect(wrapper.findComponent({ name: 'QuotaLimitCard' }).exists()).toBe(true)

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    const extra = updateAccountMock.mock.calls[0]?.[1]?.extra
    expect(extra?.quota_limit).toBe(200)
    expect(extra?.quota_daily_limit).toBe(20)
    expect(extra?.quota_weekly_limit).toBeUndefined()
  })

  it('blocks Vertex SA save when neither credentials_status nor legacy json indicates existence', async () => {
    const account = buildVertexAccount()
    account.credentials = {
      project_id: 'demo-project',
      client_email: 'sa@example.iam.gserviceaccount.com',
      location: 'us-central1',
      tier_id: 'vertex'
    }
    // 既没有 credentials_status 也没有旧的 service_account_json。
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })

    const wrapper = mountModal(account)

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).not.toHaveBeenCalled()
  })
})

describe('EditAccountModal gemini explicit cache upstream switch', () => {
  function buildGeminiApiKeyAccount(credentials: Record<string, unknown>) {
    return {
      id: 21,
      name: 'Gemini upstream gateway',
      notes: '',
      platform: 'gemini',
      type: 'apikey',
      credentials: { api_key: 'sk-upstream', provider_type: credentials.base_url === 'https://generativelanguage.googleapis.com' ? 'official' : 'third_party', ...credentials },
      credentials_status: { has_api_key: true },
      extra: {},
      proxy_id: null,
      concurrency: 1,
      priority: 1,
      rate_multiplier: 1,
      status: 'active',
      group_ids: [],
      expires_at: null,
      auto_pause_on_expired: false
    } as any
  }

  beforeEach(() => {
    authIsSimpleMode.value = true
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset().mockResolvedValue({ has_risk: false })
  })

  it('hides the switch for the official AI Studio address', () => {
    const wrapper = mountModal(buildGeminiApiKeyAccount({ base_url: 'https://generativelanguage.googleapis.com' }))
    expect(wrapper.find('[data-testid="explicit-cache-upstream-section"]').exists()).toBe(false)
  })

  it('loads and saves the switch and ttl limit for a custom upstream', async () => {
    const account = buildGeminiApiKeyAccount({
      base_url: 'https://upstream.example.com',
      explicit_cache_upstream: true,
      explicit_cache_upstream_max_ttl_seconds: 1800
    })
    updateAccountMock.mockResolvedValue(account)
    const wrapper = mountModal(account)

    expect(wrapper.find('[data-testid="explicit-cache-upstream-section"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="explicit-cache-upstream-toggle"]').attributes('aria-checked')).toBe('true')
    const ttlInput = wrapper.get('[data-testid="explicit-cache-upstream-max-ttl"]')
    expect((ttlInput.element as HTMLInputElement).value).toBe('1800')

    await ttlInput.setValue('3600')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials).toMatchObject({
      explicit_cache_upstream: true,
      explicit_cache_upstream_max_ttl_seconds: 3600
    })
  })

  it('removes both fields when the switch is turned off', async () => {
    const account = buildGeminiApiKeyAccount({
      base_url: 'https://upstream.example.com',
      explicit_cache_upstream: true,
      explicit_cache_upstream_max_ttl_seconds: 1800
    })
    updateAccountMock.mockResolvedValue(account)
    const wrapper = mountModal(account)

    await wrapper.get('[data-testid="explicit-cache-upstream-toggle"]').trigger('click')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')
    const credentials = updateAccountMock.mock.calls[0]?.[1]?.credentials
    expect(credentials).not.toHaveProperty('explicit_cache_upstream')
    expect(credentials).not.toHaveProperty('explicit_cache_upstream_max_ttl_seconds')
  })
})

describe('EditAccountModal temp-unschedulable rule scope', () => {
  function buildAccountWithTempUnschedRules(rules: Array<Record<string, unknown>>) {
    const account = buildAccount()
    return {
      ...account,
      credentials: {
        ...account.credentials,
        temp_unschedulable_enabled: true,
        temp_unschedulable_rules: rules
      }
    } as any
  }

  const checkedScopes = (wrapper: ReturnType<typeof mountModal>) =>
    wrapper
      .findAll('[data-testid^="temp-unsched-scope-"][aria-checked="true"]')
      .map((radio) => radio.attributes('data-testid'))

  const savedRules = () =>
    updateAccountMock.mock.calls[0]?.[1]?.credentials?.temp_unschedulable_rules

  beforeEach(() => {
    authIsSimpleMode.value = true
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset().mockResolvedValue({ has_risk: false })
  })

  it('shows rules without scope the way the backend treats them and keeps that on save', async () => {
    const account = buildAccountWithTempUnschedRules([
      { error_code: 401, keywords: ['unauthorized'], duration_minutes: 10 },
      { error_code: 503, keywords: ['unavailable'], duration_minutes: 30 }
    ])
    updateAccountMock.mockResolvedValue(account)
    const wrapper = mountModal(account)

    expect(checkedScopes(wrapper)).toEqual(['temp-unsched-scope-account', 'temp-unsched-scope-model'])

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(savedRules().map((rule: { scope: string }) => rule.scope)).toEqual(['account', 'model'])
    wrapper.unmount()
  })

  it('respects an explicit scope and saves the card the operator picks', async () => {
    const account = buildAccountWithTempUnschedRules([
      { error_code: 401, keywords: ['unauthorized'], duration_minutes: 10, scope: 'model' },
      { error_code: 503, keywords: ['unavailable'], duration_minutes: 30, scope: ' Account ' }
    ])
    updateAccountMock.mockResolvedValue(account)
    const wrapper = mountModal(account)

    expect(checkedScopes(wrapper)).toEqual(['temp-unsched-scope-model', 'temp-unsched-scope-account'])

    await wrapper.findAll('[data-testid="temp-unsched-scope-model"]')[1].trigger('click')
    expect(checkedScopes(wrapper)).toEqual(['temp-unsched-scope-model', 'temp-unsched-scope-model'])

    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(savedRules().map((rule: { scope: string }) => rule.scope)).toEqual(['model', 'model'])
    wrapper.unmount()
  })

  it('defaults a newly added rule to model scope', async () => {
    const wrapper = mountModal(buildAccountWithTempUnschedRules([]))

    const addRule = wrapper
      .findAll('button')
      .find((button) => button.text().includes('admin.accounts.tempUnschedulable.addRule'))
    await addRule!.trigger('click')

    expect(checkedScopes(wrapper)).toEqual(['temp-unsched-scope-model'])
    wrapper.unmount()
  })
})

describe('Vertex API Key 编辑回归', () => {
  it('keeps the redacted Vertex API key when saving without entering a new one', async () => {
    const account = buildVertexAccount()
    account.credentials = {
      auth_mode: 'apikey',
      project_id: 'demo-project',
      location: 'us-central1',
      tier_id: 'vertex'
    }
    account.credentials_status = { has_api_key: true }
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)
    expect(wrapper.find('[data-testid="edit-vertex-api-key-input"]').exists()).toBe(true)
    await wrapper.get('[data-testid="edit-vertex-api-key-project-id-input"]').setValue('')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    const credentials = updateAccountMock.mock.calls[0]?.[1]?.credentials
    expect(credentials).toMatchObject({ auth_mode: 'apikey', location: 'us-central1', tier_id: 'vertex' })
    expect(credentials).not.toHaveProperty('api_key')
    expect(credentials).not.toHaveProperty('project_id')
  })

  it('submits a rotated Vertex API key', async () => {
    const account = buildVertexAccount()
    account.credentials = { auth_mode: 'apikey', location: 'global', tier_id: 'vertex' }
    account.credentials_status = { has_api_key: true }
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })
    updateAccountMock.mockResolvedValue(account)

    const wrapper = mountModal(account)
    await wrapper.get('[data-testid="edit-vertex-api-key-input"]').setValue(' rotated-key ')
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).toHaveBeenCalledTimes(1)
    expect(updateAccountMock.mock.calls[0]?.[1]?.credentials?.api_key).toBe('rotated-key')
  })

  it('blocks Vertex API key save when no key exists and none is entered', async () => {
    const account = buildVertexAccount()
    account.credentials = { auth_mode: 'apikey', location: 'global', tier_id: 'vertex' }
    updateAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    checkMixedChannelRiskMock.mockResolvedValue({ has_risk: false })

    const wrapper = mountModal(account)
    await wrapper.get('form#edit-account-form').trigger('submit.prevent')

    expect(updateAccountMock).not.toHaveBeenCalled()
  })

})
