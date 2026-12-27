//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWSPassthroughUsageMeta_InitFromFirstFrame_MappedModelCandidate(t *testing.T) {
	body := []byte(`{"type":"response.create","model":"sol","reasoning":{"effort":"max"}}`)

	meta := newOpenAIWSPassthroughUsageMeta("sol", body)
	meta.initFromFirstFrame(body, "gpt-5.6-sol")

	got := meta.reasoningEffort.Load()
	require.NotNil(t, got, "reasoning effort should be set")
	require.Equal(t, "max", *got, "mapped model gpt-5.6-sol should preserve max")
}

func TestWSPassthroughUsageMeta_InitFromFirstFrame_NonGPT56RecordsExplicitMax(t *testing.T) {
	body := []byte(`{"type":"response.create","model":"deepseek-v4-flash","reasoning":{"effort":"max"}}`)

	meta := newOpenAIWSPassthroughUsageMeta("deepseek-v4-flash", body)
	meta.captureRequestedReasoningEffort(body, "deepseek-v4-flash")
	meta.initFromFirstFrame(body, "deepseek/deepseek-v4-flash-0731")

	got := meta.reasoningEffort.Load()
	require.NotNil(t, got, "显式 max 应按实际请求记录")
	require.Equal(t, "max", *got)
	requested := meta.requestedReasoningEffort.Load()
	require.NotNil(t, requested)
	require.Equal(t, "max", *requested, "策略改写前的档位必须单独保留")
}

func TestWSPassthroughUsageMeta_CaptureRequestedReasoningEffortPreservesNone(t *testing.T) {
	body := []byte(`{"type":"response.create","model":"gpt-6-astra","reasoning":{"effort":"none"}}`)

	meta := newOpenAIWSPassthroughUsageMeta("gpt-6-astra", body)
	meta.captureRequestedReasoningEffort(body, "gpt-6-astra")

	requested := meta.requestedReasoningEffort.Load()
	require.NotNil(t, requested)
	require.Equal(t, "none", *requested, "映射前的 none 必须保留为客户端原始档位")
}

func TestWSPassthroughUsageMeta_UpdateFromResponseCreate_MappedModelCandidate(t *testing.T) {
	body := []byte(`{"type":"response.create","model":"sol","reasoning":{"effort":"max"}}`)

	meta := newOpenAIWSPassthroughUsageMeta("sol", body)
	meta.updateFromResponseCreate(body, "gpt-5.6-sol", "sol")

	got := meta.reasoningEffort.Load()
	require.NotNil(t, got)
	require.Equal(t, "max", *got, "mapped model should preserve max on multi-turn update")
}

func TestWSPassthroughUsageMeta_GPT63PersistentAndDowngradedAlias(t *testing.T) {
	original := []byte(`{"type":"response.create","model":"public","reasoning":{"effort":"disabled"}}`)
	downgraded := []byte(`{"type":"response.create","model":"gpt-6.3-astra","reasoning":{"effort":"high"}}`)

	meta := newOpenAIWSPassthroughUsageMeta("public", original)
	meta.initFromFirstFrame(downgraded, "gpt-6.3-astra")
	meta.captureRequestedReasoningEffort(original, "gpt-6.3-astra")

	require.NotNil(t, meta.requestedReasoningEffort.Load())
	require.Equal(t, "persistent", *meta.requestedReasoningEffort.Load())
	require.NotNil(t, meta.reasoningEffort.Load())
	require.Equal(t, "high", *meta.reasoningEffort.Load())

	// 后续轮次省略模型时沿用会话的映射目标。
	followUp := []byte(`{"type":"response.create","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`)
	meta.captureRequestedReasoningEffort(followUp, "gpt-6.3-astra", "public")
	meta.updateFromResponseCreate(followUp, "gpt-6.3-astra", "public")

	require.NotNil(t, meta.requestedReasoningEffort.Load())
	require.Equal(t, "persistent", *meta.requestedReasoningEffort.Load())
	require.NotNil(t, meta.reasoningEffort.Load())
	require.Equal(t, "persistent", *meta.reasoningEffort.Load())

	// 未声明档位时，不应把映射后的型号后缀当成原始请求。
	plainFollowUp := []byte(`{"type":"response.create","model":"public","input":"hi"}`)
	meta.captureRequestedReasoningEffort(plainFollowUp, "gpt-5.4-max", "public")
	require.Nil(t, meta.requestedReasoningEffort.Load())
}
