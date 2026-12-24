//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// 同一 Jev 公开型号有内置 Token 价时，分组或渠道按次价仍须与账本命令逐档一致。
func TestMarketplaceJevPerRequestQuoteMatchesBilling(t *testing.T) {
	const model = "jev-1.14"
	normal, first, free, scale := 0.19, 0.07, 0.0, 1.5
	maxFirst, maxFree := 100, 200
	card := ChannelModelPricing{
		Platform: PlatformTypeSafe, Models: []string{model}, BillingMode: BillingModePerRequest,
		PerRequestPrice: &normal, PriceMultiplier: &scale,
		Intervals: []PricingInterval{
			{MinTokens: 0, MaxTokens: &maxFirst, PerRequestPrice: &first},
			{MinTokens: 100, MaxTokens: &maxFree, PerRequestPrice: &free},
		},
	}
	for _, source := range []string{"group", "channel"} {
		t.Run(source, func(t *testing.T) {
			group := &Group{ID: 42, Platform: PlatformTypeSafe, Status: StatusActive, RateMultiplier: 2, ImageRateIndependent: true, ImageRateMultiplier: 8}
			channel := Channel{ID: 501, Status: StatusActive, ModelPricing: []ChannelModelPricing{card}}
			if source == "group" {
				group.ModelPricing = []ChannelModelPricing{card}
				// 分组条目应覆盖冲突的渠道单价和区间。
				channel.ModelPricing[0].PerRequestPrice = &free
				channel.ModelPricing[0].Intervals = nil
			}
			logs := &openAIRecordUsageLogRepoStub{inserted: true}
			svc := newOpenAIRecordUsageServiceForTest(logs, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
			svc.channelService = newRequestableModelsChannelService(group.ID, group.Platform, channel)
			svc.resolver = NewModelPricingResolver(svc.channelService, svc.billingService)
			gateway := &GatewayService{resolver: svc.resolver, billingService: svc.billingService, channelService: svc.channelService}
			market := NewModelMarketplaceService(nil, nil, gateway, svc.billingService, nil, nil, nil)
			models := market.buildPublicModelsForGroup(t.Context(), group, []marketplaceModelDef{{ID: model}})
			require.Len(t, models, 1)
			quote := models[0].Pricing
			require.Equal(t, "per_request", quote.PricingMode)
			require.Equal(t, "priced", quote.PriceStatus)
			require.Zero(t, quote.InputPricePerToken)
			require.NotNil(t, quote.PerRequestPrice)
			require.InDelta(t, 0.57, *quote.PerRequestPrice, 1e-10)
			require.Len(t, quote.ContextIntervals, 2)
			for i, tier := range quote.ContextIntervals {
				require.Equal(t, card.Intervals[i].MinTokens, tier.MinTokens)
				require.Equal(t, card.Intervals[i].MaxTokens, tier.MaxTokens)
				require.NotNil(t, tier.PerRequestPrice)
			}
			require.InDelta(t, 0.21, *quote.ContextIntervals[0].PerRequestPrice, 1e-10)
			require.Zero(t, *quote.ContextIntervals[1].PerRequestPrice)
			key := &APIKey{ID: 12, GroupID: &group.ID, Group: group, BillingMode: APIKeyBillingModeBalance}
			for _, tc := range []struct {
				name  string
				input int
				price *float64
			}{
				{"区间上界", 100, quote.ContextIntervals[0].PerRequestPrice},
				{"零价区间", 101, quote.ContextIntervals[1].PerRequestPrice},
				{"默认价格", 201, quote.PerRequestPrice},
			} {
				err := svc.RecordUsage(t.Context(), &OpenAIRecordUsageInput{
					Result: &OpenAIForwardResult{RequestID: source + tc.name, Model: model, BillingModel: model, UpstreamModel: "jev-1.13-free", UpstreamEndpoint: "/v1/systemone", Usage: OpenAIUsage{InputTokens: tc.input, OutputTokens: 3}},
					APIKey: key, User: &User{ID: 22}, Account: &Account{ID: 32, Platform: PlatformTypeSafe, Type: AccountTypeAPIKey},
				})
				require.NoError(t, err)
				cmd := requireOpenAIRecordUsageBillingRepoStub(t, svc).lastCmd
				require.NotNil(t, cmd)
				require.InDelta(t, *tc.price, cmd.BillableAmountUSD, 1e-10, tc.name)
				require.InDelta(t, *tc.price, logs.lastLog.ActualCost, 1e-10, tc.name)
			}
		})
	}
}
