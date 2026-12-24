import type { MarketplaceModelPricing } from '@/types'

type Translate = (key: string) => string

function isPrice(value?: number): value is number {
  return typeof value === 'number' && Number.isFinite(value) && value >= 0
}

// 与后端的上下文计费边界一致，最小值不含，最大值包含。金额已乘倍率，不再换算为百万 Token 价。
export function requestPricingRows(pricing: MarketplaceModelPricing, t: Translate, formatPrice: (value: number) => string) {
  if (pricing.pricing_mode !== 'per_request' || pricing.price_status !== 'priced') return []

  const perRequest = (price: number) => `${formatPrice(price)} ${t('marketplace.perRequest')}`
  const rows = (pricing.context_intervals ?? []).flatMap(({ min_tokens, max_tokens, per_request_price }, index) => {
    if (!isPrice(per_request_price)) return []
    const range = max_tokens == null
      ? `> ${min_tokens.toLocaleString()}`
      : `${(min_tokens + 1).toLocaleString()}–${max_tokens.toLocaleString()}`
    return [{ key: `request-${index}`, label: `${range} Token`, value: perRequest(per_request_price) }]
  })

  if (isPrice(pricing.per_request_price)) {
    rows.push({
      key: 'request-default',
      label: t(rows.length ? 'marketplace.requestFallback' : 'marketplace.requestPricing'),
      value: perRequest(pricing.per_request_price),
    })
  }
  return rows
}
