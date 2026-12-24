package dto

import (
	"encoding/json"
	"testing"

	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/stretchr/testify/require"
)

// 默认价与分层价中的零不能被省略，也不能把按次字段混入 Token 价卡。
func TestModelMarketplaceRequestPriceJSON(t *testing.T) {
	zero, paid, maxTokens := 0.0, 0.19, 100
	price := service.ModelDisplayPricing{PricingMode: "per_request", PriceStatus: "priced", PerRequestPrice: &zero, ContextIntervals: []service.ModelDisplayPricingInterval{
		{MinTokens: 0, MaxTokens: &maxTokens, PerRequestPrice: &paid},
		{MinTokens: 100, PerRequestPrice: &zero},
	}}
	encoded, err := json.Marshal(modelMarketplacePricingFromService(price))
	require.NoError(t, err)
	require.JSONEq(t, `{"pricing_mode":"per_request","price_status":"priced","per_request_price":0,"context_intervals":[{"min_tokens":0,"max_tokens":100,"per_request_price":0.19},{"min_tokens":100,"per_request_price":0}]}`, string(encoded))
	encoded, err = json.Marshal(modelMarketplacePricingFromService(service.ModelDisplayPricing{PricingMode: "token", PriceStatus: "priced", InputPricePerToken: 0.002}))
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "per_request_price")
}
