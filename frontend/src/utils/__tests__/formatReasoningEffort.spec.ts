import { describe, expect, it } from 'vitest'

import { formatReasoningEffortMapping, reasoningEffortValuesEqual } from '@/utils/format'

describe('reasoning effort formatting', () => {
  it('保留持久推理请求档位及实际降档结果', () => {
    expect(formatReasoningEffortMapping('persistent', 'PERSISTENT')).toBe('Persistent')
    expect(formatReasoningEffortMapping('persistent', 'high')).toBe('Persistent → High')
    expect(formatReasoningEffortMapping(undefined, 'persistent')).toBe('Persistent')
    expect(reasoningEffortValuesEqual('persistent', 'none')).toBe(false)
  })

  it('treats compatible separators as the same value', () => {
    expect(reasoningEffortValuesEqual('x-high', 'X_HIGH')).toBe(true)
  })

  it('renders a requested-to-forwarded mapping', () => {
    expect(formatReasoningEffortMapping('max', 'xhigh')).toBe('Max → XHigh')
  })

  it('falls back to the effective value for legacy rows', () => {
    expect(formatReasoningEffortMapping(undefined, 'high')).toBe('High')
  })
})
