package service

import (
	"os"
	"testing"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/stretchr/testify/require"
)

// 使用随包价目验证同时包含 Token 和按图价格的型号，避免仅测试无目录的兜底路径。
func TestModelMarketplaceNanoBanana3MatchesSettlement(t *testing.T) {
	const model = "gemini-nano-banana-3"
	raw, err := os.ReadFile("../../resources/model-pricing/model_prices_and_context_window.json")
	require.NoError(t, err)
	cfg := &config.Config{}
	catalog := &PricingService{cfg: cfg}
	catalog.pricingData, err = catalog.parsePricingData(raw)
	require.NoError(t, err)
	require.NotNil(t, catalog.GetModelPricing(model))
	billing := NewBillingService(cfg, catalog)
	flat, groupPrice, channelPrice, channel8K, tokenPrice := .42, .55, .25, .31, .00001
	channel := &ChannelModelPricing{BillingMode: BillingModeImage, PerRequestPrice: &channelPrice,
		Intervals: []PricingInterval{{TierLabel: "8K", PerRequestPrice: &channel8K}}}
	modelPrice := ChannelModelPricing{Models: []string{model}, BillingMode: BillingModeImage, PerRequestPrice: &groupPrice}
	token := ChannelModelPricing{Models: []string{model}, BillingMode: BillingModeToken, InputPrice: &tokenPrice, OutputPrice: &tokenPrice}
	for _, tc := range []struct {
		name           string
		flat           *float64
		modelPrice     []ChannelModelPricing
		channel        *ChannelModelPricing
		want4K, want8K float64
		token          bool
	}{
		{name: "内置分辨率价格", want4K: .113, want8K: .3402},
		{name: "分组单档覆盖", flat: &flat, want4K: .113, want8K: flat},
		{name: "渠道尺寸档位", channel: channel, want4K: channelPrice, want8K: channel8K},
		{name: "分组尺寸价仅覆盖对应渠道档", flat: &flat, channel: channel, want4K: channelPrice, want8K: flat},
		{name: "分组逐模型价优先", flat: &flat, channel: channel, modelPrice: []ChannelModelPricing{modelPrice}, want4K: groupPrice, want8K: groupPrice},
		{name: "明确使用渠道Token计费", flat: &flat, channel: &token, token: true},
		{name: "明确使用分组Token计费", flat: &flat, channel: channel, modelPrice: []ChannelModelPricing{token}, token: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := &Group{ID: 501, Platform: PlatformGemini, RateMultiplier: 2, ImageRateIndependent: true,
				ImageRateMultiplier: .5, ImagePrice8K: tc.flat, ModelPricing: tc.modelPrice, AllowImageGeneration: true}
			cache := newEmptyChannelCache()
			cache.loadedAt = time.Now()
			cache.groupPlatform[group.ID] = group.Platform
			cache.channelByGroupID[group.ID] = &Channel{ID: 1, Status: StatusActive}
			if tc.channel != nil {
				cache.pricingByGroupModel[channelModelKey{groupID: group.ID, platform: group.Platform, model: model}] = tc.channel
			}
			channels := &ChannelService{}
			channels.cache.Store(cache)
			gw := &GatewayService{billingService: billing, resolver: NewModelPricingResolver(channels, billing)}
			market := NewModelMarketplaceService(nil, nil, gw, billing, nil, nil, nil)
			models := market.buildPublicModelsForGroup(t.Context(), group, []marketplaceModelDef{{ID: model}})
			require.Len(t, models, 1)
			quote := models[0].Pricing
			key := &APIKey{Group: group, GroupID: &group.ID}
			account := &Account{ID: 10, Platform: PlatformGemini, Type: AccountTypeAPIKey}
			result := &ForwardResult{Model: model, UpstreamModel: model, ImageCount: 1, ImageSize: "8K", Usage: ClaudeUsage{InputTokens: 40, OutputTokens: 2500}}
			charge := gw.calculateRecordUsageCost(t.Context(), result, key, account, model, model, "", "", group.RateMultiplier, group.ImageRateMultiplier, nil)
			require.NotNil(t, charge)
			require.Equal(t, quote.PricingMode, charge.BillingMode)
			if tc.token {
				require.Equal(t, "token", quote.PricingMode)
				require.InDelta(t, tokenPrice*group.RateMultiplier, quote.InputPricePerToken, 1e-10)
				require.InDelta(t, 40*quote.InputPricePerToken+2500*quote.OutputPricePerToken, charge.ActualCost, 1e-10)
				return
			}
			require.Equal(t, "image", quote.PricingMode)
			require.InDelta(t, tc.want4K*group.ImageRateMultiplier, quote.ImagePrice4K, 1e-10)
			require.InDelta(t, tc.want8K*group.ImageRateMultiplier, quote.ImagePrice8K, 1e-10)
			require.InDelta(t, quote.ImagePrice8K, charge.ActualCost, 1e-10)
		})
	}
}
