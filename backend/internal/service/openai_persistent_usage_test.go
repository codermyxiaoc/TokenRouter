//go:build unit

package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// 相同请求的原始 JSON、解码对象及请求视图必须记录相同档位。
func TestGPT63PersistentUsageInputs(t *testing.T) {
	for _, body := range []string{
		`{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"}}`,
		`{"model":"gpt-6.3-astra-2026-12-11","reasoning_effort":"DISABLED"}`,
		`{"model":"gpt-6.3-astra","tools":[{"type":"clock"}],"reasoning":{"summary":"auto","experimental":{"persistent":{"deadline":"24h"}}}}`,
	} {
		var parsed map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &parsed))
		got := CanonicalRequestedReasoningEffort([]byte(body))
		require.NotNil(t, got, body)
		require.Equal(t, "persistent", *got, body)
		gotMap := CanonicalRequestedReasoningEffortFromReqBody(parsed)
		require.NotNil(t, gotMap, body)
		require.Equal(t, "persistent", *gotMap, body)
	}
	require.Nil(t, CanonicalRequestedReasoningEffort([]byte(`{"model":"gpt-6.2-astra","reasoning":{"effort":"disabled"}}`)))
	require.Nil(t, CanonicalRequestedReasoningEffort([]byte(`{"model":"gpt-6.2-astra","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`)))
	require.Nil(t, CanonicalRequestedReasoningEffort([]byte(`{"model":"gpt-6.3-astra","output_config":{"effort":"disabled"}}`)))

	mixedBody := []byte(`{"model":"gpt-6.3-astra","output_config":{"effort":"low"},"reasoning":{"effort":"low","experimental":{"persistent":{"deadline":"24h"}}}}`)
	mixedReq := CanonicalRequestedReasoningEffort(mixedBody)
	require.NotNil(t, mixedReq)
	require.Equal(t, "persistent", *mixedReq)
	view := newOpenAIRequestView(mixedBody)
	mixedFwd := extractOpenAIReasoningEffortFromView(&view, "gpt-6.3-astra")
	require.NotNil(t, mixedFwd)
	require.Equal(t, "persistent", *mixedFwd)

	flatResp := ExtractResponsesReasoningEffortFromBody([]byte(`{"model":"gpt-6.3-astra","reasoning_effort":"disabled"}`), "gpt-6.3-astra")
	require.NotNil(t, flatResp)
	require.Equal(t, "persistent", *flatResp)

	require.Nil(t, ResolveRequestedReasoningEffort([]byte(`{"type":"response.create","model":"public","input":"hi"}`), "public", "gpt-5.4-max"))
	require.Nil(t, ResolveRequestedReasoningEffort([]byte(`{"type":"response.create","model":"gpt-5.4-max","input":"hi"}`), "public", "gpt-5.4-max"))
	wsPersistent := ResolveRequestedReasoningEffort([]byte(`{"type":"response.create","model":"public","reasoning":{"effort":"disabled"}}`), "public", "gpt-6.3-astra")
	require.NotNil(t, wsPersistent)
	require.Equal(t, "persistent", *wsPersistent)
}

// 别名按最终目标确认标记，保留策略降档前后的两个值。
func TestGPT63PersistentUsageMappedTarget(t *testing.T) {
	body := []byte(`{"model":"alias","reasoning":{"effort":"low","experimental":{"persistent":{}}}}`)
	ctx := WithRequestedReasoningEffortFromBody(context.Background(), body, "alias")
	require.Equal(t, "persistent", *RequestedReasoningEffortFromContextForModels(ctx, "gpt-6.3-astra", "alias"))
	require.Equal(t, "low", *RequestedReasoningEffortFromContextForModels(ctx, "gpt-6.2-astra", "alias"))
	for _, tc := range []struct{ input, expected string }{
		{`[{"type":"configuration_update","reasoning":{"experimental":{"persistent":{}}}}]`, "persistent"},
		{`[{"type":"configuration_update","reasoning":{"effort":"disabled"}},{"type":"configuration_update","reasoning":{"effort":"medium"}}]`, "medium"},
	} {
		wire := []byte(`{"model":"gpt-6.3-astra","input":` + tc.input + `}`)
		require.Equal(t, tc.expected, *CanonicalRequestedReasoningEffort(wire))
		require.Equal(t, tc.expected, *extractOpenAIReasoningEffortFromBody(wire))
		view := newOpenAIRequestView(wire)
		require.Equal(t, tc.expected, *extractOpenAIReasoningEffortFromView(&view))
	}
}
