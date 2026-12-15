package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/TokenFlux/TokenRouter/internal/pkg/jsonutil"
	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

func TestParseOpenAIResponsesIngressFields(t *testing.T) {
	body := []byte(`{
		"model": "gpt-6.2-astra",
		"stream": true,
		"service_tier": "fast",
		"previous_response_id": " resp_abc ",
		"reasoning": {"effort": " medium "},
		"reasoning_effort": " high ",
		"output_config": {"effort": " low "}
	}`)
	fields := parseOpenAIResponsesIngressFields(body)
	require.True(t, fields.ModelValid)
	require.Equal(t, "gpt-6.2-astra", fields.Model)
	require.True(t, fields.StreamValid)
	require.True(t, fields.Stream)
	require.Equal(t, "resp_abc", fields.PreviousResponseID)
	require.Equal(t, "medium", fields.ReasoningEffort)
	require.Equal(t, "high", fields.ReasoningEffortTop)
	require.Equal(t, "low", fields.OutputConfigEffort)

	tier, err := service.ValidateOpenAIServiceTierResult(fields.ServiceTier)
	require.NoError(t, err)
	require.Equal(t, "priority", tier)

	// 流式开关只接受布尔值。
	badStream := parseOpenAIResponsesIngressFields([]byte(`{"model":"gpt-6.2-astra","stream":"true"}`))
	require.True(t, badStream.ModelValid)
	require.False(t, badStream.StreamValid)

	// 缺少模型时仍单独记录流式开关。
	missingModel := parseOpenAIResponsesIngressFields([]byte(`{"stream":false}`))
	require.False(t, missingModel.ModelValid)
	require.True(t, missingModel.StreamValid)
	require.False(t, missingModel.Stream)

	// 转义字段名与原始字段名等价。
	escaped := parseOpenAIResponsesIngressFields([]byte(`{"\u006dodel":"gpt-6.2-astra","\u0073tream":true,"service_tier":"invalid"}`))
	require.True(t, escaped.ModelValid)
	require.Equal(t, "gpt-6.2-astra", escaped.Model)
	require.True(t, escaped.StreamValid)
	require.True(t, escaped.Stream)
	_, err = service.ValidateOpenAIServiceTierResult(escaped.ServiceTier)
	require.Error(t, err)

	// 顶层数组不能用内部对象填充路由字段。
	arr := parseOpenAIResponsesIngressFields([]byte(`[{"model":"x"}]`))
	require.False(t, arr.ModelValid)
	require.True(t, arr.StreamValid)

	// 解析器本身保持旧查询行为，直到找到首个实际包含档位的父对象。
	dupParent := parseOpenAIResponsesIngressFields([]byte(`{"model":"gpt-6.2-astra","reasoning":{},"reasoning":{"effort":"xhigh"},"output_config":null,"output_config":{"effort":"low"}}`))
	require.Equal(t, "xhigh", dupParent.ReasoningEffort)
	require.Equal(t, "low", dupParent.OutputConfigEffort)
}

// 入口扫描不得绕过公共读体阶段的路由与会话歧义拒绝。
func TestOpenAIResponsesIngressRejectsAmbiguousFields(t *testing.T) {
	for _, raw := range []string{
		`{"model":"a","\u006dodel":"b"}`,
		`{"model":"a","previous_response_id":"resp_a","Previous_Response_ID":"resp_b"}`,
		`{"model":"a","prompt_cache_key":"a","prompt_\u0063ache_key":"b"}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
		_, err := readLenientJSONRequestBodyWithPrealloc(req, nil)
		require.ErrorIs(t, err, jsonutil.ErrDuplicateField)
	}
}

// 客户端的最后一次配置更新先于顶层档位，改写后仍须保存原始请求值。
func TestOpenAIResponsesIngressPreservesRequestedEffort(t *testing.T) {
	body := []byte(`{"model":"gpt-6.1-sol","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"xhigh"}}]}`)
	fields := parseOpenAIResponsesIngressFields(body)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	key := &service.APIKey{Group: &service.Group{Platform: service.PlatformOpenAI, MaxReasoningEffort: "medium"}}
	updated, changed, err := applyOpenAIReasoningEffortPolicyForRequestWithFields(c, key, body, &fields)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "medium", gjson.GetBytes(updated, "input.0.reasoning.effort").String())
	require.Equal(t, "xhigh", gjson.GetBytes(body, "input.0.reasoning.effort").String())
	requested := service.RequestedReasoningEffortFromContext(c.Request.Context())
	require.NotNil(t, requested)
	require.Equal(t, "xhigh", *requested)
}

// 仅按字面值筛选会遗漏合法转义的工具输出，缺少调用标识时仍须拒绝。
func TestOpenAIResponsesIngressChecksEscapedFunctionOutput(t *testing.T) {
	h := &OpenAIGatewayHandler{}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	body := []byte(`{"input":[{"type":"function\u005fcall_output","output":"example"}]}`)
	require.False(t, h.validateFunctionCallOutputRequest(c, body, zap.NewNop()))
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Contains(t, recorder.Body.String(), "function_call_output requires call_id")
}
