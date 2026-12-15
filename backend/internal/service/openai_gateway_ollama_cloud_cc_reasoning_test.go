//go:build unit

package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/pkg/openai_compat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func ollamaCloudRawChatCompletionsTestAccount() *Account {
	return &Account{
		ID:       143,
		Name:     "DeepSeek Ollama",
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "sk-test",
			"base_url": "https://ollama.com",
		},
		Extra: map[string]any{
			openai_compat.ExtraKeyTextRouteMode: string(openai_compat.TextRouteModeForceChatCompletions),
		},
	}
}

// 即便混合同一分组、切换路由策略或残留旧快照，也要按真实出站目标判断。
func TestOllamaCloudReasoningByUpstream(t *testing.T) {
	t.Parallel()
	account := ollamaCloudRawChatCompletionsTestAccount()
	require.False(t, rawChatCompletionsReasoningCompatEnabled(account, "gpt-oss:20b"))
	account.Extra = nil
	for _, base := range []string{"https://ollama.com", "https://www.ollama.com:443/v1/"} {
		account.Credentials["base_url"] = base
		require.True(t, rawChatCompletionsReasoningCompatEnabled(account, "deepseek-v4-pro"))
	}
	account.Extra = map[string]any{
		OllamaCloudUsageSnapshotExtraKey:    map[string]any{"status": "ok"},
		openai_compat.ExtraKeyTextRouteMode: string(openai_compat.TextRouteModeForceChatCompletions),
	}
	for _, base := range []string{"https://api.deepseek.com", "https://ollama.com.example.org", "https://ollama.com/path", "http://ollama.com", "https://ollama.com/v1?key=x"} {
		account.Credentials["base_url"] = base
		require.False(t, rawChatCompletionsReasoningCompatEnabled(account, "deepseek-v4-pro"))
	}
}

// 官方地址自带版本时不能重复 /v1，且无需管理员单独开启 Bearer。
func TestOllamaCloudMessagesEndpoint(t *testing.T) {
	svc := &GatewayService{cfg: rawChatCompletionsTestConfig()}
	account := ollamaCloudRawChatCompletionsTestAccount()
	account.Platform = PlatformAnthropic
	account.Credentials["base_url"] = "https://ollama.com/v1/"
	account.Extra = map[string]any{"anthropic_passthrough": true}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	body := []byte(`{"model":"gpt-oss:20b","max_tokens":88888,"messages":[]}`)
	req, wire, err := svc.buildUpstreamRequestAnthropicAPIKeyPassthrough(context.Background(), c, account, body, "key")
	require.NoError(t, err)
	require.Equal(t, "/v1/messages", req.URL.Path)
	require.Equal(t, int64(65535), gjson.GetBytes(wire, "max_tokens").Int())
	require.Equal(t, "Bearer key", getHeaderRaw(req.Header, "authorization"))
	require.Empty(t, getHeaderRaw(req.Header, "x-api-key"))
	count, err := svc.buildCountTokensRequestAnthropicAPIKeyPassthrough(context.Background(), c, account, body, "key")
	require.NoError(t, err)
	require.Equal(t, "/v1/messages/count_tokens", count.URL.Path)
	require.Equal(t, "Bearer key", getHeaderRaw(count.Header, "authorization"))
}

// 原生与透传链路共用同一上限，保留更小的原生字段和无关的大整数。
func TestOllamaCloudResponsesOutputBudget(t *testing.T) {
	for _, base := range []string{"https://ollama.com", "https://ollama.com/v1/"} {
		require.Equal(t, "https://ollama.com/v1/responses", buildOpenAIResponsesURLForPlatform(PlatformDeepseek, base))
	}
	require.Equal(t, "https://api.deepseek.com/responses", buildOpenAIResponsesURLForPlatform(PlatformDeepseek, "https://api.deepseek.com"))
	require.Equal(t, "https://relay.example/responses", buildOpenAIResponsesURLForPlatform(PlatformDeepseek, "https://relay.example"))
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	account := ollamaCloudRawChatCompletionsTestAccount()
	account.Extra = map[string]any{OllamaCloudMaxTokensCapExtraKey: 4096}
	body := []byte(`{"model":"glm","max_tokens":88888,"max_output_tokens":1024,"metadata":{"id":9007199254740993}}`)
	for _, passthrough := range []bool{false, true} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		var req *http.Request
		var err error
		if passthrough {
			req, err = svc.buildUpstreamRequestOpenAIPassthrough(context.Background(), c, account, body, "key")
		} else {
			req, err = svc.buildUpstreamRequest(context.Background(), c, account, body, "key", false, "", false)
		}
		require.NoError(t, err)
		wire, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		require.NoError(t, req.Body.Close())
		require.Equal(t, int64(1024), gjson.GetBytes(wire, "max_output_tokens").Int())
		require.False(t, gjson.GetBytes(wire, "max_tokens").Exists())
		require.Equal(t, "9007199254740993", gjson.GetBytes(wire, "metadata.id").Raw)
	}
	for _, input := range []string{`{"max_tokens":88888}`, `{"max_output_tokens":88888}`} {
		require.JSONEq(t, `{"max_output_tokens":4096}`, string(clampOllamaCloudResponsesMaxTokens(account, []byte(input))))
	}
	account.Extra[OllamaCloudMaxTokensCapExtraKey] = 0
	require.Equal(t, body, clampOllamaCloudResponsesMaxTokens(account, body))
}

// 回退路径的输入预算与原生 Chat 一致，JSON 和 SSE 都应恢复 DeepSeek 思考内容。
func TestOllamaCloudChatFallbacks(t *testing.T) {
	for _, path := range []string{"/v1/responses", "/v1/messages"} {
		t.Run(path, func(t *testing.T) {
			body := []byte(`{"model":"deepseek-v4-pro","input":"hi","max_output_tokens":88888,"stream":true}`)
			response := "data: " + `{"choices":[{"index":0,"delta":{"reasoning":"reasoning-marker"}}]}` + "\n\ndata: " + `{"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
			mime := "text/event-stream"
			if path == "/v1/messages" {
				body = []byte(`{"model":"deepseek-v4-pro","messages":[{"role":"user","content":"hi"}],"max_tokens":88888}`)
				response = `{"choices":[{"index":0,"message":{"role":"assistant","thinking":"reasoning-marker","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":5}}`
				mime = "application/json"
			}
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {mime}}, Body: io.NopCloser(strings.NewReader(response))}}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
			account := ollamaCloudRawChatCompletionsTestAccount()
			var err error
			if path == "/v1/messages" {
				_, err = svc.forwardAnthropicViaRawChatCompletions(context.Background(), c, account, body, "")
			} else {
				_, err = svc.forwardResponsesViaRawChatCompletions(context.Background(), c, account, body, time.Now())
			}
			require.NoError(t, err)
			require.Equal(t, int64(65535), gjson.GetBytes(upstream.lastBody, "max_completion_tokens").Int())
			require.Contains(t, rec.Body.String(), "reasoning-marker")
		})
	}
}

func TestNormalizeOllamaCloudChatCompletionsResponseJSON(t *testing.T) {
	t.Parallel()

	t.Run("copies delta.reasoning to reasoning_content", func(t *testing.T) {
		t.Parallel()
		in := []byte(`{"choices":[{"delta":{"reasoning":"abc"}}]}`)
		out := normalizeOllamaCloudChatCompletionsResponseJSON(in)
		require.Equal(t, "abc", gjson.GetBytes(out, "choices.0.delta.reasoning").String())
		require.Equal(t, "abc", gjson.GetBytes(out, "choices.0.delta.reasoning_content").String())
	})

	t.Run("copies message.thinking to reasoning_content", func(t *testing.T) {
		t.Parallel()
		in := []byte(`{"choices":[{"message":{"thinking":"abc"}}]}`)
		out := normalizeOllamaCloudChatCompletionsResponseJSON(in)
		require.Equal(t, "abc", gjson.GetBytes(out, "choices.0.message.thinking").String())
		require.Equal(t, "abc", gjson.GetBytes(out, "choices.0.message.reasoning_content").String())
	})

	t.Run("does not overwrite existing reasoning_content", func(t *testing.T) {
		t.Parallel()
		in := []byte(`{"choices":[{"delta":{"reasoning":"new","reasoning_content":"old"}}]}`)
		out := normalizeOllamaCloudChatCompletionsResponseJSON(in)
		require.Equal(t, string(in), string(out))
		require.Equal(t, "old", gjson.GetBytes(out, "choices.0.delta.reasoning_content").String())
	})

	t.Run("empty reasoning does not open reasoning_content", func(t *testing.T) {
		t.Parallel()
		in := []byte(`{"choices":[{"delta":{"reasoning":""}}]}`)
		out := normalizeOllamaCloudChatCompletionsResponseJSON(in)
		require.Equal(t, string(in), string(out))
		require.False(t, gjson.GetBytes(out, "choices.0.delta.reasoning_content").Exists())
	})

	t.Run("empty thinking does not open reasoning_content", func(t *testing.T) {
		t.Parallel()
		in := []byte(`{"choices":[{"message":{"thinking":""}}]}`)
		out := normalizeOllamaCloudChatCompletionsResponseJSON(in)
		require.Equal(t, string(in), string(out))
		require.False(t, gjson.GetBytes(out, "choices.0.message.reasoning_content").Exists())
	})

	t.Run("tool call chunk is unchanged", func(t *testing.T) {
		t.Parallel()
		in := []byte(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]}}]}`)
		out := normalizeOllamaCloudChatCompletionsResponseJSON(in)
		require.Equal(t, string(in), string(out))
	})
}

func TestNormalizeOllamaCloudChatCompletionsRequest(t *testing.T) {
	t.Parallel()

	in := []byte(`{"messages":[{"role":"user","content":"weather"},{"role":"assistant","reasoning_content":"prev","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]}]}`)
	out := normalizeOllamaCloudChatCompletionsRequest(in)
	require.Equal(t, "prev", gjson.GetBytes(out, "messages.1.reasoning").String())
	require.Equal(t, "prev", gjson.GetBytes(out, "messages.1.reasoning_content").String())
	require.Equal(t, "", gjson.GetBytes(out, "messages.1.content").String())
	require.Equal(t, "get_weather", gjson.GetBytes(out, "messages.1.tool_calls.0.function.name").String())
	require.False(t, gjson.GetBytes(out, "messages.0.reasoning").Exists())
}

func TestApplyRawChatCompletionsReasoningCompatLeavesForeignAccountsUnchanged(t *testing.T) {
	t.Parallel()

	reqBody := []byte(`{"messages":[{"role":"assistant","reasoning_content":"prev","content":""}]}`)
	respBody := []byte(`{"choices":[{"delta":{"reasoning":"abc"}}]}`)

	official := rawChatCompletionsTestAccount()
	official.Name = "DeepSeek"
	official.Credentials["base_url"] = "https://api.deepseek.com"
	official.Extra = map[string]any{
		openai_compat.ExtraKeyTextRouteMode: string(openai_compat.TextRouteModeForceChatCompletions),
	}

	opencode := rawChatCompletionsTestAccount()
	opencode.Credentials["base_url"] = "https://opencode.ai/zen/go/v1"
	opencode.Extra = map[string]any{
		openai_compat.ExtraKeyTextRouteMode: string(openai_compat.TextRouteModeForceChatCompletions),
		"opencode_go_usage_auto_refresh":    true,
	}

	for _, account := range []*Account{official, opencode} {
		require.Equal(t, reqBody, applyRawChatCompletionsReasoningCompatRequest(account, reqBody))
		require.Equal(t, respBody, applyRawChatCompletionsReasoningCompatResponse(account, "deepseek-v4-pro", respBody))
		require.False(t, rawChatCompletionsReasoningCompatEnabled(account, "deepseek-v4-pro"))
	}
}

func TestNormalizeOllamaCloudChatCompletionsSSELine(t *testing.T) {
	t.Parallel()

	before := `data: {"choices":[{"delta":{"reasoning":"abc"}}]}`
	after := normalizeOllamaCloudChatCompletionsSSELine(before)
	require.True(t, strings.HasPrefix(after, "data: "))
	payload := strings.TrimPrefix(after, "data: ")
	require.Equal(t, "abc", gjson.Get(payload, "choices.0.delta.reasoning").String())
	require.Equal(t, "abc", gjson.Get(payload, "choices.0.delta.reasoning_content").String())
	require.Equal(t, "data: [DONE]", normalizeOllamaCloudChatCompletionsSSELine("data: [DONE]"))
}

func selfHostedRawChatCompletionsTestAccount(extra map[string]any) *Account {
	account := rawChatCompletionsTestAccount()
	account.Name = "vLLM"
	account.Credentials["base_url"] = "http://vllm.internal:8000"
	account.Extra = map[string]any{
		openai_compat.ExtraKeyTextRouteMode: string(openai_compat.TextRouteModeForceChatCompletions),
	}
	for key, value := range extra {
		account.Extra[key] = value
	}
	return account
}

func TestRawChatCompletionsReasoningCompatOptIn(t *testing.T) {
	t.Parallel()

	reqBody := []byte(`{"messages":[{"role":"assistant","reasoning_content":"prev","content":""}]}`)
	respBody := []byte(`{"choices":[{"message":{"role":"assistant","reasoning":"abc","content":"done"}}]}`)
	sseLine := `data: {"choices":[{"delta":{"reasoning":"abc"}}]}`

	t.Run("opted in", func(t *testing.T) {
		t.Parallel()
		account := selfHostedRawChatCompletionsTestAccount(map[string]any{OpenAIChatReasoningContentExtraKey: true})
		require.True(t, rawChatCompletionsReasoningCompatEnabled(account, "deepseek-v4-pro"))
		require.Equal(t, "prev", gjson.GetBytes(applyRawChatCompletionsReasoningCompatRequest(account, reqBody), "messages.0.reasoning").String())
		resp := applyRawChatCompletionsReasoningCompatResponse(account, "deepseek-v4-pro", respBody)
		require.Equal(t, "abc", gjson.GetBytes(resp, "choices.0.message.reasoning").String())
		require.Equal(t, "abc", gjson.GetBytes(resp, "choices.0.message.reasoning_content").String())
		line := normalizeOllamaCloudChatCompletionsSSELine(sseLine)
		require.Equal(t, "abc", gjson.Get(strings.TrimPrefix(line, "data: "), "choices.0.delta.reasoning_content").String())
	})

	oauth := selfHostedRawChatCompletionsTestAccount(map[string]any{OpenAIChatReasoningContentExtraKey: true})
	oauth.Type = AccountTypeOAuth
	disabled := map[string]*Account{
		"not opted in":     selfHostedRawChatCompletionsTestAccount(nil),
		"explicitly false": selfHostedRawChatCompletionsTestAccount(map[string]any{OpenAIChatReasoningContentExtraKey: false}),
		"string value":     selfHostedRawChatCompletionsTestAccount(map[string]any{OpenAIChatReasoningContentExtraKey: "true"}),
		"OAuth account":    oauth,
	}
	for name, account := range disabled {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.False(t, rawChatCompletionsReasoningCompatEnabled(account, "deepseek-v4-pro"))
			require.Equal(t, reqBody, applyRawChatCompletionsReasoningCompatRequest(account, reqBody))
			require.Equal(t, respBody, applyRawChatCompletionsReasoningCompatResponse(account, "deepseek-v4-pro", respBody))
		})
	}
}

func TestForwardAsRawChatCompletions_OllamaCloudReasoningAliasStreaming(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"deepseek-v4-pro","messages":[{"role":"user","content":"hello"}],"stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_ollama","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl_ollama","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"reasoning":"abc"},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl_ollama","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"content":"final answer"},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl_ollama","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":5,"total_tokens":8,"completion_tokens_details":{"reasoning_tokens":4}}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_ollama_reasoning_stream"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}}

	svc := &OpenAIGatewayService{
		cfg:          rawChatCompletionsTestConfig(),
		httpUpstream: upstream,
	}

	result, err := svc.forwardAsRawChatCompletions(context.Background(), c, ollamaCloudRawChatCompletionsTestAccount(), body, "")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 3, result.Usage.InputTokens)
	require.Equal(t, 5, result.Usage.OutputTokens)
	require.Contains(t, rec.Body.String(), `"reasoning":"abc"`)
	require.Contains(t, rec.Body.String(), `"reasoning_content":"abc"`)
	require.Contains(t, rec.Body.String(), `"content":"final answer"`)
	require.Contains(t, rec.Body.String(), `"reasoning_tokens":4`)
	require.Contains(t, rec.Body.String(), "data: [DONE]")
}

func TestForwardAsRawChatCompletions_OllamaCloudThinkingAliasNonStreaming(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"deepseek-v4-pro","messages":[{"role":"user","content":"hello"},{"role":"assistant","reasoning_content":"prev","content":""}],"stream":false}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstreamJSON := `{"id":"chatcmpl_ollama","object":"chat.completion","model":"deepseek-v4-pro","choices":[{"index":0,"message":{"role":"assistant","thinking":"abc","content":"final answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":5,"total_tokens":8,"completion_tokens_details":{"reasoning_tokens":4}}}`
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "x-request-id": []string{"rid_ollama_thinking_json"}},
		Body:       io.NopCloser(strings.NewReader(upstreamJSON)),
	}}

	svc := &OpenAIGatewayService{
		cfg:          rawChatCompletionsTestConfig(),
		httpUpstream: upstream,
	}

	result, err := svc.forwardAsRawChatCompletions(context.Background(), c, ollamaCloudRawChatCompletionsTestAccount(), body, "")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, "prev", gjson.GetBytes(upstream.lastBody, "messages.1.reasoning").String())
	require.Equal(t, "prev", gjson.GetBytes(upstream.lastBody, "messages.1.reasoning_content").String())
	require.Equal(t, "abc", gjson.Get(rec.Body.String(), "choices.0.message.thinking").String())
	require.Equal(t, "abc", gjson.Get(rec.Body.String(), "choices.0.message.reasoning_content").String())
	require.Equal(t, "final answer", gjson.Get(rec.Body.String(), "choices.0.message.content").String())
	require.Equal(t, int64(4), gjson.Get(rec.Body.String(), "usage.completion_tokens_details.reasoning_tokens").Int())
}

func TestForwardAsRawChatCompletions_OptInReasoningContentStreaming(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hello"}],"stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_vllm","object":"chat.completion.chunk","model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl_vllm","object":"chat.completion.chunk","model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{"reasoning":"abc"},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl_vllm","object":"chat.completion.chunk","model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{"content":"final answer"},"finish_reason":"stop"}]}`,
		"",
		`data: {"id":"chatcmpl_vllm","object":"chat.completion.chunk","model":"deepseek-v4.1-flash","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":5,"total_tokens":8}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_vllm_reasoning_stream"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}}

	svc := &OpenAIGatewayService{
		cfg:          rawChatCompletionsTestConfig(),
		httpUpstream: upstream,
	}

	account := selfHostedRawChatCompletionsTestAccount(map[string]any{OpenAIChatReasoningContentExtraKey: true})
	result, err := svc.forwardAsRawChatCompletions(context.Background(), c, account, body, "")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 3, result.Usage.InputTokens)
	require.Equal(t, 5, result.Usage.OutputTokens)
	require.Contains(t, rec.Body.String(), `"reasoning":"abc"`)
	require.Contains(t, rec.Body.String(), `"reasoning_content":"abc"`)
	require.Contains(t, rec.Body.String(), `"content":"final answer"`)
	require.Contains(t, rec.Body.String(), "data: [DONE]")
}
