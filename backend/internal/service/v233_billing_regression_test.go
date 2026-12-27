//go:build unit

package service

import (
	"testing"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/config"
	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

// 目录别名只提供基础价，同一公开名在不同分组必须使用本组价卡，不能污染目录或其他组。
func TestPricingCatalogAliasGroupAndChannelPrecedence(t *testing.T) {
	const model = "public-flash"
	cfg := &config.Config{}
	catalog := NewPricingService(cfg, nil)
	data, err := catalog.parsePricingData([]byte(`{
		"public-flash":{"alias_of":"deployment-flash"},
		"deployment-flash":{"alias_of":"gemini-4-neon"},
		"gemini-4-neon":{"input_cost_per_token":0.000003,"output_cost_per_token":0.000015}
	}`))
	require.NoError(t, err)
	catalog.pricingData = data
	billing := NewBillingService(cfg, catalog)
	cache := newEmptyChannelCache()
	for _, gid := range []int64{1, 2} {
		cache.channelByGroupID[gid] = &Channel{ID: gid, Status: StatusActive}
		cache.groupPlatform[gid] = PlatformGemini
		cache.pricingByGroupModel[channelModelKey{groupID: gid, platform: PlatformGemini, model: model}] = &ChannelModelPricing{
			Models: []string{model}, BillingMode: BillingModeToken, InputPrice: f64p(1e-6), OutputPrice: f64p(4e-6),
		}
	}
	cache.loadedAt = time.Now()
	channels := &ChannelService{}
	channels.cache.Store(cache)
	resolver := NewModelPricingResolver(channels, billing)
	free := &Group{ID: 1, Platform: PlatformGemini, ModelPricing: []ChannelModelPricing{{
		Models: []string{model}, BillingMode: BillingModeToken, InputPrice: f64p(0), OutputPrice: f64p(0),
	}}}
	for _, tc := range []struct {
		group  *Group
		source string
		want   float64
	}{
		{free, PricingSourceGroup, 0},
		{&Group{ID: 2, Platform: PlatformGemini}, PricingSourceChannel, 0.003},
		{&Group{ID: 3, Platform: PlatformGemini}, PricingSourceLiteLLM, 0.0105},
	} {
		resolved := resolver.Resolve(t.Context(), PricingInput{Model: model, Group: tc.group, GroupID: &tc.group.ID})
		require.Equal(t, tc.source, resolved.Source)
		cost, err := billing.CalculateCostUnified(CostInput{
			Ctx: t.Context(), Model: model, GroupID: &tc.group.ID, Group: tc.group, RateMultiplier: 2,
			Tokens: UsageTokens{InputTokens: 1000, OutputTokens: 500}, Resolver: resolver, Resolved: resolved,
		})
		require.NoError(t, err)
		require.InDelta(t, tc.want, cost.TotalCost, 1e-12)
		require.InDelta(t, 2*tc.want, cost.ActualCost, 1e-12)
	}
}

// 同一连接首轮出图、次轮只有预览和搜索。用量日志和实际结算命令必须逐轮对应。
func TestOpenAIWSImageAndSearchSubscriptionSettlement(t *testing.T) {
	const model = "gpt-image-2.5-sunburst"
	groupID := int64(233)
	logs := &openAIRecordUsageLogRepoStub{inserted: true}
	ledger := &openAIRecordUsageBillingRepoStub{}
	gateway := newOpenAIRecordUsageServiceForTest(logs, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	gateway.resolver = newOpenAIImageChannelPricingResolverForTest(t, groupID, model, 3)
	gateway.usageBillingRepo = ledger
	key := &APIKey{ID: 10, GroupID: &groupID, Group: &Group{
		ID: groupID, Platform: PlatformOpenAI, Hydrated: true, RateMultiplier: 1.3, SearchPricePer1k: f64p(10),
		ImageRateIndependent: true, ImageRateMultiplier: 2, ImageSubscriptionRatePriority: true,
	}}
	sub := &UserSubscription{ID: 99, Plan: &SubscriptionPlan{
		ID: 42, GroupIDs: []int64{groupID}, GroupRateMultipliers: map[int64]float64{groupID: 0.75},
	}}
	tracker := newOpenAIWSPassthroughImageTracker()
	for i, tc := range []struct {
		id, frame        string
		images, searches int
		want             float64
	}{
		{"first", `{"type":"response.completed","response":{"id":"first","output":[{"type":"image_generation_call","id":"img_1","status":"completed","size":"1024x1024","result":"AAA"}]}}`, 1, 0, 3},
		{"second", `{"type":"response.image_generation_call.partial_image","item_id":"img_2","partial_image_index":0,"partial_image_b64":"BBB"}`, 0, 2, 0.02},
	} {
		tracker.Observe(coderws.MessageText, []byte(tc.frame))
		count, sizes := tracker.CompleteTurn()
		require.Equal(t, tc.images, count)
		result := &OpenAIForwardResult{
			RequestID: tc.id, Model: model, Stream: true, OpenAIWSMode: true, ImageCount: count, ImageOutputSizes: sizes,
			Usage: OpenAIUsage{InputTokens: 100}, SearchCount: tc.searches,
		}
		require.NoError(t, gateway.RecordUsage(t.Context(), &OpenAIRecordUsageInput{
			Result: result, OriginalModel: model, BillingModelSource: BillingModelSourceRequested,
			APIKey: key, User: &User{ID: 20}, Account: &Account{ID: 30, Platform: PlatformOpenAI, Type: AccountTypeOAuth}, Subscription: sub,
		}))
		require.Equal(t, i+1, ledger.calls)
		require.NotNil(t, ledger.lastCmd)
		require.Equal(t, tc.images, ledger.lastCmd.ImageCount)
		require.InDelta(t, tc.want, ledger.lastCmd.BaseAmountUSD, 1e-12)
		require.InDelta(t, tc.want*0.75, ledger.lastCmd.BillableAmountUSD, 1e-12)
		require.NotNil(t, logs.lastLog)
		require.InDelta(t, tc.want*0.75, logs.lastLog.SubscriptionAmountUSD, 1e-12)
	}
}
