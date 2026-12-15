//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// TestOpenAIResponsesEmptyCompletedFailsOver 验证标准流和透传流都会在写出前切换空终态账号。
func TestOpenAIResponsesEmptyCompletedFailsOver(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, passthrough := range []bool{false, true} {
		name := "managed"
		if passthrough {
			name = "passthrough"
		}
		t.Run(name, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type": []string{"text/event-stream"},
					"X-Request-Id": []string{"rid-empty-completed"},
				},
				Body: io.NopCloser(strings.NewReader(
					"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_empty\",\"status\":\"in_progress\"}}\n\n" +
						"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_empty\",\"status\":\"completed\"}}\n\n",
				)),
			}}
			svc := newOpenAIImageGenerationControlTestService(upstream)
			c, recorder := newOpenAIImageGenerationControlTestContext(true, "codex_cli_rs/0.144.1")
			account := newOpenAIImageGenerationControlTestAccount()
			account.Extra = map[string]any{"openai_passthrough": passthrough}

			result, err := svc.Forward(context.Background(), c, account, []byte(`{"model":"gpt-5.6-sol","stream":true,"input":"continue"}`))

			require.Nil(t, result)
			var failoverErr *UpstreamFailoverError
			require.ErrorAs(t, err, &failoverErr)
			require.Equal(t, http.StatusBadGateway, failoverErr.StatusCode)
			require.True(t, IsOpenAISilentRefusalErrorBody(failoverErr.ResponseBody))
			require.Equal(t, "rid-empty-completed", failoverErr.ResponseHeaders.Get("x-request-id"))
			require.Empty(t, recorder.Body.String(), "空成功流不能写给客户端")
		})
	}
}

// TestOpenAIResponsesEmptyCompletedExemptions 锁定有输出、有用量或有输出项的合法终态。
func TestOpenAIResponsesEmptyCompletedExemptions(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name string
		body string
	}{
		{
			name: "semantic output",
			body: "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_output\"}}\n\n" +
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_output\",\"status\":\"completed\"}}\n\n",
		},
		{
			name: "terminal usage",
			body: "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_usage\"}}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_usage\",\"status\":\"completed\",\"usage\":{\"input_tokens\":3,\"output_tokens\":0,\"total_tokens\":3}}}\n\n",
		},
		{
			name: "terminal output item",
			body: "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_item\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"content\":[]}]}}\n\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, passthrough := range []bool{false, true} {
				upstream := &httpUpstreamRecorder{resp: &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(tt.body)),
				}}
				svc := newOpenAIImageGenerationControlTestService(upstream)
				c, recorder := newOpenAIImageGenerationControlTestContext(true, "codex_cli_rs/0.144.1")
				account := newOpenAIImageGenerationControlTestAccount()
				account.Extra = map[string]any{"openai_passthrough": passthrough}

				result, err := svc.Forward(context.Background(), c, account, []byte(`{"model":"gpt-5.6-sol","stream":true,"input":"continue"}`))

				require.NoError(t, err, "passthrough=%v", passthrough)
				require.NotNil(t, result)
				require.NotEmpty(t, recorder.Body.String())
			}
		})
	}
}

// TestOpenAIResponsesCompletedEventIsEmpty 覆盖空终态辅助判定的字段边界。
func TestOpenAIResponsesCompletedEventIsEmpty(t *testing.T) {
	tests := []struct {
		name  string
		data  string
		usage *OpenAIUsage
		want  bool
	}{
		{name: "bare completed", data: `{"type":"response.completed"}`, want: true},
		{name: "empty output", data: `{"type":"response.completed","response":{"output":[]}}`, want: true},
		{name: "reasoning only", data: `{"type":"response.completed","response":{"error":null,"output":[{"type":"reasoning","summary":[]}]}}`, want: true},
		{name: "top level reasoning", data: `{"type":"response.done","output":[{"type":"reasoning"}]}`, want: true},
		{name: "reasoning and tool", data: `{"type":"response.done","output":[{"type":"reasoning"},{"type":"function_call","call_id":"call_1"}]}`},
		{name: "reasoning and message", data: `{"type":"response.completed","response":{"output":[{"type":"reasoning"},{"type":"message","content":[]}]}}`},
		{name: "billed reasoning", data: `{"type":"response.completed","response":{"usage":{"output_tokens":9},"output":[{"type":"reasoning"}]}}`},
		{name: "reasoning after usage", data: `{"type":"response.completed","output":[{"type":"reasoning"}]}`, usage: &OpenAIUsage{InputTokens: 3}},
		{name: "unknown output", data: `{"type":"response.completed","output":[{"type":"custom_item"}]}`},
		{name: "usage", data: `{"type":"response.completed","response":{"usage":{"input_tokens":1}}}`},
		{name: "error", data: `{"type":"response.completed","response":{"error":{"code":"x"}}}`},
		{name: "output item", data: `{"type":"response.completed","response":{"output":[{"type":"message"}]}}`},
		{name: "accumulated usage", data: `{"type":"response.completed"}`, usage: &OpenAIUsage{InputTokens: 1}},
		{name: "invalid json", data: `{"type":`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, openAIResponsesCompletedEventIsEmpty([]byte(tt.data), tt.usage))
		})
	}
}

// 两种转发都只能在无实际用量时切换只返回推理项的账号。
func TestOpenAIResponsesReasoningOnlyCompletedReplayBoundary(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, billed := range []bool{false, true} {
			c, rec, svc, account := busyTestContext()
			event := `{"type":"response.completed","response":{"output":[{"type":"reasoning"}]}}`
			if billed {
				event = `{"type":"response.completed","response":{"output":[{"type":"reasoning"}],"usage":{"input_tokens":3,"output_tokens":7}}}`
			}
			usage, err := runBusyTestStream(svc, c, account, passthrough, busyTestResponse(busyTestSSE(event)))
			if billed {
				require.NoError(t, err)
				require.NotNil(t, usage)
				require.Equal(t, 7, usage.OutputTokens)
				require.Contains(t, rec.Body.String(), "response.completed")
			} else {
				var failover *UpstreamFailoverError
				require.ErrorAs(t, err, &failover)
				require.True(t, IsOpenAISilentRefusalErrorBody(failover.ResponseBody))
				require.Empty(t, rec.Body.String())
			}
		}
	}
}

// 验证 Grok 标准流中的空成功终态同样走静默拒绝故障转移。
func TestOpenAIResponsesEmptyCompletedFailsOverGrok(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(
			"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_grok\",\"object\":\"response\",\"status\":\"in_progress\"}}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_grok\",\"object\":\"response\",\"status\":\"completed\",\"output\":[]}}\n\n",
		)),
	}}
	svc := newOpenAIImageGenerationControlTestService(upstream)
	c, recorder := newOpenAIImageGenerationControlTestContext(true, "codex_cli_rs/0.144.1")
	account := newOpenAIImageGenerationControlTestAccount()
	account.Platform = PlatformGrok

	body := []byte(`{
		"model":"grok-4.7",
		"stream":true,
		"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}]
	}`)

	_, err := svc.Forward(context.Background(), c, account, body)
	require.Error(t, err)
	var failoverErr *UpstreamFailoverError
	require.True(t, errors.As(err, &failoverErr), "empty completed must produce UpstreamFailoverError, got: %v", err)
	require.Equal(t, http.StatusBadGateway, failoverErr.StatusCode)
	require.Empty(t, recorder.Body.String(), "no empty success stream may reach the client")
}

// 正常输出的 Grok 流不应被空终态保护误判。
func TestOpenAIResponsesEmptyCompletedWithOutputSucceedsGrok(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(
			"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_grok_ok\",\"object\":\"response\",\"status\":\"in_progress\"}}\n\n" +
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello grok\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_grok_ok\",\"object\":\"response\",\"status\":\"completed\",\"usage\":{\"input_tokens\":11,\"output_tokens\":4,\"total_tokens\":15}}}\n\n",
		)),
	}}
	svc := newOpenAIImageGenerationControlTestService(upstream)
	c, recorder := newOpenAIImageGenerationControlTestContext(true, "codex_cli_rs/0.144.1")
	account := newOpenAIImageGenerationControlTestAccount()
	account.Platform = PlatformGrok

	body := []byte(`{
		"model":"grok-4.7",
		"stream":true,
		"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}]
	}`)

	result, err := svc.Forward(context.Background(), c, account, body)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Contains(t, recorder.Body.String(), "hello grok")
	require.NotNil(t, result.Usage)
	require.Equal(t, 11, result.Usage.InputTokens)
	require.Equal(t, 4, result.Usage.OutputTokens)
}
