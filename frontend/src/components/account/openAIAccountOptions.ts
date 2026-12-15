// 配置只从本地管理员已保存的账号回填。新账号、批量导入和旧版账号默认不消费重置卡。
export type ResetWindow = '5h' | '7d'
export interface OpenAIAccountOptions {
  latestInstructions: boolean
  autoReset: boolean
  windows: Record<ResetWindow, { selected: boolean; percent: number }>
}

function percent(value: unknown) {
  return typeof value === 'number' && value > 0 && value <= 1
    ? Math.round(value * 1000) / 10
    : 100
}

export function readOpenAIAccountOptions(extra?: Record<string, unknown> | null): OpenAIAccountOptions {
  return {
    latestInstructions: extra?.codex_latest_instructions_enabled === true,
    autoReset: extra?.openai_auto_reset_credit_enabled === true,
    windows: {
      '5h': { selected: extra?.auto_reset_credit_5h_disabled !== true, percent: percent(extra?.auto_reset_credit_5h_threshold) },
      '7d': { selected: extra?.auto_reset_credit_7d_disabled !== true, percent: percent(extra?.auto_reset_credit_7d_threshold) }
    }
  }
}

export function validAutoReset(options: OpenAIAccountOptions) {
  if (!options.autoReset) return true
  const chosen = Object.values(options.windows).filter(w => w.selected)
  return chosen.length > 0 && chosen.every(w => Number.isFinite(w.percent) && w.percent >= 0.1 && w.percent <= 100)
}

// 窗口开关仅选择触发条件，不决定上游重置范围。账号状态只由服务端写回。
export function applyOpenAIAccountOptions(extra: Record<string, unknown>, options: OpenAIAccountOptions, oauth: boolean) {
  if (options.latestInstructions) extra.codex_latest_instructions_enabled = true
  else delete extra.codex_latest_instructions_enabled
  delete extra.codex_auto_reset_credit_state
  delete extra.auto_reset_credit_enabled
  if (oauth && options.autoReset) extra.openai_auto_reset_credit_enabled = true
  else delete extra.openai_auto_reset_credit_enabled
  for (const key of ['5h', '7d'] as const) {
    const window = options.windows[key]
    const disabledKey = `auto_reset_credit_${key}_disabled`
    const thresholdKey = `auto_reset_credit_${key}_threshold`
    if (oauth && options.autoReset) {
      extra[disabledKey] = !window.selected
      extra[thresholdKey] = window.selected ? window.percent / 100 : 1
    } else {
      delete extra[disabledKey]
      delete extra[thresholdKey]
    }
  }
}
