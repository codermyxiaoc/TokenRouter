//go:build unit

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/TokenFlux/TokenRouter/internal/pkg/apicompat"
	"github.com/TokenFlux/TokenRouter/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Messages 入口按产品名路由，日期快照保持固定，推理后缀不能升级为另一档。
func TestGPT63CompatAliases(t *testing.T) {
	const base = "gpt-6.3-astra"
	const dated = "gpt-6.3-astra-2026-12-11"
	for _, tc := range []struct{ alias, model, effort string }{
		{"openai/GPT-6.3-ASTRA", base, ""},
		{"openai/GPT-6.3-ASTRA-openai-compact", base, ""},
		{"GPT_6.3_ASTRA_2026_12_11", dated, ""},
		{"openai/" + dated, dated, ""},
		{"openai/GPT-6.3-ASTRA-xhigh", base, "xhigh"},
		{"GPT_6.3_ASTRA_MAX", base, "max"},
		{base + "-preview", base + "-preview", ""},
	} {
		t.Run(tc.alias, func(t *testing.T) {
			require.Equal(t, tc.model, NormalizeOpenAICompatRequestedModel(tc.alias))
			req := &apicompat.AnthropicRequest{Model: tc.alias}
			applyOpenAICompatModelNormalization(req)
			require.Equal(t, tc.model, req.Model)
			if tc.effort == "" {
				require.Nil(t, req.OutputConfig)
				return
			}
			converted, err := apicompat.AnthropicToResponses(req)
			require.NoError(t, err)
			require.NotNil(t, converted.Reasoning)
			require.Equal(t, tc.effort, openAICompatAnthropicReasoningEffort(req, tc.model, converted.Reasoning.Effort))
		})
	}
	req := &apicompat.AnthropicRequest{Model: base + "-xhigh", OutputConfig: &apicompat.AnthropicOutputConfig{Effort: "low"}}
	applyOpenAICompatModelNormalization(req)
	require.Equal(t, "low", req.OutputConfig.Effort)
}

// 无效尾项不能屏蔽正在生效的档位。历史档位仅供重放，不能触发拒绝或被改写。
func TestGPT63ConfigurationUpdateUsesLatestRecognizedEffort(t *testing.T) {
	for _, effort := range []string{"max", "disabled", "low"} {
		t.Run(effort, func(t *testing.T) {
			body := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"max"}},{"type":"configuration_update","reasoning":{"effort":"` + effort + `"}},{"type":"configuration_update","reasoning":{}},{"type":"configuration_update","reasoning":{"effort":"bogus"}}]}`)
			got, index := latestResponsesInputEffort(body)
			require.Equal(t, 1, index)
			require.Equal(t, effort, got)
			var parsed map[string]any
			require.NoError(t, json.Unmarshal(body, &parsed))
			require.Equal(t, effort, latestResponsesInputEffortFromMap(parsed))
			original, changed, err := ApplyOpenAIReasoningEffortPolicy(body, "high", nil, ReasoningEffortOverLimitDeny)
			require.False(t, changed)
			require.Equal(t, body, original)
			if effort == "low" {
				require.NoError(t, err)
				return
			}
			require.ErrorAs(t, err, new(*ReasoningEffortOverLimitError))
			capped, changed, err := ApplyOpenAIReasoningEffortPolicy(body, "high", nil, ReasoningEffortOverLimitDowngrade)
			require.NoError(t, err)
			require.True(t, changed)
			require.Equal(t, "max", gjson.GetBytes(capped, "input.0.reasoning.effort").Str)
			require.Equal(t, "high", gjson.GetBytes(capped, "input.1.reasoning.effort").Str)
			require.Equal(t, "bogus", gjson.GetBytes(capped, "input.3.reasoning.effort").Str)
			require.Equal(t, "high", *extractEffectiveOpenAIReasoningEffortFromBody(capped, body))
			require.NoError(t, json.Unmarshal(capped, &parsed))
			require.Equal(t, "high", *extractOpenAIReasoningEffort(parsed))
		})
	}
}

// 别名解析、HTTP 与 WebSocket 复用同一清理逻辑，不能影响历史输入和其他型号。
func TestGPT63FinalModelPolicy(t *testing.T) {
	ctx := context.WithValue(context.Background(), ctxkey.Group, &Group{Platform: PlatformOpenAI, MaxReasoningEffort: "high"})
	raw := []byte(`{"model":"alias","input":[{"role":"user","content":"temperature"},{"type":"configuration_update","reasoning":{"effort":"disabled"}}],"reasoning":{"experimental":{"persistent":{"deadline":"24h"},"other":true}},"temperature":1,"top_p":1,"include":["message.output_text.logprobs","reasoning.encrypted_content"]}`)
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"model_mapping": map[string]any{"alias": "gpt-6.3-astra"}}}
	out, err := prepareGPT63HTTP(ctx, nil, account, raw, "", false)
	require.NoError(t, err)
	require.JSONEq(t, `{"model":"alias","input":[{"role":"user","content":"temperature"},{"type":"configuration_update","reasoning":{"effort":"high"}}],"reasoning":{"effort":"high","experimental":{"other":true}},"include":["reasoning.encrypted_content"]}`, string(out))
	again, err := prepareGPT63Body(ctx, out, "gpt-6.3-astra")
	require.NoError(t, err)
	require.Equal(t, out, again)
	previous, err := prepareGPT63Body(ctx, raw, "gpt-6.2-astra")
	require.NoError(t, err)
	require.Equal(t, raw, previous)
	require.True(t, isOpenAIGPT63Model("gpt-6.3-astra-2026-12-11"))
	require.False(t, isOpenAIGPT63Model("gpt-6.3-astra-other"))
	for _, effort := range []string{"none", "minimal"} {
		_, err = prepareGPT63Body(ctx, []byte(`{"reasoning_effort":"`+effort+`"}`), "gpt-6.3-astra")
		require.Error(t, err)
	}
}

// 分组明确拒绝时保留原始请求，降档时不重复应用映射。
func TestGPT63PersistentCap(t *testing.T) {
	raw := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"}}`)
	rejected, changed, err := ApplyOpenAIReasoningEffortPolicy(raw, "high", nil, ReasoningEffortOverLimitDeny)
	require.Error(t, err)
	require.Equal(t, raw, rejected)
	require.False(t, changed)
	out, changed, err := ApplyOpenAIReasoningEffortPolicy(raw, "high", []ReasoningEffortMapping{{From: "high", To: "low"}}, ReasoningEffortOverLimitDowngrade)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "high", gjson.GetBytes(out, "reasoning.effort").String())
}

// 目录缺失和内置兜底均使用同一款产品的费率，不能带入 6.2 的超快档资格。
func TestGPT63PricesAndEligibility(t *testing.T) {
	services := []*BillingService{newTestBillingService(), NewBillingService(nil, newStubPricingServiceFromJSON(t, `{"unrelated":{"input_cost_per_token":1}}`))}
	for _, model := range []string{"gpt-6.3-astra", "gpt-6.3-astra-2026-12-11", "openai/gpt-6.3-astra-xhigh"} {
		require.False(t, openAIModelSupportsUltrafast(model))
		for _, svc := range services {
			for tier, multiplier := range map[string]float64{"": 1, "priority": 2} {
				cost, err := svc.CalculateCostUnified(CostInput{Model: model, Tokens: UsageTokens{InputTokens: 100, OutputTokens: 50, CacheCreationTokens: 40, CacheReadTokens: 20}, ServiceTier: tier, RateMultiplier: 1})
				require.NoError(t, err, model)
				require.InDelta(t, 800e-6*multiplier, cost.InputCost, 1e-12, model)
				require.InDelta(t, 2000e-6*multiplier, cost.OutputCost, 1e-12, model)
				require.InDelta(t, 400e-6*multiplier, cost.CacheCreationCost, 1e-12, model)
				require.InDelta(t, 8e-6*multiplier, cost.CacheReadCost, 1e-12, model)
			}
		}
	}
}

// 配置了模型别名时，普通账号按映射后目标冷却，透传账号按实际发出的名字冷却。
func TestForwardedModelCooldownAliasAndPassthrough(t *testing.T) {
	for _, passthrough := range []bool{true, false} {
		account := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"model_mapping": map[string]any{"alias": "gpt-6.3-astra"}}, Extra: map[string]any{"openai_passthrough": passthrough}}
		expected := "gpt-6.3-astra"
		if passthrough {
			expected = "alias"
		}
		require.Contains(t, account.modelRateLimitKeysForRequest(context.Background(), "alias"), expected)
	}
}

// 批量配置必须按最终地址判定，中转切回官方地址不能延用豁免。
func TestOpenAITierOverrideEffectiveAddress(t *testing.T) {
	a := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://relay.example/v1"}}
	input := &BulkUpdateAccountsInput{AccountIDs: []int64{1}, Extra: map[string]any{OpenAIIgnoreDefaultServiceTierDowngradeExtraKey: true}}
	settings, err := normalizeBulkOpenAISettings(input)
	require.NoError(t, err)
	targets := map[int64]*Account{1: a}
	require.NoError(t, validateBulkOpenAISettingsTargets(input, settings, targets))
	input.Credentials = map[string]any{"base_url": "https://API.OpenAI.com./v1"}
	require.Error(t, validateBulkOpenAISettingsTargets(input, settings, targets))
	input.Extra[OpenAIIgnoreDefaultServiceTierDowngradeExtraKey] = "true"
	require.Error(t, validateTierOverride(a, input.Extra))
}

// 前一个账号留下的故障信息不应使下一次本地档位错误进入换组逻辑。
func TestGPT63LocalErrorIsRequestScoped(t *testing.T) {
	for _, messages := range []bool{true, false} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		SetOpsUpstreamError(c, 429, "prior rate limit", "")
		account := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"model_mapping": map[string]any{"alias": "gpt-6.3-astra"}}}
		_, err := prepareGPT63HTTP(context.Background(), c, account, []byte(`{"model":"alias","reasoning":{"effort":"minimal"}}`), "", messages)
		require.Error(t, err)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.True(t, IsOpsRequestScopedError(c))
	}
}

func TestGPT63PersistentConfigurationUpdate(t *testing.T) {
	raw := []byte(`{"input":[{"type":"configuration_update","reasoning":{"experimental":{"persistent":{}}}},{"type":"configuration_update","reasoning":{"experimental":{"persistent":{"deadline":"24h"},"other":true}}},{"type":"message","reasoning":{"experimental":{"persistent":{}}}}]}`)
	_, err := limitGPT63Persistent(raw, "gpt-6.3-astra", "high", ReasoningEffortOverLimitDeny)
	require.ErrorAs(t, err, new(*ReasoningEffortOverLimitError))
	out, err := limitGPT63Persistent(raw, "gpt-6.3-astra", "high", ReasoningEffortOverLimitDowngrade)
	require.NoError(t, err)
	require.Equal(t, "high", gjson.GetBytes(out, "input.1.reasoning.effort").Str)
	require.False(t, gjson.GetBytes(out, "input.1.reasoning.experimental.persistent").Exists())
	require.True(t, gjson.GetBytes(out, "input.1.reasoning.experimental.other").Bool())
	require.True(t, gjson.GetBytes(out, "input.0.reasoning.experimental.persistent").Exists())
	require.True(t, gjson.GetBytes(out, "input.2.reasoning.experimental.persistent").Exists())
}
