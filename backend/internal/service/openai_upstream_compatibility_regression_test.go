//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/TokenFlux/TokenRouter/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 使用同一原始请求验证 HTTP 桥和原生 WS 对工具标识的不同约束。
func TestOpenAICompatibilityWSAdditionalTools(t *testing.T) {
	a := &Account{Type: AccountTypeOAuth, Platform: PlatformOpenAI}
	const id = "at_12345678-1234-1234-1234-123456789abc"
	body := []byte(`{"model":"gpt-6.2-astra","input":[{"type":"additional_tools","id":"` + id + `","tools":[]}],"tools":[null,{"type":"none"},{"type":"function","name":"ok"}],"tool_choice":"none"}`)
	norm, _, err := normalizeOpenAIResponsesWebSocketCompatibilityBody(body, a, false)
	require.NoError(t, err)
	require.Equal(t, id, gjson.GetBytes(norm, "input.0.id").Str)
	require.Equal(t, "ok", gjson.GetBytes(norm, "tools.0.name").Str)
	require.Equal(t, "none", gjson.GetBytes(norm, "tool_choice").Str)
	bridged, err := compactOpenAIWSHTTPBridgeAdditionalToolsIDs(a, norm)
	require.NoError(t, err)
	require.Equal(t, normalizeCodexAdditionalToolsID(id), gjson.GetBytes(bridged, "input.0.id").Str)
	require.NotEqual(t, id, normalizeCodexAdditionalToolsID(id))
}

func TestOpenAICompatibilityInputLimits(t *testing.T) {
	raw := []byte(`{"max_output_tokens":512,"max_tool_calls":2,"prompt_cache_breakpoint":{},"input":[{"type":"message","role":"user","prompt_cache_breakpoint":true,"content":[{"type":"input_text","text":"prompt_cache_breakpoint","prompt_cache_breakpoint":true}]}]}`)
	for _, compact := range []bool{false, true} {
		got, _, err := normalizeOpenAIPassthroughOAuthBody(raw, compact)
		require.NoError(t, err)
		require.Equal(t, !compact, gjson.GetBytes(got, "max_output_tokens").Exists())
		for _, field := range []string{"max_tool_calls", "prompt_cache_breakpoint", "input.0.prompt_cache_breakpoint", "input.0.content.0.prompt_cache_breakpoint"} {
			require.False(t, gjson.GetBytes(got, field).Exists(), field)
		}
		require.Equal(t, "prompt_cache_breakpoint", gjson.GetBytes(got, "input.0.content.0.text").Str)
	}
	for _, key := range []string{"max_tool_calls", "max_output_tokens", "input[0].content[0].prompt_cache_breakpoint"} {
		got, _, changed, err := normalizeOpenAIResponsesRejectedFieldRetryBody(400, raw, []byte(`{"error":{"code":"unsupported_parameter","param":"`+key+`","message":"Unsupported parameter: `+key+`"}}`))
		require.NoError(t, err)
		require.True(t, changed, key)
		require.False(t, gjson.GetBytes(got, strings.ReplaceAll(key, "[0]", ".0")).Exists())
	}

	// 即使明确拒绝兼容字段，只要同一返回已有计量或图片便不能重发。
	for _, evidence := range []string{
		`"usage":{"input_tokens":1}`,
		`"output":[{"type":"image_generation_call","result":"completed"}]`,
	} {
		_, _, changed, err := normalizeOpenAIResponsesRejectedFieldRetryBody(400, raw, []byte(`{"error":{"code":"unsupported_parameter","param":"max_output_tokens","message":"Unsupported parameter: max_output_tokens"},`+evidence+"}"))
		require.NoError(t, err)
		require.False(t, changed)
	}
}

func TestOpenAICompatibilityDeterministicError(t *testing.T) {
	raw := []byte(`{"type":"response.failed","response":{"error":{"type":"invalid_request_error","code":"invalid_value","param":"input","message":"Invalid input"}}}`)
	require.False(t, openAIStreamFailedEventShouldFailover(raw, "Invalid input"))
	require.False(t, isOpenAIStreamDeterministicClientError([]byte(`{"error":{"type":"invalid_request_error","code":"rate_limit_error"}}`), ""))
	for _, pass := range []bool{false, true} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		response := &http.Response{StatusCode: 200, Header: http.Header{}}
		svc := &OpenAIGatewayService{cfg: &config.Config{}}
		a := &Account{ID: 12, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
		body := append([]byte("data: "), raw...)
		var err error
		if pass {
			_, err = svc.handlePassthroughSSEToJSON(response, c, a, body, "gpt-5.4", "gpt-5.4")
		} else {
			_, err = svc.handleSSEToJSON(context.Background(), response, c, a, body, "gpt-5.4", "gpt-5.4")
		}
		require.Error(t, err)
		require.Equal(t, 400, rec.Code)
		require.True(t, IsOpsRequestScopedError(c))
		require.Equal(t, "input", gjson.Get(rec.Body.String(), "error.param").Str)
	}
}

// 收到计量后上游停止输出时，读间隔上限必须保留用量并结束行泵。
func TestOpenAICompatibilityChatIdle(t *testing.T) {
	cfg := &config.Config{}
	cfg.Gateway.StreamDataIntervalTimeout = 1
	s := &OpenAIGatewayService{cfg: cfg}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	r, w := io.Pipe()
	defer w.Close()
	go func() {
		_, _ = io.WriteString(w, "data: "+`{"choices":[],"usage":{"prompt_tokens":8,"completion_tokens":2}}`+"\n\n")
	}()
	st := s.scanCCStream(c, &http.Response{Body: r, Header: http.Header{}}, "chat", "r", time.Now(), false, func(*apicompat.ChatCompletionsChunk) {})
	require.ErrorIs(t, st.Err, errAnthropicNativeStreamIdle)
	require.Equal(t, 8, st.Usage.InputTokens)
	require.Equal(t, 2, st.Usage.OutputTokens)
}

func TestOpenAICompatibilityMappedImageModel(t *testing.T) {
	require.True(t, isClaudeCodexImageInputFallbackModel("us.anthropic.claude-sonnet-4-6"))
	require.False(t, isClaudeCodexImageInputFallbackModel("anthropic/third-party"))
	require.True(t, officialMiniMaxCodexImageInput(&Account{Platform: PlatformMiniMax, Type: AccountTypeAPIKey}, "MiniMax-M4"))
	require.False(t, officialMiniMaxCodexImageInput(&Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://relay.example"}}, "MiniMax-M4"))
	deepseek := &Account{Platform: PlatformDeepseek, Type: AccountTypeAPIKey}
	svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{OpenAICompactModel: "gpt-5.4"}}}
	require.Empty(t, svc.resolveOpenAICompactFallbackModel(deepseek, "deepseek-v4-pro"))
	require.Equal(t, 1.99, gjson.GetBytes(clampDeepSeekChatTemperature(deepseek, []byte(`{"temperature":2}`)), "temperature").Float())
}
