import { describe, expect, it, vi, beforeEach } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import AccountUsageCell from '../AccountUsageCell.vue'
import OpenAIQuotaResetCell from '../OpenAIQuotaResetCell.vue'
import type { OpenAIQuotaResetResult } from '@/api/admin/accounts'
import type { Account, AccountUsageInfo, UpstreamUsageQueryResult } from '@/types'

const { getUsage } = vi.hoisted(() => ({
  getUsage: vi.fn()
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    accounts: {
      getUsage
    }
  }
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

function makeAccount(overrides: Partial<Account>): Account {
  return {
    id: 1,
    name: 'account',
    platform: 'antigravity',
    type: 'oauth',
    proxy_id: null,
    concurrency: 1,
    priority: 1,
    status: 'active',
    error_message: null,
    last_used_at: null,
    expires_at: null,
    auto_pause_on_expired: true,
    created_at: '2026-03-15T00:00:00Z',
    updated_at: '2026-03-15T00:00:00Z',
    schedulable: true,
    rate_limited_at: null,
    rate_limit_reset_at: null,
    overload_until: null,
    temp_unschedulable_until: null,
    temp_unschedulable_reason: null,
    session_window_start: null,
    session_window_end: null,
    session_window_status: null,
    ...overrides,
  }
}

describe('AccountUsageCell', () => {
  it('shows small nonzero Antigravity quota usage', async () => {
    getUsage.mockResolvedValue({
      antigravity_quota: {
        'claude-sonnet-4-5': { utilization: 0.021136, reset_time: '2026-10-21T01:00:00Z' }
      }
    })
    const wrapper = mount(AccountUsageCell, {
      props: { account: makeAccount({ id: 6401 }) },
      global: { stubs: { AccountQuotaInfo: true } }
    })
    await flushPromises()
    expect(wrapper.text()).toContain('0.02%')
    wrapper.unmount()
  })

  it.each([
    ['anthropic', 'oauth'], ['anthropic', 'setup-token'], ['gemini', 'oauth']
  ] as const)('refreshes %s %s snapshots without forcing upstream reads and reuses the new cache', async (platform, type) => {
    const account = makeAccount({ id: 98200 + (platform === 'gemini' ? 10 : 0) + (type === 'oauth' ? 1 : 2), platform, type, extra: {} })
    getUsage.mockResolvedValue({ five_hour: { utilization: 21 }, seven_day: { utilization: 31 }, gemini_shared_daily: { utilization: 31 } })
    const wrapper = mount(AccountUsageCell, { props: { account } })
    await flushPromises()
    expect(getUsage).toHaveBeenCalledTimes(1)
    getUsage.mockResolvedValue({ five_hour: { utilization: 44 }, seven_day: { utilization: 54 }, gemini_shared_daily: { utilization: 54 } })
    const next = { ...account, last_used_at: platform === 'gemini' ? '2026-11-16T10:00:00Z' : null, extra: { passive_usage_7d_utilization: 0.54 } }
    await wrapper.setProps({ account: next })
    await flushPromises()
    expect(getUsage).toHaveBeenCalledTimes(2)
    expect(getUsage).toHaveBeenLastCalledWith(...(platform === 'anthropic' ? [account.id, 'passive'] : [account.id]))
    expect(wrapper.text()).toContain('54')
    await wrapper.setProps({ account: { ...next, updated_at: 'unrelated', current_concurrency: 3 } })
    await flushPromises()
    expect(getUsage).toHaveBeenCalledTimes(2)
    wrapper.unmount()
  })

  it('refetches Gemini usage when the account quota tier changes', async () => {
    const account = makeAccount({ id: 98210, platform: 'gemini', type: 'oauth', credentials: { oauth_type: 'google_one', tier_id: 'google_ai_pro' } })
    getUsage.mockResolvedValue({ gemini_shared_daily: { utilization: 31 } })
    const wrapper = mount(AccountUsageCell, { props: { account } })
    await flushPromises()
    expect(getUsage).toHaveBeenCalledTimes(1)
    expect(getUsage).toHaveBeenLastCalledWith(account.id)
    await wrapper.setProps({ account: { ...account, credentials: { ...account.credentials, tier_id: 'google_ai_ultra' } } })
    await flushPromises()
    expect(getUsage).toHaveBeenCalledTimes(2)
    expect(getUsage).toHaveBeenLastCalledWith(account.id)
    wrapper.unmount()
  })

  it.each([false, true])('keeps Gemini API key usage manual when switching from a relay to the official URL (batch %s)', async (batch) => {
    const requestBatchedUsage = vi.fn()
    const relayAccount = (baseUrl: string) => makeAccount({
      id: 98220,
      platform: 'gemini',
      type: 'apikey',
      credentials: { base_url: baseUrl, tier_id: 'aistudio_free' }
    })
    const wrapper = mount(AccountUsageCell, {
      props: { account: relayAccount('https://relay.example'), ...(batch ? { requestBatchedUsage } : {}) }
    })
    const calls = () => (batch ? requestBatchedUsage.mock.calls.length : getUsage.mock.calls.length)
    await flushPromises()
    const before = calls()
    await wrapper.setProps({ account: relayAccount('https://generativelanguage.googleapis.com') })
    await flushPromises()
    // API Key 只允许按需查询上游用量，定时刷新只属于 OAuth 账号。
    expect(calls() - before).toBe(0)
    wrapper.unmount()
  })

  it.each([false, true])('sends no usage request when one relay Gemini base_url becomes another (batch %s)', async (batch) => {
    const requestBatchedUsage = vi.fn()
    const relayAccount = (baseUrl: string) => makeAccount({
      id: 98230,
      platform: 'gemini',
      type: 'apikey',
      credentials: { base_url: baseUrl, tier_id: 'aistudio_free' }
    })
    const wrapper = mount(AccountUsageCell, {
      props: { account: relayAccount('https://relay.example'), ...(batch ? { requestBatchedUsage } : {}) }
    })
    const calls = () => (batch ? requestBatchedUsage.mock.calls.length : getUsage.mock.calls.length)
    await flushPromises()
    const before = calls()
    await wrapper.setProps({ account: relayAccount('https://relay2.example') })
    await flushPromises()
    expect(calls()).toBe(before)
    wrapper.unmount()
  })

  it.each(['anthropic', 'gemini', 'openai'] as const)('asks the desktop batch manager to refresh %s without force', async (platform) => {
    const account = makeAccount({ id: 98301, platform, type: 'oauth', extra: {} })
    const requestBatchedUsage = vi.fn()
    const wrapper = mount(AccountUsageCell, { props: { account, requestBatchedUsage } })
    await flushPromises()
    requestBatchedUsage.mockClear()
    await wrapper.setProps({ account: { ...account, last_used_at: '2026-11-16T10:00:00Z' } })
    expect(requestBatchedUsage).toHaveBeenCalledTimes(1)
    expect(requestBatchedUsage).toHaveBeenCalledWith(expect.objectContaining({ id: account.id }), undefined)
    expect(getUsage).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('keeps force=true for explicit OpenAI OAuth manual refresh in batch mode', async () => {
    const account = makeAccount({ id: 98302, platform: 'openai', type: 'oauth', extra: {} })
    const requestBatchedUsage = vi.fn()
    const wrapper = mount(AccountUsageCell, {
      props: { account, requestBatchedUsage, manualRefreshToken: 0 }
    })
    await flushPromises()
    requestBatchedUsage.mockClear()
    await wrapper.setProps({ manualRefreshToken: 1 })
    expect(requestBatchedUsage).toHaveBeenCalledTimes(1)
    expect(requestBatchedUsage).toHaveBeenCalledWith(expect.objectContaining({ id: account.id }), { force: true })
    wrapper.unmount()
  })

  it.each(['anthropic', 'gemini'] as const)('defers mobile %s snapshot refresh until visible', async (platform) => {
    vi.mocked(window.matchMedia).mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() } as unknown as MediaQueryList)
    let notify: IntersectionObserverCallback = () => {}
    vi.stubGlobal('IntersectionObserver', class {
      constructor(callback: IntersectionObserverCallback) { notify = callback }
      observe() {}
      disconnect() {}
    })
    const account = makeAccount({ id: 98401, platform, extra: {} })
    getUsage.mockResolvedValue({ five_hour: { utilization: 44 }, gemini_shared_daily: { utilization: 44 } })
    const wrapper = mount(AccountUsageCell, { props: { account } })
    try {
      await flushPromises()
      await wrapper.setProps({ account: { ...account, last_used_at: '2026-11-16T10:00:00Z' } })
      expect(getUsage).not.toHaveBeenCalled()
      notify([{ isIntersecting: true }] as IntersectionObserverEntry[], {} as IntersectionObserver)
      await flushPromises()
      expect(getUsage).toHaveBeenCalledTimes(1)
      expect(getUsage).toHaveBeenLastCalledWith(...(platform === 'anthropic' ? [account.id, 'passive'] : [account.id]))
      await wrapper.setProps({ account: { ...account, last_used_at: '2026-11-16T10:01:00Z' } })
      await flushPromises()
      expect(getUsage).toHaveBeenCalledTimes(2)
    } finally {
      wrapper.unmount()
      vi.unstubAllGlobals()
    }
  })

  beforeEach(() => {
    getUsage.mockReset()
    Object.defineProperty(window, 'matchMedia', {
      writable: true,
      value: vi.fn().mockImplementation(() => ({
        matches: true,
        media: '(min-width: 768px)',
        onchange: null,
        addListener: vi.fn(),
        removeListener: vi.fn(),
        addEventListener: vi.fn(),
        removeEventListener: vi.fn(),
        dispatchEvent: vi.fn(),
      }))
    })
  })

  // 上游是否支持查询不能决定本站今日统计和本地配额是否可见。
  it.each([
    ['kimi', 'payg', 'kimi_balance'],
    ['kimi', 'coding', 'kimi_coding'],
    ['zhipu', 'payg', 'sub2api'],
    ['zhipu', 'coding', 'zhipu_coding'],
    ['deepseek', 'payg', 'deepseek_balance'],
    ['minimax', 'payg', 'sub2api'],
    ['minimax', 'coding', 'minimax_coding'],
    ['opencode_go', 'zen', 'sub2api'],
    ['opencode_go', 'go', 'opencode_go'],
  ] as const)('%s %s 同时保留本站统计、本地配额及已支持的上游用量', async (platform, mode, adapter) => {
    const requestUpstreamUsage = vi.fn()
    const requestBatchedUsage = vi.fn()
    const account = makeAccount({
      id: 9500, platform, type: 'apikey', credentials: { account_mode: mode },
      quota_daily_limit: 20, quota_daily_used: 10,
      quota_weekly_limit: 100, quota_weekly_used: 25,
      quota_limit: 200, quota_used: 20,
    })
    const upstreamUsage: UpstreamUsageQueryResult | null = adapter ? {
      account_id: account.id, adapter, provider: platform, observed_at: '2026-10-02T00:00:00Z',
      ...(mode === 'payg' || mode === 'zen'
        ? { mode: 'balance', unit: 'CNY', balance: { remaining: 88 } }
        : { mode: 'limits', unit: 'PERCENT', limits: [{ name: '5h', used: 42, limit: 100, remaining: 58 }] }),
    } : null
    const wrapper = mount(AccountUsageCell, {
      props: {
        account, requestUpstreamUsage, requestBatchedUsage, upstreamUsage,
        todayStats: { requests: 42, tokens: 200, cost: 12.345, standard_cost: 12.345, user_cost: 6.789 },
      },
      global: { stubs: {
        UsageProgressBar: {
          props: ['label', 'utilization'],
          template: '<div class="usage-bar">{{ label }}|{{ utilization }}</div>',
        },
        AccountQuotaInfo: true,
      } },
    })
    await flushPromises()
    expect(wrapper.text()).toContain('42 req')
    expect(wrapper.text()).toContain('A $12.35')
    expect(wrapper.text()).toContain('U $6.79')
    expect(wrapper.text()).toContain('1d|50')
    expect(wrapper.text()).toContain('7d|25')
    expect(wrapper.text()).toContain('total|10')
    const buttons = wrapper.findAll('button').filter(button => button.text() === 'admin.accounts.usageWindow.activeQuery')
    expect(buttons).toHaveLength(adapter ? 1 : 0)
    // 列表手动刷新也只刷新本站数据，不顺带查询供应商。
    await wrapper.setProps({ manualRefreshToken: 1 })
    expect(getUsage).not.toHaveBeenCalled()
    expect(requestBatchedUsage).not.toHaveBeenCalled()
    expect(requestUpstreamUsage).not.toHaveBeenCalled()
    if (adapter) {
      expect(wrapper.text()).toContain('admin.accounts.upstreamUsage.observedAt')
      if (mode === 'coding' || mode === 'go') expect(wrapper.text()).toContain('5h|42')
      const statsBadge = wrapper.findAll('span').find(node => node.text() === '42 req')!
      expect(statsBadge.element.compareDocumentPosition(buttons[0].element) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
      await buttons[0].trigger('click')
      expect(requestUpstreamUsage).toHaveBeenCalledTimes(1)
      expect(requestUpstreamUsage).toHaveBeenCalledWith(account, { force: true })
    }
    wrapper.unmount()
  })

  // 上游错误、管理员关闭查询或请求在途都不能抹掉本站统计。
  it('MiniMax Coding 的上游错误、关闭及加载状态均保留本站统计和配额', async () => {
    const requestUpstreamUsage = vi.fn()
    const account = makeAccount({ id: 9501, platform: 'minimax', type: 'apikey',
      credentials: { account_mode: 'coding' }, quota_daily_limit: 20, quota_daily_used: 10 })
    const wrapper = mount(AccountUsageCell, {
      props: { account, requestUpstreamUsage,
        todayStats: { requests: 42, tokens: 200, cost: 2, standard_cost: 2, user_cost: 3 },
        upstreamUsageError: { code: 'UPSTREAM_USAGE_TIMEOUT', message: 'timeout' },
      },
      global: { stubs: { UsageProgressBar: {
        props: ['label', 'utilization'], template: '<div>{{ label }}|{{ utilization }}</div>',
      }, AccountQuotaInfo: true } },
    })
    for (const state of ['error', 'disabled', 'loading'] as const) {
      if (state === 'disabled') await wrapper.setProps({ account: { ...account, extra: { upstream_usage_query: { enabled: false } } } })
      if (state === 'loading') await wrapper.setProps({ account, upstreamUsageError: null, upstreamUsageLoading: true })
      await flushPromises()
      expect(wrapper.text()).toContain('42 req')
      expect(wrapper.text()).toContain('A $2.00')
      expect(wrapper.text()).toContain('U $3.00')
      expect(wrapper.text()).toContain('1d|50')
      const buttons = wrapper.findAll('button').filter(button => button.text() === 'admin.accounts.usageWindow.activeQuery')
      expect(buttons).toHaveLength(state === 'disabled' ? 0 : 1)
      if (state === 'error') expect(wrapper.text()).toContain('admin.accounts.upstreamUsage.errors.UPSTREAM_USAGE_TIMEOUT')
      if (state === 'disabled') expect(wrapper.text()).toContain('admin.accounts.upstreamUsage.disabled')
      if (state === 'loading') expect(buttons[0].attributes('disabled')).toBeDefined()
    }
    expect(getUsage).not.toHaveBeenCalled()
    expect(requestUpstreamUsage).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('renders eligible Ollama Cloud state and forwards query updates', async () => {
    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({
          id: 9001,
          platform: 'openai',
          type: 'apikey',
          ollama_cloud_usage: {
            account_id: 9001,
            eligible: true,
            configured: true,
            auto_refresh_enabled: true,
            encryption_key_configured: true,
            snapshot: {
              status: 'ok',
              last_attempt_at: '2026-07-23T00:00:00Z',
              next_refresh_at: '2026-07-23T01:00:00Z',
              data: {
                five_hour: { used_percent: 12 },
                seven_day: { used_percent: 34 }
              }
            }
          }
        })
      },
      global: {
        stubs: {
          OllamaCloudUsageCell: {
            props: ['account'],
            emits: ['updated'],
            template: '<button data-test="embedded-ollama" @click="$emit(\'updated\', { ...account.ollama_cloud_usage, auto_refresh_enabled: false })">{{ account.ollama_cloud_usage.snapshot.data.five_hour.used_percent }}</button>'
          },
          UsageProgressBar: true,
          AccountQuotaInfo: true
        }
      }
    })

    expect(wrapper.get('[data-test="embedded-ollama"]').text()).toBe('12')
    expect(getUsage).not.toHaveBeenCalled()

    await wrapper.get('[data-test="embedded-ollama"]').trigger('click')

    const updatedAccount = wrapper.emitted<Account[]>('account-updated')?.[0]?.[0]
    expect(updatedAccount?.id).toBe(9001)
    expect(updatedAccount?.ollama_cloud_usage?.auto_refresh_enabled).toBe(false)
  })

  it('does not request or display simulated usage for third-party Gemini API Key accounts', async () => {
    const requestBatchedUsage = vi.fn()
    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({
          id: 9010,
          platform: 'gemini',
          type: 'apikey',
          credentials: {
            provider_type: 'third_party',
            base_url: 'https://provider.example.test'
          }
        }),
        requestBatchedUsage
      },
      global: {
        stubs: {
          UsageProgressBar: true,
          AccountQuotaInfo: {
            template: '<div>official Gemini quota</div>'
          }
        }
      }
    })

    await flushPromises()

    expect(getUsage).not.toHaveBeenCalled()
    expect(requestBatchedUsage).not.toHaveBeenCalled()
    expect(wrapper.text()).toContain('admin.accounts.usageWindow.activeQuery')
  })

  it('Antigravity 图片用量会聚合新旧 image 模型', async () => {
    getUsage.mockResolvedValue({
      antigravity_quota: {
        'gemini-2.5-flash-image': {
          utilization: 45,
          reset_time: '2026-03-01T11:00:00Z'
        },
        'gemini-3.1-flash-image': {
          utilization: 20,
          reset_time: '2026-03-01T10:00:00Z'
        },
        'gemini-3-pro-image': {
          utilization: 70,
          reset_time: '2026-03-01T09:00:00Z'
        }
      }
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({
          id: 1001,
          platform: 'antigravity',
          type: 'oauth',
          extra: {}
        })
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization', 'resetsAt', 'color'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}|{{ resetsAt }}</div>'
          },
          AccountQuotaInfo: true
        }
      }
    })

    await flushPromises()

    expect(wrapper.text()).toContain('admin.accounts.usageWindow.gemini3Image|70|2026-03-01T09:00:00Z')
  })

  it('Antigravity query button refreshes past the server cache', async () => {
    // 首次读取命中服务端缓存（旧额度），点击“查询”后以 force=true 绕过缓存拿到最新额度。
    const first = { antigravity_quota: { 'claude-fable-5': { utilization: 100, reset_time: '2026-11-12T03:39:37Z' } } }
    const upgraded = { antigravity_quota: { 'claude-fable-5': { utilization: 0, reset_time: '2026-11-14T21:22:49Z' } } }
    getUsage.mockResolvedValueOnce(first).mockResolvedValueOnce(upgraded)

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({ id: 1006, platform: 'antigravity', type: 'oauth', extra: {} })
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization', 'resetsAt', 'color'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}|{{ resetsAt }}</div>'
          },
          AccountQuotaInfo: true
        }
      }
    })
    await flushPromises()
    expect(wrapper.find('.usage-bar').text()).toContain('|100|')

    const button = wrapper.find('[data-testid="antigravity-active-query"]')
    expect(button.exists()).toBe(true)
    await button.trigger('click')
    await flushPromises()

    expect(getUsage).toHaveBeenLastCalledWith(1006, 'active', true)
    expect(wrapper.find('.usage-bar').text()).toContain('|0|2026-11-14T21:22:49Z')
  })

  it('Antigravity 会显示 AI Credits 余额信息', async () => {
    getUsage.mockResolvedValue({
      ai_credits: [
        {
          credit_type: 'GOOGLE_ONE_AI',
          amount: 25,
          minimum_balance: 5
        }
      ]
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({
          id: 1002,
          platform: 'antigravity',
          type: 'oauth',
          extra: {}
        })
      },
      global: {
        stubs: {
          UsageProgressBar: true,
          AccountQuotaInfo: true
        }
      }
    })

    await flushPromises()

    expect(wrapper.text()).toContain('admin.accounts.aiCreditsBalance')
    expect(wrapper.text()).toContain('25')
  })


  it('OpenAI OAuth 快照已过期时首屏会重新请求 usage', async () => {
    getUsage.mockResolvedValue({
      five_hour: {
        utilization: 15,
        resets_at: '2026-03-08T12:00:00Z',
        remaining_seconds: 3600,
        window_stats: {
          requests: 3,
          tokens: 300,
          cost: 0.03,
          standard_cost: 0.03,
          user_cost: 0.03
        }
      },
      seven_day: {
        utilization: 77,
        resets_at: '2026-03-13T12:00:00Z',
        remaining_seconds: 3600,
        window_stats: {
          requests: 3,
          tokens: 300,
          cost: 0.03,
          standard_cost: 0.03,
          user_cost: 0.03
        }
      }
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({
          id: 2000,
          platform: 'openai',
          type: 'oauth',
          extra: {
            codex_usage_updated_at: '2026-03-07T00:00:00Z',
            codex_5h_used_percent: 12,
            codex_5h_reset_at: '2026-03-08T12:00:00Z',
            codex_7d_used_percent: 34,
            codex_7d_reset_at: '2026-03-13T12:00:00Z'
          }
        })
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization', 'resetsAt', 'windowStats', 'color'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}|{{ windowStats?.tokens }}</div>'
          },
          AccountQuotaInfo: true
        }
      }
    })

    await flushPromises()

    expect(getUsage).toHaveBeenCalledWith(2000)
    expect(wrapper.text()).toContain('5h|15|300')
    expect(wrapper.text()).toContain('7d|77|300')
  })

  it('OpenAI OAuth 有 codex 快照时仍然使用 /usage API 数据渲染', async () => {
    getUsage.mockResolvedValue({
      five_hour: {
        utilization: 18,
        resets_at: '2099-03-07T12:00:00Z',
        remaining_seconds: 3600,
        window_stats: {
          requests: 9,
          tokens: 900,
          cost: 0.09,
          standard_cost: 0.09,
          user_cost: 0.09
        }
      },
      seven_day: {
        utilization: 36,
        resets_at: '2099-03-13T12:00:00Z',
        remaining_seconds: 3600,
        window_stats: {
          requests: 9,
          tokens: 900,
          cost: 0.09,
          standard_cost: 0.09,
          user_cost: 0.09
        }
      }
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({
          id: 2001,
          platform: 'openai',
          type: 'oauth',
          extra: {
            codex_usage_updated_at: '2099-03-07T10:00:00Z',
            codex_5h_used_percent: 12,
            codex_5h_reset_at: '2099-03-07T12:00:00Z',
            codex_7d_used_percent: 34,
            codex_7d_reset_at: '2099-03-13T12:00:00Z'
          }
        })
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization', 'resetsAt', 'windowStats', 'color'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}|{{ windowStats?.tokens }}</div>'
          },
          AccountQuotaInfo: true
        }
      }
    })

    await flushPromises()

    expect(getUsage).toHaveBeenCalledWith(2001)
    // 单一数据源：始终使用 /usage API 返回值，忽略 codex 快照
    expect(wrapper.text()).toContain('5h|18|900')
    expect(wrapper.text()).toContain('7d|36|900')
  })

  it.each(['oauth', 'setup-token'] as const)('Claude %s 分别估算 5h 和 7d，不混用模型专属窗口费用', async (type) => {
    getUsage.mockResolvedValue({
      five_hour: {
        utilization: 25, resets_at: null, remaining_seconds: 0,
        window_stats: { requests: 1, tokens: 100, cost: 2, user_cost: 20 }
      },
      seven_day: {
        utilization: 40, resets_at: null, remaining_seconds: 0,
        window_stats: { requests: 2, tokens: 200, cost: 12, user_cost: 120 }
      },
      seven_day_sonnet: { utilization: 50, resets_at: null, remaining_seconds: 0 },
      seven_day_fable: { utilization: 60, resets_at: null, remaining_seconds: 0 }
    })
    const wrapper = mount(AccountUsageCell, {
      props: { account: makeAccount({ id: type === 'oauth' ? 6761 : 6762, platform: 'anthropic', type }) },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'windowStats', 'estimatedTotalCost'],
            template: '<div>{{ label }}|{{ windowStats?.cost ?? "none" }}|{{ estimatedTotalCost ?? "none" }}</div>'
          },
          ClaudeResetCreditsCell: true
        }
      }
    })
    await flushPromises()
    expect(wrapper.text()).toContain('5h|2|8')
    expect(wrapper.text()).toContain('7d|12|30')
    expect(wrapper.text()).toContain('7d S|none|none')
    expect(wrapper.text()).toContain('7d F|none|none')
    wrapper.unmount()
  })

  it.each([
    { utilization: 0, cost: 12 },
    { utilization: -1, cost: 12 },
    { utilization: Number.NaN, cost: 12 },
    { utilization: Number.POSITIVE_INFINITY, cost: 12 },
    { utilization: 40, cost: 0 },
    { utilization: 40, cost: -1 },
    { utilization: 40, cost: Number.POSITIVE_INFINITY },
    { utilization: 40, cost: undefined },
    { utilization: undefined, cost: 12 }
  ])('Claude 缺少有效费用或使用率时隐藏估算 (%o)', async ({ utilization, cost }) => {
    const window = {
      utilization, resets_at: null, remaining_seconds: 0,
      window_stats: { requests: 1, tokens: 100, cost }
    }
    getUsage.mockResolvedValue({ five_hour: window, seven_day: window })
    const wrapper = mount(AccountUsageCell, {
      props: { account: makeAccount({ id: 6763, platform: 'anthropic', type: 'setup-token' }) },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'estimatedTotalCost'],
            template: '<div>{{ label }}|{{ estimatedTotalCost ?? "none" }}</div>'
          },
          ClaudeResetCreditsCell: true
        }
      }
    })
    await flushPromises()
    expect(wrapper.text()).toContain('5h|none')
    expect(wrapper.text()).toContain('7d|none')
    wrapper.unmount()
  })

  it('OpenAI OAuth 有现成快照时，手动刷新信号会触发 usage 重拉', async () => {
    getUsage.mockResolvedValue({
      five_hour: {
        utilization: 18,
        resets_at: '2099-03-07T12:00:00Z',
        remaining_seconds: 3600,
        window_stats: {
          requests: 9,
          tokens: 900,
          cost: 0.09,
          standard_cost: 0.09,
          user_cost: 0.09
        }
      },
      seven_day: {
        utilization: 36,
        resets_at: '2099-03-13T12:00:00Z',
        remaining_seconds: 3600,
        window_stats: {
          requests: 9,
          tokens: 900,
          cost: 0.09,
          standard_cost: 0.09,
          user_cost: 0.09
        }
      }
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({
          id: 2010,
          platform: 'openai',
          type: 'oauth',
          extra: {
            codex_usage_updated_at: '2099-03-07T10:00:00Z',
            codex_5h_used_percent: 12,
            codex_5h_reset_at: '2099-03-07T12:00:00Z',
            codex_7d_used_percent: 34,
            codex_7d_reset_at: '2099-03-13T12:00:00Z'
          },
          rate_limit_reset_at: null
        }),
        manualRefreshToken: 0
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization', 'resetsAt', 'windowStats', 'color'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}|{{ windowStats?.tokens }}</div>'
          },
          AccountQuotaInfo: true
        }
      }
    })

    await flushPromises()
    // mount 时已经拉取一次
    expect(getUsage).toHaveBeenCalledTimes(1)

    await wrapper.setProps({ manualRefreshToken: 1 })
    await flushPromises()

    // 手动刷新再拉一次
    expect(getUsage).toHaveBeenCalledWith(2010)
    // 单一数据源：始终使用 /usage API 值
    expect(wrapper.text()).toContain('5h|18|900')
  })

  it('OpenAI OAuth 主动查询按钮会强制刷新上游快照', async () => {
    getUsage.mockResolvedValue({
      five_hour: {
        utilization: 18,
        resets_at: '2099-03-07T12:00:00Z',
        remaining_seconds: 3600,
        window_stats: {
          requests: 9,
          tokens: 900,
          cost: 0.09,
          standard_cost: 0.09,
          user_cost: 0.09
        }
      },
      seven_day: null
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({
          id: 2011,
          platform: 'openai',
          type: 'oauth',
          extra: {
            codex_usage_updated_at: '2099-03-07T10:00:00Z',
            codex_5h_used_percent: 12,
            codex_5h_reset_at: '2099-03-07T12:00:00Z'
          }
        })
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization', 'resetsAt', 'windowStats', 'color'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}|{{ windowStats?.tokens }}</div>'
          },
          AccountQuotaInfo: true
        }
      }
    })

    await flushPromises()
    const refreshButton = wrapper
      .findAll('button')
      .find((button) => button.text().includes('admin.accounts.usageWindow.activeQuery'))
    expect(refreshButton).toBeTruthy()

    await refreshButton!.trigger('click')
    await flushPromises()

    expect(getUsage).toHaveBeenCalledWith(2011, 'active', true)
  })

  it('OpenAI OAuth 用量列显示重置入口，但实时查询次数之前禁用', async () => {
    getUsage.mockResolvedValue({
      five_hour: {
        utilization: 26,
        resets_at: '2099-03-07T12:00:00Z',
        remaining_seconds: 7200,
        window_stats: {
          requests: 828,
          tokens: 125000000,
          cost: 98.01,
          standard_cost: 98.01,
          user_cost: 352.19
        }
      },
      seven_day: {
        utilization: 28,
        resets_at: '2099-03-13T12:00:00Z',
        remaining_seconds: 561600,
        window_stats: {
          requests: 6000,
          tokens: 689200000,
          cost: 665.61,
          standard_cost: 665.61,
          user_cost: 2327.34
        }
      }
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({
          id: 2014,
          platform: 'openai',
          type: 'oauth',
          extra: {}
        })
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization', 'resetsAt', 'windowStats', 'color'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}|{{ windowStats?.requests }}</div>'
          },
          AccountQuotaInfo: true
        }
      }
    })

    await flushPromises()

    expect(wrapper.text()).toContain('admin.accounts.usageWindow.activeQuery')
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.count')
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.reset')
    expect(wrapper.get('[data-testid="reset-quota"]').attributes('disabled')).toBeDefined()
  })

  it('OpenAI OAuth 自动暂停时会在查询按钮右侧显示暂停调度状态', async () => {
    getUsage.mockResolvedValue({
      five_hour: {
        utilization: 99,
        resets_at: '2099-03-07T12:00:00Z',
        remaining_seconds: 3600
      },
      seven_day: null,
      quota_auto_paused: true
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({
          id: 2012,
          platform: 'openai',
          type: 'oauth',
          quota_auto_paused: false,
          extra: {}
        })
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization', 'resetsAt', 'windowStats', 'color'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}</div>'
          },
          AccountQuotaInfo: true
        }
      }
    })

    await flushPromises()

    expect(wrapper.text()).toContain('admin.accounts.usageWindow.activeQuery')
    expect(wrapper.text()).toContain('admin.accounts.usageWindow.quotaAutoPaused')
  })

  it('OpenAI OAuth 主动查询恢复后会隐藏暂停调度状态', async () => {
    getUsage
      .mockResolvedValueOnce({
        five_hour: {
          utilization: 99,
          resets_at: '2099-03-07T12:00:00Z',
          remaining_seconds: 3600
        },
        seven_day: null,
        quota_auto_paused: true
      })
      .mockResolvedValueOnce({
        five_hour: {
          utilization: 10,
          resets_at: '2099-03-07T12:00:00Z',
          remaining_seconds: 3600
        },
        seven_day: null,
        quota_auto_paused: false
      })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({
          id: 2013,
          platform: 'openai',
          type: 'oauth',
          quota_auto_paused: true,
          extra: {}
        })
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization', 'resetsAt', 'windowStats', 'color'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}</div>'
          },
          AccountQuotaInfo: true
        }
      }
    })

    await flushPromises()
    expect(wrapper.text()).toContain('admin.accounts.usageWindow.quotaAutoPaused')

    const refreshButton = wrapper
      .findAll('button')
      .find((button) => button.text().includes('admin.accounts.usageWindow.activeQuery'))
    await refreshButton!.trigger('click')
    await flushPromises()

    expect(wrapper.text()).not.toContain('admin.accounts.usageWindow.quotaAutoPaused')
  })

  it('OpenAI OAuth 在无 codex 快照时会回退显示 usage 接口窗口', async () => {
	getUsage.mockResolvedValue({
	  five_hour: {
	    utilization: 0,
	    resets_at: null,
	    remaining_seconds: 0,
	    window_stats: {
	      requests: 2,
	      tokens: 27700,
	      cost: 0.06,
	      standard_cost: 0.06,
	      user_cost: 0.06
	    }
	  },
	  seven_day: {
	    utilization: 0,
	    resets_at: null,
	    remaining_seconds: 0,
	    window_stats: {
	      requests: 2,
	      tokens: 27700,
	      cost: 0.06,
	      standard_cost: 0.06,
	      user_cost: 0.06
	    }
	  }
	})

		const wrapper = mount(AccountUsageCell, {
		  props: {
		    account: makeAccount({
		      id: 2002,
		      platform: 'openai',
		      type: 'oauth',
		      extra: {}
		    })
		  },
	  global: {
	    stubs: {
	      UsageProgressBar: {
	        props: ['label', 'utilization', 'resetsAt', 'windowStats', 'color'],
	        template: '<div class="usage-bar">{{ label }}|{{ utilization }}|{{ windowStats?.tokens }}</div>'
	      },
	      AccountQuotaInfo: true
	    }
	  }
	})

	await flushPromises()

	expect(getUsage).toHaveBeenCalledWith(2002)
	expect(wrapper.text()).toContain('5h|0|27700')
	expect(wrapper.text()).toContain('7d|0|27700')
  })

  it('OpenAI OAuth 在行数据刷新但仍无 codex 快照时会重新拉取 usage', async () => {
	getUsage
	  .mockResolvedValueOnce({
	    five_hour: {
	      utilization: 0,
	      resets_at: null,
	      remaining_seconds: 0,
	      window_stats: {
	        requests: 1,
	        tokens: 100,
	        cost: 0.01,
	        standard_cost: 0.01,
	        user_cost: 0.01
	      }
	    },
	    seven_day: null
	  })
	  .mockResolvedValueOnce({
	    five_hour: {
	      utilization: 0,
	      resets_at: null,
	      remaining_seconds: 0,
	      window_stats: {
	        requests: 2,
	        tokens: 200,
	        cost: 0.02,
	        standard_cost: 0.02,
	        user_cost: 0.02
	      }
	    },
	    seven_day: null
	  })

		const wrapper = mount(AccountUsageCell, {
		  props: {
		    account: makeAccount({
		      id: 2003,
		      platform: 'openai',
		      type: 'oauth',
		      updated_at: '2026-03-07T10:00:00Z',
		      extra: {}
		    })
		  },
	  global: {
	    stubs: {
	      UsageProgressBar: {
	        props: ['label', 'utilization', 'resetsAt', 'windowStats', 'color'],
	        template: '<div class="usage-bar">{{ label }}|{{ utilization }}|{{ windowStats?.tokens }}</div>'
	      },
	      AccountQuotaInfo: true
	    }
	  }
	})

	await flushPromises()
	expect(wrapper.text()).toContain('5h|0|100')
	expect(getUsage).toHaveBeenCalledTimes(1)

	await wrapper.setProps({
	  account: {
	    id: 2003,
	    platform: 'openai',
	    type: 'oauth',
	    updated_at: '2026-03-07T10:01:00Z',
	    extra: {}
	  }
	})

	await flushPromises()
	expect(getUsage).toHaveBeenCalledTimes(2)
	expect(wrapper.text()).toContain('5h|0|200')
  })

  it('Qoder COSY 账号会展示上游月度 credits 用量，并支持主动刷新', async () => {
	getUsage
	  .mockResolvedValueOnce({
	    qoder_quota: {
	      user_type: 'personal_standard',
	      usage_type: 'credits',
	      total_usage_percentage: 0,
	      is_quota_exceeded: true,
	      expires_at: '2099-03-07T12:00:00Z',
	      snapshot_from_account: true,
	      user_quota: {
	        total: 0,
	        used: 0,
	        remaining: 0,
	        percentage: 0,
	        unit: 'credits'
	      }
	    }
	  })
	  .mockResolvedValueOnce({
	    qoder_quota: {
	      user_type: 'teams',
	      usage_type: 'credits',
	      total_usage_percentage: 10,
	      is_quota_exceeded: false,
	      expires_at: '2099-04-07T12:00:00Z',
	      user_quota: {
	        total: 100,
	        used: 10,
	        remaining: 90,
	        percentage: 10,
	        unit: 'credits'
	      }
	    }
	  })
	const wrapper = mount(AccountUsageCell, {
	  props: {
	    account: makeAccount({
	      id: 5001,
	      platform: 'qoder',
	      type: 'cosy'
	    })
	  },
	  global: {
	    stubs: {
	      UsageProgressBar: {
	        props: {
	          label: String,
	          utilization: Number,
	          resetsAt: String,
	          color: String,
	          wideLabel: Boolean
	        },
	        template: '<div class="usage-bar">{{ label }}|{{ utilization }}|{{ resetsAt }}|{{ wideLabel }}</div>'
	      },
	      AccountQuotaInfo: true
	    }
	  }
	})

	await flushPromises()

	expect(getUsage).toHaveBeenCalledWith(5001)
	expect(wrapper.text()).toContain('Credits|0|2099-03-07T12:00:00Z|true')
	expect(wrapper.text()).toContain('0/0 credits')
	expect(wrapper.text()).toContain('exceeded')
	expect(wrapper.text()).toContain('cached')

  const refreshButton = wrapper
	  .findAll('button')
	  .find((button) => button.text().includes('admin.accounts.usageWindow.activeQuery'))
	expect(refreshButton).toBeTruthy()
	await refreshButton!.trigger('click')
	await flushPromises()

	expect(getUsage).toHaveBeenCalledWith(5001, 'active', true)
	expect(wrapper.text()).toContain('Credits|10|2099-04-07T12:00:00Z|true')
	expect(wrapper.text()).toContain('10/100 credits')
  })

  it('Qoder COSY 账号会合并主额度和附加额度展示月度 credits', async () => {
	getUsage.mockResolvedValueOnce({
	  qoder_quota: {
	    user_type: 'teams',
	    usage_type: 'credits',
	    total_usage_percentage: 100,
	    is_quota_exceeded: false,
	    expires_at: '2099-04-07T12:00:00Z',
	    user_quota: {
	      total: 100,
	      used: 100,
	      remaining: 0,
	      percentage: 100,
	      unit: 'credits'
	    },
	    add_on_quota: {
	      total: 50,
	      used: 10,
	      remaining: 40,
	      percentage: 20,
	      unit: 'credits'
	    },
	    org_resource_package: {
	      used: 25,
	      remaining: 75,
	      percentage: 25,
	      unit: 'credits'
	    }
	  }
	})

	const wrapper = mount(AccountUsageCell, {
	  props: {
	    account: makeAccount({
	      id: 5002,
	      platform: 'qoder',
	      type: 'cosy'
	    })
	  },
	  global: {
	    stubs: {
	      UsageProgressBar: true,
	      AccountQuotaInfo: true
	    }
	  }
	})

	await flushPromises()

	expect(wrapper.text()).toContain('135/250 credits')
  })

  it('OpenAI OAuth 已限额时显示 /usage API 返回的限额数据', async () => {
	getUsage.mockResolvedValue({
	  five_hour: {
	    utilization: 100,
	    resets_at: '2026-03-07T12:00:00Z',
	    remaining_seconds: 3600,
	    window_stats: {
	      requests: 211,
	      tokens: 106540000,
	      cost: 38.13,
	      standard_cost: 38.13,
	      user_cost: 38.13
	    }
	  },
	  seven_day: {
	    utilization: 100,
	    resets_at: '2026-03-13T12:00:00Z',
	    remaining_seconds: 3600,
	    window_stats: {
	      requests: 211,
	      tokens: 106540000,
	      cost: 38.13,
	      standard_cost: 38.13,
	      user_cost: 38.13
	    }
	  }
	})

		const wrapper = mount(AccountUsageCell, {
		  props: {
		    account: makeAccount({
		      id: 2004,
		      platform: 'openai',
		      type: 'oauth',
		      rate_limit_reset_at: '2099-03-07T12:00:00Z',
		      extra: {
		        codex_5h_used_percent: 0,
		        codex_7d_used_percent: 0
		      }
		    })
		  },
	  global: {
	    stubs: {
	      UsageProgressBar: {
	        props: ['label', 'utilization', 'resetsAt', 'windowStats', 'color'],
	        template: '<div class="usage-bar">{{ label }}|{{ utilization }}|{{ windowStats?.tokens }}</div>'
	      },
	      AccountQuotaInfo: true
	    }
	  }
	})

	await flushPromises()

  expect(getUsage).toHaveBeenCalledWith(2004)
  expect(wrapper.text()).toContain('5h|100|106540000')
  expect(wrapper.text()).toContain('7d|100|106540000')
  })

	  it('Key 账号会展示 today stats 徽章并带 A/U 提示', async () => {
	    const wrapper = mount(AccountUsageCell, {
	      props: {
	        account: makeAccount({
	          id: 3001,
	          platform: 'anthropic',
	          type: 'apikey'
	        }),
	        todayStats: {
	          requests: 1_000_000,
	          tokens: 1_000_000_000,
	          cost: 12.345,
	          standard_cost: 12.345,
	          user_cost: 6.789
	        }
	      },
	      global: {
	        stubs: {
	          UsageProgressBar: true,
	          AccountQuotaInfo: true
	        }
	      }
	    })

	    await flushPromises()

	    expect(wrapper.text()).toContain('1.0M req')
	    expect(wrapper.text()).toContain('1.0B')
	    expect(wrapper.text()).toContain('A $12.35')
	    expect(wrapper.text()).toContain('U $6.79')

	    const badges = wrapper.findAll('span[title]')
	    expect(badges.some(node => node.attributes('title') === 'usage.accountBilled')).toBe(true)
	    expect(badges.some(node => node.attributes('title') === 'usage.userBilled')).toBe(true)

	    const statsBadge = wrapper.findAll('span').find(node => node.text().includes('req'))
	    const queryButton = wrapper.find('button')
	    expect(statsBadge).toBeDefined()
	    expect(queryButton.exists()).toBe(true)
	    expect(
	      statsBadge!.element.compareDocumentPosition(queryButton.element) & Node.DOCUMENT_POSITION_FOLLOWING
	    ).toBeTruthy()
	  })

	  it('Key 账号上游查询失败时，重试按钮仍位于本地统计之后', async () => {
	    const wrapper = mount(AccountUsageCell, {
	      props: {
	        account: makeAccount({
	          id: 3004,
	          platform: 'anthropic',
	          type: 'apikey'
	        }),
	        todayStats: {
	          requests: 2,
	          tokens: 200,
	          cost: 0.01,
	          standard_cost: 0.01,
	          user_cost: 0.01
	        },
	        upstreamUsageError: {
	          code: 'UPSTREAM_USAGE_TIMEOUT',
	          message: 'timeout'
	        }
	      },
	      global: {
	        stubs: {
	          UsageProgressBar: true,
	          AccountQuotaInfo: true
	        }
	      }
	    })

	    await flushPromises()

	    const cell = wrapper.get('[data-testid="account-upstream-usage"]').element.closest('div')
	    const descendants = Array.from(wrapper.element.querySelectorAll('*'))
	    const statsBadge = wrapper.findAll('span').find(node => node.text().includes('req'))
	    const queryButton = wrapper.find('button')
	    expect(wrapper.text()).toContain('admin.accounts.upstreamUsage.errors.UPSTREAM_USAGE_TIMEOUT')
	    expect(statsBadge).toBeDefined()
	    expect(queryButton.exists()).toBe(true)
	    expect(cell).not.toBeNull()
	    expect(descendants.indexOf(queryButton.element)).toBeGreaterThan(descendants.indexOf(statsBadge!.element))
	  })

  it('Grok OAuth compact UI drops local chips and header quota bars', async () => {
    getUsage.mockResolvedValue({
      grok_local_usage: {
        requests: 4,
        tokens: 1200,
        cost: 0.12,
        standard_cost: 0.12,
        user_cost: 0.34
      },
      grok_request_quota: {
        limit: 10,
        remaining: -2,
        reset_at: '2026-07-09T16:00:00Z'
      },
      grok_quota_snapshot_state: 'observed'
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({ id: 3861, platform: 'grok', type: 'oauth', extra: {} })
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization', 'resetsAt', 'color'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}|{{ resetsAt }}</div>'
          },
          AccountQuotaInfo: true
        }
      }
    })

    await flushPromises()
    expect(getUsage).toHaveBeenCalledWith(3861)
    expect(wrapper.text()).not.toContain('4 req')
    expect(wrapper.text()).not.toContain('admin.accounts.usageWindow.grokRequests|')
  })

  it('Grok paid monthly limits show 30d bar without free 24h', async () => {
    getUsage.mockResolvedValue({
      grok_billing: {
        period_type: 'weekly',
        usage_percent: null,
        used_percent: 12,
        monthly_limit_cents: 25_000,
        used_cents: 3_000,
        plan: ''
      },
      grok_entitlement_status: 'free',
      grok_token_quota: { limit: 1_000, remaining: 250 }
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({ id: 4402, platform: 'grok', type: 'oauth', extra: {} })
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}</div>'
          },
          AccountQuotaInfo: true
        }
      }
    })

    await flushPromises()
    expect(wrapper.text()).toContain('30d|')
    expect(wrapper.text()).not.toContain('24h|')
  })

  it('Grok OAuth uses the official weekly billing percentage when available', async () => {
    getUsage.mockResolvedValue({
      grok_billing: {
        period_type: 'weekly',
        usage_percent: 37,
        period_end: '2026-07-16T03:25:00Z',
        plan: 'SuperGrok'
      },
      grok_local_usage: {
        requests: 5,
        tokens: 2_200_000,
        cost: 4.42,
        standard_cost: 4.42,
        user_cost: 0.44
      },
      grok_request_quota: { limit: 100, remaining: 100 },
      grok_token_quota: { limit: 2_000_000, remaining: 2_000_000 }
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({ id: 4201, platform: 'grok', type: 'oauth', extra: {} })
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization', 'resetsAt', 'remainingCapacity'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}|{{ resetsAt }}|{{ remainingCapacity }}</div>'
          },
          AccountQuotaInfo: true,
        }
      }
    })

    await flushPromises()

    expect(wrapper.text()).toContain('7d|37|2026-07-16T03:25:00Z')
    expect(wrapper.text()).not.toContain('admin.accounts.usageWindow.grokRequests|')
    expect(wrapper.text()).not.toContain('admin.accounts.usageWindow.grokTokens|')
    expect(wrapper.text()).not.toContain('2M|')
  })

  it('Grok paid usage bars expose local 7d and 30d window statistics', async () => {
    getUsage.mockResolvedValue({
      grok_billing: {
        period_type: 'weekly',
        usage_percent: 37,
        used_percent: 12,
        monthly_limit_cents: 150_000,
        period_end: '2026-07-16T03:25:00Z',
        plan: 'SuperGrok'
      },
      grok_local_usage_7d: { requests: 8, tokens: 2_200_000, cost: 4.42, standard_cost: 4.42 },
      grok_local_usage_monthly: { requests: 20, tokens: 8_000_000, cost: 18.5, standard_cost: 18.5 }
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({ id: 4410, platform: 'grok', type: 'oauth', extra: {} })
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization', 'windowStats'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}|{{ windowStats?.tokens }}</div>'
          },
          AccountQuotaInfo: true
        }
      }
    })

    await flushPromises()
    expect(wrapper.text()).toContain('7d|37|2200000')
    expect(wrapper.text()).toContain('30d|12|8000000')
  })

  it('Grok paid usage falls back to official window statistics', async () => {
    getUsage.mockResolvedValue({
      subscription_tier: 'SuperGrok',
      grok_billing: { period_type: 'weekly', usage_percent: 20, used_percent: 8, monthly_limit_cents: 25_000, plan: 'SuperGrok' },
      seven_day: { utilization: 20, window_stats: { requests: 6, tokens: 1_500_000, cost: 3.1, standard_cost: 3.1 } },
      thirty_day: { utilization: 8, window_stats: { requests: 14, tokens: 4_400_000, cost: 9.2, standard_cost: 9.2 } }
    })

    const wrapper = mount(AccountUsageCell, {
      props: { account: makeAccount({ id: 4411, platform: 'grok', type: 'oauth', extra: {} }) },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization', 'windowStats'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}|{{ windowStats?.tokens }}</div>'
          },
          AccountQuotaInfo: true
        }
      }
    })

    await flushPromises()
    expect(wrapper.text()).toContain('7d|20|1500000')
    expect(wrapper.text()).toContain('30d|8|4400000')
  })

  it('Grok paid hides zero prepaid and zero monthly limit details', async () => {
    getUsage.mockResolvedValue({
      subscription_tier: 'SuperGrok',
      grok_billing: {
        period_type: 'weekly',
        usage_percent: 20,
        prepaid_balance: 0,
        monthly_limit: 0,
        monthly_used: 3.5,
        plan: 'SuperGrok'
      }
    })

    const wrapper = mount(AccountUsageCell, {
      props: { account: makeAccount({ id: 4412, platform: 'grok', type: 'oauth', extra: {} }) },
      global: { stubs: { UsageProgressBar: true, AccountQuotaInfo: true } }
    })

    await flushPromises()
    expect(wrapper.text()).not.toContain('admin.accounts.usageWindow.grokPrepaid')
    expect(wrapper.text()).not.toContain('admin.accounts.usageWindow.grokUsed')
    expect(wrapper.text()).not.toContain('3.5/0')
  })

  it.each([
    { tokens: 0, expected: 0 },
    { tokens: 500_000, expected: 50 },
    { tokens: 1_000_000, expected: 100 },
    { tokens: 1_100_000, expected: 100 }
  ])('Grok Free derives its 1M quota from local tokens: $tokens -> $expected%', async ({ tokens, expected }) => {
    getUsage.mockResolvedValue({
      grok_free_token_limit: 1_000_000,
      grok_billing: {
        period_type: 'weekly',
        usage_percent: null,
        plan: ''
      },
      grok_local_usage_24h: {
        requests: 5,
        tokens,
        cost: 0,
        standard_cost: 0,
        user_cost: 0
      },
      grok_request_quota: { limit: 100, remaining: 100 },
      grok_token_quota: { limit: 1_000_000, remaining: 1_000_000 }
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({ id: 4300 + expected, platform: 'grok', type: 'oauth', extra: {} })
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}</div>'
          },
          AccountQuotaInfo: true,
        }
      }
    })

    await flushPromises()

    expect(wrapper.text()).toContain(`24h|${expected}`)
    expect(wrapper.findAll('.usage-bar')).toHaveLength(1)
    expect(wrapper.text()).not.toContain('admin.accounts.usageWindow.grokRequests|')
    expect(wrapper.text()).not.toContain('admin.accounts.usageWindow.grokTokens|')
    expect(wrapper.text()).not.toContain('7d|')
  })

  it('Grok Free uses rolling 24h usage instead of today-only usage', async () => {
    getUsage.mockResolvedValue({
      grok_free_token_limit: 1_000_000,
      grok_billing: { period_type: 'weekly', usage_percent: null, plan: '' },
      grok_local_usage: {
        requests: 2,
        tokens: 250_000,
        cost: 0,
        standard_cost: 0
      },
      grok_local_usage_24h: {
        requests: 12,
        tokens: 750_000,
        cost: 0,
        standard_cost: 0
      }
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({ id: 4398, platform: 'grok', type: 'oauth', extra: {} }),
        todayStats: {
          requests: 2,
          tokens: 200_000,
          cost: 0,
          standard_cost: 0
        }
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization', 'title', 'windowStats'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}|{{ title }}|{{ windowStats?.tokens }}</div>'
          },
          AccountQuotaInfo: true,
        }
      }
    })

    await flushPromises()

    expect(wrapper.text()).toContain('24h|75|admin.accounts.usageWindow.grokFreeQuota24hHint')
    expect(wrapper.text()).toContain('|750000')
    expect(wrapper.text()).not.toContain('7d|')
    expect(wrapper.text()).not.toContain('200.0K')
    expect(wrapper.text()).not.toContain('250.0K')
  })

  it('Grok Free does not substitute today stats when rolling 24h usage is unavailable', async () => {
    getUsage.mockResolvedValue({
      grok_free_token_limit: 1_000_000,
      grok_billing: { period_type: 'weekly', usage_percent: null, plan: '' },
      grok_local_usage: {
        requests: 1,
        tokens: 250_000,
        cost: 0,
        standard_cost: 0,
        user_cost: 0
      }
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({ id: 4399, platform: 'grok', type: 'oauth', extra: {} }),
        todayStats: {
          requests: 4,
          tokens: 1_000_000,
          cost: 0,
          standard_cost: 0,
          user_cost: 0
        }
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}</div>'
          },
          AccountQuotaInfo: true,
        }
      }
    })

    await flushPromises()

    expect(wrapper.findAll('.usage-bar')).toHaveLength(0)
    expect(wrapper.text()).not.toContain('24h|')
    expect(wrapper.text()).not.toContain('1.0M')
    expect(wrapper.text()).not.toContain('250.0K')
  })

  it('Grok JWT free tier shows 24h bar even when leftover Heavy billing metrics remain', async () => {
    getUsage.mockResolvedValue({
      grok_free_token_limit: 500_000,
      subscription_tier: 'free',
      grok_billing: {
        plan: 'SuperGrok Heavy',
        monthly_limit_cents: 150_000,
        usage_percent: 10,
        used_percent: 5
      },
      grok_local_usage_24h: {
        requests: 2,
        tokens: 250_000,
        cost: 0,
        standard_cost: 0
      }
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({ id: 4404, platform: 'grok', type: 'oauth', extra: {} })
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}</div>'
          },
          AccountQuotaInfo: true
        }
      }
    })

    await flushPromises()
    expect(wrapper.text()).toContain('24h|')
    expect(wrapper.text()).not.toContain('7d|')
    expect(wrapper.text()).not.toContain('30d|')
  })

  it('Grok SuperGrok Lite stays on paid 7d bar, not free 24h', async () => {
    getUsage.mockResolvedValue({
      subscription_tier: 'supergrok_lite',
      grok_billing: {
        period_type: 'weekly',
        plan: 'SuperGrok',
        usage_percent: 20
      },
      grok_local_usage_24h: {
        requests: 1,
        tokens: 100,
        cost: 0,
        standard_cost: 0
      }
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({ id: 4405, platform: 'grok', type: 'oauth', extra: {} })
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}</div>'
          },
          AccountQuotaInfo: true
        }
      }
    })

    await flushPromises()
    expect(wrapper.text()).toContain('7d|')
    expect(wrapper.text()).not.toContain('24h|')
  })

  it('Grok credential Free tier keeps the 1M fallback when billing is unavailable', async () => {
    getUsage.mockResolvedValue({
      grok_free_token_limit: 1_000_000,
      subscription_tier: 'FREE',
      grok_local_usage_24h: {
        requests: 3,
        tokens: 1_000_000,
        cost: 0,
        standard_cost: 0
      }
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({ id: 4403, platform: 'grok', type: 'oauth', extra: {} })
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}</div>'
          },
          AccountQuotaInfo: true,
        }
      }
    })

    await flushPromises()

    expect(wrapper.text()).toContain('24h|100')
  })

  it('Key 账号在 today stats loading 时显示骨架屏', async () => {
    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({
          id: 3002,
          platform: 'anthropic',
          type: 'apikey'
        }),
        todayStats: null,
        todayStatsLoading: true
      },
      global: {
        stubs: {
          UsageProgressBar: true,
          AccountQuotaInfo: true
        }
      }
	    })

	    await flushPromises()

	    expect(wrapper.findAll('.animate-pulse').length).toBeGreaterThan(0)
  })

  it('Key 账号在无 today stats 且无配额时只显示上游查询按钮', async () => {
    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({
          id: 3003,
          platform: 'anthropic',
          type: 'apikey',
          quota_limit: 0,
          quota_daily_limit: 0,
          quota_weekly_limit: 0
        }),
        todayStats: null,
        todayStatsLoading: false
      },
      global: {
        stubs: {
          UsageProgressBar: true,
          AccountQuotaInfo: true
        }
      }
	    })

	    await flushPromises()

	    expect(wrapper.text()).toContain('admin.accounts.usageWindow.activeQuery')
	    expect(wrapper.findAll('div').filter(node => node.text().trim() === '-')).toHaveLength(0)
  })

  it('Vertex 账号会在 Gemini 用量窗口里展示 today stats 徽章', async () => {
		const wrapper = mount(AccountUsageCell, {
		  props: {
		    account: makeAccount({
		      id: 4001,
		      platform: 'gemini',
		      type: 'service_account',
          credentials: {
            tier_id: 'vertex',
            project_id: 'vertex-proj',
            client_email: 'svc@vertex-proj.iam.gserviceaccount.com',
            location: 'global'
          },
		      extra: {}
		    }),
		    todayStats: {
		      requests: 0,
		      tokens: 0,
		      cost: 0,
		      standard_cost: 0,
		      user_cost: 0
		    }
		  },
		  global: {
		    stubs: {
		      UsageProgressBar: true,
		      AccountQuotaInfo: true
		    }
		  }
		})

		await flushPromises()

		expect(wrapper.text()).toContain('0 req')
		expect(wrapper.text()).toContain('0')
		expect(wrapper.text()).toContain('A $0.00')
		expect(wrapper.text()).toContain('U $0.00')
		expect(wrapper.text()).toContain('vertex')
		expect(wrapper.text()).not.toContain('admin.accounts.gemini.quotaPolicy.title')
		expect(wrapper.text()).not.toContain('admin.accounts.gemini.rateLimit.unlimited')
		expect(getUsage).not.toHaveBeenCalled()
  })

  it('Vertex 账号不设上限时不显示配额进度条', async () => {
    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({
          id: 4011,
          platform: 'gemini',
          type: 'service_account',
          credentials: { tier_id: 'vertex', project_id: 'vertex-proj', location: 'global' },
          extra: {}
        }),
        todayStats: {
          requests: 3,
          tokens: 1200,
          cost: 0.42,
          standard_cost: 0.42,
          user_cost: 0.5
        }
      },
      global: {
        stubs: {
          UsageProgressBar: true,
          AccountQuotaInfo: true
        }
      }
    })

    await flushPromises()

    expect(wrapper.text()).toContain('A $0.42')
    expect(wrapper.findAll('usage-progress-bar-stub')).toHaveLength(0)
    expect(getUsage).not.toHaveBeenCalled()
  })

  it('Vertex 账号设置了配额上限时显示配额进度条', async () => {
    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({
          id: 4012,
          platform: 'gemini',
          type: 'service_account',
          credentials: { tier_id: 'vertex', project_id: 'vertex-proj', location: 'global' },
          extra: { quota_daily_start: new Date().toISOString() },
          quota_used: 123.456,
          quota_limit: 500,
          quota_daily_limit: 50,
          quota_daily_used: 12.5
        }),
        todayStats: null,
        todayStatsLoading: false
      },
      global: {
        stubs: {
          UsageProgressBar: true,
          AccountQuotaInfo: true
        }
      }
    })

    await flushPromises()

    const bars = wrapper.findAll('usage-progress-bar-stub')
    expect(bars.map((bar) => bar.attributes('label'))).toEqual(['1d', 'total'])
    expect(getUsage).not.toHaveBeenCalled()
  })

  it('Gemini 第三方上游 API Key 按普通 Key 账号展示今日统计与额度，不显示 Gemini 徽章', async () => {
    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({
          id: 4002,
          platform: 'gemini',
          type: 'apikey',
          credentials: {
            base_url: 'https://relay.example.com/gemini',
            api_key: 'sk-relay',
            tier_id: 'aistudio_free'
          },
          extra: {},
          quota_daily_limit: 10,
          quota_daily_used: 2.5
        }),
        todayStats: {
          requests: 123,
          tokens: 2300000,
          cost: 1.79,
          standard_cost: 1.79,
          user_cost: 0
        }
      },
      global: {
        stubs: {
          UsageProgressBar: true,
          AccountQuotaInfo: true
        }
      }
    })

    await flushPromises()

    const text = wrapper.text()
    expect(text).not.toContain('api key')
    expect(text).not.toContain('ai studio')
    expect(text).not.toContain('free')
    expect(text).not.toContain('relay.example.com')
    expect(wrapper.find('account-quota-info-stub').exists()).toBe(false)
    expect(text).toContain('123 req')
    expect(text).toContain('A $1.79')
    expect(text).toContain('U $0.00')
    const bars = wrapper.findAll('usage-progress-bar-stub')
    expect(bars.map((bar) => bar.attributes('label'))).toEqual(['1d'])
    expect(text).not.toContain('admin.accounts.gemini.quotaPolicy.title')
    expect(text).not.toContain('admin.accounts.gemini.quotaPolicy.simulatedNote')
    expect(text).not.toContain('admin.accounts.gemini.rateLimit.unlimited')
    expect(getUsage).not.toHaveBeenCalled()
  })

  it('Gemini 官方 API Key 保留配额视图但不主动请求上游', async () => {
    getUsage.mockResolvedValue({
      gemini_pro_daily: {
        utilization: 20,
        resets_at: '2026-10-11T07:00:00Z',
        remaining_seconds: 3600
      }
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({
          id: 4003,
          platform: 'gemini',
          type: 'apikey',
          credentials: {
            base_url: 'https://generativelanguage.googleapis.com',
            api_key: 'AIza-official',
            tier_id: 'aistudio_paid'
          },
          extra: {}
        })
      },
      global: {
        stubs: {
          UsageProgressBar: true,
          AccountQuotaInfo: true
        }
      }
    })

    await flushPromises()

    const text = wrapper.text()
    expect(wrapper.find('account-quota-info-stub').exists()).toBe(true)
    expect(text).not.toContain('admin.accounts.gemini.rateLimit.unlimited')
    expect(getUsage).not.toHaveBeenCalled()
  })

  it('Anthropic OAuth 会渲染 7d F (Fable) 进度条，且 7d S 逻辑保留', async () => {
    getUsage.mockResolvedValue({
      source: 'passive',
      five_hour: {
        utilization: 41,
        resets_at: '2026-07-03T10:00:00Z',
        remaining_seconds: 3600
      },
      seven_day: {
        utilization: 56,
        resets_at: '2026-07-06T22:00:00Z',
        remaining_seconds: 300000
      },
      seven_day_sonnet: {
        utilization: 30,
        resets_at: '2026-07-06T22:00:00Z',
        remaining_seconds: 300000
      },
      seven_day_fable: {
        utilization: 100,
        resets_at: '2026-07-06T22:00:00Z',
        remaining_seconds: 300000
      }
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({
          id: 3001,
          platform: 'anthropic',
          type: 'oauth',
          extra: {}
        })
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization', 'resetsAt', 'color'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}</div>'
          },
          AccountQuotaInfo: true,
        }
      }
    })

    await flushPromises()

    expect(wrapper.text()).toContain('5h|41')
    expect(wrapper.text()).toContain('7d|56')
    expect(wrapper.text()).toContain('7d S|30')
    expect(wrapper.text()).toContain('7d F|100')
  })

  it('Anthropic OAuth 无 Fable 数据时不渲染 7d F 进度条', async () => {
    getUsage.mockResolvedValue({
      source: 'passive',
      five_hour: {
        utilization: 41,
        resets_at: '2026-07-03T10:00:00Z',
        remaining_seconds: 3600
      },
      seven_day: {
        utilization: 56,
        resets_at: '2026-07-06T22:00:00Z',
        remaining_seconds: 300000
      }
    })

    const wrapper = mount(AccountUsageCell, {
      props: {
        account: makeAccount({
          id: 3002,
          platform: 'anthropic',
          type: 'oauth',
          extra: {}
        })
      },
      global: {
        stubs: {
          UsageProgressBar: {
            props: ['label', 'utilization', 'resetsAt', 'color'],
            template: '<div class="usage-bar">{{ label }}|{{ utilization }}</div>'
          },
          AccountQuotaInfo: true,
        }
      }
    })

    await flushPromises()

    expect(wrapper.text()).toContain('5h|41')
    expect(wrapper.text()).toContain('7d|56')
    expect(wrapper.text()).not.toContain('7d S')
    expect(wrapper.text()).not.toContain('7d F')
  })

  // 真实重置只由子组件负责；这里验证父列表投影与窗口用量的刷新边界。
  const resetStubs = {
    OpenAIQuotaResetCell: {
      name: 'OpenAIQuotaResetCell',
      props: ['account'],
      emits: ['quota-reset'],
      template: '<div><slot name="pre-actions" /><slot /></div>',
    },
    UsageProgressBar: {
      props: ['label', 'utilization'],
      template: '<div>{{ label }}|{{ utilization }}</div>',
    },
    AccountQuotaInfo: true,
  }
  const usedWindows = (percent: number): AccountUsageInfo => ({
    five_hour: { utilization: percent, resets_at: '2099-07-03T00:00:00Z', remaining_seconds: 3600 },
    seven_day: { utilization: percent, resets_at: '2099-07-09T00:00:00Z', remaining_seconds: 3600 },
  })
  const successfulReset = (account?: Account): OpenAIQuotaResetResult => ({
    code: 'reset', windows_reset: 2, cache_refreshed: true, account_state_recovered: true,
    quota: { fetched_at: 1770000000, rate_limit_reset_credits: { available_count: 1 } },
    account,
  })

  it('重置成功后转发恢复的账号并强制刷新 5h/7d，组件不因刷新被卸载', async () => {
    const account = makeAccount({ id: 9300, platform: 'openai', rate_limit_reset_at: '2099-07-03T00:00:00Z' })
    const updated = { ...account, rate_limit_reset_at: null, updated_at: '2026-09-24T00:00:00Z' }
    getUsage.mockResolvedValueOnce(usedWindows(100)).mockResolvedValueOnce(usedWindows(0))
    const wrapper = mount(AccountUsageCell, { props: { account }, global: { stubs: resetStubs } })
    await flushPromises()
    const resetCell = wrapper.getComponent(OpenAIQuotaResetCell)
    resetCell.vm.$emit('quota-reset', successfulReset(updated))
    await wrapper.setProps({ account: updated })
    await flushPromises()
    expect(wrapper.emitted('account-updated')).toEqual([[updated]])
    expect(getUsage).toHaveBeenCalledTimes(2)
    expect(getUsage).toHaveBeenLastCalledWith(9300, 'active', true)
    expect(wrapper.text()).toContain('5h|0')
    expect(wrapper.text()).toContain('7d|0')
    expect(wrapper.getComponent(OpenAIQuotaResetCell).vm).toBe(resetCell.vm)
    wrapper.unmount()
  })

  it('重置之后旧的主动查询结果不能覆盖新窗口', async () => {
    let resolveOld!: (usage: AccountUsageInfo) => void
    getUsage.mockResolvedValueOnce(usedWindows(100))
      .mockImplementationOnce(() => new Promise<AccountUsageInfo>((resolve) => { resolveOld = resolve }))
      .mockResolvedValueOnce(usedWindows(0))
    const wrapper = mount(AccountUsageCell, {
      props: { account: makeAccount({ id: 9301, platform: 'openai' }) }, global: { stubs: resetStubs },
    })
    await flushPromises()
    await wrapper.findAll('button').find(button => button.text() === 'admin.accounts.usageWindow.activeQuery')!.trigger('click')
    wrapper.getComponent(OpenAIQuotaResetCell).vm.$emit('quota-reset', successfulReset())
    await flushPromises()
    expect(wrapper.text()).toContain('5h|0')
    resolveOld(usedWindows(99))
    await flushPromises()
    expect(wrapper.text()).toContain('5h|0')
    expect(wrapper.text()).not.toContain('5h|99')
    expect(getUsage).toHaveBeenCalledTimes(3)
    wrapper.unmount()
  })

  it('桌面批量管理模式在重置后强制刷新用量，账号回写不再触发缓存查询', async () => {
    const requestBatchedUsage = vi.fn()
    const account = makeAccount({ id: 9302, platform: 'openai', quota_auto_paused: true })
    const updated = { ...account, quota_auto_paused: false, updated_at: '2026-09-24T00:00:00Z' }
    const wrapper = mount(AccountUsageCell, {
      props: { account, batchedUsage: { ...usedWindows(100), quota_auto_paused: true }, requestBatchedUsage },
      global: { stubs: resetStubs },
    })
    await flushPromises()
    requestBatchedUsage.mockClear()
    wrapper.getComponent(OpenAIQuotaResetCell).vm.$emit('quota-reset', successfulReset(updated))
    await wrapper.setProps({ account: updated })
    await flushPromises()
    expect(requestBatchedUsage).toHaveBeenCalledTimes(1)
    expect(requestBatchedUsage).toHaveBeenCalledWith(updated, { force: true })
    expect(getUsage).not.toHaveBeenCalled()
    // 批量请求仍在途或失败时，父层会保留旧 payload，子组件不能重新显示旧窗口。
    await wrapper.setProps({ batchedUsageLoading: true })
    expect(wrapper.text()).not.toContain('5h|100')
    expect(wrapper.text()).not.toContain('admin.accounts.usageWindow.quotaAutoPaused')
    await wrapper.setProps({ batchedUsageLoading: false, batchedUsageError: 'Failed' })
    expect(wrapper.text()).not.toContain('5h|100')
    expect(wrapper.text()).not.toContain('admin.accounts.usageWindow.quotaAutoPaused')
    await wrapper.setProps({ batchedUsage: { ...usedWindows(0), quota_auto_paused: false } })
    expect(wrapper.text()).toContain('5h|0')
    expect(wrapper.text()).toContain('7d|0')
    expect(wrapper.text()).not.toContain('admin.accounts.usageWindow.quotaAutoPaused')
    wrapper.unmount()
  })

  it('重置后缺少账号投影仍刷新用量但不伪造账号恢复状态', async () => {
    getUsage.mockResolvedValueOnce(usedWindows(100)).mockResolvedValueOnce(usedWindows(0))
    const wrapper = mount(AccountUsageCell, {
      props: { account: makeAccount({ id: 9303, platform: 'openai' }) }, global: { stubs: resetStubs },
    })
    await flushPromises()
    wrapper.getComponent(OpenAIQuotaResetCell).vm.$emit('quota-reset', successfulReset())
    await flushPromises()
    expect(wrapper.emitted('account-updated')).toBeUndefined()
    expect(getUsage).toHaveBeenLastCalledWith(9303, 'active', true)
    expect(wrapper.text()).toContain('5h|0')
    wrapper.unmount()
  })

  it('切换账号后旧的主动用量请求不能污染新账号', async () => {
    let resolveOld!: (usage: AccountUsageInfo) => void
    getUsage.mockResolvedValueOnce(usedWindows(40))
      .mockImplementationOnce(() => new Promise<AccountUsageInfo>((resolve) => { resolveOld = resolve }))
      .mockResolvedValueOnce(usedWindows(12))
    const wrapper = mount(AccountUsageCell, {
      props: { account: makeAccount({ id: 9304, platform: 'openai' }) }, global: { stubs: resetStubs },
    })
    await flushPromises()
    await wrapper.findAll('button').find(button => button.text() === 'admin.accounts.usageWindow.activeQuery')!.trigger('click')
    await wrapper.setProps({ account: makeAccount({ id: 9305, platform: 'openai' }) })
    await flushPromises()
    resolveOld(usedWindows(99))
    await flushPromises()
    expect(wrapper.text()).toContain('5h|12')
    expect(wrapper.text()).not.toContain('5h|99')
    expect(getUsage).toHaveBeenLastCalledWith(9305)
    wrapper.unmount()
  })
  // OpenAI 额度新鲜度：刷新失败不能把旧快照伪装成最新读取，仅本地统计时使用率显示未知。
  describe('OpenAI quota freshness', () => {
    const observedAt = '2026-11-11T03:33:55Z'
    const snapshot = (): AccountUsageInfo => ({
      source: 'passive',
      updated_at: observedAt,
      five_hour: null,
      seven_day: { utilization: 100, resets_at: null, remaining_seconds: 0 },
      seven_day_sonnet: null
    } as AccountUsageInfo)
    const stubs = {
      UsageProgressBar: {
        props: ['label', 'utilization'],
        template: '<div class="usage-bar">{{ label }}|{{ utilization }}</div>'
      }
    }
    const queryButton = (wrapper: ReturnType<typeof mount>) =>
      wrapper.findAll('button').find(button => button.text().includes('admin.accounts.usageWindow.activeQuery'))!

    it('marks a degraded HTTP 200 response as failed without hiding the last observation', async () => {
      getUsage.mockResolvedValue({
        ...snapshot(),
        error_code: 'quota_refresh_failed',
        error: 'Could not refresh quota'
      })
      const wrapper = mount(AccountUsageCell, {
        props: { account: makeAccount({ id: 8101, platform: 'openai', type: 'oauth' }) },
        global: { stubs }
      })
      await flushPromises()
      expect(wrapper.get('[role="alert"]').text()).toContain('quotaRefreshFailedCached')
      expect(wrapper.text()).toContain('7d|100')
      expect(wrapper.get('time').attributes('datetime')).toBe(observedAt)
      wrapper.unmount()
    })

    it('shows a failed manual refresh and clears the warning only after a successful retry', async () => {
      getUsage.mockResolvedValueOnce(snapshot()).mockRejectedValueOnce(new Error('401'))
      const wrapper = mount(AccountUsageCell, {
        props: { account: makeAccount({ id: 8102, platform: 'openai', type: 'oauth' }) },
        global: { stubs }
      })
      await flushPromises()
      await queryButton(wrapper).trigger('click')
      await flushPromises()
      expect(getUsage).toHaveBeenLastCalledWith(8102, 'active', true)
      expect(wrapper.get('[role="alert"]').text()).toContain('quotaRefreshFailedCached')
      expect(wrapper.text()).toContain('7d|100')
      expect(wrapper.get('time').attributes('datetime')).toBe(observedAt)

      const refreshedAt = '2026-11-12T15:08:56Z'
      getUsage.mockResolvedValueOnce({
        ...snapshot(), source: 'active', updated_at: refreshedAt,
        seven_day: { utilization: 0, resets_at: null, remaining_seconds: 0 }
      })
      await queryButton(wrapper).trigger('click')
      await flushPromises()
      expect(wrapper.find('[role="alert"]').exists()).toBe(false)
      expect(wrapper.text()).toContain('7d|0')
      expect(wrapper.get('time').attributes('datetime')).toBe(refreshedAt)
      wrapper.unmount()
    })

    it('shows local usage with an unknown percentage when no quota has been fetched', async () => {
      getUsage.mockResolvedValue({
        ...snapshot(), updated_at: null,
        seven_day: {
          utilization: 0,
          utilization_unknown: true,
          resets_at: null,
          remaining_seconds: 0,
          window_stats: { requests: 2, tokens: 100, cost: 0, standard_cost: 0, user_cost: 0 }
        },
        error_code: 'quota_refresh_failed', error: 'Could not refresh quota'
      })
      const wrapper = mount(AccountUsageCell, {
        props: { account: makeAccount({ id: 8104, platform: 'openai', type: 'oauth' }) }
      })
      await flushPromises()
      expect(wrapper.get('[role="alert"]').text()).toContain('quotaRefreshFailedUnknown')
      expect(wrapper.find('time').exists()).toBe(false)
      expect(wrapper.text()).toContain('2 req')
      expect(wrapper.text()).toContain('—')
      expect(wrapper.text()).not.toContain('0%')
      wrapper.unmount()
    })
  })
})
