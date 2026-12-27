import { describe, expect, it } from 'vitest'

import { formatImageBillingSize, formatImageSizeBreakdown, hasImageInputCost, hasImageInputTokens, textInputTokens } from '@/utils/imageUsage'

describe('imageUsage input helpers', () => {
  it('detects image input tokens and costs', () => {
    expect(hasImageInputTokens({ input_tokens: 371, image_input_tokens: 352 })).toBe(true)
    expect(hasImageInputTokens({ input_tokens: 19, image_input_tokens: 0 })).toBe(false)
    expect(hasImageInputCost({ image_input_cost: 0.002816 })).toBe(true)
    expect(hasImageInputCost({ image_input_cost: 0 })).toBe(false)
  })

  it('returns the text-only portion of total input tokens', () => {
    expect(textInputTokens({ input_tokens: 371, image_input_tokens: 352 })).toBe(19)
  })

  it('clamps malformed image input totals to zero text tokens', () => {
    expect(textInputTokens({ input_tokens: 10, image_input_tokens: 50 })).toBe(0)
  })
})

const t = (key: string) => key

describe('imageUsage 8K tier formatting', () => {
  it('recognizes 1K, 2K, 4K, 8K, and mixed as standard billing sizes', () => {
    for (const tier of ['1K', '2K', '4K', '8K', 'mixed']) {
      expect(formatImageBillingSize({ image_size: tier }, t)).toBe(tier)
    }
    expect(formatImageBillingSize({ image_size: 'custom' }, t)).toBe(
      'usage.imageSizeLegacyUnstandardized: custom'
    )
    expect(formatImageBillingSize({ image_size: null }, t)).toBe('usage.imageSizeNotRecorded')
  })

  it('includes 8K counts in image size breakdowns', () => {
    expect(formatImageSizeBreakdown({ image_size_breakdown: { '8K': 2 } })).toBe('8K x 2')
    expect(formatImageSizeBreakdown({ image_size_breakdown: { '4K': 1, '8K': 2 } })).toBe(
      '4K x 1, 8K x 2'
    )
  })
})
