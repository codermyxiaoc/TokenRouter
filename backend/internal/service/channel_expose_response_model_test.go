//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 默认关闭，字符串、数字及嵌套配置均不能代替布尔授权。
func TestChannelIsResponseModelExposed(t *testing.T) {
	require.False(t, (*Channel)(nil).IsResponseModelExposed())
	require.False(t, (&Channel{}).IsResponseModelExposed())
	for _, disabled := range []any{nil, false, "true", 1, map[string]any{"openai": true}} {
		require.False(t, (&Channel{FeaturesConfig: map[string]any{"expose_response_model": disabled}}).IsResponseModelExposed())
	}
	require.True(t, (&Channel{FeaturesConfig: map[string]any{"expose_response_model": true}}).IsResponseModelExposed())
}

// 上游模型与请求模型、账号最终发送模型均不相同时，只允许记录明确声明的值。
func TestChannelResponseModelRecordUsage(t *testing.T) {
	ctx := context.Background()
	groupID := int64(11)
	for _, enabled := range []bool{false, true} {
		svc := &ChannelService{}
		svc.cache.Store(populateChannelCache([]Channel{{
			ID: 7, Status: StatusActive, GroupIDs: []int64{groupID},
			FeaturesConfig: map[string]any{"expose_response_model": enabled},
		}}, map[int64]string{groupID: PlatformOpenAI}))
		mapping, _ := svc.ResolveChannelMappingAndRestrict(ctx, &groupID, "gpt-5")
		fields := mapping.ToUsageFields("gpt-5", "sent-model")
		require.Equal(t, enabled, fields.ExposeResponseModel)
		for _, invalid := range []string{"", " ", "a→b", "a->b", "invalid\x00model", "a\nb"} {
			require.Nil(t, fields.responseModel(invalid))
		}
		for _, declared := range []string{"", "reported-model"} {
			regular := &openAIRecordUsageLogRepoStub{inserted: true}
			openai := &openAIRecordUsageLogRepoStub{inserted: true}
			key := &APIKey{ID: 1}
			user := &User{ID: 2}
			account := &Account{ID: 3}
			gateway := newGatewayRecordUsageServiceForTest(regular, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{})
			require.NoError(t, gateway.RecordUsage(ctx, &RecordUsageInput{
				Result: &ForwardResult{
					RequestID: "resp-model", Model: "gpt-5", UpstreamModel: "sent-model",
					UpstreamResponseModel: declared, Usage: ClaudeUsage{InputTokens: 10, OutputTokens: 6},
				},
				APIKey: key, User: user, Account: account, ChannelUsageFields: fields,
			}))
			openAIGateway := newOpenAIRecordUsageServiceForTest(openai, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
			require.NoError(t, openAIGateway.RecordUsage(ctx, &OpenAIRecordUsageInput{
				Result: &OpenAIForwardResult{
					RequestID: "resp-model-openai", Model: "gpt-5", UpstreamModel: "sent-model",
					UpstreamResponseModel: declared, Usage: OpenAIUsage{InputTokens: 10, OutputTokens: 6},
				},
				APIKey: key, User: user, Account: account, ChannelUsageFields: fields,
			}))
			for _, log := range []*UsageLog{regular.lastLog, openai.lastLog} {
				require.NotNil(t, log)
				require.Equal(t, "gpt-5", log.RequestedModel)
				require.Equal(t, "sent-model", *log.UpstreamModel)
				if enabled && declared != "" {
					require.Equal(t, &declared, log.UpstreamResponseModel)
				} else {
					require.Nil(t, log.UpstreamResponseModel)
				}
			}
		}
	}
}

// 每次尝试重新观测，冲突声明须有明确的终态才能展示。
func TestChannelResponseModelObservation(t *testing.T) {
	c := &gin.Context{}
	observer := beginUpstreamResponseModelObservation(c)
	observer.ObserveOpenAI([]byte(`{"response":{"model":"first"}}`), "response.created")
	observer.ObserveOpenAI([]byte(`{"response":{"model":"second"}}`), "response.in_progress")
	require.Empty(t, observedUpstreamResponseModel(c))
	observer.ObserveOpenAI([]byte(`{"response":{"model":"final"}}`), "response.completed")
	require.Equal(t, "final", observedUpstreamResponseModel(c))
	observer.ObserveServiceTier("priority", true)
	nextTurn := beginWSResponseModelObservation(c)
	require.Empty(t, nextTurn.displayModel())
	require.Empty(t, nextTurn.ServiceTier())
	require.Equal(t, "priority", observer.ServiceTier(), "新一轮不能回写已完成的上一轮")
	beginUpstreamResponseModelObservation(c)
	observeAnthropicResponseModel(c, []byte(`{"model":12}`))
	require.Empty(t, observedUpstreamResponseModel(c))
	observeAnthropicResponseModel(c, []byte(`{"message":{"model":"claude-2026"}}`))
	require.Equal(t, "claude-2026", observedUpstreamResponseModel(c))
	beginUpstreamResponseModelObservation(c)
	observeGeminiResponseModel(c, []byte(`{"response":{"modelVersion":"gemini-v"}}`))
	require.Equal(t, "gemini-v", observedUpstreamResponseModel(c))
}
